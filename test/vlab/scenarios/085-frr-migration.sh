#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: FRR mode migration run by the agent through the Docker socket.
#
# The agent runs in its distroless image, which has no docker, systemctl or
# python3. Started with -sonic-container-socket, it sends the bgp container's
# commands (vtysh, supervisorctl, the sonic-cfggen render) through the Docker
# Engine API and restarts bgp.service over systemd's D-Bus API. This scenario
# migrates one switch with a SwitchFRRMigration:
#
# 1. The switch's routing configuration is removed (SwitchFRRMigration only
#    migrates empty routing, and the lab's switches carry the image's preset
#    and the lab's port addresses), DEVICE_METADATA's hostname is set to the
#    VM's, and bgp.service is restarted, so FRR runs the empty traditional
#    baseline. The lab VM's QEMU management network gives eth0 a site-local
#    IPv6 prefix (fec0::/64, by SLAAC) and a static IPv6 default route via
#    2001:db8::1, which the preflight's management evidence does not cover
#    (it takes eth0's global addresses and link-local gateways): both are
#    removed for the scenario and put back at the end, and IPv6 is turned off
#    on the VM's interfaces that are not SONiC's (eth1), whose link-local
#    routes the preflight refuses, and docker0's IPv6 multicast route (not on
#    the preflight's docker0 allowlist) is removed and put back. The manager
#    reaches the switch over IPv4.
# 2. The agent is restarted with frr-migration added to its write ceiling and
#    with -sonic-container-socket /var/run/docker.sock.
# 3. Traditional -> Unified: the preview is eligible, the approved digest
#    migrates the switch (Ready), DEVICE_METADATA carries
#    frr_mgmt_framework_config true and docker_routing_config_mode unified in
#    CONFIG_DB and in config_db.json, frrcfgd runs instead of bgpcfgd, and
#    bgp.service was restarted while swss and syncd were not.
# 4. Unified -> Traditional on the same resource, with a fresh approval:
#    false/separated, bgpcfgd runs again.
#
# At the end, also when the scenario fails, the resource is deleted (it
# orphans the device configuration). Once it is gone, the agent and the
# rollback watchdog (timer and a run in progress) are stopped, the
# FRRMigration|* records and the migration's storage are taken out of the
# network journal, config_db.json from before the scenario is put back and
# reloaded, the watchdog's timer runs again, the IPv6 addresses and routes of
# eth0 and the VM's other interfaces are replayed from a snapshot taken
# before the scenario changed them (without SLAAC addresses and routes from
# router advertisements, which the kernel adds again), and the agent runs
# with its own flags again. The restore refuses if any other network journal
# record, the host journal or the ownership record's other claims changed
# during the scenario, or a transaction is pending; a SwitchConfig
# transaction in flight at the end (the manager's next generation once the
# resource is gone) is first given time to settle.
#
# If the resource does not go away (a pending recovery keeps its finalizer),
# the switch's configuration, journal and agent are left as they are and the
# backups are kept. If the restore refuses or fails, the agent stays stopped
# and the switch and the backups are left as they are. Either way the
# cleanup report names what is left and the manual steps in LEFT ON lines,
# and the scenario exits VLAB_UNCLEAN_CODE, so run.sh starts no further
# scenario. A run that finds backups an earlier run left, or a pending
# transaction, refuses before it changes anything. The docker agent's log
# from before the scenario restarts it is kept in the artifacts.
#
# Needs the manager with --observe-only=false --allow-network-config
# --allow-frr-migration and the agent with -write-ceiling and a network
# journal; skipped otherwise.
#
# The cleanup can take about 25 minutes at most (resource deletion 180 s; the
# restore with twice up to 300 s for a SwitchConfig transaction in flight to
# settle, up to 60 s for a recovery run and the reload; bgp 300 s; the IPv6
# replay and the agent restart with its 60 s wait), so run.sh gives it
# 1800 s after its SIGTERM before it kills the scenario. Each cleanup step is
# written to scenarios/frr-migration-cleanup.log in the artifacts as it goes.
# vlab-scenario-kill-after: 1800

# A && B || vlab::die is meant: vlab::die exits.
# shellcheck disable=SC2015

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

NAME="vlab-frr-migration"
BACKUP="/root/vlab-085-config_db.json"
JOURNAL_BACKUP="/root/vlab-085-network-journal"
IPV6_STATE="/root/vlab-085-ipv6"
CLEANUP_REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/frr-migration-cleanup.log"
# How long the restore waits for a SwitchConfig transaction in flight to
# settle: once with the agent running, once more after it stopped (the
# watchdog then rolls back what it started). Longer than a transaction's
# deadline (60s by default).
SETTLE_WAIT=300

for f in --observe-only=false --allow-network-config --allow-frr-migration; do
  [[ " ${VLAB_MANAGER_ARGS} " == *" ${f} "* ]] ||
    vlab::skip "needs VLAB_MANAGER_ARGS with --observe-only=false --allow-network-config --allow-frr-migration"
done

