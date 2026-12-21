# Provisioning (ZTP + ONIE)

The provisioning server serves ZTP scripts and ONIE installer artifacts over HTTP so that new switches can install SONiC and receive their initial configuration. It can run as part of the controller manager or as a standalone binary.

When embedded in the manager, provisioning is not served while the manager runs with `--observe-only=true` (the default).

## Manager flags
- `--disable-static-config`: do not start the provisioning HTTP server (default `false`).
- `--http-server-address`: bind address for the provisioning server.
- `--ztp-config-file`: JSON file with ZTP parameters (default `/etc/ztp.json`).
- `--ztp-mode`: ZTP source: `templates` (default), `configmap`, or `generated`.
- `--bootstrap-control-kubeconfig-file`: optional control kubeconfig mounted into the operator and made available to opted-in generated containers.
- `--onie-images-dir`: directory containing the ONIE and SONiC installer files (default `/var/lib/sonic-operator/onie`).
- `--onie-config-file`: JSON file with the machine-to-installer mappings (default `/etc/onie.json`). When the server is enabled and the file is missing or not valid JSON, the manager exits at start; `{"onieImages": []}` serves no installers.
- `--http-server-tls-cert-file`, `--http-server-tls-key-file`: serve ZTP, ONIE and enrollment over HTTPS, for switches whose ONIE supports it.
- Enrollment flags: see [Enrollment](#enrollment).

## ZTP
- `templates` renders the static scripts in `internal/ztp/templates` from the JSON ZTP configuration.
- `configmap` serves the selected ConfigMap key verbatim.
- `generated` renders one complete script from the matching `Switch` object.
- The ZTP script is served at `GET /ztp`.

## ConfigMap ZTP mode

Set `--ztp-mode=configmap` to select a full ZTP script from a ConfigMap. The provisioning server matches the source address of `GET /ztp` to `spec.ztp.sourceAddress` on a `Switch`, then returns the configured ConfigMap key verbatim. A missing switch, ConfigMap, or key is an error; no generated commands are appended and the leaf/spine templates are never used in this mode.

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: Switch
metadata:
  name: leaf-01
spec:
  ztp:
    sourceAddress: "2001:db8:100::11"
    scriptRef:
      namespace: sonic-operator-system
      name: leaf-01-ztp
      key: ztp.sh
```

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: leaf-01-ztp
  namespace: sonic-operator-system
data:
  ztp.sh: |
    #!/bin/bash
    set -euo pipefail
    hostnamectl set-hostname leaf-01
```

## Generated ZTP mode

Set `--ztp-mode=generated` to render the entire ZTP script from the matching
`Switch` object. No ConfigMap script is read in this mode. The generated script
configures the hostname, writes any requested global credential, and starts
declared Docker containers. It saves only the hostname to
`/etc/sonic/config_db.json`, and leaves the file alone when the hostname is
already saved. It never runs `config save`: when the script runs again on an
enrolled switch, a SwitchConfig generation may be applied but not confirmed,
and saving the whole running configuration would make it survive its rollback
after a reboot.

When a container runs the agent with `--host-unit-dir`, the hostname save holds
the agent's save lock (`.config-save.lock` in that directory, as the host sees
it) around its read and rewrite of `config_db.json`. The agent saves the running
configuration only while it holds the same lock, so a save by an agent that is
still running cannot be overwritten with the content from before it. The
script waits up to 120 seconds for the lock. A missing `config_db.json`, or one
that is not a JSON object, stops the script with a message that says so; the
file is not created or changed, and enrollment does not start.

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: Switch
metadata:
  name: switch-1
spec:
  hostname: switch-1
  ztp:
    sourceAddress: "2001:db8:100::11"
  containers:
  - name: wirelet
    image: ghcr.io/ironcore-dev/wirelet:fixed-1
    securityContext:
      runAsUser: 65532
      runAsGroup: 65532
    args:
    - --name=switch-1
    - --interface=Ethernet0
    injectControlKubeconfig: true
```

Each container is pulled and started with host networking and Docker's
`unless-stopped` restart policy. `command` overrides the image entrypoint;
`args` are appended after `command` or the image entrypoint. `hostname`
defaults to the `Switch` object name when omitted. Containers are
best effort: a failure to prepare or start one is logged and does not prevent
other containers from being attempted.

### Volumes

Generated ZTP follows the Kubernetes Pod volume model: define named volumes in
`spec.volumes`, then refer to them from a container's `volumeMounts`. The
current generated Docker runtime supports `hostPath` volumes only:

```yaml
spec:
  volumes:
  - name: dbus
    hostPath:
      path: /var/run/dbus
      type: Directory
  containers:
  - name: sonic-agent
    image: ghcr.io/giluerre/sonic-agent:latest
    command: ["/switch-agent-server"]
    args: ["-port", "57400"]
    securityContext:
      runAsUser: 0
    volumeMounts:
    - name: dbus
      mountPath: /var/run/dbus
```

This renders a Docker mount before the image, for example
`-v /var/run/dbus:/var/run/dbus:rw`. The volume and mount names must match;
host paths and mount paths must be absolute.

Port breakout reads the platform's `platform.json` and `hwsku.json` from
`/usr/share/sonic/device`. To use `SwitchPortBreakout`, mount that directory
read-only at the same path (a `hostPath` volume with
`readOnly: true` on the mount, rendered as
`-v /usr/share/sonic/device:/usr/share/sonic/device:ro`); see
[Port breakout](breakout.md).

An agent in switchlet mode keeps state that must survive a reboot and a
replacement of its container: its credentials and the record of the
`Reboot` requests it started (see [Switchlet mode](switchlet.md)). Mount
both directories from the host, each as a `hostPath` volume at the same
path: `/var/lib/sonic-operator` for the credentials, and
`/host/sonic-operator-switchlet-commands` (the default of
`--switchlet-command-record-dir`) for the record. Without the record's
mount the record lives in the container: every new container starts with
an empty one and refuses every `Reboot` for about an hour (see
[the switch's record of executed Reboots](switchcommand.md#the-switchs-record-of-executed-reboots)).

### ONIE boot discovery

Generated ZTP can persistently configure the next SONiC reboot to enter ONIE
install discovery:

```yaml
spec:
  nextBootMode: InstallOS
