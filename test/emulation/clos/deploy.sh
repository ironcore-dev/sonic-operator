#!/bin/bash

# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

set -eu

# Parse command line arguments
E2E_CLUSTER=""
while [[ $# -gt 0 ]]; do
  case $1 in
    --e2e)
      E2E_CLUSTER="$2"
      shift 2
      ;;
    *)
      echo "Unknown option: $1"
      echo "Usage: $0 [--e2e CLUSTER_NAME]"
      exit 1
      ;;
  esac
done

# Setup Kind cluster for e2e tests if it does not exist
if [ -n "$E2E_CLUSTER" ]; then
  KIND_CLUSTER="$E2E_CLUSTER"
else
  KIND_CLUSTER="clos-lab-kind"
fi
# Setup Kind cluster for e2e tests if it does not exist (skip if in e2e mode)
if [ -z "$E2E_CLUSTER" ]; then
  echo "Setting up Kind cluster for tests..."
  if ! command -v kind &> /dev/null; then
      echo "Kind is not installed. Please install Kind manually."
      exit 1
  fi

  if kind get clusters 2>/dev/null | grep -q "^${KIND_CLUSTER}$"; then
      echo "Kind cluster '${KIND_CLUSTER}' already exists. Skipping creation."
  else
      echo "Creating Kind cluster '${KIND_CLUSTER}'..."
      kind create cluster --name "${KIND_CLUSTER}"
  fi
fi

SCRIPT_DIR=$(readlink -f "$(dirname "$0")")

# Build the SONiC image (unless the local registry already has it) and work out
# where the cluster reaches that registry.
"${SCRIPT_DIR}/build_sonic_image.sh"
REGISTRY_NAME="${REGISTRY_NAME:-clos-lab-registry}"
REGISTRY="$(docker inspect -f '{{(index .NetworkSettings.Networks "kind").IPAddress}}' "${REGISTRY_NAME}"):5000"

# Go to git repo root
pushd "$(git rev-parse --show-toplevel)" || exit 1

echo "Installing CRDs..."
make install
# Return to original directory
popd || exit 1

# Helm only gets a terminal when there is one, so the script also runs from CI
# and other non-interactive callers.
HELM_TTY=""
if [ -t 0 ] && [ -t 1 ]; then
  HELM_TTY="-ti"
fi
HELM="docker run --network host ${HELM_TTY} --rm -v $(pwd):/apps -w /apps \
    -v $HOME/.kube:/root/.kube -v $HOME/.helm:/root/.helm \
    -v $HOME/.config/helm:/root/.config/helm \
    -v $HOME/.cache/helm:/root/.cache/helm \
    alpine/helm:3.12.3"

# The topology to deploy, relative to this directory. clos-small.clab.yml has
# one spine and one leaf for hosts with less memory.
CLOS_TOPOLOGY="${CLOS_TOPOLOGY:-clos.clab.yml}"
if [ ! -f "${SCRIPT_DIR}/${CLOS_TOPOLOGY}" ]; then
  echo "Topology ${SCRIPT_DIR}/${CLOS_TOPOLOGY} does not exist."
  exit 1
fi

CLABVERTER="sudo docker run --user $(id -u) -v ${SCRIPT_DIR}:/clabernetes/work --rm  ghcr.io/srl-labs/clabernetes/clabverter"

$HELM upgrade --install --create-namespace --namespace c9s \
    clabernetes oci://ghcr.io/srl-labs/clabernetes/clabernetes

kubectl apply -f https://kube-vip.io/manifests/rbac.yaml
kubectl apply -f https://raw.githubusercontent.com/kube-vip/kube-vip-cloud-provider/main/manifest/kube-vip-cloud-controller.yaml
# The load-balancer range must sit inside the kind Docker network, whose subnet
# depends on which networks already exist on the host.
KIND_SUBNET=$(docker network inspect kind --format '{{range .IPAM.Config}}{{println .Subnet}}{{end}}' | grep -E '^[0-9]+\.' | head -n1)
KIND_PREFIX=$(echo "$KIND_SUBNET" | cut -d. -f1-2)
kubectl create configmap --namespace kube-system kubevip \
  --from-literal range-global="${KIND_PREFIX}.1.10-${KIND_PREFIX}.1.250" || true

#set up the kube-vip CLI
# The unauthenticated GitHub API is rate limited and then answers with an
# error object instead of the release list, so fall back to a known release.
KVVERSION="${KVVERSION:-$(curl -sL https://api.github.com/repos/kube-vip/kube-vip/releases | \
  jq -r 'if type == "array" and length > 0 then .[0].name else empty end' 2>/dev/null || true)}"
if [ -z "${KVVERSION}" ]; then
  KVVERSION="v1.3.2"
  echo "Could not read the latest kube-vip release from the GitHub API; using ${KVVERSION}."
fi
KUBEVIP="docker run --network host \
  --rm ghcr.io/kube-vip/kube-vip:$KVVERSION"
#install kube-vip load balancer daemonset in ARP mode
$KUBEVIP manifest daemonset --services --inCluster --arp --interface eth0 | \
kubectl apply -f -


echo "Checking for configuration changes..."
# The launchers pull the SONiC image straight from the local registry:
#  - the registry is plain HTTP, which the cluster node itself refuses, so the
#    node-side pull-through is turned off;
#  - Clabernetes configures the launchers' Docker with the "vfs" storage driver,
#    which keeps several full copies of every image (about 8 GB per switch
#    instead of 3 GB), so they get a daemon config that uses overlay2.
kubectl create namespace c9s-clos --dry-run=client -o yaml | kubectl apply -f -
kubectl create secret generic launcher-docker-daemon --namespace c9s-clos \
  --from-literal=daemon.json="{\"storage-driver\":\"overlay2\",\"insecure-registries\":[\"${REGISTRY}\"]}" \
  --dry-run=client -o yaml | kubectl apply -f -

