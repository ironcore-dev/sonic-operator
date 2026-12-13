#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Enrollment happy path and approver checks against the manager and the CSR
# approver deployed from the shipped manifests on a throwaway kind cluster:
# ZTP bootstrap, enrollment, certificate, renewal under the fixed name,
# squat and RBAC-escape checks for the approver, revocation. It creates the
# cluster, builds and loads the manager image, and deletes both on exit
# (set KEEP=1 to keep them). ZTP runs through kubectl port-forward, not from
# a switch. Needs docker, kind, kubectl, jq, openssl and curl.
#
#   hack/kind-enrollment/run.sh
set -u
HERE=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
REPO=$(cd -- "$HERE/../.." && pwd)
CLUSTER=${CLUSTER:-sonic-enrollment}
IMG=sonic-operator:kind-enrollment
NODE_IMAGE=${NODE_IMAGE:-kindest/node:v1.34.0}
D=$(mktemp -d)
export KUBECONFIG=$D/kubeconfig
PF=
cleanup() {
  [ -n "$PF" ] && kill "$PF" 2>/dev/null
  if [ "${KEEP:-}" != 1 ]; then
    kind delete cluster --name "$CLUSTER"
    docker rmi "$IMG" >/dev/null 2>&1
    rm -rf "$D"
  else
    echo "kept cluster $CLUSTER, KUBECONFIG=$KUBECONFIG"
  fi
}
trap cleanup EXIT
kind create cluster --name "$CLUSTER" --kubeconfig "$KUBECONFIG" --image "$NODE_IMAGE" || exit 1
docker build --target manager -t "$IMG" "$REPO" >"$D/docker-build.log" 2>&1 || { echo "docker build failed"; tail "$D/docker-build.log"; exit 1; }
kind load docker-image "$IMG" --name "$CLUSTER" || exit 1
cd "$D"

PROV=http://127.0.0.1:18092
SW=kind-leaf-1
pass=0; fail=0
ok() { echo "PASS $*"; pass=$((pass+1)); }
ko() { echo "FAIL $*"; fail=$((fail+1)); }

kubectl kustomize "$HERE" | kubectl apply --server-side -f - >apply.log 2>&1 || { echo "apply failed"; tail apply.log; exit 1; }
kubectl -n sonic-operator-system rollout status deploy/sonic-operator-controller-manager --timeout=180s
kubectl -n sonic-operator-system rollout status deploy/sonic-operator-csr-approver --timeout=180s

kubectl -n sonic-operator-system port-forward deploy/sonic-operator-controller-manager 18092:8082 >pf.log 2>&1 &
PF=$!
sleep 3

cat <<EOF | kubectl apply -f -
apiVersion: sonic.k8c.io/v1alpha1
kind: Switch
metadata: {name: $SW}
spec:
  macAddress: "aa:bb:cc:00:01:01"
  serialNumber: "KIND-SERIAL-1"
  provisioningGeneration: 1
  ztp: {sourceAddress: "127.0.0.1"}
EOF

# Admission (item 10): an enrolling Switch whose identity would not fit the CN.
long=$(printf 'x%.0s' $(seq 43))
if out=$(printf 'apiVersion: sonic.k8c.io/v1alpha1\nkind: Switch\nmetadata: {name: %s}\nspec: {macAddress: "aa:bb:cc:00:01:02", provisioningGeneration: 1}\n' "$long" | kubectl apply --dry-run=server -f - 2>&1); then
  ko "43-character enrolling Switch name accepted"; else ok "43-character enrolling Switch name rejected: $(echo "$out" | tail -1 | cut -c1-120)"; fi

# Wait for the provisioning window, then fetch ZTP as the switch.
for i in $(seq 30); do
  code=$(curl -s "$PROV/ztp" -o ztp.sh -w '%{http_code}')
  [ "$code" = 200 ] && grep -q "base64 -d >" ztp.sh && break
  sleep 2
