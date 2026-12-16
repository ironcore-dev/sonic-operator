#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: management-route cut with rollback.
#
# Apply a generation that cuts the switch's management route. The switch rolls
# back to the previous generation within the watchdog deadline, reports the
# failure in status, and does not retry that generation until it changes.
#
# The generation adds an address to a front-panel port whose connected subnet
# covers the address the switch sees the lab host as. That route is more
# specific than eth0's, so replies to the manager leave through the front
# panel and the manager cannot confirm the generation. The agent's
# transaction engine rolls it back at the deadline.
#
# Needs the agent with -switchconfig-transactions, the rollback watchdog
# (test/emulation/clos/install_watchdog.sh) and the manager with SwitchConfig
# delivery and network writes:
#
#   AGENT_ARGS="-read-only=false -allow-network-config \
#     -network-journal-dir /var/lib/sonic-operator-network \
#     -switchconfig-transactions -transaction-journal-dir /var/lib/sonic-operator-txn"
#   VLAB_MANAGER_ARGS="--observe-only=false --allow-network-config \
#     --enable-switchconfig-compiler --deliver-switchconfig"

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

# Commit-confirm deadline of the agent (-transaction-deadline). The deadline
# counts from the agent's journal write, a moment after the manager records
# attemptedGeneration; the slack covers that, the restore and this script's
# polling. The rollback must be seen within deadline + slack of the send.
: "${VLAB_TXN_DEADLINE:=60}"
: "${VLAB_TXN_SLACK:=15}"
SC_NAMESPACE="sonic-switches"
OBJECT="vlab-020-mgmt-cut"

grep -q -- '--deliver-switchconfig' <<<"${VLAB_MANAGER_ARGS}" ||
  vlab::skip "needs VLAB_MANAGER_ARGS with --enable-switchconfig-compiler --deliver-switchconfig --observe-only=false --allow-network-config"

