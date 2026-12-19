#!/bin/bash
set -euo pipefail

# ---- CONFIG ----
# Use a consistent container name. 'switch-operator-agent' is used in other scripts like init_setup.sh
CONTAINER_NAME="switch-operator-agent"
IMAGE_NAME="sonic-agent"
IMAGE_TAG="local"
IMAGE_SPEC="${IMAGE_NAME}:${IMAGE_TAG}"

# Use a temporary file for the image archive and ensure it's cleaned up on exit.
IMAGE_ARCHIVE=$(mktemp)
trap 'rm -f -- "$IMAGE_ARCHIVE"' EXIT

SCRIPT_DIR=$(readlink -f "$(dirname "$0")")
PROJECT_ROOT=$(git -C "${SCRIPT_DIR}" rev-parse --show-toplevel)

# The agent serves gRPC only over mutual TLS. The lab uses its own throwaway CA,
# kept next to this script (and out of git), one server certificate shared by
# all switches and a client certificate for the operator.
TLS_DIR="${SCRIPT_DIR}/.lab-tls"
TLS_SERVER_NAME="sonic-agent"
REMOTE_TLS_DIR="/etc/sonic-operator-agent-lab"
REMOTE_JOURNAL_DIR="/var/lib/sonic-operator-network"
# Transaction journal, used with -switchconfig-transactions
# -transaction-journal-dir ${REMOTE_TXN_DIR}. It is created and mounted always.
REMOTE_TXN_DIR="/var/lib/sonic-operator-txn"
# Host recovery journal. The rollback watchdog (install_watchdog.sh) names it
# in its recovery configuration, and an agent started while that
# configuration is installed must run with -host-journal-dir
# ${REMOTE_HOST_JOURNAL_DIR}, so that both use the same journals. It is
# created and mounted always.
REMOTE_HOST_JOURNAL_DIR="/var/lib/sonic-operator-host-journal"
# The switchlet's credentials (--switchlet-credentials-dir, default
# /var/lib/sonic-operator/switchlet) must survive a replacement of the agent
# container, so they live on the host, mounted at the same path. /var/lib is
# in the overlay of the running SONiC image: they do not carry over to
# another image.
REMOTE_STATE_DIR="/var/lib/sonic-operator"
# The switchlet's record of the Reboot requests it started
# (--switchlet-command-record-dir, default
# /host/sonic-operator-switchlet-commands). It lives on /host, the partition
# that holds every installed SONiC image, so that it is the same record
# whichever image boots, and is mounted at the same path. Without the mount
# it would be lost with the container on every redeploy; the switchlet then
# creates a new record and refuses every Reboot issued before it plus an
# hour, so no Reboot id runs twice, but none issued before runs either.
# The directory is created and mounted always; the VLAB switchlet scenarios
# (test/vlab/switchlet.sh) restart the agent of one switch as switchlet.
REMOTE_RECORD_DIR="/host/sonic-operator-switchlet-commands"
# Host units (-host-unit-dir ${REMOTE_HOST_UNIT_DIR}): the agent runs the
# switch's programs its image lacks (sonic-cfggen, python3, chronyd, chronyc,
# ntpq, the ip writes of eth0) on the host as systemd transient units, with
# their stdin and output files here. With the flag the directory is mounted,
# and so are the host files the host write path reads and writes directly
# (HOST_UNIT_MOUNTS, those that exist on the switch).
REMOTE_HOST_UNIT_DIR="/var/lib/sonic-operator-host-units"

# Extra agent flags. The default lets the operator write network configuration;
# set AGENT_ARGS="" for a read-only agent.
AGENT_ARGS="${AGENT_ARGS--read-only=false -allow-network-config -network-journal-dir ${REMOTE_JOURNAL_DIR}}"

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

