#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Runs VLAB scenarios against a lab brought up by up.sh.
#
#   run.sh                 run every scenario in scenarios/, in name order
#   run.sh convergence     run the named scenarios only (file name without
#                          the numeric prefix and .sh, or the full file name)
#
# A scenario exits 0 on pass, 77 on skip and anything else on failure. The
# run fails if any scenario fails. Every scenario runs under a timeout of
# VLAB_SCENARIO_TIMEOUT seconds, or longer if the scenario asks for more with
# a line "# vlab-scenario-timeout: SECONDS". A summary is printed and, inside
# GitHub Actions, appended to the job summary.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/lib.sh"

: "${VLAB_SCENARIO_TIMEOUT:=1800}"

scenario_dir="${VLAB_DIR}/scenarios"

# scenario_name FILE prints the scenario's short name: 010-convergence.sh -> convergence.
scenario_name() {
  local base
  base="$(basename -- "$1" .sh)"
  printf '%s' "${base#[0-9][0-9][0-9]-}"
}

mapfile -t all < <(find "${scenario_dir}" -maxdepth 1 -name '[0-9][0-9][0-9]-*.sh' | sort)

selected=()
if (($# == 0)); then
  selected=("${all[@]}")
else
  for want in "$@"; do
    [[ "${want}" =~ ^[A-Za-z0-9._-]+$ ]] || vlab::die "invalid scenario name: ${want}"
    found=""
    for f in "${all[@]}"; do
      if [[ "$(scenario_name "${f}")" == "${want}" || "$(basename -- "${f}")" == "${want}" || "$(basename -- "${f}" .sh)" == "${want}" ]]; then
        found="${f}"
        break
      fi
    done
    [[ -n "${found}" ]] || vlab::die "unknown scenario: ${want}"
    selected+=("${found}")
  done
fi

vlab::manager_running || vlab::die "the manager is not running; bring the lab up with up.sh first"

mkdir -p "${VLAB_ARTIFACTS_DIR}/scenarios"

passed=0 failed=0 skipped=0
summary=$'| Scenario | Result | Duration |\n| --- | --- | --- |\n'

for f in "${selected[@]}"; do
  name="$(scenario_name "${f}")"
  log="${VLAB_ARTIFACTS_DIR}/scenarios/${name}.log"
  vlab::log "=== scenario ${name}"
  limit="$(sed -n 's/^# vlab-scenario-timeout: \([0-9][0-9]*\)$/\1/p' "${f}" | head -n 1)"
  ((${limit:-0} > VLAB_SCENARIO_TIMEOUT)) || limit="${VLAB_SCENARIO_TIMEOUT}"
  start=${SECONDS}
  set +e
  timeout --foreground "${limit}" bash "${f}" 2>&1 | tee "${log}"
  rc=${PIPESTATUS[0]}
  set -e
  duration=$((SECONDS - start))
  case "${rc}" in
    0) result="pass"; passed=$((passed + 1)) ;;
    "${VLAB_SKIP_CODE}") result="skip"; skipped=$((skipped + 1)) ;;
    124) result="fail (timeout)"; failed=$((failed + 1)) ;;
    *) result="fail (exit ${rc})"; failed=$((failed + 1)) ;;
  esac
  vlab::log "=== scenario ${name}: ${result} in ${duration}s"
  summary+="| ${name} | ${result} | ${duration}s |"$'\n'
done

totals="passed ${passed}, failed ${failed}, skipped ${skipped}"
printf '\n%s\n%s\n' "${summary}" "${totals}"
if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
  printf '## VLAB scenarios\n\n%s\n%s\n' "${summary}" "${totals}" >>"${GITHUB_STEP_SUMMARY}"
fi

((failed == 0))
