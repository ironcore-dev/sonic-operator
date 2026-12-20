#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Tests of the VLAB harness itself, without a lab: run.sh against stub
# scenarios, and the switch-side scripts of 085 (the restore and the IPv6
# replay) against stub docker, systemctl, config and ip commands in a
# temporary directory. Needs bash, python3 and timeout(1); runs in about a
# minute.
#
#   test/vlab/selftest.sh

# The stub scenarios are written in single quotes on purpose: they expand
# when they run.
# shellcheck disable=SC2016

set -euo pipefail

VLAB_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
S085="${VLAB_DIR}/scenarios/085-frr-migration.sh"
T="$(mktemp -d)"
trap 'rm -rf -- "${T:?}"' EXIT

fails=0
ok() { printf 'ok   %s\n' "$1"; }
fail() {
  printf 'FAIL %s\n' "$1"
  fails=$((fails + 1))
}
# expect NAME COMMAND...: COMMAND must succeed.
expect() {
  local name="$1"
  shift
  if "$@"; then ok "${name}"; else fail "${name}"; fi
}

# ---- run.sh ----------------------------------------------------------------

# lab DIR: a copy of run.sh and lib.sh with the manager check stubbed, and
# an empty scenario directory.
lab() {
  mkdir -p "$1/vlab/scenarios"
  cp "${VLAB_DIR}/run.sh" "${VLAB_DIR}/lib.sh" "$1/vlab/"
  echo 'vlab::manager_running() { true; }' >>"$1/vlab/lib.sh"
}
# scenario DIR FILE HEADER BODY
scenario() {
  printf '#!/usr/bin/env bash\n%s\nsource "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"\n%s\n' "$3" "$4" >"$1/vlab/scenarios/$2.sh"
}
# runsh DIR [VAR=VALUE...]: runs run.sh, its output in DIR/out.
runsh() {
  local d="$1"
  shift
  (cd "${d}" && env VLAB_WORK_DIR="${d}/work" "$@" bash vlab/run.sh >"${d}/out" 2>&1)
}
row() { grep -qF -- "| $2 | $3 |" "$1/out"; }

d="${T}/kill"
lab "${d}"
scenario "${d}" 010-passes '' 'for i in $(seq 200); do echo "line $i"; done; sleep 777 &'
scenario "${d}" 020-killed '# vlab-scenario-kill-after: 2' 'REPORT="${VLAB_ARTIFACTS_DIR}/scenarios/killed-cleanup.log"
trap '"'"'echo "step 1: done" >>"$REPORT"; echo "step 2: started" >>"$REPORT"; while :; do sleep 1; done'"'"' EXIT
sleep 1000 & wait $!'
scenario "${d}" 030-after '' 'echo should not run'
runsh "${d}" VLAB_SCENARIO_TIMEOUT=2 || true
expect "run.sh: a passing scenario passes" row "${d}" passes pass
expect "run.sh: its log is complete" test "$(grep -c '^line' "${d}/work/artifacts/scenarios/passes.log")" = 200
expect "run.sh: what it left running is killed" grep -q 'killing what the scenario left running: .*sleep 777' "${d}/out"
expect "run.sh: a scenario is killed after its kill-after header" row "${d}" killed 'fail (timeout, killed 2s after SIGTERM)'
expect "run.sh: the killed scenario's cleanup report is printed" grep -q '^    step 2: started' "${d}/out"
expect "run.sh: no scenario starts after a kill" row "${d}" after 'fail (not started: killed was killed, lab state unknown)'
expect "run.sh: the summary is printed" grep -q '^passed 1, failed 2, skipped 0' "${d}/out"

