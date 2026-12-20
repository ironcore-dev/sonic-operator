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
# seconds later if it still runs, or after the scenario's own line
# "# vlab-scenario-kill-after: SECONDS". After a kill the lab's state is
# unknown: the remaining scenarios are not started and count as failed, and
# the killed scenario's cleanup report (scenarios/NAME-cleanup.log in the
# artifacts), if it writes one, is printed. The same holds for a scenario
# that left the lab unclean: it exits VLAB_UNCLEAN_CODE (78), or its cleanup
# report has a line containing "LEFT ON ". On Ctrl-C the running scenario
# runs its cleanup and no further scenario starts.
#
# With VLAB_RUN_DEADLINE (seconds since the epoch) a scenario starts only if
# its timeout and kill grace both fit before the deadline; otherwise it is not
# started and counts as failed. A timeout is never shortened. Whatever
# happens, a summary is printed and, inside GitHub Actions, appended to the
# job summary.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/lib.sh"

: "${VLAB_SCENARIO_TIMEOUT:=1800}"
: "${VLAB_SCENARIO_KILL_AFTER:=600}"
: "${VLAB_RUN_DEADLINE:=}"
# Positive whole seconds only, without a leading zero: timeout -k 0 never
# kills, and bash reads 0900 as an invalid octal number. Arithmetic below
# uses 10# all the same.
for v in VLAB_SCENARIO_TIMEOUT VLAB_SCENARIO_KILL_AFTER; do
  [[ "${!v}" =~ ^[1-9][0-9]*$ ]] || vlab::die "${v} must be a positive number of seconds: ${!v}"
done
[[ -z "${VLAB_RUN_DEADLINE}" || "${VLAB_RUN_DEADLINE}" =~ ^[1-9][0-9]*$ ]] ||
  vlab::die "VLAB_RUN_DEADLINE must be seconds since the epoch: ${VLAB_RUN_DEADLINE}"

# Ctrl-C: the scenario that runs gets SIGINT too and runs its cleanup; run.sh
# starts no further scenario and prints the summary.
interrupted=""
trap 'interrupted=1' INT

scenario_dir="${VLAB_DIR}/scenarios"

# kill_leftovers RUN_ID kills the processes that still carry
# VLAB_SCENARIO_RUN_ID=RUN_ID in their environment: what a scenario started
# and left running once it ended, such as the ssh or kubectl in the
# foreground of a killed one. No scenario leaves a local process for a later
# one.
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

