# Pausing a switch

`spec.paused: true` on a `Switch` stops the manager from starting any new
write to that switch. Use it for a maintenance window, while you investigate
a switch by hand, or to keep one switch out of a change that goes to the rest
of the fabric.

```sh
kubectl patch switch leaf-1 --type merge \
  -p '{"spec":{"paused":true,"pauseReason":"CHG-1234: optics replacement"}}'

# resume
kubectl patch switch leaf-1 --type merge -p '{"spec":{"paused":false}}'
```

`spec.pauseReason` is optional free text (up to 256 characters). It is shown
in every message that reports the pause.

## What you see

- `kubectl get switches` has a `Paused` column.
- The `Switch` has the condition `Paused=True`, reason `SwitchPaused`, whose
  message names `spec.paused`, the reason and the command to resume. After
  the resume it turns `Paused=False`, reason `NotPaused`.
- `kubectl sonic status <switch>` shows the state as `<state>,Paused` and a
  `Paused: yes (<reason>)` line.
- Every write the manager holds reports reason `SwitchPaused`:
  - `SwitchConfig` conditions and the `Applied` condition of each delivered
    object (`Unknown`, "Generation N is not sent: ...");
  - the `Compiled` condition of the `Switch` when the compiler holds a change
    ("The compiled change is held, the SwitchConfig keeps generation N: ...");
  - the `Ready` (and, where they exist, `Synced` or
    `AdminPersistenceReady`) condition of per-kind objects: network
    resources, `SwitchVLAN`, authoritative VLANs, `SwitchPortBreakout`,
    `SwitchInterface` admin status, host resources and `SwitchArtifact`
    candidates.

Held objects are retried every 30 seconds, so the resume takes effect within
that time.

## What is held

The manager starts no call that can change the switch. Every agent
connection of the manager carries a gate that refuses such a call with
`FailedPrecondition` and the pause message; on top of that, each controller
checks the pause (read without the cache) right before it writes, so that it
can report the hold instead of an error. Held are:

- **SwitchConfig.** The compiler writes no new `SwitchConfig` generation and
  no first `SwitchConfig` for a paused switch. A generation written before
  the pause and not yet sent is not sent.
- **Per-kind writes**: network resources (including the FRR mode
  migration), `SwitchVLAN`, VLAN authority (reconcile and release),
  `SwitchPortBreakout`, `SwitchInterface` admin status, host resources.
- **Recoveries**: the recovery of a recorded per-kind operation is a write,
  so it waits as well (see [Deletions](#deletions)).
- **Artifacts**: no new candidate is staged and no bootstrap runs. Observing
  and confirming a candidate the switch already runs continue.

Reads keep working: the `Switch` status, port and interface lists and the
observations of per-kind objects are refreshed as usual. Objects delivered
through the `SwitchConfig` are not checked for drift while the switch is
paused: that check is part of a delivery round, which can repair what it
finds. Their conditions keep their last state until the resume.

## Changes already in flight

A pause never strands a change on the switch. The line is:

- A call that can only **confirm** what the switch already applied still
  goes out: a `SwitchConfig` confirmation (`confirm_only`), a host
  transaction confirmation and an artifact candidate confirmation. A
  confirm-only call never starts a transaction; the agent answers
  `NOT_IN_FLIGHT` and changes nothing if nothing matches.
- A `SwitchConfig` generation the switch applied before the pause and awaits
  confirmation for is confirmed: the manager sends exactly the delivery it
  sent before, marked confirm-only. A delivery round that had already started
  sending when the pause was set finishes its confirmations as well.
- If the manager no longer knows that delivery (for example after a manager
  restart), it sends nothing. The switch's watchdog rolls the generation back
  at its deadline, as it does for any unconfirmed generation, and the
  `SwitchConfig` reports that as usual. After the resume the generation is
  sent again as a new transaction.
- An agent that does not support confirm-only confirmations gets no
  confirmation while the switch is paused, because a resend could start a new
  transaction. Its watchdog rolls back the unconfirmed generation.

## Deletions

Deleting an object does not drop configuration from a paused switch:

- A per-kind object with a recorded operation keeps its recovery finalizer.
  Its `Ready` condition says, with reason `SwitchPaused`, that the recovery
  waits for the resume. After the resume the operation is recovered and the
  finalizer removed.
- For an object delivered through the `SwitchConfig`, the generation that
  drops it is a new generation and is held by the compiler like any change.
  The `Switch`'s `Compiled` condition reports the hold. After the resume the
  generation is written and sent once.

## Resume

Set `spec.paused` to `false`. The compiler then writes the newest compiled
revision as one new generation (intermediate changes made while paused are
not sent one by one), the delivery sends it once, and the per-kind
controllers make their held writes on their next retry. A generation written
before the pause and superseded by a change made while paused is never sent.

## Staged rollout

A paused switch is not skipped by a [staged rollout](/usage/staged-rollout).
The rollout releases it with its batch like any other switch; the compiler
keeps the released revision pending (`status.pendingSwitchConfig`) and
writes nothing. The batch therefore does not converge, its step message says
which members are paused, and at `progressDeadlineSeconds` the rollout
pauses with reason `ProgressDeadlineExceeded`, lists the switch in
`status.rollout.stalled` and names it as paused by `spec.paused`. This is
deliberate: skipping it would let the next batches, its MLAG peer or the
other spines change while it keeps the old configuration.

To continue, either resume the switch (it then writes and sends its released
revision and the batch converges), or resume the rollout
(`spec.rollout.resume`) to go on without it. A switch you resume later gets
its revision in order when it is released again.

## Limits

- **Switchlet switches.** For a switch with `spec.configDelivery:
  Switchlet` the compiler writes no new generation, but the switchlet
  applies whatever its `SwitchConfig` already carries: a generation written
  before the pause is still applied by the switch.
- **SwitchCommand.** Operator commands (`kubectl sonic`, `SwitchCommand`,
  including `Reboot`) are executed by the agent and are not held by the
  pause. Do not issue commands to a paused switch that you do not mean to
  run.
- **Direct changes on the switch** (CLI, `config` commands, a local agent
  tool) are not affected.
- The pause is enforced by the manager. It is not a lock on the switch: a
  second manager that does not know the field, or one from an older release,
  writes as before.