for how in exit78 left-on-exit1 left-on-exit0; do
  d="${T}/${how}"
  lab "${d}"
  case "${how}" in
  exit78) body='exit 78' ;;
  left-on-exit1) body='echo "[t] LEFT ON spine: x" >"${VLAB_ARTIFACTS_DIR}/scenarios/unclean-cleanup.log"; exit 1' ;;
  left-on-exit0) body='echo "LEFT ON spine: x" >"${VLAB_ARTIFACTS_DIR}/scenarios/unclean-cleanup.log"' ;;
  esac
  scenario "${d}" 010-unclean '' "${body}"
  scenario "${d}" 020-after '' 'echo should not run'
  runsh "${d}" || true
  expect "run.sh: ${how} stops the run" row "${d}" after 'fail (not started: unclean left the lab unclean)'
  [[ "${how}" == left-on-exit1 ]] || expect "run.sh: ${how} is reported unclean" row "${d}" unclean 'fail (left the lab unclean)'
done

d="${T}/deadline"
lab "${d}"
scenario "${d}" 010-long '# vlab-scenario-timeout: 40
# vlab-scenario-kill-after: 20' 'echo should not run'
scenario "${d}" 020-short '' 'echo ok'
runsh "${d}" VLAB_SCENARIO_TIMEOUT=5 VLAB_SCENARIO_KILL_AFTER=5 VLAB_RUN_DEADLINE=$(($(date +%s) + 30)) || true
expect "run.sh: a scenario whose timeout and grace do not fit is not started" row "${d}" long 'fail (not started: deadline)'
expect "run.sh: a shorter one that fits runs" row "${d}" short pass

d="${T}/values"
lab "${d}"
scenario "${d}" 010-zero '# vlab-scenario-kill-after: 0
# vlab-scenario-timeout: 0900' 'echo ok'
runsh "${d}" VLAB_SCENARIO_TIMEOUT=5 || true
expect "run.sh: header values 0 and 0900 are ignored" grep -q 'scenario zero (timeout 5s, killed 600s later)' "${d}/out"
for v in VLAB_SCENARIO_KILL_AFTER=0 VLAB_SCENARIO_TIMEOUT=0900 VLAB_RUN_DEADLINE=0123; do
  if runsh "${d}" "${v}"; then fail "run.sh: ${v} is refused"; else expect "run.sh: ${v} is refused" grep -q ERROR "${d}/out"; fi
done

# ---- 085: the restore ------------------------------------------------------

# The scripts 085 runs on the switch, cut from the scenario.
awk '/^restore_config\(\) \{/{f=1} f&&/<<.EOF.$/{p=1;next} p&&/^EOF$/{exit} p' "${S085}" >"${T}/restore.sh"
awk "/^STATE_PY='\$/{p=1;next} p&&/^'\$/{exit} p" "${S085}" >"${T}/state.py"
awk '/^ipv6_replay\(\) \{/{f=1} f&&/<<.EOS.$/{p=1;next} p&&/^EOS$/{exit} p' "${S085}" >"${T}/replay.sh"
for f in restore.sh state.py replay.sh; do
  expect "085: found its ${f}" test -s "${T}/${f}"
done

mkdir -p "${T}/bin"
cat >"${T}/bin/docker" <<'EOF'
#!/bin/bash
echo "docker $*" >>"$SIM/calls"
case "$1" in
stop) exit "${DOCKER_STOP_RC:-0}" ;;
inspect) echo "${AGENT_RUNNING:-false}" ;;
esac
EOF
cat >"${T}/bin/systemctl" <<'EOF'
#!/bin/bash
echo "systemctl $*" >>"$SIM/calls"
case "$*" in
"is-active --quiet "*) exit 0 ;;
"is-active "*) echo "${SERVICE_STATE:-inactive}"; exit 3 ;;
"start "*) exit "${TIMER_START_RC:-0}" ;;
esac
EOF
cat >"${T}/bin/config" <<'EOF'
#!/bin/bash
echo "config $*" >>"$SIM/calls"
exit "${RELOAD_RC:-0}"
EOF
printf '#!/bin/bash\ntrue\n' >"${T}/bin/sync"
chmod +x "${T}/bin/"*