done
[ "$code" = 200 ] && ok "GET /ztp 200" || ko "GET /ztp $code: $(head -c 300 ztp.sh)"
b64=$(grep -o "printf '%s' '[^']*' | base64 -d >'[^']*sonic[^']*'" ztp.sh | head -1 | sed "s/printf '%s' '//; s/' | base64.*//")
echo "$b64" | base64 -d >bootstrap.json
jq '{switch,provisioningGeneration,username,group,enrollURL,certificateURL,renewalCertificateSigningRequest,apiServer}' bootstrap.json
TOKEN=$(jq -r .joinToken bootstrap.json); USERNAME=$(jq -r .username bootstrap.json); GROUP=$(jq -r .group bootstrap.json)
RENEW=$(jq -r .renewalCertificateSigningRequest bootstrap.json)
[ -n "$TOKEN" ] && [ "$TOKEN" != null ] && ok "bootstrap has a join token" || ko "no join token"
[ "$RENEW" = "sonic-switch-renewal-$SW" ] && ok "bootstrap names the renewal request $RENEW" || ko "renewal name '$RENEW'"

# Enroll.
rm -f sw.key; openssl ecparam -name prime256v1 -genkey -noout -out sw.key 2>/dev/null
openssl req -new -key sw.key -out sw.csr -subj "/O=$GROUP/CN=$USERNAME" 2>/dev/null
jq -n --arg s "$SW" --arg t "$TOKEN" --arg sn KIND-SERIAL-1 --arg m aa:bb:cc:00:01:01 --rawfile c sw.csr \
  '{switch:$s, token:$t, serialNumber:$sn, macAddress:$m, certificateSigningRequest:$c}' >enroll.json
code=$(curl -s -X POST -H 'Content-Type: application/json' --data-binary @enroll.json "$PROV/enroll" -o enroll.out -w '%{http_code}')
cat enroll.out; echo
[ "$code" = 201 ] && ok "POST /enroll 201" || ko "POST /enroll $code"
CSR=$(jq -r .certificateSigningRequestName enroll.out)
for i in $(seq 30); do
  curl -s "$PROV/enroll/certificate/$CSR" -o cert.json
  st=$(jq -r .status cert.json); [ "$st" = Issued ] && break; sleep 2
done
[ "$st" = Issued ] && ok "certificate issued for $CSR" || ko "certificate status $st: $(cat cert.json)"
jq -r .certificate cert.json >sw.crt
openssl x509 -in sw.crt -noout -subject

# A second redemption is refused; /ztp now serves the script without a bootstrap (item 6).
code=$(curl -s -X POST -H 'Content-Type: application/json' --data-binary @enroll.json "$PROV/enroll" -o /dev/null -w '%{http_code}')
[ "$code" = 200 ] && ok "identical retry answered with the same request ($code, by design)" || ko "identical retry: $code"
hdr=$(curl -s -D - "$PROV/ztp" -o ztp2.sh | tr -d '\r' | grep -i '^x-sonic-enrollment:' || true)
grep -q "base64 -d >'[^']*sonic" ztp2.sh && ko "ZTP after redemption still has a bootstrap" || ok "ZTP after redemption without bootstrap ($hdr)"

# Use the certificate against the API server.
SERVER=$(kubectl config view --minify -o jsonpath='{.clusters[0].cluster.server}')
kubectl config view --raw --minify -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' | base64 -d >ca.crt
mk() { local f=$1; rm -f $f
  KUBECONFIG=$f kubectl config set-cluster c --server="$SERVER" --certificate-authority=ca.crt --embed-certs >/dev/null
  KUBECONFIG=$f kubectl config set-credentials u --client-certificate="$2" --client-key="$3" --embed-certs >/dev/null
  KUBECONFIG=$f kubectl config set-context c --cluster=c --user=u >/dev/null
  KUBECONFIG=$f kubectl config use-context c >/dev/null; }
