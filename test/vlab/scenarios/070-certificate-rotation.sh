#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: certificate rotation.
#
# The lab enrolls switches with a short certificate lifetime
# (VLAB_CERT_LIFETIME, the manager's --enrollment-certificate-lifetime,
# default 10m). The switchlet of the leaf from 050 (enrolled first if it is
# not) renews its certificate through its renewal CertificateSigningRequest
# before the old one expires. Every 5 seconds until well after the old
# certificate expired, the manager reports the switchlet connected and the
# Lease renewal never pauses for a lease duration: no gap. The new
# certificate is for the same identity with a new key and the same lifetime
# (the signer's backdating of short certificates is not added on each
# renewal, kubermatic-labs/sonic-operator#162), and the switchlet still
# applies a new generation after the old certificate expired.
#
# At the end the leaf goes back to push delivery and its switchlet identity
# is revoked, so the lab ends as it started.
#
# Needs VLAB_ENROLLMENT=1 (see 050); skipped otherwise, and skipped if the
# certificates are longer than an hour.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

sl::require
sl::pick
P="vlab-070"
VRF="Vrf070"

cleanup() {
  set +e
  kubectl delete switchvrf "${P}" "${SL_PUSH_VRF_OBJECT}" --ignore-not-found --wait=false >/dev/null 2>&1
}
trap cleanup EXIT

epoch() { date -u -d "$1" +%s; }
cert_date() { sl::cert_field "-$1" | sed 's/^[^=]*=//'; }
lease_field() { kubectl get lease -n "${SL_NAMESPACE}" "${SL_SW}" -o jsonpath="$1" 2>/dev/null || true; }
not_after_annotation() { lease_field '{.metadata.annotations.sonic\.k8c\.io/client-certificate-not-after}'; }

sl::ensure_switchlet
identity="$(sl::identity)"
since="$(vlab::ssh "${SL_IP}" "date -u +%Y-%m-%dT%H:%M:%SZ" | tr -d '\r')"
serial0="$(sl::cert_field -serial)"
nb0="$(epoch "$(cert_date startdate)")"
na0="$(epoch "$(cert_date enddate)")"
life=$((na0 - nb0))
((life <= 3600)) ||
  vlab::skip "the client certificate of ${SL_SW} is valid for ${life}s; the scenario needs a lab lifetime of an hour or less (VLAB_CERT_LIFETIME)"
due=$((nb0 + life * 2 / 3))
vlab::log "${SL_SW}: certificate ${serial0} for ${identity}, valid $(date -u -d "@${nb0}" +%T) to $(date -u -d "@${na0}" +%T) (${life}s); renewal due about $(date -u -d "@${due}" +%T)"
[[ "$(epoch "$(not_after_annotation)")" == "${na0}" ]] ||
  vlab::die "${SL_SW}: the Lease records notAfter $(not_after_annotation), the certificate has $(date -u -d "@${na0}" +%FT%TZ)"

# Watch until the old certificate has been expired for a minute.
deadline=$((na0 + 60))
lease_duration=$(lease_field '{.spec.leaseDurationSeconds}')
lease_duration=${lease_duration:-40}
last_renew="$(lease_field '{.spec.renewTime}')"
last_change=$(date +%s)
max_gap=0
rotated_at=""
na1=""
while (($(date +%s) < deadline)); do
  now=$(date +%s)
  if ! sl::connected "${SL_SW}"; then
    vlab::die "${SL_SW}: SwitchletConnected $(sl::condition "${SL_SW}" SwitchletConnected status) ($(sl::condition "${SL_SW}" SwitchletConnected reason)) at $(date -u +%T): $(sl::condition "${SL_SW}" SwitchletConnected message)"
  fi
  renew="$(lease_field '{.spec.renewTime}')"
  if [[ -n "${renew}" && "${renew}" != "${last_renew}" ]]; then
    last_renew="${renew}"
    last_change=${now}
  fi
  gap=$((now - last_change))
  ((gap > max_gap)) && max_gap=${gap}
  ((gap < lease_duration)) || vlab::die "${SL_SW}: the Lease was not renewed for ${gap}s (lease duration ${lease_duration}s)"
  annotated="$(not_after_annotation)"
  if [[ -z "${rotated_at}" && -n "${annotated}" && "$(epoch "${annotated}")" != "${na0}" ]]; then
    rotated_at=${now}
    na1="$(epoch "${annotated}")"
    ((rotated_at < na0)) || vlab::die "${SL_SW}: the certificate was renewed at $(date -u -d "@${rotated_at}" +%T), after the old one expired"
    vlab::log "${SL_SW}: the Lease records a new certificate valid until ${annotated}, $((na0 - rotated_at))s before the old one expires"
  fi
  if ((now > due + 300)) && [[ -z "${rotated_at}" ]]; then
    sl::agent_log "${since}" | tail -n 30 >&2
    kubectl get csr >&2 || true
    vlab::die "${SL_SW}: no renewal 300s after it was due"
  fi
  sleep 5
