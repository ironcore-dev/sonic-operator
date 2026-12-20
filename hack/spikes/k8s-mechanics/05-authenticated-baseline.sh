#!/bin/bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Q5: what can a client in no group but system:authenticated do?
# Also what a revoked switch (group sonic-operator:switches, no RoleBinding) can do.

set -euo pipefail
source "$(dirname -- "${BASH_SOURCE[0]}")/lib.sh"

section "Q5 setup"
ensure_base
grant_group_csr_create
issue_cert lone "/CN=lone-client"
issue_cert revoked "/CN=switch:sw7:1/O=sonic-operator:switches"
run as lone auth whoami
run as revoked auth whoami

section "Q5 bindings that name system:authenticated, system:unauthenticated or system:anonymous"
authn_bindings() {
  k get clusterrolebindings,rolebindings -A -o \
    'go-template={{range .items}}{{$b := .}}{{range .subjects}}{{if or (eq .name "system:authenticated") (eq .name "system:unauthenticated") (eq .name "system:anonymous")}}{{$b.kind}} {{if $b.metadata.namespace}}{{$b.metadata.namespace}}/{{end}}{{$b.metadata.name}} -> {{$b.roleRef.kind}}/{{$b.roleRef.name}} ({{.name}}){{"\n"}}{{end}}{{end}}{{end}}'
}
run authn_bindings
for r in system:basic-user system:discovery system:public-info-viewer; do
  run k get clusterrole "${r}" -o 'go-template={{range .rules}}{{.verbs}} {{.apiGroups}} {{.resources}} {{.nonResourceURLs}}{{"\n"}}{{end}}'
done

section "Q5 SelfSubjectRulesReview (kubectl auth can-i --list) for lone-client"
run as lone auth can-i --list -n default
section "Q5 SelfSubjectRulesReview for a revoked switch"
run as revoked auth can-i --list -n "${NS}"

section "Q5 probes as lone-client"
for p in /version /healthz /livez /readyz /api /apis /openapi/v2 /openapi/v3 /.well-known/openid-configuration /openid/v1/jwks /metrics \
  /api/v1/namespaces /api/v1/nodes /api/v1/namespaces/default/configmaps/kube-root-ca.crt \
  /api/v1/namespaces/kube-public/configmaps/cluster-info /apis/certificates.k8s.io/v1/certificatesigningrequests \
  "/apis/${CRD_GROUP}/v1alpha1/namespaces/${NS}/switchconfigs/sw1"; do
  curl_as lone GET "${p}" | cut -c1-160
done
note "what /api discovery and /openapi/v3 disclose"
curl_as lone GET /apis/${CRD_GROUP}/v1alpha1 | cut -c1-200
run sh -c "curl -s --cacert '${WORK}/ca.crt' --cert '${WORK}/lone.crt' --key '${WORK}/lone.key' '${API}/openapi/v3' | grep -o '\"apis/[^\"]*\"' | wc -l"
note "SelfSubjectReview and SelfSubjectAccessReview are allowed for everyone"
run as lone create --validate=false -f - -o 'jsonpath={.status.userInfo}{"\n"}' <<EOF
apiVersion: authentication.k8s.io/v1
kind: SelfSubjectReview
EOF
run as lone auth can-i get secrets -n kube-system

section "Q5 a revoked switch can still create CSRs (group grant) but read nothing"
new_csr_pem "${WORK}/revoked-csr" "/CN=switch:sw7:1/O=sonic-operator:switches"
k delete csr revoked-renew --ignore-not-found >/dev/null
csr_manifest revoked-renew "${WORK}/revoked-csr.csr" 2592000 >"${WORK}/revoked-renew.yaml"
run as revoked create -f "${WORK}/revoked-renew.yaml"
run as revoked get secret sw1 -n "${NS}"
k delete csr revoked-renew --ignore-not-found >/dev/null
note "lone-client is not in sonic-operator:switches, so it cannot"
run as lone create -f "${WORK}/revoked-renew.yaml"