```

The generated script creates an `onieboot.mount` unit for the `ONIE-BOOT`
partition and a `sonic-operator-onie-install.service` unit. The latter runs on
every SONiC boot and sets `next_entry=ONIE` plus `onie_mode=install`. It does
not reboot the switch immediately; the next reboot enters ONIE install mode.
`None` (or omitting `nextBootMode`) leaves the normal boot path unchanged.
This boot-lifecycle setup is rendered before hostname and bootstrap-container
steps, and remains strict: a failure to configure it stops the script.

### Global control kubeconfig

`injectControlKubeconfig: true` is an explicit opt-in to the operator's global
control kubeconfig. The default manager manifest mounts a Secret named
`control-kubeconfig` in the operator namespace at
`/etc/sonic-operator/control-kubeconfig/kubeconfig` and passes that path with
`--bootstrap-control-kubeconfig-file`.

Create the Secret before provisioning a switch that requests injection:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: control-kubeconfig
  namespace: sonic-operator-system
type: Opaque
stringData:
  kubeconfig: |
    # a deliberately restricted control-cluster kubeconfig
```

Containers use `securityContext.runAsUser` and `securityContext.runAsGroup`,
which map to Docker's `--user` option. The generated ZTP script writes a
private credential file per opted-in container, owned by that container's
configured user/group with mode `0600`, bind-mounts it read-only at
`/var/run/sonic-operator/control-kubeconfig`, and sets `KUBECONFIG` to that
path in the opted-in container. `injectControlKubeconfig: true` requires
`securityContext.runAsUser`.

This is a shared bootstrap credential. Use a restricted identity only; do not
mount an administrator kubeconfig. The current ZTP endpoint is HTTP, so this
mechanism is appropriate for controlled lab networks only until credential
delivery is protected by HTTPS and a short-lived bootstrap flow.

## Enrollment

