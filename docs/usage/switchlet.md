# Switchlet mode

In switchlet mode the agent on the switch fetches its configuration from
kube-apiserver, the way a kubelet does, instead of waiting for the manager to
push it over gRPC. The manager opens no connection to such a switch. The
design is in `docs/design/target-architecture-revised.md`, "The switchlet".
Switchlet mode is off by default: the agent flag `--switchlet`, the manager
flag `--enable-switchlet-delivery` and the Switch field
`spec.configDelivery: Switchlet` all have to be set.

## Requirements

- Enrollment (`docs/usage/provisioning.md`, "Enrollment"): the ZTP script
  writes `/etc/sonic-operator/enrollment/bootstrap.json` and the switch
  redeems its join token for a client certificate.
- The CSR approver (`config/switch-access`) running as its own Deployment
  and ServiceAccount. It approves the certificate and the switch's
  renewals, and creates the per-switch Role, RoleBinding and Lease, and the
  ClusterRole and ClusterRoleBinding that let the switch read back its
  renewal request.
- The agent with `--switchconfig-transactions` and the rollback watchdog.
  Every generation goes through the transaction engine.

## The Switch

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: Switch
metadata:
  name: leaf-01
spec:
  macAddress: "aa:bb:cc:00:00:01"
  serialNumber: "ABC1234567"
  provisioningGeneration: 1
  configDelivery: Switchlet   # default Push
