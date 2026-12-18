#!/usr/bin/env bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Collects logs and object state from the lab into VLAB_ARTIFACTS_DIR. Every
# step is best effort, so this can run after any failure.

set -uo pipefail

# shellcheck source=test/vlab/lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/lib.sh"

out="${VLAB_ARTIFACTS_DIR}"
mkdir -p "${out}/switches" "${out}/cluster"
vlab::log "collecting artifacts into ${out}"

[[ -f "${VLAB_MANAGER_LOG}" ]] && cp "${VLAB_MANAGER_LOG}" "${out}/manager.log"
[[ -f "${VLAB_APPROVER_LOG}" ]] && cp "${VLAB_APPROVER_LOG}" "${out}/approver.log"

if ! vlab::cluster_exists; then
  vlab::log "kind cluster ${VLAB_KIND_CLUSTER} does not exist; only the manager log was collected"
  exit 0
fi

# Every object of the operator's API groups.
kubectl get crd -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null |
  grep '\.sonic\.k8c\.io$' | while read -r crd; do
  kubectl get "${crd}" -A -o yaml >"${out}/${crd}.yaml" 2>&1
done
kubectl get switches -o wide >"${out}/switches.txt" 2>&1
kubectl get events -A --sort-by=.lastTimestamp >"${out}/cluster/events.txt" 2>&1
kubectl get pods,svc -A -o wide >"${out}/cluster/pods-services.txt" 2>&1
kubectl get topologies.clabernetes.containerlab.dev -n "${VLAB_NAMESPACE}" -o yaml >"${out}/cluster/topology.yaml" 2>&1
# Switch enrollment and access (VLAB_ENROLLMENT=1). CertificateSigningRequests
# hold requests and issued certificates, which are public; the join token
# Secrets in sonic-enrollment hold hashes, and are not collected anyway.
kubectl get csr -o wide >"${out}/cluster/csr.txt" 2>&1
kubectl get leases,roles,rolebindings -n sonic-switches -o yaml >"${out}/cluster/switch-access.yaml" 2>&1
kubectl get clusterroles,clusterrolebindings -l app.kubernetes.io/component=switch-access -o yaml >"${out}/cluster/switch-renewal-access.yaml" 2>&1

while read -r sw; do
  [[ -n "${sw}" ]] || continue
  dir="${out}/switches/${sw}"
  mkdir -p "${dir}"
  # The launcher log holds the VM's boot output.
  kubectl logs -n "${VLAB_NAMESPACE}" "deployment/${sw}" --all-containers --tail=2000 >"${dir}/launcher.log" 2>&1
  ip="$(vlab::switch_ip "${sw}")"
  [[ -n "${ip}" ]] || continue
  vlab::ssh "${ip}" "docker logs --tail 2000 ${VLAB_AGENT_CONTAINER}" >"${dir}/agent.log" 2>&1
  vlab::ssh "${ip}" "docker ps -a" >"${dir}/docker-ps.txt" 2>&1
  vlab::ssh "${ip}" "show version" >"${dir}/version.txt" 2>&1
  vlab::ssh "${ip}" "show interfaces status" >"${dir}/interfaces.txt" 2>&1
  vlab::ssh "${ip}" "sudo sonic-cfggen -d --print-data" >"${dir}/config_db.json" 2>&1
done < <(vlab::switch_services)

exit 0