# restore NAME [VAR=VALUE...]: a switch with the state 085 leaves, the
# changes VAR=VALUE asks for, and the restore; prints its exit code.
restore() {
  local name="$1"
  shift
  local SIM="${T}/r-${name}"
  mkdir -p "${SIM}/journal/frr-migration" "${SIM}/jbackup" "${SIM}/etc" "${SIM}/txn" "${SIM}/host"
  local vlan='"VLAN|Vlan10":{"kind":"VLAN","owner_id":"a"}'
  echo "{\"checksum\":\"b\",\"version\":1,\"records\":{${vlan}}}" >"${SIM}/jbackup/network.json"
  echo "{\"checksum\":\"b\",\"version\":1,\"records\":{${vlan}}}" >"${SIM}/journal/network.json"
  echo '{"version":1,"checksum":"x","applied":{"uid":"u","number":5}}' >"${SIM}/txn/journal.json"
  echo '{"version":1,"switchConfigUID":"u","generation":5,"claims":["VLAN/a"]}' >"${SIM}/txn/ownership.json"
  echo '{"management":{}}' >"${SIM}/host/host.json"
  touch "${SIM}/host/lock"
  local before
  before="$(python3 -c "$(cat "${T}/state.py")" "${SIM}/txn" "${SIM}/txn/ownership.json" "${SIM}/host" "${SIM}/journal")"
  # What 085 changes itself.
  echo "{\"checksum\":\"n\",\"version\":1,\"records\":{${vlan},\"FRRMigration|unified\":{\"kind\":\"FRRMigration\",\"owner_id\":\"u\"}}}" >"${SIM}/journal/network.json"
  echo launch >"${SIM}/journal/frr-migration/launch.json"
  echo '{"version":1,"checksum":"y","applied":{"uid":"u","number":9}}' >"${SIM}/txn/journal.json"
  echo '{"uptime":99}' >"${SIM}/txn/watchdog.json"
  echo '{"version":1,"switchConfigUID":"u","generation":9,"claims":["FRRMigration/u","VLAN/a"]}' >"${SIM}/txn/ownership.json"
  echo 1 >"${SIM}/host/lock"
  echo before >"${SIM}/backup.json"
  echo during >"${SIM}/etc/config_db.json"
  local v
  for v in "$@"; do
    case "${v}" in
    CHANGE_CLAIM=1) sed -i 's#"VLAN/a"#"VLAN/a","VRF/x"#' "${SIM}/txn/ownership.json" ;;
    CHANGE_RECORD=1) sed -i 's/"owner_id":"a"/"owner_id":"b"/' "${SIM}/journal/network.json" ;;
    HOST_PENDING=1) echo '{"management":{},"pending":{"id":"h"}}' >"${SIM}/host/host.json" ;;
    IN_FLIGHT=*)
      echo '{"version":1,"checksum":"y","entry":{"id":"e","phase":"Verified"}}' >"${SIM}/txn/journal.json"
      # Settles after the given seconds; never with "never".
      if [[ "${v#*=}" != never ]]; then
        (sleep "${v#*=}" && echo '{"version":1,"checksum":"z","applied":{"uid":"u","number":10}}' >"${SIM}/txn/journal.json") &
      fi
      ;;
    esac
  done
  sed "s#/etc/sonic/config_db.json#${SIM}/etc/config_db.json#" "${T}/restore.sh" >"${SIM}/restore.sh"
  local rc=0
  env SIM="${SIM}" PATH="${T}/bin:${PATH}" "$@" bash "${SIM}/restore.sh" agent "${SIM}/backup.json" "${SIM}/jbackup" "${SIM}/journal" \
    "$(cat "${T}/state.py")" "${before}" "${SIM}/txn" "${SIM}/txn/ownership.json" "${SIM}/host" 6 \
    2>"${SIM}/err" </dev/null || rc=$?
  wait
  echo "${rc}"
}
restored() { [[ "$(cat "${T}/r-$1/etc/config_db.json")" == before && ! -e "${T}/r-$1/journal/frr-migration" ]]; }
untouched() { [[ "$(cat "${T}/r-$1/etc/config_db.json")" == during && -e "${T}/r-$1/backup.json" ]]; }
stopped_agent() { grep -q '^docker stop' "${T}/r-$1/calls"; }

