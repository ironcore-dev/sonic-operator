#!/usr/bin/env bash

# SPDX-License-Identifier: Apache-2.0

# Scenario: show commands in the bgp container with the published agent
# image.
#
# The switchlet leaf from 050 (enrolled first if it is not) is restarted with
# --switchlet-commands and SONiC container access (the Docker socket mounted,
# --sonic-container-socket). The agent image has no docker CLI, so
# `kubectl sonic show SWITCH bgp-summary` and `ip-route` succeed only if
# vtysh in the bgp container runs through the Docker Engine API. Their output
# is FRR's JSON. The agent is then restarted as the switchlet it was, so 060
# and 070 find it as 050 left it.
#
# Needs VLAB_ENROLLMENT=1 (see 050); skipped otherwise.

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"
# shellcheck source=test/vlab/switchlet.sh
source "${VLAB_DIR}/switchlet.sh"

vlab::require go
sl::require
sl::pick

plugin="${VLAB_WORK_DIR}/kubectl-sonic"
vlab::log "building kubectl-sonic"
(cd "${REPO_ROOT}" && go build -o "${plugin}" ./cmd/kubectl-sonic)
sonic() {
  "${plugin}" --kubeconfig "${VLAB_KUBECONFIG}" --context "${VLAB_KUBE_CONTEXT}" "$@"
}

sl::ensure_switchlet
# The flags the switchlet is restarted with afterwards: those of push
# delivery, which sl::start_switchlet keeps the first time.
if [[ ! -s "${SL_ARGS_FILE}" ]]; then
  sl::agent_args >"${SL_ARGS_FILE}"
fi
mapfile -t args <"${SL_ARGS_FILE}"
image="$(vlab::ssh "${SL_IP}" "docker inspect -f '{{.Config.Image}}' ${VLAB_AGENT_CONTAINER}" | tr -d '\r')"
# docker exec exits 126 or 127 when the program cannot be started.
rc=0
vlab::ssh "${SL_IP}" "docker exec ${VLAB_AGENT_CONTAINER} docker" >/dev/null 2>&1 || rc=$?
((rc == 126 || rc == 127)) || vlab::skip "the agent image ${image} on ${SL_SW} has a docker CLI (exit ${rc}); this scenario needs the published image"

restarted=0
cleanup() {
  set +e
  if ((restarted)); then
    sl::start_switchlet
    vlab::wait_for 120 3 "${SL_SW}: the switchlet back without container access" sl::enrolled ||
      vlab::log "${SL_SW}: the switchlet did not reconnect after the restart"
  fi
}
trap cleanup EXIT

vlab::log "${SL_SW}: restarting the switchlet with --switchlet-commands and SONiC container access"
restarted=1
sl::run_agent "${args[@]}" -switchlet -switchlet-serial-number "$(sl::serial)" \
  -switchlet-commands -sonic-container-socket /var/run/docker.sock
vlab::wait_for 120 3 "${SL_SW}: the switchlet to reconnect" sl::enrolled ||
  vlab::die "${SL_SW}: the switchlet did not reconnect with --switchlet-commands"
vlab::ssh "${SL_IP}" "docker logs ${VLAB_AGENT_CONTAINER} 2>&1 | grep -q 'SONiC container access on'" ||
  vlab::die "${SL_SW}: the agent does not report SONiC container access"

# show_json WHAT: the command succeeds and its output is one JSON object.
show_json() {
  local out err
  err="$(mktemp)"
  if ! out="$(sonic show "${SL_SW}" "$1" --timeout 30s --wait 120s 2>"${err}")"; then
    vlab::log "${SL_SW}: kubectl sonic show $1 failed:"$'\n'"${out}"$'\n'"$(cat "${err}")"
    rm -f "${err}"
    return 1
  fi
  rm -f "${err}"
  # kubectl sonic may add a [message] line after the output.
  if ! jq -en 'input | type == "object"' >/dev/null 2>&1 <<<"${out}"; then
    vlab::log "${SL_SW}: kubectl sonic show $1 is not FRR's JSON:"$'\n'"${out:0:2000}"
    return 1
  fi
  vlab::log "${SL_SW}: kubectl sonic show $1: $(jq -cn 'input | keys' <<<"${out}" 2>/dev/null)"
}
show_json bgp-summary || vlab::die "${SL_SW}: ShowBGPSummary did not run in the bgp container"
show_json ip-route || vlab::die "${SL_SW}: ShowIPRoute did not run in the bgp container"

vlab::log "PASS: ${SL_SW} runs ShowBGPSummary and ShowIPRoute in the bgp container through the Docker Engine API from the published agent image"
