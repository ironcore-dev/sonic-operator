# SONiC fabric operator: target architecture

Dec 10, 2026 · @Sebastian · Status: Draft for discussion (revision 3)

## Summary

We propose rebuilding the kubermatic-labs sonic-operator around a **switchlet**: an agent on each switch that talks to kube-apiserver directly, the way a kubelet does. It enrolls once, holds a per-switch client certificate whose key never leaves the device, watches its own `SwitchConfig`, and applies it locally as a transaction with commit-confirm.

The fork's existing on-switch safety (journals, commit-confirm for management changes, an independent rollback watchdog) is generalised into one transaction engine for all resource kinds. The design combines three sources: Hedgehog's intent API and per-switch config objects, the fork's ownership and recovery model, and upstream ironcore-dev's small core and "-let" pattern.

The main new piece is enrollment. Today every option, ours included, delivers a shared or bearer credential over plain HTTP. In this design no credential is ever delivered: the switch generates a key and has it certified.

We build this in the fork, for community SONiC first, sized for 500 switches per cluster.

**Decision asked for:** agree on this as the target architecture and start migration step 1 (`SwitchConfig` over the existing push channel).

## Context

The fork and upstream split at commit `48e9ab7` (2026-10-02) and have gone in opposite directions. Hedgehog solves a similar problem as a closed product.

