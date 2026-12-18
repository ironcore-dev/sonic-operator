#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: management and system settings through the SwitchConfig delivery.
#
# 1. A SwitchManagement whose addresses drop the switch's agent address is
#    refused before anything is sent (Applied reason ManagementAddressChange):
#    the generation could never be confirmed at that address.
# 2. A SwitchSystem that sets an NTP server is delivered as an entry of the
#    switch's SwitchConfig generation and applied inside the agent's
#    transaction engine. The lab's SONiC-VS switches have no qualified host
#    profile and the agent runs in its distroless image, so the agent refuses
#    the setting: the generation is rolled back, reported in
#    status.failedGeneration, and neither CONFIG_DB nor the saved
#    configuration changes. On a switch that can apply it, the scenario checks
#    the NTP server in CONFIG_DB and in the saved configuration instead.
#
# Either way CONFIG_DB keeps every other key exactly as it was, and the agent
# stays reachable.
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
docker rm -f "${name}" >/dev/null
docker run -d --user 0 --name "${name}" --entrypoint /switch-agent-server --network host --restart unless-stopped \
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
# check_running_config fails, naming the keys that differ (never values), if
# it changed since.
keep_running_config() {
  vlab::ssh "${ip}" "sudo sh -c 'sonic-cfggen -d --print-data > /root/vlab-046-running.json'"
}
check_running_config() {
  vlab::ssh "${ip}" "sudo python3 -" <<'EOF'
import json, subprocess, sys
old = json.load(open("/root/vlab-046-running.json"))
new = json.loads(subprocess.run(["sonic-cfggen", "-d", "--print-data"], capture_output=True, check=True).stdout)
def flat(d):
    return {(t, k, n): v for t, rows in d.items() for k, r in rows.items()
            for n, v in (list(r.items()) if isinstance(r, dict) else [("", r)]) + [("<row>", "")]}
a, b = flat(old), flat(new)
diff = sorted(k for k in a.keys() | b.keys() if a.get(k) != b.get(k))
for k in diff[:40]:
    print("added" if k not in a else "removed" if k not in b else "changed", "|".join(map(str, k)), file=sys.stderr)
sys.exit(1 if diff else 0)
EOF
}

mgmt="vlab-046-management"
system="vlab-046-system"
mac_set=""
mac_before=""
agent_restarted=0
cleanup() {
  set +e
  if ((agent_restarted)); then
    restart_agent "${agent_args[@]}"
  fi
  kubectl delete switchmanagement "${mgmt}" --ignore-not-found --wait=false >/dev/null 2>&1
  kubectl delete switchsystem "${system}" --ignore-not-found --wait=false >/dev/null 2>&1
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

# 2. An NTP server through the generation.
generation="$(sc_field '{.metadata.generation}')"
kubectl apply -f - >/dev/null <<EOF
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
    - ${NTP_SERVER}
EOF
settled() { generation_after appliedGeneration "${generation}" || generation_after failedGeneration "${generation}"; }
vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "the system generation to settle" settled || { dump; vlab::die "the system generation neither applied nor rolled back"; }
vlab::agent_tls_ok "${ip}" || vlab::die "the agent on ${sw} is not reachable after the system generation"

if generation_after appliedGeneration "${generation}"; then
  [[ -n "$(cdb HGETALL "'NTP_SERVER|${NTP_SERVER}'")" ]] || vlab::die "the applied generation has no NTP_SERVER|${NTP_SERVER}"
  vlab::ssh "${ip}" "sudo grep -q '\"${NTP_SERVER}\"' /etc/sonic/config_db.json" || vlab::die "the confirmed NTP server was not saved"
  vlab::log "${sw}: NTP server ${NTP_SERVER} applied and saved through SwitchConfig"
else
  [[ "$(kubectl get switchsystem "${system}" -o jsonpath='{.status.conditions[?(@.type=="Applied")].status}')" != "True" ]] ||
    vlab::die "${system} is Applied although its generation was rolled back"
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