# ---- TLS MATERIAL ----
new_key_and_csr() { # name, common name
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=$2" \
    -keyout "${TLS_DIR}/$1.key" -out "${TLS_DIR}/$1.csr" 2>/dev/null
}
sign() { # name, extensions
  printf '%s\n' "$2" > "${TLS_DIR}/$1.ext"
  openssl x509 -req -in "${TLS_DIR}/$1.csr" -CA "${TLS_DIR}/ca.crt" -CAkey "${TLS_DIR}/ca.key" \
    -CAcreateserial -days 30 -extfile "${TLS_DIR}/$1.ext" -out "${TLS_DIR}/$1.crt" 2>/dev/null
}
(
  umask 077
  mkdir -p "${TLS_DIR}"
  if [ ! -f "${TLS_DIR}/ca.crt" ] || ! openssl x509 -checkend 86400 -noout -in "${TLS_DIR}/ca.crt" > /dev/null; then
    echo "Creating lab CA and operator client certificate in ${TLS_DIR}..."
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 30 -subj "/CN=clos-lab-ca" \
      -keyout "${TLS_DIR}/ca.key" -out "${TLS_DIR}/ca.crt" 2>/dev/null
    new_key_and_csr client sonic-operator
    sign client "extendedKeyUsage=clientAuth"
  fi
  # The switch addresses can change between deployments, so the server
  # certificate is issued again every time.
  new_key_and_csr server "${TLS_SERVER_NAME}"
  sign server "subjectAltName=DNS:${TLS_SERVER_NAME}$(printf ',IP:%s' "${SWITCH_IPS[@]}")
extendedKeyUsage=serverAuth"
)

# ---- BUILD IMAGE ----
echo "Building image ${IMAGE_SPEC} from project root ${PROJECT_ROOT}..."
docker build -f "${PROJECT_ROOT}/Dockerfile" \
  --target sonic-agent \
  -t "${IMAGE_SPEC}" \
  "${PROJECT_ROOT}"

echo "Saving image to temporary archive ${IMAGE_ARCHIVE}..."
docker save "${IMAGE_SPEC}" -o "${IMAGE_ARCHIVE}"

