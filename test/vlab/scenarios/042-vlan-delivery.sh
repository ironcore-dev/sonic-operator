#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: VLANs through the SwitchConfig delivery.
#
# A SwitchVLAN with reconcilePolicy Owned adopts a VLAN that already has a
# member, adds a member of its own, drops it again, and leaves the foreign
# member alone. The dropped port then becomes the untagged member of another
# VLAN. With vlanmgrd halted, a removal never takes effect: the generation is
# rolled back, reported in status.failedGeneration and not saved. The port
# then moves back, untagged, by one change to both SwitchVLANs: the removal
# takes effect before the addition and no generation is latched. Deleting a
# SwitchVLAN with deletionPolicy Orphan keeps its VLAN; with Delete (#138) the
# members the operator added go, and the VLAN too when the operator created it
# and nothing else is left in it.
#
# Needs what 040-brownfield-adoption needs.

# A && B || vlab::die is meant: vlab::die exits.
# shellcheck disable=SC2015

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

SC_NAMESPACE="sonic-switches"
P="vlab-042"
V1=742
V2=743
V3=744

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
agent_args="$(vlab::ssh "${ip}" "docker inspect -f '{{.Args}}' ${VLAB_AGENT_CONTAINER}")"
grep -q -- '-switchconfig-transactions' <<<"${agent_args}" && grep -q -- '-switchconfig-ownership-file' <<<"${agent_args}" ||
  vlab::skip "the agent on ${sw} runs without -switchconfig-transactions and -switchconfig-ownership-file (set AGENT_ARGS for redeploy_agent.sh)"

cdb() { vlab::ssh "${ip}" "sonic-db-cli CONFIG_DB $*" | tr -d '\r'; }
configured() { [[ "$(cdb HGET "'VLAN_MEMBER|Vlan$1|$2'" tagging_mode)" == "$3" ]]; }
absent() { [[ "$(cdb EXISTS "'VLAN_MEMBER|Vlan$1|$2'")" == "0" ]]; }
in_effect() { [[ "$(vlab::ssh "${ip}" "sonic-db-cli APPL_DB EXISTS 'VLAN_MEMBER_TABLE:Vlan$1:$2'" | tr -d '\r')" == "1" ]]; }
saved() { # VLAN PORT: the membership is in config_db.json
  vlab::ssh "${ip}" "sudo python3 -c 'import json, sys; sys.exit(0 if \"Vlan$1|$2\" in json.load(open(\"/etc/sonic/config_db.json\")).get(\"VLAN_MEMBER\", {}) else 1)'"
}
sc_field() { kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o jsonpath="$1" 2>/dev/null || true; }
applied_after() {
  local g
  g="$(sc_field '{.metadata.generation}')"
  [[ -n "${g}" && "${g}" != "$1" && "$(sc_field '{.status.appliedGeneration}')" == "${g}" ]]
}
wait_applied() { # GEN WHAT
  if ! vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "$2" applied_after "$1"; then
    kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o yaml >&2 || true
    kubectl get switchvlan "${P}-1" "${P}-2" -o yaml >&2 || true
    vlab::die "$2: not applied"
  fi
  vlab::log "$2: generation $(sc_field '{.metadata.generation}') applied"
}
vlan() { # NAME ID MEMBERS (a JSON list body) [DELETION POLICY]
  kubectl apply -f - >/dev/null <<EOF
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchVLAN
metadata:
  name: ${P}-$1
spec:
  switchRef:
    name: ${sw}
  vlanID: $2
  managementPolicy: Manage
  reconcilePolicy: Owned
  deletionPolicy: ${4:-Orphan}
  members: [$3]
EOF
}
member() { printf '{"interfaceName": "%s", "taggingMode": "%s"}' "$1" "$2"; }
ready() { [[ "$(kubectl get switchvlan "${P}-$1" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')" == "True" ]]; }

work="$(mktemp -d)"
seeded=0
cleanup() {
  set +e
  vlab::ssh "${ip}" "sudo pkill -CONT -x vlanmgrd"
  kubectl delete switchvlan "${P}-1" "${P}-2" "${P}-3" --ignore-not-found >/dev/null 2>&1
  if ((seeded)); then
    sleep 20
    for v in "${V1}" "${V2}" "${V3}"; do
      for p in "${ports[@]}"; do cdb DEL "'VLAN_MEMBER|Vlan${v}|${p}'" >/dev/null; done
    done
    sleep 5
    cdb DEL "'VLAN|Vlan${V1}'" "'VLAN|Vlan${V2}'" "'VLAN|Vlan${V3}'" >/dev/null
    sleep 5
    # The routed-port configuration of the lab that the scenario took away.
    while read -r key; do
      cdb HSET "'${key}'" NULL NULL </dev/null >/dev/null
    done <"${work}/interfaces"
    vlab::sync_saved_config "${ip}"
  fi
  rm -rf "${work}"
}
trap cleanup EXIT

