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
# At the end, also when the scenario fails or is timed out, the scenario's
# objects are deleted and the leaf port is put back as it was while the
# rollout still holds both switches; once the reverted revisions are held,
# the Fabric's spec.rollout is removed (a Fabric without a rollout releases
# everything at once), the switches leave the Fabric and it is deleted. A
# held revision with the second VRF is therefore never written. If the
# reverted revisions are not seen held within 60 s, spec.rollout, the labels
# and the Fabric are kept and reported instead. The cleanup
# then waits until both SwitchConfigs carry the spec they had before the
# scenario and have applied it, and checks the saved configuration of both
# switches against a copy taken before the scenario, that the Fabric is gone
# and that the labels are removed. It ignores TERM, INT, HUP and PIPE, writes
# its report to stderr and to
# ${VLAB_ARTIFACTS_DIR}/scenarios/staged-rollout-cleanup.log, and, if
# anything is left, writes one "LEFT ON ..." line per leftover and the manual
# steps, and exits with VLAB_UNCLEAN_CODE (78), so run.sh stops the run.
#
# Needs the manager with --switchconfig-staged-rollout next to what
# 040-brownfield-adoption needs (--enable-switchconfig-compiler
# --deliver-switchconfig --switchconfig-ownership --observe-only=false
# --allow-network-config, and the agents with -switchconfig-transactions and
# -switchconfig-ownership-file); skipped otherwise. Needs a leaf and a spine
# that are in no Fabric.
#
# Time budget. One switch gets WAIT_APPLY (240 s, or VLAB_CONVERGE_TIMEOUT if
# lower) to apply a generation, so a change to both takes at most 480 s. The
# waits of the body add up to about 2600 s at most (adoption 240, two saved
# configuration snapshots 120, members 180, change 1 480 + 120, snapshots
# 120, pause 240, held 60 + 70, saved-config checks 120, abort 60 + 60 + 40,
# resume 480 + 120, plus the precondition checks), those of the cleanup to
# about 420 s (reverted revisions held 60, the settle margin within it,
# restore 180, saved-config checks 120, Fabric gone 30, state dump and
# kubectl calls about 30). A pass takes far less; the limit below leaves
# room for the poll rounds that run past a deadline. A TERM from run.sh at
# the limit ends the body and runs the cleanup, which ignores further
# signals. Its worst case of about 420 s stays well within the 900 s the
# scenario asks run.sh to allow between TERM and KILL.
# vlab-scenario-timeout: 3600
# vlab-scenario-kill-after: 900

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
WAIT_APPLY=$((VLAB_CONVERGE_TIMEOUT < 240 ? VLAB_CONVERGE_TIMEOUT : 240))
CLEANUP_WAIT=180
CLEANUP_REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/staged-rollout-cleanup.log"
SAVED_COPY="/root/vlab-090-saved-before.json"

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
# vrf_on IP VRF: 0 if VRF is in CONFIG_DB, 1 if it is not, 2 if that cannot
# be told (ssh failed or an unexpected answer).
vrf_on() {
  local out
  out="$(cdb "$1" EXISTS "'VRF|$2'")" || return 2
  case "${out}" in
    1) return 0 ;;
    0) return 1 ;;
    *) return 2 ;;
  esac
}
# vrf_absent IP VRF: VRF is known not to be in CONFIG_DB.
vrf_absent() {
  local rc=0
  vrf_on "$1" "$2" || rc=$?
  ((rc == 1))
}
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
  local deadline=$((SECONDS + 2 * WAIT_APPLY)) g2 batch seen=""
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
      vlab::die "${what}: not applied by both switches within $((2 * WAIT_APPLY))s"
    fi
    sleep 2
  done
  [[ "${seen}" != "${second}"* ]] || vlab::die "${what}: ${second} was released before ${first} (batches seen: ${seen})"
  vlab::log "${what}: ${first} applied generation $(sc_gen "${first}"), then ${second} applied generation $(sc_gen "${second}") (batches seen: ${seen:-none})"
}

# ---- cleanup ---------------------------------------------------------------

