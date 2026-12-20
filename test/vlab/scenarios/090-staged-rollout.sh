#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: staged rollout of SwitchConfig revisions (#57,
# docs/usage/staged-rollout.md).
#
# A leaf and a spine of the lab join a Fabric whose spec.rollout has
# batchSize 1 and one stage, "canary", that selects the leaf; the spine is in
# no stage, so it comes last.
#
# 1. A change that touches both switches (a SwitchVRF on each) is applied
#    batch by batch: the leaf first, and the spine's SwitchConfig is not
#    written before the leaf has applied its generation with Configured,
#    Running and Persisted True. No batch lists more than one switch.
# 2. A second change touches both switches again (another SwitchVRF on each)
#    and also sets an MTU on a leaf port that differs from the configured one,
#    which the agent refuses (as in 044-port-adoption). The leaf rolls the
#    generation back (status.failedGeneration), the rollout pauses with
#    reason Failed and lists the leaf in status.rollout.failed. The spine
#    keeps its previous SwitchConfig: its generation does not change, the
#    held revision is in Switch status.pendingSwitchConfig, the second VRF is
#    not in its CONFIG_DB and its saved configuration does not change, also
#    after waiting.
# 3. spec.rollout.abort: the phase is Aborted. The leaf's MTU is put back,
#    and the compiler holds that revision too: the leaf's SwitchConfig keeps
#    the failed generation while the rollout is aborted.
# 4. spec.rollout.resume: the leaf is released first and applies the fixed
#    revision, then the spine applies the second change, and the rollout is
#    Complete.
#
# At the end, also when the scenario fails, the Fabric's spec.rollout is
# removed (a Fabric without a rollout releases everything at once), the
# scenario's objects are deleted and the leaf port is put back as it was,
# the switches leave the Fabric and it is deleted. The cleanup then waits
# until both SwitchConfigs carry the spec they had before the scenario and
# have applied it, and fails, naming what is left, if they do not.
#
# Needs the manager with --switchconfig-staged-rollout next to what
# 040-brownfield-adoption needs (--enable-switchconfig-compiler
# --deliver-switchconfig --switchconfig-ownership --observe-only=false
# --allow-network-config, and the agents with -switchconfig-transactions and
# -switchconfig-ownership-file); skipped otherwise. Needs a leaf and a spine
# that are in no Fabric.
#
# Two batches per change, a failure, an abort and a resume: the waits below
# add up to more than run.sh's default 30 minutes.
# vlab-scenario-timeout: 3600

# A && B || vlab::die is meant: vlab::die exits.
# shellcheck disable=SC2015

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

SC_NAMESPACE="sonic-switches"
FABRIC="vlab-090"
FABRIC_LABEL="sonic.k8c.io/fabric"
CANARY_LABEL="vlab.sonic.k8c.io/090-stage"
P="vlab-090"
VRF_A="Vrf090a"
VRF_B="Vrf090b"
# Longer than the default 10 s: the second change is three objects, applied
# one by one, and must reach the leaf as one revision.
SETTLE=20

for flag in --switchconfig-staged-rollout --enable-switchconfig-compiler --deliver-switchconfig --switchconfig-ownership; do
  [[ " ${VLAB_MANAGER_ARGS} " == *" ${flag} "* ]] ||
    vlab::skip "needs VLAB_MANAGER_ARGS with --switchconfig-staged-rollout --enable-switchconfig-compiler --deliver-switchconfig --switchconfig-ownership --observe-only=false --allow-network-config (missing ${flag})"
done
vlab::require jq

