# API identities for containers running on the switch

Status: Draft for discussion · Tracks issue #59 · Part of #64

## Summary

`injectControlKubeconfig` copies one cluster-wide kubeconfig into every opted-in container on every switch, over plain-HTTP ZTP. The target architecture removes it in step 3 and replaces it with "per-container identities". This document makes that replacement concrete.

The proposal: a container that needs the Kubernetes API declares `apiAccess` on the `Switch`. Once the switchlet is enrolled, it generates a key for each such container, requests a client certificate named `switch:<name>:<tag>:<generation>:<container>` with its own identity, and hands the container a kubeconfig through a per-container directory. The manager's approver signs only for declared containers. The manager binds only ClusterRoles, in namespaces, that an administrator allowlisted at install time. Containers never create CSRs and never see the switchlet's key.

Decisions in `docs/design/target-architecture-revised.md` are taken as given. In particular: certificate-based switch identity through the `kube-apiserver-client` signer, one shared `sonic-switches` namespace, 30-day certificates, revocation through RBAC, and no gateway on the config path.

## What exists today

All facts in this section are taken from `feat/switchlet` at `3268888`.

**The mechanism.** `Container.InjectControlKubeconfig` (`api/v1alpha1/switch_types.go`) is used only in generated ZTP mode (`internal/ztp/generated_mode.go`, `templates/generated-mode.sh.gotmpl`):

- The manager reads one kubeconfig file, given by `--bootstrap-control-kubeconfig-file`. The default manifest (`config/manager/manager.yaml`) mounts it from the Secret `control-kubeconfig` in the operator namespace. The Secret is optional.
- If any container on a switch opts in, the file is base64-encoded and inlined into that switch's ZTP script. The same bytes go to every switch and every opted-in container.
- The script writes it to `/etc/sonic-operator/credentials/<container>/control-kubeconfig` with mode `0600`, owned by the container's `runAsUser[:runAsGroup]`. It bind-mounts that single file read-only at `/var/run/sonic-operator/control-kubeconfig` and sets `KUBECONFIG` to that path. `runAsUser` is required for opted-in containers.
- The script is served over plain HTTP at `GET /ztp`, matched by source IP. Anyone who can fetch or capture it gets the kubeconfig.
- There is no rotation. Rotating means changing the Secret and re-running ZTP on every switch.
- The feature arrived with the generated ZTP mode in commit `96b3088` ("Extend API to Bootstrap Containers inside Switch (#177)"), inherited from upstream.

**Which containers use it.** The repository names two example containers. It records nothing about what API access either of them needs:

| Container | Where it appears | Settings | Uses injection |
| --- | --- | --- | --- |
| `wirelet` (`ghcr.io/ironcore-dev/wirelet`, `ghcr.io/hardikdr/wirelet`) | `docs/usage/provisioning.md`, `config/samples/networking_v1alpha1_switch.yaml`, `internal/ztp/ztp_test.go` | `privileged: true`, `hostPID: true`, `runAsUser/Group: 65532`, args `--name=<switch> --interface=Ethernet0` | Yes |
| `sonic-agent` (`ghcr.io/giluerre/sonic-agent`, entrypoint `/switch-agent-server`) | `docs/usage/provisioning.md` (volumes example), `internal/ztp/ztp_test.go` | `runAsUser: 0`, `/var/run/dbus` mounted | No |

`sonic-agent` runs this fork's agent binary (`Dockerfile` target `sonic-agent`). The agent becomes the switchlet in step 3, so this container goes away and needs no container identity.

The target architecture also mentions "Fabriclet". Nothing in this repository refers to it.

**What the docs say they need.** `docs/usage/provisioning.md` asks for "a deliberately restricted control-cluster kubeconfig" and warns against an administrator kubeconfig. It does not name resources or verbs. Whatever access the wirelet needs is set today by whoever writes the `control-kubeconfig` Secret, outside this repository. See Open questions.

## Requirements