# ---- DEPLOY TO VMS ----
echo "Deploying agent to SONiC nodes..."
for h in "${SWITCH_IPS[@]}"; do
  echo "Deploying to node ${h}..."

  # Copy the image archive
  sshpass -p 'admin' scp -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null "${IMAGE_ARCHIVE}" "admin@${h}:/tmp/image.tar"

  # Install the TLS material root-only; the agent rejects anything laxer.
  tar -C "${TLS_DIR}" -cf - ca.crt server.crt server.key |
    sshpass -p 'admin' ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null "admin@${h}" \
      "sudo install -d -m 0700 -o root -g root ${REMOTE_TLS_DIR} ${REMOTE_JOURNAL_DIR} ${REMOTE_TXN_DIR} ${REMOTE_HOST_JOURNAL_DIR} ${REMOTE_STATE_DIR} ${REMOTE_RECORD_DIR} ${REMOTE_HOST_UNIT_DIR} && sudo tar -C ${REMOTE_TLS_DIR} --no-same-owner -xf - && sudo sh -c 'chown root:root ${REMOTE_TLS_DIR}/* && chmod 0600 ${REMOTE_TLS_DIR}/*'"

  # Execute remote commands to load image and restart container.
  # Pass variables as arguments to the remote script for safety and clarity.
  # ssh joins its arguments into one remote command line, so each argument is
  # quoted; otherwise AGENT_ARGS would be split into separate arguments.
  sshpass -p 'admin' ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null "admin@${h}" "bash -s -- $(printf '%q ' "${CONTAINER_NAME}" "${IMAGE_SPEC}" "${REMOTE_TLS_DIR}" "${REMOTE_JOURNAL_DIR}" "${AGENT_ARGS}" "${REMOTE_TXN_DIR}" "${REMOTE_HOST_JOURNAL_DIR}" "${REMOTE_STATE_DIR}" "${REMOTE_RECORD_DIR}")" <<'EOF'
    set -eux

    REMOTE_CONTAINER_NAME="$1"
    REMOTE_IMAGE_SPEC="$2"
    TLS_DIR="$3"
    JOURNAL_DIR="$4"
    AGENT_ARGS="$5"
    TXN_DIR="$6"
    HOST_JOURNAL_DIR="$7"
    STATE_DIR="$8"
    RECORD_DIR="$9"

    echo "Loading docker image on remote host..."
    docker load < /tmp/image.tar
    rm -f /tmp/image.tar

    echo "Stopping and removing old container '${REMOTE_CONTAINER_NAME}' if it exists..."
    docker rm -f "${REMOTE_CONTAINER_NAME}" || true

    echo "Starting new container '${REMOTE_CONTAINER_NAME}' with image '${REMOTE_IMAGE_SPEC}'..."
    # /etc/sonic is mounted read-only so the agent can report the SONiC
    # version from sonic_version.yml and read the saved config_db.json.
    # The host write path writes /etc/sonic itself only for management and
    # SNMP (a new file renamed over the old one, so a mount of the single
    # file does not do); with it read-only the agent refuses those changes,
    # naming /etc/sonic, before anything is written. NTP writes /etc/chrony.
    # /usr/share/sonic/device is mounted read-only for port breakout, which
    # reads the platform's platform.json and hwsku.json.
    # The Docker socket only for an agent with SONiC container access.
    DOCKER_SOCKET_MOUNT=""
    case " ${AGENT_ARGS} " in
    *" -sonic-container-socket "* | *" --sonic-container-socket "*) DOCKER_SOCKET_MOUNT="-v /var/run/docker.sock:/var/run/docker.sock" ;;
    esac
    # Host units: their directory and the host files of the host write path.
    HOST_UNIT_MOUNTS=""
    case " ${AGENT_ARGS} " in
    *" -host-unit-dir "* | *" --host-unit-dir "*)
      for m in /var/lib/sonic-operator-host-units:rw /etc/chrony:rw /etc/network:rw /etc/systemd/system/interfaces-config.service.d:rw \
        /usr/share/sonic/templates:ro /usr/bin/chrony-config.sh:ro /usr/local/sbin/chronyd-starter.sh:ro /usr/sbin/chronyd:ro /usr/bin/interfaces-config.sh:ro; do
        if [ -e "${m%:*}" ]; then HOST_UNIT_MOUNTS="${HOST_UNIT_MOUNTS} -v ${m%:*}:${m}"; fi
      done
      ;;
    esac
    # shellcheck disable=SC2086 # AGENT_ARGS is a list of flags
    docker run -d --user 0 ${DOCKER_SOCKET_MOUNT} ${HOST_UNIT_MOUNTS} \
      --name "${REMOTE_CONTAINER_NAME}" \
      --entrypoint /switch-agent-server \
      --network host \
      --restart unless-stopped \
      -v /var/run/dbus:/var/run/dbus:rw \
      -v /etc/sonic:/etc/sonic:ro \
      -v /usr/share/sonic/device:/usr/share/sonic/device:ro \
      -v "${TLS_DIR}:${TLS_DIR}:ro" \
      -v "${JOURNAL_DIR}:${JOURNAL_DIR}:rw" \
      -v "${TXN_DIR}:${TXN_DIR}:rw" \
      -v "${HOST_JOURNAL_DIR}:${HOST_JOURNAL_DIR}:rw" \
      -v "${STATE_DIR}:${STATE_DIR}:rw" \
      -v "${RECORD_DIR}:${RECORD_DIR}:rw" \
      "${REMOTE_IMAGE_SPEC}" \
      -port 57400 \
      -bind-address 0.0.0.0 \
      -tls-cert-file "${TLS_DIR}/server.crt" \
      -tls-key-file "${TLS_DIR}/server.key" \
      -tls-client-ca-file "${TLS_DIR}/ca.crt" \
      ${AGENT_ARGS}

    # A wrong flag or certificate makes the agent exit straight away.
    sleep 3
    if [ "$(docker inspect -f '{{.State.Running}}' "${REMOTE_CONTAINER_NAME}")" != "true" ]; then
      docker logs --tail 20 "${REMOTE_CONTAINER_NAME}"
      exit 1
    fi
EOF
done

echo "Redeployment script finished successfully."