With `--enable-enrollment` (off by default) a switch proves who it is once,
with a single-use join token, and gets a client certificate for a key it
generated itself. The ZTP script carries the token but no Kubernetes
credential. This is the cluster side of the switchlet design
(`docs/design/target-architecture-revised.md`, "Enrollment and switch
identity"). Without the CSR approver Deployment (see
[Approval and switch API access](#approval-and-switch-api-access)) every
enrollment request waits for an operator. The manager with
`--enable-enrollment` refuses to start if its identity can approve
CertificateSigningRequests (update on `certificatesigningrequests/approval`
or `approve` on the `kubernetes.io/kube-apiserver-client` signer), so do not
run it with a cluster-admin kubeconfig.

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: Switch
metadata:
  name: leaf-01
spec:
  macAddress: "aa:bb:cc:00:00:01"
  serialNumber: "ABC1234567"
  provisioningGeneration: 1
  enrollment:
    approval: Manual   # default Automatic
  ztp:
    sourceAddress: "2001:db8:100::11"
```

1. Setting `spec.provisioningGeneration` to a positive value, or increasing
   it, opens a provisioning window (`--provisioning-window`, default 30
   minutes). The manager records the window in the Switch's
   `sonic.k8c.io/provisioning-window` annotation, and the Switch reports it
   in `status.enrollment` and the `ProvisioningWindowOpen` condition. Zero
   leaves the switch out of enrollment. The generation cannot decrease.
2. While the window is open, `GET /ztp` in generated mode issues a random join
   token, stores its SHA-256 in a Secret named after the switch in
   `sonic-enrollment` (bound to `spec.serialNumber`, `spec.macAddress` and the
   window), and writes `/etc/sonic-operator/enrollment/bootstrap.json` on the
   switch (mode `0600`). The bootstrap holds the token, the kube-apiserver URL
   and CA bundle, the enrollment URLs and, if configured, the switchlet
   artifact URL, digest and signing key. Fetching the script again before the
   token is redeemed replaces the token and raises a `JoinTokenReissued`
   event.
3. The switch posts its serial number, MAC address, join token and a PKCS#10
   request for `CN=switch:<name>:<tag>:<provisioningGeneration>,
   O=sonic-operator:switches` to `POST /enroll`; the bootstrap's `username`
   carries the exact CN. `<tag>` is the first 12 hex characters of the
   SHA-256 of the Switch's UID, so a Switch deleted and created again under
   the same name has a different identity. The CN is limited to 64
   characters, so admission rejects an enrolling Switch
   (`spec.provisioningGeneration > 0`) whose name and generation digits have
   more than 43 characters together: at most 42 characters of name for
   generations 1 to 9, 41 for 10 to 99. Switches that do not enroll keep
   the usual name limit. The rule is checked on create and when
   `spec.provisioningGeneration` changes, not on other updates, so a Switch
   created before the rule existed still takes status, label and finalizer
   writes and can be deleted; only enrolling it again is refused. The
   provisioning server checks
   the token, the binding and the request, consumes the token and creates a
   `CertificateSigningRequest` named
   `sonic-enrollment-<name>-g<provisioningGeneration>-<hash>` for the
   `kubernetes.io/kube-apiserver-client` signer with a 30-day lifetime
   (`--enrollment-certificate-lifetime`, from 10 minutes to 30 days; the
   switch's renewals ask for the lifetime of the certificate they replace,
   so a shorter one is meant for exercising rotation, for example in the
   virtual lab. Below 8 hours the kubeadm signer backdates `notBefore` by 5
   minutes without moving `notAfter`, so each renewal of such a certificate
   asks for 5 minutes more than the one before). It can create requests but not approve
   them. The `sonic.k8c.io/enrollment-approval` annotation carries
   `spec.enrollment.approval`.
4. The switch polls `GET /enroll/certificate/<name>` until the certificate is
   issued (`202` pending, `200` issued, `403` denied or failed). The server
   answers only for requests it created itself: an object under that name
   whose `spec.username` is not the provisioning server's (kube-apiserver
   sets it from the creator), or whose request differs from the one the
   token was redeemed for, is never reported as the switch's; the
   redemption is refused with `409` and raises `EnrollmentConflict`.

A token can be redeemed once. Each of the following means that a second
party holds a token of the window. It is refused with `409`, sets the
`EnrollmentConflict` condition on the Switch, raises an event and increments
`sonic_enrollment_conflicts_total`:

- the redeemed token is presented again with a different request;
- a token that a later `GET /ztp` of the same window replaced is presented,
  before or after the window's token was redeemed. The provisioning server
  keeps the hashes of replaced tokens for the rest of the window. If this
  happens before redemption, the window's current token is refused as well,
  so neither party enrolls until a new window opens;
- `GET /ztp` is requested again after the window's token was redeemed;
- the window's token was presented five times with a serial number or MAC
  address that does not match the Switch (each such request is refused with
  `403` and counted in the token Secret, also across reissues). The switch
  knows its own serial number and MAC address, so this means a wrong
  `spec.serialNumber` or `spec.macAddress`, which no retry fixes, or
  someone else holding the token and guessing them. From then on the
  window's token is not redeemed any more, also not with the right
  binding; fix the spec if needed and open a new window. This gives no new
  way to block a switch: whoever holds a token of the window can already do
  that by presenting a replaced or redeemed one.

A switch uses the token of its latest ZTP run, so a plain ZTP retry before
redemption (fetch again, then enroll with the new token) raises no conflict.
Two ZTP runs of the same switch that overlap, or a ZTP rerun after the switch
enrolled, do raise one: the provisioning server cannot tell them from a
second device. Either the switch lost its key or ran ZTP twice, or someone
else tried to enroll in its place; check which device holds the identity and
bump `spec.provisioningGeneration` (or reopen the window) to replace it. Once
redeemed, the window serves no further token, so a captured ZTP script is
useless. A window issues at most 33 tokens. Refused requests are counted in
`sonic_enrollment_rejections_total` by reason; the events they raise on the
Switch are limited to one per minute per Switch and reason, so a client
that floods the endpoint cannot flood the Switch's events.

With `--enable-enrollment`, `GET /ztp` (it issues join tokens),
`POST /enroll` and `GET /enroll/certificate/<name>` are rate limited, per
client address (`--enrollment-rate-per-source`, default 1 request per
second, `--enrollment-rate-per-source-burst`, default bursts of 10) and for
all clients together (`--enrollment-rate-global`, default 50 per second,
`--enrollment-rate-global-burst`, default bursts of 200). A client's
requests to all three count against the same limits. Beyond them the
server answers `429` with `Retry-After` (the seconds until the exceeded
limit admits one more request, at least 1) and counts `RateLimited`. The
per-source limit is per address as the server sees it: switches behind
one source NAT, or behind a proxy that does not preserve their addresses,
share it, so many of them enrolling at once are refused and retry. Raise
the per-source limit and burst for such a network. Without
`--enable-enrollment`, `GET /ztp` is not rate limited. A client address is
tracked only once the global limit let its first request through, and it
stays tracked only through requests that are served: a refused request
takes nothing from the address's own budget and does not keep it tracked.
Served requests are bounded by the global limit, so a client rotating
through many addresses can neither fill the table of tracked addresses nor
keep it full, and cannot lock out switches not seen before; it can only use
up the global budget, which every client shares. With
`--enable-enrollment`, the provisioning HTTP server closes
connections whose request headers take longer than 10 seconds, or whose
request takes longer than 30 seconds to read, and idle keep-alive
connections after 2 minutes. It has no write timeout, because it also
serves ONIE installer images. Without `--enable-enrollment` the server keeps
its earlier settings (no timeouts).

A join token Secret left over from an earlier Switch object of the same
name (owned by a Switch with another UID, waiting for garbage collection or
orphaned) is never reused: the enrollment controller and the provisioning
server delete it, conditional on the version they read, and issue the new
Switch's own (`JoinTokenSecretReplaced` event). A Secret under that name that
the manager did not create is left alone; `GET /ztp` answers `409` and the
Switch gets a `TokenSecretConflict` event until it is removed.

Only a spec change opens a window. The annotation, not status, says which
window was opened for the current spec; a status that reports anything else
(wiped, restored from a backup without status, or written by someone else)
opens and extends nothing. Anyone who can write the Switch can write the
annotation too, so a window it records gets the bounds of a window opened
now: it ends no later than its opening plus `--provisioning-window` (a
longer one is shortened, with a `ProvisioningWindowShortened` event), and
one that opens in the future (more than a minute ahead, the clock skew
allowed between manager replicas) is refused, recorded as closed and raises
a `ProvisioningWindowRefused` event. Lowering `--provisioning-window`
therefore also shortens a window that is open. The manager restores it from the annotation and
raises a `ProvisioningWindowRestored` event. It reconciles a Switch as soon
as `status.enrollment` or the window annotation changes, not only on spec
changes, so the restore is prompt: until it, `GET /ztp` answers `503`,
`POST /enroll` is refused, and the approver denies an enrollment request
it checks in that moment (the switch then needs a new window).

When the annotation does not record a window for the current spec, the
manager looks for one before it opens a new window:

- The Switch's join token Secret. If a token was issued in a window for the
  current spec, that window is recorded again, as it was: a window that is
  spent stays spent, whatever status says, even if the annotation was lost
  (`kubectl replace`, a GitOps apply or a restore that drops it). If the
  annotation records a window for another spec, the Secret counts only if
  its window opened after the recorded one. A Secret of an earlier window
  is left over (its delete failed, or a write from a stale read recreated
  it); changing the spec after the recorded window always opens a new
  window. The manager deletes a join token Secret whose window is not the
  current one on every reconcile, not only when a window opens, and the
  provisioning server stores a token only for the window the Switch
  reports when it writes: if a new window opened meanwhile, it removes
  the Secret it wrote and answers `503`.
- Only if the Switch has no annotation at all: `status.enrollment`, as an
  earlier version wrote it, so that an enrollment in progress across the
  upgrade carries on. Anyone who can write `switches/status` can write this,
  so it is adopted only within the bounds of a window opened now: one that
  opens later than now (beyond the clock skew of a minute) is refused,
  recorded as closed and raises a `ProvisioningWindowRefused` event (set `spec.enrollment.reopenWindow` to
  open a new one); an adopted window ends at its reported expiry or at its
  opening plus `--provisioning-window`, whichever is earlier, so never later
  than now plus `--provisioning-window`.

In both cases the result is written to the annotation, and from then on
status can no longer change it. If there is neither, a new window opens, as
for a new Switch. A Switch whose annotation is lost before a token was ever
issued for its window, and whose status is then wiped or rewritten, can
therefore get one fresh window of `--provisioning-window`; the manager has
no record left to tell it apart from a new Switch. Removing the annotation
needs write access to the Switch itself, which can open a window through
`spec.enrollment.reopenWindow` anyway.

Write access to `switches/status` is security-relevant. Besides the window
report it holds `status.enrolledProvisioningGeneration`, which the per-switch
RBAC controller grants access from: whoever can write it can grant an
identity of the current generation access to the switch's objects (an
identity that holds a certificate only if one was approved), or revoke it.
Grant `switches/status` only to the manager and the CSR approver.

**Known residual risks.** These are not closed by the manager:

- A writer of `switches/status` alone can open one fresh window of
  `--provisioning-window` for a Switch whose window annotation was dropped
  (by someone who can write the Switch) and for which no join token was
  ever issued: with neither annotation nor token Secret, a status-only
  window is adopted within the bounds of a window opened now, and the
  manager cannot tell it from a new Switch. A window for which a token was
  issued, or one the annotation records, can be neither reopened nor
  extended through status.
- A writer of `status.enrolledProvisioningGeneration` can turn a
  certificate that was approved by mistake (for example a `kubectl
  certificate approve` of a request the approver would have denied) into
  API access: the per-switch RBAC controller grants access from that
  field and does not re-check the certificate. The approver itself grants
  only for requests that pass its checks.
- Someone who can write both the Switch (the window annotation) and
  `switches/status` can forge a window of any length. The manager shortens
  it to `--provisioning-window` on its next reconcile, which follows the
  write at once; until then the provisioning server and the approver, which
  do not know the window length, honour it. Whoever can write the Switch
  can open a window through `spec.enrollment.reopenWindow` anyway.
- A compromised CSR approver can write a switch's Lease, `renewTime`
  included, so `SwitchletConnected` cannot be trusted against that
  attacker: it can report a switch as connected that is not.
- A Lease that a switch tampered with before `switch_policy.yaml` was
  applied (a removed per-switch label) is no longer the approver's to
  change; its admission policy refuses the write. The approver leaves it
  alone and the switch keeps update on it. Delete such a Lease; the
  approver creates a new one.
- The manager replicas' clocks must agree within a minute (run NTP on the
  nodes). A window recorded with an opening more than a minute ahead of the
  reconciling replica's clock is refused as a forgery and recorded as
  closed, so a leader whose clock is behind closes a window another
  replica opened a moment ago. The `ProvisioningWindowRefused` event names
  the observed skew; open a new window with `spec.enrollment.reopenWindow`
  once the clocks agree.
- `switch_policy.yaml` takes a switch's name from user names of exactly
  four colon-separated parts, `switch:<name>:<tag>:<generation>`, and
  refuses every other user name in the switch group. The planned container
  identities (`docs/design/container-identities.md`) add a fifth part,
  `switch:<name>:<tag>:<generation>:<container>`; the policy must be
  extended with that work.
- A join token whose binding was guessed wrong five times stops the
  window; someone who holds the token can use that to delay enrollment
  until a new window opens, as they already could by presenting a
  replaced token.

**`GET /ztp` when no token can be issued.** Once the window will issue no
further token (it closed, its token was redeemed, or it ran out of
reissues), the generated script is served without the enrollment bootstrap
instead of being withheld: the rest of the script (hostname, containers,
next boot mode) still applies, the script logs `sonic-operator: no
enrollment bootstrap: <reason>`, and the response carries
`X-Sonic-Enrollment: WindowClosed`, `AlreadyRedeemed` or `TooManyTokens`. An
existing bootstrap and key on the switch are left alone. A fetch after
redemption while the window is open still raises `EnrollmentConflict`: it
is how an attacker who won the race is noticed. A closed window raises a
`JoinTokenRefused` event that says how to open a new one; after that, rerun
ZTP on the switch. Before the window for the current spec has opened (just
after the Switch was created or its generation bumped), `GET /ztp` answers
`503` so that the switch retries. A script that carries the control
kubeconfig (`injectControlKubeconfig`) is still refused while no token can
be issued; for a closed window it is refused with `403`, and the
`JoinTokenRefused` event says so instead of saying the script was served.

To re-enroll after the certificate expired, without an ONIE reinstall, set
`spec.enrollment.reopenWindow` to a new value (for example a timestamp). This
opens a new window for the same generation and identity. Then run ZTP on the
switch again while the window is open: it fetches the new window's token and
rewrites the bootstrap, and the switch enrolls with its existing key. The
token in the old bootstrap belongs to the earlier window and is refused; the
switchlet does not fetch a new one by itself (`docs/usage/switchlet.md`).

Enrollment flags:

- `--enable-enrollment`: run the provisioning window controller and the
  enrollment endpoint. Requires `--ztp-mode=generated`.
- `--enrollment-namespace`: namespace of the join token Secrets (default
  `sonic-enrollment`). `kubectl apply -k config/enrollment` creates it and the
  manager's Role there.
- `--provisioning-window`: window length (default `30m`).
- `--enrollment-apiserver-url` (required): kube-apiserver `https` URL as
  switches reach it.
- `--enrollment-apiserver-ca-file`: CA bundle for that URL; defaults to the CA
  of the manager's own connection.
- `--enrollment-server-url`: provisioning server URL as switches reach it;
  defaults to the scheme and host of the ZTP request.
- `--switchlet-artifact-url`, `--switchlet-artifact-digest`,
  `--switchlet-artifact-signing-key-file`: the switchlet artifact written into
  the bootstrap. A digest (`sha256:<hex>`) is required when any of them is set.
- `--enable-csr-approver`: run the process as the CSR approver and nothing
  else; see below. It is a separate Deployment (`config/switch-access`), not
  a flag of the manager that runs enrollment.
- `--csr-approver-enrollment-requester`: user name of the provisioning
  server, the only accepted creator of enrollment requests. Required with
  `--enable-csr-approver`.
- `--enrollment-rate-per-source`, `--enrollment-rate-per-source-burst`,
  `--enrollment-rate-global`, `--enrollment-rate-global-burst`: the rate
  limits of `GET /ztp` and the enrollment endpoints (defaults 1/s, 10,
  50/s, 200); see above.

The provisioning network is still trusted on first use: an attacker on it
during an open window can race the switch. Keep windows short, use
`approval: Manual` where the network is not trusted, and serve over HTTPS
where ONIE supports it. Generated mode and `injectControlKubeconfig` keep
working unchanged; a switch that also injects the control kubeconfig still
receives that credential.

### Approval and switch API access

The CSR approver approves switch certificates and writes the RBAC that
scopes each switch to its own objects. Whoever can both create and approve
client certificate requests can get any identity except `system:masters`
signed, so the approver runs in a process of its own, under an identity of
its own, and the provisioning server (which creates requests for
unauthenticated callers) cannot approve. Apply `config/switch-access` after
`config/switchconfig` and `config/enrollment`, and set its image like the
manager's:

```sh
(cd config/switch-access && kustomize edit set image controller=<image>)
kubectl apply -k config/switch-access
```

It holds:

- the `sonic-operator-csr-approver` ServiceAccount and Deployment, which runs
  the manager image with `--enable-csr-approver` (off by default) and
  `--csr-approver-enrollment-requester=system:serviceaccount:sonic-operator-system:sonic-operator-controller-manager`;
- the approver's ClusterRole (list, watch, delete and approve CSRs of the
  `kubernetes.io/kube-apiserver-client` signer, read Switches and write their
  status, write and list the per-switch ClusterRoles and
  ClusterRoleBindings, events), its Role in `sonic-switches` for the
  per-switch Roles, RoleBindings and Lease, read access to join token Secrets in
  `sonic-enrollment`, and its leader election Role. None of it can create
  CSRs;
- the admission policy that admits the approver's writes of ClusterRoles,
  ClusterRoleBindings, Roles, RoleBindings and Leases only in the shape of
  the per-switch objects (see "Per-switch RBAC" below; needs Kubernetes
  1.30 or later);
- the switch group's `create` on CSRs for renewal, the admission policies
  that confine what a switch may write (only its own renewal request, and on
  its Lease only what the switchlet writes; see "Per-switch RBAC" below),
  and the flow schema and priority level for switches.

The manager's ServiceAccount keeps only `create` and `get` on CSRs and writes
no RBAC. `internal/enrollment`'s `TestManagerCannotApproveCertificates` reads
every shipped manifest and fails if any identity can both create and approve.

The split is also enforced at start, without an override: with
`--enable-csr-approver` the binary runs only the approver and the per-switch
RBAC controller, and refuses to start together with `--enable-enrollment`,
`--http-server-address` or any other controller flag, without
`--csr-approver-enrollment-requester`, when its own user name is the
provisioning server's, or when its identity can create CSRs. The manager
with `--enable-enrollment` refuses to start when its identity can approve.

**Enrollment requests** are approved when all of these hold; otherwise they
are denied (and kept, so `GET /enroll/certificate/<name>` reports `Denied`):

- the requester is the provisioning server (`--csr-approver-enrollment-requester`);
- the request is exactly the one the current window's join token was
  redeemed for, and was created while that window was open;
- the subject is `CN=switch:<name>:<tag>:<provisioningGeneration>,
  O=sonic-operator:switches` for the current Switch object (`<tag>` from its
  UID) at its current generation, with no
  SANs or extensions, client authentication only, and at most 30 days. The
  raw subject must be exactly these two single-valued attributes, one CN and
  one O, in either order; any other subject attribute (also one Go's parser
  does not know), a second CN or O, a multi-valued RDN, or a CSR attribute
  other than `extensionRequest` (such as `challengePassword`) is refused.
  Renewals are checked the same way.

With `spec.enrollment.approval: Manual` a request that passes these checks
waits for an operator (`kubectl certificate approve <name>`). Before
approving, the approver sets `status.enrolledProvisioningGeneration` and
writes the switch's Lease, Role and RoleBinding in `sonic-switches`, so the
new certificate works at once; if writing the RBAC fails, it takes the
generation back and leaves the request pending to try again, and raises an
`EnrollmentAccessFailed` warning on the Switch with the cause (at most once
every 5 minutes per Switch while the failure persists). Until the request is
approved, `status.pendingEnrollmentGrant` names it and the generation
recorded before; if the approver stops in between and the request is denied
when it is checked again (its window was replaced meanwhile, for example),
or if someone else denies it, the signer fails it or it is deleted before
a certificate was issued for it, the approver sets
`status.enrolledProvisioningGeneration` back, removes the access it wrote for
it and raises an `EnrollmentGrantWithdrawn` warning, so the Switch never shows
a generation for which no certificate was issued. Only a request that still
holds the marker can be taken back this way. An approval alone does not count:
a request that holds the marker and is then failed by the signer, or deleted
before the signer issued its certificate, is taken back the same way. In the
usual flow, though, the approver removes the marker as soon as it has approved
the request; a request that the signer fails, or that is deleted without a
certificate, after that keeps its generation and access (stale state: a
binding for an identity that has no certificate, never extra access) until the
switch's next enrollment or a bump of `spec.provisioningGeneration`. Only a
request whose approval landed while the approver was stopped, before it
removed the marker, is taken back after a failure or deletion.
A request for which a certificate was issued, or that is approved and still
waits for the signer, never has its access taken back; only the marker is
removed, and so is the marker of another request of the same generation, whose
denial would otherwise take back the access that certificate uses. Before it
takes a generation back, the approver also checks without its cache that no
other request of the switch's identity at that generation has, or may still
get, a certificate; if one does, only the marker is removed. The switch's
renewal request `sonic-switch-renewal-<name>` from that identity counts as
well, in any state: kube-apiserver sets its requester from the switch's
client certificate, so it shows that a certificate of the generation is in
use even after kube's CSR cleaner removed the issued enrollment request (an
hour after issuing), as after an outage of the approver of more than an
hour. This relies on only the switch's client certificate (or a cluster
admin impersonating it) being able to authenticate as a user `switch:*`
in the group `sonic-operator:switches`. An OIDC or webhook authenticator
configured without a username prefix could issue such a user name to
someone else, whose renewal request would then keep a withdrawn generation
enrolled; prefix the user names of such authenticators. If the cleaner
removed the renewal request too, nothing shows the
certificate any more and the generation is taken back: the switch's
certificate loses its access until the switch enrolls again. A request can also be approved and issued between that check
and the status write that takes the generation back: the approver checks
again after the write and, before it removes any access, records the
generation again if such a request shows up, raising an
`EnrollmentGrantRestored` event. If this second check fails (kube-apiserver
unavailable, for example), it is retried for a few seconds; if it still
fails, the withdrawal stands and an `EnrollmentGrantRecheckFailed` warning
says so: if the switch uses a certificate of that generation, reopen its
enrollment window (`spec.enrollment.reopenWindow`) so that it enrolls
again. One approved after the second
check is granted by its own reconcile, which records the generation and
writes the access again; the switch access controller may remove the access
for that moment in between. The opposite case is kept on purpose: when
another request of the generation is approved but the signer has not issued
it yet, the generation stays and only the marker goes; if the signer then
fails that request, the generation stays enrolled with a Role and
RoleBinding that no certificate uses (stale state, never extra access, as
above) until the switch's next enrollment or a bump of
`spec.provisioningGeneration`. Only the
request's `Subject.CommonName` counts as the identity it asks for, as for
kube-apiserver. When a later request of the generation is granted while the
marker names a request that no longer exists, the marker is removed rather
than moved, because a certificate may have been issued for the deleted
request, and an `EnrollmentGrantMarkerCleared` warning is raised on the
Switch: the generation then stays enrolled even if the later request is
denied. Bump `spec.provisioningGeneration` if the deleted request never got a
certificate. The approver learns of a deletion from its watch, so a request
deleted while the approver is not running leaves the marker and the
generation in place until the switch's next enrollment.
An operator's
approval is followed by the same RBAC only if the request passes the same
checks. A pending request is checked again whenever its Switch's spec or
annotations change, so bumping `spec.provisioningGeneration`, reopening the
window or deleting the Switch denies a request still waiting for an
operator at once.

**Per-switch RBAC.** Every switch identity
`switch:<name>:<tag>:<provisioningGeneration>` gets its own Role and
RoleBinding in `sonic-switches`, both named
`sonic-switch:<name>:<tag>:<provisioningGeneration>`, and its own
ClusterRole and ClusterRoleBinding for its renewal request (below). The
names change with the identity: a role, once its identity is revoked, is
never written again under another generation, so a binding of whatever name
someone made to it (`kubectl create rolebinding debug --role=sonic-switch:...`)
grants nothing from then on; such a binding is reported (below). Every rule is restricted by `resourceNames` to the switch's
name:

| Resource | Verbs |
| --- | --- |
| `switchconfigs` | get, list, watch |
| `switchconfigs/status` | get, update, patch |
| `secrets` | get, list, watch |
| `leases` | get, update |
| `switchcommands` | get, list, watch |
| `switchcommands/status` | get, update, patch |

`list` and `watch` work only with the field selector `metadata.name=<name>`.
The approver creates the Lease, because `create` cannot be restricted by name.
A Lease left by an earlier Switch of the same name is handed over to the new
Switch: the approver replaces its owner and clears its holder record and
all metadata the earlier switch or anyone else could have added: its
annotations (among them the `sonic.k8c.io/client-certificate-not-after` the
earlier switchlet wrote), finalizers and labels other than the per-switch
ones. A Lease that garbage collection had already deleted, and that only a
finalizer kept, is released and created anew. Nothing written to the Lease
can stop the hand-over. Every other write of the approver resets the
metadata the same way, so an annotation (`kubectl annotate`, the
last-applied-configuration of `kubectl apply`), a label or a finalizer on a
per-switch object is removed with the next drift repair (every 10 minutes)
instead of blocking it. Drift repair is one pass over all switches: it lists
the Roles and RoleBindings in `sonic-switches`, the ClusterRoles and
ClusterRoleBindings and the Switches once, from kube-apiserver, and
reconciles only the switches whose access differs from what a reconcile
would leave (an object changed, missing or extra, the Lease's metadata, or
the condition `AccessRevocationIncomplete` set), and the switches whose
Switch is gone. A grant or revocation itself, on a change of the Switch or
of its enrollment, still lists the four kinds when it runs, so that it
misses no object written just before. On the Lease of the current Switch the one
annotation the switchlet writes, `sonic.k8c.io/client-certificate-not-after`,
is kept as it is; every other annotation is drift.

Revocation (a bump of `spec.provisioningGeneration`, or the Switch deleted)
removes the RoleBindings and ClusterRoleBindings of every identity of the
switch, then their Roles and ClusterRoles, and tries every step whatever
happened in the others: the access ends as soon as either half of a grant
is gone. It finds them by name, whatever their labels: it lists the Roles
and RoleBindings in `sonic-switches` and the ClusterRoles and
ClusterRoleBindings of the cluster (roles as metadata only, read from
kube-apiserver, not from a cache) and takes every one whose name starts
with `sonic-switch:<name>:` or `sonic-switch-renewal:<name>:` (any identity,
any generation, any earlier Switch of the same name, also a name whose
generation or tag does not parse), and those an earlier release wrote
under the fixed names `<name>` and `sonic-switch-renewal-<name>` (below).
It also takes every binding, of any name, whose `roleRef` names one of
these roles or that binds a user `switch:<name>:...`. Each object is
deleted first, which needs only its per-switch labels. If someone else's
finalizer holds it (an audit or GitOps tool, for example), the approver then
releases it: an update that removes the finalizers and changes nothing
else, which removes the object. Its admission policy admits that update of
any object that still carries the per-switch labels and is being deleted,
whatever else was added to it (a second subject, other rules, annotations,
a foreign or no owner reference after `kubectl delete switch
--cascade=orphan`, another `roleRef`), and RBAC does not check a write that
changes only finalizers against the role a binding refers to, so it works
even if that role is already gone or grants what the approver does not
hold. The limits:

- An object whose per-switch labels someone removed (a GitOps tool that
  re-labels what it adopts) is deleted if it is still the switch's: owned
  by the Switch, or a binding whose every subject is a user
  `switch:<name>:...`. The policy admits that delete and no update, so if a
  finalizer holds it, it stays.
- A binding under another name (`kubectl create rolebinding debug
  --role=sonic-switch:...`, or one that binds a switch identity to some
  other role) is not the approver's to delete: its policy admits deletes
  only under the switch's names. It is reported until an administrator
  removes it. Bound to a role of a revoked identity it grants nothing once
  that role is deleted; bound to another role it keeps whatever that role
  grants, which only an administrator can take away.
- Another switch's own binding (with that switch's per-switch labels, at a
  name of its access) to which someone added an identity of this switch is
  not deleted: that would take the other switch's access away until its
  next reconcile. The approver rewrites it to bind only the identity its
  name stands for, which its policy admits, so the other switch keeps its
  access and the added identities lose theirs. If the binding does not bind
  that identity, or the policy refuses the update (someone also changed its
  labels, annotations, finalizers or owner), the binding is deleted instead,
  and the other switch's next reconcile writes it again. Either way a
  warning event with reason `AccessRevocationIncomplete` on the revoked
  Switch (or, if it is gone, on the other Switch) names the binding and
  what was done: someone bound a switch identity to another switch's
  access.

Whatever is left among these objects that binds an identity of the switch,
or that such a binding refers to, and every binding of another name that
refers to a role of the switch, is reported: the Switch shows the
condition `AccessRevocationIncomplete` with the reason
`AccessRevocationIncomplete`, naming the objects, with an event of the same
reason on the Switch and on each object when it is first found in that
state (not again on every retry), and the approver retries. A temporary
error (a conflict, a timeout) is retried without a condition or event.
Remove the finalizer, or the object, to let it go; the condition is removed
with the next reconcile.

While such an object of an earlier identity is left under one of the
switch's names, the next enrollment of the switch (a new generation, or a
new Switch of the same name) does not write the new identity's access
either: the enrollment request is not approved, the condition (reason
`AccessGrantBlocked`) names the object, and the grant goes ahead once it is
gone. A binding under another name that refers to a role of an earlier
identity does not hold the grant up: the access is written and the
condition (reason `AccessRevocationIncomplete`) stays until the binding is
removed. One that refers to a role of the identity being granted does:
writing that role would give the binding's subjects its permissions, for
example after the switch's enrollment was taken back and it enrolls again
at the same generation. The grant also refuses to take over an object that is not the
switch's at one of the new identity's own names, a Role or binding someone
created there without the per-switch labels and owner: it writes nothing
while it is there, and the condition (reason `AccessGrantBlocked`) and an
event name it. A binding of the switch at that name that binds more than
the current identity is removed before its Role is written or changed (and
the binding is checked again right before that write); if the Role needs
no change, the binding is repaired in place instead, its subjects reset to
the current identity, which only takes access away.

A grant the CSR approver attempts for an enrollment request and that such
an object refuses is reported on the Switch by the approver at once (the
condition with reason `AccessGrantBlocked`), and it takes the recorded
generation back. The switch access controller then sees a switch that is
not enrolled; while it revokes, it also looks at the names of the switch's
current identity and keeps the condition while an object there, or a
binding that refers to a role there, is not the switch's. It removes the
condition once that object is gone, and the enrollment request is approved
on its next check.

The switch access controller and the CSR approver run in the same process
and write a switch's access one at a time, each grant or revocation within
two minutes; a grant reads the Switch again first and is refused if its
identity was revoked in the meantime.

**Upgrading from a release that named the per-switch objects after the
switch.** Earlier releases wrote the Role and RoleBinding `<name>` and the
ClusterRole and ClusterRoleBinding `sonic-switch-renewal-<name>`, the same
for every identity. The approver no longer writes these names at all (its
policy admits only their deletion and release). On its first reconcile of
each switch after the upgrade it removes the old ones, released from
finalizers as above, and then writes the per-identity objects of the
enrolled identity; a request the switch makes in between is refused and
retried. A switch that is not enrolled loses them with revocation. If an
old object is left that needs an operator, the new objects are not written
until it is gone, as for any earlier identity, and the condition names it.
Until the switch has moved, a renewal is approved on the old RoleBinding if
it binds exactly the renewing identity. A binding of another name that refers to an
old Role grants nothing once that Role is removed, because it is never
written again.

The old names are not unique to the switch: `<name>` is any name in
`sonic-switches`. An object under them counts as the switch's only if it, or
the role a binding there refers to, carries the per-switch labels or an
owner reference to a Switch of that name, or if it binds an identity of the
switch. A binding that binds no identity of the switch, under `<name>` or
any other name, whose role `<name>` (or `sonic-switch-renewal-<name>`)
carries neither is left alone and does not hold up the grant, but it is
reported (condition `AccessRevocationIncomplete`, reason
`AccessRevocationIncomplete`, naming the binding) for as long as that role
exists: it may be the switch's old access whose labels and owner reference
someone removed, which still gives its subjects what the old role grants,
or objects of someone else's that happen to have the switch's name. Check
them, and delete them if they are left over.

The switch's own writes are confined by two more ValidatingAdmissionPolicies
in `config/switch-access/switch_policy.yaml`, for the group
`sonic-operator:switches`, failing closed:

- `sonic-operator-switch-lease`: on its Lease a switch may change only what
  the switchlet writes: `spec.holderIdentity` (its own user name only),
  `spec.acquireTime`, `spec.leaseDurationSeconds`, `spec.renewTime` and the
  annotation `sonic.k8c.io/client-certificate-not-after`. Labels,
  finalizers, owner references, other annotations and the other spec fields
  stay as they are.
- `sonic-operator-switch-csr`: a switch may create only its own renewal
  request, `sonic-switch-renewal-<name>` for the user
  `switch:<name>:<tag>:<generation>`, and only for the
  `kubernetes.io/kube-apiserver-client` signer. RBAC grants the whole group
  `create` on any name; without the policy a compromised switch could
  create another switch's renewal request again and again, and although
  the approver deletes it, the other switch's renewal fails with
  `AlreadyExists` meanwhile.

CSRs are cluster-scoped, so the switch's renewal request is read through a
ClusterRole and ClusterRoleBinding per switch identity, both named
`sonic-switch-renewal:<name>:<tag>:<provisioningGeneration>`, that grant
`get, list, watch, delete` on `certificatesigningrequests` with
`resourceNames: [sonic-switch-renewal-<name>]` and nothing else. The
approver writes and revokes them together with the Role and RoleBinding;
for that it holds `get, list, create, update, delete` on ClusterRoles and
ClusterRoleBindings, and on Roles and RoleBindings in `sonic-switches`
(`list` finds the objects of every identity of a switch by name, and the
bindings that refer to them), and
no `bind` or
`escalate`, so it can grant only what it holds itself. RBAC cannot restrict
`create` by name, so on its own this would let a compromised approver bind
its own ClusterRole, which approves CSRs, to an identity that can create
them (the switch group or the manager); bind its own Role in
`sonic-switches`, which reads every Secret there, to the switch group;
write a switch Role that grants everything it holds; create ClusterRoles
with labels an aggregating ClusterRole selects; or delete any ClusterRole,
ClusterRoleBinding, Role or RoleBinding it can reach, its own included.
The ValidatingAdmissionPolicy `sonic-operator-csr-approver-rbac`
(`config/switch-access/approver_rbac_policy.yaml`, Kubernetes 1.30 or
later) prevents that. For the approver's ServiceAccount it admits creates,
updates and deletes of ClusterRoles, ClusterRoleBindings, Roles and
RoleBindings, and creates and updates of Leases in `sonic-switches`, only
in exactly the shape the controller writes:

- every object carries exactly the labels `sonic.k8c.io/switch=<name>`,
  `app.kubernetes.io/component=switch-access` and
  `app.kubernetes.io/managed-by=sonic-operator`, no annotations, no
  finalizers, and a single owner reference, to the controlling Switch
  `<name>`. The one exception: an update of a Lease may keep the
  switchlet's annotation `sonic.k8c.io/client-certificate-not-after` with
  exactly the value it has; the approver can neither add nor change it;
- Roles and RoleBindings are named `sonic-switch:<name>:<tag>:<generation>`,
  ClusterRoles and ClusterRoleBindings
  `sonic-switch-renewal:<name>:<tag>:<generation>` (`<tag>` twelve hex
  digits, `<generation>` a positive number no larger than the largest
  int64, 9223372036854775807), Leases `<name>`. A switch name has no
  colon, so a name stands for exactly one switch and one identity. A delete
  or release of an object that carries the per-switch labels needs only the
  prefix `sonic-switch:<name>:` (`sonic-switch-renewal:<name>:`), so that an
  object of the switch under a name that does not parse is revoked with it;
- a ClusterRole has exactly the renewal rule above, a Role exactly the six
  rules in the table, each restricted to the switch's own objects;
- a binding binds the role of its own name to exactly one subject, the user
  its name stands for, `switch:<name>:<tag>:<generation>`;
- under the names of earlier releases (`<name>`,
  `sonic-switch-renewal-<name>`) the approver may only delete and release,
  never create or rewrite;
- an update or a delete is admitted only for an object that already
  carries the per-switch labels of its name. The one exception is a delete,
  without the labels, of a ClusterRole, ClusterRoleBinding, Role or
  RoleBinding named after a switch that has an owner reference to the
  Switch of that name or is a binding whose every subject is a user
  `switch:<name>:...`, under a valid per-identity or legacy name: a delete
  confers nothing, and this admits deleting
  only what the Switch owns or what grants that switch's identities, not
  the approver's own grants, other objects in `sonic-switches` or any
  cluster-wide object outside the per-switch names;
- the other exception is the release of an object being deleted: an update
  that leaves an object that carries the per-switch labels, and whose
  deletion has begun, without finalizers is admitted whatever else it
  carries. kube-apiserver removes the object with that update, so it can
  only finish a deletion the approver may make anyway.

It fails closed. What it does not enforce: the approver can delete the
per-switch objects of every switch, which is its job (revoking a switch's
access deletes them). It does not check the UID in the owner reference or
a Lease's spec, nor the tag in a name against the Switch's UID, and it
checks that a RoleBinding binds the Role of its own name, not what that
Role grants: a Role of a per-switch name that someone else created in
`sonic-switches` could be bound to that name's identity, so keep no other
Roles there. The controller itself never takes such a Role over (see
`AccessGrantBlocked` above).
The `SwitchCommand` rules are written already; they grant nothing until
that kind is served.

**Renewals.** Every request from the group `sonic-operator:switches` is a
renewal. The switch creates it with its current certificate under its fixed
name `sonic-switch-renewal-<name>` (the bootstrap's
`renewalCertificateSigningRequest`), reads it back to collect the issued
certificate from `status.certificate`, and deletes it before it renews
again. It is approved only if it has that name, the requester asks for its own identity
(CN equal to its user name, O exactly `sonic-operator:switches`), the
Switch object it was issued for still exists (same UID tag), is still at
that generation and enrolled, and the identity's RoleBinding still
binds it. Anything else is denied and deleted at once.

**Requests from anyone else.** A request for the
`kubernetes.io/kube-apiserver-client` signer from anyone but the
provisioning server (with the enrollment label) or a switch, that asks for
a switch identity (any CN starting with `switch:`) or a switch group (any O
starting with `sonic-operator:`), is denied and deleted at once, with a
`ForeignSwitchIdentityDenied` event on the Switch it names. Left pending, it
would grant a switch's access with one mistaken `kubectl certificate
approve`. Renewal names (`sonic-switch-renewal-*`) are reserved for
switches: a request under one from anyone else is deleted whatever its
signer, so it cannot block a switch's renewal. Enrollment requests are
named `sonic-enrollment-*`, outside the renewal names, so no Switch name
(also not `renewal-<x>`) makes the provisioning server's request look like
a renewal.

**Revocation.** Bumping `spec.provisioningGeneration` or deleting the Switch
deletes the identity's RoleBinding and Role. Every new request of the old identity, and every
write, is denied from then on, and an identity of an earlier generation, or
of a deleted Switch whose name is used again, never regains access: the
identity carries a tag of the Switch object's UID, and a re-created Switch
gets a new UID. Watches the switch opened before stay open until they end
(30 to 60 minutes with kube-apiserver defaults, longer if the client asks
for it), so a revoked switch can still see changes to its objects for that
time; see `docs/design/spikes/k8s-mechanics.md`, Q4. Deleting the RoleBinding
by hand does not revoke: the approver restores it while the switch is
enrolled.

**Flow schema.** All requests from `sonic-operator:switches`, including
revoked switches, go to the `sonic-operator-switches` priority level
(`ByUser`, queued, no lending or borrowing). Size
`nominalConcurrencyShares` for your switch count on the target cluster.

## ONIE
- Files are served from the installer directory at HTTP root (`/`).
- This supports ONIE discovery workflows for delivering SONiC or other OS installers.
