# Declared site artifacts and agent recovery

## Overview

`SwitchArtifact` is a namespaced resource that declares and enforces one switch's artifact bundle: the agent binary, its systemd unit and TLS material, and optional platform files such as Python platform packages. Use it when you want the operator to install, update and roll back these files on a switch instead of managing them by hand.

Key properties:

- Every file has a typed destination slot, a SHA256 and an ordered list of references to immutable ConfigMap chunks in the resource's namespace.
- Certificate, private key and CA slots require references to immutable Secrets.
- The agent's TLS pair (`AgentCertificate`, `AgentKey`) is per switch. The artifact controller does not stage a `Manage` `SwitchArtifact` whose TLS pair is in a Secret that a `SwitchArtifact` of another switch (`Manage` or `Observe`) also declares. It sets `Ready=False` with reason `TLSSecretShared`; the message names the Secret, the other switch and its `SwitchArtifact`. This is not a reconcile error: the check runs again every minute, and at once when the `SwitchArtifact` changes. A rollout that released the switch shows the same message in its batch and deadline messages. `AgentCA` may be shared. The check runs only before a stage: a candidate already in flight is still observed and confirmed. After an upgrade, `SwitchArtifact`s that already share a TLS Secret keep running and being observed; the next change of one of them is not staged until each switch has its own Secret.
- Every reference includes the source object's UID, so deleting and recreating an object cannot substitute different content.
- The controller resolves and checks the actual content before staging, and rechecks the declaration, target and source identities immediately before mutation.
- The CRD and runtime validators reject arbitrary paths, unit text and shell commands. Agent service arguments are generated from typed options.
- An independent supervisor on the switch performs installation and rollback. It requires an independently installed, root-owned baseline policy whose exact SONiC image hash and platform destination map match the host.

## How it works

### Independent supervisor

The main agent exposes `ArtifactService` on its existing mandatory mTLS listener. It talks to an external supervisor over a root-only Unix socket. The agent process does not own the rollback timer or the installation; the supervisor does.

- The generated main-agent unit has an ordering dependency on the supervisor (but no hard `Requires=`), so the agent can still start and repair bootstrap drift if the supervisor cannot start.
- The supervisor uses `Type=notify`. Confirmed boot inputs are restored before rc-local, platform-module installation and native platform services are released.

### Activation modes

**AgentRestart**

1. Content is staged and verified, and recovery metadata is durably recorded.
2. The supervisor atomically installs the files and restarts the agent.
3. The controller reconnects over mTLS and obtains fresh health evidence before confirming the transaction's random token, which is bound to owner, target and generation.

A bundle can keep its platform files unchanged while rotating the agent or its certificates. That operation does not reinstall packages or restart ASIC services.

**PlatformNextBoot**

- Changed inputs wait for a new cold-boot identity before installation. Fast/warm reboot with ASIC reuse is not qualified for changed platform inputs.
- The operator never initiates a reboot remotely.
- A five-minute confirmation window starts on activation.
- Inputs that are already installed and proven are not rewritten or restarted. A first platform import still needs guarded provenance activation, and missing loaded-TLS evidence still requires a restart.
- Platform activation runs only after native startup and installation jobs have settled. The qualified wheel's exact package tree and metadata are installed under a transaction fence, and the existing pmon container is kept. Independent timeouts bound orphaned installers.
- Qualified Python daemons restart under an isolated import-provenance wrapper. Changed ASIC inputs also regenerate swss/syncd.

### Rollback behavior

- An interrupted partial installation rolls back.
- An unconfirmed agent update or certificate renewal rolls back after five minutes, even if the agent or controller dies. The deadline uses boot identity and monotonic uptime, so an NTP wall-clock step cannot extend it.
- Recovery has its own process identity and health verification. If health fails, the phase stays `RollingBack`; recovery is never reported as successful merely because files were copied.
- Last-confirmed content stays available for boot restoration after a failed update. Drift observed before a new attempt does not replace the last-confirmed rollback version.
- Pre-install compare-and-swap conflicts preserve local edits.

### Bootstrap ownership

The first reachable main agent that supports `ArtifactService` is the deployment's trust seed. After that, **`SwitchArtifact.spec.bootstrap` owns three fixed files**: the supervisor binary, its canonical unit and the baseline policy.

