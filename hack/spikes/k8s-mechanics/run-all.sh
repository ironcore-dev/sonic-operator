#!/bin/bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# run-all.sh: create the kind cluster "switchlet-spike", run every experiment,
# write one log per experiment to .work/, and delete the cluster again (also
# on failure). KEEP_CLUSTER=1 keeps it for poking around afterwards.
#
# 04-watch-revocation.sh restarts kube-apiserver twice, so it runs last.
# Total runtime is about 20 minutes, most of it in 04.

set -uo pipefail
DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" &>/dev/null && pwd)"
WORK="${DIR}/.work"
mkdir -p "${WORK}"

cleanup() {
  if [[ "${KEEP_CLUSTER:-0}" != "1" ]]; then
    "${DIR}/cluster.sh" down
  fi
}
trap cleanup EXIT

"${DIR}/cluster.sh" up || exit 1

rc=0
for s in 01-rbac-resourcenames 02-csr-signing 03-csr-renewal 05-authenticated-baseline 06-apf-flowschema 04-watch-revocation; do
  echo ">>> ${s}"
  "${DIR}/${s}.sh" >"${WORK}/${s}.log" 2>&1 || {
    echo "!!! ${s} failed, see ${WORK}/${s}.log"
    rc=1
  }
done
k8s_version="$(kubectl --kubeconfig "${WORK}/admin.kubeconfig" version -o yaml 2>/dev/null | grep gitVersion | tail -1)"
echo "server ${k8s_version}, kind $(kind version)"
exit "${rc}"
