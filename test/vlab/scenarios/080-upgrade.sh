#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Scenario: agent upgrade through a SwitchArtifact, A/B with confirm-or-rollback.
#
# The target (docs/design/target-architecture-revised.md, "Lifecycle, upgrades
# and operations") ships the switchlet and the watchdog as artifacts, each
# installed A/B with confirm-or-rollback, the watchdog separately from the
# switchlet, rolled out in batches that pause on a failure. What exists today
# is the per-switch SwitchArtifact lifecycle for the native push agent
# (docs/site-artifacts.md): an independent supervisor installs a declared
# agent bundle, restarts the agent, and rolls it back unless the manager
# confirms the restarted agent within five minutes. This scenario tests that,
# on one switch (a spine, which the switchlet scenarios do not use):
#
# 1. Seed: the docker agent is stopped and the agent built from this checkout
#    (A) runs natively from the unit the artifact lifecycle generates, with
#    the lab's TLS material. A SwitchArtifact with managementPolicy Manage
#    declares the bootstrap (the supervisor, a baseline policy for the lab's
#    SONiC image that accepts the builds A and B, and the supervisor unit)
#    and the bundle: agent binary A, the generated unit and the lab's TLS
#    pair and CA. The supervisor is installed by the agent and the bundle is
#    confirmed.
# 2. Upgrade: the bundle declares binary B (same source, other bytes). The
#    supervisor installs it and restarts the agent; the manager reaches the
#    new process over a fresh mTLS connection and confirms it. The switch runs
#    B under a new PID, and status.confirmedGeneration is the new generation.
# 3. Bad artifact: the bundle declares B with a TLS pair from another CA. The
#    supervisor installs it and restarts the agent, which the manager can no
#    longer verify, so it is never confirmed. Within the five-minute deadline
#    plus margin the supervisor rolls it back: the switch serves B with the
#    lab certificate again, the SwitchArtifact reports RolledBack, and the
#    controller does not stage it again ("declare a new generation").
# 4. Recovery: a new generation that declares the confirmed content again is
#    confirmed.
# 5. Fleet rollout pauses on a bad artifact: the SwitchArtifact is handed over
#    (labelled) to a SwitchArtifactRollout that selects the spine (stage
#    "canary", also its spineSelector) and a second switch (no stage, so after
#    it), batch size 1. The second switch gets an Observe SwitchArtifact
#    handed over too, so that it is releasable and only the pause can keep it
#    back (its docker agent takes no artifacts in any case). The agent's TLS
#    pair is per switch and retained (retainSlots): the second switch's
#    SwitchArtifact declares its own pair, issued from the lab CA, since the
#    manager does not stage a TLS Secret two switches declare. The bad
#    artifact in the template is a client CA from another CA: the restarted agent refuses the manager, the candidate is
#    never confirmed and the supervisor rolls it back, as in step 3. The spine
#    is released alone, rolls the candidate back, and the rollout pauses with
#    reason Failed, naming the spine and the artifact identity. The second
#    switch's SwitchArtifact is never written, also not after waiting.
# 6. Resume: the second switch leaves the selection, the template declares the
#    lab CA again and the rollout is resumed: the spine is released and
#    confirmed, and the rollout is Complete.
#
# Not tested, because the feature does not exist yet (each part logs a SKIP
# line with its issue):
# - the switchlet as an artifact: the generated agent unit cannot carry
#   --switchlet, --switchconfig-transactions or --write-ceiling, and a
#   switchlet refuses every artifact operation (SwitchletRefusesPush);
# - the watchdog upgraded separately from the agent: bootstrap.hostRecovery,
#   which carries the watchdog, is immutable;
#
# At the end the native agent, the supervisor and their state are removed
# from the switch, the lab's watchdog configuration is put back and the
# docker agent is started again, also when the scenario fails.
#
# Needs the manager with --observe-only=false --allow-artifacts; skipped
# otherwise.
#
# A pass takes about 13 minutes; the waits below add up to more than run.sh's
# default 30 minutes, so the scenario asks for 45.
# vlab-scenario-timeout: 2700

set -euo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib.sh"

ISSUE_SWITCHLET="https://github.com/kubermatic-labs/sonic-operator/issues/167"
ISSUE_WATCHDOG="https://github.com/kubermatic-labs/sonic-operator/issues/168"

NS="vlab-upgrade"
NAME="vlab-upgrade"
ROLLOUT="vlab-upgrade-fleet"
ROLLOUT_LABEL="vlab.sonic.k8c.io/080-rollout"
BASELINE="vlab-upgrade"
# The supervisor rolls an unconfirmed candidate back five minutes after it
# was staged; the margin covers the restart and the health check.
ROLLBACK_TIMEOUT=600
CHUNK_BYTES=$((512 * 1024))