# restored SWITCH IP SPEC: SWITCH holds no revision, its SwitchConfig carries
# SPEC and has applied it, and the scenario's VRFs are known not to be in its
# CONFIG_DB.
restored() {
  [[ -z "$(sw_field "$1" '{.status.pendingSwitchConfig.revision}')" ]] &&
    [[ "$(sc_spec "$1")" == "$3" ]] && healthy "$1" 0 &&
    vrf_absent "$2" "${VRF_A}" && vrf_absent "$2" "${VRF_B}"
}
both_restored() {
  restored "${leaf}" "${leaf_ip}" "${leaf_spec}" && restored "${spine}" "${spine_ip}" "${spine_spec}"
}
# reverted_held SWITCH SPEC SINCE: SWITCH carries SPEC already, or the
# compiler holds a revision for it that it compiled at or after SINCE (epoch
# seconds), from the reverted objects.
reverted_held() {
  [[ "$(sc_spec "$1")" == "$2" ]] && return 0
  local since
  since="$(sw_field "$1" '{.status.pendingSwitchConfig.since}')"
  [[ -n "${since}" ]] && (($(date -u -d "${since}" +%s 2>/dev/null || echo 0) >= $3))
}
both_reverted_held() {
  reverted_held "${leaf}" "${leaf_spec}" "$1" && reverted_held "${spine}" "${spine_spec}" "$1"
}
fabric_gone() { ! kubectl get fabric "${FABRIC}" >/dev/null 2>&1; }

# clog MESSAGE: the cleanup report, to stderr and to CLEANUP_REPORT. Neither
# write can end the cleanup: it ignores SIGPIPE.
clog() {
  printf '[vlab %s] cleanup: %s\n' "$(date -u +%H:%M:%S)" "$*" >&2 2>/dev/null
  printf '[%s] %s\n' "$(date -u +%H:%M:%S)" "$*" >>"${CLEANUP_REPORT}" 2>/dev/null
}
# creport COMMAND...: the output of COMMAND to stderr and to CLEANUP_REPORT;
# returns the status of COMMAND.
creport() {
  local out st=0
  out="$("$@" 2>&1)" || st=$?
  printf '%s\n' "${out}" >>"${CLEANUP_REPORT}" 2>/dev/null
  printf '%s\n' "${out}" >&2 2>/dev/null
  return "${st}"
}

