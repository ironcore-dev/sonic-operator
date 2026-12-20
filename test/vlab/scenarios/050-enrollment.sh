#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: enrollment from first boot.
#
# A lab leaf with no key and no bootstrap gets a provisioning window, runs
# its generated ZTP script and starts its agent as switchlet. The switchlet
# redeems the join token for a certificate of a key it generated, the CSR
# approver approves it and writes the switch's RBAC, and the switchlet
# watches its own SwitchConfig and applies a generation through the
# transaction engine: the SwitchConfig reports it Applied and Persisted, the
# VRF is in CONFIG_DB and in config_db.json, and kubectl sonic status agrees.
#
# Then: the switch's certificate reads its own SwitchConfig and not another
# switch's; the join token is no Kubernetes credential (401); presenting it
# again with another request is refused (409) and raises EnrollmentConflict;
# and neither the token nor a private key shows in the logs or events.
#
# The leaf stays delivered by its switchlet for 060 and 070; 070 hands it
# back to push delivery. Lab plumbing and its limits: test/vlab/switchlet.sh.
# Needs VLAB_ENROLLMENT=1 and the agent with -switchconfig-transactions
# (the workflow sets both); skipped otherwise.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

sl::require
sl::pick
P="vlab-050"
VRF="Vrf050"

cleanup() {
  set +e
  kubectl delete switchvrf "${P}" --ignore-not-found --wait=false >/dev/null 2>&1
  [[ -z "${work:-}" ]] || rm -rf "${work}"
}
trap cleanup EXIT
work="$(mktemp -d)"

vlab::log "${SL_SW} (${SL_IP}): enrolling from first boot; ${SL_OTHERS[*]} stay delivered by push"
! sl::vrf_exists "${SL_IP}" "${VRF}" || vlab::die "${SL_SW}: VRF|${VRF} exists before the scenario"
sl::first_boot
identity="$(sl::identity)"

# The approver counts an enrollment request as used only once the signer
# issued its certificate (kubermatic-labs/sonic-operator#196). With the real
# signer of the lab: the switch's enrollment request of this generation
# carries a certificate for exactly its identity (the common name), the grant
# marker is gone, and nothing was taken back.
csr_json="$(kubectl get csr -l sonic.k8c.io/enrollment=true -o json)"
issued="$(jq -r --arg sw "${SL_SW}" '[.items[] | select(.metadata.annotations["sonic.k8c.io/switch"] == $sw)
  | select(.status.certificate != null and .status.certificate != "") | .metadata.name] | length' <<<"${csr_json}")"
[[ "${issued}" -ge 1 ]] || vlab::die "${SL_SW}: no enrollment request of the switch carries an issued certificate"
cn="$(jq -r --arg sw "${SL_SW}" '[.items[] | select(.metadata.annotations["sonic.k8c.io/switch"] == $sw)
  | select(.status.certificate != null and .status.certificate != "")] | sort_by(.metadata.creationTimestamp) | last | .status.certificate' <<<"${csr_json}" |
  base64 -d | openssl x509 -noout -subject -nameopt multiline | awk -F' = ' '/commonName/ {print $2}')"
[[ "${cn}" == "${identity}" ]] || vlab::die "${SL_SW}: the issued enrollment certificate is for '${cn}', want ${identity}"
pending="$(sl::switch_field "${SL_SW}" '{.status.pendingEnrollmentGrant}')"
[[ -z "${pending}" ]] || vlab::die "${SL_SW}: the grant marker stays after the certificate was issued: ${pending}"
withdrawn="$(kubectl get events -A --field-selector "involvedObject.name=${SL_SW},reason=EnrollmentGrantWithdrawn" -o name 2>/dev/null | wc -l)"
[[ "${withdrawn}" -eq 0 ]] || vlab::die "${SL_SW}: the approver took back the grant of an issued enrollment certificate"
vlab::log "${SL_SW}: the enrollment certificate for ${identity} was issued, its grant marker is cleared, and nothing was taken back"

