#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: revocation.
#
# Bump spec.provisioningGeneration of the switchlet leaf from 050 (enrolled
# first if it is not). The old identity loses its access at once: kube-
# apiserver refuses its certificate the switch's own SwitchConfig and Lease,
# and RBAC no longer grants it anything. The switchlet stops renewing its
# Lease and logs the refusal, and the manager reports SwitchletConnected
# False. A generation written after the revocation never reaches the
# switch: not in CONFIG_DB, not in config_db.json, not applied. The other
# lab switches are unaffected: they stay Ready and still apply a new
# generation by push.
#
# Then ZTP runs again in the window the bump opened: the switchlet re-enrolls
# as the next identity with its existing key, without a restart, and applies
# the generation it missed. The old identity stays revoked.
#
# Needs VLAB_ENROLLMENT=1 (see 050); skipped otherwise.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

sl::require
sl::pick
P="vlab-060"
VRF="Vrf060"
VRF_OTHER="Vrf060other"

cleanup() {
  set +e
  kubectl delete switchvrf "${P}" "${P}-other" --ignore-not-found --wait=false >/dev/null 2>&1
}
trap cleanup EXIT

sl::ensure_switchlet
old_gen="$(sl::switch_field "${SL_SW}" '{.spec.provisioningGeneration}')"
old_identity="$(sl::identity "${old_gen}")"
other="${SL_OTHERS[0]}"
other_ip="$(kubectl get switch "${other}" -o jsonpath='{.spec.management.host}')"
other_state="$(sl::switch_field "${other}" '{.status.state}')"
! sl::vrf_exists "${SL_IP}" "${VRF}" || vlab::die "${SL_SW}: VRF|${VRF} exists before the scenario"
! sl::vrf_exists "${other_ip}" "${VRF_OTHER}" || vlab::die "${other}: VRF|${VRF_OTHER} exists before the scenario"

[[ "$(sl::api_status_from_switch "$(sl::sc_path "${SL_SW}")")" == 200 ]] ||
  vlab::die "${SL_SW}: ${old_identity} cannot read its own SwitchConfig before the revocation"
can_i() { # VERB RESOURCE
  kubectl auth can-i "$1" "$2" -n "${SL_NAMESPACE}" --as "${old_identity}" --as-group "${SL_GROUP}" --as-group system:authenticated 2>/dev/null || true
}
[[ "$(can_i get "switchconfigs.sonic.k8c.io/${SL_SW}")" == yes ]] ||
  vlab::die "${SL_SW}: RBAC does not grant ${old_identity} its SwitchConfig before the revocation"

vlab::sync_saved_config "${SL_IP}"
saved="$(vlab::keep_saved_config "${SL_IP}")"
since="$(vlab::ssh "${SL_IP}" "date -u +%Y-%m-%dT%H:%M:%SZ" | tr -d '\r')"

vlab::log "${SL_SW}: revoking ${old_identity} with spec.provisioningGeneration $((old_gen + 1))"
kubectl patch switch "${SL_SW}" --type=merge -p "{\"spec\": {\"provisioningGeneration\": $((old_gen + 1))}}" >/dev/null
revoked_at=${SECONDS}

# The certificate is refused at once, by every path.
refused() {
  [[ "$(sl::api_status_from_switch "$(sl::sc_path "${SL_SW}")")" == 403 ]] &&
    [[ "$(sl::api_status_from_switch "$(sl::lease_path "${SL_SW}")")" == 403 ]]
}
vlab::wait_for 30 2 "kube-apiserver to refuse ${old_identity}" refused ||
  vlab::die "${SL_SW}: ${old_identity} keeps its access $((SECONDS - revoked_at))s after the revocation"
vlab::log "${SL_SW}: kube-apiserver refuses ${old_identity} $((SECONDS - revoked_at))s after the revocation"
for r in "get switchconfigs.sonic.k8c.io/${SL_SW}" "watch switchconfigs.sonic.k8c.io/${SL_SW}" "update leases.coordination.k8s.io/${SL_SW}" \
  "patch switchconfigs.sonic.k8c.io/${SL_SW} --subresource=status" "get secrets/${SL_SW}" "get switchcommands.sonic.k8c.io/${SL_SW}"; do
  # shellcheck disable=SC2086 # r is a verb, a resource and maybe a flag
  [[ "$(can_i ${r})" == no ]] || vlab::die "${SL_SW}: RBAC still grants ${old_identity}: ${r}"
done
renewal="$(kubectl auth can-i get "certificatesigningrequests.certificates.k8s.io/sonic-switch-renewal-${SL_SW}" --as "${old_identity}" --as-group "${SL_GROUP}" 2>/dev/null || true)"
[[ "${renewal}" == no ]] || vlab::die "${SL_SW}: ${old_identity} can still read its renewal request"

# The switchlet reports it: it logs the refused Lease renewal, and the
# manager sees the Lease lapse.
disconnected() { [[ "$(sl::condition "${SL_SW}" SwitchletConnected status)" == "False" ]]; }
vlab::wait_for 180 5 "the manager to report ${SL_SW} disconnected" disconnected ||
  vlab::die "${SL_SW}: SwitchletConnected is still $(sl::condition "${SL_SW}" SwitchletConnected reason) after the revocation"
