#!/bin/bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Q4: after deleting the RoleBinding, how quickly is an open watch cut off?
#
# Part A (default kube-apiserver flags): open watches on the switch's
# SwitchConfig and Secret, delete the RoleBinding, keep changing the objects
# for OBSERVE_SECONDS and record which changes still reach the revoked client.
#
# Part B (PART_B=1, default): restart kube-apiserver with
# --min-request-timeout=60 to show what bounds a watch's lifetime on the
# server side, measure when the revoked watch ends (ROUNDS times), check
# whether a client-chosen timeoutSeconds overrides that bound, then restore
# the manifest.
#
# PART_A=0 skips part A. Part A takes OBSERVE_SECONDS, part B about
# ROUNDS*2 + LONG_WATCH_SECONDS/60 minutes plus two kube-apiserver restarts.

set -euo pipefail
source "$(dirname -- "${BASH_SOURCE[0]}")/lib.sh"

OBSERVE_SECONDS="${OBSERVE_SECONDS:-300}"
PART_B="${PART_B:-1}"
NODE="${CLUSTER_NAME}-control-plane"
MANIFEST=/etc/kubernetes/manifests/kube-apiserver.yaml

PIDS=()
cleanup() {
  local p
  for p in "${PIDS[@]}"; do kill "${p}" 2>/dev/null || true; done
  if docker exec "${NODE}" test -f /root/kube-apiserver.yaml.orig 2>/dev/null; then
    docker exec "${NODE}" cp /root/kube-apiserver.yaml.orig "${MANIFEST}"
    docker exec "${NODE}" rm -f /root/kube-apiserver.yaml.orig
  fi
}
trap cleanup EXIT

# start_watch NAME PATH: background watch as sw1, raw events to .work/watch-NAME.log.
start_watch() {
  local name="$1" path="$2"
  : >"${WORK}/watch-${name}.log"
  curl -sS -N --cacert "${WORK}/ca.crt" --cert "${WORK}/sw1.crt" --key "${WORK}/sw1.key" \
    -o "${WORK}/watch-${name}.log" -w 'curl exit: HTTP %{http_code}\n' \
    "${API}${path}" >"${WORK}/watch-${name}.status" 2>&1 &
  echo "$!"
}
alive() { kill -0 "$1" 2>/dev/null && echo open || echo closed; }

CR="/apis/${CRD_GROUP}/v1alpha1/namespaces/${NS}/switchconfigs"
SEC="/api/v1/namespaces/${NS}/secrets"

bump() {
  local rev="$1"
  k patch switchconfig sw1 -n "${NS}" --type=merge -p "{\"spec\":{\"hostname\":\"${rev}\"}}" >/dev/null
  k patch secret sw1 -n "${NS}" --type=merge -p "{\"stringData\":{\"bgpPassword\":\"${rev}\"}}" >/dev/null
}
seen() {
  local rev="$1" b64
  b64="$(printf '%s' "${rev}" | base64 -w0)"
  printf 'SwitchConfig watch saw %s: %s; Secret watch saw %s: %s\n' "${rev}" \
    "$(grep -q "\"hostname\":\"${rev}\"" "${WORK}/watch-cr.log" && echo yes || echo no)" "${rev}" \
    "$(grep -q "\"bgpPassword\":\"${b64}\"" "${WORK}/watch-sec.log" && echo yes || echo no)"
}

section "Q4 setup"
k -n kube-system wait --for=condition=Ready pod -l 'component in (kube-controller-manager,kube-scheduler)' --timeout=300s >/dev/null
ensure_base
issue_cert sw1 "/CN=switch:sw1:1/O=sonic-operator:switches"
grant_switch sw1 "switch:sw1:1"