mapfile -t switches < <(kubectl get switches -l "${VLAB_SWITCH_LABEL}" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
((${#switches[@]} > 0)) || vlab::die "no lab Switch objects found (label ${VLAB_SWITCH_LABEL})"
# A spine: the switchlet scenarios use the leaf.
sw="${switches[-1]}"
for s in "${switches[@]}"; do
  if [[ "${s}" == *spine* ]]; then
    sw="${s}"
    break
  fi
done
ip="$(kubectl get switch "${sw}" -o jsonpath='{.spec.management.host}')"
[[ -n "${ip}" ]] || vlab::die "${sw}: no management host"
vlab::log "FRR migration on ${sw} (${ip})"

# The agent's own flags, without the ones redeploy_agent.sh always passes.
mapfile -t container_args < <(vlab::ssh "${ip}" "docker inspect -f '{{range .Args}}{{println .}}{{end}}' ${VLAB_AGENT_CONTAINER}" | tr -d '\r' | sed '/^$/d')
agent_args=()
for ((i = 0; i < ${#container_args[@]}; i++)); do
  case "${container_args[i]}" in
  -port | -bind-address | -tls-cert-file | -tls-key-file | -tls-client-ca-file) i=$((i + 1)) ;;
  *) agent_args+=("${container_args[i]}") ;;
  esac
done
grep -q -- 'write-ceiling=' <<<"${agent_args[*]}" && grep -q -- '-network-journal-dir' <<<"${agent_args[*]}" ||
  vlab::skip "the agent on ${sw} runs without -write-ceiling or -network-journal-dir (set AGENT_ARGS for redeploy_agent.sh)"
# The network journal holds the migration's record, owned by the resource's
# UID: it is put back with config_db.json at the end.
journal_dir=""
for ((i = 0; i < ${#agent_args[@]}; i++)); do
  case "${agent_args[i]}" in
  -network-journal-dir | --network-journal-dir) journal_dir="${agent_args[i + 1]:-}" ;;
  -network-journal-dir=* | --network-journal-dir=*) journal_dir="${agent_args[i]#*=}" ;;
  esac
done
[[ "${journal_dir}" =~ ^/[A-Za-z0-9._/-]+$ ]] || vlab::die "${sw}: unexpected network journal directory '${journal_dir}'"
# agent_flag NAME prints the value of the agent's flag -NAME, or nothing.
agent_flag() {
  local i v=""
  for ((i = 0; i < ${#agent_args[@]}; i++)); do
    case "${agent_args[i]}" in
    "-$1" | "--$1") v="${agent_args[i + 1]:-}" ;;
    "-$1="* | "--$1="*) v="${agent_args[i]#*=}" ;;
    esac
  done
  printf '%s' "${v}"
}
# The agent's other state, which the restore does not put back: it refuses
# if any of it changed in a way the scenario does not explain (see
# STATE_PY).
txn_dir="$(agent_flag transaction-journal-dir)"
ownership_file="$(agent_flag switchconfig-ownership-file)"
host_dir="$(agent_flag host-journal-dir)"
for p in "${txn_dir}" "${ownership_file}" "${host_dir}"; do
  [[ -z "${p}" || "${p}" =~ ^/[A-Za-z0-9._/-]+$ ]] || vlab::die "${sw}: unexpected agent path '${p}'"
done
# The same flags with frr-migration in the write ceiling and SONiC container
# access through the Docker socket.
frr_args=()
for ((i = 0; i < ${#agent_args[@]}; i++)); do
  a="${agent_args[i]}"
  case "${a}" in
  -sonic-container-socket | --sonic-container-socket) i=$((i + 1)) ;;
  -write-ceiling=*frr-migration* | --write-ceiling=*frr-migration*) frr_args+=("${a}") ;;
  -write-ceiling=* | --write-ceiling=*) frr_args+=("${a},frr-migration") ;;
  *) frr_args+=("${a}") ;;
  esac
done
frr_args+=(-sonic-container-socket /var/run/docker.sock)
image="$(vlab::ssh "${ip}" "docker inspect -f '{{.Config.Image}}' ${VLAB_AGENT_CONTAINER}" | tr -d '\r')"

# restart_agent removes the container and its log, which covers the earlier
# scenarios: keep it.
mkdir -p "${VLAB_ARTIFACTS_DIR}/scenarios"
vlab::ssh "${ip}" "docker logs ${VLAB_AGENT_CONTAINER}" >"${VLAB_ARTIFACTS_DIR}/scenarios/frr-migration-agent-${sw}-before.log" 2>&1 ||
  vlab::log "cannot save the agent log of ${sw}"

# restart_agent ARGS... restarts the agent on the switch with other flags,
# with the mounts and fixed flags of redeploy_agent.sh, and the Docker socket
# for an agent with -sonic-container-socket.
restart_agent() {
  vlab::ssh "${ip}" "bash -s -- $(printf '%q ' "${VLAB_AGENT_CONTAINER}" "${image}" "$@")" <<'EOF'
set -eu
name="$1" image="$2"
shift 2
tls=/etc/sonic-operator-agent-lab
sock=""
case " $* " in
*" -sonic-container-socket "* | *" --sonic-container-socket "*) sock="-v /var/run/docker.sock:/var/run/docker.sock" ;;
esac
# Host units: their directory and the host files of the host write path,
# as in redeploy_agent.sh.
units=""
case " $* " in
*" -host-unit-dir "* | *" --host-unit-dir "*)
  for m in /var/lib/sonic-operator-host-units:rw /etc/chrony:rw /etc/network:rw /etc/systemd/system/interfaces-config.service.d:rw \
    /usr/share/sonic/templates:ro /usr/bin/chrony-config.sh:ro /usr/local/sbin/chronyd-starter.sh:ro /usr/sbin/chronyd:ro /usr/bin/interfaces-config.sh:ro; do
    if [ -e "${m%:*}" ]; then units="${units} -v ${m%:*}:${m}"; fi
  done
  ;;
esac
docker rm -f "${name}" >/dev/null
# shellcheck disable=SC2086 # sock and units are lists of mount flags
docker run -d --user 0 ${sock} ${units} --name "${name}" --entrypoint /switch-agent-server --network host --restart unless-stopped \
  -v /var/run/dbus:/var/run/dbus:rw -v /etc/sonic:/etc/sonic:ro -v /usr/share/sonic/device:/usr/share/sonic/device:ro -v "${tls}:${tls}:ro" \
  -v /var/lib/sonic-operator-network:/var/lib/sonic-operator-network:rw \
  -v /var/lib/sonic-operator-txn:/var/lib/sonic-operator-txn:rw \
  -v /var/lib/sonic-operator-host-journal:/var/lib/sonic-operator-host-journal:rw \
  -v /var/lib/sonic-operator:/var/lib/sonic-operator:rw \
  -v /host/sonic-operator-switchlet-commands:/host/sonic-operator-switchlet-commands:rw \
  "${image}" -port 57400 -bind-address 0.0.0.0 \
  -tls-cert-file "${tls}/server.crt" -tls-key-file "${tls}/server.key" -tls-client-ca-file "${tls}/ca.crt" \
  "$@" >/dev/null
sleep 3
[ "$(docker inspect -f '{{.State.Running}}' "${name}")" = true ] || { docker logs --tail 20 "${name}"; exit 1; }
EOF
  vlab::wait_for 60 2 "the agent on ${sw}" vlab::agent_tls_ok "${ip}" || vlab::die "the agent on ${sw} did not come back"
}

fm() { kubectl get switchfrrmigration "${NAME}" -o jsonpath="$1" 2>/dev/null || true; }
cond() { fm "{.status.conditions[?(@.type==\"$1\")].status}"; }
meta() { # FIELD prints a DEVICE_METADATA|localhost field from CONFIG_DB
  vlab::ssh "${ip}" "sonic-db-cli CONFIG_DB HGET 'DEVICE_METADATA|localhost' $1" | tr -d '\r'
}
saved_meta() { # FIELD prints it from config_db.json
  vlab::ssh "${ip}" "sudo python3 -c 'import json, sys; print(json.load(open(\"/etc/sonic/config_db.json\"))[\"DEVICE_METADATA\"][\"localhost\"].get(sys.argv[1], \"\"))' $1" | tr -d '\r'
}
# daemons prints the bgp container's supervisor programs and states.
daemons() { vlab::ssh "${ip}" "docker exec bgp supervisorctl status" 2>/dev/null | tr -d '\r' | awk '{print $1, $2}' || true; }
invocation() { vlab::ssh "${ip}" "systemctl show -p InvocationID --value $1" | tr -d '\r'; }
diagnose() {
  kubectl get switchfrrmigration "${NAME}" -o yaml >&2 || true
  vlab::ssh "${ip}" "systemctl status --no-pager bgp.service | head -20; systemctl show -p NRestarts,Result,ActiveState,SubState bgp.service; docker exec bgp vtysh -c 'show running-config'; docker exec bgp vtysh -c 'show ip route'; docker exec bgp vtysh -c 'show ipv6 route'; ip -6 route show table all | grep -v ' dev Ethernet'; docker exec bgp supervisorctl status; sonic-db-cli CONFIG_DB KEYS '*' | sort | cut -d'|' -f1 | uniq -c; sonic-db-cli CONFIG_DB HGETALL 'DEVICE_METADATA|localhost'; docker logs --tail 40 ${VLAB_AGENT_CONTAINER}" >&2 || true
  grep -i 'frr' "${VLAB_MANAGER_LOG}" | tail -n 30 >&2 || true
}

# ---- cleanup -------------------------------------------------------------

# fm_gone succeeds once the resource is gone, not when kubectl fails.
fm_gone() {
  local out
  out="$(kubectl get switchfrrmigration "${NAME}" --ignore-not-found -o name 2>/dev/null)" && [[ -z "${out}" ]]
}
bgp_running() { [[ "$(vlab::ssh "${ip}" "systemctl is-active bgp" | tr -d '\r')" == active ]]; }

# STATE_PY, run on the switch with the transaction journal directory, the
# ownership file, the host journal directory and the network journal
# directory (each may be ""), prints the agent's state the restore does not
# put back, and what is pending. "compare" lines must be the same at the
# restore as before the scenario, and before the scenario nothing may be
# pending:
# - host-journal: the host journal's files (names and contents, without its
#   lock file "lock" and the temporary .host-* files of a save). The
#   scenario writes no host resource.
# - host-pending: whether host.json holds a host transaction that is not
#   finished.
# - network-pending: the network journal records other than FRRMigration|*
#   with a pending change.
# - ownership-claims: the claims of the ownership record other than
#   FRRMigration/*. The record's generation is not compared: with SwitchConfig
#   delivery the migration itself arrives as SwitchConfig generations.
# - txn-in-flight: whether the transaction journal holds a transaction that is
#   not finished. journal.json itself changes with every generation, and the
#   directory with every watchdog pass (watchdog.json), so they are not
#   compared.
# "sha256" lines record the raw files for the log.
STATE_PY='
import hashlib, json, os, sys
txn, own, host, net = sys.argv[1:5]
def tree(d, skip):
    if not d:
        return "unset"
    if not os.path.isdir(d):
        return "absent"
    h = hashlib.sha256()
    for root, dirs, files in os.walk(d):
        dirs.sort()
        for n in sorted(files):
            if skip(n):
                continue
            p = os.path.join(root, n)
            h.update(os.path.relpath(p, d).encode() + b"\0")
            if os.path.islink(p) or not os.path.isfile(p):
                h.update(b"special")
                continue
            with open(p, "rb") as f:
                h.update(hashlib.sha256(f.read()).digest())
    return h.hexdigest()
def filesum(p):
    if not p:
        return "unset"
    if not os.path.exists(p):
        return "absent"
    with open(p, "rb") as f:
        return hashlib.sha256(f.read()).hexdigest()
claims = "unset" if not own else "absent"
if own and os.path.exists(own):
    with open(own) as f:
        c = sorted(x for x in json.load(f)["claims"] if not x.startswith("FRRMigration/"))
    claims = hashlib.sha256(json.dumps(c).encode()).hexdigest()
entry = "unset"
info = []
if txn:
    entry = "none"
    p = os.path.join(txn, "journal.json")
    if os.path.exists(p):
        with open(p) as f:
            j = json.load(f)
        e = j.get("entry")
        if e:
            entry = "in-flight:" + str(e.get("phase"))
        num = lambda g: str((g or {}).get("number", "none"))
        info.append("txn-applied-generation " + num(j.get("applied")))
        info.append("txn-failed-generation " + num((j.get("failed") or {}).get("generation")))
host_pending = "unset"
if host:
    host_pending = "none"
    p = os.path.join(host, "host.json")
    if os.path.exists(p):
        with open(p) as f:
            if json.load(f).get("pending"):
                host_pending = "pending"
net_pending = "unset"
if net:
    net_pending = "none"
    p = os.path.join(net, "network.json")
    if os.path.exists(p):
        with open(p) as f:
            ids = sorted(k for k, r in json.load(f)["records"].items()
                         if r.get("pending") and not k.startswith("FRRMigration|"))
        if ids:
            net_pending = "pending:" + ",".join(ids)
host_skip = lambda n: n == "lock" or n.startswith(".host-")
print("compare host-journal", tree(host, host_skip))
print("compare host-pending", host_pending)
print("compare network-pending", net_pending)
print("compare ownership-claims", claims)
print("compare txn-in-flight", entry)
print("sha256 txn-journal-dir", tree(txn, lambda n: n == ".lock"))
print("sha256 ownership-file", filesum(own))
print("sha256 host-journal-dir", tree(host, host_skip))
for line in info:
    print("info", line)
'
agent_state() {
  vlab::ssh "${ip}" "sudo python3 -c $(printf '%q ' "${STATE_PY}" "${txn_dir}" "${ownership_file}" "${host_dir}" "${journal_dir}")" | tr -d '\r'
}

# restore_config takes the migration's state out of the network journal and
# puts config_db.json from before the scenario back and reloads it. A
# SwitchConfig transaction in flight is first given SETTLE_WAIT to be
# confirmed or rolled back, with the agent and the watchdog running, so the
# agent is not stopped in the middle of a confirmation; the last check that
# none is in flight and the agent's stop run under the txn journal's lock, so
# none can begin in between. The agent (and a recovery the controller runs through it) and the
# rollback watchdog, its timer and a run already in progress, are stopped,
# and nothing is changed unless both are confirmed stopped and no transaction
# is in flight. The journal's records other than
# FRRMigration|* must be those of the backup, and the agent state STATE_PY
# compares must be as before the scenario: another resource that wrote to the
# switch during the scenario would no longer match the configuration put
# back, and the restore refuses and names what changed. The backup's
# network.json and frr-migration directory then replace the journal's, which
# takes out only the FRRMigration|* records and the migration's storage; the
# txn journal and the ownership record are not touched. The script on the
# switch ignores SIGHUP and SIGPIPE, so a dropped ssh session does not end it
# in the middle of "config reload", and restarts the watchdog's timer when it
# exits, also after a failure. The backups are removed only after the reload
# succeeded. Exits 0 when restored, 2 if it refused before changing
# anything, 1 if a step after that failed (the backups stay), 3 if it
# restored and removed the backups but could not start the watchdog's timer
# again, and, also refused before changing anything, 4 if a transaction did
# not settle with the agent running (the agent still runs) and 5 if one is in
# the journal after the agent stopped.
restore_config() {
  vlab::ssh "${ip}" "sudo bash -s -- $(printf '%q ' "${VLAB_AGENT_CONTAINER}" "${BACKUP}" "${JOURNAL_BACKUP}" "${journal_dir}" "${STATE_PY}" "${state_before}" "${txn_dir}" "${ownership_file}" "${host_dir}" "${SETTLE_WAIT}")" <<'EOF'
trap '' HUP PIPE
# The whole script is read before it runs: a dropped session cannot cut it.
main() {
  set -u
  local name="$1" backup="$2" jbackup="$3" journal="$4" state_py="$5" state_before="$6" txn="$7" own="$8" host="$9" settle_wait="${10}"
  # Global: the EXIT trap reads them.
  unit=sonic-operator-host-recovery timer="" restored=""
  # On exit, also after a failure: the timer runs again if this script
  # stopped it. Exit 3 only after a restore that succeeded; a failure keeps
  # its own exit code and message.
  on_exit() {
    local rc=$?
    if [ -n "${timer}" ] && ! systemctl start "${unit}.timer"; then
      if [ -n "${restored}" ]; then
        echo "the configuration was restored and the backups removed, but ${unit}.timer did not start again; start it by hand" >&2
        exit 3
      fi
      echo "${unit}.timer did not start again; start it by hand" >&2
    fi
    exit "${rc}"
  }
  trap on_exit EXIT
  # in_flight prints the phase of a SwitchConfig transaction that is not
  # finished and returns 0, returns 1 if there is none, and 2 if the txn
  # journal cannot be read: that is never taken as "none".
  in_flight() {
    [ -n "${txn}" ] || return 1
    local out
    if ! out="$(python3 -c "${state_py}" "${txn}" "" "" "")"; then
      echo "cannot read the txn journal in ${txn}" >&2
      return 2
    fi
    out="$(sed -n 's/^compare txn-in-flight in-flight:\(.*\)/\1/p' <<<"${out}")"
    [ -n "${out}" ] || return 1
    echo "${out}"
  }
  # settle UNTIL waits until no transaction is in flight, up to SECONDS
  # UNTIL. Returns 0 once none is, 1 at UNTIL, 2 if the journal cannot be
  # read.
  settle() {
    local st
    while :; do
      st=0
      in_flight >/dev/null || st=$?
      case "${st}" in
      1) return 0 ;;
      2) return 2 ;;
      esac
      [ "${SECONDS}" -lt "$1" ] || return 1
      sleep 2
    done
  }
  # refuse_running and refuse_stopped refuse with their own exit codes, so
  # the cleanup can name what is left: 4 with the agent still running (with
  # the scenario's flags), 5 with the agent stopped and a transaction left
  # in the journal. Nothing was restored either way.
  refuse_running() {
    echo "$1; the agent and the watchdog keep running; nothing was stopped or restored" >&2
    exit 4
  }
  refuse_stopped() {
    echo "$1; the agent is stopped and the watchdog keeps running; nothing was restored" >&2
    exit 5
  }
  # Stop the agent only between transactions. A SwitchConfig transaction in
  # flight, for example the generation the manager delivers once the
  # resource is gone, gets until the deadline to be confirmed and cleared or
  # rolled back, with the agent and the watchdog running: the agent is not
  # stopped in the middle of a confirmation. The "no entry" check and the
  # stop then run under the txn journal's lock (.lock, which the engine
  # flocks around every journal write and the directory is bind-mounted at
  # the same path), so the agent cannot begin a new transaction between
  # them; one blocked on the lock dies with the agent before it wrote one.
  local until=$((SECONDS + settle_wait)) st phase lk=""
  while :; do
    st=0
    settle "${until}" || st=$?
    case "${st}" in
    1) refuse_running "a SwitchConfig transaction is still in flight ($(in_flight)) after ${settle_wait}s" ;;
    2) refuse_running "the txn journal cannot be read" ;;
    esac
    if [ -n "${txn}" ]; then
      exec {lk}>>"${txn}/.lock" || refuse_running "cannot open ${txn}/.lock"
      flock -w 30 "${lk}" || refuse_running "the txn journal lock ${txn}/.lock was not free within 30s"
    fi
    st=0
    phase="$(in_flight)" || st=$?
    case "${st}" in
    1) break ;;
    2) refuse_running "the txn journal cannot be read" ;;
    esac
    # A transaction began between the wait and the lock: wait again.
    if [ -n "${lk}" ]; then
      exec {lk}>&-
      lk=""
    fi
    [ "${SECONDS}" -lt "${until}" ] || refuse_running "a SwitchConfig transaction is still in flight (${phase}) after ${settle_wait}s"
  done
  if ! docker stop "${name}" >/dev/null; then
    echo "cannot stop the agent container ${name}; nothing was restored" >&2
    exit 2
  fi
  if [ "$(docker inspect -f '{{.State.Running}}' "${name}")" != false ]; then
    echo "the agent container ${name} still runs; nothing was restored" >&2
    exit 2
  fi
  if [ -n "${lk}" ]; then
    exec {lk}>&-
  fi
  # Nothing can have begun under the lock; check again all the same, and
  # give the watchdog, which still runs, time to roll back whatever is there.
  st=0
  settle $((SECONDS + settle_wait)) || st=$?
  case "${st}" in
  1) refuse_stopped "a SwitchConfig transaction is in flight ($(in_flight)) after the agent stopped, still after ${settle_wait}s" ;;
  2) refuse_stopped "the txn journal cannot be read" ;;
  esac
  python3 -c "${state_py}" "${txn}" "" "" "" | sed -n 's/^info /transactions settled: /p' >&2
  if systemctl is-active --quiet "${unit}.timer"; then
    systemctl stop "${unit}.timer" || { echo "cannot stop ${unit}.timer; nothing was restored" >&2; exit 2; }
    timer=yes
  fi
  # A recovery run already in progress: let it finish (its own start timeout
  # is 45s). It is never stopped: a recovery cut short could leave the switch
  # half rolled back.
  local i
  for i in $(seq 60); do
    case "$(systemctl is-active "${unit}.service")" in
    active | activating | deactivating | reloading | refreshing) sleep 1 ;;
    *) break ;;
    esac
  done
  case "$(systemctl is-active "${unit}.service")" in
  active | activating | deactivating | reloading | refreshing)
    echo "${unit}.service still runs after 60s; nothing was restored" >&2
    exit 2
    ;;
  esac
  # The agent state the restore does not put back must be as before.
  local state_now changed
  if ! state_now="$(python3 -c "${state_py}" "${txn}" "${own}" "${host}" "${journal}")"; then
    echo "cannot read the agent's transaction journal, ownership record or host journal; nothing was restored" >&2
    exit 2
  fi
  changed="$(diff <(grep '^compare ' <<<"${state_before}") <(grep '^compare ' <<<"${state_now}") | sed -n 's/^> compare \([^ ]*\) \(.*\)/\1 (now \2)/p' | paste -sd' ')"
  if [ -n "${changed}" ]; then
    echo "changed during the scenario: ${changed}; nothing was restored" >&2
    exit 2
  fi
  # Only the FRRMigration|* records may differ from the backup's.
  if ! python3 - "${journal}" "${jbackup}" <<'PY'
