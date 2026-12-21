# Resources

sonic-operator defines the custom resources below in the API group
`sonic.k8c.io/v1alpha1`. All of them are
**cluster-scoped** except `SwitchArtifact`, which is namespaced.

For the full schema of every resource, see the [API Reference](/api-reference/api).

## Core resources

### Switch

Represents a physical switch and its management connectivity.

Spec fields:

- `management.host`: switch management host or IP address.
- `management.port`: management port (string).
- `management.credentials`: reference to a `SwitchCredentials` resource.
- `macAddress`: MAC address assigned to the switch.
- `ports[]`: declared list of physical port names.
- `ztp`: the source address that identifies the switch when it requests its ZTP script
  (see [Provisioning](/usage/provisioning)).

Status fields:

- `state`: `Pending`, `Ready`, or `Failed`.
- `macAddress`: observed switch MAC address.
- `firmwareVersion`: observed SONiC OS version.
- `sku`: observed hardware SKU.
- `ports[]`: observed ports and interface references.

### SwitchInterface

Represents a single interface and its admin and operational state. The
controller creates these from discovered interfaces.

Spec fields:

- `handle`: interface handle on the device, for example `Ethernet0`.
- `switchRef`: reference to the owning `Switch`.
- `adminState`: desired admin state (`Up`, `Down`, `Unknown`).

Status fields:

- `adminState`: observed admin state.
- `operationalState`: observed operational state.
- `neighbor`: neighbor details, when available.

### SwitchCredentials

Credentials for accessing switches. The schema mirrors `core/v1.Secret`:

- `data` / `stringData`: secret payload.
- `type`: secret type.
- `immutable`: optional immutability flag.

## Feature resources

| Resource | Purpose | Documentation |
| --- | --- | --- |
| `SwitchVLAN` | Layer-2 VLAN and its members on one switch | [Layer-2 VLANs](/usage/vlans), [Authoritative VLANs](/usage/vlan-authoritative) |
| `SwitchPortBreakout` | Breakout mode of one parent port | [Port breakout](/usage/breakout) |
| `SwitchSystem` | Switch system settings | [Network resources](/usage/network-resources) |
| `SwitchManagement` | Management-plane settings | [Network resources](/usage/network-resources) |
| `SwitchVRF` | VRF | [Network resources](/usage/network-resources) |
| `SwitchPortChannel` | Port channel (LAG) | [Network resources](/usage/network-resources), [LAG and Layer 3](/usage/lag-l3-mappings) |
| `SwitchL3Interface` | Layer-3 interface addressing | [Network resources](/usage/network-resources), [LAG and Layer 3](/usage/lag-l3-mappings) |
| `SwitchStaticRoute` | Static route | [Network resources](/usage/network-resources) |
| `SwitchBGP` | BGP instance | [BGP and DHCP relay](/usage/bgp-relay) |
| `SwitchBGPPeer` | BGP neighbor | [BGP and DHCP relay](/usage/bgp-relay) |
| `SwitchDHCPRelay` | DHCP relay | [BGP and DHCP relay](/usage/bgp-relay) |
| `SwitchFRRMigration` | Migration of routing between `bgpcfgd` and unified `frrcfgd` modes | [FRR mode migration](/usage/frr-migration) |
| `SwitchACLPolicy` | ACL policy | [ACL and QoS](/usage/traffic-policy) |
| `SwitchACLBinding` | Binding of an ACL policy to interfaces | [ACL and QoS](/usage/traffic-policy) |
| `SwitchQoSMap` | QoS map | [ACL and QoS](/usage/traffic-policy) |
| `SwitchQoSBinding` | Binding of QoS settings to interfaces | [ACL and QoS](/usage/traffic-policy) |
| `SwitchScheduler` | QoS scheduler | [ACL and QoS](/usage/traffic-policy) |
| `SwitchBufferPool` | Buffer pool | [Buffers](/usage/buffers) |
| `SwitchBufferProfile` | Buffer profile | [Buffers](/usage/buffers) |
| `SwitchBufferPG` | Priority-group buffer binding | [Buffers](/usage/buffers) |
| `SwitchBufferQueue` | Queue buffer binding | [Buffers](/usage/buffers) |
| `SwitchMLAG` | MLAG pairing | [Redundancy](/usage/redundancy), [MLAG](/usage/mlag) |
| `SwitchEVPN` | EVPN instance | [EVPN/VXLAN](/usage/evpn-vxlan) |
| `SwitchEVPNPeer` | EVPN peer | [EVPN/VXLAN](/usage/evpn-vxlan) |
| `SwitchVXLANTunnel` | VXLAN tunnel endpoint | [EVPN/VXLAN](/usage/evpn-vxlan) |
| `SwitchVLANVNI` | VLAN-to-VNI mapping | [EVPN/VXLAN](/usage/evpn-vxlan) |
| `SwitchArtifact` (namespaced) | Content-addressed agent and bootstrap artifacts (agent settings, bootstrap baseline, MAC hooks) referenced from ConfigMaps | [API Reference](/api-reference/api) |

