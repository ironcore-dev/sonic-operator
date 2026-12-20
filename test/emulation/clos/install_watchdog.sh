#!/bin/bash
set -euo pipefail

# Installs the independent rollback watchdog (cmd/host-recovery) on every lab
# switch, built from this checkout: the binary, its recovery configuration and
# its systemd service and timer. It is a separate artifact from the agent
# container and is installed and upgraded separately.
#
# The configuration names the journals of the agent that redeploy_agent.sh
# starts: the network journal and the transaction journal. With
# -switchconfig-transactions the agent refuses to apply unless this watchdog
# has run recently.
#
#   UNINSTALL=1 install_watchdog.sh   stops and removes it again.

REMOTE_BINARY="/usr/local/sbin/sonic-operator-host-recovery"
REMOTE_CONFIG="/etc/sonic/sonic-operator-host-recovery.json"
REMOTE_HOST_JOURNAL_DIR="/var/lib/sonic-operator-host-journal"
REMOTE_NETWORK_JOURNAL_DIR="/var/lib/sonic-operator-network"
REMOTE_TXN_DIR="/var/lib/sonic-operator-txn"
UNINSTALL="${UNINSTALL:-}"

SCRIPT_DIR=$(readlink -f "$(dirname "$0")")
PROJECT_ROOT=$(git -C "${SCRIPT_DIR}" rev-parse --show-toplevel)

SWITCH_IPS=()
for service in $(kubectl get -n c9s-clos svc -o jsonpath='{.items[*].metadata.name}' 2>/dev/null | tr ' ' '\n' | grep '^sonic-' | grep -v '\-vx$'); do
  ip=$(kubectl get -n c9s-clos svc "$service" -o jsonpath='{.status.loadBalancer.ingress[0].ip}' 2>/dev/null)
  if [ -n "$ip" ]; then
    SWITCH_IPS+=("$ip")
  fi
done
if [ ${#SWITCH_IPS[@]} -eq 0 ]; then
  echo "No SONiC services with an external IP found in namespace c9s-clos."
  exit 1
fi

SSH_OPTS=(-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR)

if [ -n "${UNINSTALL}" ]; then
  for h in "${SWITCH_IPS[@]}"; do
    echo "Removing the rollback watchdog from ${h}..."
    sshpass -p 'admin' ssh "${SSH_OPTS[@]}" "admin@${h}" \
      "sudo systemctl disable --now sonic-operator-host-recovery.timer 2>/dev/null || true; sudo rm -f /etc/systemd/system/sonic-operator-host-recovery.service /etc/systemd/system/sonic-operator-host-recovery.timer ${REMOTE_BINARY} ${REMOTE_CONFIG}; sudo systemctl daemon-reload"
  done
  exit 0
fi

BUILD_DIR=$(mktemp -d)
trap 'rm -rf -- "${BUILD_DIR}"' EXIT
echo "Building the rollback watchdog from ${PROJECT_ROOT}..."
(cd "${PROJECT_ROOT}" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "${BUILD_DIR}/sonic-operator-host-recovery" ./cmd/host-recovery)

cat > "${BUILD_DIR}/config.json" <<EOF
{"journalDir":"${REMOTE_HOST_JOURNAL_DIR}","redisAddress":"127.0.0.1:6379","networkJournalDir":"${REMOTE_NETWORK_JOURNAL_DIR}","transactionJournalDir":"${REMOTE_TXN_DIR}"}
EOF
# The units of internal/agent/host (RecoveryServiceUnit, RecoveryTimerUnit),
# without the /host mount the lab layout does not use.
cat > "${BUILD_DIR}/sonic-operator-host-recovery.service" <<'EOF'
[Unit]
Description=Recover expired SONiC operator transactions locally
After=database.service

[Service]
Type=oneshot
User=root
ExecStart=/usr/local/sbin/sonic-operator-host-recovery
TimeoutStartSec=45
UMask=0077
EOF
cat > "${BUILD_DIR}/sonic-operator-host-recovery.timer" <<'EOF'
[Unit]
Description=Independent SONiC rollback watchdog

[Timer]
OnBootSec=1s
OnUnitActiveSec=5s
AccuracySec=1s
Unit=sonic-operator-host-recovery.service

[Install]
WantedBy=timers.target
EOF

# Runs on the switch; the files arrive as a tar stream on stdin.
read -r -d '' REMOTE_SCRIPT <<'EOF' || true
set -eu
BINARY="$1" CONFIG="$2" HOST_JOURNAL="$3" NETWORK_JOURNAL="$4" TXN="$5"
tmp=$(mktemp -d)
trap 'rm -rf -- "${tmp}"' EXIT
tar -C "${tmp}" -xf -
sudo install -d -m 0700 -o root -g root "${HOST_JOURNAL}" "${NETWORK_JOURNAL}" "${TXN}"
sudo install -m 0755 -o root -g root "${tmp}/sonic-operator-host-recovery" "${BINARY}"
sudo install -m 0600 -o root -g root "${tmp}/config.json" "${CONFIG}"
sudo install -m 0644 -o root -g root "${tmp}/sonic-operator-host-recovery.service" "${tmp}/sonic-operator-host-recovery.timer" /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable sonic-operator-host-recovery.timer
sudo systemctl restart sonic-operator-host-recovery.timer
sudo systemctl start sonic-operator-host-recovery.service || { sudo journalctl -u sonic-operator-host-recovery.service -n 20 --no-pager; exit 1; }
sudo test -f "${TXN}/watchdog.json" || { echo "no watchdog heartbeat in ${TXN}"; exit 1; }
EOF

for h in "${SWITCH_IPS[@]}"; do
  echo "Installing the rollback watchdog on ${h}..."
  tar -C "${BUILD_DIR}" -cf - sonic-operator-host-recovery config.json sonic-operator-host-recovery.service sonic-operator-host-recovery.timer |
    sshpass -p 'admin' ssh "${SSH_OPTS[@]}" "admin@${h}" \
      "bash -c $(printf '%q' "${REMOTE_SCRIPT}") watchdog $(printf '%q ' "${REMOTE_BINARY}" "${REMOTE_CONFIG}" "${REMOTE_HOST_JOURNAL_DIR}" "${REMOTE_NETWORK_JOURNAL_DIR}" "${REMOTE_TXN_DIR}")"
done

echo "Rollback watchdog installed."
