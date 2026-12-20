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
# a line "# vlab-scenario-timeout: SECONDS". The timeout ends a scenario with
# SIGTERM, so that it runs its cleanup, and kills it VLAB_SCENARIO_KILL_AFTER
# seconds later if it still runs. With VLAB_RUN_DEADLINE (seconds since the
# epoch) no scenario runs past it: a timeout is shortened to end the scenario,
# kill included, by the deadline, and a scenario that would get less than
# VLAB_SCENARIO_MIN_TIME seconds is not started and counts as failed. A summary
# is printed and, inside GitHub Actions, appended to the job summary.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/lib.sh"

: "${VLAB_SCENARIO_TIMEOUT:=1800}"
: "${VLAB_SCENARIO_KILL_AFTER:=600}"
: "${VLAB_SCENARIO_MIN_TIME:=300}"
: "${VLAB_RUN_DEADLINE:=}"
[[ -z "${VLAB_RUN_DEADLINE}" || "${VLAB_RUN_DEADLINE}" =~ ^[0-9]+$ ]] ||
  vlab::die "VLAB_RUN_DEADLINE must be seconds since the epoch: ${VLAB_RUN_DEADLINE}"

scenario_dir="${VLAB_DIR}/scenarios"

# kill_leftovers RUN_ID kills the processes that still carry
# VLAB_SCENARIO_RUN_ID=RUN_ID in their environment: what a killed scenario
# started and left running, such as an ssh or kubectl in its foreground.
kill_leftovers() {
  local p pids=()
  for p in /proc/[0-9]*; do
    if grep -qzx -- "VLAB_SCENARIO_RUN_ID=$1" "${p}/environ" 2>/dev/null; then
      pids+=("${p#/proc/}")
    fi
  done
  if ((${#pids[@]} > 0)); then
    vlab::log "killing what the scenario left running: $(ps -o pid=,args= -p "$(
      IFS=,
      echo "${pids[*]}"
    )" 2>/dev/null | paste -sd';')"
    kill -KILL "${pids[@]}" 2>/dev/null || true
  fi
}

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
  if [[ -n "${VLAB_RUN_DEADLINE}" ]]; then
    left=$((VLAB_RUN_DEADLINE - $(date +%s) - VLAB_SCENARIO_KILL_AFTER))
    if ((left < VLAB_SCENARIO_MIN_TIME)); then
      vlab::log "=== scenario ${name}: not started, ${left}s left before VLAB_RUN_DEADLINE and the kill grace"
      echo "not started: VLAB_RUN_DEADLINE" >"${log}"
      failed=$((failed + 1))
      summary+="| ${name} | fail (not started: run deadline) | 0s |"$'\n'
      continue
    fi
    if ((left < limit)); then
      vlab::log "=== scenario ${name}: timeout ${left}s instead of ${limit}s (VLAB_RUN_DEADLINE)"
      limit="${left}"
    fi
  fi
  start=${SECONDS}
  set +e
  # --foreground: the scenario's ssh and kubectl may need the terminal of an
  # interactive run. timeout then signals only bash, not its children; bash
  # runs the TERM trap once the foreground child returns, and -k kills bash if
  # the cleanup does not finish. What the killed bash leaves running is found
  # by the run id in its environment and killed too. tee runs outside the
  # pipeline, so that such a leftover, which holds tee's input open, cannot
  # keep run.sh waiting. tee -i ignores SIGINT: on Ctrl-C the scenario runs
  # its cleanup, which would die of SIGPIPE at its first write if tee had
  # ended.
  run_id="${name}-$$-$(date +%s%N)"
  VLAB_SCENARIO_RUN_ID="${run_id}" timeout --foreground -k "${VLAB_SCENARIO_KILL_AFTER}" "${limit}" bash "${f}" > >(tee -i "${log}") 2>&1
  rc=$?
  tee_pid=$!
  if ((rc == 137)); then
    kill_leftovers "${run_id}"
  fi
  wait "${tee_pid}"
  set -e
  duration=$((SECONDS - start))
  case "${rc}" in
    0) result="pass"; passed=$((passed + 1)) ;;
    "${VLAB_SKIP_CODE}") result="skip"; skipped=$((skipped + 1)) ;;
    124) result="fail (timeout)"; failed=$((failed + 1)) ;;
    137)
      if ((duration >= limit)); then
        result="fail (timeout, killed ${VLAB_SCENARIO_KILL_AFTER}s after SIGTERM)"
      else
        result="fail (exit 137)"
      fi
      failed=$((failed + 1))
      ;;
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
