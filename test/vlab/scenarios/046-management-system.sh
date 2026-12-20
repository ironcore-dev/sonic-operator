#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: management and system settings through the SwitchConfig delivery.
#
# 1. A SwitchManagement whose addresses drop the switch's agent address is
#    refused before anything is sent (Applied reason ManagementAddressChange):
#    the generation could never be confirmed at that address.
# 2. A SwitchSystem that sets an NTP server is delivered as an entry of the
#    switch's SwitchConfig generation and applied inside the agent's
#    transaction engine, by the published agent image: with -host-unit-dir it
#    renders chrony.conf with the switch's sonic-cfggen, checks it with
#    chronyd -p and reads chronyc and the daemon probe (python3) on the host,
#    as systemd transient units. The scenario installs a host profile
#    qualified for the lab image first. The scenario checks the server in
#    CONFIG_DB, in chrony.conf, in chronyd and in the saved configuration.
# 3. A second generation changes the server and cuts the management path
#    (the address of 020-mgmt-route-cut-rollback), so the manager cannot
#    confirm it: the agent rolls both back at the deadline. The first server
#    is back in CONFIG_DB, chrony.conf and chronyd, the second is nowhere,
#    and the saved configuration is unchanged.
#
# Without host units (or a qualified profile) the agent refuses the setting
# instead: the generation is rolled back, reported in
# status.failedGeneration, and neither CONFIG_DB nor the saved configuration
# changes; the scenario then checks that instead of 2 and 3.
#
# Either way CONFIG_DB keeps every other key exactly as it was, and the agent
# stays reachable. At the end the scenario removes the NTP server and the
# profile it installed.
#
# The host kinds bind to the Switch's spec.macAddress and check it against the
# agent. The lab Switch objects carry a placeholder there, so the scenario sets
# it from status.macAddress and puts the placeholder back at the end.
#
# Needs what 040-brownfield-adoption needs and the manager with
# --allow-host-config. The scenario restarts the agent with host added to its
# write ceiling (the agent accepts host writes only once the rollback
# watchdog is installed) and with its own flags at the end, as 040 does.

# A && B || vlab::die is meant: vlab::die exits.
# shellcheck disable=SC2015

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

SC_NAMESPACE="sonic-switches"
NTP_SERVER="192.0.2.123"
NTP_SERVER_2="192.0.2.124"

grep -q -- '--switchconfig-ownership' <<<"${VLAB_MANAGER_ARGS}" && grep -q -- '--allow-host-config' <<<"${VLAB_MANAGER_ARGS}" ||
  vlab::skip "needs VLAB_MANAGER_ARGS with --enable-switchconfig-compiler --deliver-switchconfig --switchconfig-ownership --observe-only=false --allow-network-config --allow-host-config"