```

The manager honours the field only when it runs with
`--enable-switchlet-delivery` (default `false`). Without the flag every
Switch is delivered by push as before, whatever the field says, so that
editing a Switch alone cannot stop push delivery to it. A Switch that asks
for `Switchlet` then reports `SwitchletConnected` `False` with reason
`SwitchletDeliveryDisabled`.

With the flag, for a `Switchlet` switch the manager:

- never dials the agent. The shared client refuses with `ErrSwitchlet`,
  whatever controller asks for it;
- skips SwitchConfig delivery. It still compiles the SwitchConfig and copies
  `status.appliedGeneration` into the Switch status;
- sets `status.state` from the `SwitchletConnected` condition below, whatever
  the state was under push: `Ready` while the switchlet renews its Lease,
  `Pending` while the Lease is missing or was never renewed (the switch has
  not enrolled yet), while the manager has not watched the Lease long
  enough to tell (`LeaseObserving`) and while it has never been able to read
  it (`LeaseUnreadable`), and `Failed` once the Lease lapsed, the
  certificate expired, or the manager's own reads of the Lease failed for
  longer than a lease duration (`LeaseReadFailed`). Whether a generation was applied is reported by
  the SwitchConfig and `status.appliedSwitchConfigGeneration`, not by the
  state, as under push;
- sets the `SwitchletConnected` condition from the switch's Lease:

  | Reason | Meaning |
  |--------|---------|
  | `LeaseRenewed` | The manager saw the switchlet renew its Lease within the last lease duration. |
  | `LeaseObserving` | The manager has read the Lease but not yet seen it renewed: after a manager restart or leader change, for about one renew interval (10 seconds). Status `Unknown`, state `Pending`. |
  | `LeaseMissing` | The Lease does not exist. The switch has not enrolled yet. |
  | `LeaseUnreadable` | The manager cannot read the Lease (for example `forbidden`, or a timeout) and has not read it successfully before. Status `Unknown`, state `Pending`. The message carries the error and since when, by the manager's clock, the reads fail. |
  | `LeaseNeverRenewed` | The approver created the Lease, but the switchlet has not renewed it yet. |
  | `LeaseExpired` | The manager read the Lease and saw no renewal for a whole lease duration. The switchlet is down or cannot reach kube-apiserver. It keeps its last applied configuration. |
  | `LeaseReadFailed` | The manager's own reads of the Lease have failed since before the lease duration after the last renewal it saw ran out, so it can neither confirm the switchlet connected nor see that it stopped renewing. Status `False`, state `Failed`: the switch is not reported connected, but the message names the manager's failing reads, with the error and since when, not the switch, as the cause. |
  | `CertificateExpired` | The client certificate expired. Set `spec.enrollment.reopenWindow` to a new value and run ZTP on the switch again while the window is open; see [Re-enrollment after expiry](#re-enrollment-after-expiry). |

  The switchlet writes `renewTime` from the switch's clock, which may be
  skewed against the manager's. The manager therefore never compares
  `renewTime` with its own clock. Like client-go leader election, it
  remembers the `renewTime` it read last and when, by its own clock, it saw
  it change: the switch is connected while the last change it saw is less
  than one lease duration (`leaseDurationSeconds`, 40 seconds) old. It reads
  the Lease at least every 30 seconds and again right after the Lease would
  lapse, so a lapse shows without any event, at most about one lease
  duration plus one read interval after the last renewal. When a renewal
  shows that the switch's clock is more than 10 seconds off the manager's,
  the condition message says by how much at least; synchronize the switch's
  clock (NTP). This record is kept in the manager's memory only: a manager
  that restarts, or a replica that becomes leader, starts with
  `LeaseObserving` and never reports a switch connected or lapsed before it
  has seen a renewal or waited a whole lease duration. The record of a
  Switch is dropped when the Switch is deleted, no longer delivered by
  its switchlet, or its Lease does not exist.

  A failed read of the Lease (a timeout, kube-apiserver unavailable, a
  `forbidden`) is no evidence either way and does not drop the record. The
  condition keeps what the manager saw before, judged by its own clock, and
  its message adds the error and since when, by the manager's clock, the
  reads fail: a switch that renewed stays `LeaseRenewed` until a whole
  lease duration passed since the last renewal the manager saw. If the
  reads fail past that point, the switch is no longer reported connected:
  `LeaseReadFailed` if the reads began to fail before the lease would have
  lapsed (the manager could not look), `LeaseExpired` if a successful read
  already showed the lapse. A failed read is retried after about 2 seconds
  (shortened by up to a quarter at random, so that the reads of many
  switches do not stay in step), doubling up to 30 seconds while reads keep
  failing. A read that kube-apiserver throttled (`429` with `Retry-After`,
  for example from API Priority and Fairness) is not retried before the
  server asked, at most 5 minutes later. The wait delays the next read,
  not the next judgement: the Switch is still reconciled when the last
  renewal the manager saw lapses, and judged from that record without a
  read, so a long `Retry-After` does not keep a lapsed switch reported
  connected. The condition message does not
  carry the time of each read, and the manager writes the Switch status only
  when it changed, so failing reads do not cost a status write each.

The manager reads Leases in `sonic-switches` with the Role
`sonic-operator-switchconfig-compiler` from `config/switchconfig`
(`get` only), so apply `config/switchconfig` for a Switchlet switch. Without
it every Switchlet switch reports `LeaseUnreadable` with a `forbidden`
message.

Per-kind objects (`SwitchVRF`, `SwitchVLAN`, `SwitchInterface` and so on)
of a `Switchlet` switch are not written: the manager does not dial the
switch for them either, so each of their reconciles fails with
`ErrSwitchlet` ("the switch receives its configuration as a switchlet …")
and is retried with error backoff. The switchlet applies only its
SwitchConfig, and only the sections listed in
[What it applies](#what-it-applies). Do not combine per-kind objects with a
`Switchlet` switch. The push path is unchanged for every other switch.

### Finalizers left by push delivery

An object written by push carries a finalizer that only a connection to the
switch can release: `sonic.k8c.io/network-recovery` on the network kinds,
with the operation recorded in the annotation `sonic.k8c.io/network-request`,
and `sonic.k8c.io/vlan-authority` on an authoritative `SwitchVLAN`. Such an
object exists on a `Switchlet` switch only if the switch was delivered by
push before: it was moved to `Switchlet`, or the manager ran without
`--enable-switchlet-delivery`. The manager never binds an object of a
`Switchlet` switch, so it adds neither finalizer there.

The manager does not dial a `Switchlet` switch to release these finalizers,
and it does not drop them either: only the switch knows whether the recorded
operation is still pending in its network journal, or whether it still holds
the VLAN's ownership. Removing the finalizer without asking the switch could
leave a pending operation, or ownership, that nothing in the cluster records
any more. So the finalizer stays, also on a deleted object, and the object
reports it without error retries:

- network kinds: `Ready`, `Synced` and the other conditions `Unknown` with
  reason `SwitchletRecoveryPending`;
- `SwitchVLAN`: `Ready` and `Synced` `False` with reason
  `SwitchletAuthorityPending`.

The message names the finalizer and the Switch. To release the finalizer,
either:

1. set `spec.configDelivery` of the Switch back to `Push`. The manager then
   recovers the recorded operation (or releases the VLAN authority) through
   the agent as before, and removes the finalizer; or
2. reprovision the switch, which clears its journals, and then remove the
   finalizer by hand. This is the same step the switchlet asks for: it
   refuses a switch whose journals hold push-delivery records with reason
   `PushDeliveryState`.

Without `--enable-switchlet-delivery` recovery is unchanged.

## The agent

```sh
agent --switchlet --switchconfig-transactions \
  --transaction-journal-dir=... --network-journal-dir=... \
  --write-ceiling=base,network \
  --switchlet-serial-number=ABC1234567
