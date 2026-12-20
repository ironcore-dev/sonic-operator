#!/bin/bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Q6: does an API Priority and Fairness flow schema matching the group
# sonic-operator:switches limit those clients as expected?

set -euo pipefail
source "$(dirname -- "${BASH_SOURCE[0]}")/lib.sh"

FLOOD="${FLOOD:-3000}"
PARALLEL="${PARALLEL:-300}"

section "Q6 setup"
ensure_base
issue_cert sw1 "/CN=switch:sw1:1/O=sonic-operator:switches"
issue_cert sw2 "/CN=switch:sw2:1/O=sonic-operator:switches"
issue_cert revoked "/CN=switch:sw7:1/O=sonic-operator:switches"
issue_cert lone "/CN=lone-client"
grant_switch sw1 "switch:sw1:1"
grant_switch sw2 "switch:sw2:1"
k delete flowschema sonic-operator-switches --ignore-not-found >/dev/null
k delete prioritylevelconfiguration sonic-operator-switches --ignore-not-found >/dev/null

# flood ID PATH N P: N GETs of PATH as ID over one HTTP/2 connection with up
# to P streams in flight; prints a histogram of status codes.
flood() {
  local id="$1" path="$2" n="$3" p="$4"
  curl -s -Z --parallel-max "${p}" --parallel-immediate --http2 --cacert "${WORK}/ca.crt" \
    --cert "${WORK}/${id}.crt" --key "${WORK}/${id}.key" \
    -w '\nCODE %{http_code}\n' "${API}${path}?n=[1-${n}]" 2>&1 | grep '^CODE' | sort | uniq -c | tr '\n' ' '
  echo
}

# load_test LABEL: sw1 floods; sw2 (another switch) and lone-client (not a
# switch) make modest parallel requests at the same time.
load_test() {
  local label="$1"
  note "${label}: sw1 floods ${FLOOD} GETs (${PARALLEL} in flight); sw2 and lone-client send 200 GETs each (20 in flight) at the same time"
  flood sw1 "/api/v1/namespaces/${NS}/secrets/sw1" "${FLOOD}" "${PARALLEL}" >"${WORK}/flood-sw1.txt" &
  local f1=$!
  sleep 0.3
  flood sw2 "/api/v1/namespaces/${NS}/secrets/sw2" 200 20 >"${WORK}/flood-sw2.txt" &
  local f2=$!
  flood lone /version 200 20 >"${WORK}/flood-lone.txt" &
  local f3=$!
  wait "${f1}" "${f2}" "${f3}"
  echo "sw1 (flooding switch): $(cat "${WORK}/flood-sw1.txt")"
  echo "sw2 (other switch):    $(cat "${WORK}/flood-sw2.txt")"
  echo "lone-client (non-switch, global-default): $(cat "${WORK}/flood-lone.txt")"
}

pf_headers() {
  curl -s -D - -o /dev/null --cacert "${WORK}/ca.crt" --cert "${WORK}/$1.crt" --key "${WORK}/$1.key" \
    "${API}/api/v1/namespaces/${NS}/secrets/sw1" | grep -i -E '^HTTP|x-kubernetes-pf' | tr -d '\r'
}
uids() {
  k get flowschema -o 'jsonpath={range .items[*]}{.metadata.uid} flowschema {.metadata.name}{"\n"}{end}'
  k get prioritylevelconfiguration -o 'jsonpath={range .items[*]}{.metadata.uid} prioritylevel {.metadata.name}{"\n"}{end}'
}
metrics() {
  k get --raw /metrics | grep -E "^apiserver_flowcontrol_(rejected_requests_total|nominal_limit_seats|current_limit_seats)\{.*priority_level=\"($1)\"" || true
}

section "Q6 baseline: no flow schema for switches"
run pf_headers sw1
run uids
load_test "baseline"
run metrics "global-default"

section "Q6 flow schema and priority level for group sonic-operator:switches"
k apply -f - <<EOF
apiVersion: flowcontrol.apiserver.k8s.io/v1
kind: PriorityLevelConfiguration
metadata: {name: sonic-operator-switches}
spec:
  type: Limited
  limited:
    nominalConcurrencyShares: 2
    lendablePercent: 0
    borrowingLimitPercent: 0
    limitResponse:
      type: Queue
      queuing: {queues: 64, handSize: 4, queueLengthLimit: 10}
---
apiVersion: flowcontrol.apiserver.k8s.io/v1
kind: FlowSchema
metadata: {name: sonic-operator-switches}
spec:
  priorityLevelConfiguration: {name: sonic-operator-switches}
  matchingPrecedence: 500
  distinguisherMethod: {type: ByUser}
  rules:
  - subjects:
    - kind: Group
      group: {name: sonic-operator:switches}
    resourceRules:
    - {verbs: ["*"], apiGroups: ["*"], resources: ["*"], namespaces: ["*"], clusterScope: true}
    nonResourceRules:
    - {verbs: ["*"], nonResourceURLs: ["*"]}
EOF
sleep 3
run k get flowschema sonic-operator-switches -o 'jsonpath={range .status.conditions[*]}{.type}={.status} {.message}{"\n"}{end}'
run uids
note "which flow schema and priority level serve each identity (response headers)"
run pf_headers sw1
run pf_headers revoked
run pf_headers lone
run metrics "sonic-operator-switches|global-default"

section "Q6 load with the flow schema in place"
load_test "with flow schema"
run metrics "sonic-operator-switches"

section "Q6 a revoked switch (403 on everything) is limited the same way"
note "revoked floods ${FLOOD} GETs; its requests are all forbidden, but still pass through APF first"
echo "revoked: $(flood revoked "/api/v1/namespaces/${NS}/secrets/sw1" "${FLOOD}" "${PARALLEL}")"
run metrics "sonic-operator-switches"

section "Q6 long-running watches do not hold seats"
pids=()
for i in $(seq 1 50); do
  curl -s -N --cacert "${WORK}/ca.crt" --cert "${WORK}/sw1.crt" --key "${WORK}/sw1.key" -o /dev/null \
    "${API}/api/v1/namespaces/${NS}/secrets?fieldSelector=metadata.name%3Dsw1&watch=1&timeoutSeconds=60" &
  pids+=("$!")
done
sleep 5
echo "50 open watches from sw1; sw2 meanwhile: $(flood sw2 "/api/v1/namespaces/${NS}/secrets/sw2" 200 20)"
run sh -c "kubectl --kubeconfig '${KUBECONFIG}' get --raw /metrics | grep -E '^apiserver_flowcontrol_current_executing_seats\{.*priority_level=\"sonic-operator-switches\"' || true"
kill "${pids[@]}" 2>/dev/null || true