import json, os, sys
journal, jbackup = sys.argv[1], sys.argv[2]
def records(d):
    p = os.path.join(d, "network.json")
    if not os.path.exists(p):
        return {}
    with open(p) as f:
        return {k: v for k, v in json.load(f)["records"].items() if not k.startswith("FRRMigration|")}
before = {} if os.path.exists(jbackup + ".absent") else records(jbackup)
now = records(journal)
if now != before:
    changed = sorted(k for k in now.keys() | before.keys() if now.get(k) != before.get(k))
    sys.exit("network journal records other than FRRMigration|* changed during the scenario: " + " ".join(changed))
PY
  then
    echo "the network journal in ${journal} is not restored; nothing was restored" >&2
    exit 2
  fi
  restore_journal() {
    rm -f "${journal}/network.json.tmp" &&
      if [ -e "${jbackup}.absent" ]; then
        rm -rf "${journal}/network.json" "${journal}/frr-migration" &&
          # Gone before the scenario: remove it unless something else lives there.
          if [ -z "$(find "${journal}" -mindepth 1 -maxdepth 1 ! -name .lock 2>/dev/null)" ]; then rm -rf "${journal}"; fi
      else
        if [ -e "${jbackup}/network.json" ]; then
          cp -a "${jbackup}/network.json" "${journal}/network.json.tmp" && mv -f "${journal}/network.json.tmp" "${journal}/network.json"
        else
          rm -f "${journal}/network.json"
        fi &&
          rm -rf "${journal}/frr-migration" &&
          if [ -e "${jbackup}/frr-migration" ]; then cp -a "${jbackup}/frr-migration" "${journal}/frr-migration"; fi
      fi && sync
  }
  if restore_journal && cp "${backup}" /etc/sonic/config_db.json && config reload -y >/dev/null 2>&1; then
    rm -rf "${backup}" "${jbackup}" "${jbackup}.absent"
    restored=yes
  else
    echo "restoring the network journal or reloading the configuration failed; the backups stay in ${backup} and ${jbackup}" >&2
    exit 1
  fi
}
main "$@"
EOF
}

