#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Tears down everything up.sh created: stops the manager and runs the lab's
# destroy.sh, which deletes the kind cluster, the local image registry and the
# lab TLS material. The SONiC image build cache stays. Safe to run more than
# once and after a partial bring-up.

set -uo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/lib.sh"

vlab::stop_manager
vlab::stop_approver

if vlab::cluster_exists; then
  # destroy.sh deletes namespaces in the current kubectl context, so it only
  # runs while that is the lab cluster.
  command kubectl config use-context "${VLAB_KUBE_CONTEXT}" >/dev/null
  vlab::log "running ${VLAB_LAB_DIR}/destroy.sh"
  (cd "${VLAB_LAB_DIR}" && ./destroy.sh </dev/null) ||
    vlab::log "destroy.sh failed; check what is left with 'kind get clusters' and 'docker ps'"
else
  vlab::log "kind cluster ${VLAB_KIND_CLUSTER} does not exist; removing the registry and TLS material only"
  docker rm -f -v "${REGISTRY_NAME:-clos-lab-registry}" >/dev/null 2>&1 || true
  rm -rf "${VLAB_TLS_DIR}"
fi

rm -f "${VLAB_KUBECONFIG}" "${VLAB_MANAGER_SA_KUBECONFIG}" "${VLAB_APPROVER_KUBECONFIG}" "${VLAB_ENROLLMENT_ENV}"
vlab::log "lab is down"