mapfile -t switches < <(kubectl get switches -l "${VLAB_SWITCH_LABEL}" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
((${#switches[@]} > 0)) || vlab::die "no lab Switch objects found (label ${VLAB_SWITCH_LABEL})"
sw="${switches[0]}"
for s in "${switches[@]}"; do
  if [[ "${s}" == *leaf* ]]; then
    sw="${s}"
    break
  fi
done
ip="$(kubectl get switch "${sw}" -o jsonpath='{.spec.management.host}')"
[[ -n "${ip}" ]] || vlab::die "${sw}: no management host"

vlab::ssh "${ip}" "docker inspect -f '{{.Args}}' ${VLAB_AGENT_CONTAINER}" | grep -q -- '-switchconfig-transactions' ||
  vlab::skip "the agent on ${sw} runs without -switchconfig-transactions (set AGENT_ARGS for redeploy_agent.sh)"
# The agent applies only while the independent rollback watchdog runs, unless
# it was started with -allow-transactions-without-watchdog.
if ! vlab::ssh "${ip}" "docker inspect -f '{{.Args}}' ${VLAB_AGENT_CONTAINER}" | grep -q -- '-allow-transactions-without-watchdog'; then
  [[ "$(vlab::ssh "${ip}" "systemctl is-active sonic-operator-host-recovery.timer" | tr -d '\r')" == "active" ]] ||
    vlab::skip "the rollback watchdog is not installed on ${sw} (test/emulation/clos/install_watchdog.sh)"
fi

cleanup() {
  kubectl delete switchl3interface "${OBJECT}" --ignore-not-found --wait=false >/dev/null 2>&1 || true
}
trap cleanup EXIT

kubectl get namespace "${SC_NAMESPACE}" >/dev/null 2>&1 || kubectl create namespace "${SC_NAMESPACE}" >/dev/null

# The address the switch sees the lab host as: the source of this SSH session,
# which takes the same path as the manager's agent connection.
peer="$(vlab::ssh "${ip}" 'echo "${SSH_CLIENT%% *}"' | tr -d '\r')"
[[ "${peer}" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || vlab::die "${sw}: cannot tell the lab host's address (${peer})"

# A front-panel port that is up; the last one, because it has no lab link.
port=""
for p in $(vlab::ssh "${ip}" "sonic-db-cli CONFIG_DB KEYS 'PORT|Ethernet*'" | sed 's/^PORT|//' | tr -d '\r' | sort -rV); do
  if [[ "$(vlab::ssh "${ip}" "sonic-db-cli APPL_DB HGET 'PORT_TABLE:${p}' oper_status" | tr -d '\r')" == "up" ]]; then
    port="${p}"
    break
  fi
done
[[ -n "${port}" ]] || vlab::skip "${sw}: no front-panel port that is up"
# A /30 that contains the lab host's address, with another host address of it.
last="${peer##*.}"
base=$((last & ~3))
host=$((base + 1))
((host != last)) || host=$((base + 2))
cut_addr="${peer%.*}.${host}/30"
vlab::log "${sw} (${ip}): cutting the management path to ${peer} with ${cut_addr} on ${port}"

cut_key="INTERFACE|${port}|${cut_addr}"
cut_present() {
  [[ -n "$(vlab::ssh "${ip}" "sonic-db-cli CONFIG_DB KEYS '${cut_key}'" 2>/dev/null | tr -d '\r')" ]]
}
rolled_back_and_reachable() {
  vlab::agent_tls_ok "${ip}" && ! cut_present
}
if cut_present; then
  vlab::die "${sw}: ${cut_key} exists before the scenario"
fi

# Start from a saved configuration that matches the running one.
vlab::sync_saved_config "${ip}"
saved_before="$(vlab::keep_saved_config "${ip}")"
[[ -n "${saved_before}" ]] || vlab::die "${sw}: cannot read the saved configuration"

switchconfig_field() {
  kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o jsonpath="$1" 2>/dev/null || true
}
generation_before="$(switchconfig_field '{.metadata.generation}')"

kubectl apply -f - >/dev/null <<EOF
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchL3Interface
metadata:
  name: ${OBJECT}
spec:
  switchRef:
    name: ${sw}
  managementPolicy: Manage
  name: ${port}
  addresses: ["${cut_addr}"]
EOF

# The generation that carries the object.
compiled() {
  local g
  g="$(switchconfig_field '{.metadata.generation}')"
  [[ -n "${g}" && "${g}" != "${generation_before}" ]] &&
    kubectl get switchl3interface "${OBJECT}" -o jsonpath='{.status.conditions[?(@.type=="Compiled")].status}' 2>/dev/null | grep -q True
}
vlab::wait_for 180 5 "the SwitchConfig generation with ${OBJECT}" compiled || vlab::die "${OBJECT} was not compiled"
cut_generation="$(switchconfig_field '{.metadata.generation}')"
vlab::log "generation ${cut_generation} cuts the management path"

attempted() { [[ "$(switchconfig_field '{.status.attemptedGeneration}')" == "${cut_generation}" ]]; }
if ! vlab::wait_for 300 2 "generation ${cut_generation} to be sent" attempted; then
  kubectl get switchl3interface "${OBJECT}" -o yaml >&2 || true
  vlab::die "generation ${cut_generation} was not sent"
fi
sent_at=${SECONDS}

# Applied: the agent stops answering the lab host.
cut_seen=0
until ((SECONDS - sent_at > VLAB_TXN_DEADLINE)); do
  if ! vlab::agent_tls_ok "${ip}"; then
    cut_seen=1
    vlab::log "the agent on ${sw} is unreachable $((SECONDS - sent_at))s after the send: the management path is cut"
    break
  fi
  sleep 2
done
((cut_seen)) || vlab::die "the agent stayed reachable; the generation did not cut the management path"

# Rolled back within the deadline, counted from the send.
limit=$((VLAB_TXN_DEADLINE + VLAB_TXN_SLACK))
until rolled_back_and_reachable; do
  ((SECONDS - sent_at <= limit)) ||
    vlab::die "${sw}: ${cut_key} still present or the agent unreachable $((SECONDS - sent_at))s after the send (limit ${limit}s)"
  sleep 2
done
rolled_back_after=$((SECONDS - sent_at))
((rolled_back_after <= limit)) || vlab::die "${sw}: rolled back ${rolled_back_after}s after the send (limit ${limit}s)"
vlab::log "${sw}: rolled back and reachable again ${rolled_back_after}s after the send (deadline ${VLAB_TXN_DEADLINE}s, limit ${limit}s)"
vlab::ssh "${ip}" "docker logs ${VLAB_AGENT_CONTAINER} 2>&1 | grep -q 'rolling back: deadline expired before confirmation'" ||
  vlab::die "${sw}: the agent did not log a deadline rollback"

# The unconfirmed generation never reached the saved configuration, and the
# rollback did not rewrite it: config_db.json is unchanged.
vlab::check_saved_config "${ip}" "${saved_before}" ||
  vlab::die "${sw}: the saved configuration changed during the unconfirmed generation or its rollback"
if vlab::ssh "${ip}" "grep -qF '${cut_addr}' /etc/sonic/config_db.json"; then
  vlab::die "${sw}: ${cut_addr} is in the saved configuration"
fi

failed() { [[ "$(switchconfig_field '{.status.failedGeneration}')" == "${cut_generation}" ]]; }
if ! vlab::wait_for 300 5 "failedGeneration ${cut_generation}" failed; then
  kubectl get switchconfig -n "${SC_NAMESPACE}" "${sw}" -o yaml >&2 || true
  vlab::die "SwitchConfig does not report failedGeneration ${cut_generation}"
fi
[[ "$(switchconfig_field '{.status.appliedGeneration}')" != "${cut_generation}" ]] ||
  vlab::die "the rolled back generation is reported applied"
reason="$(kubectl get switchl3interface "${OBJECT}" -o jsonpath='{.status.conditions[?(@.type=="Applied")].reason}')"
[[ "${reason}" == "RolledBack" ]] || vlab::die "Applied reason of ${OBJECT} is ${reason}, want RolledBack"

# Not retried: the address stays absent through further delivery rounds.
vlab::log "checking that generation ${cut_generation} is not attempted again"
for _ in $(seq 1 12); do
  sleep 10
  if cut_present; then
    vlab::die "${sw}: the latched generation was applied again"
  fi
done
failed || vlab::die "failedGeneration changed without a new generation"

vlab::log "${sw}: generation ${cut_generation} rolled back, reported and not retried"