# The IPv6 addresses and routes of eth0 and of the VM's interfaces that are
# not SONiC's, saved on the switch before the scenario changes them, as lines
# "addr DEV ARGS..." and "route DEV ROUTE..." for ip -6 addr/route add.
# Link-local and temporary addresses and the local and anycast routes the
# kernel derives from addresses are left out; lifetimes are the remaining
# ones, and nexthop object ids are dropped. State from router advertisements
# is left out too: SLAAC addresses (flag dynamic) and routes with proto ra or
# an expiry. The kernel adds them again with the next advertisement, and one
# added by hand would stay after the advertisements stop. A route through a
# gateway the kernel no longer takes as on-link is added with onlink.
ipv6_snapshot() {
  vlab::ssh "${ip}" "sudo bash -s -- $(printf '%q' "${IPV6_STATE}")" <<'EOS'
set -eu
out="$1"
: >"${out}.tmp"
for d in /sys/class/net/*; do
  n="${d##*/}"
  case "${n}" in
  lo | docker0 | Bridge | dummy | sr0 | Ethernet* | Vlan* | PortChannel* | Loopback* | pimreg* | vrf*) continue ;;
  esac
  ip -6 -o addr show dev "${n}" | awk -v n="${n}" '{
    a = $4; scope = ""; flags = ""; valid = "forever"; pref = "forever"; skip = 0
    for (i = 5; i <= NF; i++) {
      if ($i == "scope") { scope = $(i + 1); i++ }
      else if ($i == "valid_lft") { valid = $(i + 1); i++ }
      else if ($i == "preferred_lft") { pref = $(i + 1); i++ }
      else if ($i == "mngtmpaddr" || $i == "noprefixroute" || $i == "nodad" || $i == "home") flags = flags " " $i
      else if ($i == "temporary" || $i == "dadfailed" || $i == "dynamic") skip = 1
    }
    if (skip || scope == "link" || scope == "host") next
    sub(/sec$/, "", valid); sub(/sec$/, "", pref)
    print "addr", n, a, "scope", scope flags, "valid_lft", valid, "preferred_lft", pref
  }' >>"${out}.tmp"
  ip -6 route show table all dev "${n}" |
    grep -Ev ' proto ra( |$)| expires [0-9]+sec' |
    sed -E 's/ nhid [0-9]+//; s/ (linkdown|rt_offload_failed|rt_offload|offload|rt_trap|trap)( |$)/\2/g; s/ +$//' |
    awk -v n="${n}" '/^[^ \t]/ && $1 != "local" && $1 != "anycast" && $1 != "cache" {print "route", n, $0}' >>"${out}.tmp"
