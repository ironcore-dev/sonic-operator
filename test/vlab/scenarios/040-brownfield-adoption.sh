#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: brownfield adoption with foreign config.
#
# Seed CONFIG_DB with configuration the operator does not own, then adopt,
# create, change and delete owned objects. Every key that is not owned stays
# exactly as it was; an adopted key keeps its foreign fields and survives the
# delete of its object. Then:
#
# - Wipe the agent's ownership record: the switch reports OwnershipUnknown and
#   a dropped object is not deleted. With the record back, the delete runs;
#   after another wipe, an operator's confirmation rebuilds the record.
# - Restart the agent with the local write ceiling at observe-only: a
#   generation with owned keys is refused, writes nothing and is reported.
#
# Needs the agent with transactions and an ownership record, and the manager
# with SwitchConfig delivery, network writes and ownership:
#
#   AGENT_ARGS="-write-ceiling=base,network \
#     -network-journal-dir /var/lib/sonic-operator-network \
#     -switchconfig-transactions -transaction-journal-dir /var/lib/sonic-operator-txn \
#     -switchconfig-ownership-file /var/lib/sonic-operator-txn/ownership.json \
#     -allow-transactions-without-watchdog"
#   VLAB_MANAGER_ARGS="--observe-only=false --allow-network-config \
#     --enable-switchconfig-compiler --deliver-switchconfig --switchconfig-ownership"
#
# (or the rollback watchdog instead of -allow-transactions-without-watchdog).

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

SC_NAMESPACE="sonic-switches"
P="vlab-040"