## Compiled resources

### SwitchConfig

With `--enable-switchconfig-compiler`, the manager compiles the feature resources of each `Switch` into one `SwitchConfig` named after the switch in the `sonic-switches` namespace. This is step 1 of the [target architecture](/design/target-architecture-revised). Unless delivery is enabled (see below), the `SwitchConfig` is not delivered to switches: the per-kind reconcilers configure them.

The compiler is off by default. Before enabling it, apply `config/switchconfig` (`kubectl apply -k config/switchconfig`). It creates the `sonic-switches` namespace and a Role there that lets the manager write `SwitchConfig`s and per-switch Secrets; the manager gets no cluster-wide write access to Secrets. When enabled, the compiler adds `Compiled` and `Applied` conditions to every source object and a `Compiled` condition to each `Switch`.

- Objects with `managementPolicy: Manage` are compiled into `spec`. `Observe` objects are listed in `spec.ownership.observed`. A `SwitchInterface` owns only the PORT fields it manages, listed in `spec.ownership.shared`.
- Each object is validated as its reconciler validates it. An invalid or conflicting object is left out and marked `Compiled=False` with a reason; it does not block other objects. When two objects claim the same target, the older one wins.
- Every source object gets a `Compiled` and an `Applied` condition. `Applied` is `True` once `status.appliedGeneration` of the `SwitchConfig` reaches its `metadata.generation`.
- The output is deterministic: unchanged input never produces a new generation.
- Referenced Secret values (SNMP community and user passphrases) are copied into the Secret `sonic-switches/<switch>`. The `SwitchConfig` refers to keys in it and never contains a value. Referenced Secrets are polled every 30 seconds, not watched, so a rotated value arrives within that interval. A pre-existing Secret of that name that is not controlled by the `Switch` is never taken over; the switch is marked `Compiled=False` with reason `SecretConflict`.
- A managed `SwitchFRRMigration` is compiled only once its published preflight is approved (`approvedDigest` matches `observed.adoptionDigest`) or the migration has converged; otherwise it is `Compiled=False` with reason `ApprovalRequired`. A `SwitchBGP` never sets the routing framework.
- A `SwitchVLAN` with `reconcilePolicy: Authoritative` is `Compiled=False` with reason `NotRepresentable`: removing undeclared members cannot be expressed in schema version 1, where every key absent from `spec` is foreign and never changed.
- Above the 512 KiB budget, or when the switch reports schema versions and the compiler supports none of them, the previous `SwitchConfig` is kept and the `Switch` is marked `Compiled=False`.
- The metric `sonic_switchconfig_compiled_size_bytes{switch}` reports the compiled size per switch.

#### Delivery over the agent channel

With `--deliver-switchconfig` (off by default, requires `--enable-switchconfig-compiler`), the manager also delivers each `SwitchConfig` generation to the switch's agent over the existing mTLS gRPC channel (`ApplySwitchConfig`). The agent dispatches every entry to the same `EnsureNetworkResource` backend and network journal that the per-kind write uses, in order. Each entry is applied independently, as on the per-kind path: an entry that fails does not stop the entries after it. Only a cancelled request leaves the remaining entries not attempted.