done
[[ -n "${rotated_at}" ]] || vlab::die "${SL_SW}: the certificate was not renewed before the old one expired"
vlab::log "${SL_SW}: connected through the rotation and a minute past the old certificate's expiry; longest Lease renewal gap ${max_gap}s"

serial1="$(sl::cert_field -serial)"
[[ -n "${serial1}" && "${serial1}" != "${serial0}" ]] || vlab::die "${SL_SW}: the switch still holds certificate ${serial0}"
[[ "$(sl::cert_cn)" == "${identity}" ]] || vlab::die "${SL_SW}: the renewed certificate is for $(sl::cert_cn), want ${identity}"
# A short certificate is renewed when two thirds of its lifetime from its
# backdated notBefore have passed, so the switch may have renewed again by
# now: compare with what the Lease records now, which the switchlet writes
# just after it installs a certificate.
cert_matches_lease() {
  local annotated
  annotated="$(not_after_annotation)"
  [[ -n "${annotated}" && "$(epoch "$(cert_date enddate)")" == "$(epoch "${annotated}")" ]]
}
vlab::wait_for 30 2 "the certificate on ${SL_SW} to match the Lease's notAfter" cert_matches_lease ||
  vlab::die "${SL_SW}: the certificate on the switch (notAfter $(cert_date enddate)) does not match the Lease's notAfter $(not_after_annotation)"
na_now="$(epoch "$(cert_date enddate)")"
((na_now >= na1)) || vlab::die "${SL_SW}: the certificate on the switch ends before the one the Lease recorded at the rotation"
life1=$((na_now - $(epoch "$(cert_date startdate)")))
((life1 <= life)) ||
  vlab::die "${SL_SW}: the renewed certificate is valid for ${life1}s, the one it replaced for ${life}s: the renewal grew the lifetime"
grep -q "client certificate renewed" <<<"$(sl::agent_log "${since}")" ||
  vlab::die "${SL_SW}: the agent log does not show the renewal"
if kubectl get csr "sonic-switch-renewal-${SL_SW}" >/dev/null 2>&1; then
  vlab::log "${SL_SW}: renewal request: $(kubectl get csr "sonic-switch-renewal-${SL_SW}" --no-headers)"
fi
vlab::log "${SL_SW}: renewed to certificate ${serial1} for ${identity}, valid for ${life1}s"

# The switchlet works with the new certificate only now.
gen="$(sl::sc_generation "${SL_SW}")"
sl::vrf "${SL_SW}" "${P}" "${VRF}"
sl::wait_sc_generation_after "${SL_SW}" "${gen}" || vlab::die "${SL_SW}: the compiler wrote no generation with ${VRF}"
sl::wait_applied "${SL_SW}" "${gen}" "${SL_SW}: generation with ${VRF} after the old certificate expired"
sl::vrf_exists "${SL_IP}" "${VRF}" || vlab::die "${SL_SW}: VRF|${VRF} is not in CONFIG_DB"
gen="$(sl::sc_generation "${SL_SW}")"
kubectl delete switchvrf "${P}" --wait=false >/dev/null
sl::wait_applied "${SL_SW}" "${gen}" "${SL_SW}: generation without ${VRF}"
vlab::wait_for 60 2 "VRF|${VRF} to go from ${SL_SW}" sl::vrf_absent "${SL_IP}" "${VRF}" ||
  vlab::die "${SL_SW}: VRF|${VRF} is still in CONFIG_DB"

old_identity="${identity}"
sl::to_push
[[ "$(kubectl auth can-i get "switchconfigs.sonic.k8c.io/${SL_SW}" -n "${SL_NAMESPACE}" --as "${old_identity}" --as-group "${SL_GROUP}" 2>/dev/null || true)" == no ]] ||
  vlab::die "${SL_SW}: ${old_identity} keeps its access after the switch went back to push delivery"

vlab::log "PASS: ${SL_SW} renewed its certificate $((na0 - rotated_at))s before expiry without a gap"