grep -q -- '--switchconfig-ownership' <<<"${VLAB_MANAGER_ARGS}" ||
  vlab::skip "needs VLAB_MANAGER_ARGS with --enable-switchconfig-compiler --deliver-switchconfig --switchconfig-ownership --observe-only=false --allow-network-config"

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
ownership_file=""
for ((i = 0; i < ${#agent_args[@]}; i++)); do
  case "${agent_args[i]}" in
  -switchconfig-ownership-file | --switchconfig-ownership-file) ownership_file="${agent_args[i + 1]:-}" ;;
  -switchconfig-ownership-file=* | --switchconfig-ownership-file=*) ownership_file="${agent_args[i]#*=}" ;;
  esac
done
[[ -n "${ownership_file}" ]] ||
  vlab::skip "the agent on ${sw} runs without -switchconfig-ownership-file (set AGENT_ARGS for redeploy_agent.sh)"
image="$(vlab::ssh "${ip}" "docker inspect -f '{{.Config.Image}}' ${VLAB_AGENT_CONTAINER}" | tr -d '\r')"
vlab::log "${sw} (${ip}): agent ${image} with ${agent_args[*]}"

# restart_agent ARGS... restarts the agent on the switch with other flags,
# with the mounts and fixed flags of redeploy_agent.sh.
restart_agent() {
  vlab::ssh "${ip}" "bash -s -- $(printf '%q ' "${VLAB_AGENT_CONTAINER}" "${image}" "$@")" <<'EOF'
set -eu
name="$1" image="$2"
shift 2
tls=/etc/sonic-operator-agent-lab
# The Docker socket only for an agent with SONiC container access, as in
# redeploy_agent.sh.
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
# /etc/sonic stays read-only: the lab sends only NTP to the host write path,
# which writes /etc/chrony. A management or SNMP change writes into
# /etc/sonic itself (a new file renamed over the old one, so a mount of the
# single file does not do), and the agent refuses it, naming /etc/sonic,
# before anything is written.
docker rm -f "${name}" >/dev/null
# shellcheck disable=SC2086 # sock and units are lists of mount flags
docker run -d --user 0 ${sock} ${units} --name "${name}" --entrypoint /switch-agent-server --network host --restart unless-stopped \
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

# configdb prints CONFIG_DB as sorted JSON: {"KEY": {"field": "value"}}.
configdb() {
  vlab::ssh "${ip}" python3 - <<'EOF'
import json, redis
r = redis.Redis(host="127.0.0.1", port=6379, db=4, decode_responses=True)
print(json.dumps({k: r.hgetall(k) for k in r.keys("*") if r.type(k) == "hash"}, sort_keys=True))
EOF
}
cdb() { vlab::ssh "${ip}" "sonic-db-cli CONFIG_DB $*" | tr -d '\r'; }
key_exists() { [[ "$(cdb EXISTS "'$1'")" == "1" ]]; }
ownership_present() { vlab::ssh "${ip}" "sudo test -s '${ownership_file}'"; }

sc_field() { kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o jsonpath="$1" 2>/dev/null || true; }
configured_reason() { sc_field '{.status.conditions[?(@.type=="Configured")].reason}'; }

# applied_after GEN: a generation after GEN is applied.
applied_after() {
  local g a
  g="$(sc_field '{.metadata.generation}')"
  a="$(sc_field '{.status.appliedGeneration}')"
  [[ -n "${g}" && "${g}" != "$1" && "${a}" == "${g}" ]]
}
# wait_applied GEN WHAT: waits until a generation after GEN is applied.
wait_applied() {
  if ! vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "$2" applied_after "$1"; then
    kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o yaml >&2 || true
    vlab::die "$2: not applied"
  fi
  vlab::log "$2: generation $(sc_field '{.metadata.generation}') applied, Configured reason $(configured_reason)"
}

vrf() { # NAME VRF
  kubectl apply -f - >/dev/null <<EOF
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchVRF
metadata:
  name: ${P}-$1
spec:
  switchRef:
    name: ${sw}
  managementPolicy: Manage
  name: $2
EOF
}
l3() { # ADDRESSES (a JSON list body)
  kubectl apply -f - >/dev/null <<EOF
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchL3Interface
metadata:
  name: ${P}-l3
spec:
  switchRef:
    name: ${sw}
  managementPolicy: Manage
  name: ${port}
  addresses: [$1]
EOF
}

agent_restarted=0
seeded=0
ownership_backup=""
cleanup() {
  set +e
  # The record and the agent's own ceiling come back first, so that the
  # generation without the scenario's objects deletes them.
  if [[ -n "${ownership_backup:-}" ]]; then
    vlab::ssh "${ip}" "sudo test -s '${ownership_file}' || sudo cp -p '${ownership_backup}' '${ownership_file}'; sudo rm -f '${ownership_backup}'"
  fi
  if ((agent_restarted)); then
    restart_agent "${agent_args[@]}"
  fi
  kubectl annotate switchconfig -n "${SC_NAMESPACE}" "${sw}" "sonic.k8c.io/confirm-ownership-" >/dev/null 2>&1
  kubectl delete switchvrf "${P}-adopt" "${P}-new" "${P}-wipe" "${P}-tail" "${P}-ro" --ignore-not-found --wait=false >/dev/null 2>&1
  kubectl delete switchl3interface "${P}-l3" --ignore-not-found --wait=false >/dev/null 2>&1
  if ((seeded)); then
    cdb DEL "'VRF|Vrf040foreign'" "'VRF|Vrf040adopt'" >/dev/null
  fi
  [[ -z "${work:-}" ]] || rm -rf "${work}"
}
trap cleanup EXIT

kubectl get namespace "${SC_NAMESPACE}" >/dev/null 2>&1 || kubectl create namespace "${SC_NAMESPACE}" >/dev/null
# The last front-panel port, which has no lab link, gets an owned address
# next to the lab's own (foreign) interface configuration.
port="$(cdb KEYS "'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -V | tail -1)"
[[ -n "${port}" ]] || vlab::die "${sw}: no front-panel port"
addr1="198.51.100.1/30"
addr2="198.51.100.5/30"
owned_l3=("INTERFACE|${port}" "INTERFACE|${port}|${addr1}" "INTERFACE|${port}|${addr2}")
for k in "VRF|Vrf040adopt" "VRF|Vrf040new" "VRF|Vrf040foreign" "VRF|Vrf040wipe" "VRF|Vrf040tail" "VRF|Vrf040ro" "INTERFACE|${port}|${addr1}" "INTERFACE|${port}|${addr2}"; do
  ! key_exists "${k}" || vlab::die "${sw}: ${k} exists before the scenario"
done
ownership_present || vlab::die "${sw}: no ownership record at ${ownership_file}"

# Foreign configuration: a VRF the operator never manages and a VRF that it
# adopts. Ethernet124 and its lab address are foreign too: the owned address
# is added next to them. (A VRF cannot carry a foreign field here: the
# agent refuses VRF fields other than NULL as interface dependencies.)
cdb HSET "'VRF|Vrf040foreign'" NULL NULL >/dev/null
cdb HSET "'VRF|Vrf040adopt'" NULL NULL >/dev/null
seeded=1
sleep 5
before="$(configdb)"
[[ -n "${before}" ]] || vlab::die "${sw}: cannot read CONFIG_DB"
work="$(mktemp -d)"
printf '%s\n' "${before}" >"${work}/before.json"

# unchanged_except KEYS...: CONFIG_DB equals the seeded state apart from KEYS.
unchanged_except() {
  local now filter
  now="$(configdb)"
  printf '%s\n' "${now}" >"${work}/now.json"
  filter='del(.[$ARGS.positional[]])'
  if ! diff <(jq -S --args "${filter}" "$@" <"${work}/before.json") <(jq -S --args "${filter}" "$@" <"${work}/now.json") >"${work}/diff" 2>&1; then
    cat "${work}/diff" >&2
    return 1
  fi
}

# 1. Adopt and create.
generation="$(sc_field '{.metadata.generation}')"
vrf adopt Vrf040adopt
vrf new Vrf040new
l3 "\"${addr1}\""
wait_applied "${generation}" "adopt Vrf040adopt, create Vrf040new and ${addr1} on ${port}"
key_exists "VRF|Vrf040new" || vlab::die "VRF|Vrf040new not created"
key_exists "INTERFACE|${port}|${addr1}" || vlab::die "${addr1} not created on ${port}"
unchanged_except "VRF|Vrf040new" "${owned_l3[@]}" || vlab::die "adoption changed a key the operator does not own (diff above)"

# 2. Change an owned object. The network engine writes additively: removing
# an owned field inside a change is refused ("outside additive scope"), so
# the change adds a second address.
generation="$(sc_field '{.metadata.generation}')"
l3 "\"${addr1}\", \"${addr2}\""
wait_applied "${generation}" "add ${addr2} on ${port}"
key_exists "INTERFACE|${port}|${addr1}" || vlab::die "${addr1} lost on ${port}"
key_exists "INTERFACE|${port}|${addr2}" || vlab::die "${addr2} not created on ${port}"
unchanged_except "VRF|Vrf040new" "${owned_l3[@]}" || vlab::die "the change touched a key the operator does not own (diff above)"

# 3. Delete the owned objects: created keys go, the adopted key and every
# foreign key stay as they were.
generation="$(sc_field '{.metadata.generation}')"
kubectl delete switchvrf "${P}-adopt" "${P}-new" >/dev/null
kubectl delete switchl3interface "${P}-l3" >/dev/null
wait_applied "${generation}" "delete the owned objects"
! key_exists "VRF|Vrf040new" || vlab::die "VRF|Vrf040new not deleted"
! key_exists "INTERFACE|${port}|${addr1}" || vlab::die "${addr1} not deleted from ${port}"
! key_exists "INTERFACE|${port}|${addr2}" || vlab::die "${addr2} not deleted from ${port}"
unchanged_except || vlab::die "deleting owned objects changed a key the operator did not create (diff above)"
vlab::log "adopt, change and delete kept every foreign key and field"

# 4. A lost ownership record: OwnershipUnknown and no deletes.
generation="$(sc_field '{.metadata.generation}')"
vrf wipe Vrf040wipe
wait_applied "${generation}" "create Vrf040wipe"
key_exists "VRF|Vrf040wipe" || vlab::die "VRF|Vrf040wipe not created"
ownership_backup="${ownership_file}.vlab-040"
vlab::ssh "${ip}" "sudo cp -p '${ownership_file}' '${ownership_backup}' && sudo rm -f '${ownership_file}'"
generation="$(sc_field '{.metadata.generation}')"
kubectl delete switchvrf "${P}-wipe" >/dev/null
wait_applied "${generation}" "drop Vrf040wipe without an ownership record"
unknown() { [[ "$(configured_reason)" == "OwnershipUnknown" ]]; }
vlab::wait_for 120 5 "Configured reason OwnershipUnknown" unknown || vlab::die "Configured reason is $(configured_reason), want OwnershipUnknown"
sleep 30
key_exists "VRF|Vrf040wipe" || vlab::die "VRF|Vrf040wipe was deleted without an ownership record"
! ownership_present || vlab::die "the agent wrote an ownership record without a confirmation"
vlab::log "without the record: OwnershipUnknown, VRF|Vrf040wipe kept"

# With the record back, the next generation deletes the dropped claim.
vlab::ssh "${ip}" "sudo cp -p '${ownership_backup}' '${ownership_file}'"
generation="$(sc_field '{.metadata.generation}')"
vrf tail Vrf040tail
wait_applied "${generation}" "the next generation with the record back"
! key_exists "VRF|Vrf040wipe" || vlab::die "VRF|Vrf040wipe not deleted with the record back"
[[ "$(configured_reason)" != "OwnershipUnknown" ]] || vlab::die "still OwnershipUnknown with the record back"

# An operator's confirmation rebuilds a lost record. The backup is taken
# again, so that a failure here restores the claims of Vrf040tail.
vlab::ssh "${ip}" "sudo cp -p '${ownership_file}' '${ownership_backup}' && sudo rm -f '${ownership_file}'"
generation="$(sc_field '{.metadata.generation}')"
kubectl annotate switchconfig -n "${SC_NAMESPACE}" "${sw}" --overwrite "sonic.k8c.io/confirm-ownership=${generation}" >/dev/null
vlab::wait_for 180 5 "the confirmed record" ownership_present || vlab::die "the confirmation did not rebuild the ownership record"
kubectl annotate switchconfig -n "${SC_NAMESPACE}" "${sw}" "sonic.k8c.io/confirm-ownership-" >/dev/null
vlab::ssh "${ip}" "sudo rm -f '${ownership_backup}'"
ownership_backup=""
generation="$(sc_field '{.metadata.generation}')"
kubectl delete switchvrf "${P}-tail" >/dev/null
wait_applied "${generation}" "drop Vrf040tail after the confirmation"
! key_exists "VRF|Vrf040tail" || vlab::die "VRF|Vrf040tail not deleted after the confirmation"
unchanged_except || vlab::die "the ownership steps changed a key the operator did not create (diff above)"
vlab::log "with the record back and after a confirmation, dropped claims are deleted"

# 5. Local write ceiling observe-only: owned keys are refused and reported.
ro_args=()
for a in "${agent_args[@]}"; do
  case "${a}" in
  -write-ceiling=* | --write-ceiling=*) ;;
  *) ro_args+=("${a}") ;;
  esac