kubectl get namespace "${SC_NAMESPACE}" >/dev/null 2>&1 || kubectl create namespace "${SC_NAMESPACE}" >/dev/null

# The last three front-panel ports have no lab link. The lab's addresses on
# them make them routed ports, which cannot be VLAN members.
mapfile -t ports < <(cdb KEYS "'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -V | tail -3)
((${#ports[@]} == 3)) || vlab::die "${sw}: fewer than three front-panel ports"
foreign="${ports[0]}" a="${ports[1]}" b="${ports[2]}"
for v in "${V1}" "${V2}" "${V3}"; do
  [[ "$(cdb EXISTS "'VLAN|Vlan${v}'")" == "0" ]] || vlab::die "${sw}: Vlan${v} exists before the scenario"
done
for p in "${ports[@]}"; do
  cdb KEYS "'INTERFACE|${p}'"
  cdb KEYS "'INTERFACE|${p}|*'"
done | sed '/^$/d' >"${work}/interfaces"
while read -r key; do
  fields="$(cdb HGETALL "'${key}'" </dev/null)"
  [[ "${fields}" == *NULL* ]] || vlab::skip "${sw}: ${key} has fields the scenario cannot restore: ${fields}"
done <"${work}/interfaces"
seeded=1
# Addresses first, then the interfaces.
while read -r key; do
  cdb DEL "'${key}'" </dev/null >/dev/null
done < <(sort -r "${work}/interfaces")
cdb HSET "'VLAN|Vlan${V1}'" vlanid "${V1}" >/dev/null
cdb HSET "'VLAN_MEMBER|Vlan${V1}|${foreign}'" tagging_mode tagged >/dev/null
vlab::wait_for 60 2 "the foreign member in APPL_DB" in_effect "${V1}" "${foreign}" || vlab::die "${sw}: Vlan${V1} does not take effect"
vlab::sync_saved_config "${ip}"
vlab::log "${sw} (${ip}): Vlan${V1} with the foreign member ${foreign}; ports ${a} and ${b} are free"

# 1. Adopt the VLAN and add a member.
generation="$(sc_field '{.metadata.generation}')"
vlan 1 "${V1}" "$(member "${a}" untagged)"
wait_applied "${generation}" "adopt Vlan${V1}, add ${a} untagged"
configured "${V1}" "${a}" untagged && in_effect "${V1}" "${a}" || vlab::die "${a} is not in Vlan${V1}"
saved "${V1}" "${a}" || vlab::die "${a} in Vlan${V1} is not saved"
configured "${V1}" "${foreign}" tagged || vlab::die "the foreign member ${foreign} changed"
vlab::wait_for 120 5 "SwitchVLAN Ready" ready 1 || vlab::die "${P}-1 is not Ready"

# 2. Replace the member: the operator's own goes, the foreign one stays.
generation="$(sc_field '{.metadata.generation}')"
vlan 1 "${V1}" "$(member "${b}" tagged)"
wait_applied "${generation}" "replace ${a} by ${b} in Vlan${V1}"
absent "${V1}" "${a}" && ! in_effect "${V1}" "${a}" || vlab::die "${a} is still in Vlan${V1}"
! saved "${V1}" "${a}" || vlab::die "${a} is still in Vlan${V1} in the saved configuration"
configured "${V1}" "${b}" tagged && in_effect "${V1}" "${b}" || vlab::die "${b} is not in Vlan${V1}"
configured "${V1}" "${foreign}" tagged && in_effect "${V1}" "${foreign}" || vlab::die "the foreign member ${foreign} was removed"

# 3. The freed port becomes the untagged member of another VLAN.
generation="$(sc_field '{.metadata.generation}')"
vlan 2 "${V2}" "$(member "${a}" untagged)"
wait_applied "${generation}" "create Vlan${V2} with ${a} untagged"
configured "${V2}" "${a}" untagged && in_effect "${V2}" "${a}" || vlab::die "${a} is not in Vlan${V2}"

# 4. A removal that does not take effect is rolled back.
saved_before="$(vlab::keep_saved_config "${ip}")"
[[ -n "${saved_before}" ]] || vlab::die "${sw}: cannot read the saved configuration"
vlab::ssh "${ip}" "sudo pkill -STOP -x vlanmgrd" || vlab::die "${sw}: cannot halt vlanmgrd"
generation="$(sc_field '{.metadata.generation}')"
vlan 1 "${V1}" ""
failed() {
  local g
  g="$(sc_field '{.metadata.generation}')"
  [[ "${g}" != "${generation}" && "$(sc_field '{.status.failedGeneration}')" == "${g}" ]]
}
if ! vlab::wait_for 180 5 "the removal to be rolled back" failed; then
  kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o yaml >&2 || true
  vlab::die "the removal without vlanmgrd was not rolled back"
fi
configured "${V1}" "${b}" tagged || vlab::die "the rollback did not restore ${b} in Vlan${V1}"
configured "${V1}" "${foreign}" tagged && configured "${V2}" "${a}" untagged || vlab::die "the rollback changed another member"
! ready 1 || vlab::die "${P}-1 is Ready although its removal was rolled back"
vlab::check_saved_config "${ip}" "${saved_before}" || vlab::die "the rolled-back generation changed the saved configuration"
vlab::ssh "${ip}" "sudo pkill -CONT -x vlanmgrd"
vlab::wait_for 60 2 "${b} in APPL_DB after the rollback" in_effect "${V1}" "${b}" || vlab::die "${b} is not in effect after the rollback"
vlab::log "the removal without vlanmgrd was rolled back: $(sc_field '{.status.conditions[?(@.type=="Configured")].message}')"

# 5. The next change goes through.
generation="$(sc_field '{.metadata.generation}')"
vlan 1 "${V1}" "$(member "${b}" tagged)"
wait_applied "${generation}" "the next generation after the rollback"

# 6. Move the untagged port from one VLAN to the other by one change to both
# SwitchVLANs (#139). The removal takes effect before the addition, and no
# generation is latched as failed.
generation="$(sc_field '{.metadata.generation}')"
vlan 2 "${V2}" ""
vlan 1 "${V1}" "$(member "${b}" tagged), $(member "${a}" untagged)"
moved() { configured "${V1}" "${a}" untagged && absent "${V2}" "${a}" && applied_after "${generation}"; }
if ! vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${a} to move from Vlan${V2} to Vlan${V1}" moved; then
  kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o yaml >&2 || true
  kubectl get switchvlan "${P}-1" "${P}-2" -o yaml >&2 || true
  vlab::die "${a} did not move from Vlan${V2} to Vlan${V1}"
fi
latched="$(sc_field '{.status.failedGeneration}')"
((${latched:-0} <= generation)) || vlab::die "moving ${a} latched generation ${latched} as failed"
in_effect "${V1}" "${a}" && ! in_effect "${V2}" "${a}" || vlab::die "the move of ${a} is not in effect"
saved "${V1}" "${a}" && ! saved "${V2}" "${a}" || vlab::die "the move of ${a} is not saved"
vlab::log "${a} moved from Vlan${V2} to Vlan${V1} untagged; generation $(sc_field '{.metadata.generation}') applied"

# 7. Deleting the SwitchVLANs (#138). Vlan${V1} (adopted, with the foreign
# member) and Vlan${V3} (created by the operator) have deletionPolicy Delete,
# Vlan${V2} (created by the operator, now empty) keeps Orphan.
generation="$(sc_field '{.metadata.generation}')"
vlan 1 "${V1}" "$(member "${b}" tagged), $(member "${a}" untagged)" Delete
vlan 3 "${V3}" "$(member "${b}" tagged)" Delete
wait_applied "${generation}" "Vlan${V3} with ${b} tagged, deletionPolicy Delete"
configured "${V3}" "${b}" tagged && in_effect "${V3}" "${b}" || vlab::die "${b} is not in Vlan${V3}"
generation="$(sc_field '{.metadata.generation}')"
kubectl delete switchvlan "${P}-1" "${P}-2" "${P}-3" >/dev/null
wait_applied "${generation}" "delete the SwitchVLANs"
vlan_absent() { [[ "$(cdb EXISTS "'VLAN|Vlan$1'")" == "0" ]]; }
vlan_gone() { [[ "$(vlab::ssh "${ip}" "sonic-db-cli APPL_DB EXISTS 'VLAN_TABLE:Vlan$1'" | tr -d '\r')" == "0" ]]; }
vlan_saved() { # VLAN: the VLAN is in config_db.json
  vlab::ssh "${ip}" "sudo python3 -c 'import json, sys; sys.exit(0 if \"Vlan$1\" in json.load(open(\"/etc/sonic/config_db.json\")).get(\"VLAN\", {}) else 1)'"
}
absent "${V1}" "${a}" && absent "${V1}" "${b}" || vlab::die "the members the operator added to Vlan${V1} are still there"
configured "${V1}" "${foreign}" tagged && in_effect "${V1}" "${foreign}" || vlab::die "deleting ${P}-1 removed the foreign member ${foreign}"
! vlan_absent "${V1}" || vlab::die "deleting ${P}-1 removed Vlan${V1}, which was there before"
vlan_absent "${V3}" && absent "${V3}" "${b}" || vlab::die "deleting ${P}-3 left Vlan${V3}, which the operator created"
vlab::wait_for 60 2 "Vlan${V3} to leave APPL_DB" vlan_gone "${V3}" || vlab::die "Vlan${V3} is still in effect"
! vlan_saved "${V3}" && ! saved "${V1}" "${a}" || vlab::die "the deletes are not saved"
! vlan_absent "${V2}" || vlab::die "deleting ${P}-2 with deletionPolicy Orphan removed Vlan${V2}"
vlab::log "${sw}: owned members were added, removed and rolled back; deleting removed only what the operator added; the foreign member stayed"