1. No Kubernetes credential in the ZTP script or on the provisioning network. This is the target architecture's goal applied to containers.
2. Each container has its own identity. Revoking or narrowing one container does not affect the switchlet or other containers.
3. The switchlet's key is never readable by a container through anything the operator sets up. The limits of this for privileged containers are covered under Security.
4. Whoever can edit a `Switch` cannot use it to grant arbitrary API access. The set of grantable permissions is fixed by a cluster administrator.
5. Rotation is automatic and does not need ZTP or ONIE.
6. No new component on the API path. Kubernetes authentication, RBAC and audit do the work, as for the switchlet.

## Proposal

### API

`injectControlKubeconfig` is removed in step 3. Step 1 already moves the API group with no conversion, so there is nothing to migrate. A container that needs API access declares it:

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: Switch
metadata:
  name: leaf-01
spec:
  containers:
  - name: wirelet
    image: ghcr.io/ironcore-dev/wirelet:fixed-1
    securityContext:
      runAsUser: 65532
      runAsGroup: 65532
    apiAccess:
      roles:
      - clusterRole: sonic-container-wirelet
        namespace: wirelet-system
      onRotation: Restart
```

```go
// ContainerAPIAccess requests a Kubernetes API identity for a container.
// The identity is issued only after the switchlet has enrolled.
type ContainerAPIAccess struct {
	// Roles are bound to the container's identity. Each ClusterRole and
	// namespace pair must be on the manager's allowlist.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +listType=map
	// +listMapKey=clusterRole
	// +listMapKey=namespace
	Roles []ContainerRoleBinding `json:"roles"`

	// OnRotation says what the switchlet does after it writes a renewed
	// certificate: Restart restarts the container, Reload does nothing and
	// relies on the container re-reading its credential files.
	// +kubebuilder:validation:Enum=Restart;Reload
	// +kubebuilder:default=Restart
	OnRotation string `json:"onRotation,omitempty"`
}

type ContainerRoleBinding struct {
	ClusterRole string `json:"clusterRole"`
	Namespace   string `json:"namespace"`
}
```

Rules:

- `apiAccess` requires `securityContext.runAsUser`, as `injectControlKubeconfig` does today, so the credential files can be owned by the container's user.
- Only namespaced bindings are allowed (ClusterRole bound by a RoleBinding). Cluster-wide bindings are not offered in the first version. See Open questions.
- Free-form RBAC rules are deliberately not accepted. See Alternatives.

**The allowlist.** The manager takes a file (`--container-access-config`), rendered by Helm/kustomize from one value:

```yaml
containerAccess:
- clusterRole: sonic-container-wirelet
  namespaces: [wirelet-system]
