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
status:
  requestID: 20261212t150405-1a2b3c4d
  command: ShowInterface
  phase: Succeeded
  reason: Completed
  executedBy: switch:leaf1:3f2a9c0d1e2b:1
  output: |
    {...}
```

- `spec.request.id` identifies the request. The switch runs each id at most
  once.
- A request is immutable. kube-apiserver refuses a new request while the
  previous one has not finished (`status.requestID` equals its id and
  `status.phase` is `Succeeded`, `Failed` or `Refused`). Removing
  `spec.request` (`kubectl sonic cancel`) allows a new request at once, but
  a request the switch already started runs to its end.
- The switchlet runs one request at a time. It sets `status.phase: Running`
  before it runs anything, and runs nothing if that write fails. A request
  it finds `Running` after a restart is not run again. It is reported
  `Failed`, reason `Interrupted`, except a `Reboot` after which the switch
  booted: if the switch's boot time (`btime` of `/proc/stat`) is later than
  `status.startTime`, the reboot is reported `Succeeded`, reason `Rebooted`,
  with both times in `status.message`. Without that evidence (the switch
  has been up since before the request, or its boot time cannot be read) a
  `Reboot` stays `Failed`/`Interrupted`. The switchlet cannot tell a boot
  the request caused from another restart after it.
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
runs, the switchlet applies no generation. A transaction started through the
agent's gRPC API right after the check still relies on the transaction
engine's power-loss recovery.

`Diff` never writes either: it calls the agent's read of each entry
(`GetNetworkResource`). Values of keys that may hold secrets (passwords,
keys, communities, tokens) are replaced by `<redacted>`, because the output
is readable by everyone who may read the `SwitchCommand`.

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
| `kubectl sonic diff SWITCH` | Runs `Diff` and prints each entry that is `Drifted`, `Missing` or `Error`, the differing values (`-` running, `+` desired), configuration the switch owns that the generation does not contain (`Extra`), and the count of entries in sync. A report cut at the output limit is shown as a partial diff. Exits with 1 when anything differs or the report is partial. `--raw` prints the switch's JSON. |
| `kubectl sonic show SWITCH version\|interfaces\|interface NAME\|ports\|bgp-summary\|ip-route [--vrf VRF]` | Runs a show command and prints its output. |
| `kubectl sonic run SWITCH COMMAND [--interface] [--vrf]` | Runs any read command of the allowlist by its name. |
| `kubectl sonic reboot SWITCH --yes` | Cold-reboots the switch (see the warning under [Who may run commands](#who-may-run-commands)). |
| `kubectl sonic result SWITCH` | Prints the last result again. |
| `kubectl sonic cancel SWITCH` | Removes the pending request. |

Common flags: `--kubeconfig`, `--context`, `-n` (default `sonic-switches`),
`--timeout` (run time on the switch), `--wait` (how long to wait for the
result) and `--no-wait`.

The plugin reads `Switch`, `SwitchConfig` and `SwitchCommand` objects and
writes only `SwitchCommand`. It never connects to a switch.
`kubectl sonic status` works for every switch; `diff`, `show`, `run` and
`reboot` need a switchlet with `--switchlet-commands`. A push-delivered
switch does not serve `SwitchCommand`, and the plugin then reports that the
switch did not answer in time.