mapfile -t switches < <(kubectl get switches -l "${VLAB_SWITCH_LABEL}" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
((${#switches[@]} > 0)) || vlab::die "no lab Switch objects found (label ${VLAB_SWITCH_LABEL})"
sw="${switches[0]}"
for s in "${switches[@]}"; do
  if [[ "${s}" == *leaf* ]]; then
    sw="${s}"
    break
  fi
done
ip="$(kubectl get switch "${sw}" -o jsonpath='{.spec.management.host}')"
[[ -n "${ip}" ]] || vlab::die "${sw}: no management host"
# The agent's own flags, without the ones redeploy_agent.sh always passes.
mapfile -t container_args < <(vlab::ssh "${ip}" "docker inspect -f '{{range .Args}}{{println .}}{{end}}' ${VLAB_AGENT_CONTAINER}" | tr -d '\r' | sed '/^$/d')
agent_args=()
for ((i = 0; i < ${#container_args[@]}; i++)); do
  case "${container_args[i]}" in
  -port | -bind-address | -tls-cert-file | -tls-key-file | -tls-client-ca-file) i=$((i + 1)) ;;
  *) agent_args+=("${container_args[i]}") ;;
  esac
done
grep -q -- '-switchconfig-transactions' <<<"${agent_args[*]}" && grep -q -- '-host-journal-dir' <<<"${agent_args[*]}" ||
  vlab::skip "the agent on ${sw} runs without -switchconfig-transactions or -host-journal-dir (set AGENT_ARGS for redeploy_agent.sh)"
# The same flags with host in the write ceiling. The agent accepts host
# writes only with the rollback watchdog installed, so the lab starts it
# without and the scenario restarts it.
host_args=()
for a in "${agent_args[@]}"; do
  case "${a}" in
  -write-ceiling=*host* | --write-ceiling=*host*) host_args+=("${a}") ;;
  -write-ceiling=* | --write-ceiling=*) host_args+=("${a},host") ;;
  *) host_args+=("${a}") ;;
  esac
done
grep -q -- 'write-ceiling=' <<<"${host_args[*]}" || vlab::skip "the agent on ${sw} runs without -write-ceiling"
image="$(vlab::ssh "${ip}" "docker inspect -f '{{.Config.Image}}' ${VLAB_AGENT_CONTAINER}" | tr -d '\r')"

# restart_agent ARGS... restarts the agent on the switch with other flags,
# with the mounts and fixed flags of redeploy_agent.sh (as 040 does).
restart_agent() {
  vlab::ssh "${ip}" "bash -s -- $(printf '%q ' "${VLAB_AGENT_CONTAINER}" "${image}" "$@")" <<'EOF'
set -eu
name="$1" image="$2"
shift 2
tls=/etc/sonic-operator-agent-lab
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
# /etc/sonic stays read-only: the lab sends only NTP to the host write path,
# which writes /etc/chrony. A management or SNMP change writes into
# /etc/sonic itself (a new file renamed over the old one, so a mount of the
# single file does not do), and the agent refuses it, naming /etc/sonic,
# before anything is written.
docker rm -f "${name}" >/dev/null
# shellcheck disable=SC2086 # units is a list of mount flags
docker run -d --user 0 ${units} --name "${name}" --entrypoint /switch-agent-server --network host --restart unless-stopped \
  -v /var/run/dbus:/var/run/dbus:rw -v /etc/sonic:/etc/sonic:ro -v /usr/share/sonic/device:/usr/share/sonic/device:ro -v "${tls}:${tls}:ro" \
  -v /var/lib/sonic-operator-network:/var/lib/sonic-operator-network:rw \
  -v /var/lib/sonic-operator-txn:/var/lib/sonic-operator-txn:rw \
  -v /var/lib/sonic-operator-host-journal:/var/lib/sonic-operator-host-journal:rw \
  -v /var/lib/sonic-operator:/var/lib/sonic-operator:rw \
  "${image}" -port 57400 -bind-address 0.0.0.0 \
  -tls-cert-file "${tls}/server.crt" -tls-key-file "${tls}/server.key" -tls-client-ca-file "${tls}/ca.crt" \
  "$@" >/dev/null
sleep 3
[ "$(docker inspect -f '{{.State.Running}}' "${name}")" = true ] || { docker logs --tail 20 "${name}"; exit 1; }
EOF
  vlab::wait_for 60 2 "the agent on ${sw}" vlab::agent_tls_ok "${ip}" || vlab::die "the agent on ${sw} did not come back"
}

cdb() { vlab::ssh "${ip}" "sonic-db-cli CONFIG_DB $*" | tr -d '\r'; }
sc_field() { kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o jsonpath="$1" 2>/dev/null || true; }
generation_after() { # FIELD GENERATION
  local g
  g="$(sc_field '{.metadata.generation}')"
  [[ -n "${g}" && "${g}" != "$2" && "$(sc_field "{.status.$1}")" == "${g}" ]]
}
reason() { kubectl get "$1" "$2" -o jsonpath='{.status.conditions[?(@.type=="Applied")].reason}' 2>/dev/null || true; }
has_reason() { [[ "$(reason "$1" "$2")" == "$3" ]]; }
dump() {
  kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o yaml >&2 || true
  kubectl get switchmanagements,switchsystems -o yaml >&2 || true
}

# keep_running_config keeps the running CONFIG_DB on the switch;
# check_running_config [TABLE...] fails, naming the keys that differ (never
# values), if it changed since, apart from the tables named.
keep_running_config() {
  vlab::ssh "${ip}" "sudo sh -c 'sonic-cfggen -d --print-data > /root/vlab-046-running.json'"
}
check_running_config() {
  vlab::ssh "${ip}" "sudo python3 - $*" <<'EOF'
import json, subprocess, sys
old = json.load(open("/root/vlab-046-running.json"))
new = json.loads(subprocess.run(["sonic-cfggen", "-d", "--print-data"], capture_output=True, check=True).stdout)
def flat(d):
    return {(t, k, n): v for t, rows in d.items() if t not in sys.argv[1:] for k, r in rows.items()
            for n, v in (list(r.items()) if isinstance(r, dict) else [("", r)]) + [("<row>", "")]}
a, b = flat(old), flat(new)
diff = sorted(k for k in a.keys() | b.keys() if a.get(k) != b.get(k))
for k in diff[:40]:
    print("added" if k not in a else "removed" if k not in b else "changed", "|".join(map(str, k)), file=sys.stderr)
sys.exit(1 if diff else 0)
EOF
}

# install_profile installs a host profile qualified for the lab image, as the
# fleet's qualification would: the digests of the image, the templates and
# the NTP and interfaces consumers on the switch. It prints "installed", or
# "present" when the switch has a profile already (which it keeps).
install_profile() {
  vlab::ssh "${ip}" "sudo python3 -" <<'EOF' | tr -d '\r'
import hashlib, json, os
path = "/etc/sonic/sonic-operator-host-profile.json"
if os.path.exists(path):
    print("present")
    raise SystemExit
h = lambda p: hashlib.sha256(open(p, "rb").read()).hexdigest()
profile = {
    "imageSHA256": h("/etc/sonic/sonic_version.yml"),
    "interfacesSHA256": h("/usr/share/sonic/templates/interfaces.j2"),
    "chronySHA256": h("/usr/share/sonic/templates/chrony.conf.j2"),
    "ntpBackend": "chrony",
    "consumerSHA256": {
        "ntp-generator": h("/usr/bin/chrony-config.sh"),
        "ntp-startup": h("/usr/local/sbin/chronyd-starter.sh"),
        "ntp-daemon": h("/usr/sbin/chronyd"),
        "interfaces-generator": h("/usr/bin/interfaces-config.sh"),
    },
}
with open(path + ".tmp", "w") as f:
    json.dump(profile, f)
os.chmod(path + ".tmp", 0o644)
os.rename(path + ".tmp", path)
print("installed")
EOF
}

# ntp_server_in SERVER says where the switch has the NTP server, as
# "db conf daemon saved" (CONFIG_DB, chrony.conf, chronyd's sources, the
# saved configuration) with - for each place it is not.
ntp_server_in() {
  vlab::ssh "${ip}" "sudo python3 - '$1'" <<'EOF' | tr -d '\r'
import json, subprocess, sys
s = sys.argv[1]
run = lambda *a: subprocess.run(a, capture_output=True, text=True).stdout
db = run("sonic-db-cli", "CONFIG_DB", "KEYS", "NTP_SERVER|" + s).strip() != ""
conf = any(s in line.split() for line in open("/etc/chrony/chrony.conf"))
daemon = any(line.split(",")[2:3] == [s] for line in run("chronyc", "-c", "-N", "sources").splitlines())
saved = s in json.load(open("/etc/sonic/config_db.json")).get("NTP_SERVER", {})
print(" ".join(w if ok else "-" for w, ok in (("db", db), ("conf", conf), ("daemon", daemon), ("saved", saved))))
EOF
}

mgmt="vlab-046-management"
system="vlab-046-system"
mac_set=""
mac_before=""
cut="vlab-046-mgmt-cut"
agent_restarted=0
profile_installed=0
ntp_applied=0
cleanup() {
  set +e
  # The system object goes first: without the cut, its NTP server would be
  # applied in a generation of its own.
  kubectl delete switchsystem "${system}" --ignore-not-found --wait=false >/dev/null 2>&1
  kubectl delete switchl3interface "${cut}" --ignore-not-found --wait=false >/dev/null 2>&1
  if ((agent_restarted)); then
    restart_agent "${agent_args[@]}"
  fi
  kubectl delete switchmanagement "${mgmt}" --ignore-not-found --wait=false >/dev/null 2>&1
  if ((ntp_applied)); then
    # Deleting the object leaves the server on the switch; the lab has none.
    sleep 20
    vlab::ssh "${ip}" "sudo sonic-db-cli CONFIG_DB DEL 'NTP_SERVER|${NTP_SERVER}' 'NTP_SERVER|${NTP_SERVER_2}' >/dev/null; sudo systemctl restart chrony.service"
    vlab::sync_saved_config "${ip}"
  fi
  if ((profile_installed)); then
    vlab::ssh "${ip}" "sudo rm -f /etc/sonic/sonic-operator-host-profile.json"
  fi
  if [[ -n "${mac_set}" ]]; then
    kubectl patch switch "${sw}" --type merge -p "{\"spec\":{\"macAddress\":\"${mac_before}\"}}" >/dev/null 2>&1
  fi
}
trap cleanup EXIT

kubectl get namespace "${SC_NAMESPACE}" >/dev/null 2>&1 || kubectl create namespace "${SC_NAMESPACE}" >/dev/null
for kind in switchmanagements switchsystems; do
  others="$(kubectl get "${kind}" -o json | jq -r --arg sw "${sw}" '.items[] | select(.spec.switchRef.name == $sw) | .metadata.name')"
  [[ -z "${others}" ]] || vlab::skip "${sw} already has ${kind}: ${others}"
done

mac_before="$(kubectl get switch "${sw}" -o jsonpath='{.spec.macAddress}')"
mac="$(kubectl get switch "${sw}" -o jsonpath='{.status.macAddress}')"
[[ -n "${mac}" ]] || vlab::die "${sw}: no status.macAddress"
if [[ "${mac_before,,}" != "${mac,,}" ]]; then
  vlab::log "${sw}: spec.macAddress ${mac_before:-<empty>} set to the reported ${mac} for the scenario"
  mac_set="yes"
  kubectl patch switch "${sw}" --type merge -p "{\"spec\":{\"macAddress\":\"${mac}\"}}" >/dev/null
fi

agent_restarted=1
restart_agent "${host_args[@]}"
vlab::log "${sw}: agent restarted with ${host_args[*]}"

vlab::sync_saved_config "${ip}"
saved="$(vlab::keep_saved_config "${ip}")"
[[ -n "${saved}" ]] || vlab::die "${sw}: cannot read the saved configuration"
keep_running_config

# 1. A management change that removes the agent address is refused unsent.
kubectl apply -f - >/dev/null <<EOF
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchManagement
metadata:
  name: ${mgmt}
spec:
  switchRef:
    name: ${sw}
  managementPolicy: Manage
  addresses:
  - prefix: 198.51.100.46/24
    gateway: 198.51.100.1
EOF
vlab::wait_for 180 5 "the management change to be refused" has_reason switchmanagement "${mgmt}" ManagementAddressChange ||
  { dump; vlab::die "the management change that removes ${ip} was not refused: $(reason switchmanagement "${mgmt}")"; }
check_running_config || vlab::die "the refused management change changed CONFIG_DB"
vlab::log "management change refused: $(kubectl get switchmanagement "${mgmt}" -o jsonpath='{.status.conditions[?(@.type=="Applied")].message}')"
kubectl delete switchmanagement "${mgmt}" >/dev/null

# 2. An NTP server through the generation. With host units the scenario
# qualifies the lab image's host profile, and the server must be applied.
host_units=0
if grep -q -- '-host-unit-dir' <<<"${host_args[*]}"; then
  host_units=1
  case "$(install_profile)" in
  installed) profile_installed=1 ;;
  present) vlab::log "${sw}: keeps its own host profile" ;;
  *) vlab::die "${sw}: cannot install the host profile" ;;
  esac