done
mv "${out}.tmp" "${out}"
cat "${out}"
EOS
}

# ipv6_replay adds what the snapshot holds and the switch lacks, and fails
# unless every address and route of the snapshot is back.
ipv6_replay() {
  vlab::ssh "${ip}" "sudo bash -s -- $(printf '%q' "${IPV6_STATE}")" <<'EOS'
set -u
state="$1"
# Routes are compared without onlink (see replay) and without the ones from
# router advertisements, which the snapshot leaves out.
norm() {
  ip -6 route show table all dev "$1" |
    grep -Ev ' proto ra( |$)| expires [0-9]+sec' |
    sed -E 's/ expires [0-9]+sec//; s/ nhid [0-9]+//; s/ (linkdown|rt_offload_failed|rt_offload|offload|rt_trap|trap|onlink)( |$)/\2/g; s/ +$//'
}
unonlink() { sed -E 's/ onlink( |$)/\1/g' <<<"$1"; }
has_addr() { ip -6 -o addr show dev "$1" | awk '{print $4}' | grep -qxF -- "$2"; }
# The kernel adds the link-local routes of an interface whose IPv6 was turned
# on again; give it a moment before adding anything by hand.
sleep 3
# The saved arguments are split on purpose.
replay() {
  while read -r kind dev rest; do
    case "${kind}" in
    addr) has_addr "${dev}" "${rest%% *}" || ip -6 addr add ${rest} dev "${dev}" 2>/dev/null ;;
    route)
      case " ${rest} " in *" proto ra "*) continue ;; esac
      norm "${dev}" | grep -qxF -- "$(unonlink "${rest}")" && continue
      ip -6 route add ${rest} dev "${dev}" 2>/dev/null && continue
      # A route without a gateway whose prefix and metric another interface
      # also has (multicast ff00::/8 table local is on every interface): add
      # refuses it (File exists), append adds it next to the other one.
      case " ${rest} " in
      *" via "*) ;;
      *) ip -6 route append ${rest} dev "${dev}" 2>/dev/null && continue ;;
      esac
      # The lab's static default route via 2001:db8::1 was added while the
      # kernel took its gateway as on-link; now it refuses it without onlink.
      case " ${rest} " in
      *" via "*" onlink "*) ;;
      *" via "*) ip -6 route add ${rest} onlink dev "${dev}" 2>/dev/null && echo "added with onlink: route ${rest} on ${dev}" >&2 ;;
      esac
      ;;
    esac
  done <"${state}"
}
# Twice: a route through a gateway needs the route to the gateway first.
replay
replay
# check [REPORT] fails if anything of the snapshot is missing, and with
# REPORT names it.
check() {
  local missing=0
  while read -r kind dev rest; do
    case "${kind}" in
    addr) has_addr "${dev}" "${rest%% *}" || { [ -z "${1:-}" ] || echo "not restored: address ${rest%% *} on ${dev}" >&2; missing=1; } ;;
    route)
      case " ${rest} " in *" proto ra "*) continue ;; esac
      norm "${dev}" | grep -qxF -- "$(unonlink "${rest}")" || { [ -z "${1:-}" ] || echo "not restored: route ${rest} on ${dev}" >&2; missing=1; }
      ;;
    esac
  done <"${state}"
  return "${missing}"
}
# The kernel adds the routes of an interface (proto kernel) back on its own
# once its IPv6 and link are up, maybe a moment later: replay and check again
# for up to 15s before anything is reported missing.
missing=0
for i in 1 2 3; do
  check && break
  sleep 5
  replay
done
check report || missing=1
if [ "${missing}" = 0 ]; then
  rm -f "${state}"
else
  echo "the snapshot stays in ${state}" >&2
fi
exit "${missing}"
EOS
}

