#!/bin/bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Shared helpers for the switchlet Kubernetes-mechanics spike (issue #52).
# Sourced by the numbered experiment scripts; not meant to be run directly.
#
# Everything is written below .work/ next to this file. The admin kubeconfig
# for the throwaway kind cluster lives there too, so the scripts never touch
# ~/.kube/config or any other cluster.

SPIKE_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" &>/dev/null && pwd)"
WORK="${SPIKE_DIR}/.work"
CLUSTER_NAME="switchlet-spike"
NS="sonic-switches"
CRD_GROUP="sonic.networking.metal.ironcore.dev"
mkdir -p "${WORK}"

# Every kubectl call in the scripts goes through an explicit kubeconfig.
export KUBECONFIG="${WORK}/admin.kubeconfig"

API=""
if [[ -f "${KUBECONFIG}" ]]; then
  API="$(kubectl config view --raw -o jsonpath='{.clusters[0].cluster.server}')"
  kubectl config view --raw -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' | base64 -d >"${WORK}/ca.crt"
fi

section() { printf '\n==================== %s ====================\n' "$*"; }
note() { printf '# %s\n' "$*"; }

# run CMD...: print the command, run it, print its output and exit code.
# Never fails the calling script; experiments expect some commands to fail.
run() {
  printf '$ %s\n' "$*"
  local out rc
  out="$("$@" 2>&1)" && rc=0 || rc=$?
  [[ -n "${out}" ]] && printf '%s\n' "${out}"
  printf '[rc=%d]\n' "${rc}"
  return 0
}

# k: kubectl as cluster-admin (kind's admin kubeconfig).
k() { kubectl --kubeconfig "${WORK}/admin.kubeconfig" "$@"; }

# as ID ARGS...: kubectl as a spike identity created by issue_cert or sa_kubeconfig.
as() {
  local id="$1"
  shift
  kubectl --kubeconfig "${WORK}/${id}.kubeconfig" "$@"
}

# curl_as ID METHOD PATH [extra curl args]: raw API call with ID's client cert
# (or bearer token if ID has a .token file). Prints "HTTP <code>" and the
# first 300 bytes of the body.
curl_as() {
  local id="$1" method="$2" path="$3"
  shift 3
  local auth=()
  if [[ -f "${WORK}/${id}.token" ]]; then
    auth=(-H "Authorization: Bearer $(cat "${WORK}/${id}.token")")
  else
    auth=(--cert "${WORK}/${id}.crt" --key "${WORK}/${id}.key")
  fi
  local body code
  body="$(mktemp)"
  code="$(curl -sS -o "${body}" -w '%{http_code}' --cacert "${WORK}/ca.crt" "${auth[@]}" \
    -X "${method}" "$@" "${API}${path}" 2>&1)" || true
  printf '$ curl -X %s %s  (as %s)\nHTTP %s %s\n' "${method}" "${path}" "${id}" "${code}" \
    "$(head -c 300 "${body}" | tr '\n' ' ')"
  rm -f "${body}"
}

# write_kubeconfig ID: kubeconfig for ID using ID.crt/ID.key or ID.token.
write_kubeconfig() {
  local id="$1" kc="${WORK}/${1}.kubeconfig"
  rm -f "${kc}"
  kubectl --kubeconfig "${kc}" config set-cluster spike --server="${API}" \
    --certificate-authority="${WORK}/ca.crt" --embed-certs=true >/dev/null
  if [[ -f "${WORK}/${id}.token" ]]; then
    kubectl --kubeconfig "${kc}" config set-credentials "${id}" --token="$(cat "${WORK}/${id}.token")" >/dev/null
  else
    kubectl --kubeconfig "${kc}" config set-credentials "${id}" \
      --client-certificate="${WORK}/${id}.crt" --client-key="${WORK}/${id}.key" --embed-certs=true >/dev/null
  fi
  kubectl --kubeconfig "${kc}" config set-context spike --cluster=spike --user="${id}" >/dev/null
  kubectl --kubeconfig "${kc}" config use-context spike >/dev/null
}

# sa_kubeconfig NAMESPACE SA: token kubeconfig for a ServiceAccount; ID is "sa-<SA>".
sa_kubeconfig() {
  local ns="$1" sa="$2"
  k create token -n "${ns}" "${sa}" --duration=2h >"${WORK}/sa-${sa}.token"
  write_kubeconfig "sa-${sa}"
}

# new_csr_pem FILEPREFIX SUBJECT: new EC P-256 key and PKCS#10 request.
new_csr_pem() {
  local p="$1" subj="$2"
  openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
    -keyout "${p}.key" -subj "${subj}" -out "${p}.csr" 2>/dev/null
}

# csr_manifest NAME CSRFILE EXPIRATIONSECONDS [EXTRA_SPEC_YAML]
csr_manifest() {
  local name="$1" file="$2" exp="$3" extra="${4:-}"
  cat <<EOF
apiVersion: certificates.k8s.io/v1
kind: CertificateSigningRequest
metadata:
  name: ${name}
spec:
  request: $(base64 -w0 <"${file}")
  signerName: kubernetes.io/kube-apiserver-client
  expirationSeconds: ${exp}
  usages: ["client auth", "digital signature"]
${extra}
EOF
}

