#!/bin/bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Q2: does the cluster sign kubernetes.io/kube-apiserver-client CSRs created by
# a ServiceAccount, and does it honour spec.expirationSeconds (30 days)?
# Also: what does an approver ServiceAccount need, and is there anything it
# cannot get signed?

set -euo pipefail
source "$(dirname -- "${BASH_SOURCE[0]}")/lib.sh"

section "Q2 setup: provisioning-server SA (create CSRs) and approver SA (approve only)"
k create namespace sonic-operator-system --dry-run=client -o yaml | k apply -f - >/dev/null
k apply -f - >/dev/null <<EOF
apiVersion: v1
kind: ServiceAccount
metadata: {name: provisioner, namespace: sonic-operator-system}
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: approver, namespace: sonic-operator-system}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: spike:provisioner}
rules:
- {apiGroups: ["certificates.k8s.io"], resources: ["certificatesigningrequests"], verbs: ["create", "get", "watch"]}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: spike:provisioner}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: spike:provisioner}
subjects: [{kind: ServiceAccount, name: provisioner, namespace: sonic-operator-system}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: spike:approver}
rules:
- {apiGroups: ["certificates.k8s.io"], resources: ["certificatesigningrequests"], verbs: ["get", "list", "watch"]}
- {apiGroups: ["certificates.k8s.io"], resources: ["certificatesigningrequests/approval"], verbs: ["update"]}
- {apiGroups: ["certificates.k8s.io"], resources: ["signers"], resourceNames: ["kubernetes.io/kube-apiserver-client"], verbs: ["approve"]}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: spike:approver}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: spike:approver}
subjects: [{kind: ServiceAccount, name: approver, namespace: sonic-operator-system}]
EOF
sa_kubeconfig sonic-operator-system provisioner
sa_kubeconfig sonic-operator-system approver

section "Q2 signer configuration of kube-controller-manager"
kcm_signing_flags() {
  k -n kube-system get pod -l component=kube-controller-manager \
    -o jsonpath='{range .items[0].spec.containers[0].command[*]}{@}{"\n"}{end}' | grep -E 'cluster-signing|controllers'
}
run kcm_signing_flags

# request NAME EXPIRATION SUBJECT: provisioner creates, approver approves.
request() {
  local name="$1" exp="$2" subj="$3"
  new_csr_pem "${WORK}/${name}" "${subj}"
  k delete csr "${name}" --ignore-not-found >/dev/null
  csr_manifest "${name}" "${WORK}/${name}.csr" "${exp}" >"${WORK}/${name}.yaml"
  note "requested at $(date -u '+%b %e %H:%M:%S %Y GMT')"
  run as sa-provisioner create -f "${WORK}/${name}.yaml"
  run as sa-provisioner get csr "${name}" -o 'jsonpath=requester={.spec.username} groups={.spec.groups} expirationSeconds={.spec.expirationSeconds}{"\n"}'
  run as sa-approver certificate approve "${name}"
}

section "Q2a: SA-created CSR with expirationSeconds=2592000 (30 days)"
request enroll-sw1 2592000 "/CN=switch:sw1:1/O=sonic-operator:switches"
wait_cert enroll-sw1 "${WORK}/enroll-sw1.crt" sa-provisioner
run cert_info "${WORK}/enroll-sw1.crt"
run echo "lifetime_seconds=$(cert_lifetime_seconds "${WORK}/enroll-sw1.crt") (requested 2592000)"
cp "${WORK}/enroll-sw1.key" "${WORK}/enrolled-sw1.key"
cp "${WORK}/enroll-sw1.crt" "${WORK}/enrolled-sw1.crt"
write_kubeconfig enrolled-sw1
run as enrolled-sw1 auth whoami

section "Q2b: expirationSeconds above the signer's maximum (2 years requested)"
request enroll-long 63072000 "/CN=switch:long:1/O=sonic-operator:switches"
wait_cert enroll-long "${WORK}/enroll-long.crt" sa-provisioner
run echo "lifetime_seconds=$(cert_lifetime_seconds "${WORK}/enroll-long.crt") (requested 63072000)"

section "Q2c: expirationSeconds below the 600 s minimum"
new_csr_pem "${WORK}/enroll-short" "/CN=switch:short:1/O=sonic-operator:switches"
k delete csr enroll-short --ignore-not-found >/dev/null
csr_manifest enroll-short "${WORK}/enroll-short.csr" 300 >"${WORK}/enroll-short.yaml"
run as sa-provisioner create -f "${WORK}/enroll-short.yaml"

section "Q2d: the approver approves whatever subject is requested"
note "subject with group system:masters"
request enroll-masters 3600 "/CN=evil/O=system:masters"
sleep 3
run k get csr enroll-masters -o 'jsonpath={range .status.conditions[*]}{.type}={.status} reason={.reason} msg={.message}{"\n"}{end}'
if k get csr enroll-masters -o jsonpath='{.status.certificate}' | grep -q .; then
  k get csr enroll-masters -o jsonpath='{.status.certificate}' | base64 -d >"${WORK}/masters.crt"
  cp "${WORK}/enroll-masters.key" "${WORK}/masters.key"
  write_kubeconfig masters
  run as masters auth whoami
  run as masters auth can-i '*' '*' --all-namespaces
else
  note "no certificate issued for system:masters"
fi
note "subject impersonating a kubelet"
request enroll-node 3600 "/CN=system:node:switchlet-spike-control-plane/O=system:nodes"
wait_cert enroll-node "${WORK}/enroll-node.crt" sa-provisioner
run cert_info "${WORK}/enroll-node.crt"
run echo "lifetime_seconds=$(cert_lifetime_seconds "${WORK}/enroll-node.crt") (requested 3600)"
cp "${WORK}/enroll-node.key" "${WORK}/fakenode.key"
cp "${WORK}/enroll-node.crt" "${WORK}/fakenode.crt"
write_kubeconfig fakenode
run as fakenode auth whoami
run as fakenode get nodes

section "Q2e: approver without the signers/approve permission"
k apply -f - >/dev/null <<EOF
apiVersion: v1
kind: ServiceAccount
metadata: {name: approver-nosigner, namespace: sonic-operator-system}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: spike:approver-nosigner}
rules:
- {apiGroups: ["certificates.k8s.io"], resources: ["certificatesigningrequests"], verbs: ["get", "list", "watch"]}
- {apiGroups: ["certificates.k8s.io"], resources: ["certificatesigningrequests/approval"], verbs: ["update"]}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: spike:approver-nosigner}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: spike:approver-nosigner}
subjects: [{kind: ServiceAccount, name: approver-nosigner, namespace: sonic-operator-system}]
EOF
sa_kubeconfig sonic-operator-system approver-nosigner
new_csr_pem "${WORK}/enroll-sw2" "/CN=switch:sw2:1/O=sonic-operator:switches"
k delete csr enroll-sw2 --ignore-not-found >/dev/null
csr_manifest enroll-sw2 "${WORK}/enroll-sw2.csr" 2592000 | as sa-provisioner create -f - >/dev/null
run as sa-approver-nosigner certificate approve enroll-sw2

section "Q2f: who may create CSRs by default"
run as sa-approver-nosigner auth can-i create certificatesigningrequests
run k get clusterrolebinding -o 'jsonpath={range .items[?(@.roleRef.name=="system:node-bootstrapper")]}{.metadata.name} -> {.subjects}{"\n"}{end}'
