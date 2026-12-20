# Layer-2 VLANs

Use `SwitchVLAN` to observe or manage a Layer-2 VLAN and its member ports on a
switch. By default, management is additive: the operator adds what you declare
and never removes anything else.

`SwitchVLAN` is a cluster-scoped resource describing one VLAN on one `Switch`.
It supports VLAN IDs 1-4094 and explicit canonical SONiC Ethernet members, such
as `Ethernet0` or `Ethernet129`, and `PortChannel` interfaces. Aliases,
abstract handles and `Ethernet00` are not accepted in the desired member list. Every
member requires `taggingMode: tagged` or `taggingMode: untagged`.

This feature manages Layer-2 configuration only. It does **not** configure VLAN
IP addresses, SVIs, DHCP relay, routing, or dataplane health checks.

`reconcilePolicy` defaults to `Additive`; the additive behavior below remains the
default. `Owned` also removes members the operator added itself; see
[Delivery with the SwitchConfig](#delivery-with-the-switchconfig). For automatic full membership pruning and tagging-mode replacement,
see [authoritative VLANs](vlan-authoritative.md). That policy requires separate
controller and agent opt-ins plus explicit adoption of existing VLANs.
`deletionPolicy` defaults to `Orphan`.

## Start with observation

Keep the controller's `--observe-only=true` and the agent's read-only mode
enabled during adoption. The sample does not authorize device changes:

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchVLAN
metadata:
  name: switch-sample-vlan100
spec:
  switchRef:
    name: switch-sample
  vlanID: 100
  managementPolicy: Observe
  members:
    - interfaceName: Ethernet0
      taggingMode: untagged
    - interfaceName: Ethernet129
      taggingMode: untagged
```

Use the name of your existing `Switch` in `switchRef.name`. The controller uses
the existing Switch agent factory and its mTLS settings; no separate plaintext
VLAN connection is opened. An older agent/client without VLAN support produces
an error condition, not a false success.

`managementPolicy` defaults to `Observe`. Observe never calls `EnsureVLAN`, even
when the global write gate is disabled. The controller polls every 60 seconds
after successful observations and uses controller-runtime error backoff for
failures. It never rewrites the desired spec based on discovery.

## Read status

```sh
kubectl get switchvlans
kubectl get switchvlan switch-sample-vlan100 -o yaml
```

- `status.observedGeneration` identifies the spec generation last attempted.
- `status.exists: true` means the latest valid observation found the VLAN.
- `status.exists: false` means the agent explicitly reported the VLAN missing.
- An absent `status.exists` means existence is unknown for this attempt, such
  as after a failed read or an uncertain write. It is not proof of absence.
- `status.members` contains the latest successful observation, including
  members not requested in spec. It is cleared when there is no valid current
  observation or when a write's outcome is uncertain.
- `Ready=True` means the request was processed successfully and configuration
  was confirmed. A successful read of missing or mismatching configuration is
  **not** Ready. It does not imply link, forwarding, or end-to-end connectivity.
- `Synced=True` means the VLAN exists and every requested member has the desired
  mode under Additive policy. Extra unmanaged members do not prevent additive synchronization. Missing VLANs,
  missing members, mode conflicts, duplicate claims, and errors report
  `Synced=False`. Check condition reasons and messages for the cause.

Both conditions carry `observedGeneration`. Do not treat a condition from an
older generation as confirmation of the current spec. A Kubernetes status-write
failure can leave old status in place; the reconciler returns the failure.

## Guarded management

Device writes require **all three** opt-ins:

1. The individual resource has `managementPolicy: Manage`.
2. The controller is explicitly started with `--observe-only=false`.
3. The agent is explicitly configured with read-only mode disabled.

Disabling the controller's global `--observe-only` gate also affects other
controllers and provisioning behavior, so check the whole deployment before
enabling writes. Keep provisioning explicitly off with
`--disable-static-config=true`, even when disabling observe-only for a VLAN
rollout.

With the controller write gate disabled, Manage calls the additive `EnsureVLAN`
operation on every valid, conflict-free reconciliation, even when Redis already
matches. Matching configuration needs no VLAN/member mutation, but Ensure still
saves the configuration to confirm persistence. The controller does not call a
separate save operation. This retries a failed save after Redis was updated,
including after controller or agent restarts, without pruning or replacing
unrelated fields. Repeated save failures keep `Ready=False` and `Synced=False`;
only successful persistence and confirmation allow Manage to report success.
Observe (including Manage under the global observe-only guard) checks running
configuration only and never calls Ensure or confirms on-disk persistence.
Agent-side validation rejects unknown ports, LAG members, routed interfaces,
and conflicting untagged VLAN membership.

Existing tagging modes are never silently replaced. If `Ethernet0` is already
tagged and spec requests untagged, reconciliation fails without calling ensure.
Use the separately opted-in Authoritative policy for a planned migration
(consider its traffic impact), or migrate outside this additive API.

## Delivery with the SwitchConfig

With the manager flag `--deliver-switchconfig`, `SwitchVLAN`s in `Additive` and
`Owned` policy are written together with the rest of the switch's
[SwitchConfig](/concepts/resources) generation. The agent applies the generation
as one transaction: it checks that the VLANs are in effect (CONFIG_DB and
APPL_DB), saves only after the manager confirmed it over a new connection, and
otherwise rolls everything back. VLAN changes then also wait for their batch in
a [staged rollout](/usage/staged-rollout). The `SwitchVLAN` reconciler only
observes; `Ready` is `True` once the current generation is applied and observed.

What this needs, beyond the opt-ins above:

- the manager with `--enable-switchconfig-compiler`, `--deliver-switchconfig` and
  `--allow-network-config`. A manager that delivered SwitchConfigs before without
  `--allow-network-config` no longer writes VLANs (`Applied=False`, reason
  `WritesDisabled`);
- the agent with `--switchconfig-transactions` and both groups `base` and
  `network` in its [write ceiling](/usage/agent). Without the transaction engine
  the agent refuses VLANs in a generation;
- agents that know VLANs in a generation: **upgrade the agents before the
  manager**.

An agent records the VLANs it delivered in its network journal. An older agent
cannot read such a journal, so do not downgrade an agent afterwards without
removing the VLANs from delivery first.

### Removing members: `Owned`

| `reconcilePolicy` | Removes |
| --- | --- |
| `Additive` (default) | nothing |
| `Owned` | members that the operator added for this `SwitchVLAN` and that the spec no longer lists |
| `Authoritative` | every member the spec does not list |

`Owned` needs `--deliver-switchconfig`; without it the object is not written and
reports `Ready=False`, reason `RequiresSwitchConfigDelivery`.

- A member that was on the switch before the operator managed the VLAN, or that
  someone else added, is never removed, also when the spec listed it for a while.
  Members added before the switch to delivery count as already there.
- A member whose tagging mode someone changed on the switch is no longer the
  operator's and stays.
- To change a tagging mode, first remove the member, wait for `Ready=True`,
  then add it again. SONiC does not change the mode of an existing member.
- To move an untagged port to another VLAN, drop it from one `Owned`
  `SwitchVLAN` and add it untagged to the other. A generation that carries both
  changes is applied in order: the agent writes the removal first and adds the
  port to its new VLAN only once SONiC took it out of the old one (APPL_DB), and
  a rollback moves it back in the same order. If SONiC does not take it out
  within 15 seconds, the generation fails and is rolled back. While the port is
  still untagged in its old VLAN on the switch, the observation of the new
  `SwitchVLAN` reports the conflict and it is not staged; it is then written
  with the generation after the removal.
- With `deletionPolicy: Orphan` (the default), deleting the `SwitchVLAN` leaves
  the VLAN and its members on the switch.
- With `deletionPolicy: Delete`, deleting the `SwitchVLAN` removes the members
  and the VLAN that the operator added. See
  [Deleting the VLAN](#deleting-the-vlan-deletionpolicy-delete).
- A `SwitchVLAN` that is deleted and created again has a new UID, and the agent
  refuses it while its journal names the old one. With
  `--switchconfig-ownership` on the manager and `--switchconfig-ownership-file`
  on the agent, the old claim is released with the next generation.

### Deleting the VLAN: `deletionPolicy: Delete`

`Owned` with `deletionPolicy: Delete` also needs ownership: the manager flag
`--switchconfig-ownership` and the agent flag `--switchconfig-ownership-file`.
Without it, the `SwitchVLAN` is not written (`Applied=False`, reason
`RequiresSwitchConfigOwnership`), because otherwise the VLAN would silently stay
on the switch.

When the `SwitchVLAN` is deleted, the next generation of the switch drops its
claim, and the switch removes, in that generation's transaction:

- each member that the operator added for this `SwitchVLAN` and that is still
  on the switch with the tagging mode it was added with;
- the VLAN itself, if the operator created it and its row holds nothing but its
  `vlanid`.

The VLAN is deleted only when every other row of CONFIG_DB that names it is a
member that the same delete removes. The agent looks for the VLAN's name in any
key, field name or value, in its usual forms (`Vlan100`, `intfVlan100`,
`map_1010_Vlan100`, `vlan-100`, `vlan.100`, `vlan:100`, `vlan=100`), also as an
end of a range (`Vlan50-Vlan200`, `Vlan50-200`). It looks for the bare number,
alone, in a list or in a range (`100`, `10,100`, `[1-200]`, `1..200`, `1:200`,
`1 - 200`), in fields such as MSTP's `vlan@`, an ACL rule's `VLAN_ID`, `pvid`
or `vid`, and in the key and every value of a table whose name contains `VLAN`.
IP and MAC addresses are not read as numbers, nor are fields such as `mtu` or
`admin_status` of those tables. A name followed by a smaller number
(`Vlan100-2`, `Vlan100 - 3rd floor`) still counts. It errs on the side of finding
too much. If any such row is not one of the members the delete removes, or
someone changed the VLAN's row or a member's tagging mode, the delete is
blocked. It fails closed: nothing is written, the claim stays, and the
`SwitchConfig` reports it as blocked in its status, naming up to ten of the rows.
The rest of the generation is applied as usual.

- A row of another claim of the operator (for example the VLAN interface of an
  `L3Interface`) blocks the delete until that claim is gone. When both objects
  are deleted together, the generation deletes the VLAN interface first and the
  VLAN after it. The VLAN interface is not deleted while the VLAN's row holds
  layer-3 settings of someone else (for example `dhcp_servers`,
  `dhcpv6_servers` or `proxy_arp`): only `vlanid`, `mtu`, `admin_status`,
  `description` and `members@` do not depend on it.
- For any other row (a member someone else added, a VLAN interface, an L2VNI
  mapping, a DHCP relay, an MSTP instance, an ACL rule), remove the reference,
  or delete the VLAN by hand.

A blocked claim is tried again with each later generation that the switch
applies; a generation that is applied once is not applied again by itself. To
retry after fixing the switch, make a change that the switch's `SwitchConfig`
carries, for example to the spec of any device object delivered to that
switch: the manager compiles a new generation, and its transaction tries the
delete again.

A VLAN that was there before the operator managed it is never deleted; only the
members the operator added to it go.

Before it writes anything, the agent also checks that SONiC has caught up with
the VLAN: if APPL_DB still holds a member of it that CONFIG_DB no longer lists,
the delete is blocked the same way. Then it removes the members, and deletes the
VLAN only after SONiC took them out (APPL_DB). If SONiC does not within 15
seconds, or a writer that does not take the agent's locks adds a reference in
between, the generation is rolled back as not ready, which puts back everything
the delete removed, and it is applied again (up to the transaction's
`MaxNotReady` attempts, five by default). An attempt that then finds the new
reference is blocked before it writes.

If SONiC keeps failing to take the members out (for example `vlanmgrd` hangs),
the generation is latched as failed after those attempts. The rollback puts the
members back in CONFIG_DB only: a member that `vlanmgrd` took out before it hung
is not in APPL_DB again until SONiC processes CONFIG_DB again. The way out is on
the switch:

1. Remove the members and the VLAN by hand: `config vlan member del <vlanid>
   <port>` for each member, then `config vlan del <vlanid>` (for example
   `config vlan member del 100 Ethernet0`, `config vlan del 100`). The next generation
   finds nothing left that the operator owns and releases the claim.
2. Only if that does not help, restart SONiC's switch state service
   (`systemctl restart swss`, which restarts `vlanmgrd`). **This takes down the
   data plane of the whole switch** until the service is back, and restarts the
   services that depend on it.

Ownership of a row ends once the agent has seen it missing, in an observation
outside a transaction in flight, while CONFIG_DB is initialized
(`CONFIG_DB_INITIALIZED` is `1`: a config reload sets it only once CONFIG_DB is
loaded again, so a reload does not end ownership). If someone deletes the VLAN
or one of the operator's members and creates it again, and the agent saw it
missing that way in between, the row is theirs: a later delete leaves it. If
the `SwitchVLAN` still lists it, the next generation that writes it owns it
again. A row deleted and created again between two observations stays the
operator's.

The `SwitchVLAN` itself is gone at once (it has no finalizer for this); the
switch removes the VLAN with the generation after that. With `Additive`,
`deletionPolicy: Delete` has no effect.

An `Authoritative` `SwitchVLAN` is not delivered, and stays separate from the
SwitchConfig generation by design: schema version 1 cannot express "remove every
member the spec does not list", and the authoritative path has its own agent RPC,
journal, save and recovery. So:

- its write is not part of a generation's verification, confirmation or
  rollback. The agent writes it and saves it at once, and confirms the save
  itself;
- the agent refuses it while a SwitchConfig generation is in flight, so a
  rollback can neither undo it nor be undone by it;
- the manager holds it while the staged rollout of the switch's Fabric holds
  back the switch (Switch `status.pendingSwitchConfig`): the `SwitchVLAN`
  reports `Ready=False`, reason `RolloutHeld`, and writes once the switch's batch
  is released. This also holds a deletion with `deletionPolicy: Delete`; a
  release (`Orphan`) changes no configuration and is not held. The manager
  reads the hold again right before each write. The hold only delays the
  write: once the batch is released, the write is still made and saved outside
  the generation. If the rollout halts for good, a held deletion waits until
  the rollout is resumed, or until `deletionPolicy` is set to `Orphan`.

To get a generation's rollback for a VLAN, use `Owned` instead. Changing a
delivered `SwitchVLAN` to `Authoritative` in place hands the VLAN over on the
agent.

### Downgrading the agent

An agent older than `deletionPolicy` cannot read a network journal or a
transaction snapshot that records `deletion_policy`: it refuses it, and network
operations and the rollback of a transaction in flight fail (closed, as for
`port_layout`). To downgrade:

1. Set `deletionPolicy: Orphan` on every `SwitchVLAN` of the switch. A change of
   the policy alone is delivered, and the new generation records no policy.
2. Wait until the switch's `SwitchConfig` reports that generation confirmed.
3. Downgrade the agent while no transaction is in flight.

## Ownership and migration

Only one CR may claim a given `switchRef.name` and `vlanID`, including Observe
resources. A competing claim fails closed; neither policy grants precedence.
Remove the unwanted CR before proceeding. Terminating claims still block until
they disappear. The manager uses an uncached API read and repeats the claim and
spec/deletion checks immediately before a device write.

These checks are not an atomic reservation across Kubernetes and the device.
Avoid concurrent creation of competing claims during write-enabled rollout;
use leader election when running multiple manager replicas. A claim created
after the final check is detected on a subsequent reconcile, but cannot undo an
already in-flight additive operation.

`switchRef` and `vlanID` are immutable. To move to another switch or VLAN, create
a separate Observe resource for the new target and check its status. To
rename a resource for the same target, first delete the old CR to avoid competing
claims, then create the replacement in Observe mode. Check status before any
later switch to Manage.

Without delivery, under Additive policy there is no pruning and no device cleanup on CR deletion. Removing a member from
spec stops requiring it; it does **not** remove that member from SONiC. Deleting
the CR leaves the VLAN and all memberships intact, without a finalizer. Any
destructive cleanup or tagging-mode migration requires the explicit Authoritative
workflow. An owned/finalized authoritative VLAN cannot downshift to Additive;
release it using Orphan deletion first. The agent's additive EnsureVLAN operation
enforces ownership and pending-operation guards itself; the controller does not
require the authority RPC or its full configuration snapshot for additive writes.
