# Tenant intent: VPC, Subnet, VPCPeering, External

Device resources describe one switch at a time. The intent kinds describe a tenant network once, and the intent compiler turns them into device resources for every affected switch. The device resources then go through the `SwitchConfig` compiler and the write gates, exactly like device resources that a network engineer writes.

**Not every change is staged.** The [staged rollout](/usage/staged-rollout) only holds what reaches a switch through its `SwitchConfig`. `SwitchVLAN` (the VLAN and its member ports, so every change to a Subnet's `attachments`) and `SwitchEVPN`/`SwitchEVPNPeer` (the advertisement of the Subnets) are still written by their per-kind reconcilers, which write a change to every affected switch at once.

The intent compiler is off by default. It needs the manager flags `--enable-switchconfig-compiler` and `--enable-intent-compiler`.

| Intent kind | Produces, per switch | Status |
| --- | --- | --- |
| `VPC` | `SwitchVRF` on every selected switch | Compiled |
| `Subnet` | `SwitchVLAN` (members from `attachments`) and `SwitchVLANVNI` (L2VNI) on every switch of the VPC. **No gateway**: see [No gateway yet](#no-gateway-yet) | Compiled; condition `Gateway=False` |
| `External` | `SwitchL3Interface` (routed port in the VPC's VRF), `SwitchBGP` (VRF instance with the VPC's Subnet prefixes as `network` statements; see [Advertised prefixes](#advertised-prefixes)), `SwitchBGPPeer` (eBGP to the external router) on the border switch | Compiled; the Subnet prefixes are not reachable while Subnets have no gateway |
| `VPCPeering` | nothing | Validated only: route leaking between VRFs is not in `SwitchConfig` schema version 1, so it reports `Compiled=False`, reason `NotRepresentable` |

All intent kinds are cluster-scoped, so that the device resources they produce can carry an owner reference to them.

## The admission policy that reserves the intent layer's device objects

The intent compiler's own records (below) keep a forged device resource from moving ports between tenants, but they cannot keep a user who may write device resources from changing a produced object on its way to the switch. `config/intent-products` (included in `config/default`) therefore installs a `ValidatingAdmissionPolicy` and its binding, both named `<prefix>intent-products` and labelled `sonic.k8c.io/policy=intent-products`, with `failurePolicy: Fail` and validation action `Deny`. It applies to `switchvrfs`, `switchvlans`, `switchvlanvnis`, `switchl3interfaces`, `switchbgps` and `switchbgppeers` (create, update, delete) and to the status of `vpcs`, `subnets`, `vpcpeerings` and `externals` (update). It exempts exactly two users: the manager's ServiceAccount (`system:serviceaccount:sonic-operator-system:sonic-operator-controller-manager` as `config/default` deploys it; change the match condition `not-the-intent-manager` when you deploy it under another namespace or name prefix) and the garbage collector (`system:serviceaccount:kube-system:generic-garbage-collector`), which deletes the products of a deleted intent object. Everybody else is refused:

- creating a device resource that has a controller or other owner reference to a `VPC`, `Subnet`, `VPCPeering` or `External`, one of the labels `sonic.k8c.io/intent` or `sonic.k8c.io/intent-name`, the finalizer `sonic.k8c.io/intent-vlan`, one of the annotations `sonic.k8c.io/intent-released` or `sonic.k8c.io/intent-released-by`, or a name or `generateName` that starts with a reserved prefix: `vpc-`, `subnet-` (which covers `subnet-held-`) or `external-`, the prefixes of every name the intent compiler writes;
- updating such an object, or updating any device resource so that it becomes one (so no label, owner reference, finalizer or annotation can be added or removed, and a released `SwitchVLAN` or placeholder cannot be edited);
- deleting a device resource that still has an owner reference to an intent object, an intent label or the finalizer `sonic.k8c.io/intent-vlan` (a live product);
- writing the status of an intent object.

Deleting a **released** `SwitchVLAN` or a placeholder (no owner reference, no intent label, no finalizer, only the release annotations) is admitted for anybody whom RBAC allows to delete `SwitchVLAN`s: this is the documented clean-up, and it says "the VLAN is gone from the switch". Deleting one whose VLAN is still on the switch frees its VLAN ID and ports for another tenant, so grant delete on `switchvlans` only to those who clean up switches. Choose names for your own device resources that do not start with a reserved prefix; the examples in this documentation do not. Break glass: an administrator who must change a product by hand deletes the binding, makes the change and recreates the binding.

The manager checks at startup whether the policy is in force for its own user name (it reads its user name with a `SelfSubjectReview` and lists the labelled policies and bindings; it needs `list` on `validatingadmissionpolicies` and `validatingadmissionpolicybindings`). It cannot tell whether the policy text was changed, only whether a policy with that label fails closed, exempts the manager's user name and is bound with `Deny`. **Without the policy, write access to device resources is write access to tenant membership**: whoever may create or update `SwitchVLAN`s may change which ports are in a tenant's VLAN on the switch, and the intent compiler can only report and undo such changes after the fact. The manager then still starts, but logs a warning and every `VPC`, `Subnet`, `External` and `VPCPeering` reports the condition `ProductPolicy=False`, reason `PolicyMissing`, naming the problem, until the policy is installed and the manager restarted.

## Rules the intent compiler keeps

- **Always `Manage`.** Every produced object has `managementPolicy: Manage`. It still needs the same manager and agent write gates as any other `Manage` object; the intent compiler opens none.
- **Owned and cleaned up.** Every produced object is named `<kind>-<intent name>[-<switch>]-<hash>`, has a controller owner reference (with `blockOwnerDeletion`) to its intent object, and has the labels `sonic.k8c.io/intent=<kind>` and `sonic.k8c.io/intent-name=<name>`. Deleting the intent object lets the garbage collector delete them. A produced object that is no longer needed, for example because a switch no longer matches the VPC's `switchSelector`, is deleted at once, except a `SwitchVLAN` with members, which is released (see [Ports and attachments](#ports-and-attachments)).
- **Never adopts, and never trusts an owner reference.** An object with the name the intent compiler would use, but without its owner reference, is never changed: the intent object reports `Compiled=False`, reason `ConflictingClaim`. An owner reference is no evidence of who created an object: anyone who can create a device resource can set a controller reference to an intent object's UID. The intent compiler therefore treats such an object as its product only as far as its own records prove: a `SwitchVLAN`'s members are the Subnet's only when the Subnet's status records them (see **Members are recorded** under [Ports and attachments](#ports-and-attachments)). The intent compiler also does not create an object whose switch target (VLAN ID, VRF name, interface, BGP instance, neighbor) a device resource outside the intent layer already claims on that switch, because the `SwitchConfig` compiler would then drop both claims. Such an object is left out and reported; if the intent compiler had already created it, because the other object appeared later, its own object is kept exactly as it is (deleting it could take a running tenant's VLAN or route off the switch), and the `SwitchConfig` compiler refuses both claims until one of them goes. The other switches are not blocked. When the target is claimed by a product of **another intent object** (which only an edited or restored status can cause, see **Stable allocation**), the running products of both stay exactly as they are and both report `ConflictingClaim`: a running tenant is never torn down, and a `SwitchVLANVNI` is never changed to map another tenant's VLAN.
- **Updates only its own fields.** On update it sets the spec, its two labels and its owner reference. Finalizers, annotations and status that other controllers keep on the object are left as they are.
- **Stable allocation.** VLAN IDs, VNIs and route targets of a `Subnet` and the VRF name of a `VPC` are allocated once and recorded in the intent object's status (`status.vlanID`, `status.vni`, `status.routeTarget`, `status.vrf`) before any device resource refers to them. They are never changed afterwards, so they survive manager restarts. Each is the lowest free value of its range that no other intent object records, that no device resource produced for another intent object uses, and that no device resource outside the intent layer uses on any switch. Allocation reads the API server, not the cache, and each intent kind has a single worker, so the same value is never handed out twice. If two intent objects record the same value anyway (only possible when someone restores or edits their status), one keeps it and the other reports `ConflictingClaim` and produces nothing: an object that has device objects (recorded in its `status.deviceObjects`, which only the manager writes) always keeps it against one that has none, so a running tenant is never torn down for a newcomer; otherwise the older one keeps it, and between objects created in the same second (creation times have one-second resolution) the one with the lower UID, never the one with the lower name. The same rule decides between Subnets of a VPC with overlapping prefixes and between `External`s on the same switch for the same VPC or interface. When a Subnet records values, the Subnets that record one of them or overlap its prefix are reconciled again at once.
- **A lost status is re-learned, not re-allocated, and only from evidence that holds.** A `VPC` or `Subnet` whose status was lost (for example restored from a backup without status) still has its device resources, and neither a `SwitchVRF`'s `name` nor a `SwitchVLAN`'s `vlanID` can be changed. Such an object takes its VRF name, or its VLAN ID, VNI and route target, from its own products and records them again; it is never handed new values, and no other VPC or Subnet is handed a value that a product of another intent object still uses. Owner references and labels can be written by anyone who can create a device resource, so a product is evidence, never authority. A value is re-learned only when **all** of these hold, and otherwise the object reports `Compiled=False`, reason `ConflictingClaim` (naming the reason), records nothing and leaves every object as it is:
  - every device resource whose controller reference names the object's UID is exactly what the intent compiler writes for it: its product name for its switch, both intent labels, the controller reference by name, the policies it writes (and, for a `SwitchVLANVNI`, a single route target that is both import and export and a route distinguisher that ends in the VLAN ID), on a switch the VPC selects now;
  - they all agree on one value, and for a Subnet at least one switch has both its `SwitchVLAN` and its `SwitchVLANVNI`;
  - the values are ones the allocator hands out: a VRF name `VrfVpc<n>`, a VLAN ID and VNI inside `--intent-vlan-range` and `--intent-vni-range`, and the route target `<--intent-route-target-asn>:<vni>`. After a range or ASN change, a lost status with older values is therefore not re-learned;
  - no other intent object records one of the values in its status, no product of another intent object uses one, and no device resource outside the intent layer uses one. A `SwitchVLAN` that a Subnet released counts as outside the intent layer, so a Subnet that lost its status while one of its VLANs is released is not re-learned until that `SwitchVLAN` is cleaned up.

  A forged "own" product can therefore never move a Subnet onto another tenant's or a foreign object's VLAN, VNI or route target, or a VPC onto another VPC's VRF. At most it hands the object values that nobody uses, which the allocator could have handed out as well. To recover from a refusal, delete the device resources that claim to be the object's products but are not. **If they are the object's own products** (typically after `--intent-vlan-range`, `--intent-vni-range` or `--intent-route-target-asn` changed and the status was lost), do not delete them: restore the previous flags, so that the values are re-learned, or delete the Subnet, whose finalizer then releases its `SwitchVLAN`s with members (they keep the VLAN ID and the ports held, see [Ports and attachments](#ports-and-attachments)); recreate it afterwards. Deleting a refused Subnet's own `SwitchVLAN` does not free it: its finalizer `sonic.k8c.io/intent-vlan` keeps it until the Subnet compiles again or is deleted. A lost status also loses the records of released `SwitchVLAN`s (see [Ports and attachments](#ports-and-attachments)), so those are no longer taken back. `External` and `VPCPeering` allocate nothing: an `External` uses its VPC's VRF and its own interface, so they have no value to re-learn.
- **A transient problem keeps the network running.** While the VPC has no VRF yet, or its selector or the Subnet's gateway is invalid, the existing device resources are left unchanged. While a switch has no `Manage` `SwitchVXLANTunnel`, or more than one (for example while the tunnel is deleted and recreated, or replaced by a new object), the Subnet's `SwitchVLAN` and `SwitchVLANVNI` on that switch are left unchanged and the Subnet reports `Compiled=False`, reason `DependencyMissing`, naming the switch; the other switches are written as usual, and the switch's objects are updated again once it has exactly one tunnel. While a border switch has no single default-VRF `SwitchBGP`, an `External`'s device resources are left unchanged. A deleted VPC removes the device resources of its Subnets and Externals.
- **One port check at a time.** The `Subnet` and `External` reconcilers share a lock: each reads which ports are in use and writes its own device resources before the other one reads. A Subnet attachment and an `External` on the same port can therefore not both pass the check.

| Flag | Default | Meaning |
| --- | --- | --- |
| `--intent-vlan-range` | `1000-2999` | VLAN IDs allocated to Subnets |
| `--intent-vni-range` | `100000-199999` | VNIs allocated to Subnets |
| `--intent-route-target-asn` | `65000` | Two-octet ASN of the route targets, `<asn>:<vni>` |

Changing a range later does not move values already allocated.

## Conditions

Each intent object has two conditions that aggregate the conditions the `SwitchConfig` compiler writes on the produced device resources:

- `Compiled` is `True` when every produced object is `Compiled=True` for its current generation. It is `False` when the intent object itself cannot be compiled (reasons `DependencyMissing`, `ConflictingClaim`, `InvalidConfiguration`, `AllocationExhausted`, `NotRepresentable`, `NoSwitches`) or a produced object is `Compiled=False` (reason `DeviceObjectNotCompiled`, the message names the object and its reason). It is `Unknown` with reason `Pending` while the `SwitchConfig` compiler has not processed every produced object yet.
- `Applied` is `True` when every produced object is `Applied=True`, `False` when one is `Applied=False` (for example `RolledBack`), and `Unknown` while the switches have not applied the generation yet.

`status.deviceObjects` lists the produced objects and `status.switches` the switches the intent object is compiled for. An object that claims to be a Subnet's product, but that the Subnet's member record does not prove the intent compiler wrote, is not listed while it is kept unchanged, so that a forged product never makes a new Subnet look like a running one.

A fourth condition, `ProductPolicy`, is set to `False` (reason `PolicyMissing`) on every intent object while the admission policy of [the intent layer](#the-admission-policy-that-reserves-the-intent-layers-device-objects) is not in force; it is absent otherwise.

A `Subnet` has a third condition, `Gateway`. It is `False` with reason `IRBNotSupported` (see [No gateway yet](#no-gateway-yet)).

## No gateway yet

A `Subnet` is a Layer-2 segment stretched over EVPN, **without a routed gateway**. The switch agent refuses a VLAN interface (`Vlan<id>`, an SVI) on a VLAN that has an L2VNI mapping, whichever of the two is written first, because it does not support IRB. A `SwitchConfig` generation that contains both fails on the second one and, with the transaction engine, is rolled back, so that every other change to that switch is held as long as the Subnet exists. The intent compiler therefore produces no gateway `SwitchL3Interface`; `spec.gateway` is validated and reported in the `Gateway` condition, but not configured. A gateway `SwitchL3Interface` produced by an earlier version is deleted.

Consequences:

- Hosts in a Subnet reach each other across leaves (L2VNI), but nothing routes for them: traffic between Subnets, and between a Subnet and an `External`, has no gateway.
- An `External`'s BGP instance carries the VPC's Subnet prefixes as `network` statements. With no connected route for them in the VRF, FRR does not advertise them (`bgp network import-check`, FRR's default); the external router's routes are still imported into the VRF.

Gateways need agent support for an SVI on an L2VNI VLAN (asymmetric or symmetric IRB), with tests on switches. That change to the agent's checks is outside the intent layer.

## Adding a Subnet to a running fabric

The switch agent applies a new or changed L2VNI mapping only while no BGP neighbor of the switch is up, once EVPN advertisement (`advertise-all-vni`) is enabled: otherwise it refuses the mapping (`shutdown neighbors before initialized mapping changes`). This holds for every `SwitchVLANVNI`, also for those a Subnet produces. On a leaf whose EVPN and BGP neighbors are up, a new Subnet's `SwitchVLANVNI` is therefore refused at apply time: the generation fails (with the transaction engine it is rolled back, and other changes to that leaf are held until the generation applies), the `SwitchVLANVNI` and its Subnet report `Applied=False` with the agent's message. To add a Subnet, the platform team has to take the leaf's BGP neighbors down for the change (`adminState: Down` on its `SwitchBGPPeer`s), one leaf at a time, and bring them up again. Adding mappings to a running leaf without that needs an agent change.

## The fabric underlay

The intent layer describes tenants, not the fabric. A platform team provides per leaf, once:

- a `SwitchVXLANTunnel` in `Manage` policy (one per switch: the Subnet's L2VNI uses it, and its source address is the route distinguisher's first part, `<source>:<vlan>`);
- the underlay `SwitchBGP` (default VRF) and `SwitchBGPPeer`s; an `External` takes the ASN and router ID of the border switch's default-VRF `SwitchBGP` for the VPC's BGP instance;
- a `SwitchEVPN` and the `SwitchEVPNPeer`s, with a `mappingSelector` that selects the produced `SwitchVLANVNI`s:

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchEVPN
metadata:
  name: leaf1-evpn
spec:
  switchRef:
    name: leaf1
  managementPolicy: Manage
  tunnel: vtep
  adminState: Up
  mappingSelector:
    matchLabels:
      sonic.k8c.io/intent: Subnet
```

`mappingSelector` (on `SwitchEVPN` and on `Leaf` `SwitchEVPNPeer`s) adds the `Manage` `SwitchVLANVNI`s of the same switch that match it **and are verified products of a Subnet** to `mappingRefs`. A label can be set by anyone who can create a `SwitchVLANVNI`, so a label alone selects nothing: the `SwitchConfig` reconciler selects a mapping only when an existing Subnet is its controller (name and UID), it has the Subnet's product name and labels, and its VLAN ID, VNI and route targets are those in the Subnet's status, which only the intent compiler writes. Every other mapping still has to be listed in `mappingRefs` by the platform team. The `SwitchConfig` reconciler recompiles a switch when a Subnet's allocation changes or the Subnet goes, and when a mapping's labels or owner references change (neither bumps its generation), and the compile inputs digest that the [staged rollout](/usage/staged-rollout) compares (`status.switchConfigInputs`) records, for each selectable mapping, whether it is verified and, if so, its labels, so a switch never counts as compiled against a verification the compiler has not seen. Unlike an explicit reference, a selected mapping that is not compiled is left out without excluding the EVPN object, so one tenant's broken Subnet cannot take down EVPN for the whole switch. A `SwitchEVPNPeer` carries at most 16 import and 16 export route targets in schema version 1: selected mappings are added oldest first (by creation time of the `SwitchVLANVNI`, then VLAN ID) while they fit, and a mapping that does not fit is left out of the generation (its `SwitchVLANVNI` reports `Compiled=False`, reason `NotRepresentable`, and so does its Subnet) instead of the peer. A new Subnet therefore never displaces a running one, even when it is given a lower VLAN ID that an earlier Subnet freed. A mapping left out at one peer is left out of the whole generation: its L2VNI is not configured, no selector selects it, and an explicit `mappingRefs` entry of a `SwitchEVPN` or `SwitchEVPNPeer` that names it is skipped in that generation, so no peer permits a route target of a VNI that is not configured. A `Leaf` EVPN peer that is left with no route target at all because of this is not activated (`Compiled=False`, reason `DependencyMissing`, naming the left-out mappings).

A selector that selects no compiled mapping is not an EVPN policy. A shared underlay `SwitchBGPPeer` whose `Leaf` `SwitchEVPNPeer` has no `mappingRefs` goes `Up` only when the selector selects at least one verified Subnet mapping on the switch, and such an EVPN peer is compiled only when at least one selected mapping is compiled; otherwise both report `Compiled=False`, reason `DependencyMissing`. An EVPN peer is never activated with empty route target lists.

Every Subnet has its own route target and every Subnet of a VPC is placed on every switch of the VPC, so this is a hard ceiling per leaf: at most 16 route targets minus those the platform's own mappings and `importRouteTargets` use on that peer, across all VPCs of the leaf. With one platform route target that is 15 intent Subnets per leaf; the 16th Subnet on a leaf is not advertised there. An empty selector is refused, because it would select every mapping.

Only the `SwitchConfig` compiler resolves `mappingSelector`. EVPN and EVPN peers are still written by their per-kind reconcilers, which refuse an object that sets it and write nothing for it (reason `DependencyNotReady`). The per-kind check that lets a shared underlay `SwitchBGPPeer` go `Up` only with an explicit EVPN policy also still counts only `mappingRefs`, so with `--deliver-switchconfig` such a neighbor is refused until its EVPN peer has explicit references. Until EVPN moves to `SwitchConfig` delivery or the switchlet, a selector therefore takes effect only on switches that apply their `SwitchConfig` themselves.

## Ports and attachments

The intent kinds are cluster-scoped and a VPC's `switchSelector` is free-form, so whoever can create intent objects can reach every port of every selected switch. Until intent objects are scoped to tenants, grant create and update on `vpcs`, `subnets` and `externals` only to the platform team (or through a policy that restricts the switches and ports a tenant may name).

The intent compiler checks each port before it writes it, on the same switch:

- A new `Subnet` attachment is left out (reason `ConflictingClaim`, the other attachments are written) when the port is a routed interface (any `SwitchL3Interface` with that name, including an `External`'s), a member of a `SwitchPortChannel`, a member of a `SwitchVLAN` outside the intent layer, a member of a VLAN of a Subnet of **another VPC**, or already the untagged member of another Subnet's VLAN. Ports of one VPC may be tagged members of several of its Subnets.
- The check also counts what **other Subnets ask for**, not only what is already written. Another Subnet precedes this one when it runs and this one does not, otherwise when it is older, otherwise when it has the lower UID (see **Stable allocation**). A port that a preceding Subnet of another VPC asks for, or asks for untagged while this one asks for it untagged as well, is kept for that Subnet even before it has written anything. Of two new Subnets of different VPCs that ask for the same port, the older one therefore gets it in whatever order they are reconciled; a running Subnet is never kept from a port it already records by a newcomer. An `External` likewise does not take a port that a preceding Subnet asks for.
- An `External` is not written (reason `ConflictingClaim`) when its interface is a member of any `SwitchVLAN` or of a `SwitchPortChannel`. The check runs only before the `External`'s routed interface exists, so that the first claim of a port stays.
- A `Subnet` whose prefix overlaps the prefix of another Subnet of the same VPC that keeps it produces nothing (reason `ConflictingClaim`), because both gateways would be in the same VRF. The Subnet with device objects keeps it, otherwise the older one (see **Stable allocation** above). Subnets of different VPCs may use the same prefix.
- Of two `External`s on the same switch for the same VPC or the same interface, the one with device objects keeps it, otherwise the older one; a running `External` is never torn down for one created later, whatever its name.

## Advertised prefixes

An `External`'s `SwitchBGP` carries the prefixes of the VPC's Subnets that the intent layer does not refuse: a Subnet is left out while it has no complete allocation (for example `AllocationExhausted`, or a lost status whose products disagree), and when another Subnet that keeps them records the same values or has an overlapping prefix in the same VPC. These checks depend only on what the Subnets' specs and statuses record (allocations and recorded device objects) and their ages, not on the live state of switches or device resources, so a Subnet that is transiently not compiled (for example while a switch's VXLAN tunnel is replaced) keeps its prefix, and a newcomer never withdraws the prefix of a running Subnet. A Subnet whose products are refused on some switches only (for example a `ConflictingClaim` of one attachment or one switch) is not refused as a whole and keeps its prefix.

`SwitchVLAN`s are still written by the per-kind VLAN reconciler with reconcile policy `Additive` and deletion policy `Orphan`, which never removes a member or a VLAN from the switch. The intent compiler does not pretend otherwise:

- **A removed attachment stays.** When an attachment is removed from a Subnet, or its `tagged` flag changes, the member is kept in the Subnet's `SwitchVLAN` as it is, and the Subnet reports `Compiled=False`, reason `NotRepresentable`. Because the port is still listed there, it cannot be attached to a Subnet of another VPC, and moving a port to another Subnet of the same VPC untagged is refused. To move a port, delete the Subnet (see below) and clean up the switch.
- **Members are recorded.** Before a `SwitchVLAN` of a Subnet carries a port, the port is recorded in the Subnet's `status.vlanMembers` (per switch); the record also gets an entry, possibly empty, for every switch whose `SwitchVLAN` the intent compiler writes. Only the manager writes a Subnet's status (`subnets/status`), so the record is the evidence of which members the intent compiler put there:
  - A member of the Subnet's `SwitchVLAN` that the record does not list is never kept on trust. When the record lists the switch, or lists other device resources of the Subnet but not this `SwitchVLAN`, the intent compiler did not write the member: it stays only when an attachment of the Subnet asks for it and the port passes the check of a new attachment (see above); otherwise it is removed from the `SwitchVLAN` and reported (`ConflictingClaim`). A user who can create `SwitchVLAN`s, but not intent objects, can therefore not put another tenant's port into a Subnet's VLAN and VNI by creating the Subnet's product first with a controller reference to it.
  - An unrecorded member is adopted only with positive evidence that the intent compiler wrote it before its status was lost or before it recorded members, never because a `SwitchVLAN` with the product name and a controller reference exists:
    - **Upgrade.** A status written by a version without member records lists the Subnet's device objects (`status.deviceObjects`) but is not marked `status.vlanMembersRecorded` (this version marks every status it writes). For a `SwitchVLAN` that such a status lists, on a switch it does not record yet, the members an attachment asks for are recorded when each passes the check of a new attachment (a port that is also in a platform `SwitchVLAN` or a port channel is accepted: the old version put it there); other members, or a member that fails the check, keep that switch exactly as it is (nothing is created or changed there) and the Subnet reports `ConflictingClaim` naming the member. The status stays unmarked until every listed switch is recorded.
    - **Lost status.** A Subnet that still carries its finalizer `sonic.k8c.io/intent-subnet` (which only the manager adds) but whose status records no VLAN ID has run before and lost its status. When its values are re-learned (see **A lost status is re-learned**), the members of its own `SwitchVLAN`s are re-learned with them, each only if it passes the check of a new attachment; otherwise that switch is kept as it is and the Subnet reports `ConflictingClaim` ("its status was lost").
    - **Otherwise** (a new Subnet, whose status records nothing yet): an unrecorded member of a `SwitchVLAN` that claims to be the Subnet's product is never adopted. When it conflicts with what another tenant asks for, the switch is kept exactly as it is and the Subnet reports `ConflictingClaim` ("does not record (the intent compiler did not write them)"); otherwise the member is removed and reported.

    To resolve a refusal, remove the ports that are not the Subnet's from the switch and from the `SwitchVLAN`, or add an attachment for a port that is.
  - **The record is bounded.** A Subnet records at most 512 members per switch and 4096 in all, so that its status stays far below the size limit of an object. A new attachment beyond that is left out and reported (`NotRepresentable`); recorded ports are never dropped.
  - A recorded port is held by the Subnet even while its `SwitchVLAN` does not exist: no Subnet of another VPC, and no `External`, gets it. A `SwitchVLAN` that someone deletes while the Subnet exists (its finalizer `sonic.k8c.io/intent-vlan` holds it until the members are recorded) is written again from the record, with all recorded members.
  - The record of a switch is dropped once a released `SwitchVLAN` that the Subnet's status records holds at least its members.

  Device resources are still switch-level access: whoever can write `SwitchVLAN`s directly can put any port into any VLAN on a switch, and a `SwitchVLAN` in `Orphan` deletion policy that such a user deletes leaves its members on the switch where the intent layer cannot see them. A member that the intent compiler removes from a forged product may already have reached the switch; remove it there too. Grant write access to device resources only to the platform team.
- **A VLAN with members is released, not deleted.** When a Subnet is deleted (it carries the finalizer `sonic.k8c.io/intent-subnet` for this), its VPC is deleted, or a switch leaves the VPC, a produced `SwitchVLAN` that has members is released: it loses its owner reference and intent labels, is set to `managementPolicy: Observe`, and gets the annotation `sonic.k8c.io/intent-released`, which names the VLAN, its members and the former owner, and `sonic.k8c.io/intent-released-by: Subnet/<name>/<uid>`. While the Subnet exists, its status lists the release in `status.releasedVLANs` (object name and UID, switch, VLAN ID, members). The record is written before the `SwitchVLAN` is changed, so a failed write never leaves a released `SwitchVLAN` without its record (which would keep the Subnet from ever taking it back). If the `SwitchVLAN` update fails after the record was written, the next reconcile releases it under the same record, or, when the switch is back in the VPC by then, keeps it and drops the record; a record whose `SwitchVLAN` still has the Subnet as its controller never allows a take-back. As a device resource outside the intent layer the released `SwitchVLAN` keeps its VLAN ID from being allocated to another Subnet and its ports from being attached to another Subnet. Remove the VLAN from the switch, then delete the released `SwitchVLAN`. A switch leaves the VPC when its labels, or the VPC's `switchSelector`, change so that it no longer matches, and when its `Switch` object is deleted; the release happens at the next reconcile, so a label edit by mistake releases the VLAN as well. A `SwitchVLAN` without members is deleted. Foreground cascading deletion (`kubectl delete --cascade=foreground`, or a GitOps prune that uses it) is safe: the garbage collector then deletes the Subnet's `SwitchVLAN`s first, but each produced `SwitchVLAN` carries the finalizer `sonic.k8c.io/intent-vlan`, which only the intent compiler removes. The Subnet's finalizer first makes sure that every port that may be in one of its VLANs on a switch is held by a released `SwitchVLAN`: the one it released, or, for a `SwitchVLAN` that is being deleted or is gone, a placeholder named `subnet-held-<subnet>-<uid>-<switch>-<hash>` in `Observe` policy with the same VLAN ID, members and annotations. It holds exactly the Subnet's recorded VLAN ID (`status.vlanID`) and recorded members (with an upgrade or lost status: those of its own product `SwitchVLAN`); a `SwitchVLAN` being deleted that claims to be the Subnet's but has another name or VLAN ID is never held: its finalizer is removed and it is reported. If an object that is not the placeholder already has the placeholder's name, it is left as it is, reported in the Subnet's `Compiled` condition, and the placeholder is created under a generated name `subnet-held-...-<hash>-<random>` instead: no object anybody creates can wedge the deletion, and the deletion never goes on without a hold. Only then it removes the `sonic.k8c.io/intent-vlan` finalizers and its own. Each step is repeated after a crash and finds the previous steps' work done. Clean up a placeholder like a released `SwitchVLAN`.

  A Subnet that went without its finalizer (an administrator removed it) leaves `SwitchVLAN`s that still carry `sonic.k8c.io/intent-vlan` for a Subnet that no longer exists (or exists under the same name with another UID). The next reconcile of that Subnet name releases such a `SwitchVLAN` like above, or, when it is being deleted, holds its VLAN ID and members with a placeholder before it removes the finalizer; a `SwitchVLAN` with another name or without members only loses the finalizer. Nothing stays `Terminating` for ever.
- **Only the Subnet that released a VLAN takes it back.** The intent layer never adopts a `SwitchVLAN` it did not create. The one exception undoes a release by mistake, such as a wrong label edit: when the switch is in the Subnet's VPC again, the Subnet takes back the released `SwitchVLAN` with its product name on that switch (it restores its owner reference, labels and `Manage` policy, and removes both annotations), but only if all of these hold:
  - the Subnet's `status.releasedVLANs` records the release of exactly this object (same UID), the switch and the VLAN ID;
  - `sonic.k8c.io/intent-released-by` names this Subnet by name **and** UID, so a Subnet that was deleted and recreated under the same name never takes its predecessor's VLAN;
  - the object has no controller, is not being deleted, is still `Observe`, and its VLAN ID is the Subnet's;
  - its members (ports and tagging modes) are exactly those recorded at the release;
  - no other object has claimed one of its ports in the meantime in a way that refuses a new attachment of that port (a routed interface, a port channel, a VLAN outside the intent layer, a VLAN of another VPC, or another untagged VLAN);
  - the object is unchanged between the check and the update (its `resourceVersion`).

  Otherwise the Subnet reports `Compiled=False`, reason `ConflictingClaim`, with the reason, and does not write its `SwitchVLAN` on that switch. Anyone who can update `SwitchVLAN`s can write the annotations, so the annotation alone proves nothing (such a user could as well set a controller owner reference to the Subnet, which the intent layer treats as its own product); the proof is the record in the Subnet's status, which only the manager can write (`subnets/status`). A `SwitchVLAN` created later under the same name, whatever its annotations, has another UID and is never taken. To recover from a refusal, compare the members in the `sonic.k8c.io/intent-released` annotation with the Subnet's attachments on that switch, remove any port from the VLAN on the switch that the Subnet no longer lists, then delete the released `SwitchVLAN`: the Subnet writes a new one with the same VLAN ID and its attachments, and its `SwitchVLANVNI`, at the next reconcile.

## Disabling the intent compiler

A Subnet's finalizer `sonic.k8c.io/intent-subnet` releases its `SwitchVLAN`s with members before the Subnet goes. With `--enable-intent-compiler` off, the manager runs a small controller that only reconciles Subnets that are being deleted and still carry that finalizer (so it writes nothing in a cluster that never used the intent layer, and needs no RBAC beyond the intent compiler's): it removes the finalizer once the Subnet controls no `SwitchVLAN` with members and its `status.vlanMembers` records none (it then also removes `sonic.k8c.io/intent-vlan` from the Subnet's `SwitchVLAN`s without members, so that the garbage collector can delete them), and otherwise keeps it and reports the `SwitchVLAN`s that are left in the Subnet's `Compiled` condition (reason `IntentCompilerDisabled`), checking again every minute. It never changes a device resource and never releases a VLAN itself. It is registered only when the `Subnet` CRD is installed, so a manager updated without the intent CRDs still starts with the intent flags off (it logs that the controller is skipped); with `--enable-intent-compiler` set and any of the four intent CRDs (`VPC`, `Subnet`, `VPCPeering`, `External`) missing, the manager exits with an error that names the missing kinds; the `SwitchConfig` compiler likewise watches Subnets (to re-verify selected mappings, see [The fabric underlay](#the-fabric-underlay)) only then. To let such a Subnet go, either enable the intent compiler again, which releases the VLANs, or remove each listed VLAN from its switch and delete the `SwitchVLAN` (remove its finalizer `sonic.k8c.io/intent-vlan`) and the Subnet's `status.vlanMembers`. A produced `SwitchVLAN` that is deleted while the intent compiler is disabled waits for its finalizer until the compiler runs again. The garbage collector then deletes the Subnet's other device resources.

## Example: two tenants

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: VPC
metadata:
  name: tenant-a
spec:
  switchSelector:
    matchLabels:
      role: leaf
---
apiVersion: sonic.k8c.io/v1alpha1
kind: Subnet
metadata:
  name: a-web
spec:
  vpc: tenant-a
  prefix: 10.10.1.0/24        # gateway defaults to 10.10.1.1
  attachments:
  - switch: leaf1
    interfaceName: Ethernet0
  - switch: leaf2
    interfaceName: Ethernet0
    tagged: true
---
apiVersion: sonic.k8c.io/v1alpha1
kind: External
metadata:
  name: a-internet
spec:
  vpc: tenant-a
  switch: leaf1
  interfaceName: Ethernet48
  address: 192.0.2.1/31
  peer:
    address: 192.0.2.0
    asn: 64999
  importPrefixes:
  - 0.0.0.0/0
```

A second tenant is a second `VPC` with its own `Subnet`s; it gets its own VRF, VLANs, VNIs and route targets.

## Scale

**VLAN IDs are a cluster-wide resource.** A Subnet's VLAN ID is allocated once for the whole cluster and used on every switch of its VPC, and the allocator never hands out a VLAN ID that another Subnet records or a device resource outside the intent layer uses on any switch, also when the two would never share a switch. The number of Subnets in the cluster, across all VPCs, is therefore at most the size of `--intent-vlan-range`: 2000 with the default `1000-2999`, and never more than about 4093 (VLAN IDs 2-4094, minus the VLANs the platform uses itself), however many switches there are. Released `SwitchVLAN`s and placeholders hold their VLAN ID until they are cleaned up. A Subnet that finds no free VLAN ID reports `AllocationExhausted`.

The produced device resources' status-only updates that cannot change their intent object's decision (anything but the `Compiled` and `Applied` conditions) do not re-run it; spec, label, annotation, owner reference and deletion changes and those two conditions do. Each run of a `Subnet` still lists `SwitchVLAN`s, `SwitchPortChannel`s, `SwitchL3Interface`s and `Subnet`s cluster-wide from the API server, several of them more than once (and, while it allocates, `SwitchVLANVNI`s and `SwitchVRF`s too), so that an allocation or port check never acts on a stale view of the cache; with many Subnets this load grows with their number times the number of objects. Narrowing these reads (indexes, per-switch reads, cached reads for the checks that tolerate lag) is remaining work.

## Limits of schema version 1

- **No gateway (no IRB).** The switch agent refuses a VLAN interface on an L2VNI VLAN, so Subnets have no gateway (see [No gateway yet](#no-gateway-yet)). Once the agent supports it, schema version 1 still has no L3VNI, so only asymmetric IRB is possible: every Subnet of a VPC is configured on every switch of the VPC.
- **No anycast gateway MAC.** Schema version 1 cannot set a shared gateway MAC (SAG); with gateways, hosts would see a different gateway MAC per leaf.
- **New Subnets need the leaf's BGP neighbors down** while the mapping is applied (see [Adding a Subnet to a running fabric](#adding-a-subnet-to-a-running-fabric)).
- **No route leaking.** `VPCPeering` is validated but produces nothing; an `External` serves exactly one VPC.
- **VLANs are still written by the per-kind VLAN reconciler** with reconcile policy `Additive` and deletion policy `Orphan`: neither a removed attachment nor a deleted Subnet removes anything from the switch (see [Ports and attachments](#ports-and-attachments)), and VLAN changes are not staged.
- **At most about 15 advertised Subnets per leaf**, from the 16 route target limit of an EVPN peer (see above).