[[ " ${VLAB_MANAGER_ARGS} " == *" --observe-only=false "* && " ${VLAB_MANAGER_ARGS} " == *" --allow-artifacts "* ]] ||
  vlab::skip "needs VLAB_MANAGER_ARGS with --observe-only=false --allow-artifacts"
vlab::require go openssl jq sha256sum split

mapfile -t switches < <(kubectl get switches -l "${VLAB_SWITCH_LABEL}" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
((${#switches[@]} > 0)) || vlab::die "no lab Switch objects found (label ${VLAB_SWITCH_LABEL})"
sw="${switches[-1]}"
for s in "${switches[@]}"; do
  if [[ "${s}" == *spine* ]]; then
    sw="${s}"
    break
  fi
done
ip="$(kubectl get switch "${sw}" -o jsonpath='{.spec.management.host}')"
port="$(kubectl get switch "${sw}" -o jsonpath='{.spec.management.port}')"
[[ -n "${ip}" && "${port}" == "${VLAB_AGENT_PORT}" ]] || vlab::die "${sw}: management endpoint ${ip}:${port}, want port ${VLAB_AGENT_PORT}"
vlab::log "upgrade scenario on ${sw} (${ip})"

work="${VLAB_WORK_DIR}/upgrade"
rm -rf "${work}"
mkdir -p "${work}"
chmod 0700 "${work}"

# ---- cleanup -------------------------------------------------------------

native_installed=""
other=""
cleanup() {
  local rc=$?
  set +e
  if ((rc != 0)); then
    vlab::log "scenario failed; state for the log"
    kubectl get switchartifact -n "${NS}" "${NAME}" -o yaml >&2
    kubectl get switchartifactrollout -n "${NS}" "${ROLLOUT}" -o yaml >&2
    vlab::ssh "${ip}" "sudo systemctl status --no-pager sonic-operator-artifact-supervisor sonic-operator-agent | head -40; sudo journalctl --no-pager -n 80 -u sonic-operator-artifact-supervisor -u sonic-operator-agent" >&2
    grep -i 'artifact' "${VLAB_MANAGER_LOG}" | tail -n 40 >&2
  fi
  # The rollout first: it would declare the switch again in a new
  # SwitchArtifact once the handed-over one is gone.
  kubectl delete switchartifactrollout -n "${NS}" "${ROLLOUT}" --ignore-not-found --wait=true >/dev/null 2>&1
  kubectl label switch "${sw}" ${other:+"${other}"} "${ROLLOUT_LABEL}-" >/dev/null 2>&1
  kubectl delete switchartifact -n "${NS}" "${NAME}" --ignore-not-found --wait=false >/dev/null 2>&1
  if [[ -n "${native_installed}" ]]; then
    vlab::log "removing the native agent and the supervisor from ${sw}; starting the docker agent again"
    vlab::ssh "${ip}" "sudo bash -s" <<'EOF'
systemctl disable --now sonic-operator-agent.service sonic-operator-artifact-supervisor.service 2>/dev/null
rm -f /etc/systemd/system/sonic-operator-agent.service /etc/systemd/system/sonic-operator-artifact-supervisor.service \
  /usr/local/sbin/sonic-operator-agent /usr/local/sbin/sonic-operator-artifact-supervisor
rm -rf /etc/sonic-operator-agent /run/sonic-operator-agent /run/sonic-operator-artifacts \
  /host/sonic-operator-artifacts /host/sonic-operator-artifact-bootstrap /host/sonic-operator-artifact-content \
  /host/sonic-operator-host-journal /host/sonic-operator-host-bootstrap /host/sonic-operator-vlan-journal \
  /host/sonic-operator-breakout-journal /host/sonic-operator-network-journal
rm -f /etc/sonic/sonic-operator-host-recovery.json
if [ -e /root/vlab-080-host-recovery.json ]; then
  mv /root/vlab-080-host-recovery.json /etc/sonic/sonic-operator-host-recovery.json
fi
systemctl daemon-reload
if [ -e /root/vlab-080-watchdog-timer ]; then
  rm -f /root/vlab-080-watchdog-timer
  systemctl start sonic-operator-host-recovery.timer
fi
docker start switch-operator-agent >/dev/null
EOF
    vlab::wait_for 120 3 "the docker agent on ${sw}" vlab::agent_tls_ok "${ip}" ||
      { vlab::log "the docker agent on ${sw} did not come back"; rc=1; }
  fi
  kubectl delete namespace "${NS}" --ignore-not-found --wait=false >/dev/null 2>&1
  rm -rf "${work}"
  exit "${rc}"
}
trap cleanup EXIT

# ---- build ----------------------------------------------------------------

# A and B are built from the same source. B is stamped with the commit A reads
# from its VCS information, so both declare the same release and differ only
# in their bytes.
vlab::log "building the agents A and B and the supervisor"
(
  cd "${REPO_ROOT}"
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=true -ldflags='-s -w' -o "${work}/agent-a" ./cmd/agent
  commit="$("${work}/agent-a" --release-info | jq -r .sourceCommit)"
  [[ "${commit}" =~ ^[0-9a-f]{40}$ ]] || { echo "agent A carries no source commit (${commit})" >&2; exit 1; }
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=true \
    -ldflags="-s -w -X github.com/kubermatic-labs/sonic-operator/internal/agent/releaseinfo.SourceCommit=${commit}" \
    -o "${work}/agent-b" ./cmd/agent
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=true -ldflags='-s -w' -o "${work}/supervisor" ./cmd/artifact-supervisor
)
sha() { sha256sum "$1" | cut -d' ' -f1; }
sha_a="$(sha "${work}/agent-a")"
sha_b="$(sha "${work}/agent-b")"
[[ "${sha_a}" != "${sha_b}" ]] || vlab::die "agents A and B have the same bytes"
vlab::log "agent A ${sha_a}, agent B ${sha_b}"

# The typed agent options of the bundle. hostGuard is required for agent
# recovery; host writes stay off. The unit is generated from the same JSON.
agent_opts='{"bindAddress":"0.0.0.0","port":57400,"artifacts":true,"hostGuard":true}'
(cd "${REPO_ROOT}" && go run ./test/vlab/artifactunit agent <<<"${agent_opts}") >"${work}/agent.service"
(cd "${REPO_ROOT}" && go run ./test/vlab/artifactunit supervisor) >"${work}/supervisor.service"

# The bad TLS pair: a server certificate for the same names from a CA the
# manager does not trust.
(
  umask 077
  cd "${work}"
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 2 -subj "/CN=vlab-upgrade-bad-ca" \
    -keyout bad-ca.key -out bad-ca.crt 2>/dev/null
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=${VLAB_TLS_SERVER_NAME}" \
    -keyout bad.key -out bad.csr 2>/dev/null
  printf 'subjectAltName=DNS:%s,IP:%s\nextendedKeyUsage=serverAuth\n' "${VLAB_TLS_SERVER_NAME}" "${ip}" >bad.ext
  openssl x509 -req -in bad.csr -CA bad-ca.crt -CAkey bad-ca.key -CAcreateserial -days 2 -extfile bad.ext -out bad.crt 2>/dev/null
)
for f in ca.crt server.crt server.key; do
  [[ -s "${VLAB_TLS_DIR}/${f}" ]] || vlab::die "missing lab TLS file ${VLAB_TLS_DIR}/${f}"
done

# ---- seed -----------------------------------------------------------------

# switch_sha PATH prints the SHA-256 of a file on the switch.
switch_sha() { vlab::ssh "${ip}" "sudo sha256sum $1 2>/dev/null | cut -d' ' -f1" | tr -d '\r'; }
# agent_pid prints the main PID of the native agent.
agent_pid() { vlab::ssh "${ip}" "systemctl show -p MainPID --value sonic-operator-agent" | tr -d '\r'; }
# upload FILE DEST MODE installs FILE on the switch, owned by root.
upload() {
  vlab::ssh "${ip}" "cat > /tmp/vlab-080-upload" <"$1"
  vlab::ssh "${ip}" "sudo install -D -o root -g root -m $3 /tmp/vlab-080-upload $2 && rm -f /tmp/vlab-080-upload"
}

image_sha="$(switch_sha /etc/sonic/sonic_version.yml)"
[[ "${image_sha}" =~ ^[0-9a-f]{64}$ ]] || vlab::die "${sw}: cannot hash /etc/sonic/sonic_version.yml"

vlab::log "stopping the docker agent on ${sw} and starting agent A natively"
native_installed=yes
vlab::ssh "${ip}" "sudo bash -s" <<'EOF'
set -eu
docker stop switch-operator-agent >/dev/null
# The lab watchdog (install_watchdog.sh) keeps its configuration where the
# native agent's host guard expects its own: keep it aside for the scenario.
if systemctl is-active --quiet sonic-operator-host-recovery.timer; then
  systemctl stop sonic-operator-host-recovery.timer
  touch /root/vlab-080-watchdog-timer
fi
if [ -e /etc/sonic/sonic-operator-host-recovery.json ]; then
  mv /etc/sonic/sonic-operator-host-recovery.json /root/vlab-080-host-recovery.json
fi
install -d -m 0700 -o root -g root /etc/sonic-operator-agent /host/sonic-operator-host-journal
umask 077
# The recovery configuration of the generated unit's flags.
printf '%s' '{"journalDir":"/host/sonic-operator-host-journal","redisAddress":"127.0.0.1:6379","vlanJournalDir":"/host/sonic-operator-vlan-journal","breakoutJournalDir":"/host/sonic-operator-breakout-journal","networkJournalDir":"/host/sonic-operator-network-journal"}' \
  >/etc/sonic/sonic-operator-host-recovery.json
chmod 0600 /etc/sonic/sonic-operator-host-recovery.json
EOF
upload "${work}/agent-a" /usr/local/sbin/sonic-operator-agent 0755
upload "${VLAB_TLS_DIR}/server.crt" /etc/sonic-operator-agent/tls.crt 0600
upload "${VLAB_TLS_DIR}/server.key" /etc/sonic-operator-agent/tls.key 0600
upload "${VLAB_TLS_DIR}/ca.crt" /etc/sonic-operator-agent/ca.crt 0600
upload "${work}/agent.service" /etc/systemd/system/sonic-operator-agent.service 0644
vlab::ssh "${ip}" "sudo systemctl daemon-reload && sudo systemctl enable --now sonic-operator-agent.service" >/dev/null 2>&1
vlab::wait_for 120 3 "native agent A on ${sw}" vlab::agent_tls_ok "${ip}" || vlab::die "native agent A on ${sw} does not answer"

# ---- sources --------------------------------------------------------------

kubectl create namespace "${NS}" --dry-run=client -o yaml | kubectl apply -f - >/dev/null

# publish NAME FILE publishes FILE as immutable ConfigMap chunks and prints
# their references as a JSON array.
publish() {
  local name="$1" file="$2" dir="${work}/chunks-$1" i=0 c uid refs='[]'
  mkdir -p "${dir}"
  split -b "${CHUNK_BYTES}" -d -a 3 "${file}" "${dir}/c"
  for c in "${dir}"/c*; do
    uid="$(kubectl create configmap "${name}-$(printf '%03d' "${i}")" -n "${NS}" --from-file="data=${c}" --dry-run=client -o json |
      jq '.immutable = true' | kubectl create -f - -o jsonpath='{.metadata.uid}')"
    refs="$(jq -c --arg n "${name}-$(printf '%03d' "${i}")" --arg u "${uid}" '. + [{kind: "ConfigMap", name: $n, uid: $u, key: "data"}]' <<<"${refs}")"
    i=$((i + 1))
  done
  rm -rf "${dir}"
  printf '%s\n' "${refs}"
}
# publish_secret NAME FILE publishes FILE as an immutable Secret and prints
# its reference as a JSON array.
publish_secret() {
  local uid
  uid="$(kubectl create secret generic "$1" -n "${NS}" --from-file="data=$2" --dry-run=client -o json |
    jq '.immutable = true' | kubectl create -f - -o jsonpath='{.metadata.uid}')"
  jq -cn --arg n "$1" --arg u "${uid}" '[{kind: "Secret", name: $n, uid: $u, key: "data"}]'
}
# file_json SLOT FILE REFS prints a SwitchArtifact file entry.
file_json() { jq -cn --arg s "$1" --arg h "$(sha "$2")" --argjson c "$3" '{slot: $s, sha256: $h, chunks: $c}'; }

# The baseline policy: this SONiC image, and the agent builds A and B with the
# release each declares.
jq -cn --arg b "${BASELINE}" --arg img "${image_sha}" \
  --arg a "${sha_a}" --argjson ia "$("${work}/agent-a" --release-info)" \
  --arg bb "${sha_b}" --argjson ib "$("${work}/agent-b" --release-info)" \
  '{baseline: $b, imageSHA256: $img, agentBuilds: {($a): $ia, ($bb): $ib}}' | tr -d '\n' >"${work}/policy.json"

vlab::log "publishing the supervisor, the policy, both agents and the TLS material"
supervisor_refs="$(publish supervisor "${work}/supervisor")"
policy_uid="$(kubectl create configmap policy -n "${NS}" --from-file="data=${work}/policy.json" --dry-run=client -o json |
  jq '.immutable = true' | kubectl create -f - -o jsonpath='{.metadata.uid}')"
agent_a="$(file_json AgentBinary "${work}/agent-a" "$(publish agent-a "${work}/agent-a")")"
agent_b="$(file_json AgentBinary "${work}/agent-b" "$(publish agent-b "${work}/agent-b")")"
good_tls="$(jq -cn \
  --argjson c "$(file_json AgentCertificate "${VLAB_TLS_DIR}/server.crt" "$(publish_secret tls-crt "${VLAB_TLS_DIR}/server.crt")")" \
  --argjson k "$(file_json AgentKey "${VLAB_TLS_DIR}/server.key" "$(publish_secret tls-key "${VLAB_TLS_DIR}/server.key")")" \
  --argjson a "$(file_json AgentCA "${VLAB_TLS_DIR}/ca.crt" "$(publish_secret tls-ca "${VLAB_TLS_DIR}/ca.crt")")" \
  '[$c, $k, $a]')"
bad_tls="$(jq -cn \
  --argjson c "$(file_json AgentCertificate "${work}/bad.crt" "$(publish_secret bad-crt "${work}/bad.crt")")" \
  --argjson k "$(file_json AgentKey "${work}/bad.key" "$(publish_secret bad-key "${work}/bad.key")")" \
  --argjson a "$(file_json AgentCA "${work}/bad-ca.crt" "$(publish_secret bad-ca "${work}/bad-ca.crt")")" \
  '[$c, $k, $a]')"

# ---- helpers on the SwitchArtifact ---------------------------------------

sa() { kubectl get switchartifact -n "${NS}" "${NAME}" -o jsonpath="$1" 2>/dev/null || true; }
# files_json BINARY TLS prints spec.files.
files_json() { jq -cn --argjson b "$1" --argjson t "$2" '[$b] + $t'; }
# declare_files BINARY TLS sets spec.files and prints the new generation.
declare_files() {
  kubectl patch switchartifact -n "${NS}" "${NAME}" --type=merge \
    -p "$(jq -cn --argjson f "$(files_json "$1" "$2")" '{spec: {files: $f}}')" >/dev/null
  sa '{.metadata.generation}'
}
# confirmed GENERATION succeeds once the switch confirmed that generation.
confirmed() {
  [[ "$(sa '{.status.recoveryPhase}')" == Confirmed && "$(sa '{.status.confirmedGeneration}')" == "$1" &&
    "$(sa '{.status.conditions[?(@.type=="Ready")].status}')" == True ]]
}
wait_confirmed() {
  vlab::wait_for 900 10 "generation $1 confirmed" confirmed "$1" ||
    vlab::die "generation $1 not confirmed: phase $(sa '{.status.recoveryPhase}'), $(sa '{.status.conditions[?(@.type=="Ready")].message}')"
}

# ---- 1. seed --------------------------------------------------------------

vlab::log "1. declaring the bootstrap and bundle A"
jq -n --arg name "${NAME}" --arg ns "${NS}" --arg sw "${sw}" --arg b "${BASELINE}" \
  --arg ssha "$(sha "${work}/supervisor")" --argjson schunks "${supervisor_refs}" \
  --arg psha "$(sha "${work}/policy.json")" --arg puid "${policy_uid}" \
  --arg usha "$(sha "${work}/supervisor.service")" \
  --argjson agent "${agent_opts}" --argjson files "$(files_json "${agent_a}" "${good_tls}")" \
  '{apiVersion: "sonic.k8c.io/v1alpha1", kind: "SwitchArtifact", metadata: {name: $name, namespace: $ns},
    spec: {switchName: $sw, baseline: $b, managementPolicy: "Manage", activation: "AgentRestart",
      bootstrap: {supervisorSHA256: $ssha, supervisorChunks: $schunks,
        policySHA256: $psha, policyRef: {kind: "ConfigMap", name: "policy", uid: $puid, key: "data"},
        unitSHA256: $usha},
      agent: $agent, files: $files}}' | kubectl create -f - >/dev/null