```

| Flag | Default | Meaning |
|------|---------|---------|
| `--switchlet` | `false` | Run as switchlet. Every state-changing gRPC request is then refused with `FailedPrecondition`; see [gRPC in switchlet mode](#grpc-in-switchlet-mode). Without `--tls-cert-file` no gRPC server is started. |
| `--switchlet-bootstrap-file` | `/etc/sonic-operator/enrollment/bootstrap.json` | Bootstrap written by the ZTP script. Must be mode `0600`. |
| `--switchlet-credentials-dir` | `/var/lib/sonic-operator/switchlet` | Directory (mode `0700`, created by the operator) for the switch's private key and certificate. |
| `--switchlet-serial-number` | | Serial number the join token is bound to. |
| `--switchlet-mac-address` | | MAC address the join token is bound to. If empty, it is read from `--switchlet-mac-address-file`. |
| `--switchlet-mac-address-file` | `/sys/class/net/eth0/address` | File holding the MAC address. |
| `--switchlet-renew-certificate` | `true` | Rotate the certificate through the CSR API. |
| `--switchlet-commands` | `false` | Run the pending request of the switch's `SwitchCommand` and write the result to its status. See [Operator commands and kubectl sonic](switchcommand.md). |
| `--switchlet-command-output-bytes` | `65536` | Output kept of one command, at most 262144 bytes. |
| `--switchlet-command-record-dir` | `/host/sonic-operator-switchlet-commands` | Directory (mode `0700`, owned by the agent's user, created with its missing parents) for the switch's record of the `Reboot` requests it started. It must be on host storage that survives a reboot, a replacement of the agent and a change of the SONiC image: `/host`, not `/var/lib`, which is in the overlay of one image (earlier releases defaulted to `/var/lib/sonic-operator/switchlet-commands`; nothing is migrated). Mount it from the host at the same path when the agent runs in a container. No component of its path may be a symbolic link, and no parent may be writable by its group or everyone (unless sticky, like `/tmp`). Without a usable record no `Reboot` runs; a new record refuses every `Reboot` issued before it was created plus 1h2m, and every `Reboot` issued before the switchlet started plus 7 minutes is refused. The agent logs the path at startup, warns when there is no record and the directory does not exist (a container without the host directory mounted) or the default of earlier releases holds one, and warns loudly when it creates a new record. Two agents must not share the directory: a change of the record holds an `flock` on it, and an agent that cannot take it tries a new `Reboot` again later, or, after 30 seconds, refuses a `Reboot` it already marked `Running`; an agent that handles a `Reboot` holds an `flock` on `executed-requests.json.claim` until its result is written, and another agent that shares the directory leaves that `Reboot` alone meanwhile. See [Operator commands and kubectl sonic](switchcommand.md#the-switchs-record-of-executed-reboots). |

The write ceiling, the per-kind gates and observe-only mode apply to
switchlet generations exactly as they apply to gRPC requests.

### gRPC in switchlet mode

With `--switchlet` and `--tls-cert-file` the agent still serves gRPC, but
only the read-only requests: `GetDeviceInfo`, `ListInterfaces`,
`GetInterface`, `GetInterfaceNeighbor`, `ListPorts`, `GetVLAN`,
`GetVLANAuthority`, `GetPortBreakout`, `GetNetworkResource`, the host
service's `Get` and the artifact service's `GetCapabilities` and `Observe`.
Every other request (`EnsureNetworkResource`, `RecoverNetworkResource`,
`ApplySwitchConfig`, VLAN, VLAN authority, breakout, interface and
`SaveConfig` writes, host `Ensure` and `Confirm`, and the artifact writes) is
refused with `FailedPrecondition` and a message that starts with
`the agent runs as switchlet`, before any write gate or handler runs. A
request the agent does not classify as read-only, for example one added in
a later release, is refused too.

So a manager that still delivers the switch by push (it runs without
`--enable-switchlet-delivery`, or the Switch is `Push`) writes nothing next
to the switchlet and leaves no push-delivery record that would make the
switchlet refuse every generation with `PushDeliveryState`. Every
controller that writes to the switch reports the refusal as what it is, a
definite refusal with nothing written, with reason `SwitchletRefusesPush`,
and tries again every five minutes instead of with error backoff:

- the per-kind network objects (`SwitchVRF` and so on), on `Ready` and the
  other conditions, also for a refused recovery;
- SwitchConfig delivery: `Applied` on every object of the refused
  generation, and the SwitchConfig's `Configured`, `Running` and
  `Persisted` conditions are `False` with reason `SwitchletRefusesPush`.
  The refusal fails the round as a whole, also a delivery that carries
  only the generation's ownership claims (for the deletes of objects the
  generation dropped): the generation is not reported applied, no
  `appliedGeneration` is recorded, the switch's acceptance of the ownership
  is not recorded, and the generation is not reported as an unknown or
  pending outcome. `status.attemptedGeneration` counts the refused send
  and is not lowered (see [When a send counts as
  attempted](#when-a-send-counts-as-attempted)): the refusal is the
  answer to the call that could change the switch. Whether an earlier
  send of the same generation reached the switch cannot be told once its
  outcome was lost (a failed status write, a manager restart between the
  write before the send and the write of its outcome), and the agent may
  run as switchlet while the Switch says `Push`, in which case the
  switchlet applies the generation from its `SwitchConfig` anyway. A
  refusal is reported through the conditions only (reason
  `SwitchletRefusesPush`). The slow retry applies to the refused round
  only; the next round that is not refused retries with the ordinary
  backoff;
- `SwitchInterface` (`AdminPersistenceReady`), `SwitchVLAN` (additive and
  authoritative, `Ready` and `Synced`, also for the delete and the release
  of an authoritative VLAN, whose finalizer stays), `SwitchPortBreakout` (which is not
  left `Pending`), the host kinds (`SwitchManagement` and `SwitchSystem`)
  and `SwitchArtifact`, on `Ready` and their other conditions. What they
  read from the switch before the refused write stays in their status,
  also when the refused write is the confirmation of a host change over a
  fresh connection (`ConfirmHost`).

A refused write confirms nothing. `Ready` and `Synced` are never `True`
after a refused write, also when what the controller read before the
write already matches the declaration: for example a `SwitchPortBreakout`
whose port is already in the desired mode stays `Ready` `False` with
reason `SwitchletRefusesPush`, because only the agent's answer to the
adopt-only write confirms the adoption. No confirmed or owned state
(`ownerID`, `confirmedGeneration`, `appliedGeneration`) is recorded from a
refused write.
Set `spec.configDelivery: Switchlet` and run the manager with
`--enable-switchlet-delivery`, or run the agent without `--switchlet`.

#### When a send counts as attempted

The push delivery keeps one contract for `status.attemptedGeneration`:
it is at least N if and only if the manager may have issued a call for
generation N that can change the switch (`ApplySwitchConfig`), or found N
applied; it is never lowered. A round therefore first checks everything
that can stop it without contacting a handler: the Switch can be read,
the switch is not blocked as not transactional, a connection to the agent
opens, and the agent answers a read-only call (`GetDeviceInfo`) on that
connection. gRPC connects lazily, so only that answer proves the agent
reachable. Only then does the manager raise `attemptedGeneration` to N,
and the write is persisted before the `ApplySwitchConfig` call goes out:
if the write fails, nothing is sent. A failure after the write counts as
attempted, also a lost response (outcome unknown), a refusal by an agent
that runs as switchlet and an agent that does not serve
`ApplySwitchConfig`: those come from the call itself.

A round that provably sent nothing (no connection, no answer to the
read-only call, the Switch could not be read, a switch blocked as not
transactional) leaves `attemptedGeneration` unchanged; its conditions say
why nothing was applied. One unreachable switch and an ordinary edit of
its inputs therefore no longer pause the staged rollout: a generation
that never left the manager is read as never sent.

#### A refused send counts as sent for the staged rollout

Because `attemptedGeneration` counts every issued call and is never
lowered, the staged rollout (see [Staged rollout](/usage/staged-rollout))
reads a generation whose push was refused, or whose outcome is unknown,
as sent. For a push switch with `--deliver-switchconfig` this means:

- A released switch whose send was refused or whose outcome is unknown
  stays in its batch until it reports the generation applied, rolls it
  back, or the progress deadline passes (reason `DeadlineExceeded`). It
  does not leave its batch as "never sent". While it is in the batch, it
  holds back its MLAG peer and the other spines as any released switch
  does.
- If a newer revision is held for such a switch, the rollout pauses with
  reason `Superseded` and lists it in `status.rollout.stalled`, as for a
  generation that reached the switch and did not apply; resume the rollout
  to continue.
- The compiler does not treat the refused generation as unsent, so it is
  not held back as a change that still needs a release.

This is deliberate: a switch whose agent runs as switchlet while its
`spec.configDelivery` says `Push` applies the generation from its
`SwitchConfig` regardless of the refusal, and a send whose outcome was lost
may be applying. The rollout must keep tracking both. The refusal itself is
visible on the `SwitchConfig` (reason `SwitchletRefusesPush` on
`Configured`, `Running` and `Persisted`) and on the source objects. A
round that never got to the call (see above) is not counted.

Upgrading: the previous release stored the value that a refusal restored
in `status.attemptedGenerationBeforeSend`. The field is gone from the CRD;
kube-apiserver prunes a stored value on the next status write, and the
manager ignores it. A generation that the previous release restored to
"not attempted" stays so until its next send.

#### Agents without ApplySwitchConfig

`--deliver-switchconfig` needs an agent that serves `ApplySwitchConfig`,
that is an agent of the same release as the manager. An older agent
answers the call with gRPC `Unimplemented` before any handler runs: the
round applies and deletes nothing, and `Configured`, `Running` and
`Persisted` are `False` with reason `AgentLacksSwitchConfig` (not
`WriteOutcomeUnknown`), retried with the ordinary backoff until the agent
is upgraded. The `Unimplemented` answer comes from the call itself, so it
counts as attempted.

#### Ownership resent after a manager restart

The manager keeps in memory which generation's ownership claims the switch
accepted, and records in `status.ownershipAcceptedGeneration` the last
generation whose claims the agent accepted (it answered the delivery
without a generation error and did not report its ownership record lost).
After a restart it sends the claims of an applied generation once more (a
delivery of the ownership only). That is a resend only if
`ownershipAcceptedGeneration` names the generation: a generation applied
by a manager without `--switchconfig-ownership` has no accepted claims, and
its first ownership delivery is reported like any other round.

If a resend gets no answer, the generation stays applied: `Configured`,
`Running` and `Persisted` keep their state and the message names the
failed resend, which is retried with the ordinary backoff. No answer means
only: no connection to the agent (including no answer to the read-only
call that proves it reachable), the Switch could not be read, or the send
got no response at the transport level (gRPC `Unavailable`,
`DeadlineExceeded` or `Canceled`) so that its outcome is unknown.
Everything else is the switch's answer and is reported as such, not
`True`:

- a refusal by an agent that runs as switchlet (reason
  `SwitchletRefusesPush`);
- gRPC `Unimplemented` (reason `AgentLacksSwitchConfig`);
- an agent without its transaction engine under
  `--switchconfig-recovery-on-switch` (message `NotTransactional`), also
  in the following rounds, which the manager stops before any send;
- a resend the switch applied and asked to confirm whose confirmation
  could not be sent or got no response: the switch rolls it back at its
  deadline;
- a malformed response (wrong generation, no status) and any other gRPC
  error the agent returned;
- a failure of the generation.

A resend that carries an operator's confirmation of this generation
(`sonic.k8c.io/confirm-ownership`) is never treated as a harmless resend:
the switch may not have seen the confirmation.

Upgrading: a `SwitchConfig` written by the previous release has no
`ownershipAcceptedGeneration`. Until the switch answers one ownership
delivery after the upgrade, a resend that gets no answer reports the
generation's conditions `False` (reason `Failed`) instead of keeping them
`True`.

### What it does

1. **Enrollment.** If the credential directory holds no valid certificate
   for the bootstrap's identity, the switchlet generates an ECDSA P-256 key
   in `client.pem` (mode `0600`). It sends a request for that key with the
   join token to `POST /enroll` and polls for the certificate every 5
   seconds. The key never leaves the switch. The request is stored in
   `enrollment.csr` and every attempt sends the same bytes, also after the
   agent restarts: the provisioning server accepts a redeemed token again
   only with the identical request and reports any other as
   `EnrollmentConflict`. A failed attempt is retried after 10 seconds, or
   after a minute once the provisioning server refused the token. The
   provisioning server rate-limits `/ztp` and the enrollment endpoints per
   source address (`--enrollment-rate-per-source`, default 1 request per
   second with a burst of 10); the switchlet's request and polling stay
   well inside that. If the server answers `429 Too Many Requests`, the
   switchlet waits at least as long as its `Retry-After` header asks (at
   most 15 minutes) before it sends the request or polls again. Switches
   behind one source NAT share the limit; raise it for them.
2. **Watch.** An informer watches
   `switchconfigs.sonic.k8c.io` in `sonic-switches` with the field selector
   `metadata.name=<switch>`. This is all the per-switch Role allows. A
   deleted SwitchConfig is not an instruction to remove configuration.
3. **Apply.** Each new generation is translated into the same delivery the
   gRPC path receives and is applied through the same handler and transaction
   engine: snapshot, journal, arm, apply, verify, confirm, persist, report.
   Before it applies a generation, the switchlet reads the SwitchConfig
   again over a new connection. If kube-apiserver cannot be reached, the
   generation is not started.
4. **Confirm.** The engine confirms a generation by writing
   `status.attemptedGeneration` over a new TLS connection. The write must
   succeed before the deadline. Every status write first reads the
   SwitchConfig, compares its UID with the object the generation belongs
   to, and sends the `resourceVersion` it read with the patch, so
   kube-apiserver refuses it with a Conflict if the object changed in
   between. kube-apiserver ignores `metadata.uid` in a merge patch of a
   CRD's status, so the UID alone would not be a precondition. A
   SwitchConfig that was deleted, or deleted and created again under the
   same name, is never written with the old object's status, and a
   generation of the old object is not confirmed. If the applied
   configuration broke the switch's path to kube-apiserver or its
   credentials, the write fails, and the engine (or the watchdog, if the
   agent dies) rolls the generation back and latches it. The watchdog and
   the latch are unchanged.
5. **Report.** The switchlet patches `status` only when it differs, with
   the same UID and `resourceVersion` check. It sets
   `appliedGeneration`, `failedGeneration`, the `Configured`, `Running` and
   `Persisted` conditions, `supportedSchemaVersions` and `driver` (name,
   version, capabilities).
6. **Heartbeat.** The switchlet renews the Lease `sonic-switches/<switch>`
   every 10 seconds (GET, then update; 40-second duration). It records the
   certificate expiry in the annotation
   `sonic.k8c.io/client-certificate-not-after`.
7. **Offline.** If kube-apiserver cannot be reached, the switch keeps the
   last applied generation and retries with backoff (2 seconds to 5
   minutes). It never reverts a confirmed configuration because the API is
   unreachable.
8. **Rotation.** At two thirds of the certificate's lifetime (from its
   notBefore and notAfter), the switchlet renews the certificate with a new
   key through the CSR API, authenticated with its current certificate:
   - It reads the `CertificateSigningRequest`
     `sonic-switch-renewal-<switch>` (the bootstrap carries the name as
     `renewalCertificateSigningRequest`). Together with the switch's Role
     and RoleBinding, the approver writes a ClusterRole and
     ClusterRoleBinding `sonic-switch-renewal:<switch>:<tag>:<generation>`
     that let the switch's identity get, watch and delete this one
     request. The switch
     group may create requests (`config/switch-access/switch_role.yaml`).
   - If there is none, it creates it: signer
     `kubernetes.io/kube-apiserver-client`, usages `digital signature` and
     `client auth`, subject `CN=<identity>, O=sonic-operator:switches`, and
     the lifetime of the current certificate, between 10 minutes and 30
     days. For a certificate shorter than 8 hours 5 minutes, the 5 minutes
     by which Kubernetes' signer moves `notBefore` back (without moving
     `notAfter`) are taken off, so that renewals do not make it longer.
   - A request under the name that is not this identity's pending request
     for the renewal key (left by an earlier identity, for another key, or
     denied or failed) is deleted, with its UID as precondition, and the
     renewal is requested again. The approver denies and deletes a renewal
     it refuses (the identity is no longer enrolled at that generation, its
     RoleBinding is gone, or the request does not ask for exactly its own
     identity); the switchlet then logs that its request disappeared and
     requests it again a minute later.
   - The approver approves a renewal of the requester's own identity while
     the Switch is enrolled at that generation and its RoleBinding binds
     the identity. Once the signer issued the certificate, the switchlet
     installs it with the new key, deletes the request so that the name is
     free for the next renewal, and reconnects, so that the watch, the
     Lease and every later request use the new certificate.
   - If the switch may not read its request (`ErrRenewalUnreadable`: its
     access was revoked, or the approver predates the per-switch
     ClusterRole), it creates nothing, keeps its current certificate and
     tries again hourly.

   After expiry it re-enrolls with its existing key; see
   [Re-enrollment after expiry](#re-enrollment-after-expiry).
9. **Clock skew.** The signer backdates a certificate's notBefore a
   little. If the switch's clock is further behind, a certificate just
   issued is not valid yet by the switch's clock. The switchlet keeps it,
   does not enroll again and logs `the switch's clock is behind the
   certificate signer's` with both times until the clock reaches notBefore.
   kube-apiserver checks the client certificate by its own clock; the
   switch still checks kube-apiserver's certificate by the skewed clock.
   Synchronize the switch's clock (NTP).