CONFIG=$($CLABVERTER --topologyFile "${CLOS_TOPOLOGY}" --stdout --naming non-prefixed --insecureRegistries "${REGISTRY}" | sed \
  -e "s#image: vrnetlab/sonic_sonic-vs:#image: ${REGISTRY}/vrnetlab/sonic_sonic-vs:#" \
  -e "s#^  imagePull:\$#  imagePull:\n    pullThroughOverride: never\n    dockerDaemonConfig: launcher-docker-daemon#")

if echo "$CONFIG" | kubectl diff -f - > /dev/null 2>&1; then
  echo "No changes detected, skipping apply and wait"
else
  echo "Changes detected, applying configuration..."
  echo "$CONFIG" | kubectl apply -f -
  
  # Wait for services to be ready
  echo "Waiting for services to be ready..."
  # The helm upgrade may still be replacing the clabernetes pods; let that finish
  # so the wait below does not trip over a pod that is being deleted.
  kubectl rollout status --namespace c9s deployment --timeout=300s
  kubectl wait --namespace c9s --for=condition=ready --timeout=300s pods --all
  # Clabernetes creates the launcher pods some time after the Topology is
  # applied. "kubectl wait pods --all" fails at once with "no matching
  # resources found" while there is no pod yet, and would return early if only
  # some exist, so first wait until there is one pod for every topology node.
  EXPECTED_PODS=$(grep -cE '^[[:space:]]+kind:' "${SCRIPT_DIR}/${CLOS_TOPOLOGY}")
  POD_DEADLINE=$(( $(date +%s) + 300 ))
  until PODS=$(kubectl get pods --namespace c9s-clos --no-headers 2>/dev/null | wc -l) && [ "${PODS}" -ge "${EXPECTED_PODS}" ]; do
    if [ "$(date +%s)" -ge "${POD_DEADLINE}" ]; then
      echo "Timed out waiting for ${EXPECTED_PODS} launcher pods in c9s-clos (found ${PODS})."
      kubectl get pods,deployments --namespace c9s-clos || true
      exit 1
    fi
    echo "Waiting for launcher pods (${PODS}/${EXPECTED_PODS})..."
    sleep 5
  done
  kubectl wait --namespace c9s-clos --for=condition=ready --timeout=300s pods --all


  # Run script on each sonic node
  echo "Provisioning SONiC nodes..."
  for service in $(kubectl get -n c9s-clos svc -o jsonpath='{.items[*].metadata.name}' 2>/dev/null | tr ' ' '\n' | grep '^sonic-' | grep -v '\-vx$'); do
      until IP=$(kubectl get svc "$service" -n c9s-clos -o jsonpath='{.status.loadBalancer.ingress[0].ip}') && [ -n "$IP" ]; do
        echo "Waiting for external IP..."
        sleep 1
      done
      
    h=$(kubectl get -n c9s-clos svc "$service" -o jsonpath='{.status.loadBalancer.ingress[0].ip}' 2>/dev/null)
    if [ ! -z "$h" ]; then
      echo "Running init_setup.sh on $h"
      max_attempts=60 # 60 attempts with 10 seconds sleep = 10 minutes total wait time
      attempt=1
      while [ $attempt -le $max_attempts ]; do
        if sshpass -p 'admin' ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null admin@"$h" 'bash -s' < "${SCRIPT_DIR}/init_setup.sh"; then
          echo "Successfully provisioned $h"
          break
        else
          if [ $attempt -lt $max_attempts ]; then
            echo "Provisioning attempt $attempt of $max_attempts failed for $h. Retrying in 10 seconds..."
            sleep 10
          else
            echo "Failed to provision $h after $max_attempts attempts"
          fi
        fi
        ((attempt++))
      done
    fi
  done

  # Build the agent from this checkout and start it on every switch with the
  # lab's TLS material.
  "${SCRIPT_DIR}/redeploy_agent.sh"

fi


echo ""
echo "=========================================="
echo "SONiC Lab Topology - External IPs"
echo "=========================================="
for service in $(kubectl get -n c9s-clos svc -o jsonpath='{.items[*].metadata.name}' 2>/dev/null | tr ' ' '\n'| grep -v '\-vx$'); do
  ip=$(kubectl get -n c9s-clos svc "$service" -o jsonpath='{.status.loadBalancer.ingress[0].ip}' 2>/dev/null)
  if [ -n "$ip" ]; then
    echo "$service -> $ip"

    if [[ "$service" == *sonic* ]]; then
      cat <<EOF | kubectl apply -f -
      apiVersion: sonic.k8c.io/v1alpha1
      kind: Switch
      metadata:
        labels:
          app.kubernetes.io/name: sonic-operator
          app.kubernetes.io/managed-by: kustomize
        name: $service
        namespace: c9s-clos    
      spec:
        management:
          host: $ip
          port: "57400"
          credentials:
            name: switchcredentials-sample
        macAddress: "aa:bb:cc:dd:ee:ff"
EOF
    fi
  fi
  
done

echo ""
echo "The agents require mutual TLS. Run the operator with:"
echo "  export SONIC_AGENT_TLS_CERT_FILE=${SCRIPT_DIR}/.lab-tls/client.crt"
echo "  export SONIC_AGENT_TLS_KEY_FILE=${SCRIPT_DIR}/.lab-tls/client.key"
echo "  export SONIC_AGENT_TLS_CA_FILE=${SCRIPT_DIR}/.lab-tls/ca.crt"
echo "  export SONIC_AGENT_TLS_SERVER_NAME=sonic-agent"

echo ""
echo "Script ended successfully"