wait_confirmed "$(sa '{.metadata.generation}')"
vlab::ssh "${ip}" "systemctl is-active --quiet sonic-operator-artifact-supervisor" || vlab::die "the supervisor does not run on ${sw}"
[[ "$(switch_sha /usr/local/sbin/sonic-operator-agent)" == "${sha_a}" ]] || vlab::die "${sw} does not run agent A after the seed"
vlab::log "1. bundle A confirmed; the supervisor runs on ${sw}"

# ---- 2. upgrade -----------------------------------------------------------

pid_a="$(agent_pid)"
gen_b="$(declare_files "${agent_b}" "${good_tls}")"
vlab::log "2. declaring agent B (generation ${gen_b})"
wait_confirmed "${gen_b}"
[[ "$(switch_sha /usr/local/sbin/sonic-operator-agent)" == "${sha_b}" ]] || vlab::die "${sw} does not run agent B"
pid_b="$(agent_pid)"
[[ -n "${pid_b}" && "${pid_b}" != 0 && "${pid_b}" != "${pid_a}" ]] || vlab::die "the agent was not restarted for B (PID ${pid_a} -> ${pid_b})"
vlab::agent_tls_ok "${ip}" || vlab::die "agent B does not answer with the lab certificate"
vlab::log "2. agent B confirmed (PID ${pid_a} -> ${pid_b})"