fi
system_object() { # SERVER
  cat <<EOF
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchSystem
metadata:
  name: ${system}
spec:
  switchRef:
    name: ${sw}
  managementPolicy: Manage
  ntp:
    servers:
    - $1
EOF
}
# agent_log shows the agent's log, its mounts and what systemd logged of the
# host units (their names and results; the agent logs no arguments).
agent_log() {
  vlab::ssh "${ip}" "docker logs --tail 200 ${VLAB_AGENT_CONTAINER} 2>&1 | grep -v 'GetDeviceInfo called'
docker inspect -f '{{range .Mounts}}{{.Source}}:{{.Destination}}:{{.RW}} {{end}}' ${VLAB_AGENT_CONTAINER}
sudo journalctl --no-pager --since '-10min' -u 'sonic-operator-host-*' | grep -v ' Started \| Finished \|Deactivated successfully' | tail -40
sudo ls -la /var/lib/sonic-operator-host-units" >&2 || true
}
generation="$(sc_field '{.metadata.generation}')"
ntp_applied=1
system_object "${NTP_SERVER}" | kubectl apply -f - >/dev/null
settled() { generation_after appliedGeneration "${generation}" || generation_after failedGeneration "${generation}"; }
vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "the system generation to settle" settled || { dump; vlab::die "the system generation neither applied nor rolled back"; }
vlab::agent_tls_ok "${ip}" || vlab::die "the agent on ${sw} is not reachable after the system generation"