stripped=""
state_before=""
restarted=""
eth0_changed=""
eth0_ra_pinfo=""
extra_ifs=""
docker0_multicast=""
# creport MESSAGE: one line of the cleanup report, written as the cleanup
# goes, to the log and to CLEANUP_REPORT. run.sh prints the report if it
# kills the scenario in its cleanup: the last line then names the step that
# did not finish.
creport() {
  vlab::log "cleanup: $*" 2>/dev/null
  printf '[%s] %s\n' "$(date -u +%H:%M:%S)" "$*" >>"${CLEANUP_REPORT}" 2>/dev/null
}
# left MESSAGE: what the cleanup leaves on the switch, and the manual step.
# A LEFT ON line makes run.sh start no further scenario, and the scenario
# exits VLAB_UNCLEAN_CODE.
unclean=""
left() {
  unclean=yes
  creport "LEFT ON ${sw}: $*"
}
cleanup() {
  local rc=$?
  set +e
  # A further signal does not cut the cleanup short; run.sh kills it after
  # the grace of the header line.
  trap '' TERM INT HUP PIPE
  creport "started (scenario exit ${rc})"
  ((rc == 0)) || diagnose
  local frozen=""
  if ! fm_gone; then
    creport "deleting SwitchFRRMigration ${NAME}: started"
    kubectl delete switchfrrmigration "${NAME}" --wait=false >/dev/null
    if vlab::wait_for 180 5 "SwitchFRRMigration ${NAME} deleted" fm_gone; then
      creport "deleting SwitchFRRMigration ${NAME}: done"
    else
      creport "deleting SwitchFRRMigration ${NAME}: FAILED, it is still present (a pending recovery keeps its finalizer)"
      if [[ -n "${stripped}" ]]; then
        left "the configuration, the network journal and the agent (with frr-migration in its write ceiling) are as the scenario left them; the backups stay in ${BACKUP} and ${JOURNAL_BACKUP}. Manual step: once the recovery finished and SwitchFRRMigration ${NAME} is gone, restore as for a failed restore below"
      else
        left "SwitchFRRMigration ${NAME} is still present; the switch's configuration and journals were not changed by the scenario. Manual step: once its recovery finished, check that it is gone (kubectl get switchfrrmigration ${NAME})"
      fi
      frozen=yes
      rc=1
    fi
  fi
  if [[ -z "${stripped}" ]]; then
    creport "nothing to restore: the configuration and the journals of ${sw} were not changed"
  elif [[ -z "${frozen}" ]]; then
    creport "restore (stop the agent and the watchdog, remove the migration from the network journal, reload config_db.json from before the scenario): started"
    local restore_rc=0
    restore_config || restore_rc=$?
    case "${restore_rc}" in
    0 | 3)
      if ((restore_rc == 0)); then
        creport "restore: done"
      else
        creport "restore: done, the backups are removed, but sonic-operator-host-recovery.timer did not start again"
        left "sonic-operator-host-recovery.timer is stopped. Manual step: sudo systemctl start sonic-operator-host-recovery.timer"
        rc=1
      fi
      # The reload applies the saved DEVICE_METADATA hostname to the VM; keep
      # the VM's own name, as the lab deployed it.
      if vlab::ssh "${ip}" "echo ${vm_hostname} | sudo tee /etc/hostname >/dev/null && sudo hostname ${vm_hostname}"; then
        creport "VM hostname ${vm_hostname}: restored"
      else
        creport "VM hostname ${vm_hostname}: FAILED"
        left "the VM hostname may be the one of DEVICE_METADATA. Manual step: echo ${vm_hostname} | sudo tee /etc/hostname; sudo hostname ${vm_hostname}"
        rc=1
      fi
      if vlab::wait_for 300 10 "bgp on ${sw}" bgp_running; then
        creport "bgp: running"
      else
        creport "bgp: FAILED, does not run after the reload"
        rc=1
      fi
      ;;
    *)
      # The scenario changes nothing more on the switch's configuration, its
      # journals or the agent: the agent would act on a configuration that
      # is not the one its journals describe. The watchdog's timer runs again
      # if it was running, and may still roll back a pending transaction.
      frozen=yes
      rc=1
      if ((restore_rc == 4)); then
        creport "restore: REFUSED before it stopped anything: a SwitchConfig transaction did not settle (reason above)"
        left "the agent container ${VLAB_AGENT_CONTAINER} still runs with the scenario's flags: -write-ceiling with frr-migration and -sonic-container-socket. The SwitchFRRMigration is gone, but the switch still runs the migrated FRR configuration, and the backups stay in ${BACKUP} and ${JOURNAL_BACKUP}. Manual steps on the switch: wait until ${txn_dir}/journal.json has no \"entry\" (or find out why it stays), then stop the agent and sonic-operator-host-recovery.timer and follow the steps below"
      elif ((restore_rc == 5)); then
        creport "restore: REFUSED after it stopped the agent: a SwitchConfig transaction is in the journal (reason above)"
        left "the agent container ${VLAB_AGENT_CONTAINER} is stopped and ${txn_dir}/journal.json has a transaction in flight. Manual step first: make sure ${txn_dir}/journal.json has no \"entry\" (let sonic-operator-host-recovery roll it back) before copying any backup or starting the timer; then follow the steps below"
      fi
      if ((restore_rc == 2 || restore_rc == 4 || restore_rc == 5)); then
        creport "restore: REFUSED before it changed anything (reason above)"
      else
        creport "restore: FAILED partway or its ssh session ended (exit ${restore_rc}); the switch may be half restored"
      fi
      left "the agent container ${VLAB_AGENT_CONTAINER} stays stopped (or as the restore found it), the backups stay in ${BACKUP} and ${JOURNAL_BACKUP}, and config_db.json and the network journal ${journal_dir} are as the restore left them. Manual steps on the switch, with the agent and sonic-operator-host-recovery.timer stopped and no recovery running: check that ${journal_dir}/network.json differs from ${JOURNAL_BACKUP}/network.json only in FRRMigration|* records; copy that network.json and ${JOURNAL_BACKUP}/frr-migration back (or remove both from ${journal_dir} if ${JOURNAL_BACKUP}.absent exists); copy ${BACKUP} to /etc/sonic/config_db.json; run 'sudo config reload -y'; set the VM hostname back with 'echo ${vm_hostname} | sudo tee /etc/hostname; sudo hostname ${vm_hostname}'; remove the backups; start sonic-operator-host-recovery.timer; redeploy the agent with redeploy_agent.sh"
      ;;
    esac
  fi
  # A transaction cut short and rolled back on its deadline latches its
  # generation: the agent refuses that generation from then on, also in the
  # scenarios after this one.
  if [[ -n "${txn_dir}" && -n "${state_before}" ]]; then
    local failed_before failed_now
    failed_before="$(sed -n 's/^info txn-failed-generation //p' <<<"${state_before}")"
    if failed_now="$(agent_state | sed -n 's/^info txn-failed-generation //p')" && [[ -n "${failed_now}" ]]; then
      if [[ "${failed_now}" != "${failed_before}" ]]; then
        creport "SwitchConfig failed generation: ${failed_now} (was ${failed_before:-none})"
        left "the txn journal ${txn_dir}/journal.json latched SwitchConfig generation ${failed_now} as failed during the scenario (before: ${failed_before:-none}); the agent refuses that generation until a newer one is delivered. Manual step: check the SwitchConfig's status and the agent log for why it failed before the next scenario"
        rc=1
      else
        creport "SwitchConfig failed generation: unchanged (${failed_now})"
      fi
    else
      creport "SwitchConfig failed generation: cannot be read"
      left "the txn journal ${txn_dir}/journal.json could not be read after the cleanup. Manual step: check it for a \"failed\" generation latched during the scenario"
      rc=1
    fi
  fi
  if [[ -n "${eth0_changed}" ]]; then
    if vlab::ssh "${ip}" "sudo sysctl -qw net.ipv6.conf.eth0.accept_ra_pinfo=${eth0_ra_pinfo:-1}"; then
      creport "eth0 accept_ra_pinfo ${eth0_ra_pinfo:-1}: restored"
    else
      creport "eth0 accept_ra_pinfo: FAILED"
      left "Manual step: sudo sysctl -w net.ipv6.conf.eth0.accept_ra_pinfo=${eth0_ra_pinfo:-1}"
      rc=1
    fi
  fi
  if [[ -n "${docker0_multicast}" ]]; then
    # append, not replace: every interface has a route multicast ff00::/8
    # table local metric 256, and an IPv6 replace takes the first of them
    # whatever its device, so it moved eth0's to docker0; add refuses one
    # with the same prefix and metric (File exists).
    if vlab::ssh "${ip}" "ip -6 route show table local dev docker0 | grep -q '^multicast ff00::/8' || sudo ip -6 route append multicast ff00::/8 dev docker0 table local proto kernel metric 256"; then
      creport "docker0 IPv6 multicast route: restored"
    else
      creport "docker0 IPv6 multicast route: FAILED"
      left "Manual step: sudo ip -6 route append multicast ff00::/8 dev docker0 table local proto kernel metric 256"
      rc=1
    fi
  fi
  for n in ${extra_ifs}; do
    if vlab::ssh "${ip}" "echo 0 | sudo tee /proc/sys/net/ipv6/conf/${n}/disable_ipv6 >/dev/null"; then
      creport "IPv6 on ${n}: on again"
    else
      creport "IPv6 on ${n}: FAILED"
      left "Manual step: echo 0 | sudo tee /proc/sys/net/ipv6/conf/${n}/disable_ipv6"
      rc=1
    fi
  done
  if [[ -n "${eth0_changed}" ]]; then
    creport "IPv6 addresses and routes from ${IPV6_STATE}: started"
    if ipv6_replay; then
      creport "IPv6 addresses and routes: restored"
    else
      creport "IPv6 addresses and routes: FAILED, not all restored (see above)"
      left "the snapshot stays in ${IPV6_STATE}. Manual step: add what is missing by hand, then remove ${IPV6_STATE}"
      rc=1
    fi
  fi
  # restore_config stopped the agent. A switch frozen because the resource
  # stayed keeps the agent its pending recovery needs; one frozen because the
  # restore failed keeps it stopped.
  if [[ -z "${frozen}" && (-n "${restarted}" || -n "${stripped}") ]]; then
    creport "agent restart with its own flags: started"
    if (restart_agent "${agent_args[@]}"); then
      creport "agent restart: done"
    else
      creport "agent restart: FAILED"
      left "Manual step: redeploy the agent with redeploy_agent.sh"
      rc=1
    fi
  fi
  if [[ -n "${unclean}" ]]; then
    rc="${VLAB_UNCLEAN_CODE}"
  fi
  creport "finished (exit ${rc})"
  exit "${rc}"
}
trap cleanup EXIT

