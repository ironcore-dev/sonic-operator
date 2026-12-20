# Kubernetes mechanics spike (issue #52)

Rerunnable experiments behind [docs/design/spikes/k8s-mechanics.md](../../../docs/design/spikes/k8s-mechanics.md).
They check the Kubernetes behaviours the switchlet design relies on, on a throwaway kind cluster.

Requirements: `kind`, `docker`, `kubectl`, `curl` (with HTTP/2), `openssl`.

```sh
hack/spikes/k8s-mechanics/run-all.sh          # about 20 minutes; creates and deletes the cluster
KEEP_CLUSTER=1 hack/spikes/k8s-mechanics/run-all.sh
```

Or step by step:

```sh
hack/spikes/k8s-mechanics/cluster.sh up
hack/spikes/k8s-mechanics/01-rbac-resourcenames.sh
hack/spikes/k8s-mechanics/02-csr-signing.sh
hack/spikes/k8s-mechanics/03-csr-renewal.sh
hack/spikes/k8s-mechanics/05-authenticated-baseline.sh
hack/spikes/k8s-mechanics/06-apf-flowschema.sh
hack/spikes/k8s-mechanics/04-watch-revocation.sh   # restarts kube-apiserver; PART_A=0 / PART_B=0 to split
hack/spikes/k8s-mechanics/cluster.sh down
```

| Script | Question |
| --- | --- |
| `01-rbac-resourcenames.sh` | `resourceNames` with `list`/`watch` and a `metadata.name` field selector, for a CR, a Secret and a Lease |
| `02-csr-signing.sh` | ServiceAccount-created `kube-apiserver-client` CSRs, `expirationSeconds`, approver permissions |
| `03-csr-renewal.sh` | Renewal with the current certificate; what the approver can check |
| `04-watch-revocation.sh` | What happens to an open watch when the RoleBinding is deleted |
| `05-authenticated-baseline.sh` | What a client in no group but `system:authenticated` can do |
| `06-apf-flowschema.sh` | A flow schema for group `sonic-operator:switches` |

The cluster is always named `switchlet-spike`. Its admin kubeconfig, all keys, certificates and logs are written to `.work/` (git-ignored); nothing touches `~/.kube/config`.
