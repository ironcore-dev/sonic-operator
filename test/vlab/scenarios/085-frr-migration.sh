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
# rollback watchdog are stopped, the network journal and config_db.json from
# before the scenario are put back and reloaded, the IPv6 addresses and routes
# of eth0 and the VM's other interfaces are replayed from a snapshot taken
# before the scenario changed them, and the agent runs with its own flags
# again. If the resource does not go away (a pending recovery keeps its
# finalizer), the switch's configuration, journal and agent are left as they
# are, the backups are kept and the scenario fails. The docker agent's log
# from before the scenario restarts it is kept in the artifacts.
#
# Needs the manager with --observe-only=false --allow-network-config
# --allow-frr-migration and the agent with -write-ceiling and a network
# journal; skipped otherwise.

# A && B || vlab::die is meant: vlab::die exits.
# shellcheck disable=SC2015

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

NAME="vlab-frr-migration"
BACKUP="/root/vlab-085-config_db.json"
JOURNAL_BACKUP="/root/vlab-085-network-journal"
IPV6_STATE="/root/vlab-085-ipv6"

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

# restore_config puts the network journal and config_db.json from before the
# scenario back and reloads them, with the agent and the rollback watchdog
# stopped, so that neither the agent (and a recovery the controller runs
# through it) nor the watchdog acts on a half-restored switch. The backups
# are removed only after the reload succeeded.
restore_config() {
  vlab::ssh "${ip}" "sudo bash -s -- $(printf '%q ' "${VLAB_AGENT_CONTAINER}" "${BACKUP}" "${JOURNAL_BACKUP}" "${journal_dir}")" <<'EOF'
set -u
name="$1" backup="$2" jbackup="$3" journal="$4"
docker stop "${name}" >/dev/null 2>&1
timer=""
if systemctl is-active --quiet sonic-operator-host-recovery.timer; then
  systemctl stop sonic-operator-host-recovery.timer
  timer=yes
fi
restore_journal() {
  if [ -e "${jbackup}.absent" ]; then
    rm -rf "${journal}"
  else
    [ -d "${jbackup}" ] && mkdir -p "${journal}" && find "${journal}" -mindepth 1 -delete && cp -a "${jbackup}/." "${journal}/"
  fi
}
status=0
if restore_journal && cp "${backup}" /etc/sonic/config_db.json && config reload -y >/dev/null 2>&1; then
  rm -rf "${backup}" "${jbackup}" "${jbackup}.absent"
else
  echo "restoring the network journal or reloading the configuration failed; the backups stay in ${backup} and ${jbackup}" >&2
  status=1
fi
if [ -n "${timer}" ]; then
  systemctl start sonic-operator-host-recovery.timer || status=1
fi
exit "${status}"
EOF
}

# The IPv6 addresses and routes of eth0 and of the VM's interfaces that are
# not SONiC's, saved on the switch before the scenario changes them, as lines
# "addr DEV ARGS..." and "route DEV ROUTE..." for ip -6 addr/route add.
# Link-local and temporary addresses and the local and anycast routes the
# kernel derives from addresses are left out; lifetimes are the remaining
# ones, and route expiry and nexthop object ids are dropped. A route through
# a gateway the kernel no longer takes as on-link is added with onlink.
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
      else if ($i == "temporary" || $i == "dadfailed") skip = 1
    }
    if (skip || scope == "link" || scope == "host") next
    sub(/sec$/, "", valid); sub(/sec$/, "", pref)
    print "addr", n, a, "scope", scope flags, "valid_lft", valid, "preferred_lft", pref
  }' >>"${out}.tmp"
  ip -6 route show table all dev "${n}" |
    sed -E 's/ expires [0-9]+sec//; s/ nhid [0-9]+//; s/ (linkdown|rt_offload_failed|rt_offload|offload|rt_trap|trap)( |$)/\2/g; s/ +$//' |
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
# Routes are compared without onlink: see replay.
norm() {
  ip -6 route show table all dev "$1" |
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
      norm "${dev}" | grep -qxF -- "$(unonlink "${rest}")" && continue
      ip -6 route add ${rest} dev "${dev}" 2>/dev/null && continue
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
missing=0
while read -r kind dev rest; do
  case "${kind}" in
  addr) has_addr "${dev}" "${rest%% *}" || { echo "not restored: address ${rest%% *} on ${dev}" >&2; missing=1; } ;;
  route) norm "${dev}" | grep -qxF -- "$(unonlink "${rest}")" || { echo "not restored: route ${rest} on ${dev}" >&2; missing=1; } ;;
  esac
