# Port breakout

Use `SwitchPortBreakout` to split a parent port into child ports, or merge
them back, by setting a platform-supported breakout mode.

`SwitchPortBreakout` is a cluster-scoped claim for one canonical SONiC parent
port, such as `Ethernet0`. `switchRef.name` and `port` are immutable. `mode` is
an exact platform capability string, not a speed inferred from port numbering.
Read `status.supportedModes` before enabling management.

## Observe first

The API defaults `managementPolicy` to `Observe` and `childAdminState` to `Down`.
The manager defaults to `--observe-only=true --allow-breakout=false`.
Observation performs no device mutations and never prunes inventory.

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchPortBreakout
metadata:
  name: leaf-01-ethernet0
spec:
  switchRef:
    name: leaf-01
  port: Ethernet0
  mode: 4x25G
  managementPolicy: Observe
```

The referenced Switch must have a live UID and explicit management host/port.
The controller uses the existing mTLS client factory and its
`SONIC_AGENT_TLS_CERT_FILE`, `SONIC_AGENT_TLS_KEY_FILE`,
`SONIC_AGENT_TLS_CA_FILE`, and optional `SONIC_AGENT_TLS_SERVER_NAME` settings.
It does not provide an insecure fallback.

## Enable management

All gates must permit writes:

- CR: `spec.managementPolicy: Manage`.
- Manager: `--observe-only=false --allow-breakout=true`.
- Agent: `breakout` in the write ceiling (deprecated: read-only disabled and
  `--allow-breakout=true`), a private, persistent, absolute
  `--breakout-journal-dir`, and `/usr/share/sonic/device` mounted read-only.

`childAdminState: Up` or `Down` (uppercase in the API, lowercase on the wire)
applies only to newly created device children. It is not a continuous admin-state
policy. Existing `SwitchInterface.spec` values are never overwritten, including
desired `Up` on `Ethernet0` when that native interface survives split/merge.

Before the first operation, the controller persists a metadata target binding
covering the claim UID, Switch UID, endpoint and identity. It also records prior
children in status before a mutation. A changed/recreated Switch, changed endpoint,
missing binding, stale spec or deletion during reconciliation blocks further writes.
Do not remove the `sonic.k8c.io/breakout-target` annotation
to bypass a target mismatch; investigate and restore the original target.

## Safety checks

The controller uses uncached API reads to reject competing claims on the same
endpoint/parent or overlapping observed lanes, VLAN specs referencing affected
interfaces, admin-management annotations, foreign/user-owned interface resources,
and owned interface references. References to nonexistent interfaces fail closed:
they might name future children whose lane scope cannot yet be established.
An interface's desired admin state alone is not a conflict.

The agent remains responsible for complete live device preflight, including routed
interfaces, LAGs, VLAN membership, ACLs and unknown dependencies (see
[Dependencies](#dependencies)). Kubernetes has no routed-interface spec in the
current API. Neither controller nor agent removes these dependencies
automatically. There is no force mode or reload/reboot fallback.

After an agent-confirmed operation, new children are discovered from the live
interface inventory. Existing native-interface CRs are left untouched even if
the observed abstract handle differs. Cleanup can remove only previously seen
children absent from both the confirmed result and successful live inventory.
Their CRs must have the exact Switch controller owner UID/name/kind/API version,
generated name/handle identity, no additional owners, and **no** manage-admin-state
annotation (even `false`). Deletes use UID and resourceVersion preconditions.
An empty/partial discovery or failed operation never authorizes broad pruning.

## Status and recovery

- `observedGeneration`: the spec generation evaluated in this attempt.
- `mode`, `supportedModes`, `children`: latest valid observation, with child lanes,
  speed, admin state and MTU represented by Kubernetes API types.
- `configurationVerified` / `ConfigurationReady`: backend verification confirms
  the child layout, lanes and speeds, and the observed mode matches the requested
  mode. A matching mode string alone is not proof; layout diagnostics remain in
  status and condition messages.
- `runtimeVerified` / `RuntimeReady`: agent proof of CONFIG_DB/APPL_DB and kernel
  layout. This does not require carrier on an unconnected port.
- `persistenceVerified` / `PersistenceReady`: agent proof of a durable save.
- `pending` / `Progressing`: unresolved or uncertain operation outcome.
- `Ready`: desired configuration, runtime and persistence confirmed without a
  pending operation or reconciliation error. This is not forwarding/link health.
- `previousChildren`: persisted pre-operation cleanup scope retained across
  failures/restarts until successful confirmation and inventory reconciliation.

The write RPC is bounded to 180 seconds. A timeout can mean the operation happened
but the response was lost. The agent journal, not controller retries, determines
whether a subsequent reconcile can finish saving or requires manual inspection.
No-op requests still ask the agent to confirm persistence. A pending layout is
never applied a second time: an unconfirmed one is rolled back, a confirmed one
is verified and saved.
Check `status.message` and agent logs; preserve journals while investigating.

Deleting a `SwitchPortBreakout` does **not** restore the original layout, delete
device children, or prune interface CRs. There is no breakout finalizer. To merge
back, explicitly change `spec.mode` to the supported original mode with write
gates still enabled, confirm runtime/save status, then remove the claim if desired.

## How the agent changes the layout

The agent runs no program on the switch: no `python3`, no `config` CLI. It
reads the platform's `platform.json` and `hwsku.json` from
`/usr/share/sonic/device` and writes CONFIG_DB itself, the way
`config interface breakout` does (sonic-utilities 202511, with the port
entries of sonic-buildimage 202511 `portconfig.py`). Mount that directory
read-only into the agent container:

```sh
-v /usr/share/sonic/device:/usr/share/sonic/device:ro
```

Without it the agent refuses breakout, observation included, with a message
that says so, before it reads, records or changes anything.

A layout change runs in this order, under the agent's configuration lock and
only while no SwitchConfig transaction is open:

1. Dependency check (below). A refusal changes nothing.
2. The journal records the previous layout, the target and the per-port
   defaults before anything is written.
3. The old ports are set admin down, their default rows and then their PORT
   entries are deleted. The agent waits, at most 60 seconds, until orchagent
   has removed them from ASIC_DB, APPL_DB and STATE_DB and their netdevs are
   gone.
4. The new PORT entries, their default rows and `BREAKOUT_CFG` are written.
5. CONFIG_DB is verified, then APPL_DB, STATE_DB and the kernel, for at
   most 30 seconds.
6. The journal records the transition as confirmed. Only then is the
   configuration saved; a save that fails stays pending and is retried.

If a step after the first write fails, or the agent stops before step 6, the
agent restores the previous layout in the same order (delete what the
transition added, wait for orchagent, add the previous entries back) and
verifies it. This happens within the failed request, or, after a restart,
when the agent starts (an agent with breakout in its write ceiling and a
breakout journal), with the next request, or in host recovery. Nothing is saved. The
report says that the transition was rolled back, and the same request is not
attempted again until it changes. A rollback that cannot finish within two
minutes stops and reports what is left; the journal keeps the previous layout
for inspection.

The rollback changes only what the transition wrote. Each attempt checks
CONFIG_DB before its first write, and stops with `rollback incomplete` when
it finds any of the following. The report names the rows and the manual
step, and the rollback is retried after that step. Such a stop changes
nothing in this attempt. The report also says what earlier attempts already
did:

- "this attempt changed nothing": no earlier rollback attempt changed
  anything either.
- "an earlier attempt may already have shut … down": an earlier attempt
  stopped in the delete step, so the ports it deletes may be admin down.
- "an earlier attempt already deleted the new ports … and set BREAKOUT_CFG|…
  back to …, and the previous ports … are not added back yet": an earlier
  attempt stopped in the restore step.

The checks:

- A row that refers to a port the rollback deletes, by name, short
  sub-interface name (`Eth0.10`) or alias, and that the transition did not
  create. This covers the default tables (a changed `QUEUE` or
  `PORT_QOS_MAP` row) and every other table (`VLAN_MEMBER`, `INTERFACE`,
  `VLAN_SUB_INTERFACE`, ACL bindings, ...). orchagent would not remove a port
  that is still referenced. Manual step: remove or move the rows.
- A `PORT` row of a port the rollback deletes that differs from the row the
  transition wrote and from its admin-down form, such as a changed MTU or an
  added description. The rollback does not delete a change it did not make.
  Manual step: set the row back to its value after the breakout. The report
  lists the fields and their values, such as `mtu="9100"` or
  `remove field description`.
- A default row the rollback would restore that someone else wrote with
  other content since, such as a lossy `BUFFER_PG` on a port name that was
  absent meanwhile. Manual step: restore or remove the rows.
- A `PORT` row of the previous layout that differs from its value before
  the breakout and from its admin-down form. A port that keeps its lanes but
  that the transition changed (its subport, speed or FEC) may also hold the
  value the transition wrote, or its admin-down form, and does not stop the
  rollback. A row with that content on other lanes does stop it: the
  rollback does not rewrite a port's lanes in place. Manual step: set the row
  back to its value before the breakout, as listed in the report.

The rollback repeats the checks in its later steps. Each write applies only
if CONFIG_DB is still the snapshot the check read, so nothing written in
between is missed. A stop in a later step has already changed something,
and the report says what:

- In the delete step, the ports the rollback deletes are already set admin
  down: "the rollback shut … down and stopped before it deleted them".
- Before it waits for orchagent, the rollback checks again for references
  to the deleted ports, including ports an earlier attempt deleted. A hit is
  reported by name instead of as a removal timeout.
- In the restore step, the new ports are already deleted and `BREAKOUT_CFG`
  is set back to the previous mode: "the new ports are already deleted and
  BREAKOUT_CFG|… is set back to …; the rollback stopped before it added the
  previous ports … back". Until the manual step is done and the rollback is
  retried, the previous ports that the apply deleted stay absent.

The only rows the rollback treats as buffermgrd's, and deletes or overwrites
without asking, are `BUFFER_PG` rows whose only field is `profile` and names
a lossless profile (`pg_lossless_<speed>_<cable>_profile`). A row with any
other field is treated as foreign.

The rollback also restores the "configuration not saved" flag to its value
before the transition. That value is kept in the journal record, so a
rollback that needs more than one attempt restores the right value too.

### Upgrades and downgrades with a pending record

While the record of a transition (a mode change) is pending, the agent
writes `was_dirty` into it, and `rollback_error` after a rollback attempt
that did not finish. An adoption-only record, which changes no mode, carries
neither. An older agent rejects a journal record with fields it does not
know, and then refuses all writes. Downgrading the agent while a transition
record is pending is therefore not supported: let the agent finish the
transition or the rollback first, until `GetPortBreakout` no longer reports
it pending. Once the record is no longer pending, it holds neither field.

A record that an older agent left in the middle of a rollback has no
`rollback_oids`. For such a record the new agent behaves as agents did
before `rollback_oids` existed. It waits only for the names of the previous
layout, in APPL_DB, STATE_DB and the kernel and by the OIDs the apply
recorded in ASIC_DB. It does not wait for the new ports' own OIDs, and it
does not wait at all for a deleted port whose name is not in the previous
layout. This affects only a rollback that an older agent started and a newer
one resumes. If its verification then fails, check in ASIC_DB and the swss
logs that orchagent removed the new ports.

### Dependencies

Upstream refuses a breakout without `-f` when CONFIG_DB refers to a port it
deletes (YANG leafrefs to `PORT`). The agent never deletes configuration it
does not own and has no force mode. It scans every CONFIG_DB entry for the
names and aliases of the ports the transition deletes or creates:

- Entries that do not refer to these ports never block, so BGP neighbours, a
  loopback or the IPs of other ports do not
  ([#157](https://github.com/kubermatic-labs/sonic-operator/issues/157)).
- Per-port defaults that SONiC renders for every port (`BUFFER_PG`,
  `BUFFER_QUEUE`, `BUFFER_PORT_INGRESS_PROFILE_LIST`,
  `BUFFER_PORT_EGRESS_PROFILE_LIST`, `PORT_QOS_MAP`, `QUEUE`, `PFC_WD` and the
  port's `CABLE_LENGTH` field) are removed with the old ports and created for
  the new ones, as `config interface breakout -f -l` does. A row counts as
  default only when it equals, with the port name substituted, the rows most
  other ports carry. Lossless priority groups are not copied: buffermgrd
  writes them for the new speed. A default that only some of the deleted
  ports carry refuses the breakout and names the ports without it: the
  agent would otherwise remove it and create nothing.
- Entries an operator record owns (a SwitchConfig network record or a VLAN
  authority) refuse the breakout and name the owner.
- Everything else (an IP on the port, VLAN or LAG membership, ACL bindings,
  changed QoS, mirror sessions, ...) refuses the breakout and is named in the
  message. Remove or move it first.

Removing the configuration is not enough: orchagent removes a port only when
nothing uses it any more. Before it changes anything, the agent also checks
what orchagent still holds on the ports it deletes: router interfaces and
neighbours in APPL_DB (`INTF_TABLE`, `NEIGH_TABLE`), and router interfaces,
bridge ports and LAG members on the port's OID in ASIC_DB. While any remains,
for example while the routes through a removed IP are withdrawn, the request
fails with a message naming them, nothing is changed, and the controller
retries. Without this check the transition would wait 60 seconds for a port
orchagent does not remove and roll back.

### Differences from `config interface breakout`

- The agent keeps `admin_status`, `mtu`, `description`, `alias` and
  `dhcp_rate_limit` of a port name that survives the transition, and sets new
  ports to `childAdminState`. The CLI writes the platform entries only.
- The agent offers only modes that cover all lanes of the parent; the CLI
  also accepts modes on part of the lanes, such as `1x100G(4)` on an 8-lane
  port.
- The agent waits for orchagent through APPL_DB, STATE_DB and the kernel
  netdev in addition to ASIC_DB, and verifies the result before it saves, so
  a port is not added again under a name whose old host interface still
  exists.
- The agent does not start while orchagent still uses the ports (see above);
  the CLI deletes the ports and then fails after its 60-second wait.

## Not delivered through SwitchConfig

Breakout stays on its own write path: the `SwitchPortBreakout` reconciler calls
the agent directly. With `--deliver-switchconfig` the compiler still records an
observed `BREAKOUT_CFG` key and a `Manage` breakout in `spec.breakouts`, but the
agent's transaction engine does not apply them, and a failed SwitchConfig
generation does not roll a breakout back. The breakout path has its own
journal, verification, confirmation and rollback (above).

The SONiC-VS image of the lab (`x86_64-kvm_x86_64-r0`, HwSKU `Force10-S6000`)
ships no `platform.json` and no `BREAKOUT_CFG`. Lab scenario
`047-port-breakout` installs both for one port, then checks the refusal of a
routed port, a rollback after the agent is killed between deletion and
addition, a split and a merge from the published image, and that
`config interface breakout` writes the same PORT entries.

## Development verification

Controller tests use fake clients and no hardware:

```sh
go test ./internal/controller -run '^TestSwitchPortBreakout' -count=1
go test -race ./internal/controller -run '^TestSwitchPortBreakout' -count=1
```

Run the deepcopy/CRD/RBAC code generation (`make generate manifests`) before
compiling after API changes. The schema integration test additionally requires generated CRDs and
envtest binaries; fake clients do not enforce defaults or CEL immutability.
These tests do not exercise real hardware.