if [[ "${PART_A:-1}" == "1" ]]; then
section "Q4 part A setup"
CR_PID="$(start_watch cr "${CR}?fieldSelector=metadata.name%3Dsw1&watch=1")"
SEC_PID="$(start_watch sec "${SEC}?fieldSelector=metadata.name%3Dsw1&watch=1")"
PIDS+=("${CR_PID}" "${SEC_PID}")
sleep 2
bump before-revoke
sleep 2
run seen before-revoke

section "Q4 part A: delete the RoleBinding"
T0="$(date +%s)"
run k delete rolebinding switch-sw1 -n "${NS}"
note "new requests are denied at once"
curl_as sw1 GET "${CR}/sw1"
curl_as sw1 GET "${SEC}/sw1"
curl_as sw1 GET "${SEC}?fieldSelector=metadata.name%3Dsw1&watch=1&timeoutSeconds=2"
run as sw1 patch switchconfig sw1 -n "${NS}" --subresource=status --type=merge -p '{"status":{"appliedGeneration":2}}'

section "Q4 part A: open watches after revocation (observing ${OBSERVE_SECONDS}s)"
i=0
while (($(date +%s) - T0 < OBSERVE_SECONDS)); do
  i=$((i + 1))
  bump "after-revoke-${i}"
  sleep 2
  printf 't+%ss: watches %s/%s; ' "$(($(date +%s) - T0))" "$(alive "${CR_PID}")" "$(alive "${SEC_PID}")"
  seen "after-revoke-${i}"
  sleep $((i < 3 ? 10 : 60))
done

section "Q4 part A: delete and re-create the Secret (what reprovisioning with the same name does)"
k delete secret sw1 -n "${NS}" >/dev/null
k create secret generic sw1 -n "${NS}" --from-literal=bgpPassword=generation-2-secret >/dev/null
sleep 2
printf 'watches %s/%s; ' "$(alive "${CR_PID}")" "$(alive "${SEC_PID}")"
run grep -c '"type":"DELETED"' "${WORK}/watch-sec.log"
seen generation-2-secret
note "event types received by the revoked Secret watch, in order"
run sh -c "grep -o '\"type\":\"[A-Z]*\"' '${WORK}/watch-sec.log' | tr '\n' ' '"

section "Q4 part A: a new generation under a new object name is not delivered to the old watch"
k delete secret sw1 -n "${NS}" >/dev/null
k create secret generic sw1-g2 -n "${NS}" --from-literal=bgpPassword=generation-2-renamed >/dev/null
sleep 2
printf 'watches %s/%s; ' "$(alive "${CR_PID}")" "$(alive "${SEC_PID}")"
seen generation-2-renamed
run sh -c "grep -o '\"type\":\"[A-Z]*\"' '${WORK}/watch-sec.log' | tr '\n' ' '"
k delete secret sw1-g2 -n "${NS}" >/dev/null
ensure_base
for p in "${PIDS[@]}"; do kill "${p}" 2>/dev/null || true; done
PIDS=()
grant_switch sw1 "switch:sw1:1"
fi

if [[ "${PART_B}" != "1" ]]; then
  exit 0
fi

section "Q4 part B: kube-apiserver with --min-request-timeout=60"
run sh -c "docker exec ${NODE} grep -c min-request-timeout ${MANIFEST} || true"
docker exec "${NODE}" cp "${MANIFEST}" /root/kube-apiserver.yaml.orig
docker exec "${NODE}" sed -i 's/^    - kube-apiserver$/    - kube-apiserver\n    - --min-request-timeout=60/' "${MANIFEST}"
run docker exec "${NODE}" grep -n -- '--min-request-timeout' "${MANIFEST}"
note "waiting for kube-apiserver to restart with the new flag"
for _ in $(seq 1 90); do
  if k -n kube-system get pod "kube-apiserver-${NODE}" -o jsonpath='{.spec.containers[0].command}' 2>/dev/null | grep -q min-request-timeout=60 &&
    k get --raw /readyz >/dev/null 2>&1; then
    break
  fi
  sleep 2
