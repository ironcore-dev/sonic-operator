#!/bin/bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Q3: can a client renew by creating a CSR with its current certificate, and
# can an approver reliably check that requester and subject match?

set -euo pipefail
source "$(dirname -- "${BASH_SOURCE[0]}")/lib.sh"

section "Q3 setup: sw1 enrolled, design's group-wide CSR create grant"
ensure_base
issue_cert sw1 "/CN=switch:sw1:1/O=sonic-operator:switches"
grant_switch sw1 "switch:sw1:1"
grant_group_csr_create
k delete csr renew-sw1 renew-sw1-forged renew-sw1-as-sw2 renew-sw1-extra-group renew-sw1-revoked --ignore-not-found >/dev/null

# subject_of CSRNAME: subject of the PKCS#10 request stored in the CSR object.
subject_of() {
  k get csr "$1" -o jsonpath='{.spec.request}' | base64 -d | openssl req -noout -subject
}
# requester_of CSRNAME: identity the API server recorded for the creator.
requester_of() {
  k get csr "$1" -o 'jsonpath=spec.username={.spec.username} spec.groups={.spec.groups}{"\n"}'
}

section "Q3a: sw1 renews with its current certificate (new key, same subject)"
new_csr_pem "${WORK}/renew-sw1" "/CN=switch:sw1:1/O=sonic-operator:switches"
csr_manifest renew-sw1 "${WORK}/renew-sw1.csr" 2592000 >"${WORK}/renew-sw1.yaml"
run as sw1 create -f "${WORK}/renew-sw1.yaml"
run requester_of renew-sw1
run subject_of renew-sw1

section "Q3b: can the switch read back its own CSR to collect the certificate?"
run as sw1 get csr renew-sw1
note "grant get/watch on the fixed CSR name only (cluster-scoped, so a ClusterRole)"
k apply -f - >/dev/null <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: switch-sw1-csr}
rules:
- apiGroups: ["certificates.k8s.io"]
  resources: ["certificatesigningrequests"]
  resourceNames: ["renew-sw1"]
  verbs: ["get", "list", "watch", "delete"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: switch-sw1-csr}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: switch-sw1-csr}
subjects: [{apiGroup: rbac.authorization.k8s.io, kind: User, name: "switch:sw1:1"}]
EOF
run as sw1 get csr renew-sw1
run as sw1 get csr enroll-sw1
curl_as sw1 GET "/apis/certificates.k8s.io/v1/certificatesigningrequests?fieldSelector=metadata.name%3Drenew-sw1&watch=1&timeoutSeconds=2"

section "Q3c: requester fields cannot be forged by the client"
new_csr_pem "${WORK}/renew-sw1-forged" "/CN=switch:sw2:1/O=sonic-operator:switches"
csr_manifest renew-sw1-forged "${WORK}/renew-sw1-forged.csr" 2592000 \
  '  username: "switch:sw2:1"
  groups: ["sonic-operator:switches", "system:authenticated"]
  uid: "forged-uid"
  extra: {forged: ["yes"]}' >"${WORK}/renew-sw1-forged.yaml"
note "submitted spec.username=switch:sw2:1 and spec.extra"
run as sw1 create -f "${WORK}/renew-sw1-forged.yaml"
run requester_of renew-sw1-forged
run k get csr renew-sw1-forged -o 'jsonpath=uid={.spec.uid} extra={.spec.extra}{"\n"}'
run subject_of renew-sw1-forged

section "Q3d: subject/requester mismatches the approver must catch"
new_csr_pem "${WORK}/renew-sw1-extra-group" "/CN=switch:sw1:1/O=sonic-operator:switches/O=sonic-operator:admins"
csr_manifest renew-sw1-extra-group "${WORK}/renew-sw1-extra-group.csr" 2592000 | as sw1 create -f - >/dev/null
run requester_of renew-sw1-extra-group
run subject_of renew-sw1-extra-group

# approve_if_match CSRNAME: the approver check proposed in the findings.
approve_if_match() {
  local name="$1" user subj cn orgs
  user="$(k get csr "${name}" -o jsonpath='{.spec.username}')"
  subj="$(k get csr "${name}" -o jsonpath='{.spec.request}' | base64 -d | openssl req -noout -subject -nameopt RFC2253)"
  cn="$(sed -n 's/.*CN=\([^,]*\).*/\1/p' <<<"${subj}")"
  orgs="$(grep -o 'O=[^,]*' <<<"${subj}" | tr '\n' ' ')"
  if [[ "${user}" == "${cn}" && "${user}" == switch:* && "${orgs}" == "O=sonic-operator:switches " ]]; then
    echo "${name}: requester ${user} == CN ${cn}, groups [${orgs% }] -> approve"
    k certificate approve "${name}" >/dev/null
  else
    echo "${name}: requester ${user}, CN ${cn}, groups [${orgs% }] -> deny"
    k certificate deny "${name}" >/dev/null
  fi
}
run approve_if_match renew-sw1
run approve_if_match renew-sw1-forged
run approve_if_match renew-sw1-extra-group

section "Q3e: switch collects the renewed certificate and uses it; old cert keeps working"
wait_cert renew-sw1 "${WORK}/sw1-renewed.crt" sw1
cp "${WORK}/renew-sw1.key" "${WORK}/sw1-renewed.key"
write_kubeconfig sw1-renewed
run cert_info "${WORK}/sw1-renewed.crt"
run as sw1-renewed auth whoami
run as sw1-renewed get switchconfig sw1 -n "${NS}"
run as sw1 get switchconfig sw1 -n "${NS}"

section "Q3f: after its RoleBinding is deleted the switch can still create CSRs"
k delete rolebinding switch-sw1 -n "${NS}" >/dev/null
run as sw1 get switchconfig sw1 -n "${NS}"
new_csr_pem "${WORK}/renew-sw1-revoked" "/CN=switch:sw1:1/O=sonic-operator:switches"
csr_manifest renew-sw1-revoked "${WORK}/renew-sw1-revoked.csr" 2592000 >"${WORK}/renew-sw1-revoked.yaml"
run as sw1 create -f "${WORK}/renew-sw1-revoked.yaml"
note "so the approver must check that the RoleBinding still exists, as the design says"
run k get rolebinding switch-sw1 -n "${NS}"
k delete csr renew-sw1-revoked --ignore-not-found >/dev/null
k delete clusterrole,clusterrolebinding switch-sw1-csr --ignore-not-found >/dev/null
grant_switch sw1 "switch:sw1:1"