# ---- 3. bad artifact ------------------------------------------------------

lab_crt_sha="$(sha "${VLAB_TLS_DIR}/server.crt")"
bad_crt_sha="$(sha "${work}/bad.crt")"
gen_bad="$(declare_files "${agent_b}" "${bad_tls}")"
vlab::log "3. declaring a TLS pair the manager does not trust (generation ${gen_bad})"
bad_installed() { [[ "$(switch_sha /etc/sonic-operator-agent/tls.crt)" == "${bad_crt_sha}" ]]; }
vlab::wait_for 300 5 "the bad certificate installed on ${sw}" bad_installed || vlab::die "the bad candidate was not installed"
vlab::log "3. the bad candidate is installed; waiting for the supervisor to roll it back"
rolled_back() {
  [[ "$(sa '{.status.recoveryPhase}')" == RolledBack && "$(switch_sha /etc/sonic-operator-agent/tls.crt)" == "${lab_crt_sha}" ]]
}
vlab::wait_for "${ROLLBACK_TIMEOUT}" 10 "the rollback of generation ${gen_bad}" rolled_back ||
  vlab::die "generation ${gen_bad} was not rolled back: phase $(sa '{.status.recoveryPhase}')"
[[ "$(switch_sha /usr/local/sbin/sonic-operator-agent)" == "${sha_b}" ]] || vlab::die "${sw} does not run agent B after the rollback"
vlab::wait_for 120 3 "agent B with the lab certificate" vlab::agent_tls_ok "${ip}" || vlab::die "agent B does not answer after the rollback"
[[ "$(sa '{.status.confirmedGeneration}')" == "${gen_b}" ]] || vlab::die "confirmedGeneration is $(sa '{.status.confirmedGeneration}'), want ${gen_b}"
latched() {
  local msg
  msg="$(sa '{.status.conditions[?(@.type=="Ready")].message}')"
  [[ "$(sa '{.status.conditions[?(@.type=="Ready")].status}')" == False && "${msg}" == *"declare a new generation"* ]]
}
vlab::wait_for 120 5 "the rolled-back candidate refused" latched ||
  vlab::die "the rolled-back candidate is not refused: $(sa '{.status.conditions[?(@.type=="Ready")].message}')"
