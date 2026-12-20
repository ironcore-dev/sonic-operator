#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: kubectl sonic.
#
# kubectl sonic status lists every lab switch with its state, delivery and
# the generation of its SwitchConfig that the switch applied, exactly as the
# objects say, and the per-switch view shows the SwitchConfig's conditions.
#
# kubectl sonic diff runs on the switch through its SwitchCommand, which only
# a switchlet with --switchlet-commands serves. The lab's switches are
# delivered by push until 050-enrollment brings a switchlet into the lab, so
# this scenario checks that diff writes nothing but the SwitchCommand,
# reports that the switch did not answer, and removes its request again when
# it gives up, so that a switchlet started later does not run it.
# Diff against a real switchlet is covered by the envtest
# TestSwitchCommandThroughKubeAPIServer in internal/agent/agent_server.
#
# Needs the manager with --enable-switchconfig-compiler and
# --deliver-switchconfig; skipped otherwise.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

vlab::require go

if [[ " ${VLAB_MANAGER_ARGS} " != *" --enable-switchconfig-compiler "* || " ${VLAB_MANAGER_ARGS} " != *" --deliver-switchconfig "* ]]; then
  vlab::skip "needs VLAB_MANAGER_ARGS with --enable-switchconfig-compiler --deliver-switchconfig"
fi

plugin="${VLAB_WORK_DIR}/kubectl-sonic"
vlab::log "building kubectl-sonic"
(cd "${REPO_ROOT}" && go build -o "${plugin}" ./cmd/kubectl-sonic)

sonic() {
  "${plugin}" --kubeconfig "${VLAB_KUBECONFIG}" --context "${VLAB_KUBE_CONTEXT}" "$@"
}

mapfile -t switches < <(vlab::switch_services)
((${#switches[@]} > 0)) || vlab::die "no lab switches found"

sc_field() {
  kubectl get switchconfig -n sonic-switches "$1" -o jsonpath="$2" 2>/dev/null
}

# converged SWITCH succeeds once the switch applied its current SwitchConfig.
converged() {
  local gen applied
  gen="$(sc_field "$1" '{.metadata.generation}')"
  applied="$(sc_field "$1" '{.status.appliedGeneration}')"
  [[ -n "${gen}" && "${gen}" == "${applied}" ]]
}

for sw in "${switches[@]}"; do
  vlab::wait_for "${VLAB_CONVERGE_TIMEOUT}" 5 "${sw} to apply its SwitchConfig" converged "${sw}" ||
    vlab::die "${sw} did not apply its SwitchConfig"
done

fail=0
out="$(sonic status)"
vlab::log "kubectl sonic status:"$'\n'"${out}"
header="$(head -n1 <<<"${out}")"
[[ "${header}" == SWITCH*STATE*DELIVERY*CONNECTED*CONFIG*APPLIED*FAILED*CONFIGURED*COMMAND ]] ||
  vlab::die "unexpected header: ${header}"
# fleet_column NAME ROW prints the value of column NAME of a row of the fleet
# table, cut at the column positions of the header: a value may contain
# spaces (CONNECTED and CONFIGURED read like "False (LeaseExpired)"), so
# the row is not split on white space.
fleet_column() {
  awk -v hdr="${header}" -v name="$1" -v row="$2" 'BEGIN {
    n = split("SWITCH STATE DELIVERY CONNECTED CONFIG APPLIED FAILED CONFIGURED COMMAND", cols, " ")
    # The first match of each name, in order: CONFIG is found before
    # CONFIGURED.
    from = 1
    for (i = 1; i <= n; i++) {
      start[i] = index(substr(hdr, from), cols[i]) + from - 1
      from = start[i] + length(cols[i])
    }
    for (i = 1; i <= n; i++) {
      if (cols[i] != name) continue
      v = (i < n) ? substr(row, start[i], start[i + 1] - start[i]) : substr(row, start[i])
      gsub(/^ +| +$/, "", v)
      print v
    }
  }'
}
for sw in "${switches[@]}"; do
  row="$(awk -v sw="${sw}" '$1 == sw' <<<"${out}")"
  if [[ -z "${row}" ]]; then
    vlab::log "${sw}: no row in kubectl sonic status"
    fail=1
    continue
  fi
  state="$(fleet_column STATE "${row}")"
  delivery="$(fleet_column DELIVERY "${row}")"
  config="$(fleet_column CONFIG "${row}")"
  applied="$(fleet_column APPLIED "${row}")"
  want_state="$(kubectl get switch "${sw}" -o jsonpath='{.status.state}')"
  want_config="$(sc_field "${sw}" '{.metadata.generation}')"
  want_applied="$(sc_field "${sw}" '{.status.appliedGeneration}')"
  if [[ "${state}" != "${want_state}" || "${delivery}" != "Push" || "${config}" != "${want_config}" || "${applied}" != "${want_applied}" ]]; then
    vlab::log "${sw}: row '${row}' does not match state ${want_state}, delivery Push, config ${want_config}, applied ${want_applied}"
    fail=1
  fi
  detail="$(sonic status "${sw}")"
  if ! grep -q "^SwitchConfig generation:[[:space:]]*${want_config}$" <<<"${detail}" ||
    ! grep -Eq "^  Configured[[:space:]]+True[[:space:]]" <<<"${detail}"; then
    vlab::log "${sw}: kubectl sonic status ${sw}:"$'\n'"${detail}"
    fail=1
  fi
done

# diff on a push-delivered switch: only its SwitchCommand is written, and
# nobody answers.
sw="${switches[0]}"
if [[ "$(kubectl get switch "${sw}" -o jsonpath='{.spec.configDelivery}')" != "Switchlet" ]]; then
  had_command=0
  kubectl get switchcommand -n sonic-switches "${sw}" >/dev/null 2>&1 && had_command=1
  if diff_out="$(sonic diff "${sw}" --timeout 5s --wait 15s 2>&1)"; then
    vlab::log "diff of the push-delivered ${sw} succeeded unexpectedly:"$'\n'"${diff_out}"
    fail=1
  elif ! grep -q "did not report the request in time" <<<"${diff_out}"; then
    vlab::log "diff of the push-delivered ${sw} failed differently:"$'\n'"${diff_out}"
    fail=1
  elif ! grep -q "was removed before the switch reported starting it" <<<"${diff_out}"; then
    vlab::log "diff of the push-delivered ${sw} did not remove its request:"$'\n'"${diff_out}"
    fail=1
  fi
  left="$(kubectl get switchcommand -n sonic-switches "${sw}" -o jsonpath='{.spec.request.id}')"
  if [[ -n "${left}" ]]; then
    vlab::log "the SwitchCommand of ${sw} still holds request ${left} after diff gave up"
    fail=1
  fi
  owner="$(kubectl get switchcommand -n sonic-switches "${sw}" -o jsonpath='{.metadata.ownerReferences[0].uid}')"
  if [[ "${owner}" != "$(kubectl get switch "${sw}" -o jsonpath='{.metadata.uid}')" ]]; then
    vlab::log "the SwitchCommand of ${sw} is not owned by its Switch: ${owner}"
    fail=1
  fi
  sonic cancel "${sw}" >/dev/null
  if ((had_command == 0)); then
    kubectl delete switchcommand -n sonic-switches "${sw}" --wait=false >/dev/null
  fi
else
  vlab::log "${sw} is delivered by a switchlet; the diff check of a push switch does not apply"
fi

((fail == 0)) || vlab::die "kubectl sonic does not match the lab"
vlab::log "kubectl sonic status matches every lab switch"