### What it applies

Schema version 1, these sections only:

- `portChannels`, with their `vlans`
- `ports`, with `name` and `vlans` only
- `vlans` (without `l2vni` and `dhcpRelay`)
- `vrfs`
- `l3Interfaces`
- `staticRoutes`
- `bgp`
- `bgpPeers` (without `passwordSecretKey`)

A generation with any other section (`system`, `management`, `breakouts`,
`vxlan`, `evpnPeers`, `mlag`, `aclTables`, `qos`, `buffers`), a port with
any other field (`ports[<name>]`: `adminState`, `speed`, `mtu`, `fec`,
`qos`, `buffers`), or a VLAN with `l2vni` or `dhcpRelay`
(`vlans[<id>].l2vni`, `vlans[<id>].dhcpRelay`) is refused as a whole with
reason `NotSupportedBySwitchlet`, and nothing of it is applied. The message
names each refused part. Records carry owner IDs derived from the kind and
key (`switchlet-<hash>`). Every delivered kind the switchlet does not write
is claimed as a kind, so a switchlet generation never deletes configuration
of such a kind.

#### VLANs

Each entry of `spec.vlans` becomes one VLAN request, with the members that
`ports[].vlans` and `portChannels[].vlans` give it: `untagged` for the
access VLAN, `tagged` for each VLAN ID in a tagged range. The request is
byte for byte the one the manager's push delivery sends for a `SwitchVLAN`
with the same VLAN and members and the default `reconcilePolicy`
(`{"vlanID":10,"reconcilePolicy":"Additive","members":[...]}`); only its
owner differs, `switchlet-<hash>` of `VLAN|<id>` instead of the
`SwitchVLAN` UID. All VLAN requests go through the transaction engine with
the rest of the generation: verified, confirmed by the status write, and
rolled back otherwise. As with push delivery, observed `VLAN` keys in
`spec.ownership.observed` are not sent, because delivered kinds own fields
of VLAN keys.

