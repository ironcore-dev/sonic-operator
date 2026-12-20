#!/bin/bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# cluster.sh up|down: create or delete the kind cluster "switchlet-spike".
# The admin kubeconfig is written to .work/admin.kubeconfig, never to ~/.kube.

set -euo pipefail
source "$(dirname -- "${BASH_SOURCE[0]}")/lib.sh"

case "${1:-}" in
up)
  if kind get clusters 2>/dev/null | grep -qx "${CLUSTER_NAME}"; then
    kind export kubeconfig --name "${CLUSTER_NAME}" --kubeconfig "${KUBECONFIG}"
  else
    kind create cluster --name "${CLUSTER_NAME}" --kubeconfig "${KUBECONFIG}" --wait 120s
  fi
  ;;
down)
  kind delete cluster --name "${CLUSTER_NAME}" --kubeconfig "${KUBECONFIG}"
  rm -f "${KUBECONFIG}"
  ;;
*)
  echo "usage: $0 up|down" >&2
  exit 2
  ;;
esac