```

The same value renders the manager's own RBAC: `bind` on `clusterroles` restricted by `resourceNames` to the listed roles, and create/update/delete of `rolebindings` in the listed namespaces only. The allowlist and the manager's permissions therefore cannot drift apart. Kubernetes refuses a binding the manager may not bind, even if the file were wrong. A `Switch` that names a pair outside the allowlist gets no binding and no certificate for that container. The `Switch` reports it (see Status).

### Identity and certificate

| Field | Value |
| --- | --- |
| Subject CN (Kubernetes user name) | `switch:<switch>:<provisioningGeneration>:<container>` |
| Subject O (groups) | exactly `sonic-operator:switch-containers` |
| SANs | none |
| Signer | `kubernetes.io/kube-apiserver-client` |
| Usages | `client auth`, `digital signature`, plus `key encipherment` for RSA keys |
| Lifetime | `expirationSeconds` = same as the switch certificate (30 days by default). The signer caps it silently at `--cluster-signing-duration` and backdates `notBefore` by 5 minutes, so the switchlet schedules renewal from the issued `notBefore`/`notAfter` (spike Q2) |

The group is deliberately not `sonic-operator:switches`. That group may create CSRs and falls under the switch flow schema, and a container must have neither by default. The approver rejects any request that asks for another or an additional group.

Because the switch's generation is part of the user name, reprovisioning invalidates every container identity of the old generation. The same holds for the switch identity.

### Issuance and approval

The switchlet requests container certificates. The container never talks to the CSR API.

1. The switchlet enrolls and receives its own certificate (target architecture, steps 1 to 5).
2. The manager reconciles the `Switch`. For each container with `apiAccess` and each allowlisted role, it writes a RoleBinding (see RBAC). It then publishes the list of containers that may get an identity in `SwitchConfig.spec.containerIdentities` (container name plus `onRotation`). The switchlet already watches that object, so it needs no new watch and no read access to `Switch`.
3. For each listed container, the switchlet generates a key on the switch and creates a CSR with its own credential, under a fixed name per container. It uses the CSR `create` it already holds for its own renewal. `create` alone does not let it read the CSR back to collect the certificate (measured in the [spike](spikes/k8s-mechanics.md), Q3), so the manager adds the container CSR names to the `resourceNames` of the switch's per-switch CSR-read ClusterRole (`get, list, watch, delete`) that the target architecture already writes for the switch's own renewal CSR.
4. The approver (in the manager) approves only if all of these hold:
   - `spec.signerName` is `kubernetes.io/kube-apiserver-client`, and `spec.usages` is exactly the set above.
   - `spec.username` (set by kube-apiserver, so it cannot be forged) is `switch:<S>:<G>` in group `sonic-operator:switches`.
   - The decoded request's CN is `switch:<S>:<G>:<C>`, with the same `S` and `G` as the requester. O is exactly `[sonic-operator:switch-containers]`, and there are no SANs.
   - `Switch` `S` exists, is not being deleted, has `provisioningGeneration == G`, and the switch's own RoleBinding exists. Container access is subordinate to switch access.
   - `C` is in `spec.containers` with `apiAccess`, and at least one of its roles is allowlisted and bound.
   - `spec.expirationSeconds` is set and is no longer than the configured container lifetime.
   - No other CSR for the same CN is pending. This bounds the number of CSRs a misbehaving switchlet can create.

   Otherwise the approver sets `Denied` with a reason that names the failed check. It does not leave the CSR pending, and it deletes the denied CSR at once so that a CSR squatting a fixed name cannot block the real request. Because the switchlet may then see only the deletion, the approver also records the reason as an Event on the `Switch`.

   `spec.username` and `spec.groups` are overwritten by kube-apiserver with the authenticated identity whatever the client sends; the spike submitted forged values and the server replaced them (Q3). The check that the switch's own RoleBinding exists is required, not optional: a revoked switch keeps the group-wide CSR `create` and can still submit CSRs (Q3).
5. The signer issues the certificate. The switchlet installs it (next section) and starts or restarts the container as `onRotation` says.

RoleBindings are written before approval. A binding for a user name that has no certificate grants nothing, so it is safe to create first. This order avoids a window where a fresh certificate gets `Forbidden`.

`Switch.spec.enrollment.approval: Manual` covers the switch's first enrollment, not container certificates. Container certificates are authorised by the `Switch` spec, and the switch identity requesting them is already trusted. This is an assumption; see Open questions.

### RBAC written by the manager

Per container `C` on switch `S` at generation `G`, and per allowlisted role `(R, N)`:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  namespace: N
  name: sonic-container-<S>-<C>-<hash(R)>   # shortened with a hash if over 253 chars
  labels:
    sonic.k8c.io/switch: <S>
    sonic.k8c.io/container: <C>
  ownerReferences: [{kind: Switch, name: <S>, controller: true}]
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: R}
subjects:
- {apiGroup: rbac.authorization.k8s.io, kind: User, name: "switch:<S>:<G>:<C>"}
```

`Switch` is cluster-scoped, so the namespaced RoleBinding may name it as owner, and garbage collection removes the bindings with the `Switch`. The manager also deletes bindings when any of these happens:

- the container or its `apiAccess` is removed;
- a role pair leaves the allowlist;
- `provisioningGeneration` changes (the user name changes, so new bindings are written);
- the switch's own RoleBinding is removed (revoking a switch revokes its containers).