mapfile -t switches < <(kubectl get switches -l "${VLAB_SWITCH_LABEL}" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' | sort)
((${#switches[@]} > 0)) || vlab::die "no lab Switch objects found (label ${VLAB_SWITCH_LABEL})"
leaf="" spine=""
for s in "${switches[@]}"; do
  [[ -z "${leaf}" && "${s}" == *leaf* ]] && leaf="${s}" || true
  [[ -z "${spine}" && "${s}" == *spine* ]] && spine="${s}" || true
done
[[ -n "${leaf}" && -n "${spine}" ]] || vlab::skip "needs a lab leaf and a lab spine (found: ${switches[*]})"

leaf_ip="$(kubectl get switch "${leaf}" -o jsonpath='{.spec.management.host}')"
spine_ip="$(kubectl get switch "${spine}" -o jsonpath='{.spec.management.host}')"
[[ -n "${leaf_ip}" && -n "${spine_ip}" ]] || vlab::die "no management host for ${leaf} or ${spine}"
for pair in "${leaf}=${leaf_ip}" "${spine}=${spine_ip}"; do
  agent_args="$(vlab::ssh "${pair#*=}" "docker inspect -f '{{.Args}}' ${VLAB_AGENT_CONTAINER}")"
  grep -q -- '-switchconfig-transactions' <<<"${agent_args}" && grep -q -- '-switchconfig-ownership-file' <<<"${agent_args}" ||
    vlab::skip "the agent on ${pair%%=*} runs without -switchconfig-transactions and -switchconfig-ownership-file (set AGENT_ARGS for redeploy_agent.sh)"
done

# ---- helpers ---------------------------------------------------------------

cdb() { # IP ARGS...
  local ip="$1"
  shift
  vlab::ssh "${ip}" "sonic-db-cli CONFIG_DB $*" | tr -d '\r'
}
vrf_on() { [[ "$(cdb "$1" EXISTS "'VRF|$2'")" == "1" ]]; }
sc_json() { kubectl get switchconfig -n "${SC_NAMESPACE}" "$1" -o json 2>/dev/null; }
sc_field() { kubectl get switchconfig -n "${SC_NAMESPACE}" "$1" -o jsonpath="$2" 2>/dev/null || true; }
sc_gen() { sc_field "$1" '{.metadata.generation}'; }
sc_spec() { sc_json "$1" | jq -S '.spec'; }
sw_field() { kubectl get switch "$1" -o jsonpath="$2" 2>/dev/null || true; }
fab() { kubectl get fabric "${FABRIC}" -o jsonpath="$1" 2>/dev/null || true; }
phase() { fab '{.status.rollout.phase}/{.status.rollout.reason}'; }

# healthy SWITCH BASE: a generation after BASE is applied, and Configured,
# Running and Persisted are True for it. This is what the rollout waits for
# before it completes a batch (switchConfigHealthy).
healthy() {
  sc_json "$1" | jq -e --argjson base "$2" '
    .metadata.generation as $g
    | $g > $base and (.status.appliedGeneration // 0) == $g
      and ([.status.conditions[]? | select(.type == "Configured" or .type == "Running" or .type == "Persisted")
            | select(.status == "True" and .observedGeneration == $g)] | length) == 3' >/dev/null
}
# failed_at SWITCH BASE: a generation after BASE is rolled back.
failed_at() {
  local g
  g="$(sc_gen "$1")"
  [[ -n "${g}" ]] && ((g > $2)) && [[ "$(sc_field "$1" '{.status.failedGeneration}')" == "${g}" ]]
}
# pending SWITCH: the compiler holds a revision for SWITCH in this Fabric.
pending() {
  [[ -n "$(sw_field "$1" '{.status.pendingSwitchConfig.revision}')" &&
    "$(sw_field "$1" '{.status.pendingSwitchConfig.fabric}')" == "${FABRIC}" ]]
}
# holds SECONDS CHECK...: CHECK succeeds every 5 seconds for SECONDS.
holds() {
  local end=$((SECONDS + $1))
  shift
  while ((SECONDS < end)); do
    "$@" || return 1
    sleep 5
  done
  "$@"
}
in_list() { [[ " $1 " == *" $2 "* ]]; }
complete() { [[ "$(phase)" == "Complete/Complete" ]]; }

vrf() { # SWITCH SUFFIX VRF
  kubectl apply -f - >/dev/null <<EOF
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchVRF
metadata:
  name: ${P}-$1-$2
  labels:
    vlab.sonic.k8c.io/scenario: "090"
spec:
  switchRef:
    name: $1
  managementPolicy: Manage
  name: $3
EOF
}
mtu() { # MTU: the leaf port, managed
  kubectl patch switchinterface "${iface}" --type merge -p "{\"spec\":{\"managementPolicy\":\"Manage\",\"mtu\":$1}}" >/dev/null
}
port_row() { cdb "${leaf_ip}" HGETALL "'PORT|${port}'"; }

dump() {
  kubectl get fabric "${FABRIC}" -o yaml >&2 || true
  local s
  for s in "${leaf}" "${spine}"; do
    kubectl get switch "${s}" -o jsonpath='{.metadata.name}{" labels="}{.metadata.labels}{"\n  status: revision="}{.status.switchConfigRevision}{" pending="}{.status.pendingSwitchConfig}{"\n"}' >&2 || true
    kubectl get switchconfig -n "${SC_NAMESPACE}" "${s}" -o jsonpath='{.metadata.name}{": generation="}{.metadata.generation}{" status="}{.status}{"\n"}' >&2 || true
  done
  grep -iE 'rollout|fabric' "${VLAB_MANAGER_LOG}" 2>/dev/null | tail -n 40 >&2 || true
}

# watch_order FIRST SECOND BASE1 BASE2 WHAT: both switches apply a generation
# after their base, FIRST before SECOND. The SwitchConfig of SECOND is read
# before that of FIRST in each round: once SECOND's generation moved, FIRST
# must already have converged, as the rollout releases SECOND only then, and
# an applied generation stays applied. No batch lists two switches.
watch_order() {
  local first="$1" second="$2" base1="$3" base2="$4" what="$5"
  local deadline=$((SECONDS + 2 * VLAB_CONVERGE_TIMEOUT)) g2 batch seen=""
  while :; do
    g2="$(sc_gen "${second}")"
    if [[ -n "${g2}" && "${g2}" != "${base2}" ]] && ! healthy "${first}" "${base1}"; then
      dump
      vlab::die "${what}: ${second} got generation ${g2} before ${first} applied its generation"
    fi
    batch="$(fab '{.status.rollout.batch[*].switch}')"
    if [[ "${batch}" == *" "* ]]; then
      dump
      vlab::die "${what}: batch lists ${batch} with batchSize 1"
    fi
    if [[ -n "${batch}" ]] && ! in_list "${seen}" "${batch}"; then
      seen="${seen:+${seen} }${batch}"
      vlab::log "${what}: batch $(fab '{.status.rollout.batchNumber}') releases ${batch}"
    fi
    if healthy "${first}" "${base1}" && healthy "${second}" "${base2}"; then
      break
    fi
    if ((SECONDS >= deadline)); then
      dump
      vlab::die "${what}: not applied by both switches within $((2 * VLAB_CONVERGE_TIMEOUT))s"
    fi
    sleep 2
  done
  [[ "${seen}" != "${second}"* ]] || vlab::die "${what}: ${second} was released before ${first} (batches seen: ${seen})"
  vlab::log "${what}: ${first} applied generation $(sc_gen "${first}"), then ${second} applied generation $(sc_gen "${second}") (batches seen: ${seen:-none})"
}

# ---- cleanup ---------------------------------------------------------------

# restored SWITCH IP SPEC: SWITCH holds no revision, its SwitchConfig carries
# SPEC and has applied it, and the scenario's VRFs are not in its CONFIG_DB.
restored() {
  [[ -z "$(sw_field "$1" '{.status.pendingSwitchConfig.revision}')" ]] &&
    [[ "$(sc_spec "$1")" == "$3" ]] && healthy "$1" 0 &&
    ! vrf_on "$2" "${VRF_A}" && ! vrf_on "$2" "${VRF_B}"
}

fabric_created=0
labelled=0
iface=""
iface_policy=""
iface_mtu="null"
leaf_spec="" spine_spec=""
cleanup() {
  local rc=$?
  set +e
  if ((rc != 0)); then
    vlab::log "scenario failed; state for the log"
    dump
  fi
  # 1. A Fabric without spec.rollout releases everything: whatever is held
  # or aborted is written at once from here on.
  if ((fabric_created)); then
    kubectl patch fabric "${FABRIC}" --type merge -p '{"spec":{"rollout":null}}' >/dev/null 2>&1 ||
      vlab::log "cleanup: cannot remove spec.rollout of Fabric ${FABRIC}"
  fi
  # 2. The scenario's objects go and the leaf port is put back.
  kubectl delete switchvrf -l vlab.sonic.k8c.io/scenario=090 --ignore-not-found --wait=false >/dev/null 2>&1
  if [[ -n "${iface}" && -n "${iface_policy}" ]]; then
    kubectl patch switchinterface "${iface}" --type merge \
      -p "{\"spec\":{\"managementPolicy\":\"${iface_policy}\",\"mtu\":${iface_mtu}}}" >/dev/null 2>&1 ||
      vlab::log "cleanup: cannot restore SwitchInterface ${iface} (managementPolicy ${iface_policy}, mtu ${iface_mtu})"
  fi
  # 3. The switches leave the Fabric, and it goes.
  if ((labelled)); then
    kubectl label switch "${leaf}" "${spine}" "${FABRIC_LABEL}-" >/dev/null 2>&1 ||
      vlab::log "cleanup: cannot remove the label ${FABRIC_LABEL} from ${leaf} and ${spine}"
    kubectl label switch "${leaf}" "${CANARY_LABEL}-" >/dev/null 2>&1
  fi
  if ((fabric_created)); then
    kubectl delete fabric "${FABRIC}" --ignore-not-found --wait=false >/dev/null 2>&1
  fi
  # 4. Both switches are back on the spec they had before the scenario and
  # have applied it.
  if [[ -n "${leaf_spec}" ]]; then
    local s ip spec left=()
    for s in "${leaf}" "${spine}"; do
      if [[ "${s}" == "${leaf}" ]]; then ip="${leaf_ip}" spec="${leaf_spec}"; else ip="${spine_ip}" spec="${spine_spec}"; fi
      if ! vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${s} back on its SwitchConfig from before the scenario" restored "${s}" "${ip}" "${spec}"; then
        left+=("${s}")
        diff <(printf '%s\n' "${spec}") <(sc_spec "${s}") >&2
        vlab::log "cleanup: ${s} is not back on its previous SwitchConfig: generation $(sc_gen "${s}"), applied $(sc_field "${s}" '{.status.appliedGeneration}'), failed $(sc_field "${s}" '{.status.failedGeneration}'), pending '$(sw_field "${s}" '{.status.pendingSwitchConfig.revision}')'"
      fi
    done
    if [[ -n "${port_before:-}" && "$(port_row)" != "${port_before}" ]]; then
      vlab::log "cleanup: ${leaf} ${port} differs from before the scenario: $(port_row)"
      left+=("${leaf} ${port}")
    fi
    if ((${#left[@]} > 0)); then
      vlab::log "cleanup left: ${left[*]}. Manual step: delete the SwitchVRFs labelled vlab.sonic.k8c.io/scenario=090, set SwitchInterface ${iface:-<leaf port>} back to managementPolicy ${iface_policy:-Observe} and mtu ${iface_mtu}, remove the labels ${FABRIC_LABEL} and ${CANARY_LABEL} from ${leaf} and ${spine}, delete Fabric ${FABRIC}, and wait until 'kubectl get switchconfig -n ${SC_NAMESPACE}' shows Applied equal to Generation; remove VRF|${VRF_A} and VRF|${VRF_B} from CONFIG_DB if they stay"
      ((rc != 0)) || rc=1
    else
      vlab::log "cleanup: ${leaf} and ${spine} are back on their SwitchConfig from before the scenario"
    fi
  fi
  exit "${rc}"
}
trap cleanup EXIT

# ---- preconditions ---------------------------------------------------------

kubectl get crd fabrics.sonic.k8c.io >/dev/null 2>&1 || vlab::die "the Fabric CRD is not installed"
! kubectl get fabric "${FABRIC}" >/dev/null 2>&1 || vlab::die "Fabric ${FABRIC} exists before the scenario"
for s in "${leaf}" "${spine}"; do
  f="$(sw_field "${s}" "{.metadata.labels.sonic\.k8c\.io/fabric}")"
  [[ -z "${f}" ]] || vlab::skip "${s} is in Fabric ${f}; the scenario needs a leaf and a spine in no Fabric"
  sc_json "${s}" >/dev/null || vlab::die "${s}: no SwitchConfig in ${SC_NAMESPACE}"
  healthy "${s}" 0 || { dump; vlab::die "${s}: its SwitchConfig has not converged before the scenario"; }
done
for ip in "${leaf_ip}" "${spine_ip}"; do
  for v in "${VRF_A}" "${VRF_B}"; do
    ! vrf_on "${ip}" "${v}" || vlab::die "${ip}: VRF|${v} exists before the scenario"
  done
done
vlab::log "staged rollout on ${leaf} (${leaf_ip}, stage canary) and ${spine} (${spine_ip}, no stage)"

# The leaf port to refuse: the last front-panel port, without a lab link (as
# in 044-port-adoption).
port="$(cdb "${leaf_ip}" KEYS "'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -V | tail -1)"
[[ -n "${port}" ]] || vlab::die "${leaf}: no front-panel port"
port_mtu="$(cdb "${leaf_ip}" HGET "'PORT|${port}'" mtu)"
[[ "${port_mtu}" =~ ^[0-9]+$ ]] || vlab::die "${leaf}: ${port} has no configured MTU"
bad_mtu=$((port_mtu == 9000 ? 8900 : 9000))
iface_json="$(kubectl get switchinterfaces -o json | jq -c --arg sw "${leaf}" --arg port "${port}" \
  '[.items[] | select(.spec.switchRef.name == $sw and .spec.nativeName == $port)][0] // empty')"
[[ -n "${iface_json}" ]] || vlab::die "${leaf}: no SwitchInterface for ${port}"
port_before="$(port_row)"

# What the cleanup restores. Taken before anything changes.
leaf_spec="$(sc_spec "${leaf}")"
spine_spec="$(sc_spec "${spine}")"
[[ -n "${leaf_spec}" && "${leaf_spec}" != "null" && -n "${spine_spec}" && "${spine_spec}" != "null" ]] ||
  vlab::die "cannot read the SwitchConfig specs of ${leaf} and ${spine}"
iface_mtu="$(jq -c '.spec.mtu // null' <<<"${iface_json}")"
iface_policy="$(jq -r '.spec.managementPolicy // "Observe"' <<<"${iface_json}")"
iface="$(jq -r '.metadata.name' <<<"${iface_json}")"

# The port is adopted with its own MTU before the Fabric exists (written at
# once), so that the refusal below is the only reason the leaf rolls back.
base="$(sc_gen "${leaf}")"
mtu "${port_mtu}"
vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "the adoption of ${port} on ${leaf}" healthy "${leaf}" "${base}" ||
  { dump; vlab::die "${leaf}: ${port} with MTU ${port_mtu} was not adopted"; }
[[ "$(port_row)" == "${port_before}" ]] || vlab::die "adopting ${port} changed it: $(port_row)"

# ---- enable the rollout ----------------------------------------------------

kubectl apply -f - >/dev/null <<EOF
apiVersion: sonic.k8c.io/v1alpha1
kind: Fabric
metadata:
  name: ${FABRIC}
spec:
  rollout:
    batchSize: 1
    stages:
    - name: canary
      selector:
        matchLabels:
          ${CANARY_LABEL}: canary
    pauseOnFailure: true
    progressDeadlineSeconds: 600
    settleSeconds: ${SETTLE}
EOF
fabric_created=1
labelled=1
kubectl label switch "${leaf}" --overwrite "${CANARY_LABEL}=canary" >/dev/null
kubectl label switch "${leaf}" "${spine}" --overwrite "${FABRIC_LABEL}=${FABRIC}" >/dev/null
members_ready() {
  complete &&
    [[ -n "$(sw_field "${leaf}" '{.status.switchConfigRevision}')" && -n "$(sw_field "${spine}" '{.status.switchConfigRevision}')" ]]
}
vlab::wait_for 180 3 "Fabric ${FABRIC} Complete with both switches compiled as members" members_ready ||
  { dump; vlab::die "the rollout of ${FABRIC} did not become Complete: $(phase): $(fab '{.status.rollout.message}')"; }
vlab::log "Fabric ${FABRIC}: $(phase), batch $(fab '{.status.rollout.batchNumber}')"

# ---- 1. a change to both switches, batch by batch ---------------------------

leaf_gen="$(sc_gen "${leaf}")" spine_gen="$(sc_gen "${spine}")"
batch0="$(fab '{.status.rollout.batchNumber}')"
vrf "${leaf}" a "${VRF_A}"
vrf "${spine}" a "${VRF_A}"
watch_order "${leaf}" "${spine}" "${leaf_gen}" "${spine_gen}" "1. ${VRF_A} on both switches"
vlab::wait_for 120 3 "Fabric ${FABRIC} Complete" complete ||
  { dump; vlab::die "1. the rollout is not Complete: $(phase): $(fab '{.status.rollout.message}')"; }
batch1="$(fab '{.status.rollout.batchNumber}')"
((${batch1:-0} >= ${batch0:-0} + 2)) || vlab::die "1. two switches with batchSize 1 took $((${batch1:-0} - ${batch0:-0})) batches"
vrf_on "${leaf_ip}" "${VRF_A}" && vrf_on "${spine_ip}" "${VRF_A}" || vlab::die "1. ${VRF_A} is not in CONFIG_DB of both switches"

# ---- 2. a failure in the first batch holds the second switch ---------------

leaf_gen="$(sc_gen "${leaf}")" spine_gen="$(sc_gen "${spine}")"
leaf_saved="$(vlab::keep_saved_config "${leaf_ip}")"
spine_saved="$(vlab::keep_saved_config "${spine_ip}")"
[[ -n "${leaf_saved}" && -n "${spine_saved}" ]] || vlab::die "2. cannot read the saved configurations"
vrf "${leaf}" b "${VRF_B}"
vrf "${spine}" b "${VRF_B}"
mtu "${bad_mtu}"
paused_failed() {
  [[ "$(phase)" == "Paused/Failed" ]] && in_list "$(fab '{.status.rollout.failed[*].switch}')" "${leaf}"
}
vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "the rollout to pause on ${leaf}" paused_failed ||
  { dump; vlab::die "2. the rollout did not pause on the leaf's rollback: $(phase): $(fab '{.status.rollout.message}')"; }
failed_at "${leaf}" "${leaf_gen}" ||
  { dump; vlab::die "2. ${leaf} is listed as failed, but its current generation $(sc_gen "${leaf}") is not status.failedGeneration"; }
leaf_failed_gen="$(sc_gen "${leaf}")"
vlab::log "2. ${leaf} rolled back generation ${leaf_failed_gen}; $(phase): $(fab '{.status.rollout.message}')"
vlab::wait_for 60 3 "the revision held for ${spine}" pending "${spine}" ||
  { dump; vlab::die "2. no revision is held for ${spine}"; }
spine_held() {
  [[ "$(sc_gen "${spine}")" == "${spine_gen}" ]] && pending "${spine}" &&
    [[ "$(phase)" == "Paused/Failed" && -z "$(fab '{.status.rollout.batch[*].switch}')" ]] &&
    ! vrf_on "${spine_ip}" "${VRF_B}"
}
# Longer than settleSeconds and a few rollout steps.
holds $((SETTLE + 50)) spine_held ||
  { dump; vlab::die "2. the paused rollout did not hold ${spine}: generation $(sc_gen "${spine}") (was ${spine_gen}), $(phase), batch '$(fab '{.status.rollout.batch[*].switch}')'"; }
[[ "$(sc_field "${spine}" '{.status.appliedGeneration}')" == "${spine_gen}" ]] || vlab::die "2. ${spine} applied another generation"
! vrf_on "${leaf_ip}" "${VRF_B}" || vlab::die "2. the rolled-back generation left ${VRF_B} on ${leaf}"
[[ "$(port_row)" == "${port_before}" ]] || vlab::die "2. the refused generation changed ${port}: $(port_row)"
vlab::check_saved_config "${leaf_ip}" "${leaf_saved}" || vlab::die "2. the rolled-back generation changed the saved configuration of ${leaf}"
vlab::check_saved_config "${spine_ip}" "${spine_saved}" || vlab::die "2. the held change reached the saved configuration of ${spine}"
vlab::log "2. ${spine} kept generation ${spine_gen} with revision $(sw_field "${spine}" '{.status.pendingSwitchConfig.revision}') held"

# ---- 3. abort, then fix the leaf -------------------------------------------

kubectl patch fabric "${FABRIC}" --type merge -p "{\"spec\":{\"rollout\":{\"abort\":\"090-abort-$(date +%s)\"}}}" >/dev/null
aborted() { [[ "$(phase)" == "Aborted/Aborted" && "$(fab '{.status.rollout.aborted}')" == "true" ]]; }
vlab::wait_for 60 2 "the rollout aborted" aborted ||
  { dump; vlab::die "3. the rollout is not Aborted: $(phase)"; }
mtu "${port_mtu}"
vlab::wait_for 60 3 "the fixed revision held for ${leaf}" pending "${leaf}" ||
  { dump; vlab::die "3. the aborted rollout did not hold the leaf's fixed revision"; }
both_held() {
  aborted && [[ "$(sc_gen "${leaf}")" == "${leaf_failed_gen}" && "$(sc_gen "${spine}")" == "${spine_gen}" ]] &&
    pending "${leaf}" && pending "${spine}"
}
holds $((SETTLE + 20)) both_held ||
  { dump; vlab::die "3. the aborted rollout released a revision: ${leaf} generation $(sc_gen "${leaf}"), ${spine} generation $(sc_gen "${spine}"), $(phase)"; }
vlab::log "3. aborted: ${leaf} keeps generation ${leaf_failed_gen} and ${spine} generation ${spine_gen}, both with a held revision"

# ---- 4. resume ---------------------------------------------------------------

kubectl patch fabric "${FABRIC}" --type merge -p "{\"spec\":{\"rollout\":{\"resume\":\"090-resume-$(date +%s)\"}}}" >/dev/null
watch_order "${leaf}" "${spine}" "${leaf_failed_gen}" "${spine_gen}" "4. resumed"
vlab::wait_for 120 3 "Fabric ${FABRIC} Complete" complete ||
  { dump; vlab::die "4. the resumed rollout is not Complete: $(phase): $(fab '{.status.rollout.message}')"; }
[[ -z "$(fab '{.status.rollout.failed[*].switch}')" && "$(fab '{.status.rollout.aborted}')" != "true" ]] ||
  vlab::die "4. the rollout is Complete but still lists failures '$(fab '{.status.rollout.failed[*].switch}')' or is aborted"
vrf_on "${leaf_ip}" "${VRF_B}" && vrf_on "${spine_ip}" "${VRF_B}" || vlab::die "4. ${VRF_B} is not in CONFIG_DB of both switches"
[[ "$(port_row)" == "${port_before}" ]] || vlab::die "4. ${port} changed: $(port_row)"
vlab::log "${FABRIC}: changes went out batch by batch, a failure paused the rollout and held ${spine} on its previous SwitchConfig, abort held the fix, resume finished the rollout"