# ---- 1. empty routing ------------------------------------------------------

# Backups an earlier run kept because it could not restore them are not
# overwritten. Checked before anything changes on the switch, including the
# save of the running configuration below.
backup_files=("${BACKUP}" "${JOURNAL_BACKUP}" "${JOURNAL_BACKUP}.absent" "${IPV6_STATE}")
leftovers="$(vlab::ssh "${ip}" "sudo bash -s -- $(printf '%q ' "${backup_files[@]}")" <<'EOF'
for f in "$@"; do
  if [ -e "${f}" ]; then echo "${f}"; fi
done
EOF
)" || vlab::die "${sw}: cannot check for backups left by an earlier run"
leftovers="$(tr -d '\r' <<<"${leftovers}" | paste -sd' ')"
[[ -z "${leftovers}" ]] ||
  vlab::die "${sw}: ${leftovers} left from an earlier run that could not restore it; restore the switch from them (see that run's log) or remove them first"
# The agent state the restore compares with (see STATE_PY), also before the
# save below. A pending transaction (SwitchConfig, host or network) would be
# rolled back or confirmed while the scenario runs, and the save below would
# save it unconfirmed: not started then.
state_before="$(agent_state)" && grep -q '^compare txn-in-flight ' <<<"${state_before}" ||
  vlab::die "${sw}: cannot read the agent's transaction journal, ownership record and host journal"
vlab::log "agent state of ${sw} before the scenario:"
while read -r line; do vlab::log "  ${line}"; done <<<"${state_before}"
pending="$(grep -E '^compare (txn-in-flight in-flight|host-pending pending|network-pending pending)' <<<"${state_before}" | cut -d' ' -f2- | paste -sd';' || true)"
[[ -z "${pending}" ]] ||
  vlab::die "${sw}: a transaction is pending (${pending}); not starting"
vlab::sync_saved_config "${ip}"
vm_hostname="$(vlab::ssh "${ip}" hostname | tr -d '\r')"
[[ "${vm_hostname}" =~ ^[A-Za-z0-9.-]+$ ]] || vlab::die "${sw}: unexpected hostname ${vm_hostname}"
# On failure the script removes what it created (nothing existed before, see
# above), so that a re-run does not take a partial backup for one an earlier
# run could not restore.
vlab::ssh "${ip}" "sudo bash -s -- $(printf '%q ' "${BACKUP}" "${JOURNAL_BACKUP}" "${journal_dir}")" <<'EOF' ||
set -eu
backup="$1" jbackup="$2" journal="$3"
for f in "${backup}" "${jbackup}" "${jbackup}.absent"; do
  if [ -e "${f}" ]; then
    echo "${f} appeared since the check" >&2
    exit 1
  fi
done
trap 'rm -rf "${backup}" "${jbackup}" "${jbackup}.absent"' EXIT
cp /etc/sonic/config_db.json "${backup}"
if [ -d "${journal}" ]; then
  cp -a "${journal}" "${jbackup}"
else
  touch "${jbackup}.absent"
fi
trap - EXIT
EOF
  vlab::die "${sw}: cannot back up config_db.json and the network journal; nothing was changed and no backup is left"
stripped=yes
vlab::log "1. removing the routing configuration of ${sw}"
# The tables and DEVICE_METADATA fields SwitchFRRMigration's preflight
# refuses (internal/agent/sonic/network_frr_migration.go,
# frrMigrationEmptyDB), and BGP_DEVICE_GLOBAL|STATE with exactly its defaults.
# DEVICE_METADATA's hostname is set to the system hostname, which FRR also
# reports.
vlab::ssh "${ip}" "sudo python3 -" <<'EOF'
import socket
from swsscommon.swsscommon import ConfigDBConnector
db = ConfigDBConnector()
db.connect()
prefixes = ("BGP", "BFD", "OSPF", "ISIS", "PIM", "IGMP", "MROUTE", "STATIC_ROUTE", "VRF", "VNET", "VXLAN", "EVPN",
            "SRV6", "SEGMENT_ROUTING", "ROUTE", "PREFIX", "AS_PATH", "COMMUNITY", "EXTENDED_COMMUNITY",
            "REDISTRIBUTE", "POLICY", "TUNNEL", "INTERFACE", "LOOPBACK_INTERFACE", "VLAN_INTERFACE",
            "PORTCHANNEL_INTERFACE", "VLAN_SUB_INTERFACE", "MGMT_VRF_CONFIG", "WARM_RESTART")
removed = []
for table in sorted(db.get_config().keys()):
    if table.startswith(prefixes):
        db.delete_table(table)
        removed.append(table)
db.set_entry("BGP_DEVICE_GLOBAL", "STATE", {"idf_isolation_state": "unisolated", "tsa_enabled": "false", "wcmp_enabled": "false"})
meta = db.get_entry("DEVICE_METADATA", "localhost")
for field in ("bgp_asn", "type", "subtype", "peer_switch", "deployment_id", "region", "cloudtype", "nexthop_group"):
    meta.pop(field, None)
if meta.get("default_bgp_status") not in (None, "up", "down"):
    meta.pop("default_bgp_status")
# FRR reports the system hostname next to DEVICE_METADATA's, and preflight
# accepts only DEVICE_METADATA's. The lab image keeps "sonic" there while the
# VM is named after the switch.
meta["hostname"] = socket.gethostname()
db.set_entry("DEVICE_METADATA", "localhost", meta)
if db.get_entry("SYSTEM_DEFAULTS", "software_bfd"):
    db.mod_entry("SYSTEM_DEFAULTS", "software_bfd", {"status": "disabled"})