fabric_created=0
labelled=0
iface=""
iface_policy=""
iface_mtu="null"
leaf_spec="" spine_spec=""
leaf_saved0="" spine_saved0=""
cleanup() {
  local rc=$?
  # A second TERM from run.sh, a Ctrl-C or a closed tee must not end the
  # cleanup half way.
  trap '' TERM INT HUP PIPE
  set +e
  mkdir -p "$(dirname -- "${CLEANUP_REPORT}")" 2>/dev/null
  : >"${CLEANUP_REPORT}" 2>/dev/null
  clog "scenario exit status ${rc}; this report is also in ${CLEANUP_REPORT}"
  if ((rc != 0 && rc != VLAB_SKIP_CODE)); then
    clog "scenario failed; state for the log"
    creport dump
  fi
  local left=() s ip spec pair sum
  # 1. The scenario's objects go and the leaf port is put back, while the
  # rollout still holds both switches.
  local t0
  t0="$(date -u +%s)"
  kubectl delete switchvrf -l vlab.sonic.k8c.io/scenario=090 --ignore-not-found --wait=false >/dev/null 2>&1 ||
    clog "cannot delete the SwitchVRFs labelled vlab.sonic.k8c.io/scenario=090"
  if [[ -n "${iface}" && -n "${iface_policy}" ]]; then
    kubectl patch switchinterface "${iface}" --type merge \
      -p "{\"spec\":{\"managementPolicy\":\"${iface_policy}\",\"mtu\":${iface_mtu}}}" >/dev/null 2>&1 ||
      clog "cannot restore SwitchInterface ${iface} (managementPolicy ${iface_policy}, mtu ${iface_mtu})"
  fi
  # 2. Wait until the compiler holds the reverted revisions (or the switch
  # carries its old spec already), and past settleSeconds since the last
  # object changed, so that removing spec.rollout cannot write a held
  # revision that still has the scenario's VRFs.
  # If they are not seen held, spec.rollout stays: removing it could release
  # a held revision that still has the second VRF. The rollout and the
  # Fabric are then kept and reported, and the steps that need the removal
  # are skipped.
  local released=1
  if ((fabric_created && labelled)) && [[ -n "${leaf_spec}" ]]; then
    if vlab::wait_for 60 3 "the reverted revisions held" both_reverted_held "${t0}" 2>/dev/null; then
      while (($(date -u +%s) < t0 + SETTLE + 10)); do sleep 2; done
    else
      released=0
      clog "the reverted revisions were not seen held within 60s (leaf pending since '$(sw_field "${leaf}" '{.status.pendingSwitchConfig.since}')', spine pending since '$(sw_field "${spine}" '{.status.pendingSwitchConfig.since}')'); spec.rollout, the labels and Fabric ${FABRIC} are kept"
      left+=("Fabric ${FABRIC} (held revisions not reverted; spec.rollout kept)")
    fi
  fi
  # 3. A Fabric without spec.rollout releases everything: the reverted
  # revisions are written at once. Then the switches leave the Fabric, and
  # it goes.
  if ((released)); then
    if ((fabric_created)); then
      kubectl patch fabric "${FABRIC}" --type merge -p '{"spec":{"rollout":null}}' >/dev/null 2>&1 ||
        clog "cannot remove spec.rollout of Fabric ${FABRIC}"
    fi
    if ((labelled)); then
      kubectl label switch "${leaf}" "${spine}" "${FABRIC_LABEL}-" >/dev/null 2>&1 ||
        clog "cannot remove the label ${FABRIC_LABEL} from ${leaf} and ${spine}"
      kubectl label switch "${leaf}" "${CANARY_LABEL}-" >/dev/null 2>&1 ||
        clog "cannot remove the label ${CANARY_LABEL} from ${leaf}"
    fi
    if ((fabric_created)); then
      kubectl delete fabric "${FABRIC}" --ignore-not-found --wait=false >/dev/null 2>&1 ||
        clog "cannot delete Fabric ${FABRIC}"
    fi
  fi
  # 4. Both switches are back on the spec they had before the scenario and
  # have applied it.
  if ((released)) && [[ -n "${leaf_spec}" ]]; then
    if ! vlab::wait_for "${CLEANUP_WAIT}" 5 "${leaf} and ${spine} back on their SwitchConfig from before the scenario" both_restored 2>/dev/null; then
      for s in "${leaf}" "${spine}"; do
        if [[ "${s}" == "${leaf}" ]]; then ip="${leaf_ip}" spec="${leaf_spec}"; else ip="${spine_ip}" spec="${spine_spec}"; fi
        restored "${s}" "${ip}" "${spec}" && continue
        left+=("${s} SwitchConfig")
        creport diff <(printf '%s\n' "${spec}") <(sc_spec "${s}")
        local a b
        vrf_on "${ip}" "${VRF_A}"
        a=$?
        vrf_on "${ip}" "${VRF_B}"
        b=$?
        clog "${s} is not back on its previous SwitchConfig: generation $(sc_gen "${s}"), applied $(sc_field "${s}" '{.status.appliedGeneration}'), failed $(sc_field "${s}" '{.status.failedGeneration}'), pending '$(sw_field "${s}" '{.status.pendingSwitchConfig.revision}')', ${VRF_A} $([[ ${a} == 0 ]] && echo present || { [[ ${a} == 1 ]] && echo absent || echo unknown; }), ${VRF_B} $([[ ${b} == 0 ]] && echo present || { [[ ${b} == 1 ]] && echo absent || echo unknown; })"
      done
    fi
    if [[ -n "${port_before:-}" && "$(port_row)" != "${port_before}" ]]; then
      clog "${leaf} ${port} differs from before the scenario: $(port_row)"
      left+=("${leaf} PORT|${port}")
    fi
  fi
  # 5. The saved configuration of both switches is the one from before the
  # scenario.
  for pair in "${leaf_ip}=${leaf_saved0}" "${spine_ip}=${spine_saved0}"; do
    ip="${pair%%=*}" sum="${pair#*=}"
    [[ -n "${sum}" ]] || continue
    vlab::ssh "${ip}" "sudo cp -p ${SAVED_COPY} /root/vlab-saved-before.json" >/dev/null 2>&1
    if creport vlab::check_saved_config "${ip}" "${sum}"; then
      vlab::ssh "${ip}" "sudo rm -f ${SAVED_COPY}" >/dev/null 2>&1
    else
      clog "${ip}: /etc/sonic/config_db.json differs from before the scenario (copy kept in ${SAVED_COPY} on the switch)"
      left+=("${ip} config_db.json")
    fi
  done
  # 6. The Fabric is gone and the labels are removed (unless they were kept
  # on purpose above).
  if ((released && fabric_created)) && ! vlab::wait_for 30 3 "Fabric ${FABRIC} gone" fabric_gone 2>/dev/null; then
    clog "Fabric ${FABRIC} still exists"
    left+=("Fabric ${FABRIC}")
  fi
  if ((released && labelled)); then
    for s in "${leaf}" "${spine}"; do
      if [[ -n "$(sw_field "${s}" "{.metadata.labels.sonic\.k8c\.io/fabric}")" || -n "$(sw_field "${s}" "{.metadata.labels.vlab\.sonic\.k8c\.io/090-stage}")" ]]; then
        clog "${s} still has the label ${FABRIC_LABEL} or ${CANARY_LABEL}"
        left+=("${s} labels")
      fi
    done
  fi
  if ((${#left[@]} > 0)); then
    # One line per leftover, each with "LEFT ON ": run.sh stops the run on
    # such a line, as on exit status VLAB_UNCLEAN_CODE.
    local item
    for item in "${left[@]}"; do
      clog "LEFT ON ${item}"
    done
    ((released)) || clog "manual step first: spec.rollout of Fabric ${FABRIC} was kept because the reverted revisions were not seen held. Check 'kubectl get switch ${leaf} ${spine} -o yaml' (status.pendingSwitchConfig) and the manager log until the compiler holds revisions compiled after the SwitchVRFs were deleted, before you remove spec.rollout"
    clog "manual steps: kubectl delete switchvrf -l vlab.sonic.k8c.io/scenario=090; kubectl patch switchinterface ${iface:-<leaf port>} --type merge -p '{\"spec\":{\"managementPolicy\":\"${iface_policy:-Observe}\",\"mtu\":${iface_mtu}}}'; kubectl patch fabric ${FABRIC} --type merge -p '{\"spec\":{\"rollout\":null}}'; kubectl label switch ${leaf} ${spine} ${FABRIC_LABEL}- ${CANARY_LABEL}-; kubectl delete fabric ${FABRIC}; wait until 'kubectl get switchconfig -n ${SC_NAMESPACE}' shows Applied equal to Generation; remove VRF|${VRF_A} and VRF|${VRF_B} from CONFIG_DB if they stay; compare /etc/sonic/config_db.json with ${SAVED_COPY} on a switch named above and 'sudo config save -y' once CONFIG_DB is right"
    clog "the lab is not clean; scenario exit status ${rc} becomes ${VLAB_UNCLEAN_CODE:-78}"
    rc="${VLAB_UNCLEAN_CODE:-78}"
  elif [[ -n "${leaf_spec}" ]]; then
    clog "${leaf} and ${spine} are back on their SwitchConfig and saved configuration from before the scenario; Fabric ${FABRIC} and the labels are gone"
  fi
  clog "done, exit status ${rc}"
  exit "${rc}"
}
trap cleanup EXIT

# ---- preconditions ---------------------------------------------------------

kubectl get crd fabrics.sonic.k8c.io >/dev/null 2>&1 || vlab::die "the Fabric CRD is not installed"
fabric_gone || vlab::die "Fabric ${FABRIC} exists before the scenario, probably left by an earlier run. Clean up by hand: kubectl delete switchvrf -l vlab.sonic.k8c.io/scenario=090; kubectl patch fabric ${FABRIC} --type merge -p '{\"spec\":{\"rollout\":null}}'; kubectl label switch ${leaf} ${spine} ${FABRIC_LABEL}- ${CANARY_LABEL}-; kubectl delete fabric ${FABRIC}"
for s in "${leaf}" "${spine}"; do
  f="$(sw_field "${s}" "{.metadata.labels.sonic\.k8c\.io/fabric}")"
  [[ -z "${f}" ]] || vlab::skip "${s} is in Fabric ${f}; the scenario needs a leaf and a spine in no Fabric"
  sc_json "${s}" >/dev/null || vlab::die "${s}: no SwitchConfig in ${SC_NAMESPACE}"
  healthy "${s}" 0 || { dump; vlab::die "${s}: its SwitchConfig has not converged before the scenario"; }
done
for ip in "${leaf_ip}" "${spine_ip}"; do
  for v in "${VRF_A}" "${VRF_B}"; do
    rc=0
    vrf_on "${ip}" "${v}" || rc=$?
    case "${rc}" in
      1) ;;
      0) vlab::die "${ip}: VRF|${v} exists before the scenario" ;;
      *) vlab::die "${ip}: cannot tell whether VRF|${v} exists (CONFIG_DB not readable over ssh)" ;;
    esac
  done