# Not staged again: the switch keeps serving the lab certificate.
sleep 45
[[ "$(sa '{.status.recoveryPhase}')" == RolledBack && "$(switch_sha /etc/sonic-operator-agent/tls.crt)" == "${lab_crt_sha}" ]] ||
  vlab::die "the rolled-back candidate was staged again"
vlab::log "3. the bad candidate was rolled back and is not staged again"

# ---- 4. recovery ----------------------------------------------------------

gen_fix="$(declare_files "${agent_b}" "${good_tls}")"
vlab::log "4. declaring the confirmed content again (generation ${gen_fix})"
wait_confirmed "${gen_fix}"
vlab::log "4. generation ${gen_fix} confirmed"

# ---- 5. fleet rollout pauses on a bad artifact ----------------------------

for s in "${switches[@]}"; do
  if [[ "${s}" != "${sw}" ]]; then
    other="${s}"
    break
  fi
done
[[ -n "${other}" ]] || vlab::die "the fleet rollout needs a second lab switch"
ro() { kubectl get switchartifactrollout -n "${NS}" "${ROLLOUT}" -o jsonpath="$1" 2>/dev/null || true; }
other_sa() { kubectl get switchartifact -n "${NS}" "${NAME}-other" -o jsonpath="$1" 2>/dev/null || true; }
# artifacts_of SWITCH prints the SwitchArtifacts that declare SWITCH.
artifacts_of() {
  kubectl get switchartifacts -A -o json | jq -r --arg s "$1" '.items[] | select(.spec.switchName == $s) | "\(.metadata.namespace)/\(.metadata.name)"'
}
[[ -z "$(artifacts_of "${other}")" ]] || vlab::die "${other} already has a SwitchArtifact: $(artifacts_of "${other}")"
good_ca="$(jq -c '.[] | select(.slot == "AgentCA")' <<<"${good_tls}")"
bad_ca="$(jq -c '.[] | select(.slot == "AgentCA")' <<<"${bad_tls}")"
lab_ca_sha="$(sha "${VLAB_TLS_DIR}/ca.crt")"
bad_ca_sha="$(sha "${work}/bad-ca.crt")"

