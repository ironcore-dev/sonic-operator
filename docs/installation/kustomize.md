# Install with Kustomize

The operator is installed from the kustomizations in this repository. There is
no Helm chart and no release bundle yet. This page installs the cluster side:
the manager, its CRDs, RBAC and namespaces. The agent on each switch is
installed separately; see [First switch](/installation/first-switch).

## Profiles

Each profile is one kustomization that you apply with one command.

| Profile | Command | What the manager does |
| --- | --- | --- |
| `observe-only` (default) | `kubectl apply --server-side -k config/install/observe-only` | Reads every switch it can reach and compiles each switch's `SwitchConfig`. Writes nothing to any switch. |
| `push-managed` | `kubectl apply --server-side -k config/install/push-managed` | As `observe-only`, and delivers each switch's `SwitchConfig` to its agent through the agent's transaction engine, for objects in `managementPolicy: Manage` of the network kinds. |

Both profiles install:

- `config/default`: the CRDs, the manager's ServiceAccount and RBAC, the
  manager Deployment `sonic-operator-controller-manager` in
  `sonic-operator-system`, its metrics Service (HTTPS, port 8443, token
  authentication) and the `ValidatingAdmissionPolicy` of
  `config/intent-products`;
- `config/switchconfig`: the namespace `sonic-switches` and the Role there
  with which the manager writes `SwitchConfig`s and per-switch Secrets.

They do not install `config/enrollment`, `config/switch-access` (the CSR
approver), `config/switchcommand-reboot` or `config/audit`. Push delivery needs
none of them: they belong to switch enrollment and the
[switchlet](/usage/switchlet), and to [SwitchCommand](/usage/switchcommand).

Both profiles change the manager of `config/default` the same way, apart from
its flags:

- the agent client certificate is mounted at
  `/etc/sonic-operator/agent-client-tls` and `SONIC_AGENT_TLS_CERT_FILE`,
  `SONIC_AGENT_TLS_KEY_FILE` and `SONIC_AGENT_TLS_CA_FILE` point at it (see
  [Certificates](#certificates)). The manager needs it in either profile: it
  reads from the agents over the same mutual TLS connection that it writes
  over. `SONIC_AGENT_TLS_SERVER_NAME` is not set, so the manager checks each
  agent's certificate against that switch's `spec.management.host`;
- the `control-kubeconfig` volume and `--bootstrap-control-kubeconfig-file`
  of `config/manager` are removed. They serve `injectControlKubeconfig` of
  generated ZTP scripts, a lab feature;
- resources: requests `cpu: 100m`, `memory: 256Mi`, limit `memory: 1Gi`, no
  CPU limit. These are not measured. The manager caches more than thirty
  kinds cluster-wide, so memory grows with the number of objects, and the
  128Mi limit of the kubebuilder scaffold leaves little room for that. Check
  `kubectl top pod -n sonic-operator-system` on your installation and adjust.

### Flags of `observe-only`

| Flag | Why |
| --- | --- |
| `--leader-elect` | One active manager. |
| `--health-probe-bind-address=:8081` | Liveness and readiness probes. |
| `--metrics-bind-address=:8443` | Metrics over HTTPS, as `config/default`. |
| `--observe-only=true` | The default, set explicitly: no device writes, no provisioning server. |
| `--enable-switchconfig-compiler` | Compiles each switch's objects into its `SwitchConfig` in `sonic-switches`. It writes nothing to a switch, so you can review what would be delivered before you enable delivery. |

### Flags of `push-managed`

| Flag | Why |
| --- | --- |
| `--leader-elect`, `--health-probe-bind-address=:8081`, `--metrics-bind-address=:8443` | As above. |
| `--observe-only=false` | Lifts the manager's global write guard. Each object still needs `managementPolicy: Manage`, and the agent's local write ceiling still applies. |
| `--allow-network-config` | The manager's write gate of the network kinds: ports, port channels, VLANs (in `Additive` and `Owned` policy), VRFs, L3 interfaces, static routes, BGP and BGP peers. Without it these kinds are not written, also not through the `SwitchConfig` (`Applied=False`, reason `WritesDisabled`). |
| `--enable-switchconfig-compiler` | Compiles the `SwitchConfig`; required by `--deliver-switchconfig`. |
| `--deliver-switchconfig` | Delivers each `SwitchConfig` generation to the switch's agent over the existing mTLS gRPC connection and reports `appliedGeneration`, `Configured`, `Running` and `Persisted`. The per-kind reconcilers of the delivered kinds then only observe. See [Resources](/concepts/resources#switchconfig). |
| `--switchconfig-recovery-on-switch` | Leaves recovery of the delivered kinds to the agent's transaction engine and its watchdog, and makes every delivery require the transaction engine: an agent without `--switchconfig-transactions` refuses the generation with `TRANSACTION_REQUIRED` and writes nothing. See [Recovery without the controller](/usage/agent#recovery-without-the-controller). |

Left off on purpose:

| Flag | Why it is off |
| --- | --- |
| `--switchconfig-ownership` | With it the agent deletes the configuration of objects a generation drops. Without it the agent never deletes: removing an object leaves its configuration on the switch. Turn it on only together with the agent's `--switchconfig-ownership-file`, after you have read [Ownership and deletes](/usage/agent#ownership-and-deletes). |
| `--enable-switchlet-delivery`, `--enable-enrollment` | The switchlet model, not push. See [Switchlet](/usage/switchlet). |
| `--allow-artifacts` | Agent and file lifecycle through `SwitchArtifact`. See [Site artifacts](/site-artifacts). |
| `--allow-frr-migration` | Changes the FRR management mode of a switch. The BGP kinds require `frrcfgd` already provisioned (unified mode); see [Network resources](/usage/network-resources). |
| `--allow-breakout` | Port breakout is not on the transaction engine yet (#158). |
| `--allow-host-config` | Management and system configuration (NTP, SNMP, the management interface). |
| `--allow-traffic-policy`, `--allow-redundancy`, `--allow-authoritative-vlans` | ACL/QoS/buffers, MLAG and EVPN/VXLAN, and authoritative VLANs are outside the first rollout. |
| `--switchconfig-staged-rollout`, `--enable-intent-compiler` | Fabric-wide rollout and the tenant intent layer. |
| `--http-server-address` | The provisioning server; see the [provisioning-server component](#optional-components). |

The agent applies only what both sides allow. For `push-managed` the agent
needs `--write-ceiling=base,network`, `--switchconfig-transactions` with its
journal directories and the rollback watchdog; see
[First switch](/installation/first-switch), step 2.

## Prerequisites

- Kubernetes 1.30 or later. `config/default` installs a
  `ValidatingAdmissionPolicy` (`admissionregistration.k8s.io/v1`), which is
  served from 1.30 on.
- `kubectl` with its built-in kustomize (kustomize v5; checked with kubectl
  1.34), and permission to create CRDs, ClusterRoles, namespaces and
  admission policies.
- The manager image. There is no release yet. Every push to `main` that
  changes more than documentation publishes
  `ghcr.io/kubermatic-labs/sonic-operator-controller-manager` with the tags
  `latest`, `main` and `sha-<short commit>` (`.github/workflows/publish-docker.yml`).
  The profiles use `latest`; pin a `sha-` tag before you install (below). If
  your cluster cannot pull from there, build and push the image yourself:
  `make docker-build docker-push IMG=<registry>/sonic-operator:<tag>`.
- The manager pod must reach every switch's `spec.management.host` on
  `spec.management.port` (the agent's gRPC port) over TCP. Nothing in these
  kustomizations restricts egress.
- `openssl` on the machine where you issue certificates. The CA and the
  switches' certificates are issued with it also when cert-manager issues the
  manager's.
- Optional: cert-manager, for the
  [agent-client-cert-manager component](#with-cert-manager); the Prometheus
  Operator, for the [prometheus component](#optional-components).

## Pin the image

With the `kustomize` binary (`make kustomize` installs it in `bin/`):

```sh
cd config/install/observe-only
kustomize edit set image \
  controller=ghcr.io/kubermatic-labs/sonic-operator-controller-manager:sha-<commit>
cd -
```

`push-managed` builds on `observe-only` and uses the same image. If you keep
your own overlay (see [Optional components](#optional-components)), set the
image there instead and leave the repository unchanged.

## Certificates

The manager connects to each agent over gRPC with mutual TLS:

| Certificate | Held by | Used for | Issued by |
| --- | --- | --- | --- |
| CA | You (offline), or the cluster for cert-manager | Signs the two below | `hack/agent-pki.sh ca` |
| Manager client certificate | Secret `sonic-operator-agent-client-tls` in `sonic-operator-system` | The manager's identity towards every agent; extended key usage client auth | `hack/agent-pki.sh manager`, or cert-manager |
| Agent server certificate, one per switch | The switch, `/etc/sonic-operator-agent/` | The agent's identity; extended key usage server auth; SAN = the switch's `spec.management.host` | `hack/agent-pki.sh switch` |
| CA bundle | ConfigMap `sonic-operator-agent-ca-bundle` (key `ca.crt`), and `ca.crt` on each switch | The manager verifies the agents with it; the agents verify the manager with it (`--tls-client-ca-file`) | You |

How the names are checked:

- The manager dials `spec.management.host:spec.management.port`. With
  `SONIC_AGENT_TLS_SERVER_NAME` unset (as in both profiles), it checks the
  agent's certificate against `spec.management.host`: an IP address must be
  an IP SAN, a name a DNS SAN. A certificate of one switch is therefore not
  accepted for another. If you set `SONIC_AGENT_TLS_SERVER_NAME`, every agent
  certificate must carry that one name instead, and every switch's
  certificate is accepted for every other switch; the lab does this, do not
  do it in production.
- The agent accepts any client certificate that its `--tls-client-ca-file`
  verifies for client authentication. It does not check the common name. A
  switch's own server certificate is not accepted as a client certificate,
  because it lacks the client auth usage. Use a CA for this purpose only.
- The trust stores contain only this CA: neither side uses the system roots.

### Without cert-manager

`hack/agent-pki.sh` creates keys with `umask 077`, never prints them, refuses a
directory inside a git work tree or one that others can read, and never
overwrites a file. Keep the directory on an encrypted disk or an offline
machine; the CA key signs certificates that every agent trusts.

```sh
PKI=~/sonic-pki            # outside any repository; created with mode 0700

hack/agent-pki.sh ca      "$PKI"
hack/agent-pki.sh manager "$PKI"
# One per switch. The address is spec.management.host, exactly as written.
hack/agent-pki.sh switch  "$PKI" bench-z9100 192.0.2.10
```

Lifetimes: `CA_DAYS` (default 1825) and `DAYS` (default 365), for example
`DAYS=90 hack/agent-pki.sh switch ...`.

Load the manager's certificate and the CA bundle into the cluster:

```sh
kubectl create namespace sonic-operator-system --dry-run=client -o yaml | kubectl apply -f -
kubectl -n sonic-operator-system create secret tls sonic-operator-agent-client-tls \
  --cert="$PKI/manager/tls.crt" --key="$PKI/manager/tls.key" \
  --dry-run=client -o yaml | kubectl apply -f -
kubectl -n sonic-operator-system create configmap sonic-operator-agent-ca-bundle \
  --from-file=ca.crt="$PKI/ca.crt" --dry-run=client -o yaml | kubectl apply -f -
```

The same commands replace the Secret and the ConfigMap later, at a rotation.
The manager pod does not start until both exist. The key is mounted with mode
0440 and group `65532`, the manager's group, and is not readable by others.

### With cert-manager

The component `config/install/components/agent-client-cert-manager` adds an
`Issuer` of type CA and a `Certificate` that cert-manager keeps in
`sonic-operator-agent-client-tls`: ECDSA P-256, client auth, 90 days, renewed
30 days before expiry with a new key. You still create the CA (it also signs
the agents' certificates) and give it to cert-manager:

```sh
hack/agent-pki.sh ca "$PKI"
kubectl create namespace sonic-operator-system --dry-run=client -o yaml | kubectl apply -f -
kubectl -n sonic-operator-system create secret tls sonic-operator-agent-ca \
  --cert="$PKI/ca.crt" --key="$PKI/ca.key" --dry-run=client -o yaml | kubectl apply -f -
kubectl -n sonic-operator-system create configmap sonic-operator-agent-ca-bundle \
  --from-file=ca.crt="$PKI/ca.crt" --dry-run=client -o yaml | kubectl apply -f -
```

Then include the component in your overlay (see
[Optional components](#optional-components)). Whoever can read the Secret
`sonic-operator-agent-ca` can create client certificates that every agent
accepts: restrict who may read Secrets in `sonic-operator-system`. The manager
reads its CA bundle from the ConfigMap, not from the `ca.crt` that
cert-manager writes into the Secret, so that a CA rotation can trust two CAs.

The agents' certificates are not issued by cert-manager in this setup: issue
them with `hack/agent-pki.sh switch`, which needs the CA key on the machine
where you run it.

### On the switch

Copy the three files of `$PKI/switches/<switch>/` to the switch, into a
directory that only root can read, and pass them to the agent:

| File | Mode | Agent flag |
| --- | --- | --- |
| `/etc/sonic-operator-agent/tls.crt` | `0600` | `--tls-cert-file` |
| `/etc/sonic-operator-agent/tls.key` | `0600` | `--tls-key-file` |
| `/etc/sonic-operator-agent/ca.crt` | `0600` | `--tls-client-ca-file` |

The directory is `0700`, owned by root. These are the paths of the agent unit
that `SwitchArtifact` installs ([Site artifacts](/site-artifacts)); the lab uses
another directory. The agent reads the files only at start.

```sh
# from the machine that holds $PKI; the key is never printed
tar -C "$PKI/switches/bench-z9100" -cf - tls.crt tls.key ca.crt |
  ssh admin@192.0.2.10 'sudo install -d -m 0700 -o root -g root /etc/sonic-operator-agent &&
    sudo tar -C /etc/sonic-operator-agent --no-same-owner -xf - &&
    sudo chown root:root /etc/sonic-operator-agent/* &&
    sudo chmod 0600 /etc/sonic-operator-agent/*'
```

### Rotation

- **Manager client certificate, without cert-manager.** Move
  `$PKI/manager` aside, run `hack/agent-pki.sh manager "$PKI"` and replace the
  Secret:

  ```sh
  kubectl -n sonic-operator-system create secret tls sonic-operator-agent-client-tls \
    --cert="$PKI/manager/tls.crt" --key="$PKI/manager/tls.key" \
    --dry-run=client -o yaml | kubectl apply -f -
  ```

  The kubelet updates the mounted files, usually within a minute or two. The
  manager notices the changed files and uses them for its next connection to
  each switch; no restart is needed.
- **Manager client certificate, with cert-manager.** Automatic. To renew now:
  `cmctl renew -n sonic-operator-system sonic-operator-agent-client`.
- **Agent server certificate.** Move `$PKI/switches/<switch>` aside, issue
  again, copy the files to the switch as above and restart the agent. The
  agent loads its certificate only at start. Restart it while no
  `SwitchConfig` generation is in flight
  (`kubectl get switchconfig -n sonic-switches <switch>` shows `Applied`
  equal to `Generation`): a restart during the confirm window rolls the
  generation back.
- **A changed management address.** The agent's certificate must name the new
  `spec.management.host`. Changing `spec.management` also changes the
  binding of every network object of the switch, which is then refused with
  `TargetChanged` ([Network resources](/usage/network-resources)). Plan
  addresses before you manage objects.
- **CA.** Create the new CA in a new directory. Put both CAs in the bundle
  (`cat new/ca.crt old/ca.crt > bundle.crt`), replace the ConfigMap and the
  `ca.crt` on every switch with the bundle, and restart the agents. Then
  issue the manager's and the agents' certificates from the new CA, roll
  them out, and finally remove the old CA from the bundle on both sides.
  With cert-manager, replace the Secret `sonic-operator-agent-ca` with the
  new CA after the bundle step, then renew the manager's certificate as above
  (`cmctl renew`) rather than wait for its scheduled renewal.

## Install

1. Create the certificates and the Secret and ConfigMap above.
2. Pin the image.
3. Apply the profile:

   ```sh
   kubectl apply --server-side -k config/install/observe-only
   ```

### Verify

```sh
kubectl -n sonic-operator-system rollout status deploy/sonic-operator-controller-manager
kubectl -n sonic-operator-system logs deploy/sonic-operator-controller-manager | grep -E 'observe-only|starting manager'
kubectl get validatingadmissionpolicy sonic-operator-intent-products
kubectl get ns sonic-switches
```

The log shows `observe-only mode disables the ZTP and ONIE provisioning
server` and `starting manager`. If the pod stays in `ContainerCreating`,
`kubectl -n sonic-operator-system describe pod` names the missing Secret or
ConfigMap.

Then register a switch: [First switch](/installation/first-switch).

### Switch to `push-managed`

```sh
kubectl apply --server-side -k config/install/push-managed
kubectl -n sonic-operator-system rollout status deploy/sonic-operator-controller-manager
```

Only the manager's arguments change. Nothing is written until an object is in
`managementPolicy: Manage` and its switch's agent allows it. To go back, apply
`config/install/observe-only` again: the manager stops writing, and the
configuration it wrote stays on the switches.

## Optional components

Components are added in an overlay of your own, outside this repository or in
a directory of your choice:

```yaml
# site/kustomization.yaml
resources:
- ../sonic-operator/config/install/push-managed
components:
- ../sonic-operator/config/install/components/agent-client-cert-manager
- ../sonic-operator/config/install/components/prometheus
images:
- name: ghcr.io/kubermatic-labs/sonic-operator-controller-manager
  newTag: sha-<commit>
```

```sh
kubectl apply --server-side -k site
```

A remote base works too, pinned to a commit:
`github.com/kubermatic-labs/sonic-operator//config/install/push-managed?ref=<commit>`.

| Component | Adds | Needs |
| --- | --- | --- |
| `agent-client-cert-manager` | `Issuer` and `Certificate` for the manager's client certificate | cert-manager; the Secret `sonic-operator-agent-ca` |
| `prometheus` | `ServiceMonitor` for the metrics Service | The Prometheus Operator CRDs. Bind the ClusterRole `sonic-operator-metrics-reader` to Prometheus's ServiceAccount: the endpoint checks the scraper's token. The manager's metrics certificate is self-signed by controller-runtime, so the scrape does not verify it. |
| `network-policy` | `NetworkPolicy` that admits only namespaces labelled `metrics: enabled` to port 8443 of the manager, and denies all other ingress to it | A CNI that enforces NetworkPolicy. Egress is not restricted. |
| `provisioning-server` | The provisioning server over HTTPS on port 8082 (`--http-server-address=:8082`, `--http-server-tls-cert-file`, `--http-server-tls-key-file`, `--ztp-mode=generated`, `--onie-config-file`, `--onie-images-dir`), a `ClusterIP` Service `sonic-operator-provisioning` and an empty ONIE configuration | `push-managed`: in observe-only mode the manager does not start the server. The Secret `sonic-operator-provisioning-tls` (type `kubernetes.io/tls`) with a certificate for the name or address the switches use. Expose the Service to the switches' network in your overlay. To serve installers, fill the ConfigMap `sonic-operator-provisioning-onie` and mount the files at `/var/lib/sonic-operator/onie`. See [Provisioning](/usage/provisioning). |

The first hardware rollout needs none of them. The provisioning server
reinstalls SONiC on a switch that boots into ONIE and whose `Switch` has
`spec.nextBootMode: InstallOS`; leave it out unless you provision switches.
With both `network-policy` and `provisioning-server`, add an ingress rule for
the switches' addresses on port 8082, for example:

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: sonic-operator-allow-provisioning
  namespace: sonic-operator-system
spec:
  podSelector:
    matchLabels:
      control-plane: controller-manager
      app.kubernetes.io/name: sonic-operator
  policyTypes: [Ingress]
  ingress:
  - from:
    - ipBlock:
        cidr: 192.0.2.0/24   # the switches' management network
    ports:
    - port: 8082
      protocol: TCP
```

## Upgrade

1. Read the release notes of the new version, if any, and the agent's
   compatibility notes in the usage pages: some changes require agents to be
   upgraded before the manager (for example
   [VLANs in a SwitchConfig](/usage/vlans#delivery-with-the-switchconfig)).
2. Set the new image tag (see [Pin the image](#pin-the-image)).
3. Apply the same profile again:

   ```sh
   kubectl apply --server-side -k config/install/push-managed
   kubectl -n sonic-operator-system rollout status deploy/sonic-operator-controller-manager
   ```

   This updates the CRDs, RBAC and the manager together. The Deployment uses
   the default rolling update; with leader election only one manager acts at
   a time.
4. Check that `kubectl get switches` still shows `Config` and `Applied`
   advancing, and the manager log for errors.

A manager restart while a generation is in flight is safe: the new manager
sends the generation again, which either confirms it or, if the agent rolled it
back in the meantime, applies it anew.
A generation interrupted twice is latched as failed (`status.failedGeneration`)
and not tried again until the `SwitchConfig` changes; see
[Transactions](/usage/agent#transactions).

## Uninstall

Uninstalling the cluster side does not change any switch: deleting an object
leaves its configuration on the switch (without `--switchconfig-ownership`),
and deleting a `Switch` only removes its finalizer.

1. While the manager still runs, delete the operator's objects, so that it
   removes its finalizers:

   ```sh
   for r in $(kubectl api-resources --api-group=sonic.k8c.io -o name); do
     kubectl delete "$r" --all --all-namespaces --wait=true
   done
   ```

2. Delete the installation, with the profile you installed:

   ```sh
   kubectl delete -k config/install/push-managed --ignore-not-found
   ```

   This removes the CRDs, the namespaces `sonic-operator-system` and
   `sonic-switches` (with the Secret, ConfigMap and certificates you created
   there) and the cluster-wide RBAC and admission policy.

3. Stop the agents on the switches if you no longer need them. Keep their
   journal directories until you are sure: they record what the operator
   wrote.

If step 2 runs first, objects with a finalizer keep their CRD in deletion
until the finalizer is removed by hand.
