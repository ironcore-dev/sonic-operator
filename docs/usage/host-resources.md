# Management and system settings

`SwitchManagement` and `SwitchSystem` let you manage host-level settings of a SONiC
switch from Kubernetes:

- `SwitchManagement` owns the eth0 management addresses and gateways and, when you
  specify it, a management-only MAC override.
- `SwitchSystem` owns configured NTP inputs and the SNMP location, contact,
  read-only community and read-only SNMPv3 user settings.

Use them when you want management networking, time and SNMP settings declared and
verified alongside the rest of your switch configuration.

## Overview

| Property | Behavior |
| --- | --- |
| Default policy | `Observe` for both kinds. `Observe` never reports managed Ready. |
| Resources per switch | One `SwitchManagement` and one `SwitchSystem` may claim a Switch. |
| Claim binding | Bound to the Kubernetes object UID and the Switch UID. The controller also verifies the switch's base MAC through the authenticated device-information RPC. |
| Deletion | Orphan. Native configuration is left in place. |
| Not provided | Command execution, raw database replacement, ownership transfer, delete RPC. |

## Prerequisites

To use `managementPolicy: Manage`, enable host writes on both components:

| Component | Required flags |
| --- | --- |
| Manager | `--observe-only=false --allow-host-config` |
| Agent | `--read-only=false --allow-host-config` |

You also need:

- A qualified host profile installed on the switch (see
  [Qualified native inputs](#qualified-native-inputs)).
- The switch-local recovery service installed (see
  [Switch-local management recovery](#switch-local-management-recovery)).

## Status

Status reports configuration, native runtime, persistence and recovery separately.

**Management runtime** checks:

- kernel addresses
- source policy rules
- connected and default routes in SONiC's `default` policy table
- the active MAC, when managed
- gateway reachability

Saved CONFIG_DB and the generated `/etc/network/interfaces` are checked
independently.

## NTP

NTP supports the chrony and NTPsec image families.

The operator reconciles these NTP global inputs and the configured server set:
`admin_state`, `authentication`, `dhcp`, `server_role`, `src_intf`, `vrf`.

Native readiness requires all of:

- the qualified generated config
- an active service
- the daemon's actual configured sources
- proof that the running daemon consumes the declared generated file

An NTPsec DHCP-file override or a chrony alternate-config argument cannot satisfy
this proof.

**Qualified configuration.** The current image profiles qualify:

- NTP enabled
- DHCP enabled
- server role disabled
- authentication disabled
- eth0/default source routing

Other global transitions, authenticated NTP, pools and per-server options fail
closed.

**Server names.** NTPsec source readback requires numeric server addresses. NTPsec
hostnames are rejected in image-specific preflight, before any CAS, generated-file
write or activation. chrony supports the original server names.

Configured-source convergence is separate from synchronization with a peer, so an
empty server set is valid.

### Clock step at start (chrony)

Some platforms, such as the Dell Z9100, have no readable RTC (`hwclock` fails), so
the clock starts far off after a reboot. The qualified `chrony.conf.j2` ships
`makestep` commented out, so chronyd would slew for days. Declare a step instead:

```yaml
spec:
  ntp:
    servers: ["192.0.2.10"]
    makeStep:
      thresholdSeconds: 1   # step when the offset exceeds 1 s ...
      limit: 3              # ... during the first 3 clock updates after start
```

- The agent owns `/etc/chrony/conf.d/sonic-operator-makestep.conf`. It writes the
  file with fixed content (`makestep <thresholdSeconds> <limit>` plus a header) and
  restarts chronyd through the normal activation. Omitting `makeStep` removes the
  file.
- Any other directive in `conf.d`, `sources.d` or `/run/chrony-dhcp` still fails
  closed. A hand-written file at the owned path is replaced in `Manage`, and it
  never counts as declared configuration in `Observe`.
- The daemon probe reports the drop-in's digest and file identity, and the
  activation receipt records that identity. A drop-in rewritten or removed without
  a chronyd restart does not prove runtime.
- NTPsec has no equivalent setting, so `makeStep` is rejected for the NTPsec
  backend.

## SNMP

- Communities come from namespaced Kubernetes Secret key references. Omitting the
  reference declares an empty community set.
- An empty contact leaves the native contact input unowned.
- Read-write communities, read-write SNMPv3 users and `noAuthNoPriv` users are
  rejected by this profile.
- Secret values never appear in status, events, logs, annotations or recovery
  journals. Native command stderr is discarded, and RPC/controller errors use fixed
  messages.

**Runtime proof** compares the generated config, checks a durable causal activation
receipt and, when a community exists, performs an authenticated SNMP GET for the
configured location and contact. Each SNMPv3 user gets its own authenticated (and,
for `authPriv`, encrypted) SNMPv3 GET.

### SNMPv3 users

`spec.snmp.users` owns the complete `SNMP_USER` table: declared users are written,
and users that are no longer declared are removed. Omitting the list declares no
users. Every user is read-only.

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchSystem
metadata:
  name: sw-mgmt-001-system
spec:
  switchRef:
    name: sw-mgmt-001
  managementPolicy: Manage
  snmp:
    location: rack-a
    users:
      - name: monitor              # securityLevel defaults to authPriv
        authPasswordSecretRef:
          namespace: sonic-operator-system
          name: sw-mgmt-001-snmp-v3
          key: auth
        privPasswordSecretRef:
          namespace: sonic-operator-system
          name: sw-mgmt-001-snmp-v3
          key: priv
```

| Field | Values |
| --- | --- |
| `name` | 4–32 characters: `A-Z a-z 0-9 . _ -` |
| `securityLevel` | `authPriv` (default) or `authNoPriv` |
| `authProtocol` | `SHA` (HMAC-SHA-96, default) |
| `privProtocol` | `AES` (AES-128-CFB, default for `authPriv`). Not allowed with `authNoPriv`. |
| Passphrases | 8–64 printable ASCII characters without whitespace, `"`, `'`, `\`, `#`, `@` or `:` |

SONiC's `snmpd.conf.j2` renders passphrases as unquoted Net-SNMP tokens, so the
agent rejects anything outside these rules instead of quoting it. Like communities,
passphrases are stored in plaintext in CONFIG_DB and `/etc/sonic/config_db.json`,
which is how SONiC stores them natively.

#### Persisted USM users

Net-SNMP writes every loaded user, with its localized keys, to
`/var/lib/snmp/snmpd.conf` inside the SNMP container when it starts and stops. It
reads that file *after* the rendered `/etc/snmp/snmpd.conf`. A plain restart would
therefore keep a rotated user's old key and leave removed users loaded in USM.

- If the persistent file contains `usmUser` records, activation runs
  `systemctl stop snmp.service`, removes only those records with a bounded
  `docker cp` round trip that keeps the file's owner and mode, and then runs
  `systemctl start snmp.service`. Engine ID, boot counter and other persistent state
  are kept. Without persisted users, activation still uses a plain restart.
- The daemon probe reports the persisted user *names* (never keys). Runtime proof
  requires them to match the declared users exactly.
- Backup (`snmpd.0.conf`) or local (`snmpd.local.conf`) files in the persistent
  directory are also read by Net-SNMP and fail closed.

### `/etc/sonic/snmp.yml`

The SNMP startup chain imports `/etc/sonic/snmp.yml` before rendering CONFIG_DB.
`SwitchSystem` therefore also owns this file: it verifies existing YAML semantically
and atomically writes its typed, JSON-compatible YAML with mode 0600 before
activation. This prevents a removed community from being reimported on restart. No
other tool may own the content of this file.

### Daemon identity checks

Both qualified SNMP images use the compiled default config path rather than `-c`.
Read-only host-root probes verify the exact native argv, executable identity, mapped
Net-SNMP library bytes and the absence of configuration overrides. These probes need
permission to read the target's `/proc` environment and `map_files`; if proof is
missing, the check fails closed. Comparing mapped bytes handles the overlayfs
device-ID difference on the older image without accepting a replaced or deleted
loaded library.

### Activation receipts

Daemon load proof does not compare file times against a reconstructed process start
time. Instead, private activation records under `native-runtime/` in the host
journal directory bind the owner, target, revision and profile identity to the boot
ID, PID, boot-relative start ticks and opaque file identity.

- File timestamps are compared only for equality, so clock steps in either
  direction cannot certify an unrestarted rewrite or invalidate an unchanged receipt.
- Credentials and credential-derived config digests are never stored in receipts.
- A daemon that is already running without a receipt reports
  `RuntimeVerified=false`. `Manage` performs a qualified activation to establish
  proof. A reboot, a different process or a modified config requires a fresh
  activation. `Observe` cannot create this proof from matching files or Redis.

### Stopped SNMP container

A stopped SNMP container is inspected, and its fixed consumer files are hash-checked
using bounded `docker cp` archive reads. Its candidate template is validated with
host `cfggen` from a private temporary file.

- Only that qualified existing container ID may be started. No image is pulled and
  no container is created.
- A failed start is retried in the next Get/Ensure cycle.
- Unknown entrypoints, unqualified consumer bytes and malformed archives stay blocked.

## Delivery through SwitchConfig

With the manager flags `--enable-switchconfig-compiler --deliver-switchconfig`,
a `SwitchManagement` or `SwitchSystem` in `Manage` policy is written as an entry
of the switch's `SwitchConfig` generation, together with the network kinds, and
the agent applies it only inside its transaction engine (snapshot, journal,
rollback watchdog, apply, verify, confirm, persist). The host write path
described in [Switch-local management recovery](#switch-local-management-recovery)
(`EnsureHost`/`ConfirmHost` and its own pending record) is not used for it; the
host reconciler only reads the switch and reports the object's status.

Requirements:

| Component | Required flags |
| --- | --- |
| Manager | `--observe-only=false --allow-host-config --enable-switchconfig-compiler --deliver-switchconfig` |
| Agent | `host` in `--write-ceiling`, `--switchconfig-transactions`, `--host-journal-dir`, and the watchdog built from the same release (its heartbeat must cover the `management` and `system` table groups) |

The entry carries the host request: the object UID, the Switch UID and the
settings, SNMP credentials included. They are part of the transaction
snapshot, like the saved configuration that holds the same values, so keep the
transaction journal directory private (0700).

Behavior:

- **Deadline.** A generation with a management entry has a 120-second
  commit-confirm deadline instead of the default 60 seconds (the longest deadline of
  the generation's table groups wins). A changed MAC cycles the link, the
  agent pings every gateway, and the manager must reach the switch again over
  a new connection; 30 seconds of the 120 are kept for that confirmation.
  `spec.rollbackSeconds` is not used on this path. A system-only generation keeps the
  default deadline.
- **Rollback.** An unconfirmed or failed generation restores the host tables the
  generation's host kinds write (`MGMT_INTERFACE` rows of eth0; `NTP`, `NTP_SERVER`,
  `SNMP`, `SNMP_COMMUNITY`, `SNMP_USER`), the native files
  (`/etc/network/interfaces`, the boot MAC files, the NTP configuration and drop-in,
  `/etc/sonic/snmp.yml`) byte for byte, the management addresses, routes and MAC,
  restarts the NTP or SNMP daemon when it changed, and restores the object's claim
  in the host record. Rows of other interfaces and every other table stay as they
  are. Nothing is saved to `config_db.json` before the generation is confirmed.
- **No address moves.** A management change that removes the switch's current
  agent address (`Switch.spec.management.host`) is refused before anything is sent
  (`Applied` reason `ManagementAddressChange`): the generation is confirmed by
  reaching the switch again at that address, so it would always roll back. Add the
  new address next to the old one, update `Switch.spec.management.host`, then
  remove the old address in a later change.
- **Binding.** Before its first entry is sent, the object is bound to the
  switch (annotation `sonic.k8c.io/host-target`: Switch UID, MAC address,
  agent port and credentials, endpoint), as the network kinds are. A replaced
  switch under the same name (new UID or MAC address) is refused
  (`TargetChanged`); it needs a new object. A moved endpoint is bound again
  once the agent there reports the bound MAC address.
- **Snapshot.** A management generation whose snapshot cannot read the
  management runtime (addresses, routes, MAC) is refused before anything is
  written. An SNMP rollback restarts the daemon only through the stop, scrub
  and start of its persisted USM users; when that fails, the rollback is
  retried until the daemon runs exactly the restored users.
- **In place already.** A setting that the switch holds for the object and that is
  verified (configuration, runtime, gateway, persistence) is not sent again.
- **Claims.** A setting that the switch's host record holds for another object is
  refused (`ConflictingClaim`). The configuration stays when its object is deleted,
  as on the host write path; the manager never asks the agent to delete it.
- **Pending host write path change.** While a management change of the host write
  path awaits its confirmation or recovery, nothing is delivered for the object
  (`HostOperationPending`) and the agent refuses the transaction.
- **External programs.** The host kinds need the switch's programs
  (`sonic-cfggen`, `python3` for the daemon check, `chronyd`, `chronyc` or
  `ntpq`, and `ip` for the `eth0` writes) and the qualified host profile. The
  published agent image has none of them; with `--host-unit-dir` the agent
  runs them on the host as systemd transient units (see
  [Host units](agent.md#host-units)). SNMP also needs
  [SONiC container access](agent.md#sonic-container-access). When one is
  missing, the change, and a rollback that needs it, is refused before
  anything is written, naming what is missing, and the
  generation is rolled back.

## Switch-local management recovery

Management changes can cut off connectivity, so rollback runs on the switch itself,
independently of the agent and Kubernetes.

### Installation

1. Build and install `sonic-operator-host-recovery` separately from the agent.
2. Install and enable the service and timer from `config/agent/`.
3. Do not include it in agent self-updates. It must keep running while the agent is
   down.
4. Create its configuration at `/etc/sonic/sonic-operator-host-recovery.json`,
   owned by root with mode 0600:

```json
{
  "journalDir": "/host/sonic-operator-host-journal",
  "redisAddress": "127.0.0.1:6379",
  "vlanJournalDir": "/host/sonic-operator-vlan-journal",
  "breakoutJournalDir": "/host/sonic-operator-breakout-journal",
  "networkJournalDir": "/host/sonic-operator-network-journal"
}
```

Requirements for this configuration:

- These paths (the FleetHostV1 layout) must match every reader and writer. Keep all
  cooperating journals. The FleetHostV2 layout adds
  `"transactionJournalDir": "/host/sonic-operator-transaction-journal"`, the
  agent's transaction journal, so that the watchdog is also the independent
  rollback watchdog of SwitchConfig transactions; see
  [the fleet layouts](agent.md#the-fleet-layouts).
- The host journal directory must already exist as a private, root-owned directory.
- The agent requires exactly the same configuration before it enables host writes.
- Keep `--host-journal-dir` configured on every cooperating agent after first use.
- Overlapping journal locations are rejected.
- Existing data in `/var/lib/sonic-operator/host` needs a deliberate migration. It is
  never adopted, copied or removed automatically.

The standalone command uses `NewRecoveryEngine(RecoveryConfig, backend)` to bind the
host journal and every configured dependency journal before creating the native
backend and engine, so dependency recovery uses the same host path even when the
agent is absent.

### Writer exclusion

Host mutation acquires locks in this order, and holds them through snapshot,
publication and dispatch:

1. config mutex
2. VLAN journal
3. breakout journal
4. network journal
5. host journal

While management has a pending transaction, other network, VLAN, breakout and
interface writers are blocked. Your deployment tooling must keep these shared guards
in place. A writer that is already pending prevents host intent publication.

For legacy state where two transactions are pending, the local watchdog may finish
one already-recorded dependency under all locks and the host baseline/candidate
scope, using its existing fingerprint and activation checks. It never substitutes a
new desired operation. Multiple conflicting dependencies, or a native breakout that
is already ambiguous, stay `RecoveryBlocked` instead of being replayed.

`CheckPending(dir)` does not acquire a reverse host lock. It syncs the directory,
reads an authenticated record while keeping its open-file identity, syncs again, and
then confirms the directory entry still has that identity before accepting
completion or absence. A changed entry or a failed post-read sync keeps the fence in
place. A configured directory that is missing or inaccessible is an error, not
evidence that nothing is pending.

### Rollback

Before activation, the host engine fsyncs a typed rollback record with the previous
working management configuration, active MAC, owner, target, transaction ID and
deadline.

- On Linux, deadlines use boot ID and uptime, so NTP clock corrections cannot
  postpone recovery.
- A reboot invalidates the old deadline, and the previous state is restored at the
  next watchdog run. Process restarts keep the transaction.
- The timer checks every five seconds. Recovery is bounded by the service timeout,
  and candidate activation is bounded inside the rollback window.

### Confirmation

A change is confirmed only with:

- a new authenticated TCP connection
- fresh native readback
- gateway reachability
- a one-use challenge bound to the transaction and that connection

An old connection, stale challenge or expired transaction cannot confirm. After
confirmation, the controller CAS-updates the Switch agent endpoint if the old IP was
removed. Existing network-resource endpoint bindings may then need to be rebound by
your deployment tooling.

### Behavior on lost connectivity

- The switch rolls back locally, without Kubernetes.
- A rolled-back generation is latched so the link does not flap through repeated
  retries. Fix the cause and change the declaration generation before trying again.
- Recovery can resume after partial native dispatch. Both the before and candidate
  states remain durable removal authority until restoration is verified, even if
  Redis has already reverted.
- Recovery restores only typed management fields, regenerates native interfaces,
  restores the MAC and policy routes, and verifies the save.
- For active-MAC drift repair, `ObservedActiveMAC` records the actual pre-dispatch
  MAC, while the before state's active MAC records the intended restoration target.
  Only these recorded values and the candidate are allowed intermediate states; any
  other active MAC stays blocked.
- Immediate recovery detaches RPC cancellation but keeps the held writer-exclusion
  context, so it never waits on its own non-reentrant config mutex.

## Qualified native inputs

### Host profile

Install the image and template qualification as
`/etc/sonic/sonic-operator-host-profile.json` using your artifact tooling. Without a
matching qualification, the corresponding native ownership claim is refused.

| Field | Content |
| --- | --- |
| `imageSHA256` | Exact bytes of `sonic_version.yml` |
| `interfacesSHA256` | Interfaces template |
| `ntpBackend` | `chrony` or `ntpsec` |
| `chronySHA256` / `ntpsecSHA256` | NTP template for the selected backend |
| `snmpSHA256` | The SNMP container's `/usr/share/sonic/templates/snmpd.conf.j2` |
| `consumerSHA256` | Map of fixed consumer names to hashes (below) |

`consumerSHA256` keys identify the installed generators, startup programs and native
consumers. Their paths are fixed in code.

| Area | Keys |
| --- | --- |
| Interfaces | `interfaces-generator` |
| NTP | `ntp-generator`, `ntp-startup`, `ntp-daemon` |
| SNMP | `snmp-init`, `snmp-startup`, `snmp-importer`, `snmp-supervisor-template`, `snmp-daemon`, `snmp-library` |

The two profiles in `config/agent/profiles/` contain hashes measured read-only on the
supported image families:

| SONiC image | NTP backend | Template |
| --- | --- | --- |
| `202411.1216684-48c2d4c3e` | NTPsec | `ntp.conf.j2` |
| `202511.1217682-4784cca11` | chrony | `chrony.conf.j2` |

Rules for profiles:

- If a switch still has a legacy MAC activation, generate a new immutable profile
  that adds its `legacyMACHooks` entry from measured import metadata. Never patch the
  live profile or the measured base profile.
- The [release and source workflow](../site-artifacts.md#building-a-release-and-sources)
  binds builds and published source UIDs. Offline output is not installation or boot
  qualification.
- Every recovery reader must understand `macOwned`, `observedActiveMAC`, causal
  receipts and artifact reservations before publication.
- Ordinary agent/TLS recovery does not replace the independent host recovery service.

### Artifact updates

Artifact activation that can change these native consumers or the profile must
respect `host.CheckPending(hostJournalDir)` and your per-switch exclusion. Durability
failures remain fenced. `DeferForRecordedRecovery` is only for completing a validated
existing journal under the complete lock set; it is not an artifact bypass. Artifact
sync must not overwrite the native-runtime receipt directory.

### Legacy MAC hooks

If a switch already has a management MAC helper, your artifact tooling must first
import it unchanged. A `legacyMACHooks` entry then allows adoption of the equal
state while the old boot hook stays in place.

| Field | Description |
| --- | --- |
| `kind` | `management-mac-python` or `management-mac-shell` (deprecated legacy names: `dc-management-only`, `set-management`) |
| `hookSHA256` | Exact hook hash |
| `helperSHA256` | Exact helper hash |
| `baseMAC` | Switch base MAC |
| `mac` | Management MAC set by the hook |
| `addresses` | Original typed address list |
| `hostname` | Required for `management-mac-python`, optional for the legacy `dc-management-only`; must not be set for the shell helper |

- `management-mac-python` requires `hostname` because that helper selects its MAC by
  hostname. Qualification fails unless the switch reports that hostname.
- All executable paths are fixed by the kind. The profile cannot supply a command or
  path.
- Address and MAC changes stay blocked while a conflicting legacy activation exists.
- Equal-state adoption writes the equivalent typed boot input and the new fixed
  drop-in without changing the active MAC or cycling eth0. Only after that should the
  old hook be removed.

### Managed boot files

| File | Purpose |
| --- | --- |
| `/etc/sonic/sonic-operator-management.json` | Typed management boot input |
| `interfaces-config.service.d/90-sonic-operator-management.conf` | Fixed systemd drop-in that activates it |

Both are generated from the resource. If you omit the MAC, that field is not owned.
The local boot helper restores management policy-table routes after an actual MAC
link cycle. Device, base and front-panel MAC values are never changed.

## Testing

Unit tests cover closed validation, credential redaction, no-op adoption, native
drift, partial-dispatch recovery, wall-clock changes and reboots, fresh-connection
confirmation and blocked retry. Native fixture tests distinguish Redis, generated
files, addresses, routes and MAC. Controller tests cover Secret resolution and
new-connection endpoint confirmation; the envtest suite validates installed CRD
schemas.

Local integration tests use a disposable Redis fixture with per-child ACL identity,
independent kernel and saved-file state, and real worker termination at 13 rollback
boundaries. They cover field-delta CAS, gateway-less NULL rows, legacy dependency
recovery and publication interleavings.

### Read-only qualification against real switches

`TestNativeReadOnlyQualification` is opt-in and skipped by default. It runs the real
native backend through a command-allowlisted SSH adapter, verifies the current
management runtime and system configuration/persistence, and rejects an unapplied
synthetic declaration. The profile is supplied in memory. The test never installs a
profile or calls mutation, save, restart or CAS methods. System runtime adoption
stays unproven without a causal activation receipt.

It reads its targets from these environment variables (see the test for details):

| Variable | Purpose |
| --- | --- |
| `SONIC_HOST_READONLY_QUALIFY` | Set to `1` to enable the test |
| `SONIC_HOST_READONLY_TARGETS` | Switches to inspect |
| `SONIC_HOST_SSH_ROOT` | Workspace root; the SSH configuration references its identity key relative to it |
| `SONIC_HOST_SSH_CONFIG` | SSH configuration to use |
| `SONIC_HOST_READONLY_MAC_HOOKS` | Legacy MAC hook declarations for the targets |

```sh
SONIC_HOST_READONLY_QUALIFY=1 \
SONIC_HOST_SSH_ROOT=/path/to/sonic \
GOMAXPROCS=3 go test -p 2 ./internal/agent/host \
  -run '^TestNativeReadOnlyQualification$' -v -count=1
```