A member that names a VLAN ID not in `spec.vlans`, a port that lists a VLAN
twice (also untagged and tagged), or an invalid range is refused with reason
`InvalidSpec`.

What differs from push delivery:

- **Every VLAN is Additive.** Schema version 1 does not carry the
  `reconcilePolicy` of the `SwitchVLAN` a VLAN was compiled from, so the
  switchlet always sends `Additive` and never a `deletionPolicy`. A member
  that a later generation no longer lists stays on the switch, also when
  its `SwitchVLAN` has `reconcilePolicy: Owned`; a VLAN that a later
  generation no longer lists stays on the switch too (as with
  `deletionPolicy: Orphan`). Nothing the switch had before is removed.
  Explicitly: a `SwitchVLAN` with `reconcilePolicy: Owned`, and one with
  `deletionPolicy: Delete`, is delivered as `Additive`. Deleting such a
  `SwitchVLAN` leaves the VLAN and its members on the switch, although the
  `SwitchVLAN` reported it configured and push delivery would have removed
  them. Remove them on the switch by hand if they must go.
- **Authoritative VLANs are refused.** An authoritative `SwitchVLAN` uses
  its own RPC (`ReconcileVLANAuthority`), outside the generation (#177).
  The compiler leaves it out of the SwitchConfig (`NotRepresentable`), the
  switchlet never sends `Authoritative`, and the agent refuses a VLAN
  request for a VLAN that holds authoritative ownership on the switch, so
  that generation is not applied.
- **Ports removed from a VLAN stay held by the intent layer.** A Subnet
  releases a port only after the `SwitchVLAN` was read from the switch
  without it. The manager never reads a switchlet's switch, so on a
  `Switchlet` switch a port that leaves a Subnet stays recorded in its
  `status.vlanMembers` and is not given to another Subnet. That is safe,
  but it does not end until the switchlet reports the VLAN members it
  applied (#140, second part). The port itself also stays on the VLAN,
  because every VLAN is Additive.

Two changes cannot complete while every VLAN is Additive:

- **Moving a port's untagged VLAN.** With switchlet delivery, a generation
  that makes a port the untagged member of VLAN B while it is the untagged
  member of VLAN A is always rolled back and latched: Additive does not take
  the port out of A, and a port has one untagged VLAN. `Configured` turns
  `False` with reason `RolledBack`, and that generation is not attempted
  again. Remove the port from VLAN A on the switch by hand
  (`config vlan member del <A> <port>`). Then make a change that the
  compiler turns into a new SwitchConfig generation, for example change
  the members of `SwitchVLAN` B again (remove the port and add it back, or
  change another member). An edit that does not change the compiled
  SwitchConfig, such as an annotation or a re-apply of the same spec, writes
  no new generation, so nothing is applied.
- **Deleting a port channel that is a VLAN member.** The port channel stays
  a member of its VLANs, so its deletion stays blocked. Remove its VLAN
  memberships on the switch by hand first.

Since VLAN is now a kind the switchlet writes, a switch whose network
journal holds VLAN records of the push delivery (owned by `SwitchVLAN`
UIDs) is refused with `PushDeliveryState`, like the other kinds below.
Before, such records were protected by a kind claim and left alone.

For VLAN records there is a lighter way than reprovisioning:

1. Set `spec.configDelivery` of the Switch back to `Push`, and wait until
   its SwitchConfig is applied by push.
2. Set `deletionPolicy: Orphan` on each of its `SwitchVLAN`s, wait until
   that generation is applied, and delete them. The generation that drops
   their claims removes the records and leaves the VLANs on the switch.
3. Set `spec.configDelivery` to `Switchlet` again. If records are left,
   the switchlet reports `PushDeliveryState` again, and its message names
   the remaining claims (`VLAN/<uid>`).
4. Create the `SwitchVLAN`s again. The switchlet adopts the VLANs and their
   members as they are, and records only what it adds.

This needs `--switchconfig-ownership` on the manager (and
`--switchconfig-ownership-file` on the agent): without ownership a
generation never drops a claim, and the records stay.

#### Push-delivery state

A switch whose journals hold records written by the manager's push delivery
is refused with reason `PushDeliveryState`. Moving a pushed switch to
switchlet mode is not supported yet: reprovision it.

Referenced Secret keys are read from the switch's own Secret
`sonic-switches/<switch>`. A Secret or key that does not exist is reported
as `SecretMissing`. Any other error reading the Secret (kube-apiserver
unavailable, a timeout, `403`) is retried with backoff and does not change
the status.

### Lost ownership record

With `--switchconfig-ownership-file`, a switch that lost its ownership
record deletes nothing and reports `Configured` with reason
`OwnershipUnknown` on every pass. The message names the annotation that
confirms the claims of the applied generation, for example
`sonic.k8c.io/confirm-ownership=4`. The switchlet then sends that generation
once more with the confirmation, and the agent records its claims.

If that transaction rolls back, the rollback restores the generation, so it
stays reported as applied: `appliedGeneration` is unchanged,
`failedGeneration` is not set and `Running` and `Persisted` stay `True`.
`Configured` keeps reason `OwnershipUnknown` and says that the confirmation
was rolled back. The engine latches the generation number, so the switchlet
does not send it again; confirm the claims of the next generation instead.

### Re-enrollment after expiry

Once the certificate expired, the switchlet cannot reach kube-apiserver and
the Switch reports `CertificateExpired`. The switchlet then retries
enrollment every minute with the join token in its bootstrap. That token
belongs to the window the switch first enrolled in and is refused. To
re-enroll:

1. Set `spec.enrollment.reopenWindow` on the Switch to a new value (for
   example a timestamp). This opens a new window for the same generation and
   identity.
2. Run ZTP on the switch again while the window is open. The generated
   script fetches the new window's join token and rewrites
   `bootstrap.json`.
3. The switchlet reads the bootstrap again on its next attempt and enrolls
   with its existing key and its stored request. With manual approval, an
   operator approves the request as for the first enrollment.

The switchlet does not fetch a join token itself.

### New identity

Bumping `spec.provisioningGeneration` gives the switch a new identity and
revokes the old one, also while the old certificate is still valid: every
request of the switchlet is then refused with `403 Forbidden`. After ZTP
ran again and wrote the new identity's bootstrap, the switchlet re-enrolls
as the new identity with its existing key, without an agent restart. It
reads the bootstrap (with the same `0600` checks as at start) every minute
and at once when kube-apiserver refuses a request with `401` or `403`, and
re-enrolls only if the bootstrap names a newer identity of the same
switch. Identities are `switch:<name>:<tag>:<generation>`, the tag taken
from the Switch object's UID:

- a newer generation of the same object re-enrolls;
- the same or an earlier generation is a stale bootstrap (an earlier ZTP
  run, a restored file). It is logged and ignored, also at agent start, so
  that it can neither replace a newer identity nor block the start on a
  spent join token;
- another object of the same name (the Switch was deleted and created
  again) cannot be ordered against the certificate's identity. The
  switchlet keeps its certificate while kube-apiserver accepts it and
  re-enrolls once kube-apiserver refuses it (see below);
- a bootstrap for another switch name is logged and needs an agent restart.

kube-apiserver refuses the certificate when it answers any request with
`401 Unauthorized`, or when it answers the heartbeat's read of the
switch's own Lease with `401` or `403`. RBAC grants that read to every
enrolled identity (the per-switch Role), and no admission policy sees a
read, so a `403` there means the identity was revoked. A `403` (or `422`)
on any other request is not taken as a refused certificate: the admission
policies in `config/switch-access/switch_policy.yaml` deny a write of a
valid identity this way, and so does RBAC for a Role the approver has not
created yet. Once the Lease read is answered again, the certificate counts
as accepted, also when the Lease update that follows is denied. One
refusal counts for three renew intervals (at least 30 seconds); the
heartbeat renews the evidence every 10 seconds while the refusal lasts.

One re-enrollment attempt while the certificate is still valid is bounded
(2 minutes). If it fails, for example because the join token is spent or
refused, the switchlet keeps its certificate, renews it when it is due, and
tries again after a minute: it never gives up a working certificate before
the new one is installed. An issued certificate is checked before it is
written, so an expired one never replaces a valid `client.pem`.
Re-enrolling changes only the certificate: the transaction engine keeps its
applied generation, so nothing is applied again or reverted. From then on
the switchlet renews its Lease and requests renewals as the new identity.
This needs `--switchlet-renew-certificate` (default `true`), like
re-enrollment after expiry.

At agent start the switchlet enrolls before it starts when the bootstrap
names a newer provisioning generation than its certificate (or another
Switch object, with `--switchlet-renew-certificate=false`), although the
certificate is still valid: the newer generation revoked it. It does not
start until that enrollment succeeds: it applies no configuration and
does not renew its Lease, and the switch keeps its last applied
configuration. Every failed attempt is logged with its error, and at the
first failure and then every 5 minutes the agent logs
`switchlet: not starting: ...` with both identities and what to do. If the
join token in the bootstrap is spent or its window closed, open a new
window for the new identity (`spec.enrollment.reopenWindow`, or
`spec.provisioningGeneration`) and run ZTP on the switch again; the
switchlet reads the rewritten bootstrap on its next attempt (every minute
once the token was refused).

## Known gaps

- **Re-enrollment needs a ZTP run.** After expiry the switchlet uses the
  join token of its bootstrap and does not fetch a new one. An operator has
  to reopen the window and run ZTP on the switch again.
- **`HostService.Get` can run host recovery.** The switchlet serves
  `HostService.Get` as a read RPC. With the fleet host recovery
  installation, the agent binds its host recovery engine at start; if the
  installation was not ready then, the next `HostService.Get` binds it, and
  binding rolls back an expired pending host transaction from the host
  journal (`RecoverExpired`). That is local recovery of a transaction the
  agent recorded earlier, not a write the caller requests, and it predates
  switchlet mode.
- The key is a file. A TPM-backed key is not implemented.
- OpenTelemetry tracing is not implemented.