**Revocation.** Deleting a binding denies every new request and write from that identity at once. It does not cut watches the container already holds: the [spike](spikes/k8s-mechanics.md) (Q4) showed that authorization runs only when a watch starts, and an open watch keeps delivering until it times out, after 30 to 60 minutes with default flags or whenever the client's own `timeoutSeconds` says. Unlike the switch's own objects, the objects a container reads belong to the container's project and are not named per switch generation, so deleting and renaming them is not available here. What bounds a revoked container's reads is the maximum connection age on the switch-facing API endpoint from the target architecture (Config delivery). That limit is an assumption to verify on the target clusters. Until it is verified, a container's read access should be treated as lasting up to the server's watch timeout after revocation, or indefinitely for a malicious client.

Nothing is ever granted to the group `sonic-operator:switch-containers`. All container access comes from these per-user bindings.

The allowlisted ClusterRoles themselves are not written by the operator. They ship with the container's project or with the site's installation. The operator ships none in the first version (assumption: we do not own the wirelet's RBAC).

### Delivery to the container and rotation

On the switch, per container, everything lives under a directory that the switchlet owns:

```
/etc/sonic-operator/identities/<container>/          root:root 0755
  ..data -> ..2026_12_10_10_00_00.123/                symlink, swapped atomically
  ..2026_12_10_10_00_00.123/                          <runAsUser>:<runAsGroup> 0500
    tls.key        0400   generated on the switch, never leaves it
    tls.crt        0444
    ca.crt         0444   kube-apiserver CA from enrollment
    kubeconfig     0444   server and CA as the switchlet's own, client cert/key by path
  kubeconfig -> ..data/kubeconfig                     (same for tls.key, tls.crt, ca.crt)
```

- The directory is bind-mounted read-only at `/var/run/sonic-operator/identity`, and `KUBECONFIG=/var/run/sonic-operator/identity/kubeconfig` is set. The kubeconfig refers to `tls.crt` and `tls.key` by path, not inline, so the key appears in exactly one file.
- **A directory, not a file, is mounted.** Today's script bind-mounts a single file. A single-file bind mount pins the inode, so a file replaced on the host is never seen inside the container. Mounting the directory and swapping the `..data` symlink (the layout Kubernetes uses for projected volumes) makes rotation visible and atomic: a reader sees the old set or the new set, never a mix.
- **Renewal** follows the switch certificate's rule: at about two thirds of the lifetime, the switchlet generates a new key, gets a new certificate through steps 3 to 5, and swaps the symlink. A new key on every renewal limits how long a key copied out of the container stays useful. Old generations of the directory are deleted after the swap.
- **`onRotation: Restart`** (default) restarts the container after the swap. **`Reload`** does nothing. It is for containers known to re-read their certificate files. Assumption: plain client-go built from a kubeconfig file does not reliably pick up a rotated client certificate without a restart, so `Restart` is the safe default. This must be checked against the client-go version the wirelet uses.
- **Removal:** when a container leaves `SwitchConfig.spec.containerIdentities`, the switchlet deletes its directory.

**Who starts the container.** Today the ZTP script runs `docker run` once, before any switchlet exists. In step 3 this changes as follows. The generated script creates the empty identity directory and mounts it, but writes no credential. The container starts without a kubeconfig. Docker's `unless-stopped` policy restarts it until the switchlet has filled the directory, and with `onRotation: Restart` the switchlet restarts it once the first certificate is in place. Once the switchlet's artifact supervisor (target architecture, Lifecycle) manages helper containers, it starts them only after their identity exists. This hand-over is an assumption; see Open questions.

### Status

The switchlet cannot write `Switch` (its RBAC is its own `SwitchConfig`, Secret, Lease and `SwitchCommand`). It reports per container in `SwitchConfig.status.containerIdentities[]`: `name`, `certificateNotAfter`, and a `Ready` condition with reason (`Pending`, `Issued`, `Denied`, `Expired`, `WriteFailed`). The manager reflects this into one `Switch` condition, `ContainerIdentitiesReady`, together with its own reasons (`RoleNotAllowed`, `BindingFailed`, `SwitchNotEnrolled`).

### Load

The flow schema for switches matches group `sonic-operator:switches`. A second rule in the same flow schema (or a sibling one at the same priority level) matches `sonic-operator:switch-containers`. Without it, container traffic would land in the cluster's default flow and could not be capped together with the switches. The rule uses the same shape the spike measured for switches (Q6): `distinguisherMethod: ByUser` and `limitResponse: Queue`, so each container identity gets its own share and one cannot starve the others, and a priority level with no lending or borrowing. Renewals add one CSR per container every 20 days, which is negligible at 500 switches.

## Is name-scoped RBAC enough?

For the switchlet, yes: the target architecture fixes each object it reads to one name per switch. For containers it depends on what they read, and the repository does not say (see Open questions). The options, from narrowest to widest:

- **Fixed-name objects** (for example "my switch's `Interface` objects" if they had fixed names). The allowlisted ClusterRole cannot carry a per-switch `resourceNames`, because one ClusterRole is shared by all switches. Name scoping would need a per-switch Role written by the manager. The manager can only write a Role whose permissions it holds itself, which widens the manager's own grant. This is not in the first version.
- **Writes scoped to the own switch**, enforced by a `ValidatingAdmissionPolicy`. The policy compares `request.userInfo.username` with a field or label on the object (for example `spec.switchRef`). This works for create, update and delete. It does not work for get, list or watch, because admission does not see reads. The container's project would ship the policy along with its ClusterRole.
- **Namespace-wide reads.** A container that lists or watches by label can only be given namespace-wide read. RBAC cannot scope by label or field other than `metadata.name`. Every switch's container then reads every other switch's objects of that kind in that namespace. Whether that is acceptable depends on what those objects contain.

The proposal supports the last two and leaves fixed-name grants for later, if a real container needs them.

## Security

**What a compromised container can do.** This depends on how the container runs, not on its identity:

| Container runs as | Can reach | API access |
| --- | --- | --- |
| Non-root `runAsUser`, not privileged, no `hostPID`, no broad host mounts | Its own identity directory | Its own RoleBindings, plus what every authenticated client may do (discovery, OpenAPI including every CRD schema, version, health, self-subject reviews; measured on kind in the spike, Q5, and to verify on KKP, where addons may bind more to `system:authenticated`). It cannot create CSRs, cannot read the switchlet's key, and cannot read other containers' keys, which are not mounted into it. Its key is useful until it expires (at most 30 days) or until its bindings are deleted; watches it opened before the deletion keep delivering until they time out (see Revocation, under RBAC) |
| `privileged`, `hostPID`, `runAsUser: 0` with host mounts, or any combination that amounts to root on the host | The whole switch | Everything above, **plus** the switchlet's key (unless it is held in a TPM) and every other container's key. It can also write CONFIG_DB and stop the watchdog directly. The damage is the whole switch's identity and configuration, still bounded to that one switch |

The sample `wirelet` runs `privileged: true` and `hostPID: true`. For such a container, a separate identity gives clean audit and revocation, but no isolation from the switchlet. The proposal states this rather than hide it. Two mitigations are listed as open questions: refusing `apiAccess` on privileged containers, and requiring a TPM-held switchlet key on switches that run them.

**Comparison with today.**

| Threat | `injectControlKubeconfig` today | This proposal |
| --- | --- | --- |
| ZTP response captured | Cluster-wide control kubeconfig | No credential in it |
| One container compromised | Same kubeconfig as every switch's containers | That container's bindings on one switch |
| Revoke one container | Not possible without revoking all | Delete its RoleBindings, or remove `apiAccess`: new requests and writes are denied at once, open watches run until they time out (see Revocation, under RBAC) |
| Rotation | Manual, then re-ZTP every switch | Automatic, through the switchlet |
| Who decides the permissions | Whoever writes the `control-kubeconfig` Secret | Cluster administrator (allowlist), then the `Switch` author picks from it |

**Manager compromised.** Through RBAC writing, the manager can bind only the allowlisted ClusterRoles in the allowlisted namespaces, so the container feature adds no reach there. The approver is a different matter, and this design inherits it from the target architecture rather than changing it. The `kubernetes.io/kube-apiserver-client` signer signs any approved request whatever its subject, and Kubernetes cannot restrict `approve` by subject. Whoever controls the approver can approve any pending client CSR, including one that a compromised switch created with a privileged group in its subject. The approver's subject checks are therefore the security boundary. The spike measured this (Q2): a CSR created by one ServiceAccount and approved by another was signed for a kubelet identity (`system:node:<node>`, `O=system:nodes`), which the node authorizer then treated as that kubelet. Only `system:masters` was refused, by the `CertificateSubjectRestriction` admission plugin, which still has to be confirmed as enabled on KKP. Two consequences:

- The manager must not also hold CSR `create`. With both, it could mint certificates for itself without any switch.
- The approver must allowlist the subject exactly (CN pattern, one fixed group, no SANs) rather than denylist known-dangerous groups.

Container identities add more requests of the same shape, not a new capability.

## Failure modes

| Situation | Effect | Recovery |
| --- | --- | --- |
| Switchlet not yet enrolled | Container runs without a kubeconfig and restarts until one appears | Automatic after enrollment |
| Role pair not allowlisted | No binding, CSR denied, `ContainerIdentitiesReady=False, RoleNotAllowed` | Fix the allowlist or the `Switch` |
| Container not declared, or generation mismatch | CSR denied with reason | None needed: this is the protection working |
| Manager down | No new bindings or approvals. Existing certificates work until expiry | Automatic when the manager returns. Up to 30 days of headroom |
| Switch offline past container cert expiry | Container's API calls fail once the switch reconnects | Switchlet requests a new certificate as soon as its own works; if its own expired too, it re-enrolls first |
| Container does not reload and `onRotation: Reload` was set wrongly | Keeps using the old certificate until it expires, then fails | Set `Restart`. `certificateNotAfter` in status makes the coming expiry visible |
| Switchlet crashes mid-rotation | Old `..data` target still in place and valid | Next start finds the incomplete directory, deletes it, and retries |
| Reprovisioning (`provisioningGeneration` bumped) | All container identities of the old generation are denied new requests and writes immediately. Watches they already hold run until they time out (see Revocation) | New identities are issued after re-enrollment |
| Long switch or container names | The user name may exceed 64 characters, the X.509 upper bound for CN in RFC 5280 | See Open questions |

## Alternatives

**ServiceAccount token per container, requested by the switchlet.** The manager creates one ServiceAccount per container in a fixed namespace. The switchlet holds `create` on `serviceaccounts/token`, restricted by `resourceNames` to its own containers' ServiceAccounts. It writes short-lived bound tokens (about 1 hour) into the same identity directory.

- For: no dependency on the client-certificate signer, so it works on managed control planes. Deleting the ServiceAccount revokes immediately at authentication, not just at authorisation. Short token lifetime. Plain ServiceAccount subjects in RBAC.
- Against: a bearer token minted in the cluster and copied to the switch, where the proposal's key is generated on the switch and never travels. Tokens expire after about an hour, so the container fails within an hour of the switchlet losing the API; certificates last 30 days. 500 switches times N containers means as many ServiceAccounts, plus hourly token requests. It is also a second identity model next to the switchlet's certificates, with its own revocation path.
- The target architecture rejected ServiceAccount tokens for the switch itself because they would travel over the provisioning network. That reason does not apply here: the switchlet would fetch them over its authenticated connection. The reasons above still favour certificates, but this is the closest alternative. If the maintainers rank managed-cluster support or authentication-level revocation higher, it should be chosen instead.

**Free-form RBAC rules on the `Switch`.** `apiAccess.rules` with `apiGroups/resources/verbs`, turned into a Role by the manager. Rejected. Kubernetes lets the manager write only rules it holds itself, so the manager would need broad permissions or `escalate`. Anyone who may edit a `Switch` could then grant themselves those permissions through a container. That breaks requirement 4.

**Share the switchlet's credential.** Mount the switchlet's kubeconfig into containers. Already ruled out by the target architecture: the switchlet's credential is never shared.

**Local API proxy in the switchlet.** Containers talk to a localhost endpoint, and the switchlet forwards with its own credential after filtering. Rejected. It makes the switchlet an authorisation component that re-implements RBAC. The audit log would attribute container actions to the switch. It also puts a new component on the API path.

**Keep `injectControlKubeconfig` and only move it out of ZTP.** For example, the switchlet fetches the shared kubeconfig from a Secret. This removes exposure on the provisioning network, but the credential stays shared by every switch, cannot be revoked per container, and is not rotated. Rejected as the target. It could serve as a stopgap if step 3 has to ship before this design is built.

## Implementation outline

Proposed issues, to be filed once this design is agreed:

1. API: add `Container.apiAccess`, remove `injectControlKubeconfig` and `--bootstrap-control-kubeconfig-file`, and remove the `control-kubeconfig` volume from the manager manifest. Update `docs/usage/provisioning.md` and the sample.
2. Manager: allowlist file and flag, Helm/kustomize rendering of the allowlist into the manager's RBAC, RoleBinding reconciliation, and `SwitchConfig.spec.containerIdentities`.
3. Approver: container CSR rules above, with unit tests for every deny reason.
4. Switchlet: key generation, CSR, identity directory with symlink swap, renewal, `onRotation`, status reporting.
5. Generated ZTP: create and mount the empty identity directory instead of writing a kubeconfig.
6. Flow schema: match `sonic-operator:switch-containers`.
7. VLAB e2e: a container gets an identity, is denied another switch's objects, loses access when its binding is deleted, and survives rotation.

## Open questions

These need an answer from the maintainers. The proposal above does not depend on guesses for them, but some defaults would change.

- [ ] **What does the wirelet actually read and write?** Which API groups, kinds, verbs, and in which namespace? Does it list by label or read fixed names? Who owns its ClusterRole today? This decides whether namespace-wide reads are acceptable.
- [ ] Is anything other than the wirelet expected to need an identity (for example "Fabriclet")? Does that change the first version's scope?
- [ ] Should `apiAccess` be refused, or need an explicit acknowledgement, on `privileged`, `hostPID` or `runAsUser: 0` containers, given that they can read the switchlet's key?
- [ ] Should container certificates follow `Switch.spec.enrollment.approval: Manual` on first issuance, or is the `Switch` spec authority enough (the assumption above)?
- [ ] Is a cluster-wide binding (ClusterRoleBinding) ever needed, or are namespaced bindings enough?
- [ ] Container certificate lifetime: the same 30 days as the switch, or shorter?
- [ ] Is `onRotation: Restart` acceptable as the default for the wirelet, or does it reload its certificate files?
- [ ] Hand-over of container start from the ZTP script to the switchlet: is "start without credential and restart until present" acceptable in step 3, or must the switchlet start containers from step 3 on?
- [ ] Name length: `switch:<name>:<tag>:<generation>:<container>` can exceed 64 characters. Do we cap `Switch` and container name lengths, or rely on the signer and kube-apiserver accepting longer CNs (to be tested on the target clusters)? The same question applies to the switch identity itself.
- [ ] ServiceAccount tokens (Alternatives) or certificates: confirm certificates, given that managed control planes without a client-certificate signer are already out of scope.

## Changed after the spike

Aligned with the Kubernetes mechanics spike ([spikes/k8s-mechanics.md](spikes/k8s-mechanics.md)) and the matching edits in the target architecture:

- Issuance step 3: container CSRs use fixed names, and the switch's per-switch CSR-read ClusterRole covers them, because `create` alone does not let the switchlet read a CSR back (Q3).
- Approver: denied CSRs are deleted at once and the reason is recorded on the `Switch`; the switch-RoleBinding check is required because revoked switches can still create CSRs; `spec.username`/`spec.groups` cannot be forged (Q3).
- Lifetime: capped at `--cluster-signing-duration`, `notBefore` backdated 5 minutes, renewal scheduled from the issued certificate (Q2).
- Revocation (new paragraph), the comparison table and failure modes: deleting bindings is no longer "immediate" for watches already open (Q4). The bound is the switch-facing endpoint's maximum connection age, an assumption to verify on the target clusters.
- Load: the container rule uses `ByUser`, `Queue` and no lending or borrowing, as measured for switches (Q6).
- Security: the authenticated-client baseline is listed as measured on kind and to verify on KKP (Q5); the kubelet-identity result is cited for the approver boundary (Q2).