- Supervisor and policy bytes come from immutable, UID-pinned ConfigMaps. The unit is generated by the protocol and has a declared SHA256.
- The agent's separate `Bootstrap` RPC enforces these three fixed paths and their running/boot state before the controller attempts any artifact writes.
- The durable owner/hash record is `/host/sonic-operator-artifact-bootstrap/owner.json`. It contains no binary or policy bytes.
- An interrupted bootstrap installation resumes from the same cluster inputs.
- Changing the bootstrap identity requires an explicit baseline migration. Normal agent updates preserve the independent recovery baseline. See [Migrating the bootstrap baseline](#migrating-the-bootstrap-baseline).

### Migrating the bootstrap baseline

`spec.bootstrap` is immutable, with one exception: to accept a new agent build you can replace the supervisor and policy on the **existing** SwitchArtifact. Never delete and recreate the resource; the switch records its UID as the owner of the bootstrap, the artifact journal and the host recovery suite.

1. Build the new agent and supervisor and compose a policy whose `agentBuilds` contains both the currently running build (for rollback) and the new one. Keep `baseline`, the image hash and platform fields unchanged.
2. Publish the new supervisor chunks and policy as immutable ConfigMaps.
3. On the switch, move `/host/sonic-operator-artifact-bootstrap/owner.json` aside. The running agent rejects a different bootstrap identity while that record exists.
4. Update the SwitchArtifact: set the new `supervisorSHA256`, `supervisorChunks`, `policySHA256` and `policyRef`, and set `spec.bootstrapMigrationFrom` to the **previous** `policySHA256`. The API rejects the change otherwise, and also if `hostRecovery` or `unitSHA256` differ.
5. Wait until the agent has installed and activated the new bootstrap and the resource is Verified again. Then update the `AgentBinary` slot to the new build through the normal guarded update; the supervisor rolls back automatically if the controller doesn't confirm it within five minutes.

The running agent must understand the new policy. Agents built before the imported MAC unit reader (`host-imported-mac-unit-v1`) reject any policy that declares it. To upgrade such a switch without an out-of-band step, build the release with `make host-artifact-binaries RELEASE_BUILD_TAGS=legacy_release`: the binaries then declare only the eight legacy capabilities, so the old agent can install the new policy and remains a valid rollback target. Switches with imported MAC hooks that need the new reader cannot use legacy builds.

### Journal and content store

The metadata journal records identities, hashes, modes, deadlines and state. It does not contain artifact bytes or Secret values. Separate private content files hold the staged and previous material needed for recovery.

- Content-store directories are `0700` and files `0600`. Do not publish the private recovery content store.
- Destination paths reject symlinks and untrusted ownership or writability, use confined filesystem resolution, and fsync atomic replacements and directory creation.

## Prerequisites and permissions

### Enable gates

Management requires all three of:

| Component | Setting |
|---|---|
| Operator | `--allow-artifacts=true` and `--observe-only=false` |
| `SwitchArtifact` | `managementPolicy: Manage` |
| Agent | `--allow-artifacts=true` and `--read-only=false` |

### Seed unit

The seed agent unit needs the artifact write gate and filesystem access to the fixed bootstrap destinations. A unit with `ProtectSystem=strict` that only allows writes to `/etc/sonic` and `/host` cannot bootstrap executables, units or TLS policy. Update the initial unit when you enable this capability; a managed unit cannot repair privileges that its seed was denied.

Before the first self-update, the seed must install a compatible binary, the generated unit and complete TLS inputs. The same explicitly supplied binary can serve as both the first seed and the fallback. This does not qualify an arbitrary older standalone binary.

Unit identities:

- Agent and supervisor: `User=root`, `Group=root`, `UMask=0077`.
- Host recovery: `User=root` (root's default primary group), `UMask=0077`, `Type=oneshot`, 45-second timeout.
- The independent watchdog/boot adapter uses local configuration and profile only; it needs no agent, cluster or TLS connection.

Keep host-root access to Redis, Docker, netlink/ip, systemd, process root and executable, `/proc/PID/environ` and `/proc/PID/map_files`. Do not add private namespaces, `ProtectProc` or capability pruning without native qualification on the target platform.

| Fixed writable area | Required identity and permissions |
|---|---|
| `/usr/local/sbin` | Fixed agent, supervisor, watchdog and recognized helpers, `0755`; create/rename/fsync parents |
| `/etc/systemd/system`, qualified `interfaces-config.service.d` | Fixed units, timer and adapters, `0644`; parent creation, daemon-reload, enable, qualified restart |
| `/etc/sonic-operator-agent` | Private `0700` directory; policy and TLS inputs `0600` |
| `/etc/sonic` | Host config, profile and SNMP generating inputs `0600`, plus native SONiC generating/persistent paths |
| `/host/sonic-operator-artifacts`, `-artifact-bootstrap`, `-artifact-content`, `-host-bootstrap`, `-host-journal`, `-vlan-journal`, `-breakout-journal`, `-network-journal` | Each full path has the prefix `/host/sonic-operator`; private stores `0700`, journal/protected files `0600`; durable parent creation and publication |
| `/run/sonic-operator-agent`, `/run/sonic-operator-artifacts` | Separate `0700` runtime directories for the private TLS receipt/material and the supervisor socket |

The agent validates private stores and their parents as trusted, root-owned non-symlinks. It never recursively chmods, copies, deletes or adopts existing data. Permission, storage or full-disk failures keep activation fenced. Keep runtime TLS receipts separate from source TLS files.

## Building a release and sources

### Build the binaries and release metadata

Each release tag builds the four binaries and their release metadata in CI and
attaches them, signed, to the GitHub release: `host-artifact-agent-linux-amd64`,
`-supervisor-`, `-watchdog-`, `-controller-` and `host-artifact-v1-<sha256>.json`.
To use them, verify them and continue with [source
manifests](#generate-source-manifests); see [Releasing](development/releasing.md#from-a-release-to-a-switchartifact).
The CI build runs exactly the steps below, with the agent as its own fallback.

To build them yourself, for example for an unreleased commit or with an older
agent as an additional fallback, from a clean committed checkout:

```sh
GOMAXPROCS=3 make host-artifact-binaries
go run ./hack/host-artifact-release \
  --agent bin/host-artifact-release/agent \
  --supervisor bin/host-artifact-release/supervisor \
  --watchdog bin/host-artifact-release/watchdog \
  --controller bin/host-artifact-release/controller \
  --fallbacks bin/host-artifact-release/agent
```

`make host-artifact-release` runs both steps; `HOST_ARTIFACT_RELEASE_OUT` sets the output directory.

- Build flags: Linux amd64, `CGO_ENABLED=0`, `-trimpath`, `-buildvcs=true`, `-ldflags='-s -w'`. Never add `-X` to the ldflags: the generator refuses link-time overrides. The binaries read their `--version` from the Go VCS build information instead.
- The generator reads the actual ELF/Go build provenance and compiled capability declaration, rejects dirty or mismatched builds, and checks that each build commit exists in the repository and descends from every commit in `releasebundle.Floors` (empty by default; set it to fixes that releases must never fall below). Builds that declare the `host-imported-mac-unit-v1` capability must also descend from `releasebundle.ImportedMACFloors`, and the release records exactly the floors that apply to its agent build.
- Binary inspection and chunk publication use the same retained, bounded byte buffer, so replacing a build output file afterwards cannot substitute different bytes.
- Output: `config/agent/releases/<json-sha256>.json` (git-ignored; publish it with your release, not in source). Schema: `config/agent/releases/host-artifact-v1.schema.json`.
- Generated release JSON always contains `reviewRequired: true`. It describes the build; it does not authorize deployment.

### Generate source manifests

Pass the release path and the measured profile for your SONiC image:

```sh
go run ./hack/host-artifact-sources \
  --release "$RELEASE_JSON" --baseline "$BASELINE_NAME" \
  --profile config/agent/profiles/202411.1216684-48c2d4c3e.json \
  --agent bin/host-artifact-release/agent \
  --supervisor bin/host-artifact-release/supervisor \
  --watchdog bin/host-artifact-release/watchdog
```

Two measured base profiles are provided:

- `202411.1216684-48c2d4c3e.json`
- `202511.1217682-4784cca11.json` (uses chrony rather than NTPsec)

Flags:

| Flag | Default | Purpose |
|---|---|---|
| `--repo` | `.` | Source repository with ancestry objects |
| `--release` | | Content-addressed release JSON |
| `--profile` | | Measured base profile JSON |
| `--baseline` | | Explicit immutable baseline name |
| `--switch-input` | | Optional per-switch agent/hook metadata JSON |
| `--agent`, `--supervisor`, `--watchdog` | | Release binaries |
| `--additional-public-bytes` | `0` | Total bytes of separately prepared platform/public files |
| `--out` | `config/agent/profiles` | Content-addressed source manifest output |
| `--objects-out` | `bin/host-artifact-sources` | Immutable ConfigMap JSON output (large; keep out of Git) |

Outputs:

- Content-addressed source metadata is written to `config/agent/profiles/`.
- The (large) immutable ConfigMaps are written to `bin/host-artifact-sources/`, which is ignored by Git.
- Sources use ordered 256-KiB chunks and actual hashes, and contain **no UID**; UIDs are bound at publication.
- Sizing reserves the full TLS maximum (3 × 64 KiB) plus `--additional-public-bytes`. Aggregate checks run before any output is written and never raise the 128-MiB bundle limit.
- The generated policy covers host and agent files only. A platform policy needs its own exact destinations and consumers, verified for that specific switch; do not copy it to other switches. Recheck the complete aggregate size after adding it.

### Per-switch input

Without `--switch-input`, the output is an **unqualified base-profile source set**. To qualify a specific switch, pass a JSON file with:

- `switch`: the target switch.
- `agent`: typed agent options.
- `importedMACEnvironment` (optional): set to `sonic-dpu-none-v1` on images whose systemd generator adds a non-DPU `environment.conf` drop-in to `interfaces-config.service`. The tool then qualifies that generated drop-in and the native unit fragment exactly, and remeasures them after regeneration, bootstrap repair and boot. It does not take ownership of the generated file.
- `hooks`: imported legacy management-MAC hooks. Each hook supplies:
  - `declaration`: a `LegacyMACHook` with `kind`, observed base/active MAC and address tuple. For `kind: management-mac-python`, `hostname` is **required** (the Python helper selects its MAC by hostname) and must be a lowercase DNS label such as `leaf-01`. For `management-mac-shell`, `hostname` must be omitted. The legacy kind names `dc-management-only` and `set-management` from earlier releases are still accepted for installed hooks; new declarations should use the current names.
  - `interpreterSHA256`: the measured interpreter hash.
  - `helperFile`, `sourceHookFile` and `sourceHookSHA256`.

The tool checks pinned helper bytes and the captured activation-unit syntax, and a new profile includes import and interpreter evidence. Do not patch an installed profile or add exceptions to a measured base profile. Imports are never selected by switch name; a switch without its own qualified input stays unqualified.

## Publishing

Generated files are not publication. Deploy as follows:

1. Rebuild all four binaries from the source you intend to deploy and verify the release, policy, candidate and fallback hashes.
2. Create the software, profile and policy ConfigMaps with `immutable: true` in the resource namespace.
3. Read back the **server-returned `metadata.uid`**, immutability, key bytes and hashes. Bind every ordered reference in the API to that UID.
4. Create TLS material separately as immutable Secrets and bind their actual UIDs. Certificates, private keys and SNMP secrets must never be stored in Git, generator output or public manifests. Each TLS file read is bounded to 64 KiB; the generators do not need secret contents.
5. Compose the `bootstrap` and `hostRecovery` references and generated hashes, plus the complete agent recovery set (see below). Choose `hostRecovery.journalLayout` before the first bootstrap of a switch: `FleetHostV2` if its agent will apply SwitchConfig transactions, because only its watchdog watches the transaction journal `/host/sonic-operator-transaction-journal`. A switch keeps its layout; see [the fleet layouts](usage/agent.md#the-fleet-layouts). `hack/host-artifact-sources` takes it as `hostJournalLayout` in the switch input (default `FleetHostV1`).
6. Seed every reader and the independent recovery service before enabling any new writers.
7. On the target switch, verify installation and effective units, the old hook/timer inventory, reservation and confirmation recovery, boot/interruption behavior and forwarding before relying on it.

`config/agent/reference-baseline.json` is publishable as an immutable bootstrap policy ConfigMap, but see [Baseline policy](#baseline-policy) before reusing it.

## Capabilities and accepted builds

`releaseinfo.Current()` is compiled into the controller, agent, supervisor and host recovery binaries.

- `--release-info` prints public source and capability metadata.
- The watchdog's `--check-installation` additionally qualifies the installed suite, profile/config and the measured watchdog binary.
- `ArtifactService.GetCapabilities` is read-only and works with mutation disabled. The optional client method is `ArtifactCapabilities(context.Context) (releaseinfo.Info, error)`.

Capabilities describe implemented support, not permission. Required names:

`routing-safe-writers-v1`, `artifact-reservation-v1`, `artifact-chunks-v1`, `host-observed-active-mac-v1`, `host-causal-runtime-v1`, `host-artifact-admission-v1`, `host-mac-ownership-v1`, `host-bootstrap-v1`

Unknown, duplicate or missing capabilities are rejected.

### Accepted agent builds

The immutable `bootstrap.policyRef` contains `agentBuilds`, keyed by the **actual AgentBinary SHA256**, each with a full 40-character `sourceCommit` and the exact capability set. At most 16 builds are allowed.

- Before confirmation, the client compares the loaded capabilities with that hash's policy entry.
- Native health independently hashes `/proc/PID/exe` against the installed executable and the accepted policy. Self-reported metadata cannot authorize unlisted code.
- Observe mode also accepts a capability declaration matching a previously accepted older release, so it can report `Unowned`, confirmed-old, `Staged` or `RolledBack` lifecycle state while a different candidate is desired. Phase, token, identity and reason remain visible, but `RuntimeVerified` is false for the candidate.
- Confirmation still requires the exact candidate declaration before the final freshness check. Staging still verifies the actual candidate and fallback hashes.
- Adding new accepted builds requires migrating the immutable baseline (see [Migrating the bootstrap baseline](#migrating-the-bootstrap-baseline)).

### Agent recovery set

Every agent, unit or TLS update requires all five recovery slots: `AgentBinary`, `AgentUnit`, `AgentCertificate`, `AgentKey`, `AgentCA`.

- Both the candidate and the protected old binary must be accepted builds. The fallback comes from last-confirmed content when present, not from possibly drifted disk bytes.
- The old TLS pair and trust must be restorable.
- Both units must exactly match the typed generator, keep the host/artifact guards and preserve the bind address and port.
- TLS-only manifests cannot satisfy foreign recovery.
- Recovery rechecks protected bytes and accepts only these five slots; future `Agent...` names are not included by prefix. The supervisor/watchdog, host profile, config, imported hooks/helpers and native receipts belong to the immutable bootstrap domain.

Never strip `macOwned`, `observedActiveMAC`, `bootRuntimeIdentity`, `packagesPrepared`, receipts or reservations to downgrade, including in `Idle` state with durable ownership. Older records remain readable; incomplete or below-floor recovery stays fenced.

## Status and ownership

Configuration, native runtime, durable persistence and recovery phase are reported independently.

- Observe-mode resources never report managed Ready.
- A resource is Ready only after confirmation and fresh independent checks.
- Reconciliation is blocked by: source deletion, source UID replacement, changes to the switch UID, endpoint or credential reference, and another bundle owner.
- Deleting a resource orphans the confirmed content and durable owner identity. It does not remove the working agent or transfer ownership to a recreated resource. Pending updates are still recovered independently.
- Status carries bounded, non-secret recovery reason codes.
- `status.rolledBackGeneration` is the generation whose declaration the switch rolled back; the controller does not stage it again.

Certificate rotation must keep a trust overlap that lets the controller connect with the new material. Otherwise the supervisor restores the previous working material.

## Fleet rollout

A `SwitchArtifactRollout` releases one declaration to many switches in batches and pauses when a switch rolls it back. It does not talk to a switch: it writes the `SwitchArtifact` of each switch it releases, and the artifact controller and the switch-local supervisor do the rest as for a single `SwitchArtifact`. An unconfirmed candidate is still rolled back by the supervisor at its deadline, whatever the rollout does.

The controller runs when the manager has `--allow-artifacts` and `--observe-only=false`.

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchArtifactRollout
metadata:
  name: agents
  namespace: fleet
spec:
  selector:
    matchLabels:
      role: leaf
  stages:
  - name: canary
    selector:
      matchLabels:
        rollout.example.com/canary: "true"
  spineSelector:                # required, not empty; may match no Switch
    matchLabels:
      role: spine
  batchSize: 4
  pauseOnFailure: true          # default
  progressDeadlineSeconds: 900  # default
  retainSlots: [AgentCertificate, AgentKey]
  template:                     # a SwitchArtifact spec without switchName
    managementPolicy: Manage
    baseline: site-a
    bootstrap: {...}
    agent: {...}
    files:
    - slot: AgentBinary
      sha256: ...
      chunks: [...]
```

- **SwitchArtifacts.** The rollout writes `<rollout>-<switch>` in its own namespace, labelled `sonic.k8c.io/artifact-rollout=<rollout>` and annotated with the revision (`sonic.k8c.io/artifact-rollout-revision`, a digest of the template) and with the groups of the switch at the time of the write: `sonic.k8c.io/artifact-spine: "true"` for a spine, and `sonic.k8c.io/artifact-mlag-group` with the switch and its MLAG peers, comma-separated in name order. It never deletes one, also not when the rollout is deleted or a switch leaves the selection: the `SwitchArtifact`'s UID is the owner the switch recorded (see [Status and ownership](#status-and-ownership)).
- **Taking over an existing SwitchArtifact.** Label it `sonic.k8c.io/artifact-rollout=<rollout>`. The rollout then writes that object, so the switch keeps its owner. A switch that any other `SwitchArtifact` declares (in any namespace) is held back: phase `Paused`, reason `Held`, and the message names that object.
- **Per-switch content.** The agent's TLS pair is per switch: the API server refuses a template that declares `AgentCertificate` or `AgentKey`. A bundle that carries them lists them in `retainSlots`, and the rollout takes them from the switch's existing `SwitchArtifact`. `AgentCA` may be retained too, or declared in the template when every switch trusts the same CA. A switch without a `SwitchArtifact` that declares every retained slot is held back.
- **Naming per-switch TLS Secrets.** Because the rollout retains the TLS pair, the template names no TLS Secret at all; each switch's own `SwitchArtifact` names its pair before the rollout starts. Give each switch its own immutable Secret, named after the switch, for example `<switch>-agent-tls` with keys `tls.crt` and `tls.key`, and reference it from that switch's `SwitchArtifact` only. A pair copied from one `SwitchArtifact` to another, for example by cloning a `SwitchArtifact` to seed a second switch, is refused with `TLSSecretShared` when the rollout releases either switch. Issue a certificate per switch from the same CA, and keep the CA in a shared Secret for the `AgentCA` slot.
- **Order.** Every switch of a stage is released before any switch of a later stage; switches no stage selects come last; within a stage, name order. A switch that is held back holds back the later stages, but not the other switches of its stage. At most one spine, and one member of each MLAG pair (from `SwitchMLAG`), is released per batch. A spine or MLAG member is not released while any `SwitchArtifact` of another spine or of its MLAG peer has an unobserved generation or is neither confirmed nor rolled back (phase `Paused`, reason `Blocked`, the message names that `SwitchArtifact` and what the artifact controller last reported for it). An `Observe` `SwitchArtifact` changes nothing on its switch, so it holds back nothing on its own; while a `Manage` `SwitchArtifact` of the same switch is changing too, it is named with "Observe declaration not running on the switch; set Manage or delete it". The rollout checks every `SwitchArtifact`, of any namespace and owner, including another rollout's and those of switches it does not select.
- **Spines.** `spineSelector` is required, and the API server refuses an empty one (`spineSelector: {}` matches every Switch, not none). For a fabric without spines, select a label no Switch carries:

  ```yaml
  spineSelector:
    matchLabels:
      sonic.k8c.io/no-spines: "true"
  ```

  A switch is a spine when the `spineSelector` of any `SwitchArtifactRollout` in the cluster matches it, so that all rollouts take the same switches as spines.
- **The groups outlive the rollout.** A switch is also a spine while any of its `SwitchArtifact`s carries `sonic.k8c.io/artifact-spine: "true"`, and the switches an `sonic.k8c.io/artifact-mlag-group` annotation lists are MLAG peers, also after the `SwitchMLAG` is gone. So editing or deleting the rollout that released a spine, or deleting a `SwitchMLAG`, does not let another rollout release a second member of the group while the first is still changing. The next write of a `SwitchArtifact` sets the annotations from the selectors and `SwitchMLAG`s of that time. A hand-written `SwitchArtifact` may carry them too. Remove a stale annotation by hand when a switch is no longer a spine or MLAG member and its `SwitchArtifact` is not written again.
- **A SwitchArtifact without a Switch** (an orphan) is in every group, since its labels and MLAG pairs are unknown. While it has not been confirmed or rolled back, it holds back every spine and MLAG release of every rollout, and the staging of every other `SwitchArtifact`; the message reads "Switch X does not exist; delete the SwitchArtifact ns/name once the device is gone". An orphan whose last state was confirmed or rolled back (`status.confirmedGeneration` or `status.rolledBackGeneration` equals its generation) holds back nothing.
- **A release recorded but not yet written** (its write failed, or the manager stopped in between) passes the same checks again before it is written. If another spine or MLAG peer started changing in the meantime, or the rollout was paused (by a failure, the deadline, an abort or `spec.paused`), it is dropped: nothing of it reached the switch, and the switch is released again in order later.
- **One decision at a time.** The rollout controller runs with a single worker, and the checks above rely on it: one rollout's step reads the `SwitchArtifact`s another rollout's step wrote. Run a single active manager (`--leader-elect` when more than one replica runs).
- **The artifact controller applies the same gate.** Before it stages a `SwitchArtifact`, hand-written or a rollout's, the artifact controller checks the same spine and MLAG groups: it does not stage while a `SwitchArtifact` of another member may be changing. Such a `SwitchArtifact` waits with reason `WaitingForGroup` on its conditions (the message names what it waits for) and reports phase `Unknown`, so that it does not look confirmed to the other gates; it is checked again every 15 seconds. Of two that wait for each other, the one first in `namespace/name` order goes first. The gate checks of the controller's workers are serialized, and a `SwitchArtifact` yields only to a `WaitingForGroup` marker that this manager process wrote itself and that has not passed the gate since; a marker found in the stored status but not written by this process (for example one left by a manager that stopped between a stage call and its status write) counts as changing. After a restart or a leader hand-off, nothing is yielded to until markers are written again, which delays staging by one pass but never lets a stale marker through. The tie-break is per process, so it relies on a single active manager, as the rollout controller does: `--leader-elect`, the default of the shipped manager deployment (`config/manager`), keeps it so when more than one replica runs. This can hold a hand-written `SwitchArtifact` that used to be staged at once: one of a spine waits while another spine's `SwitchArtifact` is unconfirmed, for any reason (a `Manage` declaration the switch does not confirm, an unreachable switch), and an unconfirmed orphan holds back everything.
- **A switch leaves the selection** (label or selector changed, or the `Switch` deleted) after it was released: it stays in the batch, marked "left the selection" in the message, until its `SwitchArtifact` is confirmed or rolled back, or the progress deadline moves it to `status.stalled`. A release whose `SwitchArtifact` was never written is dropped, since nothing of it reached the switch.
- **A batch completes** when the `SwitchArtifact` of each switch in it reports, for its current generation, phase `Confirmed` with configuration, runtime and persistence verified. Only then is the next batch released. While a batch waits, the message carries what the artifact controller last reported for a `SwitchArtifact` it could not go on with (for example a refusal of the switch's supervisor), and so does the pause at the progress deadline.
- **Complete** means every selected switch confirmed the revision. A switch whose `SwitchArtifact` declares the revision but is unconfirmed and in no list of the status (for example a write that the client saw fail and the API server committed later) is added to `status.stalled`, and the rollout is `Degraded` until it is confirmed or rolls back.
- **A switch rolls back** its candidate (`status.rolledBackGeneration` of the `SwitchArtifact` equals its generation): the switch is listed in `status.failed` with the revision and the artifact identity it rolled back, and with `pauseOnFailure` the rollout pauses with reason `Failed`; the message names the switch and the identity. No further batch is released until `spec.resume` is set to a new value. A failure resumed past does not pause the rollout again. A `SwitchArtifact` the API server refuses to write (for example a bootstrap change without `bootstrapMigrationFrom`) is recorded the same way, with reason `Rejected`.
- **The progress deadline** passes before a batch completes (default 900 seconds, longer than the supervisor's five-minute deadline): the switches move to `status.stalled` and the rollout pauses with reason `ProgressDeadlineExceeded`. A stalled switch that later rolls back is recorded as a failure. A release whose `SwitchArtifact` could not be written by then (for example, the API server kept failing) is dropped from the batch, and the pause message carries the last write error.
- **Resume** (`spec.resume` set to a new value) continues without waiting for failed or stalled switches and ends an abort. **Abort** (`spec.abort` set to a new value) releases nothing until the next resume; switches already released keep their declaration. **`spec.paused: true`** stops new batches; a released batch still completes.
- **A new template** starts again from the first stage. A paused rollout stays paused until it is resumed: fix the template and resume in one edit.
- **Creating a rollout writes SwitchArtifacts.** The first batch is released as soon as the rollout exists, so permission to create a `SwitchArtifactRollout` amounts to permission to create and update `SwitchArtifact`s in its namespace. Grant it like that, and create a rollout with `spec.paused: true` to review its first batch in the status before anything is written.
- **A SwitchArtifact deleted in flight** may leave its candidate running on the switch, and nothing reports when the switch settles. A release whose `SwitchArtifact` the rollout saw written (`written: true` in the batch) and that is then deleted stays in the batch until the progress deadline, marked as deleted in the message, and is not recreated; then the rollout pauses with reason `ProgressDeadlineExceeded` and the release moves to `status.stalled`, where it stays until `spec.resume` is set to a new value. Until then no rollout releases, and the artifact controller does not stage, another member of the switch's groups. The groups are those recorded in the release (`spine`, `mlagGroup`) when it was released, so a later selector edit or `SwitchMLAG` deletion does not take the switch out of them. Check that the switch settled (confirmed or rolled back), then resume. This protection covers only releases a rollout wrote: a hand-written `SwitchArtifact` has no such record, and deleting one while its candidate is in flight lifts the gate for its groups at once. Deleting the rollout that holds the record lifts it too.
- **A deleted SwitchArtifact is recreated.** If a `SwitchArtifact` the rollout wrote is deleted while its switch is still selected, the next batch that reaches the switch creates a new one, with a new UID. The switch recorded the old UID as owner and refuses the new one ("artifact ownership conflict"), so the new `SwitchArtifact` is blocked, nothing is installed, and the rollout pauses at the progress deadline. Migrate the switch's owner, or take the switch out of the selection; do not delete a rollout's `SwitchArtifact`s to undo a release.
- **An invalid spec** (a selector the controller cannot parse) is reported with phase `Degraded`, reason `InvalidSpec` and the error in the message, and nothing is released. During a pause that only a resume ends (`Failed`, `ProgressDeadlineExceeded`), the reason is kept and the message keeps the pause, so fixing the spec does not end the pause. A resume set in the same edit as an invalid spec takes effect once the spec is valid again.
- **Status writes rejected by the schema.** On API servers without CRD validation ratcheting, a rollout stored before a schema rule it breaks (for example an empty `spineSelector`, stored before the rule existed) has every status write rejected, so `InvalidSpec` cannot be shown in its status. The controller then emits a `Warning` Event with reason `StatusRejected` on the rollout (`kubectl get events --field-selector involvedObject.name=<rollout>`); fix the spec so that it passes the current schema.
- `kubectl get switchartifactrollouts` shows the phase, reason, batch number and the pending and updated switch counts; `-o wide` adds the revision and the message.

## Recovery and safety guarantees

### Reservation

Before live mutation, the supervisor publishes `reservation.json` while holding the complete set of writer locks. Privately `Staged` content waiting for a boot is not a reservation.

- New pending publication and ordinary writes call `artifactstate.CheckPending` under the same locks.
- Existing recorded recovery uses `CheckRecovery` with its validated before/candidate authority only, and cannot publish a new request. This also covers confirmed boot restoration.
- If an already-pending foreign journal needs an agent that a candidate update broke, a recovery-only path replays the validated old agent files and restarts the agent. It does not replace platform files or change foreign journals. Once the agent is healthy, foreign recovery finishes and the remaining artifact rollback completes. Only a typed, validated foreign-pending exclusion may trigger this restricted path; ordinary native or readiness errors stay in their own transaction's recovery.
- The compiled capability set and accepted-binary floor supplement cooperating journals. A CLI flag alone cannot certify a rollback executable.

### Package installation and repair

The installer does not run `pip uninstall` or derive cleanup paths from a possibly incomplete installed `RECORD`.

- The qualified pure-Python wheel is converted into an exact, bounded candidate tree. Wheel member paths, hashes and `RECORD` must match the qualified package layout.
- Before either target (host or pmon) changes, the supervisor snapshots the complete allowed code and metadata/receipt tree and fsyncs the before/candidate hashes in its journal.
- One package lock covers inspection, publication, replacement and repair. Recovery rebuilds the protected before tree even when `RECORD` is missing or malformed.
- An installer that survives cancellation stays fenced until it exits and cannot overwrite a repair.
- Replacements are staged in a private, transaction-specific directory on the same filesystem, outside the inspected trees. Recovery removes only its own known, owner-protected temporaries and fsyncs the cleanup. Unknown files and symlinks block repair. Recovery does not depend on Python `finally` cleanup.
- Package payloads use digest-qualified filenames, so preparing a new pair cannot overwrite inherited recovery payloads.
- Package authority is kept per resource generation. An agent- or certificate-only generation carries over the last-confirmed package tree and launcher identity, so confirmation, rollback and later boot restoration keep that authority after old tokens are collected.
- For repair of owned sources, the known-good before tree comes from confirmed authority. The separately observed tree is only a compare-and-swap input; observed drift cannot authorize additional code paths.
- Older package journals without a preparation marker are normalized from their complete, hash-verified before/candidate payload pairs. Missing or corrupt legacy pairs are rejected without replacing the journal. New journals always record an explicit `packagesPrepared` value.

### Import provenance

pmon's four qualified Python daemons are launched through a generated `python3.11 -I -S` wrapper with explicit system and library paths.

- A source-only loader binds every `sonic_platform` import to declared hashes and canonical origins. Unrecorded shadow packages and stale bytecode cannot supply executed platform code. Package repair removes owned caches.
- Health inspects the complete package tree independently of `RECORD` and binds the launch proof to the interpreter, argv, boot, PID and start ticks, manifest and import paths.
- Hardware classes are not instantiated to collect the proof. Snapshot hashes alone are not accepted as proof of runtime adoption.

### Loaded TLS evidence

- At process start, the TLS loader publishes a private receipt for the exact server certificate/chain and client-auth CA bytes loaded into memory. The loaded material is retained privately until copied to the persistent recovery vault.
- Matching on-disk bytes without matching loaded-input evidence trigger a guarded restart.
- Fresh controller TLS peer certificates are compared with the declared chain, not just with a trusted issuer. Server issuer trust and client-auth CA trust stay separate.

### Boot activation and restoration

- Boot activation waits for both containers, their init jobs and the host platform installer to finish. Consumers that are not yet ready stay pending within the monotonic window; a fingerprint mismatch is reported as a separate failure.
- After the initial five-minute startup window, restoration of already-confirmed content enters `RecoveringBoot`, keeping the reservation and confirmed version. Each retry gets a fresh bounded budget, and successful activation is recorded durably so later health retries do not restart consumers repeatedly. This does not extend an unconfirmed candidate's confirmation window.
- Boot-runtime progress is scoped to the current host boot, pmon container ID and start time, generated launcher config and manifest, and daemon PID/start/command and launch-proof identities. It is recorded only after provenance verifies against an unchanged runtime fingerprint.
  - A new host boot restarts input restoration under the existing reservation.
  - Recreating pmon or regenerating its config invalidates progress and requalifies wrapped consumers.
  - Unchanged incarnations only retry health. Older boolean-only progress records are requalified.

### Transfer and staging

- A complete upload offset names a durable, hash-verified blob. On resume, a full-length partial is verified and published under the content-store lock, or reset if invalid. Both sides of the rename are synced before acknowledgement, including when the final acknowledgement was lost.
- Staging validates all destinations before copying any payload and keeps a 512-MiB filesystem recovery reserve.
- Abandoned attempts are cleaned on failure or startup only after durable journal references are established.
- Unknown journal versions, phases and ambiguous JSON stay blocked.

## Resource limits

| Limit | Value |
|---|---|
| Single binary | 96 MiB |
| Complete bundle | 128 MiB |
| gRPC receive ceiling (shared) | 4 MiB |
| Transfer chunk | 256 KiB |
| Private hash cache | 256 MiB |
| Metadata for observe, confirm, bootstrap and stage dispatch | 64 KiB |
| Each TLS file | 64 KiB |
| Staging filesystem reserve | 512 MiB |
| Accepted agent builds in policy | 16 |
| Unconfirmed update rollback | 5 minutes |
| Host recovery timeout | 45 seconds |

Split large binaries across immutable ConfigMaps that stay below the Kubernetes per-object size limit.

Artifact RPCs are admitted globally **before protobuf decoding**, and verified content is reused between reconciles. The Unix supervisor also admits only one request before decoding. Queued work honors cancellation; canceled work never invokes native mutation later.

Generated memory budgets:

| Unit | `GOMEMLIMIT` | `MemoryHigh` | `MemoryMax` |
|---|---|---|---|
| Supervisor | 512MiB | 768M | 1G |
| Main agent | 384MiB | 512M | 768M |

In local maximum-input tests, a 96-MiB chunked transfer added about 2.6 MiB of Go heap, and the largest admitted binary stage used about 333 MiB. These are implementation tests, not a stress qualification on an installed switch. As an example, one tested switch reported about 8 GB of RAM with about 5.5 GB available; check headroom on your own hardware.

## Baseline policy

The immutable baseline policy pins:

- the SONiC version file and the exact destination paths;
- native interpreter, daemon, generator, launcher and service fingerprints (sixteen in the example baseline).

A different image, package layout, generator or runtime input fails qualification.

For platform packages, the wheel and every declared host module must contain identical code. Runtime checks compare code and distribution metadata in host Python (3.13 in the example) and pmon Python 3.11. Generated SAI profile hashes and the running syncd `-p` argument must select `/etc/sai.d/sai.profile`. Only the observed persistent supervisor daemons must be running; completed init jobs are not treated as failed daemons.

`config/agent/reference-baseline.json` is an example baseline measured on one platform and SONiC image. Do not reuse it for other images or platforms; measure and publish a baseline for each.

## Retiring the legacy site hook

`retireLegacyHook: true` requires the complete site bundle.

1. The supervisor keeps the original rc-local hook and helper through staging and health verification.
2. After fresh controller confirmation, it journals `Retiring`, installs fixed inert owner markers at both legacy paths, reloads systemd and verifies persistence.
3. On failure or interruption, both original files are restored before recovery completes.
4. On later boots, the owner markers are restored from the confirmed content store.

The management-MAC hooks are not retired here; they are handled by the separate management ownership handoff.

## Host-service coordination

- `agent.hostConfig` enables the parallel HostService with the fixed persistent journal `/host/sonic-operator-host-journal`.
- `agent.hostGuard` keeps that cooperating guard after host writes are disabled. An agent update cannot remove or rebind an existing guard.
- Enable these only after HostService and its independently declared recovery/profile inputs are installed.

When the HostService recovery configuration exists, live artifact installation, activation, confirmation and rollback acquire its store lock, and pending management recovery takes precedence. The adapter recognizes the coordinated `/host` path and the `/var/lib/sonic-operator/host` baseline, and fails closed for unknown paths or record formats. It does not rewrite management settings, MAC helpers, system profiles or the host-recovery executable.

Lock order in the supervisor:

1. VLAN, breakout and network journal locks
2. Host-store fence
3. Artifact engine lock

Each journal parser validates checksums and pending recovery before artifact mutation. The qualified journal paths are `/host/sonic-operator-vlan-journal`, `/host/sonic-operator-breakout-journal` and `/host/sonic-operator-network-journal`. If the main agent is configured with different paths, adoption is blocked rather than creating a second writer namespace. Whenever `/host/sonic-operator-transaction-journal` (the transaction journal of `FleetHostV2`) exists, an artifact mutation also waits while a SwitchConfig transaction is in flight there, and a journal that cannot be read safely is a refusal.

## Transaction engine options

A natively installed agent runs SwitchConfig generations through its
transaction engine (see [Transactions](usage/agent.md#transactions)) only
when the `SwitchArtifact` asks for it. The options are typed; no flag or
path is free text, and every path is fixed on `/host`, which keeps it across a
SONiC image change (`/var/lib` is in the overlay of the running image).

| Option | Rendered into the agent unit | Requires |
| --- | --- | --- |
| `agent.switchConfigTransactions` | `--switchconfig-transactions=true --transaction-journal-dir=/host/sonic-operator-transaction-journal` | `agent.network`, `agent.hostGuard`, `bootstrap.hostRecovery` with `journalLayout: FleetHostV2`; `readOnly` unset |
| `agent.switchConfigOwnership` | `--switchconfig-ownership-file=/host/sonic-operator-switchconfig-ownership/ownership.json`, and `ExecStartPre=/bin/mkdir -p -m 0700` of its directory | `agent.switchConfigTransactions` |
| `agent.sonicContainerAccess` | `--sonic-container-socket=/var/run/docker.sock` ([container access](usage/agent.md#sonic-container-access); root on the switch) | |
| `agent.writeCeiling` | `--write-ceiling=<groups>` in canonical order | only groups the other options permit; with transactions, `base` and `network` |

With transactions or ownership the unit also gets `RequiresMountsFor=/host`.
With none of the four options set, the unit is byte for byte the unit of
earlier releases, so existing switches do not restart their agent.

**Rollback watchdog and journal.** Transactions need the independent
rollback watchdog of the `FleetHostV2` [fleet
layout](usage/agent.md#the-fleet-layouts): its watchdog passes over
`/host/sonic-operator-transaction-journal`, and the agent refuses each
generation unless the installed recovery configuration names exactly that
journal. The `FleetHostV2` bootstrap also creates the journal directory,
private and owned by root, under its install fence, and refuses an existing
one that is not private. The agent unit does not create or change it: if it
is missing or not private, the agent does not start and the update rolls
back. The ownership directory is created by the unit with `mkdir -p`, which
never changes an existing directory; the agent refuses one that is writable
by group or others.

A switch bootstrapped with `FleetHostV1` keeps that layout and cannot
enable transactions in place; see [Switches bootstrapped with
`FleetHostV1`](usage/agent.md#switches-bootstrapped-with-fleethostv1).
Choose `FleetHostV2` when the switch is first bootstrapped.

`writeCeiling` cannot widen anything. The unit keeps the deprecated
`--read-only`/`--allow-*` flags of the other options, and the agent permits
only the groups both allow. A group the other options do not permit, and
`reboot`, which no deprecated flag permits, are therefore rejected instead
of being dropped without notice. The managed agent's ceiling must include
`artifacts`, or it could not confirm its own update.

The API server rejects an invalid combination, for example
`switchConfigOwnership` without `switchConfigTransactions`, transactions
with `journalLayout: FleetHostV1` or without `bootstrap.hostRecovery`, or a
ceiling wider than the options. The same rules hold for a
`SwitchArtifactRollout` template. The switch's generator and the supervisor
check them again.

**Changing the options.** A change of any of these options changes the
generated `AgentUnit` and therefore the bundle identity. It goes through the
normal `AgentRestart` path: the supervisor stages the new unit together with
the full [agent recovery set](#agent-recovery-set), restarts the agent and
checks that the running process has exactly the declared command line. The
controller confirms over a fresh mTLS connection; without confirmation
within five minutes the supervisor restores the previous unit and binary
and restarts the agent. An agent that does not start with the new options
(for example because the Docker socket does not answer, or a journal
directory is not private) is therefore rolled back.

- The supervisor refuses to replace an installed unit whose
  `--transaction-journal-dir` or `--switchconfig-ownership-file` names
  another path than the fixed one (for example a unit installed by hand with
  `/var/lib/...`): the journal there could hold an unfinished transaction and
  the record the claims of the last generation. The message names both
  paths. Move the agent to the fixed paths by hand first, with no
  transaction in flight.
- Turning `switchConfigTransactions` off keeps the journal directory. While
  a SwitchConfig transaction is in flight there, every artifact operation
  waits (see [Host-service coordination](#host-service-coordination)), so an
  agent is never replaced in the middle of a transaction. A fleet agent
  without transactions accepts the `FleetHostV2` layout. A manager running
  with `--switchconfig-recovery-on-switch` then refuses to deliver to that
  switch (`NotTransactional`).
- Turning `switchConfigOwnership` off leaves the record in place; the agent
  then never deletes. Turning it on again resumes from the record.
- An agent built before these options rejects a bundle that carries them
  (unknown field), so a rollout to an old agent fails closed.
