#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: show commands in the bgp container with the published agent
# image.
#
# The switchlet leaf from 050 (enrolled first if it is not) is restarted with
# --switchlet-commands and SONiC container access (the Docker socket mounted,
# --sonic-container-socket). The agent image has no docker CLI, so
# `kubectl sonic show SWITCH bgp-summary` and `ip-route` succeed only if
# vtysh in the bgp container runs through the Docker Engine API. Their output
# is FRR's JSON. The agent is then restarted as the switchlet it was, so 060
# and 070 find it as 050 left it.
#
# First, a VLAN through the switchlet (#140, slice 1): a SwitchVLAN on the
# switchlet leaf is compiled into its SwitchConfig, and the switchlet applies
# that generation. The VLAN is then in CONFIG_DB and in config_db.json, with
# one of the last front-panel ports as its tagged member; that port's routed
# configuration is taken away first and restored exactly afterwards (as in
# 042). The SwitchVLAN is deleted again; the switchlet's VLANs are Additive
# and the VLAN stays on the switch, so the scenario removes it from CONFIG_DB
# itself, but only once the generation without it is applied.
#
# Needs VLAB_ENROLLMENT=1 (see 050); skipped otherwise.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

vlab::require go
sl::require
sl::pick

plugin="${VLAB_WORK_DIR}/kubectl-sonic"
vlab::log "building kubectl-sonic"
(cd "${REPO_ROOT}" && go build -o "${plugin}" ./cmd/kubectl-sonic)
sonic() {
  "${plugin}" --kubeconfig "${VLAB_KUBECONFIG}" --context "${VLAB_KUBE_CONTEXT}" "$@"
}

sl::ensure_switchlet

# A VLAN through the switchlet's SwitchConfig.
P="vlab-055"
V=755
cdb() { sl::cdb "${SL_IP}" "$1"; }
in_effect() { [[ "$(vlab::ssh "${SL_IP}" "sonic-db-cli APPL_DB EXISTS 'VLAN_MEMBER_TABLE:Vlan${V}:$1'" | tr -d '\r')" == "1" ]]; }
left_effect() { ! in_effect "$1"; }
[[ "$(cdb "EXISTS 'VLAN|Vlan${V}'")" == "0" ]] || vlab::die "${SL_SW}: Vlan${V} exists before the scenario"
work="$(mktemp -d)"
# The member is a front-panel port without lab link (the last three have
# none) that is no port channel or VLAN member. The lab's addresses make
# those ports routed ports, which cannot be VLAN members: as in 042, their
# INTERFACE keys are taken away for the scenario and put back afterwards,
# provided they hold no field but the NULL placeholder, so the restore is
# exact (and checked).
port=""
while read -r p; do
  [[ -n "${p}" ]] || continue
  [[ -z "$(cdb "KEYS 'PORTCHANNEL_MEMBER|*|${p}'")" && -z "$(cdb "KEYS 'VLAN_MEMBER|*|${p}'")" ]] || continue
  { cdb "KEYS 'INTERFACE|${p}'"; cdb "KEYS 'INTERFACE|${p}|*'"; } | sed '/^$/d' | sort >"${work}/interfaces"
  restorable=1
  : >"${work}/fields"
  while read -r key; do
    fields="$(cdb "HGETALL '${key}'" </dev/null)"
    rest="${fields//NULL/}"
    if [[ "${fields}" != *NULL* || -n "${rest//[^[:alnum:]]/}" ]]; then
      restorable=0
      break
    fi
    printf '%s\t%s\n' "${key}" "${fields}" >>"${work}/fields"
  done <"${work}/interfaces"
  if ((restorable)); then
    port="${p}"
    break
  fi