# The second switch's own TLS pair, from the lab CA: the manager refuses to
# stage a SwitchArtifact whose agent TLS Secret another switch also declares,
# so each switch has its own pair, and the rollout retains it per switch.
[[ -s "${VLAB_TLS_DIR}/ca.key" ]] || vlab::die "missing lab CA key ${VLAB_TLS_DIR}/ca.key"
other_ip="$(kubectl get switch "${other}" -o jsonpath='{.spec.management.host}')"
[[ -n "${other_ip}" ]] || vlab::die "${other}: no management address"
(
  umask 077
  cd "${work}"
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=${VLAB_TLS_SERVER_NAME}" \
    -keyout other.key -out other.csr 2>/dev/null
  printf 'subjectAltName=DNS:%s,IP:%s\nextendedKeyUsage=serverAuth\n' "${VLAB_TLS_SERVER_NAME}" "${other_ip}" >other.ext
  openssl x509 -req -in other.csr -CA "${VLAB_TLS_DIR}/ca.crt" -CAkey "${VLAB_TLS_DIR}/ca.key" \
    -CAserial other-ca.srl -CAcreateserial -days 2 -extfile other.ext -out other.crt 2>/dev/null
)
[[ -s "${work}/other.crt" && -s "${work}/other.key" ]] || vlab::die "could not issue a TLS pair for ${other} from the lab CA"
other_crt="$(file_json AgentCertificate "${work}/other.crt" "$(publish_secret other-tls-crt "${work}/other.crt")")"
other_key="$(file_json AgentKey "${work}/other.key" "$(publish_secret other-tls-key "${work}/other.key")")"