|  | This fork (kubermatic-labs) | Upstream ([ironcore-dev](https://github.com/ironcore-dev/sonic-operator)) | [Hedgehog Fabric](https://docs.hedgehog.cloud/latest/) |
| --- | --- | --- | --- |
| Model | Push: manager calls agent over mTLS gRPC | Pull planned ([#171](https://github.com/ironcore-dev/sonic-operator/issues/171)), not built | Pull: agent watches its own `Agent` CR |
| User API | 29 kinds, most of them per-switch device kinds (VLAN, VRF, BGP, LAG, ACL, MLAG, EVPN…) | `Switch` + bootstrap containers | Tenant intent: VPC, peering, external |
| Switch credential | mTLS server cert for the agent; no Kubernetes creds unless `injectControlKubeconfig` is set | One shared kubeconfig | Per-switch ServiceAccount token, scoped to one object |
| Credential delivery | Plain-HTTP ZTP, by source IP (generated mode) | Plain-HTTP ZTP, by source IP | Plain-HTTP ONIE installer, by serial/MAC header |
| Safety | On the switch: agent-side journals, 60 s commit-confirm for management changes, independent watchdog and recovery timer. Recovery of other kinds is triggered by the controller | n/a | Agent-side apply |
| NOS | Community SONiC via Redis/CLI | Community SONiC | Broadcom SONiC via gNMI |
| Hardware | Any SONiC switch | Any SONiC switch | 14 tested models |
| Brownfield | Observe / adopt / manage, ownership claims | n/a | Greenfield only |
| Size since split | +40k lines hand-written non-test Go, 58 commits | Net −5k lines, 22 commits | Full product |

Upstream removed its agent ([#200](https://github.com/ironcore-dev/sonic-operator/pull/200)) because it was unauthenticated. Its docs now say the controller "does not connect to devices". The fork took the opposite path and made the agent safe. Hedgehog shows that an agent watching its own object works at product scale.

## Goals and non-goals

**Goals**

- No shared or cluster-wide credential on a switch or in a provisioning script. Each switch holds exactly one identity, scoped to its own objects, with a private key generated on the device.
- Manage both greenfield and brownfield switches; never delete configuration we do not own.
- A bad change cannot permanently cut a switch off from management: it reverts locally without the controller and without the switchlet process.
- One convergence signal per switch: `appliedGeneration == generation`.
- Community SONiC on any compatible hardware. The driver interface keeps the NOS-specific code in one place.
- The controller needs no network path to switches. Switches need one path: to kube-apiserver.
- No new component on the config path. Kubernetes authentication, RBAC and audit do the work.

**Non-goals**

- Replacing SONiC's own control plane (FRR, swss). We configure it; we do not reimplement it.
- A gateway/NAT dataplane like Hedgehog's. Out of scope for this design.
- Broadcom/Enterprise SONiC and non-SONiC NOSes. Not planned for now; the driver interface allows them later.
- Automatic rollback on dataplane breakage. Commit-confirm protects the management path only; a change that blackholes tenant traffic while management stays up is caught by staged rollout and verification, not by the watchdog.

## Architecture overview

&#91;embedded content: target architecture · cluster and switch components\]

In the cluster: the manager (compiler, enrollment) with the provisioning server, and the CSR approver with the per-switch RBAC controller, which runs in a Deployment of its own under its own ServiceAccount. On the switch: the switchlet, its driver, and the independent watchdog. The switchlet is a normal Kubernetes API client. Config and status both go through kube-apiserver; the manager never connects to a switch.

## The switchlet

The switchlet is to a switch what the kubelet is to a node.

| Kubelet | Switchlet |
| --- | --- |
| Watches Pods bound to its node | Watches its own `SwitchConfig` |
| Reports Node status | Reports `SwitchConfig` status |
| Renews a Lease as heartbeat | Renews a Lease as heartbeat |
| TLS bootstrap, then rotates its own client cert | Enrollment, then rotates its own client cert |
| Scoped by the node authorizer | Scoped by per-switch RBAC written by the manager |
| Talks to a container runtime through CRI | Talks to the NOS through the driver interface |

Kubernetes has no node authorizer for custom resources, so the manager creates the scoping explicitly. For each enrolled switch it writes one Role and RoleBinding in the `sonic-switches` namespace, bound to that switch's certificate identity:

| Object (name = switch name and provisioning generation, `<switch>-g<provisioningGeneration>`) | Verbs | Purpose |
| --- | --- | --- |
| `SwitchConfig` | get, list, watch | Desired state |
| `SwitchConfig/status` | get, update, patch | Applied state and conditions |
| `Secret` | get, list, watch | Secret values the config references |
| `Lease` | get, update | Heartbeat |
| `SwitchCommand` | get, list, watch | One pending operator command |
| `SwitchCommand/status` | get, update, patch | Command result |

Every rule is restricted with `resourceNames`. The switchlet lists and watches with a `metadata.name` field selector, which RBAC authorizes by name. The spike measured this for a custom resource, a Secret and a Lease: `list` and `watch` with `metadata.name=<own name>` are allowed, including the streaming list (`sendInitialEvents=true`) that newer client-go informers use; no selector, a label selector, `metadata.name!=…` and another name are all denied. Because RBAC cannot scope by label, each of these is a single fixed-name object per switch and provisioning generation; `SwitchConfig` and `SwitchCommand` are therefore namespaced kinds. The objects carry the label `sonic.k8c.io/switch: <switch>`, so the fleet view lists them by switch name. The generation is in the name so that revocation and reprovisioning can delete the old objects (see Revocation). Step 1 names `SwitchConfig` by switch name only; the generation suffix arrives with per-switch RBAC in step 3.

- **The manager creates all four objects before it writes the RoleBinding.** `create` cannot be restricted by `resourceNames`: the object name is not part of the request attributes at authorization time. The spike showed `kubectl auth can-i create leases/sw1` answering yes while a real create was denied. The switchlet therefore never creates any of its objects, including the Lease.
- **The Lease grant is `get, update`, not `patch`.** client-go's lease renewal is a GET followed by a PUT, which the spike confirmed works with this grant; a patch is denied.

The switchlet also holds `create` on `certificatesigningrequests` for renewal, through a grant to the group `sonic-operator:switches`. `create` alone does not let it read the CSR back, so it cannot collect its certificate. Because CSRs are cluster-scoped, the manager also writes, per switch, a ClusterRole and ClusterRoleBinding granting `get, list, watch, delete` on `certificatesigningrequests` with `resourceNames` set to that switch's fixed renewal CSR name. The spike showed that with this grant the switch can get and field-selector-watch its own CSR and nothing else. Kubelets instead get cluster-wide read on all CSRs; here that would show every switch every other switch's CSR, which is not needed.

The manager can only grant permissions it holds itself, so its own ServiceAccount carries these verbs in the `sonic-switches` namespace, the CSR verbs above at cluster scope, and the right to write the per-switch ClusterRoles and ClusterRoleBindings.

## API layers and SwitchConfig

Users write either tenant intent or device resources. Both compile into one `SwitchConfig` object per switch.

| Layer | Kinds | Written by | Policy |
| --- | --- | --- | --- |
| Intent (optional, later) | `VPC`, `Subnet`, `VPCPeering`, `External` | Tenants, platform team | Always `Manage` |
| Device | `Switch`, `Port`, `VLAN`, `VRF`, `BGPPeer`, `LAG`, `ACL`, `MLAG`, `SwitchSystem`… (today's kinds, consolidated) | Network engineers, or the intent compiler | `Observe` or `Manage`, per object |
| Compiled | `SwitchConfig` (one per switch, controller-owned) | Compiler only | n/a |

- `SwitchConfig.spec` is a vendor-neutral typed model of the whole switch.
- `metadata.generation` is the version. The compiler output is deterministic, so an unchanged input never produces a new generation.
- The switchlet reports `status.appliedGeneration`, `status.attemptedGeneration`, `status.failedGeneration`, and separate `Configured`, `Running` and `Persisted` conditions.
- The compiler writes conditions back onto each source object (`Compiled`, `Applied`), so a user sees which VLAN or BGP peer broke a generation.
- Validation runs at compile time against the switch's profile and capabilities. An object that fails validation is left out of the generation and marked `Compiled=False`; it does not block other objects for the same switch.
- **Schema version:** `SwitchConfig.spec.schemaVersion` is set by the compiler. The switchlet reports the versions it supports in status. The compiler never emits a version the switchlet does not support, so switchlets are upgraded before the compiler starts using a new schema.
- **Secrets:** BGP passwords, SNMP communities and TACACS keys are never inlined. The compiler copies the referenced values into the switch's own Secret, and `SwitchConfig` refers to keys in it. A switch can read only its own Secret. Encryption at rest for Secrets is a deployment requirement.
- **Size:** one object per switch must stay well under etcd's default 1.5 MiB request limit. The compiler enforces a budget of 512 KiB and marks the switch `Compiled=False` above it. The estimate below says a normal switch uses a fraction of that, provided two encodings are compact:
  - VLAN membership is stored per port as VLAN ranges (`100-599`), never as one entry per VLAN and port.
  - Ownership is implied: every key in `spec` is owned. Only `observed` keys and shared-field exceptions are listed.

**Size estimate.** These are estimates from typical JSON entry sizes, not measurements; step 1 measures real configurations.

| Content | Count on a large leaf | Approx. size |
| --- | --- | --- |
| Ports, interfaces, breakout, LAGs | 64 ports | 30 KiB |
| VLANs with VNI mappings | 500 | 150 KiB |
| VLAN membership as per-port ranges | 64 ports | 10 KiB |
| VRFs, BGP, peers, static routes | 100 VRFs, 100 peers | 70 KiB |
| QoS, buffers, system | fixed | 20 KiB |
| ACL rules | 500 | 125 KiB |
| **Total** |  | **about 400 KiB** |

A typical leaf with 50 to 100 VLANs and a few dozen ACL rules is 50 to 100 KiB. At 500 switches that is well under 100 MiB in etcd. Two things can break the budget:

- **VLAN membership as pairs:** 500 VLANs on 48 trunk ports is 24,000 entries, about 2 MiB. This is why ranges are required.
- **ACLs above about 1,500 rules:** at roughly 250 bytes per rule, 2,000 rules are 500 KiB on their own. Only switches like that need ACL tables moved to a second fixed-name object covered by the same generation. We build that only if a real configuration needs it.

**Ownership.** Claims move from per-object annotations into `SwitchConfig.spec.ownership`. The unit is table and key, with an optional field list for keys we share with foreign configuration (for example `PORT|Ethernet0`, where we own `mtu` but not `admin_status`). Keys present in `spec` are `owned` without being listed again. The ownership section lists only `observed` keys and the field lists for shared keys; anything else is `foreign`.

**What does not go into status.** Interface counters and other high-rate state are exported as metrics from the switchlet and never written to the API. Status carries generations, conditions and slow-changing facts (LLDP neighbours, BGP session state), and is patched only when it changes. The heartbeat is the Lease, not status.

## Config delivery

The switchlet runs an informer on its own `SwitchConfig` and applies each new generation.

- **Offline behavior:** if kube-apiserver is unreachable, the switchlet keeps the last applied generation and retries with backoff. It never reverts a confirmed config because the cluster is down.
- **Scale:** the target is 500 switches per cluster. That is one watch and one Lease renewal per switch, the same load shape as a kubelet and well inside what a cluster handles for nodes. An API Priority and Fairness flow schema for the switch group caps what all switches together can consume, so a misbehaving or compromised switch cannot starve the API. The spike confirmed this: one switch flooding the API received 429s while another switch and a non-switch client running at the same time saw no errors, and open watches held no seats. Without the flow schema a single switch could borrow up to 172 seats of `global-default` on kind. The flow schema has this shape:
  - subject `Group sonic-operator:switches`, which matches the `O=` group of the client certificates. APF runs before authorization, so it also covers revoked switches whose requests all end in 403;
  - `distinguisherMethod: ByUser` and `limitResponse: Queue`, so that one switch cannot starve the other switches inside the switch priority level (each switch has its own user name);
  - `matchingPrecedence` below `service-accounts` (9000) and `global-default` (9900);
  - its own PriorityLevelConfiguration with `lendablePercent: 0` and `borrowingLimitPercent: 0`, otherwise the level borrows from others under load and the cap is not a cap.

  Seats are per kube-apiserver replica and are a share of that replica's `--max-requests-inflight` plus `--max-mutating-requests-inflight` (`nominalConcurrencyShares: 2` gave 5 seats on kind). The level is sized against 500 switches renewing Leases and re-listing after an outage on the target cluster, not against kind. *Assumption to verify on a KKP user cluster:* its replica count and inflight limits, which set the absolute seat numbers.
- **Operator commands:** `show`, reboot and similar are written into the switch's `SwitchCommand` object, one pending request at a time. The switchlet executes it and writes the result to status. Kubernetes RBAC decides who may issue commands and the audit log records them.
- **Staged rollout:** the compiler releases a new generation to switches in batches. `Fabric.spec.rollout` sets batch size, ordering (one member of an MLAG pair at a time, one spine at a time) and pause-on-failure. A switch whose batch is not yet released keeps its current `SwitchConfig`; `Switch.status` shows that a newer revision is pending. This bounds the damage from a compiler bug or a wrong intent change, which otherwise reaches every switch at once.
- **Network exposure:** switches reach the kube-apiserver endpoint and nothing else in the cluster. Where the management network is less trusted than the cluster network, the API is published to it through a dedicated load balancer address so it can be filtered and rate-limited separately. That switch-facing endpoint also enforces a maximum connection or stream age (for example 10 to 15 minutes, well above the switchlet's normal re-watch interval), so that every watch ends and is re-authorized within that time whatever `timeoutSeconds` the client asks for (see Revocation). *Assumption to verify on a KKP user cluster:* that KKP's API exposure layer (for example nodeport-proxy or a tunnel), or a load balancer in front of it, can enforce such a limit, and how it treats long watches and HTTP/2. The spike did not test this.
- **Deleted `SwitchConfig`:** a `DELETED` event for its own `SwitchConfig` is not an instruction to remove configuration. It is what a switchlet sees when it is revoked or reprovisioned (see Revocation). The switchlet keeps the last applied generation, as when it is offline.

## Enrollment and switch identity

A switch proves who it is once, with a single-use join token, and from then on uses a key that never leaves it. The model is kubelet's TLS bootstrap, with one difference: the join token is redeemed at the provisioning server, not at kube-apiserver, so even the bootstrap script contains no Kubernetes credential.

&#91;embedded content: enrollment sequence · first boot to first config\]

1. An operator creates the `Switch` or bumps `spec.provisioningGeneration`. The manager mints a join token and opens the provisioning window.
2. The switch boots through ONIE/ZTP. The bootstrap script carries the join token, the kube-apiserver address and CA bundle, and the digest and signing key for the switchlet artifact.
3. The switchlet generates a key pair (in the TPM where the hardware has one) and sends a certificate request plus the join token to the provisioning server.
4. The provisioning server checks the token and creates a Kubernetes `CertificateSigningRequest` for that switch. The CSR approver, a separate process under its own identity, approves it; the cluster's client-certificate signer signs it.
5. The manager creates the switch's `SwitchConfig`, Secret, Lease and `SwitchCommand` for this provisioning generation, then writes the switch's Role and RoleBinding and its CSR-read ClusterRole and ClusterRoleBinding. The switchlet receives its certificate, connects to kube-apiserver and starts its watch.

Details:

- **Join token:** random, single-use, bound to the Switch's serial and MAC, valid only while its provisioning window is open (default 30 minutes). Stored hashed in a Secret. It is not a Kubernetes credential and is useless against kube-apiserver.
- **Identity:** the certificate's user name is `switch:<name>:<tag>:<provisioningGeneration>`, in group `sonic-operator:switches`. It is signed by the `kubernetes.io/kube-apiserver-client` signer. `<tag>` is the first 12 hex characters of the SHA-256 of the `Switch` object's UID. The generation alone is not enough: the "must not decrease" rule holds only within one object, so a `Switch` deleted and created again under the same name starts at generation 1 again, and without the tag a certificate of the deleted object (valid up to 30 days) would match the new object's identity, read its Secret and get its renewals approved. kube-apiserver gives every object a new UID, so the tag makes each identity unique per object without any state a user could delete. A durable per-name generation high-water mark (for example in a ConfigMap) was rejected for that reason. With a 64-character CN limit this leaves about 40 characters for the switch name; longer names are not rejected yet.
- **Lifetime and renewal:** certificates are valid for 30 days by default. The signer honours `spec.expirationSeconds` exactly up to its `--cluster-signing-duration` (1 year by default in kubeadm); longer requests are capped silently, and `spec.expirationSeconds` still shows the requested value. Values under 600 s are rejected. `notBefore` is backdated by 5 minutes, so a 30-day certificate is valid for 30 days minus 5 minutes from issuance. The switchlet therefore computes its renewal point from the issued certificate's `notBefore` and `notAfter`, not from the time it asked or the lifetime it requested, and renews at about two thirds of that lifetime by creating a CSR with its current certificate under its fixed renewal CSR name. The old certificate keeps working until it expires.
- **Approver checks:** the approver plus anything that can create CSRs can get any identity signed except `system:masters`. The spike had a kubelet identity (`system:node:<node>`, `O=system:nodes`) signed this way, and the node authorizer then treated it as that kubelet. The approver's checks are therefore a security boundary, and it allowlists exactly; it never denylists known-dangerous subjects. It approves only if all of these hold:
  - the CN is `switch:<name>:<tag>:<generation>` for an existing `Switch` whose UID gives `<tag>`, at that `provisioningGeneration`, and the O set is exactly `{sonic-operator:switches}`;
  - the usages are exactly `client auth` and `digital signature` (plus `key encipherment` for RSA keys), and `expirationSeconds` is set and within policy;
  - for enrollment, `spec.username` is the provisioning server's ServiceAccount and the request matches a redeemed join token;
  - for renewal, `spec.username` equals the CN and the switch's RoleBinding still exists. kube-apiserver overwrites `spec.username`, `spec.groups`, `spec.uid` and `spec.extra` with the authenticated identity, so they cannot be forged; the spike submitted forged values and the server replaced them. `spec.extra` also carries the SHA-256 fingerprint of the requesting certificate (`authentication.kubernetes.io/credential-id`), which the approver may record. The RoleBinding check is required, not optional: a revoked switch keeps the group-wide `create` on CSRs, and the spike created a CSR as a revoked switch.

  The approver deletes denied CSRs at once. Otherwise a switch could block another switch's renewal by creating a CSR under its fixed name; the approver denies that CSR (requester mismatch), and deleting it frees the name.
- **Revocation:** Kubernetes cannot revoke a client certificate, so revocation is done in authorization. Deleting the switch's RoleBinding denies every new request and every write at once: status, Lease renewal, command results and any new watch. It does **not** cut watches that are already open. Authorization runs once, when a watch starts, and an open watch keeps delivering every change to the switch's `SwitchConfig`, Secret and `SwitchCommand` until it ends for another reason. With default flags that is a server timeout between `--min-request-timeout` and twice that, 30 to 60 minutes. A client that asks for a long `timeoutSeconds` gets it: in the spike a watch with `timeoutSeconds=86400` was still open and receiving events after 304 s against a server with `--min-request-timeout=60`. `--min-request-timeout` therefore bounds only well-behaved clients. Revocation consists of these steps:
  1. Delete the switch's RoleBinding and its CSR-read ClusterRoleBinding.
  2. Delete the switch's per-generation `SwitchConfig`, Secret, Lease and `SwitchCommand`. An open watch then sees one `DELETED` event and never sees content written under the next generation's names. The spike showed that a Secret deleted and recreated under the **same** name reached the revoked watch, while a Secret created under a new name did not. This is why the objects carry the provisioning generation in their name.
  3. Rotate every secret value that was in the switch's Secret. It was readable until revocation and may still be cached on the device.
  4. The switch-facing API endpoint's maximum connection age (see Config delivery) ends any remaining watch within that bound, even for a malicious client. This is an assumption to verify on the target cluster.

  After that the certificate authenticates but can do nothing beyond what every authenticated client can (discovery, OpenAPI, version, health and self-reviews), plus `create` on CSRs through the group grant; it stays subject to the switch flow schema. Because the generation and the Switch object's UID tag are part of the user name, a certificate from an earlier generation, or from an earlier `Switch` object of the same name, never regains access after reprovisioning or after the `Switch` is deleted and created again. *Assumption to verify on a KKP user cluster:* with several kube-apiserver replicas, each replica applies the RBAC change through its own informer; the spike measured one replica, where it applied at once, and did not measure the propagation delay across replicas.
- **Expired certificates:** a switch that was offline past expiry can no longer reach the API. An operator reopens the provisioning window and the switchlet re-enrolls with its existing key. No ONIE reinstall is needed.
- **Reprovisioning:** bumping `Switch.spec.provisioningGeneration` revokes the current generation as above, creates the next generation's objects, mints a new token and reopens the window. A new `SwitchConfig` object starts again at `metadata.generation` 1, so the switchlet keys its local records by object name or UID together with the generation.
- **Containers on the switch** (upstream's Wirelet/Fabriclet use case) get their own identity the same way. The `Switch` declares each container and the API access it needs; the switchlet requests a certificate named `switch:<name>:<tag>:<generation>:<container>`, the approver signs only for declared containers, and the manager writes the matching RBAC. The switchlet's own credential is never shared with them. This needs its own design before step 3.

**What first boot does and does not guarantee.** The provisioning network is plain HTTP and identifies a switch by source IP. Serial and MAC are not secrets. An attacker on that network during an open window can therefore fetch the token first and enroll in the switch's place, or alter the bootstrap script, which carries the API server CA and the switchlet download. This is trust on first use. The design limits and exposes it rather than preventing it:

- The window is short and opens only on an explicit `provisioningGeneration` change.
- A token can be redeemed once. If an attacker wins the race, the real switch fails to enroll and the Switch reports `EnrollmentConflict`; a second redemption attempt always raises an alert. A ZTP refetch before redemption replaces the token (so ZTP retries work), but the hashes of replaced tokens stay in the token Secret for the window: presenting a replaced token, or fetching ZTP again after redemption, also raises `EnrollmentConflict`, and a replaced token presented before redemption blocks the window until a new one opens.
- The damage is one switch's identity: its own config, Secret and commands. It is never cluster-wide.
- `Switch.spec.enrollment.approval: Manual` holds the CSR until an operator approves it, for sites that do not trust the provisioning network.
- Where the hardware has a TPM with a vendor identity (IDevID or EK certificate), the request is bound to it and the race no longer works. This is optional: it is used when present and never required.

**Cluster requirements.** The cluster must sign `kubernetes.io/kube-apiserver-client` CSRs created by a ServiceAccount, with a configurable lifetime. "Configurable" means `expirationSeconds` is honoured up to the signer's `--cluster-signing-duration` (1 year by default; longer requests are capped silently) and is at least 600 s. The spike measured this on a kubeadm cluster (kind, Kubernetes v1.34). Some managed control planes do not sign these CSRs; those are out of scope.

The following were not measured and are assumptions to verify on a KKP user cluster before step 3 (the spike's scripts in `hack/spikes/k8s-mechanics/` can be rerun there):

- KKP's user-cluster kube-controller-manager signs `kubernetes.io/kube-apiserver-client` CSRs, and its `--cluster-signing-duration` is at least the 30-day lifetime.
- The `CertificateSubjectRestriction` admission plugin, which blocked `system:masters` in the spike, is enabled on KKP's kube-apiserver.
- `system:authenticated` has no bindings beyond the Kubernetes defaults (`system:basic-user`, `system:discovery`, `system:public-info-viewer`). KKP addons, installed operators or the distribution may add some; `05-authenticated-baseline.sh` lists them.
- RBAC propagation delay and APF seat counts with several kube-apiserver replicas, and the `--max-requests-inflight` values.
- The API exposure path can enforce a maximum connection age on the switch-facing endpoint.

## Switch-side safety

Safety runs on the switch, where it still works when the network does not. The fork already does this for management changes: the agent journals to local disk, a management change has a 60-second commit-confirm deadline on a boot-relative clock, and the rollback watchdog and recovery timer are separate systemd units that work when the agent or the cluster is gone. What is missing is the same treatment for the other kinds, where recovery is completed by a controller call.

The target is one transaction engine in the switchlet, applied to every generation:

1. **Snapshot** the owned keys and the saved config.
2. **Journal** the intent (generation, diff, snapshot reference) to local disk, fsynced.
3. **Arm** the watchdog.
4. **Apply** the diff through the driver.
5. **Verify** runtime state: APPL\_DB/STATE\_DB reflect the change, required daemons are healthy.
6. **Confirm**: open a new connection to kube-apiserver and write `attemptedGeneration` to status. A successful write over a fresh connection is the confirmation.
7. **Persist** (`config save` or driver equivalent) and mark the journal entry done.
8. **Report** `appliedGeneration` and the three conditions.

**Commit-confirm on every generation.** The switchlet does not try to classify changes as risky. With in-band management almost any underlay change can cut the path to the API, and a wrong classification is exactly the failure we are guarding against. Every generation arms the watchdog; the default deadline is 60 seconds for changes that only need a CONFIG\_DB write and longer for changes the driver declares slow (breakout, config reload).

**The watchdog stays outside the switchlet.** It remains a separate systemd unit with its own binary, as today, reading the journal and using the boot-relative clock. A crashed, hung or half-upgraded switchlet cannot stop a rollback.

**Rollback is driver work, not a generic table restore.** CONFIG\_DB is not transactional. Port breakout, VRF deletion with dependents and FRR state do not revert by writing the old keys back; some need ordered deletes, service restarts or a config reload. The engine owns the sequence (snapshot, journal, deadline, confirm). Each driver owns `Restore` per table group, and today's per-kind recovery code is the starting point for the `sonic-community` driver. This moves that code; it does not remove it.

**Failed generations are latched.** If a generation is rolled back, or the switchlet crashes twice while applying it, the switchlet records it as `failedGeneration`, reports `RolledBack` with the reason, and does not attempt it again. It resumes only when it sees a different generation. This prevents apply/rollback flapping and crash loops.

**Crash recovery.** On start, the switchlet reads the journal. An entry that never reached Persist is rolled back to its snapshot and counted as a failed attempt.

**Ownership.** The switchlet only writes keys and fields marked `owned`. Keys marked `observed` are reported, never changed. Anything else is `foreign` and left untouched, even when it conflicts; the conflict is reported as a condition. This is what makes brownfield adoption safe: start everything as `observed`, then promote table by table.

**Deletes.** The switchlet keeps the ownership set of the last applied generation on local disk. A key that was `owned` and is absent from the new generation is deleted; a key that was never owned is not. If the local record is lost, the switchlet deletes nothing and reports `OwnershipUnknown` until an operator confirms the claims.

**Local write ceiling.** The fork's `--allow-*` agent flags limit what the agent will write regardless of what the controller asks. That protection is kept as a single local setting fixed at enrollment (`observe-only`, or a list of permitted table groups). Fabric mode in the cluster can be stricter than the local ceiling but cannot raise it, so a compromised controller cannot widen its own reach.

## Driver layer and hardware capabilities

The switchlet's transaction engine talks to the NOS only through a driver interface: `Snapshot`, `Diff`, `Apply`, `Verify`, `Persist`, `Restore`, `Observe`.

| Driver | Target | Mechanism |
| --- | --- | --- |
| `sonic-community` | Community SONiC (202405+) | CONFIG\_DB via upstream's `pkg/sonic` accessors; CLI only where SONiC requires it |
| `fake` | Tests and VLAB | In-memory |

- Each switch references a `SwitchProfile`: model, port map, breakout modes, ASIC, and a capability list (`evpn-l2vni`, `mlag`, `roce`, `acl-egress`…).
- The compiler checks the profile; the driver's own capabilities are reported in status, and a mismatch blocks the generation.
- Each driver declares, per table group, how it restores and how long an apply may take. The engine uses this for the watchdog deadline.
- Contributing the CONFIG\_DB accessors back to upstream `pkg/sonic` keeps one shared implementation of SONiC's data model.

## Lifecycle, upgrades and operations

Everything on the switch ships as a signed, digest-pinned artifact and upgrades the same way.

- **Artifacts:** the switchlet, the watchdog, drivers and helper containers. Each is installed A/B with confirm-or-rollback, the fork's artifact supervisor made generic and smaller. The watchdog is upgraded separately from the switchlet, never in the same transaction.
- **Rollout:** a `SwitchArtifact` (or fleet-level rollout object) selects switches by label, with batch size and pause-on-failure. Config generations use the same batching (see Config delivery).
- **Reprovisioning:** bumping `Switch.spec.provisioningGeneration` reopens enrollment and reinstalls via ONIE.
- **Observability:** Lease, generations and conditions for every switch; `kubectl get switches` shows convergence at a glance; metrics and logs via OpenTelemetry from the switchlet. Every switchlet write appears in the API audit log under its own identity.
- **CLI:** a `kubectl sonic` plugin for status, diff of desired vs running, and one-off commands through `SwitchCommand`.
- **Virtual lab:** SONiC-VS on containerlab in CI, building on the fork's `test/emulation/clos`, running every change through enrollment, apply, commit-confirm rollback and upgrade.

## Security model

The switch's only secret is its own private key, generated on the device. That key is a Kubernetes credential, but a narrow one: it can read and report on one switch's objects. A leak after enrollment exposes one switch, never the cluster. First boot is trust on first use, as described under Enrollment.

| Threat | Fork today | Upstream today | Hedgehog | This design |
| --- | --- | --- | --- | --- |
| Someone captures the ZTP/ONIE response after first boot | Gets control kubeconfig (if `injectControlKubeconfig` is set) | Gets shared kubeconfig | Gets one switch's scoped token | Gets a used or expired join token: nothing |
| Attacker on the provisioning network during an open window | Same as above | Same as above | Same as above | Can enroll as that one switch if it wins the race. Detected: the real switch fails with `EnrollmentConflict`. Prevented with manual approval or TPM identity |
| Attacker alters the bootstrap response in transit | Controls what the switch installs | Same | Same | Same, for that one switch during the window. HTTPS where ONIE supports it removes this |
| Switch compromised | Agent's server cert and key; no cluster access | Shared kubeconfig: cluster access | Token: own `Agent` object only | Cert: own `SwitchConfig`, Secret, Lease, `SwitchCommand` and renewal CSR, plus `create` on CSRs (group grant) and what any authenticated client may do (discovery, OpenAPI including every CRD schema, version, health, self-review; measured on kind, to verify on KKP). Load is capped by the flow schema |
| Controller compromised | Can call every agent, within each agent's `--allow-*` flags | n/a (no device access) | Can write every `Agent` | Can write every `SwitchConfig` and per-switch RBAC in one namespace, within each switch's local write ceiling; switches still verify artifact signatures |
| Credential rotation | Manual cert rotation | Manual | Token Secret | Automatic renewal through the CSR API |
| Credential revocation | Replace the CA or the cert | Rotate the shared kubeconfig | Delete the token | Delete the RoleBinding: new requests and writes denied at once. Open watches end only at their timeout (up to 60 min by default, unbounded if the client chooses), so the per-generation objects are deleted, secret values rotated and the switch-facing endpoint caps connection age |

Controls:

- Provisioning server: serves the switchlet bootstrap and a join token, and redeems tokens for CSRs. It can create CSRs but not approve them. TLS where ONIE supports HTTPS.
- Enrollment approval is automatic only inside an open provisioning window (default 30 minutes after `provisioningGeneration` changes), or manual where configured.
- Per-switch RBAC is restricted by `resourceNames`; nothing is granted to the `sonic-operator:switches` group as a whole except CSR creation for renewal.
- The approver's `approve` permission on the `kubernetes.io/kube-apiserver-client` signer, and the provisioning server's `create` on CSRs, are cluster-admin-adjacent: together they can get any identity except `system:masters` signed, including kubelet identities and any user or group with RBAC bindings in the cluster. The approver allowlists subjects exactly (see Enrollment, Approver checks), and the two permissions are held by different ServiceAccounts in different processes: the manager's ServiceAccount (provisioning server, enrollment) can create CSRs and cannot approve them or write RBAC; `sonic-operator-csr-approver` (approver and per-switch RBAC controller) can approve and cannot create. The binary refuses to run the approver next to enrollment or the provisioning HTTP server, refuses to run the approver under an identity that can create CSRs, and refuses to run enrollment under an identity that can approve. A guard test reads every shipped manifest and fails if any identity can both create and approve.
- A flow schema and priority level for the switch group limit API load from switches (shape under Config delivery).
- Revocation deletes and rotates what an open watch could still read, and the switch-facing endpoint bounds connection age (see Enrollment, Revocation).
- Artifacts are signed (cosign) and the switchlet verifies signatures before install.
- Operator commands go through the Kubernetes API and are subject to RBAC and audit.

## What we drop from the fork

| Today | Replaced by |
| --- | --- |
| Control-kubeconfig injection in generated ZTP (`injectControlKubeconfig`, `--bootstrap-control-kubeconfig-file`) | Enrolled per-switch and per-container identities |
| Manager dialing each agent (push gRPC, shared client cache, agent server certificates) | Switchlet watching kube-apiserver |
| The agent's gRPC API and proto (`pkg/agent/proto`) | `SwitchConfig`, `SwitchCommand` and their status |
| Controller-driven recovery (`Recover*` RPCs, recovery finalizers, fresh-connection checks from the manager) | The switchlet's transaction engine completes or rolls back its own journal |
| Four separate agent journals (network, breakout, VLAN authority, host) | One journal format in the engine |
| Per-kind recovery code in controllers | `Restore` per table group in the driver (moved, not deleted) |
| Nine `--allow-*` agent flags and per-object gate annotations | One local write ceiling set at enrollment, plus fabric mode (`observe` / `manage`) and per-object policy |
| `templates` and `configmap` ZTP modes | Generated bootstrap only. `configmap` mode serves an arbitrary script and cannot carry a join token safely; sites that need custom steps use a hook in the generated script |

## Trade-offs and alternatives

**Costs of this design**

- **kube-apiserver is exposed to the switch network.** Every switch is an authenticated API client. Mitigation: name-scoped RBAC, a flow schema, and a separately filtered API address for the management network.
- **A Kubernetes credential lives on each switch.** It is per switch, narrow, device-generated and revocable through RBAC, but it is still an API credential.
- **Per-switch RBAC to manage.** One Role and RoleBinding per switch, plus one ClusterRole and ClusterRoleBinding for reading its renewal CSR, and the constraint that everything a switch reads is a fixed-name object. This is what the node authorizer does for kubelets, done by hand.
- **Depends on the cluster's client-certificate signer.** Clusters that do not sign client CSRs are not supported.
- **Less precise errors.** Compiling to one `SwitchConfig` hides which object failed. Mitigation: per-source `Compiled` and `Applied` conditions, and invalid objects are excluded rather than blocking the switch.
- **Shared fate within a generation.** A rollback reverts every change in that generation, including unrelated ones from other users. Mitigation: per-source conditions name the object the driver failed on; the compiler can hold that object out of the next generation.
- **Reworking safety logic.** The on-switch pieces exist but are per kind. Unifying them and moving recovery from controllers into drivers touches most of the fork's write paths. The existing logic and its tests are the reference.
- **First boot stays trust on first use** unless the site uses manual approval or TPM identity.

**Alternatives considered**

| Alternative | Why not as the target |
| --- | --- |
| Keep push, add enrollment only | The cheapest fix for the credential problem, and steps 1 and 2 below are compatible with stopping here. Not the target because the controller must still reach every switch's management address, which rules out switches behind NAT or in separate management networks, and keeps a second API (the agent's gRPC) alongside Kubernetes |
| Fabric gateway between switches and the API | Keeps every Kubernetes credential off switches and hides kube-apiserver from the switch network. Not the target because it adds a critical component on the config path that can read every switch's config and secrets, and it re-implements authentication, authorization, watch, audit and revocation that kube-apiserver already provides |
| ServiceAccount token per switch (Hedgehog) | Same shape as the switchlet. Not the target because a bearer token has to be delivered to the switch, over today's plain-HTTP ZTP, where a certificate's key is generated on the device and never travels |
| Thin operator + containers configure themselves (upstream direction) | No shared safety model; each container reinvents ownership and rollback; credential problem unsolved |
| Adopt Hedgehog | Broadcom SONiC and 14 models only; greenfield only; no device-level API |

## Migration plan

Each step ships on its own and leaves the fork working. No step delivers a credential to a switch over the provisioning network.

1. **SwitchConfig over push.** First, as one breaking change: move the Go module to our own path and all existing kinds, finalizers and annotations to the `sonic.k8c.io` API group. Then add `SwitchConfig` with generations, compiled from the device CRDs. The manager sends the whole object to the agent over the existing mTLS gRPC channel. The agent dispatches it to today's per-kind backends and journals, and reports `appliedGeneration`. Controller-driven recovery stays in place.
   - Exit: VLAB converges every existing e2e scenario through `SwitchConfig`; `appliedGeneration` shown in `kubectl get`; per-source `Compiled` and `Applied` conditions set.
2. **Transaction engine.** One journal and commit-confirm for all kinds, independent watchdog, failed-generation latch, local write ceiling, ownership set on disk. Delete controller-side recovery paths.
   - Exit: VLAB test that cuts the management route rolls back within the watchdog deadline with the agent process killed; a generation that fails is not retried until it changes.
3. **Enrollment and switchlet.** Join tokens in generated ZTP, the enrollment endpoint and CSR approver, per-switch RBAC, flow schema. The agent becomes the switchlet: it watches `SwitchConfig`, renews its Lease and certificate, and serves `SwitchCommand`. Remove the push client, the agent's gRPC server, `injectControlKubeconfig`, and the `templates` and `configmap` ZTP modes.
   - Exit: the manager opens no connection to any switch; a captured ZTP script cannot authenticate after first boot; a second token redemption raises `EnrollmentConflict`; bumping `provisioningGeneration` denies the old identity's new requests and writes immediately, and a watch the old identity opened before the bump sees its objects deleted and none of the next generation's content; a switch identity is denied access to another switch's objects.
4. **Driver interface.** Extract `sonic-community` on `pkg/sonic` so the engine reaches SONiC only through the driver.
   - Exit: the e2e suite passes on `sonic-community`, and the engine's own tests pass on `fake` with no SONiC present.
5. **Intent layer.** `VPC`, `Subnet`, `VPCPeering`, `External` compiling to device objects.
   - Exit: a two-tenant EVPN scenario from intent objects alone.

The cost of this order is that the credential fix arrives in step 3 rather than step 2. Until then `injectControlKubeconfig` stays opt-in and documented as unsafe on untrusted provisioning networks. If that is not acceptable, steps 2 and 3 can swap: the switchlet would then apply through today's per-kind backends, and recovery of a half-applied change would wait for the switchlet's next start instead of a controller call.

In parallel, without making any step depend on it: offer `pkg/sonic` improvements and the switchlet and enrollment design to upstream ironcore-dev as input to [#171](https://github.com/ironcore-dev/sonic-operator/issues/171).

## Decisions

| Question | Decision |
| --- | --- |
| Fork or upstream | We stay a fork. Upstream gets the design and `pkg/sonic` changes as input, but we do not wait for it |
| NOS | Community SONiC only. Broadcom/Enterprise SONiC is dropped from the plan for now |
| Module path and API group | We move off upstream's (`github.com/ironcore-dev/sonic-operator`, `networking.metal.ironcore.dev`) to `github.com/kubermatic-labs/sonic-operator` and `sonic.k8c.io`. Everything moves at once in step 1, including today's 29 kinds, with no conversion or migration: there are no production installations |
| TPM-backed identity | Optional: used where the hardware has one. Without it, first boot is trust on first use |
| kube-apiserver reachable from the switch management network | Accepted. No gateway or ServiceAccount-token mode is planned |
| Namespace layout | One shared `sonic-switches` namespace with name-scoped RBAC (see below) |
| Certificate lifetime | 30 days to start |
| Watchdog deadline | 60 seconds as today, with driver-declared extensions for slow changes |
| Intent layer (step 5) | In this project |
| Scale target | 500 switches per cluster |
| `SwitchConfig` size | One object per switch with a 512 KiB budget. No configuration is expected to exceed it for now, so the second object for ACLs is not built. Step 1 still measures real sizes |

**Why one shared namespace.** At 500 switches, per-switch namespaces would mean 500 namespaces whose only content is four objects each, and every tool that lists namespaces would show them. The shared namespace keeps `kubectl get switchconfigs -n sonic-switches` as the one fleet view and matches how today's kinds are named by switch. Its cost is that each switch gets exactly one object of each kind. For `SwitchCommand` that means one pending command at a time, which is the behaviour we want anyway: commands on one switch should not run concurrently. If a later feature needs several objects per switch, moving to per-switch namespaces changes only the RBAC the manager writes and the namespace the switchlet watches.

## Open questions

- [ ] Which hardware models do we test and commit to first, and on which community SONiC releases (202405+ is assumed)

## Sources

- [ironcore-dev/sonic-operator](https://github.com/ironcore-dev/sonic-operator) `main` at `460b31f` (2026-12-09), issues [#171](https://github.com/ironcore-dev/sonic-operator/issues/171) and [#199](https://github.com/ironcore-dev/sonic-operator/issues/199)
- [Hedgehog Open Network Fabric docs](https://docs.hedgehog.cloud/latest/): [architecture](https://docs.hedgehog.cloud/latest/architecture/overview/), [fabric](https://docs.hedgehog.cloud/latest/architecture/fabric/), [agent troubleshooting](https://docs.hedgehog.cloud/latest/troubleshooting/agent/), [supported devices](https://docs.hedgehog.cloud/latest/install-upgrade/supported-devices/)
- [githedgehog/fabric](https://github.com/githedgehog/fabric) `main`: `pkg/ctrl/agent_ctrl.go`, `pkg/boot/server/onie.go`, `pkg/agent/agent.go`
- [Kubernetes TLS bootstrapping](https://kubernetes.io/docs/reference/access-authn-authz/kubelet-tls-bootstrapping/) and [certificate signing requests](https://kubernetes.io/docs/reference/access-authn-authz/certificate-signing-requests/)
- kubermatic-labs/sonic-operator `main` and [PR #43](https://github.com/kubermatic-labs/sonic-operator/pull/43): `internal/agent/host/engine.go`, `cmd/host-recovery`, `internal/agent/agent_server`, `internal/ztp`

## Changed after the spike

The Kubernetes mechanics spike ([spikes/k8s-mechanics.md](spikes/k8s-mechanics.md), issue #52) tested this design on a kind cluster (Kubernetes v1.34). These edits apply its findings. Decisions the spike did not test are unchanged.

| Edit | Section | Finding |
| --- | --- | --- |
| Revocation no longer "takes effect immediately". New requests and writes are denied at once; open watches keep delivering until they time out, up to 60 min by default and unbounded if the client sets `timeoutSeconds`. Revocation now also deletes the per-generation objects, rotates secret values and relies on a maximum connection age | Enrollment → Revocation; Security model (revocation row, controls) | Q4: watches kept delivering for 276 s after the RoleBinding was deleted; server-bounded watches closed after 69 to 121 s with `--min-request-timeout=60`; a client-bounded watch was still open after 304 s |
| Per-switch objects are named `<switch>-g<provisioningGeneration>` and labelled with the switch name; reprovisioning deletes the old generation's objects | The switchlet (RBAC table); Enrollment → Reprovisioning | Q4: a Secret recreated under the same name reached the revoked watch, one under a new name did not |
| A deleted `SwitchConfig` is not an instruction to remove configuration | Config delivery | Consequence of the previous edit: a revoked or reprovisioned switchlet's open watch sees a `DELETED` event |
| The switch-facing API endpoint enforces a maximum connection age; marked as an assumption to verify | Config delivery → Network exposure; Cluster requirements | Q4: `--min-request-timeout` bounds only clients that do not set `timeoutSeconds`. Not tested; depends on KKP's exposure path |
| The manager creates `SwitchConfig`, Secret, Lease and `SwitchCommand` before the RoleBinding; the switchlet never creates them | The switchlet; Enrollment step 5 | Q1: `create` cannot be restricted by `resourceNames` (`auth can-i` says yes, the real create is denied) |
| The Lease grant `get, update` is stated as matching client-go renewal; `patch` is not granted | The switchlet | Q1: GET + PUT renewal succeeded, patch was denied |
| The field-selector authorization is stated as measured, including streaming lists | The switchlet | Q1: allowed with `metadata.name=<own>`, denied for every other selector, for a CR, a Secret and a Lease |
| Per-switch ClusterRole and ClusterRoleBinding with `get, list, watch, delete` on the switch's fixed renewal CSR name; the manager holds these verbs | The switchlet; Enrollment step 5; Trade-offs | Q3: `create` alone does not let the switch read its CSR back |
| Lifetime: capped silently at `--cluster-signing-duration`, minimum 600 s, `notBefore` backdated 5 min; renewal computed from the issued certificate | Enrollment → Lifetime and renewal; Cluster requirements | Q2: 2-year request got 365 days; 300 s rejected; 30-day certificate valid 30 days minus 5 min from issuance |
| Approver checks spelled out as an exact allowlist; the renewal RoleBinding check is required; denied CSRs are deleted at once | Enrollment → Approver checks | Q2: approver plus CSR creator got a kubelet identity signed. Q3: `spec.username`/`groups`/`extra` cannot be forged; a revoked switch can still create CSRs; a switch can squat another switch's fixed CSR name |
| `approve` on the signer and CSR `create` called out as cluster-admin-adjacent | Security model → Controls | Q2 |
| What a revoked or compromised switch keeps: discovery, OpenAPI (every CRD schema), version, health, self-reviews, plus CSR `create` and the switch flow schema | Enrollment → Revocation; Security model (compromised row) | Q5 on kind. KKP bindings marked as an assumption to verify |
| Flow schema shape: group subject, `ByUser`, `Queue`, precedence below 9000, no lending or borrowing; seats per replica | Config delivery → Scale | Q6: a flooding switch got 429s, others unaffected; revoked switches still matched; watches hold no seats |
| Cluster requirements list the KKP items the spike could not test as assumptions to verify | Enrollment → Cluster requirements | "What kind cannot tell us about KKP clusters" |
| Step 3 exit criterion on `provisioningGeneration` now says what "cuts access" means for open watches | Migration plan | Q4 |