# The switchlet, not the manager, reports the SwitchConfig now.
gen="$(sl::sc_generation "${SL_SW}")"
sl::vrf "${SL_SW}" "${P}" "${VRF}"
sl::wait_sc_generation_after "${SL_SW}" "${gen}" || vlab::die "${SL_SW}: the compiler wrote no generation with ${VRF}"
sl::wait_applied "${SL_SW}" "${gen}" "${SL_SW}: generation with ${VRF} from its switchlet"
driver="$(sl::sc_field "${SL_SW}" '{.status.driver.name}')"
[[ -n "${driver}" ]] || vlab::die "${SL_SW}: the SwitchConfig status names no driver; the switchlet did not write it"
for c in Configured Running Persisted; do
  [[ "$(sl::sc_field "${SL_SW}" "{.status.conditions[?(@.type==\"${c}\")].status}")" == "True" ]] ||
    vlab::die "${SL_SW}: ${c} is not True: $(sl::sc_field "${SL_SW}" "{.status.conditions[?(@.type==\"${c}\")].message}")"
done
sl::vrf_exists "${SL_IP}" "${VRF}" || vlab::die "${SL_SW}: VRF|${VRF} is not in CONFIG_DB"
vlab::ssh "${SL_IP}" "sudo grep -q '\"${VRF}\"' /etc/sonic/config_db.json" ||
  vlab::die "${SL_SW}: ${VRF} was applied but is not in config_db.json"
grep -q "applying SwitchConfig ${SL_NAMESPACE}/${SL_SW} generation" <<<"$(sl::agent_log "")" ||
  vlab::die "${SL_SW}: the agent log does not show the switchlet applying the generation"
vlab::log "${SL_SW}: the switchlet applied and persisted ${VRF} (driver ${driver})"

# kubectl sonic status agrees.
plugin="${VLAB_WORK_DIR}/kubectl-sonic"
(cd "${REPO_ROOT}" && go build -o "${plugin}" ./cmd/kubectl-sonic)
sonic() { "${plugin}" --kubeconfig "${VLAB_KUBECONFIG}" --context "${VLAB_KUBE_CONTEXT}" "$@"; }
out="$(sonic status)"
vlab::log "kubectl sonic status:"$'\n'"${out}"
row="$(awk -v sw="${SL_SW}" '$1 == sw' <<<"${out}")"
want_gen="$(sl::sc_generation "${SL_SW}")"
read -r -a cols <<<"${row}"
# SWITCH STATE DELIVERY CONNECTED...: the first three never hold spaces.
[[ "${cols[2]:-}" == "Switchlet" ]] || vlab::die "${SL_SW}: kubectl sonic status shows delivery '${cols[2]:-}', want Switchlet"
grep -Eq "^${SL_SW}[[:space:]]+[^[:space:]]+[[:space:]]+Switchlet[[:space:]]+True[[:space:]]" <<<"${row}" ||
  vlab::die "${SL_SW}: kubectl sonic status does not show the switchlet connected: ${row}"
grep -Eq "^  SwitchletConnected[[:space:]]+True[[:space:]]+LeaseRenewed" <<<"$(sonic status "${SL_SW}")" ||
  vlab::log "${SL_SW}: note: kubectl sonic status ${SL_SW} shows no SwitchletConnected True LeaseRenewed line"
grep -Eq "[[:space:]]${want_gen}[[:space:]]+${want_gen}[[:space:]]" <<<"${row}" ||
  vlab::die "${SL_SW}: kubectl sonic status does not show generation ${want_gen} applied: ${row}"
detail="$(sonic status "${SL_SW}")"
if ! grep -q "^SwitchConfig generation:[[:space:]]*${want_gen}$" <<<"${detail}" ||
  ! grep -Eq "^  Configured[[:space:]]+True[[:space:]]" <<<"${detail}"; then
  vlab::log "kubectl sonic status ${SL_SW}:"$'\n'"${detail}"
  vlab::die "${SL_SW}: kubectl sonic status ${SL_SW} does not show generation ${want_gen} Configured"
fi
vlab::log "${SL_SW}: kubectl sonic status shows the switchlet connected and generation ${want_gen} applied"

# The switch's certificate reaches its own objects only.
own="$(sl::api_status_from_switch "$(sl::sc_path "${SL_SW}")")"
[[ "${own}" == 200 ]] || vlab::die "${SL_SW}: its certificate reads its own SwitchConfig with ${own}, want 200"
for o in "${SL_OTHERS[@]}"; do
  for path in "$(sl::sc_path "${o}")" "$(sl::lease_path "${o}")"; do
    got="$(sl::api_status_from_switch "${path}")"
    [[ "${got}" == 403 ]] || vlab::die "${SL_SW}: its certificate reads ${path} with ${got}, want 403"
  done
done
got="$(sl::api_status_from_switch "/apis/sonic.k8c.io/v1alpha1/namespaces/${SL_NAMESPACE}/switchconfigs")"
[[ "${got}" == 403 ]] || vlab::die "${SL_SW}: its certificate lists every SwitchConfig with ${got}, want 403"
vlab::log "${SL_SW}: ${identity} reads its own SwitchConfig and is refused another switch's objects"

# The join token is single-use and no Kubernetes credential. It is read into
# this variable only, never printed.
token="$(sl::join_token)"
[[ -n "${token}" ]] || vlab::die "${SL_SW}: the bootstrap holds no join token"
ca="${work}/ca.crt"
command kubectl --kubeconfig "${VLAB_KUBECONFIG}" config view --raw --minify -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' | base64 -d >"${ca}"
got="$(printf 'header = "Authorization: Bearer %s"\n' "${token}" |
  curl -sS -m 15 -o /dev/null -w '%{http_code}' --cacert "${ca}" -K - "${VLAB_APISERVER_URL}$(sl::sc_path "${SL_SW}")")"
[[ "${got}" == 401 ]] || vlab::die "kube-apiserver answered the join token as a bearer token with ${got}, want 401"
openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=${identity}/O=${SL_GROUP}" \
  -keyout "${work}/other.key" -out "${work}/other.csr" 2>/dev/null
mac="$(sl::switch_field "${SL_SW}" '{.spec.macAddress}')"
# The token goes to jq in its environment, not on its command line.
(umask 077 && VLAB_TOKEN="${token}" jq -n --arg sw "${SL_SW}" --arg serial "$(sl::serial)" --arg mac "${mac}" --rawfile csr "${work}/other.csr" \
  '{switch: $sw, token: env.VLAB_TOKEN, serialNumber: $serial, macAddress: $mac, certificateSigningRequest: $csr}' >"${work}/replay.json")
got="$(curl -sS -m 15 -o "${work}/replay.out" -w '%{http_code}' -H 'Content-Type: application/json' --data-binary "@${work}/replay.json" "${VLAB_PROVISIONING_URL}/enroll")"
rm -f "${work}/replay.json"
[[ "${got}" == 409 ]] || vlab::die "a second redemption of the join token with another request was answered ${got} ($(head -c 300 "${work}/replay.out")), want 409"
conflict() { [[ "$(sl::condition "${SL_SW}" EnrollmentConflict status)" == "True" ]]; }
vlab::wait_for 60 2 "EnrollmentConflict on ${SL_SW}" conflict || vlab::die "${SL_SW}: a second redemption raised no EnrollmentConflict"
vlab::log "${SL_SW}: the join token is refused by kube-apiserver (401) and on a second redemption (409, EnrollmentConflict)"
sl::check_no_secrets "${token}"
unset token

# The switchlet keeps its access: the conflict does not revoke it.
sl::enrolled || vlab::die "${SL_SW}: the switchlet lost its access after the refused redemption"

# The generation without the VRF deletes it on the switch.
gen="$(sl::sc_generation "${SL_SW}")"
kubectl delete switchvrf "${P}" --wait=false >/dev/null
sl::wait_applied "${SL_SW}" "${gen}" "${SL_SW}: generation without ${VRF}"
vlab::wait_for 60 2 "VRF|${VRF} to go from ${SL_SW}" sl::vrf_absent "${SL_IP}" "${VRF}" ||
  vlab::die "${SL_SW}: VRF|${VRF} is still in CONFIG_DB"
vlab::ssh "${SL_IP}" "! sudo grep -q '\"${VRF}\"' /etc/sonic/config_db.json" ||
  vlab::die "${SL_SW}: ${VRF} was deleted but is still in config_db.json"

vlab::log "PASS: ${SL_SW} enrolled from first boot as ${identity} and its switchlet applies its SwitchConfig"