done <"${state}"
if [ "${missing}" = 0 ]; then
  rm -f "${state}"
else
  echo "the snapshot stays in ${state}" >&2
fi
exit "${missing}"
EOS
}

stripped=""
restarted=""
eth0_changed=""
eth0_ra_pinfo=""
extra_ifs=""
docker0_multicast=""
cleanup() {
  local rc=$?
  set +e
  ((rc == 0)) || diagnose
  local frozen=""
  if ! fm_gone; then
    kubectl delete switchfrrmigration "${NAME}" --wait=false >/dev/null
    if ! vlab::wait_for 180 5 "SwitchFRRMigration ${NAME} deleted" fm_gone; then
      vlab::log "SwitchFRRMigration ${NAME} is still present (a pending recovery keeps its finalizer): leaving the configuration, the network journal and the agent of ${sw} as they are; the backups stay in ${BACKUP} and ${JOURNAL_BACKUP} on the switch"
      frozen=yes
      rc=1
    fi
  fi
  if [[ -n "${stripped}" && -z "${frozen}" ]]; then
    vlab::log "stopping the agent on ${sw}; reloading its network journal and configuration from before the scenario"
    restore_config || { vlab::log "the configuration of ${sw} from before the scenario was not restored"; rc=1; }
    # The reload applies the saved DEVICE_METADATA hostname to the VM; keep
    # the VM's own name, as the lab deployed it.
    vlab::ssh "${ip}" "echo ${vm_hostname} | sudo tee /etc/hostname >/dev/null && sudo hostname ${vm_hostname}"
    vlab::wait_for 300 10 "bgp on ${sw}" bgp_running || { vlab::log "bgp on ${sw} does not run after the reload"; rc=1; }
  fi
  if [[ -n "${eth0_changed}" ]]; then
    vlab::ssh "${ip}" "sudo sysctl -qw net.ipv6.conf.eth0.accept_ra_pinfo=${eth0_ra_pinfo:-1}" ||
      { vlab::log "cannot restore accept_ra_pinfo on eth0 of ${sw}"; rc=1; }
  fi
  if [[ -n "${docker0_multicast}" ]]; then
    vlab::ssh "${ip}" "sudo ip -6 route replace multicast ff00::/8 dev docker0 table local proto kernel metric 256" ||
      { vlab::log "cannot restore docker0's IPv6 multicast route on ${sw}"; rc=1; }
  fi
  for n in ${extra_ifs}; do
    vlab::ssh "${ip}" "echo 0 | sudo tee /proc/sys/net/ipv6/conf/${n}/disable_ipv6 >/dev/null" ||
      { vlab::log "cannot turn IPv6 on again on ${n} of ${sw}"; rc=1; }
  done
  if [[ -n "${eth0_changed}" ]]; then
    ipv6_replay || { vlab::log "the IPv6 addresses and routes of ${sw} are not all restored"; rc=1; }
  fi
  # restore_config stopped the agent; a frozen switch keeps the agent its
  # pending recovery needs.
  if [[ -z "${frozen}" && (-n "${restarted}" || -n "${stripped}") ]]; then
    vlab::log "restarting the agent on ${sw} with its own flags"
    (restart_agent "${agent_args[@]}") || rc=1
  fi
  exit "${rc}"
}
trap cleanup EXIT

# ---- 1. empty routing ------------------------------------------------------

vlab::sync_saved_config "${ip}"
vm_hostname="$(vlab::ssh "${ip}" hostname | tr -d '\r')"
[[ "${vm_hostname}" =~ ^[A-Za-z0-9.-]+$ ]] || vlab::die "${sw}: unexpected hostname ${vm_hostname}"
# Backups an earlier run kept because it could not restore them are not
# overwritten.
vlab::ssh "${ip}" "sudo bash -s -- $(printf '%q ' "${BACKUP}" "${JOURNAL_BACKUP}" "${journal_dir}" "${IPV6_STATE}")" <<'EOF' ||
set -eu
backup="$1" jbackup="$2" journal="$3" v6="$4"
for f in "${backup}" "${jbackup}" "${jbackup}.absent" "${v6}"; do
  if [ -e "${f}" ]; then
    echo "${f} is left from an earlier run that could not restore it; restore or remove it first" >&2
    exit 1
  fi
done
cp /etc/sonic/config_db.json "${backup}"
if [ -d "${journal}" ]; then
  cp -a "${journal}" "${jbackup}"
else
  touch "${jbackup}.absent"
fi
EOF
  vlab::die "${sw}: cannot back up config_db.json and the network journal"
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
