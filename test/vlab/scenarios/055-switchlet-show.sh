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
# a free front-panel port (no routed configuration) as its tagged member if
# the leaf has one; nothing is taken away to free a port. The SwitchVLAN is
# deleted again; the switchlet's VLANs are Additive and the VLAN stays on the
# switch, so the scenario removes it from CONFIG_DB itself, but only once a
# generation without it is applied.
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
# Exactly 0, so that an ssh error does not count as the member having left.
member_left() { [[ "$(vlab::ssh "${SL_IP}" "sonic-db-cli APPL_DB EXISTS 'VLAN_MEMBER_TABLE:Vlan${V}:$1'" </dev/null | tr -d '\r')" == "0" ]]; }
[[ "$(cdb "EXISTS 'VLAN|Vlan${V}'")" == "0" ]] || vlab::die "${SL_SW}: Vlan${V} exists before the scenario"
# The member is one of the last three front-panel ports (they have no lab
# link) that has no routed configuration and is no port channel or VLAN
# member. The scenario never takes configuration away to make a port free:
# without such a port the VLAN is created without members, and the member
# path is covered by the unit and envtest tests only.
port=""
while read -r p; do
  [[ -n "${p}" ]] || continue
  if [[ -z "$(cdb "KEYS 'INTERFACE|${p}'" </dev/null)" && -z "$(cdb "KEYS 'INTERFACE|${p}|*'" </dev/null)" &&
    -z "$(cdb "KEYS 'PORTCHANNEL_MEMBER|*|${p}'" </dev/null)" && -z "$(cdb "KEYS 'VLAN_MEMBER|*|${p}'" </dev/null)" ]]; then
    port="${p}"
    break
  fi
done < <(cdb "KEYS 'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -V | tail -3)
members=""
if [[ -n "${port}" ]]; then
  members="$(printf '{"interfaceName": "%s", "taggingMode": "tagged"}' "${port}")"
else
  vlab::log "${SL_SW}: no free front-panel port without routed configuration; Vlan${V} is created without members, and the member path is not exercised in the VLAB"
fi

vlan_created=0
# manual_step names what is left on the switch and how to remove it.
manual_step() {
  local steps=""
  [[ -z "${port}" ]] || steps+="sonic-db-cli CONFIG_DB DEL 'VLAN_MEMBER|Vlan${V}|${port}'; wait until APPL_DB has no VLAN_MEMBER_TABLE:Vlan${V}:${port}; "
  steps+="sonic-db-cli CONFIG_DB DEL 'VLAN|Vlan${V}'; sudo config save -y"
  printf 'left on %s: whatever of VLAN|Vlan%s%s is still in CONFIG_DB. Once the switchlet applied a generation without Vlan%s, run on the switch: %s' \
    "${SL_SW}" "${V}" "${port:+ and VLAN_MEMBER|Vlan${V}|${port}}" "${V}" "${steps}"
}
# vlan_gone_applied: the SwitchConfig no longer declares Vlan755 and that
# generation is applied.
vlan_gone_applied() {
  local g a
  g="$(sl::sc_field "${SL_SW}" '{.metadata.generation}')"
  a="$(sl::sc_field "${SL_SW}" '{.status.appliedGeneration}')"
  [[ -n "${g}" && "${a}" == "${g}" && -z "$(sl::sc_field "${SL_SW}" "{.spec.vlans[?(@.id==${V})].id}")" ]]
}
# vlan_cleanup deletes the SwitchVLAN and, once the switchlet applied a
# generation without Vlan755, removes the VLAN by hand (Additive: the switch
# keeps it). It makes no change by hand before that: the switchlet may still
# hold the VLAN. It fails, naming what is left, on any problem.
vlan_cleanup() {
  ((vlan_created)) || return 0
  if ! kubectl delete switchvlan "${P}" --ignore-not-found >/dev/null; then
    vlab::log "ERROR: ${SL_SW}: cannot delete SwitchVLAN ${P}; it and Vlan${V} are left. Delete the SwitchVLAN, then: $(manual_step)"
    return 1
  fi
  if ! vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${SL_SW}: an applied generation without Vlan${V}" vlan_gone_applied; then
    kubectl get switchconfig -n "${SL_NAMESPACE}" "${SL_SW}" -o yaml >&2 || true
    vlab::log "ERROR: ${SL_SW}: no generation without Vlan${V} was seen applied, so nothing was removed by hand; $(manual_step)"
    return 1
  fi
  if [[ "$(cdb "EXISTS 'VLAN|Vlan${V}'")" == "0" && -z "$(cdb "KEYS 'VLAN_MEMBER|Vlan${V}|*'")" ]]; then
    return 0 # never written to the switch
  fi
  if [[ -n "${port}" ]]; then
    cdb "DEL 'VLAN_MEMBER|Vlan${V}|${port}'" >/dev/null
    if ! vlab::wait_for 60 2 "${port} to leave Vlan${V} in APPL_DB" member_left "${port}"; then
      vlab::log "ERROR: ${SL_SW}: ${port} did not leave Vlan${V} in APPL_DB; $(manual_step)"
      return 1
    fi
  fi
  cdb "DEL 'VLAN|Vlan${V}'" >/dev/null
  if [[ "$(cdb "EXISTS 'VLAN|Vlan${V}'")" != "0" ]]; then
    vlab::log "ERROR: ${SL_SW}: VLAN|Vlan${V} is still in CONFIG_DB after it was deleted; $(manual_step)"
    return 1
  fi
  if ! vlab::sync_saved_config "${SL_IP}"; then
    vlab::log "ERROR: ${SL_SW}: Vlan${V} is gone from CONFIG_DB, but saving the configuration failed; config_db.json may still hold it. Run on the switch: sudo config save -y"
    return 1
  fi
}
restarted=0
cleanup() {
  local rc=$? failed=0
  trap '' TERM INT HUP PIPE
  set +e
  # The switchlet as it was first, so that it applies the generation
  # without the VLAN.
  if ((restarted)); then
    sl::start_switchlet
    vlab::wait_for 120 3 "${SL_SW}: the switchlet back without container access" sl::enrolled ||
      vlab::log "${SL_SW}: the switchlet did not reconnect after the restart"
  fi
  vlan_cleanup || failed=1
  # A cleanup failure fails the scenario, also a skipped one; an earlier
  # failure keeps its code.
  if ((failed)) && { ((rc == 0)) || ((rc == VLAB_SKIP_CODE)); }; then
    exit 1
  fi
}
trap cleanup EXIT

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