# The second switch's SwitchArtifact: Observe, so nothing reaches its docker
# agent, with its own TLS pair to retain.
kubectl get switchartifact -n "${NS}" "${NAME}" -o json |
  jq --arg name "${NAME}-other" --arg ro "${ROLLOUT}" --arg sw "${other}" \
    --argjson crt "${other_crt}" --argjson key "${other_key}" \
    '{apiVersion, kind, metadata: {name: $name, namespace: .metadata.namespace, labels: {"sonic.k8c.io/artifact-rollout": $ro}},
      spec: (.spec | .switchName = $sw | .managementPolicy = "Observe"
        | .files |= map(if .slot == "AgentCertificate" then $crt elif .slot == "AgentKey" then $key else . end))}' |
  kubectl create -f - >/dev/null
[[ "$(other_sa '{.spec.files[?(@.slot=="AgentCertificate")].chunks[0].name}')" == other-tls-crt &&
  "$(other_sa '{.spec.files[?(@.slot=="AgentKey")].chunks[0].name}')" == other-tls-key ]] ||
  vlab::die "${NAME}-other does not declare its own TLS pair: $(other_sa '{.spec.files}')"
other_gen="$(other_sa '{.metadata.generation}')"

kubectl label switch "${sw}" --overwrite "${ROLLOUT_LABEL}=canary" >/dev/null
kubectl label switch "${other}" --overwrite "${ROLLOUT_LABEL}=rest" >/dev/null
kubectl label switchartifact -n "${NS}" "${NAME}" --overwrite "sonic.k8c.io/artifact-rollout=${ROLLOUT}" >/dev/null
gen_before="$(sa '{.metadata.generation}')"
vlab::log "5. rolling a client CA the manager is not signed by out to ${sw} (canary) and ${other}, in batches of one"
kubectl get switchartifact -n "${NS}" "${NAME}" -o json |
  jq --arg name "${ROLLOUT}" --arg ns "${NS}" --arg label "${ROLLOUT_LABEL}" --argjson files "$(jq -cn --argjson b "${agent_b}" --argjson c "${bad_ca}" '[$b, $c]')" \
    '{apiVersion: "sonic.k8c.io/v1alpha1", kind: "SwitchArtifactRollout", metadata: {name: $name, namespace: $ns},
      spec: {selector: {matchExpressions: [{key: $label, operator: "Exists"}]},
        stages: [{name: "canary", selector: {matchLabels: {($label): "canary"}}}],
        spineSelector: {matchLabels: {($label): "canary"}},
        batchSize: 1, retainSlots: ["AgentCertificate", "AgentKey"],
        template: (.spec | del(.switchName) | .files = $files)}}' |
  kubectl create -f - >/dev/null
bad_ca_installed() { [[ "$(switch_sha /etc/sonic-operator-agent/ca.crt)" == "${bad_ca_sha}" ]]; }
vlab::wait_for 300 5 "the bad CA installed on ${sw}" bad_ca_installed || vlab::die "the rollout did not install the bad candidate on ${sw}"
rollout_failed() {
  [[ "$(ro '{.status.phase}')" == Paused && "$(ro '{.status.reason}')" == Failed ]]
}
vlab::wait_for "$((ROLLBACK_TIMEOUT + 120))" 10 "the rollout paused on the rollback" rollout_failed ||
  vlab::die "the rollout did not pause: $(ro '{.status.phase}')/$(ro '{.status.reason}'): $(ro '{.status.message}')"
