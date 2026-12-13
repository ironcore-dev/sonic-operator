# Operator commands and kubectl sonic

Operator commands go through the Kubernetes API, so RBAC and the API audit
log apply to them. There is no other command path to a switch: the
`kubectl sonic` plugin writes the switch's `SwitchCommand` object, the
switch's switchlet runs the request and writes the result to its status.

This needs a switch in switchlet mode (see [Switchlet mode](switchlet.md))
whose agent runs with `--switchlet-commands`, which is off by default.

## SwitchCommand

There is one `SwitchCommand` per switch, named after the switch, in
`sonic-switches`. It holds at most one pending request:

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchCommand
metadata:
  name: leaf1
  namespace: sonic-switches
  labels:
    sonic.k8c.io/switch: leaf1
  ownerReferences:
  - apiVersion: sonic.k8c.io/v1alpha1
    kind: Switch
    name: leaf1
    uid: <uid of the Switch>
    controller: true
spec:
  request:
    id: 20261212t150405-1a2b3c4d
    command: ShowInterface
    interface: Ethernet0
    timeoutSeconds: 30
    issuedAt: "2026-12-12T15:04:05Z"
    notAfter: "2026-12-12T15:09:05Z"
status:
  requestID: 20261212t150405-1a2b3c4d
  command: ShowInterface
  phase: Succeeded
  reason: Completed
  executedBy: switch:leaf1:3f2a9c0d1e2b:1
  bootID: 6f1c3c1e-58d4-4b6a-9a51-0f0e5d3c2b1a
  output: |
    {...}