done
agent_restarted=1
restart_agent -write-ceiling=observe-only "${ro_args[@]}"
generation="$(sc_field '{.metadata.generation}')"
vrf ro Vrf040ro
refused() {
  local g
  g="$(sc_field '{.metadata.generation}')"
  [[ "${g}" != "${generation}" ]] &&
    [[ "$(sc_field '{.status.conditions[?(@.type=="Configured")].status}')" == "False" ]] &&
    grep -q "vlab-040-ro" <<<"$(sc_field '{.status.conditions[?(@.type=="Configured")].message}')" &&
    grep -q "write ceiling" <<<"$(kubectl get switchvrf "${P}-ro" -o jsonpath='{.status.conditions[*].message}' 2>/dev/null)"
}
if ! vlab::wait_for 300 5 "the generation to be refused by the write ceiling" refused; then
  kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o yaml >&2 || true
  vlab::die "the observe-only ceiling did not refuse and report the generation"
fi
vlab::log "observe-only: SwitchConfig $(sc_field '{.status.conditions[?(@.type=="Configured")].message}'); ${P}-ro: $(kubectl get switchvrf "${P}-ro" -o jsonpath='{.status.conditions[?(@.type=="Applied")].message}')"
! key_exists "VRF|Vrf040ro" || vlab::die "VRF|Vrf040ro written under an observe-only ceiling"
# The object's finalizer needs the agent: delete it without waiting and
# restore the agent's own ceiling first.
kubectl delete switchvrf "${P}-ro" --wait=false >/dev/null
restart_agent "${agent_args[@]}"
agent_restarted=0
ro_gone() { ! kubectl get switchvrf "${P}-ro" >/dev/null 2>&1; }
vlab::wait_for 300 5 "${P}-ro to be deleted" ro_gone || vlab::die "${P}-ro was not deleted"
converged() { [[ "$(sc_field '{.status.appliedGeneration}')" == "$(sc_field '{.metadata.generation}')" ]]; }
vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "convergence with the agent's own ceiling" converged ||
  vlab::die "${sw}: no convergence after the observe-only ceiling"
unchanged_except || vlab::die "CONFIG_DB differs from the seeded state at the end (diff above)"
vlab::log "${sw}: brownfield adoption kept every foreign key; ownership and ceiling enforced"