mk kc-sw sw.crt sw.key
who=$(KUBECONFIG=kc-sw kubectl auth whoami -o jsonpath='{.status.userInfo.username}' 2>&1)
[ "$who" = "$USERNAME" ] && ok "certificate authenticates as $who" || ko "whoami: $who"
for i in $(seq 15); do KUBECONFIG=kc-sw kubectl -n sonic-switches get lease $SW -o name >/dev/null 2>&1 && break; sleep 2; done
KUBECONFIG=kc-sw kubectl -n sonic-switches get lease $SW -o name >/dev/null 2>&1 && ok "switch reads its own Lease" || ko "switch cannot read its Lease"
KUBECONFIG=kc-sw kubectl get switches -o name 2>&1 | grep -qi forbidden && ok "switch cannot list Switches" || ko "switch can list Switches"
kubectl get clusterrole "$RENEW" -o jsonpath='{.rules}' && echo
kubectl get clusterrolebinding "$RENEW" -o jsonpath='{.subjects}' && echo

# Renewal (item 7): create under the fixed name, read back the certificate.
rm -f sw2.key; openssl ecparam -name prime256v1 -genkey -noout -out sw2.key 2>/dev/null
openssl req -new -key sw2.key -out sw2.csr -subj "/O=$GROUP/CN=$USERNAME" 2>/dev/null
mkrenew() { jq -n --arg n "$1" --arg r "$(base64 -w0 <sw2.csr)" \
  '{apiVersion:"certificates.k8s.io/v1",kind:"CertificateSigningRequest",metadata:{name:$n},spec:{request:$r,signerName:"kubernetes.io/kube-apiserver-client",usages:["digital signature","client auth"],expirationSeconds:86400}}'; }
KUBECONFIG=kc-sw kubectl get csr "$RENEW" 2>&1 | grep -qi notfound && ok "switch may look up its renewal request (not found yet)" || ko "renewal lookup before create"
mkrenew renew-$SW | KUBECONFIG=kc-sw kubectl create -f - >/dev/null 2>&1
mkrenew "$RENEW" | KUBECONFIG=kc-sw kubectl create -f - && ok "switch created $RENEW" || ko "switch could not create $RENEW"
for i in $(seq 30); do
  c=$(KUBECONFIG=kc-sw kubectl get csr "$RENEW" -o jsonpath='{.status.certificate}' 2>/dev/null); [ -n "$c" ] && break; sleep 2
done
[ -n "$c" ] && ok "switch read back its renewed certificate" || ko "no renewed certificate readable: $(KUBECONFIG=kc-sw kubectl get csr "$RENEW" 2>&1 | tail -1)"
echo "$c" | base64 -d >sw2.crt; openssl x509 -in sw2.crt -noout -subject -enddate
mk kc-sw2 sw2.crt sw2.key
who=$(KUBECONFIG=kc-sw2 kubectl auth whoami -o jsonpath='{.status.userInfo.username}' 2>&1)
[ "$who" = "$USERNAME" ] && ok "renewed certificate authenticates" || ko "renewed whoami: $who"
st=$(kubectl get csr renew-$SW -o jsonpath='{.status.conditions[*].type}' 2>&1)
case "$st" in *Denied*|*NotFound*|*"not found"*) ok "renewal under another name not approved ($st)";; *Approved*) ko "renewal under another name approved";; *) echo "renew-$SW: $st";; esac
KUBECONFIG=kc-sw kubectl get csr "$CSR" 2>&1 | grep -qi forbidden && ok "switch cannot read the enrollment request" || ko "switch reads the enrollment request"
KUBECONFIG=kc-sw kubectl get csr 2>&1 | grep -qi forbidden && ok "switch cannot list requests" || ko "switch lists requests"
KUBECONFIG=kc-sw kubectl delete csr "$RENEW" >/dev/null 2>&1 && ok "switch deleted its renewal request" || ko "switch cannot delete its renewal request"

# Fix round 1, item 2, and review round 3: a switch cannot squat another
# switch's renewal name, nor its own with another signer
# (switch_policy.yaml); the approver would delete such a squat as well.
OTHER=sonic-switch-renewal-other-switch
switchpolicy() { echo "$1" | grep -q "sonic-operator-switch-csr"; }
out=$(mkrenew "$OTHER" | KUBECONFIG=kc-sw kubectl create -f - 2>&1) \
  && ko "switch created $OTHER" || { switchpolicy "$out" && ok "switch cannot create another switch's renewal request" || ko "unexpected: $out"; }