print("removed tables:", " ".join(removed))
EOF
vlab::log "1. removing the QEMU network's site-local IPv6 prefix and static IPv6 default route from eth0"
eth0_ra_pinfo="$(vlab::ssh "${ip}" "cat /proc/sys/net/ipv6/conf/eth0/accept_ra_pinfo" | tr -d '\r')"
[[ "${eth0_ra_pinfo}" =~ ^[0-9]+$ ]] || vlab::die "${sw}: cannot read eth0's accept_ra_pinfo"
vlab::log "IPv6 addresses and routes of ${sw} before the scenario (eth0 accept_ra_pinfo ${eth0_ra_pinfo}):"
ipv6_snapshot | tr -d '\r' >&2 || vlab::die "${sw}: cannot save its IPv6 addresses and routes"
eth0_changed=yes
vlab::ssh "${ip}" "sudo bash -s" <<'EOS'
set -eu
# No prefix from router advertisements: neither the SLAAC address nor the
# on-link route.
sysctl -qw net.ipv6.conf.eth0.accept_ra_pinfo=0
ip -6 addr flush dev eth0 scope site
ip -6 route show dev eth0 | awk '$1 ~ /^fe[c-f]/ {print $1}' | while read -r p; do
  ip -6 route del "${p}" dev eth0
done
ip -6 route show default dev eth0 | grep -v ' proto ra ' | awk '{print $3}' | while read -r gw; do
  ip -6 route del default via "${gw}" dev eth0
done
EOS
# Interfaces of the lab VM that are not SONiC's (eth1 of the VM's network)
# carry IPv6 link-local routes the preflight refuses: IPv6 off on them for the
# scenario.
extra_ifs="$(vlab::ssh "${ip}" "sudo bash -s" <<'EOS'
set -eu
for d in /sys/class/net/*; do
  n="${d##*/}"
  case "${n}" in
  lo | eth0 | docker0 | Bridge | dummy | sr0 | Ethernet* | Vlan* | PortChannel* | Loopback* | pimreg* | vrf*) continue ;;
  esac
  f="/proc/sys/net/ipv6/conf/${n}/disable_ipv6"
  [ -w "${f}" ] && [ "$(cat "${f}")" = 0 ] || continue
  echo 1 >"${f}"
  echo "${n}"
done
EOS
)"
extra_ifs="$(tr -d '\r' <<<"${extra_ifs}" | paste -sd' ')"
# docker0's IPv6 multicast route is not on the preflight's docker0 allowlist
# (fd00::/80 only); the bridge has no member. Removed for the scenario.
if vlab::ssh "${ip}" "ip -6 route show table local dev docker0 | grep -q '^multicast ff00::/8'"; then
  vlab::ssh "${ip}" "sudo ip -6 route del multicast ff00::/8 dev docker0 table local"
  docker0_multicast=yes
fi
vlab::log "IPv6 off for the scenario on: ${extra_ifs:-none}"
vlab::ssh "${ip}" "sudo systemctl restart bgp.service"
bgp_traditional() {
  local d
  d="$(daemons)"
  grep -qx 'bgpcfgd RUNNING' <<<"${d}"
}
vlab::wait_for 180 5 "bgp with bgpcfgd on ${sw}" bgp_traditional || vlab::die "bgp does not run bgpcfgd after the restart"
# SONiC's units allow three starts in 20 minutes (StartLimitBurst=3). The
# scenario's own restart above must not use up the migrations' starts.
vlab::ssh "${ip}" "sudo systemctl reset-failed bgp.service"

# ---- 2. agent with container access ---------------------------------------

vlab::log "2. restarting the agent with frr-migration and -sonic-container-socket"
restarted=yes
restart_agent "${frr_args[@]}"

# ---- 3. and 4. migrations --------------------------------------------------

# migrate MODE WANT_CONFIG WANT_MODE CFGD migrates the switch to MODE with a
# fresh approval and checks the result.
migrate() {
  local mode="$1" want_cfg="$2" want_mode="$3" cfgd="$4" digest bgp_before swss_before syncd_before
  eligible() {
    [[ "$(fm '{.status.observed.mode}')" == "${mode}" && "$(fm '{.status.observed.preflightEligible}')" == true &&
      "$(fm '{.status.observed.adoptionDigest}')" =~ ^[0-9a-f]{64}$ ]]
  }
  vlab::wait_for 300 5 "an eligible ${mode} preview" eligible ||
    vlab::die "no eligible ${mode} preview: $(fm '{.status.observed}')"
  digest="$(fm '{.status.observed.adoptionDigest}')"
  bgp_before="$(invocation bgp.service)"
  swss_before="$(invocation swss.service)"
  syncd_before="$(invocation syncd.service)"
  vlab::log "approving ${mode} (${digest})"
  kubectl patch switchfrrmigration "${NAME}" --type=merge -p "{\"spec\":{\"approvedDigest\":\"${digest}\"}}" >/dev/null
  ready() { [[ "$(cond Ready)" == True && "$(fm '{.status.conditions[?(@.type=="Ready")].observedGeneration}')" == "$(fm '{.metadata.generation}')" ]]; }
  vlab::wait_for 600 5 "${mode} Ready" ready || vlab::die "${mode} not Ready: $(fm '{.status.conditions}')"
  [[ "$(meta frr_mgmt_framework_config)" == "${want_cfg}" && "$(meta docker_routing_config_mode)" == "${want_mode}" ]] ||
    vlab::die "CONFIG_DB: frr_mgmt_framework_config=$(meta frr_mgmt_framework_config) docker_routing_config_mode=$(meta docker_routing_config_mode), want ${want_cfg}/${want_mode}"
  [[ "$(saved_meta frr_mgmt_framework_config)" == "${want_cfg}" && "$(saved_meta docker_routing_config_mode)" == "${want_mode}" ]] ||
    vlab::die "config_db.json does not carry ${want_cfg}/${want_mode}"
  local d
  d="$(daemons)"
  grep -qx "${cfgd} RUNNING" <<<"${d}" || vlab::die "${cfgd} does not run in bgp: ${d}"
  [[ "$(invocation bgp.service)" != "${bgp_before}" ]] || vlab::die "bgp.service was not restarted"
  [[ "$(invocation swss.service)" == "${swss_before}" && "$(invocation syncd.service)" == "${syncd_before}" ]] ||
    vlab::die "swss or syncd was restarted"
  vlab::log "${sw} runs ${mode} (${cfgd}, ${want_cfg}/${want_mode})"
}

vlab::log "3. Traditional -> Unified"
kubectl apply -f - >/dev/null <<EOF
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchFRRMigration
metadata:
  name: ${NAME}
spec:
  switchRef:
    name: ${sw}
  managementPolicy: Manage
  mode: Unified
EOF
approval_required() { [[ "$(fm '{.status.conditions[?(@.reason=="ApprovalRequired")].reason}')" == *ApprovalRequired* ]]; }
vlab::wait_for 300 5 "ApprovalRequired before the approval" approval_required ||
  vlab::die "no ApprovalRequired without approvedDigest: $(fm '{.status.conditions}')"
[[ "$(meta docker_routing_config_mode)" != unified ]] || vlab::die "the switch is unified before the approval"
migrate Unified true unified frrcfgd

vlab::log "4. Unified -> Traditional"
kubectl patch switchfrrmigration "${NAME}" --type=merge -p '{"spec":{"mode":"Traditional","approvedDigest":null}}' >/dev/null
migrate Traditional false separated bgpcfgd

vlab::log "FRR migration through the Docker socket passed on ${sw}"