done < <(cdb "KEYS 'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -V | tail -3)
members=""
if [[ -n "${port}" ]]; then
  members="$(printf '{"interfaceName": "%s", "taggingMode": "tagged"}' "${port}")"
else
  : >"${work}/interfaces"
  vlab::log "${SL_SW}: no front-panel port whose routed configuration can be restored exactly; Vlan${V} is created without members, and the member path is not exercised"
fi

vlan_created=0
interfaces_taken=0
# restore_interfaces puts the INTERFACE keys of the member back, the
# interfaces before their addresses, and checks them field for field.
restore_interfaces() {
  local key fields got bad=0
  while read -r key; do
    cdb "HSET '${key}' NULL NULL" </dev/null >/dev/null
  done <"${work}/interfaces"
  while IFS=$'\t' read -r key fields; do
    got="$(cdb "HGETALL '${key}'" </dev/null)"
    if [[ "${got}" != "${fields}" ]]; then
      vlab::log "ERROR: ${SL_SW}: ${key} is '${got}' after the restore, was '${fields}'"
      bad=1
    fi
  done <"${work}/fields"
  return "${bad}"
}
# vlan_cleanup deletes the SwitchVLAN and, once the switchlet applied the
# generation without it, removes Vlan755 (Additive: the switch keeps it) and
# restores the member's routed configuration. It changes nothing by hand
# when that generation is not seen applied: the switchlet may still hold
# the VLAN then. It fails, naming what is left, on any problem.
vlan_cleanup() {
  local g left
  if ! ((vlan_created)); then
    # Stopped before the SwitchVLAN: only the routed configuration to restore.
    if ((interfaces_taken)) && ! { restore_interfaces && vlab::sync_saved_config "${SL_IP}"; }; then
      vlab::log "ERROR: ${SL_SW}: the routed configuration of ${port} was not restored exactly"
      return 1
    fi
    return 0
  fi
  left="SwitchVLAN ${P}, Vlan${V}${port:+ with member ${port}} in CONFIG_DB of ${SL_SW}"
  ((interfaces_taken)) && left+=", and the INTERFACE keys of ${port} taken away ($(paste -sd' ' "${work}/interfaces"); restore each with sonic-db-cli CONFIG_DB HSET KEY NULL NULL, interfaces first)"
  g="$(sl::sc_generation "${SL_SW}")"
  if ! kubectl delete switchvlan "${P}" --ignore-not-found >/dev/null; then
    vlab::log "ERROR: ${SL_SW}: cannot delete SwitchVLAN ${P}; left: ${left}"
    return 1
  fi
  left="${left#SwitchVLAN "${P}", }"
  if ! sl::wait_sc_generation_after "${SL_SW}" "${g}" ||
    ! vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${SL_SW}: the generation without Vlan${V}" sl::applied_after "${SL_SW}" "${g}"; then
    kubectl get switchconfig -n "${SL_NAMESPACE}" "${SL_SW}" -o yaml >&2 || true
    vlab::log "ERROR: ${SL_SW}: the generation without Vlan${V} was not applied, so nothing is removed by hand; left: ${left}. Remove them once the switchlet applied a generation without Vlan${V}"
    return 1
  fi
  if [[ -n "${port}" ]]; then
    cdb "DEL 'VLAN_MEMBER|Vlan${V}|${port}'" >/dev/null
    if ! vlab::wait_for 60 2 "${port} to leave Vlan${V} in APPL_DB" left_effect "${port}"; then
      vlab::log "ERROR: ${SL_SW}: ${port} does not leave Vlan${V}; left: ${left}"
      return 1
    fi
  fi
  cdb "DEL 'VLAN|Vlan${V}'" >/dev/null
  if ((interfaces_taken)) && ! restore_interfaces; then
    vlab::log "ERROR: ${SL_SW}: the routed configuration of ${port} was not restored exactly"
    return 1
  fi
  vlab::sync_saved_config "${SL_IP}"
}
restarted=0
cleanup() {
  local rc=$? failed=0
  set +e
  vlan_cleanup || failed=1
  if ((restarted)); then
    sl::start_switchlet
    vlab::wait_for 120 3 "${SL_SW}: the switchlet back without container access" sl::enrolled ||
      vlab::log "${SL_SW}: the switchlet did not reconnect after the restart"
  fi
  rm -rf "${work}"
  if ((failed && rc == 0)); then
    exit 1
  fi
}
trap cleanup EXIT

if [[ -s "${work}/interfaces" ]]; then
  interfaces_taken=1
  # Addresses first, then the interfaces.
  while read -r key; do
    cdb "DEL '${key}'" </dev/null >/dev/null
  done < <(sort -r "${work}/interfaces")
  vlab::sync_saved_config "${SL_IP}"
  vlab::log "${SL_SW}: took the routed configuration of ${port} away for the scenario"
fi

gen="$(sl::sc_generation "${SL_SW}")"
vlan_created=1
kubectl apply -f - >/dev/null <<EOF
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchVLAN
metadata:
  name: ${P}
  labels:
    vlab.sonic.k8c.io/scenario: switchlet
spec:
  switchRef:
    name: ${SL_SW}
  vlanID: ${V}
  managementPolicy: Manage
  members: [${members}]
EOF
sl::wait_sc_generation_after "${SL_SW}" "${gen}" || vlab::die "${SL_SW}: the compiler wrote no generation with Vlan${V}"
[[ "$(sl::sc_field "${SL_SW}" "{.spec.vlans[?(@.id==${V})].id}")" == "${V}" ]] ||
  vlab::die "${SL_SW}: the SwitchConfig does not declare Vlan${V}: $(sl::sc_field "${SL_SW}" '{.spec.vlans}')"
sl::wait_applied "${SL_SW}" "${gen}" "${SL_SW}: generation with Vlan${V} from its switchlet"
[[ "$(sl::sc_field "${SL_SW}" '{.status.conditions[?(@.type=="Configured")].status}')" == "True" ]] ||
  vlab::die "${SL_SW}: Configured is not True: $(sl::sc_field "${SL_SW}" '{.status.conditions[?(@.type=="Configured")].message}')"
[[ "$(cdb "EXISTS 'VLAN|Vlan${V}'")" == "1" ]] || vlab::die "${SL_SW}: VLAN|Vlan${V} is not in CONFIG_DB"
vlab::ssh "${SL_IP}" "sudo python3 -c 'import json, sys; sys.exit(0 if \"Vlan${V}\" in json.load(open(\"/etc/sonic/config_db.json\")).get(\"VLAN\", {}) else 1)'" ||
  vlab::die "${SL_SW}: Vlan${V} was applied but is not in config_db.json"
if [[ -n "${port}" ]]; then
  [[ "$(cdb "HGET 'VLAN_MEMBER|Vlan${V}|${port}' tagging_mode")" == "tagged" ]] ||
    vlab::die "${SL_SW}: ${port} is not a tagged member of Vlan${V}"
fi
vlab::log "${SL_SW}: the switchlet applied and persisted Vlan${V}${port:+ with ${port} tagged}"

# The flags the switchlet is restarted with afterwards: those of push
# delivery, which sl::start_switchlet keeps the first time.
if [[ ! -s "${SL_ARGS_FILE}" ]]; then
  sl::agent_args >"${SL_ARGS_FILE}"
fi
mapfile -t args <"${SL_ARGS_FILE}"
image="$(vlab::ssh "${SL_IP}" "docker inspect -f '{{.Config.Image}}' ${VLAB_AGENT_CONTAINER}" | tr -d '\r')"
# docker exec exits 126 or 127 when the program cannot be started.
rc=0
vlab::ssh "${SL_IP}" "docker exec ${VLAB_AGENT_CONTAINER} docker" >/dev/null 2>&1 || rc=$?
((rc == 126 || rc == 127)) || vlab::skip "the agent image ${image} on ${SL_SW} has a docker CLI (exit ${rc}); this scenario needs the published image"

vlab::log "${SL_SW}: restarting the switchlet with --switchlet-commands and SONiC container access"
restarted=1
sl::run_agent "${args[@]}" -switchlet -switchlet-serial-number "$(sl::serial)" \
  -switchlet-commands -sonic-container-socket /var/run/docker.sock
vlab::wait_for 120 3 "${SL_SW}: the switchlet to reconnect" sl::enrolled ||
  vlab::die "${SL_SW}: the switchlet did not reconnect with --switchlet-commands"
vlab::ssh "${SL_IP}" "docker logs ${VLAB_AGENT_CONTAINER} 2>&1 | grep -q 'SONiC container access on'" ||
  vlab::die "${SL_SW}: the agent does not report SONiC container access"

# show_json WHAT: the command succeeds and its output is one JSON object.
show_json() {
  local out err
  err="$(mktemp)"
  if ! out="$(sonic show "${SL_SW}" "$1" --timeout 30s --wait 120s 2>"${err}")"; then
    vlab::log "${SL_SW}: kubectl sonic show $1 failed:"$'\n'"${out}"$'\n'"$(cat "${err}")"
    rm -f "${err}"
    return 1
  fi
  rm -f "${err}"
  # kubectl sonic may add a [message] line after the output.
  if ! jq -en 'input | type == "object"' >/dev/null 2>&1 <<<"${out}"; then
    vlab::log "${SL_SW}: kubectl sonic show $1 is not FRR's JSON:"$'\n'"${out:0:2000}"
    return 1
  fi
  vlab::log "${SL_SW}: kubectl sonic show $1: $(jq -cn 'input | keys' <<<"${out}" 2>/dev/null)"
}
show_json bgp-summary || vlab::die "${SL_SW}: ShowBGPSummary did not run in the bgp container"
show_json ip-route || vlab::die "${SL_SW}: ShowIPRoute did not run in the bgp container"

vlab::log "PASS: ${SL_SW} applies Vlan${V} from its switchlet, and runs ShowBGPSummary and ShowIPRoute in the bgp container through the Docker Engine API from the published agent image"