done
run sh -c "kubectl --kubeconfig '${KUBECONFIG}' -n kube-system get pod kube-apiserver-${NODE} -o jsonpath='{.spec.containers[0].command}' | tr ',' '\n' | grep min-request"
note "waiting until watches are served again (the restarted server answers 429 while initialising)"
grant_switch sw1 "switch:sw1:1"
for _ in $(seq 1 60); do
  code="$(curl -s -o /dev/null -w '%{http_code}' --cacert "${WORK}/ca.crt" --cert "${WORK}/sw1.crt" --key "${WORK}/sw1.key" \
    "${API}${CR}?fieldSelector=metadata.name%3Dsw1&watch=1&timeoutSeconds=1" || true)"
  [[ "${code}" == "200" ]] && break
  sleep 2
done
echo "warm-up watch: HTTP ${code}"

for round in $(seq 1 "${ROUNDS:-3}"); do
  section "Q4 part B round ${round}: revoked watch lifetime"
  grant_switch sw1 "switch:sw1:1"
  sleep 1
  W0="$(date +%s)"
  CR_PID="$(start_watch cr "${CR}?fieldSelector=metadata.name%3Dsw1&watch=1")"
  PIDS+=("${CR_PID}")
  sleep 1
  k delete rolebinding switch-sw1 -n "${NS}" >/dev/null
  while kill -0 "${CR_PID}" 2>/dev/null && (($(date +%s) - W0 < 300)); do
    bump "b${round}-$(date +%s)"
    sleep 5
  done
  printf 'watch closed by server after %ss (watch %s)\n' "$(($(date +%s) - W0))" "$(alive "${CR_PID}")"
  run cat "${WORK}/watch-cr.status"
  note "the informer's reconnect is now denied"
  curl_as sw1 GET "${CR}?fieldSelector=metadata.name%3Dsw1&watch=1&timeoutSeconds=2"
done

section "Q4 part B: the client picks timeoutSeconds=86400 (a compromised switch would)"
grant_switch sw1 "switch:sw1:1"
sleep 1
W0="$(date +%s)"
CR_PID="$(start_watch cr "${CR}?fieldSelector=metadata.name%3Dsw1&watch=1&timeoutSeconds=86400")"
PIDS+=("${CR_PID}")
sleep 1
k delete rolebinding switch-sw1 -n "${NS}" >/dev/null
while kill -0 "${CR_PID}" 2>/dev/null && (($(date +%s) - W0 < ${LONG_WATCH_SECONDS:-300})); do
  bump "long-$(date +%s)"
  sleep 5
done
printf 'after %ss the watch is %s (server min-request-timeout=60); ' "$(($(date +%s) - W0))" "$(alive "${CR_PID}")"
last="$(grep -o '"hostname":"long-[0-9]*"' "${WORK}/watch-cr.log" | tail -1)"
echo "last event received: ${last}, $(($(date +%s) - ${last//[^0-9]/})) s ago"
kill "${CR_PID}" 2>/dev/null || true

section "Q4 part B: restore kube-apiserver manifest"
docker exec "${NODE}" cp /root/kube-apiserver.yaml.orig "${MANIFEST}"
docker exec "${NODE}" rm -f /root/kube-apiserver.yaml.orig
for _ in $(seq 1 90); do
  if ! k -n kube-system get pod "kube-apiserver-${NODE}" -o jsonpath='{.spec.containers[0].command}' 2>/dev/null | grep -q min-request-timeout &&
    k get --raw /readyz >/dev/null 2>&1; then
    break
  fi
  sleep 2
done
run k get --raw /readyz
note "a single-node control plane loses kube-controller-manager and scheduler leader election on every kube-apiserver restart; wait for them"
k -n kube-system wait --for=condition=Ready pod -l 'component in (kube-controller-manager,kube-scheduler)' --timeout=300s >/dev/null || true
run k -n kube-system get pod -l 'component in (kube-controller-manager,kube-scheduler)'
grant_switch sw1 "switch:sw1:1"
