#!/bin/bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Q1: does a Role restricted by resourceNames authorize list and watch with a
# metadata.name field selector, for a custom resource, a Secret and a Lease?

set -euo pipefail
source "$(dirname -- "${BASH_SOURCE[0]}")/lib.sh"

section "Q1 setup"
ensure_base
issue_cert sw1 "/CN=switch:sw1:1/O=sonic-operator:switches"
grant_switch sw1 "switch:sw1:1"
run as sw1 auth whoami

CR="/apis/${CRD_GROUP}/v1alpha1/namespaces/${NS}/switchconfigs"
SEC="/api/v1/namespaces/${NS}/secrets"
LEASE="/apis/coordination.k8s.io/v1/namespaces/${NS}/leases"

for kind in CR SEC LEASE; do
  base="${!kind}"
  section "Q1 ${kind}: ${base}"
  note "get own object"
  curl_as sw1 GET "${base}/sw1"
  note "get other switch's object"
  curl_as sw1 GET "${base}/sw2"
  note "list without field selector"
  curl_as sw1 GET "${base}"
  note "list with fieldSelector=metadata.name=sw1"
  curl_as sw1 GET "${base}?fieldSelector=metadata.name%3Dsw1"
  note "list with fieldSelector=metadata.name=sw2"
  curl_as sw1 GET "${base}?fieldSelector=metadata.name%3Dsw2"
  note "list with labelSelector only"
  curl_as sw1 GET "${base}?labelSelector=switch%3Dsw1"
  note "watch with fieldSelector=metadata.name=sw1 (2s server timeout)"
  curl_as sw1 GET "${base}?fieldSelector=metadata.name%3Dsw1&watch=1&timeoutSeconds=2"
  note "watch without field selector"
  curl_as sw1 GET "${base}?watch=1&timeoutSeconds=2"
  note "watch with fieldSelector=metadata.name=sw2"
  curl_as sw1 GET "${base}?fieldSelector=metadata.name%3Dsw2&watch=1&timeoutSeconds=2"
  note "streaming list (WatchList: sendInitialEvents) with field selector, as newer client-go informers do"
  curl_as sw1 GET "${base}?fieldSelector=metadata.name%3Dsw1&watch=1&sendInitialEvents=true&resourceVersionMatch=NotOlderThan&allowWatchBookmarks=true&timeoutSeconds=2"
  note "field selector that is not a plain equality on metadata.name"
  curl_as sw1 GET "${base}?fieldSelector=metadata.name%21%3Dsw2"
  curl_as sw1 GET "${base}?fieldSelector=metadata.name%3Dsw1,metadata.namespace%3D${NS}"
done

section "Q1 kubectl (client-go) equivalents"
run as sw1 get switchconfigs -n "${NS}" --field-selector metadata.name=sw1
run as sw1 get secrets -n "${NS}" --field-selector metadata.name=sw1
run as sw1 get leases -n "${NS}" --field-selector metadata.name=sw1
run as sw1 get switchconfigs -n "${NS}"
run as sw1 get switchconfig sw1 -n "${NS}" --watch --request-timeout=3s

section "Q1 writes: status subresource, Lease update, create"
run as sw1 patch switchconfig sw1 -n "${NS}" --subresource=status --type=merge -p '{"status":{"appliedGeneration":1}}'
run as sw1 patch switchconfig sw2 -n "${NS}" --subresource=status --type=merge -p '{"status":{"appliedGeneration":1}}'
run as sw1 patch switchconfig sw1 -n "${NS}" --type=merge -p '{"spec":{"hostname":"hijack"}}'
run as sw1 patch lease sw1 -n "${NS}" --type=merge -p "{\"spec\":{\"renewTime\":\"$(date -u +%Y-%m-%dT%H:%M:%S.000000Z)\"}}"
run as sw1 patch lease sw2 -n "${NS}" --type=merge -p "{\"spec\":{\"renewTime\":\"$(date -u +%Y-%m-%dT%H:%M:%S.000000Z)\"}}"
note "Lease renewal as client-go does it (get + update/PUT), which is what the design grants"
as sw1 get lease sw1 -n "${NS}" -o json >"${WORK}/lease-sw1.json"
sed -i "s/\"holderIdentity\": \"sw1\"/\"holderIdentity\": \"sw1\", \"renewTime\": \"$(date -u +%Y-%m-%dT%H:%M:%S.000000Z)\"/" "${WORK}/lease-sw1.json"
run as sw1 replace -f "${WORK}/lease-sw1.json"
run as sw1 get lease sw1 -n "${NS}" -o 'jsonpath={.spec.renewTime}{"\n"}'
note "create cannot be restricted by resourceNames; the object must exist beforehand"
k delete lease sw1 -n "${NS}" >/dev/null
k apply -f - >/dev/null <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: switch-sw1-create-lease, namespace: ${NS}}
rules:
- {apiGroups: ["coordination.k8s.io"], resources: ["leases"], resourceNames: ["sw1"], verbs: ["create"]}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: switch-sw1-create-lease, namespace: ${NS}}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: switch-sw1-create-lease}
subjects: [{apiGroup: rbac.authorization.k8s.io, kind: User, name: "switch:sw1:1"}]
EOF
run as sw1 create -f - <<EOF
apiVersion: coordination.k8s.io/v1
kind: Lease
metadata: {name: sw1, namespace: ${NS}}
spec: {holderIdentity: sw1}
EOF
run as sw1 auth can-i create leases/sw1 -n "${NS}"
k delete role,rolebinding switch-sw1-create-lease -n "${NS}" --ignore-not-found >/dev/null
k delete lease sw1 -n "${NS}" --ignore-not-found >/dev/null
ensure_base