done
vlab::log "staged rollout on ${leaf} (${leaf_ip}, stage canary) and ${spine} (${spine_ip}, no stage)"

# The leaf port to refuse: the highest front-panel port whose SwitchInterface
# was never bound to a target (no sonic.k8c.io/network-target annotation).
# The binding covers the Switch's MAC address and management settings, and
# the switchlet scenarios set the leaf's spec.macAddress after
# 044-port-adoption bound its port, so that port is refused with
# TargetChanged from then on, whatever its MTU.
ifaces_json="$(kubectl get switchinterfaces -o json)"
port="" iface_json=""
while read -r p; do
  [[ -n "${p}" ]] || continue
  j="$(jq -c --arg sw "${leaf}" --arg port "${p}" \
    '[.items[] | select(.spec.switchRef.name == $sw and .spec.nativeName == $port)][0] // empty' <<<"${ifaces_json}")"
  [[ -n "${j}" ]] || continue
  [[ -z "$(jq -r '.metadata.annotations["sonic.k8c.io/network-target"] // empty' <<<"${j}")" ]] || continue
  port="${p}" iface_json="${j}"
  break
done < <(cdb "${leaf_ip}" KEYS "'PORT|Ethernet*'" | sed 's/^PORT|//' | sort -rV)
[[ -n "${port}" ]] ||
  vlab::die "${leaf}: no front-panel port with a SwitchInterface that is not bound yet (annotation sonic.k8c.io/network-target)"