out=$(jq -n --arg n "$RENEW" --arg r "$(base64 -w0 <sw2.csr)" \
  '{apiVersion:"certificates.k8s.io/v1",kind:"CertificateSigningRequest",metadata:{name:$n},spec:{request:$r,signerName:"example.com/squat",usages:["digital signature","server auth"]}}' \
  | KUBECONFIG=kc-sw kubectl create -f - 2>&1) \
  && ko "switch created $RENEW for example.com/squat" || { switchpolicy "$out" && ok "switch cannot squat its renewal name with another signer" || ko "unexpected: $out"; }
kubectl delete csr "$OTHER" "$RENEW" --ignore-not-found >/dev/null 2>&1
# A switch may change only what the switchlet writes on its Lease.
# (The switch holds get and update on it, not patch.)
out=$(KUBECONFIG=kc-sw kubectl -n sonic-switches get lease $SW -o json | jq '.metadata.finalizers=["example.com/hold"]' \
  | KUBECONFIG=kc-sw kubectl replace -f - 2>&1) \
  && ko "switch added a finalizer to its Lease" || { echo "$out" | grep -q "sonic-operator-switch-lease" && ok "switch cannot add a finalizer to its Lease" || ko "unexpected: $out"; }

# Fix round 1, item 3: the approver's ServiceAccount cannot write RBAC
# outside the per-switch renewal grants.
AS=--as=system:serviceaccount:sonic-operator-system:sonic-operator-csr-approver
policy() { echo "$1" | grep -q "sonic-operator-csr-approver-rbac"; }
out=$(kubectl create clusterrolebinding approver-escape-1 --clusterrole=sonic-operator-csr-approver --group=sonic-operator:switches $AS 2>&1) \
  && ko "approver bound its ClusterRole to the switch group" || { policy "$out" && ok "approver cannot bind its ClusterRole to the switch group" || ko "unexpected: $out"; }
out=$(kubectl create clusterrolebinding approver-escape-2 --clusterrole=sonic-operator-csr-approver --serviceaccount=sonic-operator-system:sonic-operator-controller-manager $AS 2>&1) \
  && ko "approver bound its ClusterRole to the manager" || { policy "$out" && ok "approver cannot bind its ClusterRole to the manager" || ko "unexpected: $out"; }
out=$(printf 'apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\nmetadata:\n  name: sonic-switch-renewal-x\n  labels: {rbac.authorization.k8s.io/aggregate-to-admin: "true"}\nrules:\n- apiGroups: [certificates.k8s.io]\n  resources: [certificatesigningrequests]\n  resourceNames: [sonic-switch-renewal-x]\n  verbs: [get]\n' | kubectl create $AS -f - 2>&1) \
  && ko "approver created an aggregated ClusterRole" || { policy "$out" && ok "approver cannot create an aggregated ClusterRole" || ko "unexpected: $out"; }
kubectl create clusterrole unrelated-r1 --verb=get --resource=pods >/dev/null
out=$(kubectl delete clusterrole unrelated-r1 $AS 2>&1) \
  && ko "approver deleted an unrelated ClusterRole" || { policy "$out" && ok "approver cannot delete an unrelated ClusterRole" || ko "unexpected: $out"; }
kubectl delete clusterrole unrelated-r1 >/dev/null
out=$(kubectl delete clusterrolebinding cluster-admin --dry-run=server $AS 2>&1) \
  && ko "approver may delete clusterrolebinding cluster-admin" || { policy "$out" && ok "approver cannot delete clusterrolebinding cluster-admin" || ko "unexpected: $out"; }

# Review round 2: the approver's namespaced RBAC writes and the metadata of
# what it writes are limited to the per-switch shape too.
out=$(kubectl -n sonic-switches create rolebinding approver-escape-3 --role=sonic-operator-switch-access --group=sonic-operator:switches $AS 2>&1) \
  && ko "approver bound its Role to the switch group" || { policy "$out" && ok "approver cannot bind its Role in sonic-switches to the switch group" || ko "unexpected: $out"; }
out=$(kubectl -n sonic-switches delete rolebinding sonic-operator-switch-access --dry-run=server $AS 2>&1) \
  && ko "approver may delete its own RoleBinding" || { policy "$out" && ok "approver cannot delete its own RoleBinding" || ko "unexpected: $out"; }