```

- `spec.request.id` identifies the request. The switch runs each id at most
  once.
- For a `Reboot`, the switch itself guarantees that, independent of
  `status` and of the object: before it runs a `Reboot` it writes the id
  (with `issuedAt`, `notAfter`, the object's UID and the boot ID) to a
  record on the switch (agent flag `--switchlet-command-record-dir`, a
  `0700` directory owned by the agent's user; the file is `0600`, owned by
  that user, replaced atomically and fsynced), which survives restarts of
  the switchlet and reboots. The directory is created with its missing
  parents (each `0700`); no component of its path may be a symbolic link,
  and every existing parent must be a directory owned by root or the
  agent's user that not everyone can write to (unless it has the sticky
  bit). The directory must be on host storage that survives both a reboot
  and a replacement of the agent: when the agent runs in a container, mount
  it from the host (for example `-v
  /var/lib/sonic-operator:/var/lib/sonic-operator`), or an upgrade of the
  agent loses the record, and a `Reboot` id could run again within its
  validity. The agent logs the record's path at startup, and whether a
  `Reboot` can run with it. An id in the
  record is refused (`Refused`, reason `AlreadyRun`), also when another
  request ran in between, when the `SwitchCommand` was deleted and created
  again, or when `status` was reset. An entry is kept until an hour after
  its `notAfter` on the switch's clock; by then the request is refused as
  `Expired` anyway. The record holds at most 256 entries. If it cannot be
  read or written, or is full, no `Reboot` runs (`Refused`, reason
  `RecordUnavailable`); this is checked, by writing the record, before
  `status` says `Running`. Read commands still run. A `Reboot` found
  `Running` after a restart is judged by the record alone, never by
  `status` (see below).
- A request is immutable. kube-apiserver refuses a new request while the
  previous one has not finished (`status.requestID` equals its id and
  `status.phase` is `Succeeded`, `Failed` or `Refused`), and a new request
  whose id equals `status.requestID`: the switch already reported that id
  and would never run it. Removing `spec.request` allows a new request
  with a new id at once, but a request the switch already started runs to
  its end; `kubectl sonic cancel` therefore removes only a request the
  switch has not started or has finished, and `kubectl sonic cancel
  --abandon` a started one only once it is overdue (see
  [A request that is never reported](#a-request-that-is-never-reported)).
- The switchlet runs one request at a time. It sets `status.phase: Running`,
  with the kernel's boot ID (`/proc/sys/kernel/random/boot_id`) in
  `status.bootID`, before it runs anything, and runs nothing if that write
  fails. A request it finds `Running` after a restart is not run again. It
  is reported `Failed`, reason `Interrupted`, except a `Reboot` after which
  the switch runs in another boot: if the current boot ID differs from the
  boot ID in the switch's record entry of that request, the reboot is
  reported `Succeeded`, reason `Rebooted`, with both boot IDs in
  `status.message`. `status.bootID` is never taken as evidence: others may
  be able to write it. The record entry is written before every reboot, so
  a `Reboot` whose id the record does not hold never ran (the switchlet
  stopped between the `Running` write and the record, or someone else
  wrote `status`): it is reported `Failed`/`Interrupted` with a message
  that says so, and its id is recorded then, so it never runs later
  either. Without evidence (the same boot, no boot ID in the record, a boot
  ID that cannot be read, or a record that cannot be read) a `Reboot` stays
  `Failed`/`Interrupted`. The boot ID does not move with steps of the wall
  clock, unlike a boot time. The switchlet cannot tell a boot the request
  caused from another restart after it. A `Running` request of a
  `SwitchCommand` of another `Switch` object of the same name is left as it
  is.
- For read commands, at most once relies on the integrity of `status`.
  Whoever may write `switchcommands/status` (the switch itself, and any
  cluster user granted it, such as an approver ServiceAccount with broad
  status rights) can reset `status.requestID` and so make the switch run a
  still pending read again; a `Reboot` is protected by the switch's record.
  Grant that write to nobody but the switch.
- One switchlet serves a switch. A second switchlet process for the same
  switch (for example a second agent started by hand) would find the first
  one's `Running` request and report it `Interrupted` while it still runs;
  run one agent in switchlet mode per switch.
- The switch runs requests only from a `SwitchCommand` whose controller
  owner reference is its own `Switch` object: the tag in the switch's
  identity is derived from that object's UID. A `SwitchCommand` left behind
  by a deleted `Switch` of the same name is refused with reason
  `NotForThisSwitch`. `kubectl sonic` creates the object with that
  reference on first use. The CSR approver, which writes the switch's other
  objects, does not create it: whoever can create a `SwitchCommand` can run
  commands.
- `status.output` keeps the first 64 KiB of output (agent flag
  `--switchlet-command-output-bytes`, at most 256 KiB);
  `status.outputBytes` is the full size and `status.outputTruncated` says
  whether it was cut.
- `spec.request.timeoutSeconds` (1 to 300, default 30) bounds the run.
  A command that does not finish in time is `Failed`, reason `Timeout`.
- A result kube-apiserver cannot store (the encoded object above 1 MiB, for
  example output that JSON escapes heavily, or a write refused as invalid
  or forbidden, or refused six times) is written without its output, with
  `status.message` saying so, so that it does not hold up later requests.
  If even that cannot be written the result is given up; the request is
  never run again. The result of a started request is written only over a
  `status` of that request: if `status` describes another request by then,
  the result is dropped.

### Validity

A request carries `spec.request.issuedAt` and `spec.request.notAfter`, the
window in which the switch may start it. The switch refuses a request it
comes to after `notAfter` (`Refused`, reason `Expired`), for example
because its switchlet was down or not running with `--switchlet-commands`
when the request was issued, and never runs it later. kube-apiserver keeps
`notAfter` after `issuedAt` and at most 1h after it, and requires both on a
`Reboot`. A `Reboot` without them (one stored before these fields existed)
is refused as `Expired` too. A request of another command without them is
valid until it is removed.

`issuedAt` is the issuer's clock, `notAfter` is checked against the
switch's clock. The switch refuses a request whose `issuedAt` lies more
than 2 minutes after its own clock (`Refused`, reason `NotYetValid`), so a
request starts at most 1h plus 2 minutes after the switch's clock read its
`issuedAt`. Keep the switch's and the operators' clocks within a minute or
so (NTP): a switch clock behind the issuer's by d starts requests up to d
after `notAfter`, one ahead by more than the validity refuses every request
as `Expired`.

Before a `Reboot` the switch also reads kube-apiserver's clock, from the
HTTP `Date` header of a read of its `SwitchCommand` over its own
connection (its client certificate, the pinned kube-apiserver CA), and
refuses the request (`Refused`, reason `ClockMismatch`) when its clock and
kube-apiserver's differ by more than 2 minutes (plus half the round trip
and the header's one-second resolution), and as `Expired` or `NotYetValid` when
the request is outside its window on kube-apiserver's clock. A switch
whose clock is behind therefore does not start a `Reboot` that has really
expired. A request whose `Date` header cannot be read is retried; one
without a usable header is refused. Reads are checked against the switch's
clock only. What remains: the check is as good as kube-apiserver's clock
and its `Date` header (a second's resolution plus half the round trip), and the
switch's clock may still be up to 2 minutes off for what it writes to
`status` and for when its record drops an entry. Neither time is set by kube-apiserver: a user who may write
`SwitchCommand` and sets `issuedAt` in the future while no switchlet serves
the switch can still schedule a request for when the switch's clock
reaches that time (minus 2 minutes), within the 1h window. That user may
run the command at that time anyway.

`kubectl sonic` sets `issuedAt` to now and `notAfter` to `--valid-for`
later (default 5m, at most 1h). When it gives up waiting (`--wait`) or is
interrupted (Ctrl-C), it removes its request if the switch has not started
it yet, and says whether it did; this is best effort (the removal may fail,
or the switch may start the request in between, and then it runs to its
end). `--no-wait` prints until when the switch may start the request.

A request refused as `Expired`, `NotYetValid` or `ClockMismatch` never runs
later; once the clocks are fixed, issue it again (`kubectl sonic` gives it a
new id).

### A request that is never reported

A request the switch started stays `Running` until the switch reports it,
and while it is `Running` kube-apiserver refuses a new request. It may never
be reported: the switch does not come back after a `Reboot`, the switch
gave up writing the result (see above), the `Switch` is gone, or the switch
no longer serves this `SwitchCommand`.

- A request is due to be reported its timeout plus 15 minutes after
  `status.startTime`. A switchlet that is running and gave up the result of
  a request finishes it then itself, `Failed`, reason `Interrupted`, with a
  message saying that its outcome is not known to the cluster; it checks
  at every resync of its watch (10 minutes), and writes only over a
  `status` that still shows that request unfinished. It is never run
  again.
- `kubectl sonic cancel SWITCH` refuses a started request (exit 2): removing
  it would not stop it. The error says until when the switch should report
  it. `kubectl sonic run`, `show`, `diff` and `reboot` refuse a new request
  while one is pending, and say what can be done: remove one the switch has
  not started with `cancel`, wait for a started one, or abandon it once it
  is overdue.
- `kubectl sonic cancel SWITCH --abandon` removes a started request once it
  is overdue (or has no `status.startTime`), and refuses before that. It
  does **not** stop the request: it may still be running, or may have run
  (a `Reboot` may have rebooted the switch), and the plugin prints a
  warning that says so. It writes, in the same update (with the
  `resourceVersion` it read), the annotation
  `sonic.k8c.io/abandoned-request` (`<id> <command> <phase> since <start>,
  abandoned at <time>`), which `kubectl sonic status` shows; the API audit
  log records who did it. `switchcommand-editor-role` permits it; `status`
  is not touched. The switch ignores the annotation.
- At most once still holds after an abandon: the switch's record refuses a
  `Reboot` id it started, kube-apiserver refuses a new request whose id
  `status.requestID` holds, and `kubectl sonic` gives every new command a
  new id. If the abandoned request is still running, the switch runs the
  next request after it, one at a time, and the abandoned request's result,
  if it is written, names its own id.
- Deleting the `SwitchCommand` also clears it; `kubectl sonic` creates it
  again on the next command. Prefer `--abandon`: it keeps `status` and
  records what was done.

### Commands

The allowlist is fixed (`internal/switchcommand`). There is no shell and no
free-form command line. The only values a user supplies are an interface
name and a VRF name; both are checked against strict patterns by
kube-apiserver and again on the switch before they are used.

| Command | What runs on the switch | Arguments |
| --- | --- | --- |
| `ShowVersion` | the agent's device read | |
| `ShowInterfaces` | the agent's interface list | |
| `ShowInterface` | the agent's interface read and its LLDP neighbor | `interface`, e.g. `Ethernet0`, `PortChannel1`, `Vlan100`, `Ethernet0.10` |
| `ShowPorts` | the agent's port list | |
| `ShowBGPSummary` | `/usr/bin/docker exec bgp vtysh -c "show bgp vrf all summary json"` | |
| `ShowIPRoute` | `/usr/bin/docker exec bgp vtysh -c "show ip route [vrf <vrf>] json"` | `vrf`: `default`, `mgmt` or `Vrf…` |
| `Diff` | the SwitchConfig, translated by the switchlet, read back entry by entry | |
| `Reboot` | a cold reboot through SONiC's host service (D-Bus `org.SONiC.HostService.reboot`) | |

The exec commands run their argv directly with an empty environment. They
need the `docker` CLI and the `bgp` container on the switch; in the
distroless agent image they fail with `CommandFailed`.

Every command except `Reboot` only reads and runs under every write
ceiling, `observe-only` included. `Reboot` runs only if the switch's
`--write-ceiling` includes the group `reboot`. No deprecated `--allow-*`
flag and no other group implies it, and a ceiling of only `reboot` stays
observe-only for every configuration write. Outside the ceiling the request
is `Refused`, reason `OutsideWriteCeiling`.

A `Reboot` is also `Refused`, reason `TransactionInFlight`, while a
SwitchConfig transaction is in flight: while the switchlet applies a
generation, during its commit-confirm window, while the transaction journal
holds an unfinished transaction (rolling back included), or when the
journal cannot be read within a few seconds. Nothing runs then; issue the
reboot again once the generation is confirmed or rolled back. While a reboot
runs, and after the host service accepted it while the switch shuts down,
the switchlet applies no generation, until the process ends or, if the
switch does not go down, for 10 minutes; a second `Reboot` in that time is
refused. A transaction started through the
agent's gRPC API right after the check still relies on the transaction
engine's power-loss recovery.

`Diff` never writes either: it calls the agent's read of each entry
(`GetNetworkResource`). Values of keys that may hold secrets are replaced by
`<redacted>`, because the output is readable by everyone who may read the
`SwitchCommand`: keys with a word such as password, secret, token or psk
(at `_`, `-`, `.` and camelCase), and keys whose last word is `key` or that
name a community, except flags and selectors such as `send_community` and
`match_ext_community`, and `lacp_key`.

The `Diff` output is a compact JSON report that always fits the output
limit. Entries in sync are only counted (`inSyncEntries`); entries that
differ or could not be read are listed with their desired and observed
values. If those do not fit either, the report is cut at an entry boundary:
`truncated: true`, with `omittedEntries` and `omittedExtraClaims` counting
what is not listed, and `status.message` says that the report was cut.
`kubectl sonic diff` then shows a partial diff, says so, and exits with 1.
Raise `--switchlet-command-output-bytes` to see everything.

## Who may run commands

Writing a switch's `SwitchCommand` is running a command on it. Grant it only
to operators who may do that:

- `config/rbac/switchcommand_editor_role.yaml` (`switchcommand-editor-role`):
  create, update, patch and delete on `switchcommands`, and read access to
  `Switch`, `SwitchConfig` and `SwitchCommand` for status and diff. Bind it
  with a RoleBinding in `sonic-switches`.
- `config/rbac/switchcommand_viewer_role.yaml` (`switchcommand-viewer-role`):
  `kubectl sonic status` and `result`, no commands.

> **Warning:** RBAC cannot see a `SwitchCommand`'s spec. On its own,
> `switchcommand-editor-role` grants **every** command, `Reboot` included,
> on every switch whose write ceiling includes the group `reboot`. The
> plugin's refusal of `kubectl sonic run SWITCH Reboot` is client-side only.

To separate reboots from the other commands on the server, apply the
optional admission policy (Kubernetes 1.30 or later, ValidatingAdmissionPolicy
v1):

```sh
kubectl apply -k config/switchcommand-reboot
```

It admits a `SwitchCommand` with a new `Reboot` request only from a user who
may `create` the virtual subresource `switchcommands/reboot` of that
`SwitchCommand`, checked with kube-apiserver's authorizer. Only
`config/rbac/switchcommand_reboot_role.yaml` (`switchcommand-reboot-role`)
grants that; bind it next to the editor role to the operators who may
reboot. Reads, `Diff` and `kubectl sonic cancel` are not affected, and the
switch's write ceiling still applies on top. The policy and the role are
tested against kube-apiserver: the editor role alone is refused a reboot and
still runs reads; editor plus reboot role is admitted.

The switch itself holds `get`, `list` and `watch` on its own
`SwitchCommand` and `get`, `update` and `patch` on its status, restricted by
name (the per-switch Role, see [Switchlet mode](switchlet.md)). It cannot
issue a request, create a `SwitchCommand` or touch another switch's.

## Audit

kube-apiserver records every write of a `SwitchCommand` with the user who
made it, if its audit policy says so. `config/audit/switchcommand-policy.yaml`
holds the rules: the request body of every create, update, patch and delete
of `switchcommands` (level `Request`), and metadata of the status writes.
Merge them into the cluster's `--audit-policy-file`. The rules are tested
against kube-apiserver: each command shows up with the issuing user, and a
refused attempt by a user without write access shows up with code 403.

## kubectl sonic

Build it and put it on `PATH`:

```sh
make kubectl-sonic
cp bin/kubectl-sonic /usr/local/bin/
```

| Command | What it does |
| --- | --- |
| `kubectl sonic status` | One line per switch: state, delivery, `SwitchletConnected`, SwitchConfig generation, applied and failed generation, `Configured`, last command. |
| `kubectl sonic status SWITCH` | The same for one switch, with the conditions of `Switch` and `SwitchConfig`. |
| `kubectl sonic diff SWITCH` | Runs `Diff` and prints each entry that is `Drifted`, `Missing` or `Error`, the differing values (`-` running, `+` desired), configuration the switch owns that the generation does not contain (`Extra`), and the count of entries in sync. A report cut at the output limit is shown as a partial diff. Exits with 1 when anything differs or the report is partial, and with 2 when an entry is `Error` or the switch cannot translate the SwitchConfig (and on any other error). `--raw` prints the switch's report as indented JSON, with the same exit codes. |
| `kubectl sonic show SWITCH version\|interfaces\|interface NAME\|ports\|bgp-summary\|ip-route [--vrf VRF]` | Runs a show command and prints its output. |
| `kubectl sonic run SWITCH COMMAND [--interface] [--vrf]` | Runs any read command of the allowlist by its name. |
| `kubectl sonic reboot SWITCH --yes` | Cold-reboots the switch (see the warning under [Who may run commands](#who-may-run-commands)). |
| `kubectl sonic result SWITCH` | Prints the last result again. |
| `kubectl sonic cancel SWITCH` | Removes the pending request if the switch has not started it (it never runs then), or if the switch finished it, and says which. A request the switch is running cannot be cancelled: `cancel` leaves it in place and exits with 2. |
| `kubectl sonic cancel SWITCH --abandon` | Also removes a started request that the switch has not reported by its start time plus its timeout plus 15 minutes, without stopping it, and records that in an annotation (see [A request that is never reported](#a-request-that-is-never-reported)). |

Common flags: `--kubeconfig`, `--context`, `-n` (default `sonic-switches`),
`--raw-output`, `--timeout` (run time on the switch), `--wait` (how long to
wait for the result), `--valid-for` (see [Validity](#validity)) and
`--no-wait`.

Everything the plugin reads from the cluster (names, labels, spec and
status of `Switch`, `SwitchConfig` and `SwitchCommand`, and errors that
embed them) passes one escaping step before it reaches standard output or
standard error, in every subcommand: control characters other than newline
and tab (C0 and C1 controls, Unicode bidi controls, the line and paragraph
separators) are printed as `\x1b` or `\u009b`, and bytes that are not
UTF-8 as `\xNN`, so that what a switch reports cannot drive the terminal.
In the tables of `kubectl sonic status` tabs and newlines in values are
escaped as `\t` and `\n` too, so a value cannot add a column or a row.
The one exception is a command's output (`status.output`) with
`--raw-output` to a file or another program, which is passed on as the
switch reported it; without `--raw-output`, and on a terminal always, it is
escaped too. Whoever uses `--raw-output` takes the risk that the raw output
reaches a terminal later, through `less -R`, `tee`, `cat` of the file and
the like: escape sequences in it then drive that terminal. `diff --raw` is
valid JSON in which the encoder escapes every control character in strings
as `\uXXXX`, C1 and bidi controls included.

The plugin reads `Switch`, `SwitchConfig` and `SwitchCommand` objects and
writes only `SwitchCommand`. It never connects to a switch.
`kubectl sonic status` works for every switch; `diff`, `show`, `run` and
`reboot` need a switchlet with `--switchlet-commands`. A push-delivered
switch does not serve `SwitchCommand`, and the plugin then reports that the
switch did not answer in time.
