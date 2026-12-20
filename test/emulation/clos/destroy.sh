#!/bin/bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

set -eu

echo "Starting destruction of SONiC lab infrastructure..."

# Delete the c9s-clos namespace (contains all topology resources)
echo "Deleting c9s-clos namespace..."
kubectl delete namespace c9s-clos --ignore-not-found=true
sleep 10

# Delete the c9s namespace (contains clabernetes)
echo "Deleting c9s namespace..."
kubectl delete namespace c9s --ignore-not-found=true
sleep 10

# Remove kube-vip configmap
echo "Removing kube-vip configmap..."
kubectl delete configmap -n kube-system kubevip --ignore-not-found=true

# Remove kube-vip daemonset
echo "Removing kube-vip daemonset..."
kubectl delete daemonset -n kube-system kube-vip-ds --ignore-not-found=true

# Remove kube-vip cloud controller
echo "Removing kube-vip cloud controller deployment..."
kubectl delete deployment -n kube-vip kube-vip-cloud-provider --ignore-not-found=true

# Remove kube-vip namespace if empty
echo "Cleaning up kube-vip namespace..."
kubectl delete namespace kube-vip --ignore-not-found=true

# Remove RBAC resources for kube-vip
echo "Removing kube-vip RBAC resources..."
kubectl delete clusterrole system:kube-vip-role --ignore-not-found=true
kubectl delete clusterrole system:kube-vip-cloud-controller-role --ignore-not-found=true
kubectl delete clusterrolebinding system:kube-vip-binding --ignore-not-found=true
kubectl delete clusterrolebinding system:kube-vip-cloud-controller-binding --ignore-not-found=true
kubectl delete serviceaccount -n kube-system kube-vip --ignore-not-found=true
kubectl delete serviceaccount -n kube-vip kube-vip-cloud-controller --ignore-not-found=true

echo "Destruction complete!"
echo "All SONiC lab resources have been removed."

# Cleanup Kind cluster used for e2e tests
KIND_CLUSTER="clos-lab-kind"
echo "Tearing down Kind cluster '${KIND_CLUSTER}'..."
if command -v kind &> /dev/null; then
    kind delete cluster --name "${KIND_CLUSTER}" 2>/dev/null || true
else
    echo "Kind is not installed, skipping cluster cleanup."
fi

# Remove the local SONiC image registry with its storage volume, and the lab's
# TLS material. The image build cache (~/.cache/sonic-operator-lab) stays, so
# the next deploy does not download SONiC again.
docker rm -f -v "${REGISTRY_NAME:-clos-lab-registry}" > /dev/null 2>&1 || true
rm -rf "$(readlink -f "$(dirname "$0")")/.lab-tls"