out=$(printf 'apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\nmetadata:\n  name: sonic-switch-renewal-x\n  labels: {sonic.k8c.io/switch: x, app.kubernetes.io/component: switch-access, app.kubernetes.io/managed-by: helm}\n  ownerReferences: [{apiVersion: sonic.k8c.io/v1alpha1, kind: Switch, name: x, uid: 00000000-0000-0000-0000-000000000001, controller: true}]\nrules:\n- apiGroups: [certificates.k8s.io]\n  resources: [certificatesigningrequests]\n  resourceNames: [sonic-switch-renewal-x]\n  verbs: [get]\n' | kubectl create --dry-run=server $AS -f - 2>&1) \
  && ko "approver created a ClusterRole managed by helm" || { policy "$out" && ok "approver cannot set foreign label values" || ko "unexpected: $out"; }
out=$(printf 'apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\nmetadata:\n  name: sonic-switch-renewal-x\n  finalizers: [example.com/hold]\n  labels: {sonic.k8c.io/switch: x, app.kubernetes.io/component: switch-access, app.kubernetes.io/managed-by: sonic-operator}\n  ownerReferences: [{apiVersion: sonic.k8c.io/v1alpha1, kind: Switch, name: x, uid: 00000000-0000-0000-0000-000000000001, controller: true}]\nrules:\n- apiGroups: [certificates.k8s.io]\n  resources: [certificatesigningrequests]\n  resourceNames: [sonic-switch-renewal-x]\n  verbs: [get]\n' | kubectl create --dry-run=server $AS -f - 2>&1) \
  && ko "approver created a ClusterRole with a finalizer" || { policy "$out" && ok "approver cannot set finalizers" || ko "unexpected: $out"; }
[ -n "$(kubectl -n sonic-switches get rolebinding -l sonic.k8c.io/switch=$SW -o name 2>/dev/null)" ] && ok "per-switch RoleBinding written through the policy" || ko "no per-switch RoleBinding"

# Review round 2: a status wipe is restored at once, without a spec change.
kubectl patch switch $SW --subresource=status --type=json -p '[{"op":"remove","path":"/status/enrollment"}]' >/dev/null 2>&1 || ko "status wipe failed"
for i in $(seq 15); do
  st=$(kubectl get switch $SW -o jsonpath='{.status.enrollment.windowOpenedAt}' 2>/dev/null); [ -n "$st" ] && break; sleep 1
done
[ -n "$st" ] && ok "wiped status.enrollment restored within ${i}s" || ko "wiped status.enrollment not restored"

# Review round 2: /ztp is rate limited with enrollment, and 429 says when to retry.
rl=; for i in $(seq 20); do
  h=$(curl -s -D - "$PROV/ztp" -o /dev/null | tr -d '\r')
  echo "$h" | head -1 | grep -q ' 429' && { rl=$(echo "$h" | grep -i '^retry-after:'); break; }
done
[ -n "$rl" ] && ok "GET /ztp rate limited ($rl)" || ko "GET /ztp not rate limited or no Retry-After"

# Revocation: delete the Switch; the bindings go.
kubectl delete switch $SW --wait=true >/dev/null
for i in $(seq 20); do kubectl get clusterrolebinding "$RENEW" >/dev/null 2>&1 || break; sleep 1; done
kubectl get clusterrolebinding "$RENEW" >/dev/null 2>&1 && ko "renewal binding left after deleting the Switch" || ok "renewal binding removed with the Switch"
[ -n "$(kubectl -n sonic-switches get rolebinding -l sonic.k8c.io/switch=$SW -o name 2>/dev/null)" ] && ko "RoleBinding left after deleting the Switch" || ok "RoleBinding removed with the Switch"
KUBECONFIG=kc-sw2 kubectl -n sonic-switches get lease $SW 2>&1 | grep -qi forbidden && ok "certificate of the deleted Switch is refused" || ko "deleted Switch's certificate still works"

echo "passed=$pass failed=$fail"
[ "$fail" = 0 ]
