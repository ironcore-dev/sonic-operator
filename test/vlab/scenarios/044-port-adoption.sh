#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: port fields through the SwitchConfig delivery.
#
# A SwitchInterface adopts the MTU of a port without a link. Ports are adopted,
# not changed: a different MTU is refused, so its generation is rolled back,
# reported in status.failedGeneration and not saved. The next correct one is
# applied. The port row never changes.
#
# Needs what 040-brownfield-adoption needs.

# A && B || vlab::die is meant: vlab::die exits.
# shellcheck disable=SC2015

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

SC_NAMESPACE="sonic-switches"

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
row() { cdb HGETALL "'PORT|${port}'"; }
sc_field() { kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o jsonpath="$1" 2>/dev/null || true; }
applied_after() {
  local g
  g="$(sc_field '{.metadata.generation}')"
  [[ -n "${g}" && "${g}" != "$1" && "$(sc_field '{.status.appliedGeneration}')" == "${g}" ]]
}
failed_after() {
  local g
  g="$(sc_field '{.metadata.generation}')"
  [[ -n "${g}" && "${g}" != "$1" && "$(sc_field '{.status.failedGeneration}')" == "${g}" ]]
}
dump() {
  kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o yaml >&2 || true
  kubectl get switchinterface "${name}" -o yaml >&2 || true
}
manage() { # MTU
  kubectl patch switchinterface "${name}" --type merge -p "{\"spec\":{\"managementPolicy\":\"Manage\",\"mtu\":$1}}" >/dev/null
}
applied() { [[ "$(kubectl get switchinterface "${name}" -o jsonpath='{.status.conditions[?(@.type=="Applied")].status}')" == "True" ]]; }

name=""
cleanup() {
  set +e
  if [[ -n "${name}" ]]; then
    kubectl patch switchinterface "${name}" --type merge -p '{"spec":{"managementPolicy":"Observe","mtu":null}}' >/dev/null 2>&1
  fi
}
trap cleanup EXIT

kubectl get namespace "${SC_NAMESPACE}" >/dev/null 2>&1 || kubectl create namespace "${SC_NAMESPACE}" >/dev/null

port="$(cdb KEYS "'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -V | tail -1)"
[[ -n "${port}" ]] || vlab::die "${sw}: no front-panel port"
mtu="$(cdb HGET "'PORT|${port}'" mtu)"
[[ "${mtu}" =~ ^[0-9]+$ ]] || vlab::die "${sw}: ${port} has no configured MTU"
other=$((mtu == 9000 ? 8900 : 9000))
name="$(kubectl get switchinterfaces -o json | jq -r --arg sw "${sw}" --arg port "${port}" \
  '.items[] | select(.spec.switchRef.name == $sw and .spec.nativeName == $port) | .metadata.name')"
[[ -n "${name}" ]] || vlab::die "${sw}: no SwitchInterface for ${port}"
before="$(row)"

# 1. Adopt the configured MTU.
generation="$(sc_field '{.metadata.generation}')"
manage "${mtu}"
vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "the adoption of ${port}" applied_after "${generation}" || { dump; vlab::die "${port} with MTU ${mtu} was not adopted"; }
vlab::wait_for 60 2 "Applied on ${name}" applied || { dump; vlab::die "${name} is not Applied"; }
[[ "$(row)" == "${before}" ]] || vlab::die "adopting ${port} changed it: $(row)"
vlab::log "${sw}: ${port} adopted with MTU ${mtu}"

# 2. A different MTU is refused and rolled back.
saved="$(vlab::keep_saved_config "${ip}")"
[[ -n "${saved}" ]] || vlab::die "${sw}: cannot read the saved configuration"
generation="$(sc_field '{.metadata.generation}')"
manage "${other}"
vlab::wait_for 180 5 "MTU ${other} to be refused" failed_after "${generation}" || { dump; vlab::die "MTU ${other} on ${port} was not refused"; }
[[ "$(row)" == "${before}" ]] || vlab::die "the refused generation changed ${port}: $(row)"
! applied || vlab::die "${name} is Applied although its generation was rolled back"
vlab::check_saved_config "${ip}" "${saved}" || vlab::die "the refused generation changed the saved configuration"
vlab::log "MTU ${other} refused: $(sc_field '{.status.conditions[?(@.type=="Configured")].message}')"

# 3. The next correct generation goes through.
generation="$(sc_field '{.metadata.generation}')"
manage "${mtu}"
vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "the generation after the refusal" applied_after "${generation}" || { dump; vlab::die "the corrected generation was not applied"; }
[[ "$(row)" == "${before}" ]] || vlab::die "${port} changed: $(row)"
vlab::log "${sw}: ${port} stayed as it was through adoption, refusal and correction"