# header FILE NAME prints the value of the scenario's line "# NAME: SECONDS",
# a positive number without a leading zero; a line with another value is
# ignored.
header() {
  sed -n "s/^# $2: \([1-9][0-9]*\)\$/\1/p" "$1" | head -n 1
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
# Why the remaining scenarios are not started, once one was killed (the
# lab's state is unknown), left the lab unclean, or the run was interrupted.
stop=""

for f in "${selected[@]}"; do
  name="$(scenario_name "${f}")"
  log="${VLAB_ARTIFACTS_DIR}/scenarios/${name}.log"
  report="${VLAB_ARTIFACTS_DIR}/scenarios/${name}-cleanup.log"
  if [[ -z "${stop}" && -n "${interrupted}" ]]; then
    stop="interrupted"
  fi
  if [[ -n "${stop}" ]]; then
    result="fail (not started: ${stop})"
    vlab::log "=== scenario ${name}: ${result}"
    echo "${result}" >"${log}"
    failed=$((failed + 1))
    summary+="| ${name} | ${result} | 0s |"$'\n'
    continue
  fi
  limit="$(header "${f}" vlab-scenario-timeout)"
  ((10#${limit:-0} > 10#${VLAB_SCENARIO_TIMEOUT})) || limit="${VLAB_SCENARIO_TIMEOUT}"
  grace="$(header "${f}" vlab-scenario-kill-after)"
  grace="${grace:-${VLAB_SCENARIO_KILL_AFTER}}"
  limit=$((10#${limit})) grace=$((10#${grace}))
  if [[ -n "${VLAB_RUN_DEADLINE}" ]]; then
    left=$((10#${VLAB_RUN_DEADLINE} - $(date +%s)))
    if ((limit + grace > left)); then
      result="fail (not started: deadline)"
      vlab::log "=== scenario ${name}: ${result}; it may take ${limit}s plus ${grace}s to be killed, ${left}s are left before VLAB_RUN_DEADLINE"
      echo "${result}" >"${log}"
      failed=$((failed + 1))
      summary+="| ${name} | ${result} | 0s |"$'\n'
      continue
    fi
  fi
  vlab::log "=== scenario ${name} (timeout ${limit}s, killed ${grace}s later)"
  rm -f "${report}"
  start=${SECONDS}
  set +e
  # --foreground: the scenario's ssh and kubectl may need the terminal of an
  # interactive run. timeout then signals only bash, not its children; bash
  # runs the TERM trap once the foreground child returns, and -k kills bash if
  # the cleanup does not finish. What the scenario leaves running is found by
  # the run id in its environment and killed. tee is started here, outside a
  # pipeline with the scenario, so that such a leftover, which holds tee's
  # input open, cannot keep run.sh waiting; run.sh closes its end and waits
  # for tee once the leftovers are gone, so the log is complete before the
  # next scenario. tee -i ignores SIGINT: on Ctrl-C the scenario runs its
  # cleanup, which would die of SIGPIPE at its first write if tee had ended.
  run_id="${name}-$$-$(date +%s%N)"
  exec {out}> >(tee -i "${log}")
  tee_pid=$!
  VLAB_SCENARIO_RUN_ID="${run_id}" timeout --foreground -k "${grace}" "${limit}" bash "${f}" >&"${out}" 2>&1
  rc=$?
  kill_leftovers "${run_id}"
  exec {out}>&-
  wait "${tee_pid}"
  set -e
  duration=$((SECONDS - start))
  case "${rc}" in
    0) result="pass"; passed=$((passed + 1)) ;;
    "${VLAB_SKIP_CODE}") result="skip"; skipped=$((skipped + 1)) ;;
    124) result="fail (timeout)"; failed=$((failed + 1)) ;;
    137)
      # Killed, by timeout after the grace or from outside: its cleanup did
      # not finish.
      stop="${name} was killed, lab state unknown"
      if ((duration >= limit)); then
        result="fail (timeout, killed ${grace}s after SIGTERM)"
      else
        result="fail (killed)"
      fi
      failed=$((failed + 1))
      if [[ -s "${report}" ]]; then
        vlab::log "=== scenario ${name} was killed during its cleanup; its cleanup report (${report}):"
        sed 's/^/    /' "${report}" >&2
      else
        vlab::log "=== scenario ${name} was killed and wrote no cleanup report; see \"Manual cleanup after a killed scenario\" in test/vlab/README.md"
      fi
      ;;
    "${VLAB_UNCLEAN_CODE}") result="fail (left the lab unclean)"; failed=$((failed + 1)) ;;
    *) result="fail (exit ${rc})"; failed=$((failed + 1)) ;;
  esac
  # A scenario that says it left the lab unclean, by its exit code or by a
  # LEFT ON line in its cleanup report: the next scenarios would run against
  # what it left. A killed one is reported above.
  if ((rc != 137)) && { ((rc == VLAB_UNCLEAN_CODE)) || grep -qsF 'LEFT ON ' "${report}"; }; then
    stop="${name} left the lab unclean"
    [[ "${result}" == pass ]] && { result="fail (left the lab unclean)"; passed=$((passed - 1)); failed=$((failed + 1)); }
    if [[ -s "${report}" ]]; then
      vlab::log "=== scenario ${name} left the lab unclean; its cleanup report (${report}):"
      sed 's/^/    /' "${report}" >&2
    else
      vlab::log "=== scenario ${name} left the lab unclean and wrote no cleanup report; see its log and \"Manual cleanup after a killed scenario\" in test/vlab/README.md"
    fi
  fi
  vlab::log "=== scenario ${name}: ${result} in ${duration}s"
  summary+="| ${name} | ${result} | ${duration}s |"$'\n'
done

totals="passed ${passed}, failed ${failed}, skipped ${skipped}"
printf '\n%s\n%s\n' "${summary}" "${totals}"
if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
  printf '## VLAB scenarios\n\n%s\n%s\n' "${summary}" "${totals}" >>"${GITHUB_STEP_SUMMARY}"
fi

((failed == 0))