gen_bad_ro="$(sa '{.metadata.generation}')"
((gen_bad_ro > gen_before)) || vlab::die "the rollout did not write the handed-over SwitchArtifact (generation ${gen_bad_ro})"
[[ "$(sa '{.status.rolledBackGeneration}')" == "${gen_bad_ro}" ]] ||
  vlab::die "rolledBackGeneration is $(sa '{.status.rolledBackGeneration}'), want ${gen_bad_ro}"
identity="$(sa '{.status.identity}')"
msg="$(ro '{.status.message}')"
[[ -n "${identity}" && "${msg}" == *"${sw}"* && "${msg}" == *"${identity}"* ]] ||
  vlab::die "the pause does not name ${sw} and the artifact identity ${identity}: ${msg}"
[[ "$(ro '{.status.failed[0].switch}')" == "${sw}" && "$(ro '{.status.failed[0].identity}')" == "${identity}" ]] ||
  vlab::die "status.failed does not record ${sw}: $(ro '{.status.failed}')"
[[ "$(switch_sha /etc/sonic-operator-agent/ca.crt)" == "${lab_ca_sha}" && "$(switch_sha /etc/sonic-operator-agent/tls.crt)" == "${lab_crt_sha}" ]] ||
  vlab::die "${sw} does not carry the lab CA and certificate after the rollback"
vlab::wait_for 120 3 "agent B on ${sw} after the rollback" vlab::agent_tls_ok "${ip}" || vlab::die "agent B does not answer after the rollback"
vlab::log "5. the rollout paused: ${msg}"
# No further batch: the second switch's SwitchArtifact is not written, also
# after waiting.
sleep 45
[[ "$(other_sa '{.metadata.generation}')" == "${other_gen}" && -z "$(other_sa '{.metadata.annotations.sonic\.k8c\.io/artifact-rollout-revision}')" ]] ||
  vlab::die "the paused rollout released ${other}: generation $(other_sa '{.metadata.generation}')"
[[ "$(ro '{.status.batchNumber}')" == 1 ]] && rollout_failed ||
  vlab::die "the rollout moved on: batch $(ro '{.status.batchNumber}'), $(ro '{.status.phase}')/$(ro '{.status.reason}')"
vlab::log "5. the bad artifact stopped at the canary; ${other} was not released"

# ---- 6. resume ------------------------------------------------------------

kubectl label switch "${other}" "${ROLLOUT_LABEL}-" >/dev/null
vlab::log "6. ${other} left the selection; declaring the lab CA and resuming"
kubectl patch switchartifactrollout -n "${NS}" "${ROLLOUT}" --type=merge \
  -p "$(jq -cn --argjson b "${agent_b}" --argjson c "${good_ca}" '{spec: {resume: "080", template: {files: [$b, $c]}}}')" >/dev/null
rollout_complete() {
  [[ "$(ro '{.status.phase}')" == Complete && "$(ro '{.status.updatedSwitches}')" == 1 ]]
}
vlab::wait_for 900 10 "the resumed rollout complete" rollout_complete ||
  vlab::die "the resumed rollout is not complete: $(ro '{.status.phase}')/$(ro '{.status.reason}'): $(ro '{.status.message}')"
gen_resumed="$(sa '{.metadata.generation}')"
((gen_resumed > gen_bad_ro)) || vlab::die "the resumed rollout did not release ${sw}"
confirmed "${gen_resumed}" || vlab::die "generation ${gen_resumed} is not confirmed"
[[ "$(ro '{.status.batchNumber}')" == 2 && "$(other_sa '{.metadata.generation}')" == "${other_gen}" ]] ||
  vlab::die "unexpected release: batch $(ro '{.status.batchNumber}'), ${other} generation $(other_sa '{.metadata.generation}')"
vlab::log "6. the resumed rollout confirmed generation ${gen_resumed} on ${sw}"

# ---- not testable yet ------------------------------------------------------

vlab::log "SKIP part: switchlet as an artifact: the generated agent unit cannot run the agent as switchlet, and a switchlet refuses artifact operations (${ISSUE_SWITCHLET})"
vlab::log "SKIP part: watchdog upgraded separately: bootstrap.hostRecovery is immutable (${ISSUE_WATCHDOG})"
vlab::log "agent upgrade through SwitchArtifact passed on ${sw}"