if ((host_units)); then
  generation_after appliedGeneration "${generation}" ||
    { dump; agent_log; vlab::die "the agent image with host units did not apply ${system}: $(sc_field '{.status.conditions[?(@.type=="Configured")].message}')"; }
  where="$(ntp_server_in "${NTP_SERVER}")"
  [[ "${where}" == "db conf daemon saved" ]] || vlab::die "${sw}: NTP server ${NTP_SERVER} applied, but found only in: ${where}"
  check_running_config NTP_SERVER || vlab::die "the system generation changed CONFIG_DB beyond NTP_SERVER"
  vlab::log "${sw}: NTP server ${NTP_SERVER} applied by the agent image through host units (${where})"
  # The save went through the agent's config save lock, which the ZTP
  # hostname save holds too (#176), in the agent's own host unit directory:
  # root's, 0700 (#184).
  units="$(vlab::ssh "${ip}" "sudo stat -c '%a %U %F' /var/lib/sonic-operator-host-units /var/lib/sonic-operator-host-units/.config-save.lock" | tr -d '\r' | tr '\n' ';')"
  [[ "${units}" == "700 root directory;600 root regular empty file;" ]] ||
    { agent_log; vlab::die "${sw}: host unit directory and config save lock: ${units}"; }
  vlab::log "${sw}: host unit directory and config save lock: ${units}"

  # 3. A change of the server that cannot be confirmed: the same generation
  # cuts the management path (as 020-mgmt-route-cut-rollback does).
  keep_running_config
  saved="$(vlab::keep_saved_config "${ip}")"
  [[ -n "${saved}" ]] || vlab::die "${sw}: cannot read the saved configuration"
  peer="$(vlab::ssh "${ip}" 'echo "${SSH_CLIENT%% *}"' | tr -d '\r')"
  [[ "${peer}" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || vlab::die "${sw}: cannot tell the lab host's address (${peer})"
  port=""
  for p in $(cdb KEYS "'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -rV); do
    if [[ "$(vlab::ssh "${ip}" "sonic-db-cli APPL_DB HGET 'PORT_TABLE:${p}' oper_status" | tr -d '\r')" == "up" ]]; then
      port="${p}"
      break
    fi
  done
  [[ -n "${port}" ]] || vlab::die "${sw}: no front-panel port that is up"
  last="${peer##*.}"
  base=$((last & ~3))
  host=$((base + 1))
  ((host != last)) || host=$((base + 2))
  cut_addr="${peer%.*}.${host}/30"
  generation="$(sc_field '{.metadata.generation}')"
  # The cut goes first in the stream: the compiler can split the two objects
  # into two generations, and once the cut is in, every later generation
  # holds it too. So the new server is only ever sent together with the cut,
  # and the generation that holds both is the one checked below.
  {
    cat <<EOF
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchL3Interface
metadata:
  name: ${cut}
spec:
  switchRef:
    name: ${sw}
  managementPolicy: Manage
  name: ${port}
  addresses: ["${cut_addr}"]
---
EOF
    system_object "${NTP_SERVER_2}"
  } | kubectl apply -f - >/dev/null
  vlab::log "${sw}: NTP server ${NTP_SERVER_2} and ${cut_addr} on ${port} (cuts the management path) in one generation"
  # both_rolled_back: the current generation holds the cut and the new
  # server, and the switch rolled it back.
  both_rolled_back() {
    generation_after failedGeneration "${generation}" &&
      [[ "$(sc_field '{.spec.system.ntp.servers[*]}')" == "${NTP_SERVER_2}" ]] &&
      [[ "$(sc_field "{.spec.l3Interfaces[?(@.name==\"${port}\")].addresses[*]}")" == *"${cut_addr}"* ]]
  }
  vlab::wait_for 420 5 "the generation with the cut and ${NTP_SERVER_2} to be rolled back" both_rolled_back ||
    { dump; agent_log; vlab::die "the unconfirmed generation with the cut and ${NTP_SERVER_2} was not rolled back"; }
  vlab::wait_for 120 2 "the agent on ${sw}" vlab::agent_tls_ok "${ip}" || vlab::die "the agent on ${sw} is not reachable after the rollback"
  vlab::log "${sw}: $(vlab::ssh "${ip}" "docker logs ${VLAB_AGENT_CONTAINER} 2>&1 | grep -E 'rolling back:|rolled back' | tail -2" | tr -d '\r' | tr '\n' ';')"
  where="$(ntp_server_in "${NTP_SERVER}")"
  [[ "${where}" == "db conf daemon saved" ]] ||
    { dump; agent_log; vlab::die "${sw}: after the rollback NTP server ${NTP_SERVER} is only in: ${where}"; }
  where="$(ntp_server_in "${NTP_SERVER_2}")"
  [[ "${where}" == "- - - -" ]] ||
    { dump; agent_log; vlab::die "${sw}: the rolled-back NTP server ${NTP_SERVER_2} is in: ${where}"; }
  check_running_config || { agent_log; vlab::die "the rollback did not restore CONFIG_DB"; }
  vlab::check_saved_config "${ip}" "${saved}" || { agent_log; vlab::die "the rolled-back generation changed the saved configuration"; }
  has_reason switchsystem "${system}" RolledBack ||
    { dump; agent_log; vlab::die "${system} was not rolled back with the generation (Applied reason $(reason switchsystem "${system}"))"; }
  vlab::log "${sw}: the generation with ${NTP_SERVER_2} was rolled back: ${NTP_SERVER} is back in CONFIG_DB, chrony.conf and chronyd"

  # The first server again, without the cut, applies.
  generation="$(sc_field '{.metadata.generation}')"
  kubectl delete switchl3interface "${cut}" >/dev/null
  system_object "${NTP_SERVER}" | kubectl apply -f - >/dev/null
  vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "the generation with ${NTP_SERVER} again" generation_after appliedGeneration "${generation}" ||
    { dump; agent_log; vlab::die "the generation with ${NTP_SERVER} again was not applied"; }
else
  ntp_applied=0
  [[ "$(kubectl get switchsystem "${system}" -o jsonpath='{.status.conditions[?(@.type=="Applied")].status}')" != "True" ]] ||
    vlab::die "${system} is Applied although the agent runs without host units"
  generation_after failedGeneration "${generation}" || vlab::die "the system generation was applied without host units"
  check_running_config || vlab::die "the rolled-back system generation changed CONFIG_DB"
  vlab::check_saved_config "${ip}" "${saved}" || vlab::die "the rolled-back system generation changed the saved configuration"
  vlab::log "${sw}: system generation rolled back, nothing changed: $(sc_field '{.status.conditions[?(@.type=="Configured")].message}')"
fi

# Deleting the objects leaves the switch's settings and gives a generation
# without them, which applies.
generation="$(sc_field '{.metadata.generation}')"
kubectl delete switchsystem "${system}" >/dev/null
if [[ -n "${mac_set}" ]]; then
  # The network objects of the switch are bound to its identity without it.
  kubectl patch switch "${sw}" --type merge -p "{\"spec\":{\"macAddress\":\"${mac_before}\"}}" >/dev/null
  mac_set=""
mac_before=""
fi
restart_agent "${agent_args[@]}"
agent_restarted=0
vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "the generation without the system object" generation_after appliedGeneration "${generation}" ||
  { dump; vlab::die "the generation without ${system} was not applied"; }
vlab::log "${sw}: generation without the host objects applied"