expect "085 restore: the scenario's own changes restore" test "$(restore ok)" = 0
expect "085 restore: ... and it is restored" restored ok
expect "085 restore: a transaction in flight that settles is waited for" test "$(restore settles IN_FLIGHT=2)" = 0
expect "085 restore: ... before the agent is stopped" grep -q 'transactions settled: txn-applied-generation 10' "${T}/r-settles/err"
expect "085 restore: a transaction that stays in flight refuses" test "$(restore stuck IN_FLIGHT=never)" = 2
expect "085 restore: ... without stopping the agent" bash -c "! grep -q '^docker stop' '${T}/r-stuck/calls' 2>/dev/null"
expect "085 restore: ... and changes nothing" untouched stuck
expect "085 restore: another ownership claim refuses" test "$(restore claim CHANGE_CLAIM=1)" = 2
expect "085 restore: another network record refuses" test "$(restore record CHANGE_RECORD=1)" = 2
expect "085 restore: a pending host transaction refuses" test "$(restore host HOST_PENDING=1)" = 2
expect "085 restore: the agent still running refuses" test "$(restore agent AGENT_RUNNING=true)" = 2
expect "085 restore: a recovery that keeps running refuses" test "$(restore recovery SERVICE_STATE=activating)" = 2
expect "085 restore: ... and is never stopped" bash -c "! grep -q 'stop sonic-operator-host-recovery.service' '${T}/r-recovery/calls'"
expect "085 restore: the timer not starting after a restore is exit 3" test "$(restore timer TIMER_START_RC=1)" = 3
expect "085 restore: a failed reload is exit 1 with the backups kept" test "$(restore reload RELOAD_RC=1)" = 1
expect "085 restore: ... backups kept" test -e "${T}/r-reload/backup.json"
expect "085 restore: stopped the agent when it restored" stopped_agent ok

# ---- 085: the IPv6 replay --------------------------------------------------

# A stub ip(8) over a table file of "DEV|ROUTE" lines. As the kernel does for
# IPv6, "route add" refuses a route that another device has with the same
# prefix, table and metric, and "route append" adds it next to it.
cat >"${T}/bin/ip" <<'EOF'
#!/bin/bash
db="$SIM/routes"
args="$*"
case "${args}" in
"-6 -o addr show dev "*) exit 0 ;;
"-6 route show table all dev "*) dev="${args##* }"; grep "^${dev}|" "${db}" | cut -d'|' -f2- ;;
"-6 route add "* | "-6 route append "*)
  op="$3"; shift 3
  dev="${*: -1}"; route="${*:1:$#-2}"
  if [ "${op}" = add ] && cut -d'|' -f2- "${db}" | grep -qxF -- "${route}"; then echo "RTNETLINK answers: File exists" >&2; exit 2; fi
  echo "${dev}|${route}" >>"${db}"
  ;;
*) exit 1 ;;
esac
EOF
chmod +x "${T}/bin/ip"
SIM="${T}/v6"
mkdir -p "${SIM}"
mc='multicast ff00::/8 table local proto kernel metric 256 pref medium'
printf 'route eth0 %s\n' "${mc}" >"${SIM}/state"
# What the lab run showed: docker0 has the multicast route, eth0 lost it.
printf 'docker0|%s\n' "${mc}" >"${SIM}/routes"
sed 's/^sleep [0-9]*$/:/; s/^  sleep 5$/  :/' "${T}/replay.sh" >"${SIM}/replay.sh"
rc=0
env SIM="${SIM}" PATH="${T}/bin:${PATH}" bash "${SIM}/replay.sh" "${SIM}/state" 2>"${SIM}/err" || rc=$?
expect "085 replay: eth0's multicast route comes back next to docker0's" test "${rc}" = 0
expect "085 replay: ... on eth0" grep -qxF "eth0|${mc}" "${SIM}/routes"
expect "085 cleanup: docker0's multicast route is appended, not replaced" bash -c "grep -q 'ip -6 route append multicast ff00::/8 dev docker0' '${S085}' && ! grep -q 'ip -6 route replace multicast' '${S085}'"

echo
if ((fails > 0)); then
  echo "${fails} failed"
  exit 1
fi
echo "all passed"