vlab::log "${SL_SW}: SwitchletConnected False ($(sl::condition "${SL_SW}" SwitchletConnected reason)): $(sl::condition "${SL_SW}" SwitchletConnected message)"
log_refused() { sl::agent_log "${since}" | grep -E "renewing Lease ${SL_NAMESPACE}/${SL_SW}: .*(forbidden|Forbidden)" | tail -n1 | grep .; }
vlab::wait_for 60 5 "the switchlet to log the refusal" log_refused >/dev/null ||
  vlab::die "${SL_SW}: the switchlet does not log that kube-apiserver refuses it"
line="$(log_refused)"
vlab::log "${SL_SW}: the switchlet logs: ${line}"

# A generation written after the revocation does not reach the switch.
gen="$(sl::sc_generation "${SL_SW}")"
applied="$(sl::sc_field "${SL_SW}" '{.status.appliedGeneration}')"
sl::vrf "${SL_SW}" "${P}" "${VRF}"
sl::wait_sc_generation_after "${SL_SW}" "${gen}" || vlab::die "${SL_SW}: the compiler wrote no generation with ${VRF}"
missed="$(sl::sc_generation "${SL_SW}")"
# Longer than the transaction deadline (60s), so that a generation applied
# and rolled back would have shown.
sleep 90
sl::vrf_absent "${SL_IP}" "${VRF}" || vlab::die "${SL_SW}: the revoked switch received generation ${missed}: VRF|${VRF} is in CONFIG_DB"
[[ "$(sl::sc_field "${SL_SW}" '{.status.appliedGeneration}')" == "${applied}" ]] ||
  vlab::die "${SL_SW}: appliedGeneration moved to $(sl::sc_field "${SL_SW}" '{.status.appliedGeneration}') after the revocation"
if grep -q "applying SwitchConfig ${SL_NAMESPACE}/${SL_SW} generation ${missed} " <<<"$(sl::agent_log "${since}")"; then
  vlab::die "${SL_SW}: the revoked switchlet started applying generation ${missed}"
fi
vlab::check_saved_config "${SL_IP}" "${saved}" || vlab::die "${SL_SW}: config_db.json changed after the revocation"
vlab::log "${SL_SW}: generation ${missed} did not reach the revoked switch; the switch keeps generation ${applied}"

# The other switches are unaffected.
[[ "$(sl::switch_field "${other}" '{.status.state}')" == "${other_state}" ]] ||
  vlab::die "${other}: state changed from ${other_state} to $(sl::switch_field "${other}" '{.status.state}')"
ogen="$(sl::sc_generation "${other}")"
sl::vrf "${other}" "${P}-other" "${VRF_OTHER}"
sl::wait_applied "${other}" "${ogen}" "${other}: generation with ${VRF_OTHER} by push"
sl::vrf_exists "${other_ip}" "${VRF_OTHER}" || vlab::die "${other}: VRF|${VRF_OTHER} is not in CONFIG_DB"
ogen="$(sl::sc_generation "${other}")"
kubectl delete switchvrf "${P}-other" --wait=false >/dev/null
sl::wait_applied "${other}" "${ogen}" "${other}: generation without ${VRF_OTHER}"
vlab::wait_for 60 2 "VRF|${VRF_OTHER} to go from ${other}" sl::vrf_absent "${other_ip}" "${VRF_OTHER}" ||
  vlab::die "${other}: VRF|${VRF_OTHER} is still in CONFIG_DB"
vlab::log "${other}: unaffected, applies new generations by push"

# Reprovisioning: ZTP in the window the bump opened gives the switch its
# next identity, which the running switchlet enrolls as.
sl::run_ztp "$((old_gen + 1))" || vlab::die "${SL_SW}: ZTP did not write the bootstrap of generation $((old_gen + 1))"
sl::wait_enrolled
sl::wait_applied "${SL_SW}" "$((missed - 1))" "${SL_SW}: the missed generation ${missed} after re-enrollment"
sl::vrf_exists "${SL_IP}" "${VRF}" || vlab::die "${SL_SW}: VRF|${VRF} is not in CONFIG_DB after re-enrollment"
[[ "$(sl::api_status_from_switch "$(sl::sc_path "${SL_SW}")")" == 200 ]] ||
  vlab::die "${SL_SW}: the new identity cannot read its SwitchConfig"
[[ "$(can_i get "switchconfigs.sonic.k8c.io/${SL_SW}")" == no ]] ||
  vlab::die "${SL_SW}: ${old_identity} regained access with the next identity"
grep -q "re-enrolling as $(sl::identity)" <<<"$(sl::agent_log "${since}")" ||
  vlab::log "${SL_SW}: note: the agent log does not show the re-enrollment message"

gen="$(sl::sc_generation "${SL_SW}")"
kubectl delete switchvrf "${P}" --wait=false >/dev/null
sl::wait_applied "${SL_SW}" "${gen}" "${SL_SW}: generation without ${VRF}"
vlab::wait_for 60 2 "VRF|${VRF} to go from ${SL_SW}" sl::vrf_absent "${SL_IP}" "${VRF}" ||
  vlab::die "${SL_SW}: VRF|${VRF} is still in CONFIG_DB"

vlab::log "PASS: revoking ${old_identity} cut its access at once and kept configuration from the switch; $(sl::identity) works"