port_mtu="$(cdb "${leaf_ip}" HGET "'PORT|${port}'" mtu)"
[[ "${port_mtu}" =~ ^[0-9]+$ ]] || vlab::die "${leaf}: ${port} has no configured MTU"
bad_mtu=$((port_mtu == 9000 ? 8900 : 9000))
port_before="$(port_row)"

# What the cleanup restores. Taken before anything changes.
leaf_spec="$(sc_spec "${leaf}")"
spine_spec="$(sc_spec "${spine}")"
[[ -n "${leaf_spec}" && "${leaf_spec}" != "null" && -n "${spine_spec}" && "${spine_spec}" != "null" ]] ||
  vlab::die "cannot read the SwitchConfig specs of ${leaf} and ${spine}"
iface_mtu="$(jq -c '.spec.mtu // null' <<<"${iface_json}")"
iface_policy="$(jq -r '.spec.managementPolicy // "Observe"' <<<"${iface_json}")"
iface="$(jq -r '.metadata.name' <<<"${iface_json}")"

# The saved configuration of both switches before anything changes: the
# cleanup compares with it. A difference left by an earlier scenario is saved
# first (as in 042).
for ip in "${leaf_ip}" "${spine_ip}"; do
  vlab::sync_saved_config "${ip}"
done
leaf_saved0="$(vlab::saved_config_sum "${leaf_ip}" "${SAVED_COPY}" | tr -d '\r')"
spine_saved0="$(vlab::saved_config_sum "${spine_ip}" "${SAVED_COPY}" | tr -d '\r')"
[[ -n "${leaf_saved0}" && -n "${spine_saved0}" ]] || vlab::die "cannot read the saved configurations of ${leaf} and ${spine}"

# The port is adopted with its own MTU before the Fabric exists (written at
# once), so that the refusal below is the only reason the leaf rolls back.
base="$(sc_gen "${leaf}")"
mtu "${port_mtu}"
vlab::wait_for "${WAIT_APPLY}" 5 "the adoption of ${port} on ${leaf}" healthy "${leaf}" "${base}" ||
  { dump; vlab::die "${leaf}: ${port} with MTU ${port_mtu} was not adopted"; }
[[ "$(port_row)" == "${port_before}" ]] || vlab::die "adopting ${port} changed it: $(port_row)"

# ---- enable the rollout ----------------------------------------------------

# Set before the apply: the precondition proved the Fabric absent, and the
# cleanup deletes it with --ignore-not-found, so a signal during the apply
# cannot leave it behind unnamed.
fabric_created=1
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
vlab::wait_for "${WAIT_APPLY}" 5 "the rollout to pause on ${leaf}" paused_failed ||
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
    vrf_absent "${spine_ip}" "${VRF_B}"
}
# Longer than settleSeconds and a few rollout steps.
holds $((SETTLE + 50)) spine_held ||
  { dump; vlab::die "2. the paused rollout did not hold ${spine}: generation $(sc_gen "${spine}") (was ${spine_gen}), $(phase), batch '$(fab '{.status.rollout.batch[*].switch}')'"; }
[[ "$(sc_field "${spine}" '{.status.appliedGeneration}')" == "${spine_gen}" ]] || vlab::die "2. ${spine} applied another generation"
vrf_absent "${leaf_ip}" "${VRF_B}" || vlab::die "2. the rolled-back generation left ${VRF_B} on ${leaf}, or its CONFIG_DB cannot be read"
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
