# Staged rollout of SwitchConfig revisions

A compiler bug or a wrong fabric-wide change would otherwise reach every switch at once. Commit-confirm only protects the management path, so a change that breaks tenant traffic while management stays up is not rolled back by the switch. A staged rollout releases a new `SwitchConfig` revision to the switches of a fabric in batches and stops when a switch fails.

The rollout is off by default. It needs the manager flags `--enable-switchconfig-compiler` and `--switchconfig-staged-rollout`. A batch completes only when its switches report their `SwitchConfig` status, so in practice it also needs `--deliver-switchconfig` (or a switchlet that writes the status itself).

## What is staged

- Only changes are staged. The first `SwitchConfig` of a switch is written at once: there is no previous revision to keep.
- While a switch waits for its batch, the compiler keeps its current `SwitchConfig` and per-switch Secret and sends nothing to the switch, including retries of the current generation: the delivery stages the current source objects, which already carry the held change. See [Changes during a rollout](#changes-during-a-rollout) for what this means for a switch whose released revision has not applied yet.
- With `--deliver-switchconfig`, a written generation that was never sent to the switch is staged like a change: the compiler sends it only while the switch's batch lists it, or while the rollout lists the switch as stalled after a resume. While the rollout is aborted it sends no such generation at all.
- A switch with `spec.configDelivery: Switchlet` (on a manager with `--enable-switchlet-delivery`) watches its own `SwitchConfig`: writing a generation delivers it, whether or not the manager runs with `--deliver-switchconfig`, and the switchlet reports `attemptedGeneration` only when it confirms or reports a result. For such a switch a written generation always counts as sent: the compiler never holds it back as unsent, an abort cannot stop it (the switch is listed as stalled until it applies it, also while a newer revision is held for it), and a released revision that a newer one supersedes before the switch applied it is waited for, up to the progress deadline, as without `--deliver-switchconfig` (the switchlet still applies it). See [Changes during a rollout](#changes-during-a-rollout) for a switch whose delivery changes during a rollout.
- Kinds that are still written by their per-kind reconcilers (Port, VLAN, PortBreakout, Management, System, MLAG, EVPN, EVPNPeer, FRRMigration) are **not** staged: their reconcilers write a change at once, as before. Only what reaches the switch through the `SwitchConfig` is staged.
- With no rollout configured, or for a switch outside a staged fabric, the compiler behaves exactly as without the flag.

## Configure a fabric

A switch joins a fabric with the label `sonic.k8c.io/fabric=<fabric name>`. A label has one value, so a switch is in at most one fabric.

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: Fabric
metadata:
  name: dc1
spec:
  rollout:
    batchSize: 2
    stages:
    - name: canary
      selector:
        matchLabels:
          rollout.example.com/canary: "true"
    - name: leaves
      selector:
        matchLabels:
          role: leaf
    spineSelector:
      matchLabels:
        role: spine
    pauseOnFailure: true
    progressDeadlineSeconds: 600
    settleSeconds: 10
```

- `batchSize` (default 1) is the largest number of switches released together.
- `stages` orders the rollout. Every switch of a stage is updated before any switch of a later stage; switches no stage selects come last. Within a stage, switches are released in name order. See [How a rollout proceeds](#how-a-rollout-proceeds) for how this holds while the compiler is still working through a change.
- `spineSelector` selects the spines. The spines, and the two members of each MLAG pair (from `SwitchMLAG` objects), are released one at a time; see [MLAG pairs and spines](#mlag-pairs-and-spines). Both members of a pair must be in the same fabric for this check.
- `pauseOnFailure` (default true) pauses the rollout when a switch rolls back a revision it was sent. Without it the failure is recorded and the rollout continues.
- `progressDeadlineSeconds` (default 600) is how long a batch may take to converge.
- `settleSeconds` (default 10, 0 to 3600) is how long the rollout waits, before it releases a batch, after the newest pending revision of the fabric appeared.

The `Pending` column of `kubectl get switches` and the `Fabric` column of `kubectl get switches -o wide` are part of the `Switch` CRD, so they appear whether or not the manager runs with `--switchconfig-staged-rollout`; without the flag they stay empty (the `Fabric` column shows the label if it is set).

## How a rollout proceeds

1. The compiler compiles a changed revision for a switch. Instead of writing it, it sets `Switch.status.pendingSwitchConfig` (revision, fabric, since) and the `Compiled` condition of the `Switch` to `True` with reason `RolloutPending`. The source objects' `Compiled` message names the held revision. `kubectl get switches` shows the held revision in the `Pending` column.
2. The rollout controller picks the next batch from the pending switches of the earliest stage that has any, and lists it in `Fabric.status.rollout.batch` (switch and revision). Only then does the compiler write that revision. Before it picks a batch it checks two things:
   - **Every switch of that stage and of earlier stages is compiled against its current inputs.** A fabric-wide change is compiled switch by switch, so without this check the first leaf compiled could be released before the change reached the canary. With every result, written or held, the compiler records `Switch.status.switchConfigInputs`, a digest of what it compiled: the identity, generation and deletion state of the switch's device objects, the annotations it reads, the published evidence of an `FRRMigration`, and the schema version. The rollout computes the same digest from the current objects. A switch whose recorded digest differs has a change the compiler has not reached yet, so the rollout waits: phase `Progressing`, reason `WaitingForCompile`, and the message names the switches, with the `Compiled` reason of those the compiler refuses to write (for example `SwitchConfigTooLarge`). This is a deterministic check, not a timer. A switch the compiler cannot compile holds back its own stage and every later stage until it is fixed, or removed from the fabric (label) or from the stage; the rollout never skips it silently.
   - **No new revision was held for `settleSeconds`.** The objects of one change reach the API server one by one, for example with `kubectl apply -f dir/`. An object of the canary that does not exist yet cannot be seen by any check, so the rollout waits until the newest `pendingSwitchConfig.since` of the fabric is `settleSeconds` old (phase `Progressing`, reason `Settling`). Only the first batch after a change waits; objects applied more than `settleSeconds` apart are two changes to the rollout.

   A switch released ahead of its stage (the repair of an MLAG peer or spine, see [MLAG pairs and spines](#mlag-pairs-and-spines)) passes the same two checks: its held revision may have been compiled before its inputs changed again, for example before the change it rolled back was reverted. Until the compiler has compiled it against its current inputs the rollout waits (`WaitingForCompile`, naming it) and releases nothing else of the batch either; it does not skip it and release another member of its group instead.

   If every candidate of the stage waits for an MLAG peer or another spine (see [MLAG pairs and spines](#mlag-pairs-and-spines)), the phase is `Paused` with reason `Blocked`, and the message names each switch and the peer or spine it waits for. When that peer's or spine's own release is blocked as well, the message says so and refers to its entry.
3. A batch is complete when every switch in it reports `appliedGeneration == generation` and `Configured`, `Running` and `Persisted` are `True` for that generation. The next batch is released then.
4. When nothing is pending, every switch is compiled against its current inputs and every released switch has applied its revision, the phase is `Complete`. When nothing is pending but a switch listed in `status.rollout.stalled` or `status.rollout.failed` has not applied the revision it was released with, the phase is `Degraded` with reason `Unconverged`, and the message names those switches. When nothing is pending but the compiler has not reached a switch yet, the phase is `Progressing` with reason `WaitingForCompile`.

### MLAG pairs and spines

A member of a group, an MLAG pair or the spines of the fabric, is *unsettled* while it has not applied the revision written for it: it is in the current batch, listed as stalled, has not applied its revision, or rolled it back. The rollout releases a member of a group only as follows:

1. No two members of a group are released in the same batch.
2. If no member of the group is unsettled, a member is released in its stage and name order.
3. If a member is unsettled and no newer revision is pending for it, no other member of the group is released: it may still apply what it was sent, or it waits for a fix. The phase is `Paused` with reason `Blocked`. This clears when that member applies its revision (for example when an unreachable switch comes back), when a newer revision is compiled for it (change or revert its configuration; the rule below then releases it), or when it leaves the fabric or the `SwitchMLAG` is removed. Resume does not lift it.
4. If every unsettled member of the group has a newer revision pending, only the first of them in name order is released, alone in its group, and the next one only after it has converged. The repair comes first, whatever its stage: when a switch of the current stage waits for an unsettled peer or spine of a later stage, that peer or spine is released ahead of its stage, and before the other switches of the batch. A switch of a later stage that holds back no switch of the current stage waits for its stage.

So no two members of a pair, and no two spines, change at the same time; a member that rolled back or stalled is repaired first, one at a time; and a group is never held back by a state that a fix for the switch named in the message does not clear.

`kubectl get fabrics` shows the phase, the reason, the batch number and the number of pending switches; `-o wide` adds the message.

## Failures, unreachable switches and operator actions

- **A switch rolls back** (`failedGeneration == generation`) a revision written for it, whether it is in the current batch, listed as stalled, or was written by a compile that raced a withdrawn release: with `pauseOnFailure`, the rollout pauses with reason `Failed`, and no later batch is released; those switches keep their previous `SwitchConfig`. The switch is listed in `status.rollout.failed` until its revision changes or it leaves the fabric. That list is also the record of failures already reported: once you resume past a failure it does not pause the rollout again; a new failure (another switch, or the same switch with a newer revision) does. A switch that leaves the fabric (label removed, or `Switch` deleted) is dropped from the list, so the list holds no departed switches; if it rejoins still carrying the revision it rolled back, it is a member with a failure the rollout has not reported, and the rollout pauses again. A switch's first `SwitchConfig` is not staged and its failure does not pause the rollout.
- **A switch is unreachable** or otherwise does not converge: the batch does not wait forever. When `progressDeadlineSeconds` has passed, the rollout pauses with reason `ProgressDeadlineExceeded` and lists the switches in `status.rollout.stalled` and in the message. A stalled switch keeps the revision it was released with and applies it when it comes back. Its MLAG peer, and the other spines if it is a spine, are not released until it has converged, a newer revision is pending for it (it is then released first), or it left the fabric.
- **Resume**: set `spec.rollout.resume` to a new value, for example a timestamp. The rollout then continues without waiting for failed or stalled switches, and ends an abort. Stalled switches stay listed in `status.rollout.stalled` until they apply their revision, roll it back (they are then listed in `status.rollout.failed`), are released again with a newer revision or leave the fabric; while any is listed, the phase is not `Complete`. A resume does not lift the [MLAG and spine rule](#mlag-pairs-and-spines).
- **Abort**: set `spec.rollout.abort` to a new value. Until the next new `spec.rollout.resume` value, no revision is released, whether it was pending at the abort, compiled later from the same change, or from a newer one, and the compiler sends no written generation that was never sent, not even to a switch listed as stalled. `status.rollout.aborted` is set and the phase is `Aborted`, also when nothing was pending. Released switches whose new revision was already written keep it and are listed in `status.rollout.stalled` until they apply it; to undo it, revert the change and resume, and the revert rolls out like any other change.
- **Pause**: `spec.rollout.paused: true` stops releasing further batches. A batch already released still converges.
- **Large fabrics**: `status.rollout.stalled` lists at most 500 switches; `status.rollout.stalledNotListed` counts the others that have not converged, and the message says how many. The switches of a batch that passes its deadline are always listed, dropping the oldest entries if needed. `status.rollout.failed` lists at most 500 failures; `status.rollout.failedNotListed` counts the others, the message says how many, and `status.rollout.failedNotListedDigest` is a digest of the counted set (switch and revision of each), a fixed-size value however many failures there are. Each step compares the failures that are neither listed nor were listed before with that digest:
  - When they are the same set, none of them is new. A counted failure that moves into the list when room frees up (a listed one is repaired or leaves) is not reported again, however many failures are counted. A counted failure whose newer revision is released is listed with its batch (moving another, already reported failure out of the list if needed), so its repair does not change the counted set either.
  - When they differ, either a new failure did not fit into the list, or a counted failure ended other than by a release: its switch left the fabric or its `SwitchConfig` was deleted. The digest cannot tell which, so the rollout reports every one of them (with `pauseOnFailure` it pauses, naming those that fit into the list and counting the rest, and says why); a resume continues past them. A new failure therefore always pauses the rollout, also when a counted failure was repaired in the same step and the count did not change. Should a counted failure leave the fabric while others are counted, the rollout pauses once more although nothing new failed.
  - A failure that leaves the fabric and rejoins on the revision it rolled back is a new failure, listed or counted (see above).

## Changes during a rollout

- **A newer change supersedes the rollout**: a switch that has not been released never receives the intermediate revision; it gets the newest one when its batch comes. A released switch whose revision changes before the compiler wrote it leaves the batch. A switch that was already updated becomes pending again. Batches are always picked from the front of the order, so the newest change starts again with the first stage and the first switches.
- **A newer change arrives before a released switch applied its revision**: the compiler holds the newer revision and, while it does, sends nothing to the switch, so the released revision is not sent again either. A held revision is never sent before its batch, and the released one cannot be sent again: the delivery builds each generation from the live source objects, which already carry the newer change. With `--deliver-switchconfig` the rollout therefore does not wait for the progress deadline:
  - if the released revision was never sent (`attemptedGeneration` below `generation`, checked without the cache), nothing of it reached the switch. The switch leaves the batch like one whose revision changed before it was written, and gets the newest revision in order. Should the change be reverted to exactly the written revision, the compiler holds that revision too until it is released again. A compile that read the batch just before the switch left it may still send that revision once (the read and the send are not one transaction); the switch then no longer waits for a newer revision, and the rollout lists it in `status.rollout.stalled` until it converges, holds back its MLAG peer and the other spines meanwhile, and pauses if it rolls back.
  - if it was sent but has not applied, the switch may have part of it. The rollout pauses at once with reason `Superseded` and lists the switch in `status.rollout.stalled`. Resume continues without waiting for it; it gets the newest revision in its batch.

  Without `--deliver-switchconfig`, and for a switchlet switch, the batch waits for the switch to report the released revision, up to the progress deadline.
- **A switch's delivery changes** (`spec.configDelivery`, on a manager with `--enable-switchlet-delivery`) while a rollout is in progress:
  - **Push to Switchlet.** With `--deliver-switchconfig`, a push switch whose released revision was written but never sent leaves its batch when a newer revision supersedes it, and the compiler holds both. Its `SwitchConfig` still carries that generation, and a switchlet applies whatever its `SwitchConfig` carries: the compiler cannot withhold it (the generation that the switch applied before is not stored anywhere, and any rewrite would be a new generation the switchlet applies). The rollout therefore tracks the switch as in flight: a switchlet switch whose written generation has not converged, while a newer revision is held for it and the rollout tracks it nowhere else, is added to the current batch (a new batch if none is released) with that generation. It counts toward `batchSize` (no further batch is released until it converged), holds back its MLAG peer and the other spines, and is subject to the progress deadline. If another member of its MLAG pair or another spine has not converged at that moment, the rollout pauses with reason `DeliveryChanged` and names both: they may now change at the same time. Check them, then resume; the switch stays tracked in its batch. While the rollout is aborted, or when the batch already lists 500 switches (the most `status.rollout.batch` holds), the switch is listed in `status.rollout.stalled` instead, which holds back its MLAG peer and the other spines as well. To avoid this, change a switch's delivery only while nothing is held for it (`kubectl get switches` shows nothing in `Pending`).
  - **Switchlet to Push.** A switchlet reports `attemptedGeneration` only once it confirmed a generation, so a released generation that the manager's push delivery never sent may still be applied by the switchlet. Each release in `status.rollout.batch` records `switchlet`: set when the Switch's `spec.configDelivery` was `Switchlet` at the release or at any rollout step since. A released revision that a newer one supersedes leaves the batch as never sent only if `switchlet` is not set, `spec.configDelivery` is `Push` now and the manager delivers by push; otherwise the batch waits for it, up to the progress deadline, as for a switchlet switch. The field is read without the manager flag `--enable-switchlet-delivery`: the flag changes what the manager does, not what runs on the switch, so restarting the manager with the flag toggled does not let such a release leave its batch. Other edits of the Switch's spec (for example `spec.management.host`) do not matter. Limit: a change to `Switchlet` and back to `Push` between two rollout steps (the rollout runs on every `Switch` change, so this needs two edits within one step) is not seen. The spec does not change what runs on the switch, so this matters only for a switch whose agent runs with `--switchlet` while its `spec.configDelivery` says `Push`, which the manager reports as `SwitchletRefusesPush`.
- **Switches join or leave**: a switch that leaves the fabric (label removed, or `Switch` deleted) leaves its batch and no longer holds back its stage, and its changes are written at once from then on. A switch that joins gets its first `SwitchConfig` at once and its later changes through the rollout; until the compiler has compiled it once as a member, it holds back its stage and later stages (`WaitingForCompile`).
- **Manager restart**: the rollout keeps no state in memory. Releases, the batch, its start time, failures, stalled switches, the abort and the last resume and abort values are in `Fabric.status.rollout`, and held and written revisions and the compiled inputs are in `Switch.status`. A restarted manager continues from there. The compiler writes the `SwitchConfig` before it records the revision on the `Switch`.
- **A release withdrawn while the compiler acts on it**: the compiler reads the `Fabric` and the current `SwitchConfig` without the cache right before it writes a held revision (or first sends a written one), and acts only on a release listed then. Kubernetes cannot make that read and the following write one transaction, so a release withdrawn in between, by an abort or because the switch left its batch, is still written and delivered once. The switch then keeps that revision like one written just before the abort: the rollout lists it in `status.rollout.stalled` until it applies the revision, holds back its MLAG peer and the other spines meanwhile, and pauses if it rolls back. No further batch is released because of it.

## Limits

- The compiled-inputs check covers the device objects and the schema version, not the content of referenced `Secret`s: the compiler polls those every 30 seconds, and a change that only rotates a `Secret` value is not held back by an earlier stage that has not been polled yet.
- The settle period cannot tell one change applied slowly from two changes. Objects of one change applied more than `settleSeconds` apart may update a later stage before an earlier one; apply a change in one go, or raise `settleSeconds`.
- MLAG peers and spines outside the fabric are not checked.
- Each rollout step lists the switches' device objects from the manager's cache to compute their digests.

## Upgrading

- A `Fabric` status written by a manager whose `status.rollout.failed` held more than 500 entries is cut down by the first rollout step of the new manager; the failures cut were reported before, so they are counted without pausing the rollout.
- On an API server without CRD validation ratcheting (it is on by default from Kubernetes 1.30), such a stored `Fabric` may refuse writes to its spec (for example `spec.rollout.resume`) until the manager's first status write has cut the list down.

## Turning staged rollout off

Without `--switchconfig-staged-rollout` the compiler writes every revision at once, as without a `Fabric`. When it compiles a switch that still has rollout status from a manager that ran with the flag, it marks the rollout of the switch's `Fabric` as `Inactive` (reason `StagedRolloutDisabled`; only the batch number and the last resume and abort values are kept, so a manager started with the flag again does not act on them twice) and then clears `pendingSwitchConfig`, `switchConfigRevision` and `switchConfigInputs` on the `Switch`. Objects without rollout status are not read or written. A `Fabric` none of whose switches has rollout status keeps its last rollout status.