# wait_cert CSRNAME OUTFILE [KUBECTL_ID]: wait for status.certificate and write it.
wait_cert() {
  local name="$1" out="$2" id="${3:-}"
  local i cert
  for i in $(seq 1 30); do
    if [[ -n "${id}" ]]; then
      cert="$(as "${id}" get csr "${name}" -o jsonpath='{.status.certificate}' 2>/dev/null || true)"
    else
      cert="$(k get csr "${name}" -o jsonpath='{.status.certificate}' 2>/dev/null || true)"
    fi
    if [[ -n "${cert}" ]]; then
      printf '%s' "${cert}" | base64 -d >"${out}"
      return 0
    fi
    sleep 1
  done
  echo "timed out waiting for certificate on CSR ${name}" >&2
  return 1
}

# issue_cert ID SUBJECT [EXPIRATIONSECONDS]: enroll an identity the quick way
# (admin creates and approves the CSR) and write ID.key/ID.crt/ID.kubeconfig.
issue_cert() {
  local id="$1" subj="$2" exp="${3:-86400}"
  new_csr_pem "${WORK}/${id}" "${subj}"
  k delete csr "spike-${id}" --ignore-not-found >/dev/null
  csr_manifest "spike-${id}" "${WORK}/${id}.csr" "${exp}" | k create -f - >/dev/null
  k certificate approve "spike-${id}" >/dev/null
  wait_cert "spike-${id}" "${WORK}/${id}.crt"
  write_kubeconfig "${id}"
}

# cert_info FILE: subject and validity of a PEM certificate.
cert_info() {
  openssl x509 -in "$1" -noout -subject -startdate -enddate
}

# cert_lifetime_seconds FILE: notAfter - notBefore.
cert_lifetime_seconds() {
  local nb na
  nb="$(date -d "$(openssl x509 -in "$1" -noout -startdate | cut -d= -f2)" +%s)"
  na="$(date -d "$(openssl x509 -in "$1" -noout -enddate | cut -d= -f2)" +%s)"
  echo $((na - nb))
}

# ensure_base: namespace, a SwitchConfig CRD and the objects for switches sw1 and sw2.
ensure_base() {
  k create namespace "${NS}" --dry-run=client -o yaml | k apply -f - >/dev/null
  k apply -f "${SPIKE_DIR}/manifests/switchconfig-crd.yaml" >/dev/null
  k wait --for=condition=Established crd/switchconfigs.${CRD_GROUP} --timeout=60s >/dev/null
  local sw
  for sw in sw1 sw2; do
    k apply -f - >/dev/null <<EOF
apiVersion: ${CRD_GROUP}/v1alpha1
kind: SwitchConfig
metadata: {name: ${sw}, namespace: ${NS}}
spec: {hostname: ${sw}}
---
apiVersion: v1
kind: Secret
metadata: {name: ${sw}, namespace: ${NS}}
stringData: {bgpPassword: initial-${sw}}
---
apiVersion: coordination.k8s.io/v1
kind: Lease
metadata: {name: ${sw}, namespace: ${NS}}
spec: {holderIdentity: ${sw}, leaseDurationSeconds: 40}
EOF
  done
}

# grant_switch SW USER: the per-switch Role and RoleBinding from the design
# (target-architecture-revised.md, "The switchlet"), plus list/watch on the
# Lease so the field-selector question can be answered for Leases as well.
grant_switch() {
  local sw="$1" user="$2"
  k apply -f - >/dev/null <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: switch-${sw}, namespace: ${NS}}
rules:
- apiGroups: ["${CRD_GROUP}"]
  resources: ["switchconfigs"]
  resourceNames: ["${sw}"]
  verbs: ["get", "list", "watch"]
- apiGroups: ["${CRD_GROUP}"]
  resources: ["switchconfigs/status"]
  resourceNames: ["${sw}"]
  verbs: ["get", "update", "patch"]
- apiGroups: [""]
  resources: ["secrets"]
  resourceNames: ["${sw}"]
  verbs: ["get", "list", "watch"]
- apiGroups: ["coordination.k8s.io"]
  resources: ["leases"]
  resourceNames: ["${sw}"]
  verbs: ["get", "update", "list", "watch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: switch-${sw}, namespace: ${NS}}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: switch-${sw}}
subjects:
- {apiGroup: rbac.authorization.k8s.io, kind: User, name: "${user}"}
EOF
}

# grant_group_csr_create: the one group-wide grant from the design.
grant_group_csr_create() {
  k apply -f - >/dev/null <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: sonic-operator:switch-csr-create}
rules:
- apiGroups: ["certificates.k8s.io"]
  resources: ["certificatesigningrequests"]
  verbs: ["create"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: sonic-operator:switch-csr-create}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: sonic-operator:switch-csr-create}
subjects:
- {apiGroup: rbac.authorization.k8s.io, kind: Group, name: sonic-operator:switches}
EOF
}