- Delivered kinds: `SwitchPortChannel`, `SwitchVRF`, `SwitchL3Interface`, `SwitchStaticRoute`, `SwitchBGP`, `SwitchBGPPeer`, `SwitchDHCPRelay`, the ACL, QoS and buffer kinds, `SwitchVXLANTunnel`, `SwitchVLANVNI` and `SwitchVLAN` (except in `Authoritative` policy; see [Layer-2 VLANs](/usage/vlans)). Their per-kind reconcilers keep recovery, observation, status and deletion, but no longer write; the delivery does. An object of a delivered kind that the compiler leaves out of the `SwitchConfig` (`Compiled=False`, for example invalid, over the size budget, or no supported schema version) is not written at all; its reconciler reports `Ready=False` with reason `NotInSwitchConfig` and the compiler's reason.
- Every delivered object passes the same checks as on the per-kind path: recovery of a recorded operation first, validation, live switch and endpoint, target binding, conflicting claims, the manager `--observe-only` and `--allow-*` gates, `managementPolicy: Manage`, and the recovery finalizer and recorded request, which are persisted before anything is sent. Claims and freshness are checked again immediately before the generation is sent. On the agent, `ApplySwitchConfig` requires `--read-only=false` and `--allow-network-config`, and each entry needs the `--allow-*` gate of its kind; if any entry is not admitted, nothing is applied.
- Kinds that keep their per-kind write path: `SwitchInterface` (admin state has a second writer), `SwitchMLAG` and `SwitchEVPNPeer` (peer freshness checks bound to the write), `SwitchEVPN` (mapping freshness check bound to the write), `SwitchFRRMigration` (approval against an observation of the same reconcile), and authoritative `SwitchVLAN`, `SwitchPortBreakout`, `SwitchManagement` and `SwitchSystem` (their own RPCs and journals). The delivery reports them as applied once their reconciler reports them verified for their current generation.
- The manager writes `status.attemptedGeneration` (immediately before the first call of a round that can change the switch, once the agent answered a read-only call on the same connection, also when the agent then refuses that call; or when the generation is found verified on the switch without a send; a round that provably sent nothing leaves it unchanged, and it is never lowered, see [Switchlet mode](/usage/switchlet#when-a-send-counts-as-attempted)), `status.ownershipAcceptedGeneration` (with `--switchconfig-ownership`, the last generation whose ownership claims the switch accepted), `status.appliedGeneration` (only when every compiled object is verified) and the `Configured`, `Running` and `Persisted` conditions to the `SwitchConfig`, and mirrors the generations to `Switch.status.switchConfigGeneration` and `Switch.status.appliedSwitchConfigGeneration`, shown by `kubectl get switches`. The `Applied` condition of each source object reports its own result, for example `ApplyFailed` with the agent's message for the object that broke a generation. Controller-driven recovery is unchanged. While a generation is not applied, the delivery retries after 15 seconds, doubling the interval for each further unapplied round of the same generation up to 5 minutes; a new generation or a source change starts again at once.
- `config/switchconfig` also grants the manager `patch` and `update` on `switchconfigs/status` in `sonic-switches`.

### Fabric

A `Fabric` groups switches (label `sonic.k8c.io/fabric=<fabric>`) for fabric-wide operations. With `--switchconfig-staged-rollout` (off by default, requires `--enable-switchconfig-compiler`), `spec.rollout` releases new `SwitchConfig` revisions to the fabric's switches in batches. See [Staged rollout](/usage/staged-rollout).

### VPC, Subnet, VPCPeering, External

Tenant intent. With `--enable-intent-compiler` (off by default, requires `--enable-switchconfig-compiler`), a `VPC` becomes a `SwitchVRF` on each selected switch, a `Subnet` a `SwitchVLAN` and `SwitchVLANVNI` on each switch of its VPC (no gateway yet: the switch agent does not support IRB), and an `External` a routed port, a VRF `SwitchBGP` and an eBGP `SwitchBGPPeer` on its border switch. Produced objects are in `Manage` policy and owned by the intent object; `Compiled` and `Applied` on the intent object aggregate theirs. `VPCPeering` is validated only. See [Tenant intent](/usage/intent).
