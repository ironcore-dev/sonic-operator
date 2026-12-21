# Switch agent

The switch agent runs on the switch and exposes device, interface and
configuration operations over gRPC. The controller manager connects to the
agent to observe device state and, when writes are enabled, to apply
configuration.

## Binaries

- `cmd/agent/main.go`: gRPC server deployed on the switch.
- `cmd/agent_cli/main.go`: CLI client for the agent API, useful for diagnostics.

## Capabilities

- Get device info (MAC address, HWSKU, SONiC OS version).
- List ports and interfaces.
- Get interface state and set interface admin state.
- Get neighbor info, when available.
- Observe and, when enabled, configure VLANs, port breakout, network resources,
  FRR mode migration, ACL/QoS and redundancy features. See the respective
  usage pages.

The agent uses SONiC Redis (CONFIG_DB, APPL_DB, STATE_DB, ASIC_DB) and the
kernel (netlink) as its data sources for switch state. The agent image holds
only the two agent binaries: no shell, no `ip`, no `docker`, no `python3`.
Checks that must look into a SONiC container need [container
access](#sonic-container-access).

## Flags

| Flag | Default | Description |
| --- | --- | --- |
| `--port` | `50051` | gRPC server port. |
| `--bind-address` | `127.0.0.1` | gRPC server bind address. |
| `--redis-addr` | `127.0.0.1:6379` | SONiC Redis address. |
| `--tls-cert-file` | | Required PEM server certificate file. |
| `--tls-key-file` | | Required PEM server private key file. |
| `--tls-client-ca-file` | | Required PEM CA bundle trusted to issue client certificates. |
| `--write-ceiling` | unset | Local write ceiling, fixed on the switch: `observe-only`, or a comma-separated list of table groups (see [Local write ceiling](#local-write-ceiling)). Unset: the deprecated flags below apply, which default to observe-only. |
| `--read-only` | `true` | Deprecated; use `--write-ceiling`. Serve only read RPCs; writes, streaming and unknown RPCs are rejected. |
| `--allow-authoritative-vlans` | `false` | Deprecated; ceiling group `authoritative-vlans`. |
| `--vlan-authority-journal-dir` | | Persistent, root-only VLAN authority journal directory. Required for authoritative writes. |
| `--allow-breakout` | `false` | Deprecated; ceiling group `breakout`. |
| `--breakout-journal-dir` | | Private, persistent, absolute breakout journal directory. Required for breakout writes. |
| `--allow-network-config` | `false` | Deprecated; ceiling group `network`. |
| `--allow-frr-migration` | `false` | Deprecated; ceiling group `frr-migration`. |
| `--allow-traffic-policy` | `false` | Deprecated; ceiling group `traffic-policy`. |
| `--allow-redundancy` | `false` | Deprecated; ceiling group `redundancy`. |
| `--allow-host-config` | `false` | Deprecated; ceiling group `host`. |
| `--allow-artifacts` | `false` | Deprecated; ceiling group `artifacts`. |
| `--network-journal-dir` | | Private, persistent, absolute network journal directory. Required for network writes and for all cooperating writers after first use. |
| `--switchconfig-transactions` | `false` | Apply SwitchConfig generations through the transaction engine (see below). Requires `--transaction-journal-dir` and `--network-journal-dir`. |
| `--transaction-journal-dir` | | Private (0700), persistent, absolute transaction journal directory, separate from the other journals. Required with `--switchconfig-transactions`. Must be the directory the installed rollback watchdog watches: `/host/sonic-operator-transaction-journal` with the fleet layout `FleetHostV2` (see [The fleet layouts](#the-fleet-layouts)). |
| `--transaction-deadline` | `60s` | Commit-confirm deadline of a SwitchConfig generation, on the boot-relative clock. |
| `--allow-transactions-without-watchdog` | `false` | Apply SwitchConfig generations although the independent rollback watchdog is not running. Lab use only: a crashed or hung agent then cannot roll back. |
| `--transaction-confirm-settle` | `5s` | How long after verification a confirmation is refused as too early. Capped at half the confirm window (a quarter of the deadline). |
| `--sonic-container-socket` | unset | Docker Engine API socket of the switch, for example `/var/run/docker.sock`, mounted into the agent container. Turns on [SONiC container access](#sonic-container-access). Unset: writes of the kinds that need it are refused. |
| `--host-unit-dir` | unset | Directory of the [host units](#host-units)' files, mounted into the agent container, for example `/var/lib/sonic-operator-host-units`. Set: the switch's programs the image lacks run on the host as systemd transient units. Unset: management and system changes are refused in the published image. |
| `--host-unit-host-dir` | `--host-unit-dir` | The host unit directory as the host sees it, when the agent container mounts it at another path. |
| `--switchconfig-ownership-file` | | Private, absolute path of the local ownership record (see [Ownership and deletes](#ownership-and-deletes)). Requires `--switchconfig-transactions`. Unset: the agent never deletes. |

The agent requires mTLS. The controller connects using the
`SONIC_AGENT_TLS_CERT_FILE`, `SONIC_AGENT_TLS_KEY_FILE`,
`SONIC_AGENT_TLS_CA_FILE` and optional `SONIC_AGENT_TLS_SERVER_NAME` settings.

Keep journal directories across agent restarts. They are used to recover
interrupted operations and to track ownership; never delete them to force
recovery.

## SONiC container access

Most checks read Redis and the kernel. Some kinds can only be checked inside a
SONiC container, for example in FRR (`vtysh` in `bgp`), in `iccpd` or in
`swss`. For those the agent uses the Docker Engine API, and only when it is
started with `--sonic-container-socket` and the socket is mounted:

```bash
docker run ... -v /var/run/docker.sock:/var/run/docker.sock \
  <agent image> ... -sonic-container-socket /var/run/docker.sock
```

Access to the Docker socket is root on the switch, so it is off by default.
The agent checks the socket at start and does not start if it does not
answer. It runs only fixed, read-only commands in the containers; nothing
from a request reaches a command.

Without container access these kinds are not available. The agent says so in
its log at start. A write of one of them is refused before anything is
written, with a message that names what the check needs and
`--sonic-container-socket`, also when its own preflight needs no container (a
`StaticRoute`, a `BGPPeer` created administratively down, `BGP` fields already
in CONFIG_DB, a `DHCPRelay`): written without its checks it would be reported
only as not verified, and a generation with it confirmed and saved. A
generation with such a kind therefore fails and rolls back. Recovery of a
pending write, a transaction's resave of an entry it already wrote, and the
reads are not refused. Such an entry is reported with a message that starts
with `kept unverified`: an agent from before this refusal may have written it
without a check, and a resave saves it again as it is, still unchecked. Turn
on container access to check it. The agent never waits for container access.

| Kind | Needs the container for |
| --- | --- |
| `StaticRoute` | FRR route state: protocol, distance, tag, active next hop (`bgp`) |
| `BGP`, `BGPPeer` | FRR configuration, daemons and sessions (`bgp`); traditional mode also renders and hashes its templates there |
| `FRRMigration` | FRR configuration, daemons, routes and rendered startup files (`bgp`) |
| `DHCPRelay` | relay processes and rendered configuration (`dhcp_relay`) |
| `MLAG` | `iccpd`/`mclagsyncd` release and session state (`iccpd`) |
| `EVPN`, `EVPNPeer`, `VXLANTunnel`, `VLANVNI` | FRR release and EVPN configuration (`bgp`, `swss`) |
| `Scheduler` | release check of `orchagent` (`swss`) |
| `BufferPool`, `BufferProfile`, `BufferPG`, `BufferQueue` | release check of `orchagent` and `buffermgrd` (`swss`) |

The kinds that a generation rolls back when they are not in effect (`VRF`,
`L3Interface` including loopbacks, `PortChannel`, `VLAN`) and `Port` need no
container access:

- addresses, links and routes come from the kernel over netlink;
- a `PortChannel`'s LACP runner comes from `STATE_DB` `LAG_TABLE`, which
  `tlm_teamd` in the `teamd` container fills from teamd's state. teamd does
  not report `min_links` there. SONiC applies it only when it creates the LAG,
  so a LAG the generation creates has it. With container access the agent also
  reads it from teamd's configuration. Without it, an existing LAG that the
  agent did not create is not adopted, because its `min_links` in CONFIG_DB
  may not be what teamd runs.

Restarting the DHCP relay (`DHCPRelay`) and `bgp` (FRR migration) goes to
systemd over the system D-Bus, which the agent already uses to save the
configuration. So does every `systemctl` the agent needed before: unit states,
unit properties (the recovery units, `interfaces-config.service`), restarts
and `daemon-reload`. The management interface's addresses, routes and rules
are read over netlink, and its gateway check is an ICMP echo from a socket
bound to `eth0`. `ShowBGPSummary` and `ShowIPRoute` run `vtysh` in `bgp`
through the Docker Engine API when container access is on. With container
access the SNMP container is inspected, read and started through the API.

## Host units

Management and system configuration, and traditional BGP's check of the
host's activation inputs, need the switch's own programs, which the
published image does not have: `sonic-cfggen` (CONFIG_DB and template
rendering), `python3` (the daemon probe, the traditional BGP check),
`chronyd -p`, `chronyc` or `ntpq`, and the `ip` writes of `eth0`. Started
with `--host-unit-dir`, the agent runs them on the host as systemd transient
units over the system D-Bus it already uses:

```bash
docker run ... -v /var/lib/sonic-operator-host-units:/var/lib/sonic-operator-host-units:rw \
  <agent image> ... -host-unit-dir /var/lib/sonic-operator-host-units
```

- Only fixed programs at fixed absolute paths run, each with argv built in
  the agent; nothing from a request reaches a command. Any other argv is
  refused before a unit starts.
- Each unit is a `oneshot` service named `sonic-operator-host-<program>-<random>`,
  collected when it ends (`CollectMode=inactive-or-failed`). Its stdin,
  stdout and stderr are files in a private directory under `--host-unit-dir`
  (0700), removed afterwards. `--host-unit-host-dir` names that directory as
  the host sees it, when the agent mounts it elsewhere.
- `--host-unit-dir` must be a directory of the agent's own. The agent refuses
  to start with a shared system directory (`/tmp`, `/var/lib`, `/etc`, ...)
  or any directory under `/etc`, `/home` or `/root`, with a link, with a
  directory another user owns, and with an existing directory that is not
  mode 0700 and holds files or has a sticky bit; it never changes the mode of
  such a directory. A missing or empty directory is created or made 0700. It
  checks, lists and changes the directory through one descriptor opened
  without following a link, and refuses a directory replaced meanwhile.
  `/var/lib/sonic-operator-host-units` is the directory to use.
- The generated ZTP script refuses the same directories. On the switch it
  also refuses an existing directory that is a link, is not root's, has a
  special bit, or holds anything but the agent's files (`.config-save.lock`,
  `.input-*`, `sonic-operator-host-*`; a directory that is not 0700 may hold
  only `.config-save.lock`). It leaves such a directory unchanged and does not
  start that container. It names the directory in
  `/var/lib/sonic-operator/ztp-host-unit-refused` and, after it ran to its
  end, exits non-zero, so ZTP reports the switch as failed. Other container
  failures only print a message and do not change the exit status, as before.
- The hostname save takes the save lock only in a directory that is the
  agent's own by the same rules (opened without following a link, root's, no
  special bit, not writable by others, only the agent's files). In any other
  directory it does not create `.config-save.lock` and saves the hostname
  without the lock; the container check above then refuses the directory.
- If the agent refuses its directory at start, it stops before it recovers
  its host journal (`--host-journal-dir`). The fatal message says whether a
  host transaction is pending there (or was just pending, when the record
  changed while it was read) and names the journal. The host recovery
  watchdog (`sonic-operator-host-recovery.timer`, every 5 seconds) runs
  without the agent and rolls such a transaction back at its deadline. If the
  watchdog is not running, the transaction stays pending until the directory
  is fixed and the agent restarts, which then recovers it.
- The agent saves the running configuration (`config save` over D-Bus) only
  while it holds an flock on `.config-save.lock` in `--host-unit-dir`. The
  generated ZTP script holds the same lock while it writes the hostname into
  `config_db.json` (see [Provisioning](provisioning.md#generated-ztp-mode)).
  A save that waits too long for the lock fails, naming either holder:
  another save or the ZTP script's hostname save.
- Upgrade note: a `--host-unit-dir` or `--host-unit-host-dir` under `/etc`,
  `/home` or `/root` (for example `/home/admin`) is now refused. An agent
  started with one exits at start, and the ZTP script of a Switch whose
  container names one is not rendered (the request fails). Move the
  directory, for example to `/var/lib/sonic-operator-host-units`, before you
  upgrade. The directories the repository's deployments use are not affected.
- Upgrade the agent before you run the ZTP script again on a switch. An agent
  from before the save lock does not take it, and an older script does not
  either, so the agent's save and the script's hostname save are not
  serialised then: an agent save that lands between the script's last check
  of `config_db.json` and its rename is overwritten. The window is small, but
  both sides must take the lock to close it.
- `sonic-cfggen` renders only the switch's own templates and the agent's
  template input files (`.input-*` directly in `--host-unit-dir`), never
  another file in that directory.
- Units that only read or render run sandboxed: `ProtectSystem=strict` (the
  only writable path is their own directory), `NoNewPrivileges`,
  `PrivateTmp`, `ProtectHome`, `ProtectKernelModules`,
  `ProtectControlGroups`, and `PrivateNetwork` unless they read over the
  network (`sonic-cfggen -d`, `chronyc`, `ntpq`, the traditional BGP check).
  Only the `ip` writes of `eth0` change the host (a MAC address change as one
  `python3` unit that runs `ip` three times), and they also run under
  `ProtectSystem=strict`. The MAC unit ignores SIGTERM until its three steps
  (5s each) ended, and sets its own `TimeoutStopSec=20s`, so a short host
  default cannot kill it with the link down.
- Each unit has a timeout (`TimeoutStartSec` and `RuntimeMaxSec`, at most
  60s, less when the request has less time left). When the request ends
  first, the unit is stopped.
- A unit that changes the host starts only after every earlier unit that
  changes the host, also one of an earlier agent process, has ended. Units
  that only read do not hold it up. A restarted agent never
  attaches to a unit; the transaction engine reruns the step, and every
  write is idempotent.

Before a management or system change the agent checks that each program it
needs exists on the host (`test -x` as a host unit) and, for SNMP, that
container access is on. Otherwise the change, and a rollback that would need
them, is refused before anything is written, naming what is missing. The
SNMP container is read, rendered (`docker exec -i`) and written
(`docker cp -a`) through the Docker Engine API, so SNMP needs container
access.

The files the host write path reads and writes directly must be mounted at
the same paths: `/etc/sonic`, the NTP configuration (`/etc/chrony`), the
templates (`/usr/share/sonic/templates`) and the consumers the host profile
pins (for example `/usr/bin/chrony-config.sh`,
`/usr/local/sbin/chronyd-starter.sh`, `/usr/sbin/chronyd`), and for
management `/etc/network` and
`/etc/systemd/system/interfaces-config.service.d`.

The directories the host write path writes files into must exist and be
writable in the agent's container:

| Change | Directories |
| --- | --- |
| Management | `/etc/network`, `/etc/sonic` (`sonic-operator-management.json`), `/etc/systemd/system/interfaces-config.service.d` |
| NTP | `/etc/chrony`, and `/etc/chrony/conf.d` with `makeStep` (chrony); `/etc/ntpsec` (ntpsec) |
| SNMP | `/etc/sonic` (`snmp.yml`) |

The agent writes a new file next to the old one and renames it over it, so a
mount of the single file does not do: the directory must be writable. Before
a change, and before a rollback, the agent creates and removes a file in each
of them. If one is missing or read-only, the change or rollback is refused
before the CAS and before anything is written, naming the directory. A
read-only `/etc/sonic` is enough for NTP, but refuses management and SNMP
changes.

On the host, a MAC address change is one host unit: it takes `eth0` down, sets
the address and brings `eth0` up again, also when a step failed, so a
deadline cannot leave `eth0` down between the steps.

Port breakout starts no program: it reads the platform files from
`/usr/share/sonic/device` (see [Port breakout](breakout.md)).

## What the agent needs on the switch

The published image (`Dockerfile`, target `sonic-agent`) is distroless: it
holds the two agent binaries and nothing else. For the network kinds the
agent starts no program; it uses Redis, netlink, the system D-Bus and the
Docker Engine API instead, or refuses with a message that names the flag or
mount. Only the host write path (management, NTP, SNMP) and traditional
BGP's host check run the switch's own programs, as [host units](#host-units);
without host units they start them directly, which works only where the
programs are (the native unit) and is refused in the published image.

The generated ZTP script ([Provisioning](provisioning.md#generated-ztp-mode))
starts the agent with exactly the volumes and arguments of the `Switch`
object's container, always with host networking; it adds nothing on its own.
The native systemd unit of a `SwitchArtifact` runs the agent binary on the
host as root, where every file and program is at its place, but it does not
pass `--sonic-container-socket`, so the kinds that need container access are
refused there.

### Mounts and flags

| Need | Mount or flag | Used by | Without it |
| --- | --- | --- | --- |
| SONiC Redis on `127.0.0.1:6379` | host networking (always on in generated ZTP) | everything | the agent does not start |
| Netlink (links, addresses, routes, rules, VRFs, team devices) | host networking | runtime checks of `VRF`, `L3Interface` (loopbacks too), `PortChannel`; FRR migration; management reads | checks fail, so a transaction rolls back |
| System D-Bus | `-v /var/run/dbus:/var/run/dbus:rw`, root | saving the configuration (every write), unit states and restarts, daemon health, `DHCPRelay` and `bgp` restarts, host units, `Reboot` | a transaction of the network kinds is refused before it writes; daemon health is not checked (logged) |
| Saved configuration | `-v /etc/sonic:/etc/sonic:ro` (read-write for management and SNMP) | transaction snapshots, persistence checks, device info (`sonic_version.yml`) | a transaction of the network kinds is refused before it writes |
| Journals | `/host/sonic-operator-*-journal` from the host, the same path | every write | writes are refused, or the agent does not start |
| Docker Engine API | `-v /var/run/docker.sock:/var/run/docker.sock` and `--sonic-container-socket /var/run/docker.sock` | see [container access](#sonic-container-access) | those kinds are refused before they write |
| Platform files | `-v /usr/share/sonic/device:/usr/share/sonic/device:ro` | `SwitchPortBreakout` | breakout is refused before it writes |
| Host units | `--host-unit-dir` and its mount | management, NTP, SNMP, traditional BGP | refused before they write |

For a first rollout of ports, port channels, VLANs, VRFs, L3 interfaces,
static routes and BGP in FRR unified mode through transactions, the agent
needs host networking, root, `/var/run/dbus`, `/etc/sonic` (read-only), the
journal directories under `/host`, and the Docker socket with
`--sonic-container-socket` (static routes and BGP are refused without it).

### Programs the agent used to start

Each row is a program the code asks for, where, and how it is answered in the
published image. "Refused" means refused before anything is written, with a
message that names the flag or mount.

| Program | Call sites | Kinds | Answered by | Published image | Native unit |
| --- | --- | --- | --- | --- | --- |
| `ip -j ... show` (address, route, rule, link) | `nativeprog/iproute.go`; `sonic/network_frr_migration_native.go`, `host/native.go`, `host/native_management.go`, `host/imported_mac.go` | `FRRMigration`, management | netlink | works | works |
| runtime reads of links and addresses | `sonic/network_lag_l3_runtime.go`, `sonic/network_loopback.go` | `VRF`, `L3Interface`, `PortChannel` | netlink directly | works | works |
| `ip` writes of `eth0` (`link set`, `address`, `route`, `rule`) | `host/native_management.go` | management | host unit | needs `--host-unit-dir`, else refused | started on the host |
| `systemctl` (`show`, `is-active`, `restart`, `start`, `stop`, `daemon-reload`) | `nativeprog/systemd.go`; `host/*.go`, `sonic/network_frr_migration_native.go`, `sonic/systemd_restart.go`, `sonic/daemon_health.go` | `DHCPRelay`, `FRRMigration`, host kinds, daemon health | systemd over D-Bus | needs `/var/run/dbus` | works |
| `config save` | `sonic/sonic_agent.go` (`saveConfigLocked`) | every write | `org.SONiC.HostService` over D-Bus | needs `/var/run/dbus`; transactions check it first | works |
| `ping` | `host/native.go` | management (gateway check) | ICMP socket bound to `eth0` | needs root | works |
| `docker exec bgp vtysh`, `supervisorctl` | `sonic/network_routing_relay_runtime.go`, `sonic/network_lag_l3_runtime.go`, `sonic/network_frr_migration_native.go`, `sonic/network_evpn_*.go` | `StaticRoute`, `BGP`, `BGPPeer`, `FRRMigration`, EVPN kinds | Docker Engine API | needs container access, else refused | refused (no flag) |
| `docker exec bgp python3` | `sonic/network_frr_migration_native.go`, `sonic/network_bgp_traditional_native.go` | `FRRMigration`, traditional `BGP` | Docker Engine API (python3 of the container) | needs container access, else refused | refused (no flag) |
| `docker exec teamd teamdctl ... config dump` | `sonic/network_lag_l3_runtime.go` | `PortChannel` (`min_links`) | Docker Engine API | optional: without it `STATE_DB` is used, and adopting an existing LAG is refused | `STATE_DB` (no flag) |
| `docker exec`/`inspect` `dhcp_relay` | `sonic/network_routing_relay_runtime.go` | `DHCPRelay` | Docker Engine API | needs container access, else refused | refused (no flag) |
| `docker exec iccpd` | `sonic/network_mlag_native.go`, `sonic/network_mlag_status.go` | `MLAG` | Docker Engine API | needs container access, else refused | refused (no flag) |
| `docker exec swss python3` | `sonic/network_qos_staging.go`, `sonic/network_buffer_consumer.go` | `Scheduler`, buffer kinds | Docker Engine API | needs container access, else refused | refused (no flag) |
| `docker exec`/`cp`/`inspect`/`start` `snmp` | `host/native_system.go`, `host/native_container.go`, `host/native_snmp_persistent.go`, `host/daemon_receipt.go` | SNMP | Docker Engine API | needs container access, else refused | started on the host |
| `python3` on the host | `sonic/network_bgp_traditional_native.go`, `host/native_daemon.go`, `host/native_management.go` | traditional `BGP`, host kinds | host unit | needs `--host-unit-dir`, else refused (traditional BGP names the flag) | started on the host |
| `sonic-cfggen`, `chronyd`, `chronyc`, `ntpq` | `host/native_management.go`, `host/native_container.go`, `nativeprog/hostunit.go` | management, NTP, SNMP | host unit | needs `--host-unit-dir`, else refused | started on the host |
| `python3`, `config` (breakout) | none any more | `SwitchPortBreakout` | platform files | needs `/usr/share/sonic/device` | works |

Out of the first rollout's scope (`EVPN` kinds, `MLAG`, breakout, buffers,
QoS, `DHCPRelay`, traditional BGP, host kinds) these paths are unchanged;
their missing programs or mounts are refused as listed. The read-only
switch commands `ShowBGPSummary` and `ShowIPRoute` (`vtysh` in `bgp`) also
use the Docker Engine API; without container access they fail with a
message that names `--sonic-container-socket`, or, where a `docker`
CLI is on the agent's `PATH` (native unit), run it.

## Local write ceiling

The ceiling bounds what the agent writes, whatever the controller asks. It
is a switch-local setting: the controller cannot raise it. The manager's own
write gates and observe-only mode can be stricter; they never widen it.

| Group | Covers | Former flag |
| --- | --- | --- |
| `base` | Interface admin state and alias, plain VLANs (in a SwitchConfig generation together with `network`), config save | `--read-only=false` |
| `network` | Network kinds and SwitchConfig generations | `--allow-network-config` |
| `traffic-policy` | ACL, QoS and buffer kinds; requires `network` | `--allow-traffic-policy` |
| `redundancy` | MLAG and EVPN/VXLAN kinds; requires `network` | `--allow-redundancy` |
| `frr-migration` | FRR migration; requires `network` | `--allow-frr-migration` |
| `authoritative-vlans` | Authoritative VLAN reconciliation and release | `--allow-authoritative-vlans` |
| `breakout` | Port breakout | `--allow-breakout` |
| `host` | Management and system configuration | `--allow-host-config` |
| `artifacts` | Declared site artifacts | `--allow-artifacts` |
| `reboot` | The `Reboot` command of a `SwitchCommand` ([Operator commands](switchcommand.md)). It is not a configuration write: a ceiling of only `reboot` stays observe-only for every table | none |

`observe-only` serves read RPCs only, exactly as `--read-only=true` did.

The deprecated flags keep working and map onto a ceiling that permits
exactly what they permitted; the agent logs the equivalent
`--write-ceiling` value. If `--write-ceiling` is given together with any
deprecated flag, only the groups both permit are allowed, so adding the
ceiling to an existing unit can never widen it. For example,
`--read-only=false --allow-network-config --allow-traffic-policy` is
`--write-ceiling=base,network,traffic-policy`.

## Ownership and deletes

With `--switchconfig-ownership-file` and a manager running with
`--switchconfig-ownership`, every SwitchConfig generation carries its
ownership: the claims (`<kind>/<object UID>`) of every existing object of a
delivered kind, the observed and shared keys of `spec.ownership`, and an
operator's confirmation.

- **Owned, observed, foreign.** The agent writes only the fields its
  network journal records for an object. An entry that would write an
  observed key, or a field of a shared key that is not owned, is refused
  with reason `Observed` or `SharedField` and nothing is written. An entry
  whose field holds a foreign value is refused with reason
  `ForeignConflict`; the foreign value stays.
- **Deletes.** The agent keeps the claims of the last applied generation in
  the ownership file. A claim of that generation that a new generation drops
  is deleted inside the new generation's transaction, dependents first, so a
  rollback restores it. A claim that was never recorded is never deleted.
  A delete removes only the fields the object's records created; fields
  that existed before (adopted) and foreign fields stay. It is blocked,
  writes nothing and stays claimed when the kind is outside the write
  ceiling or behind a closed manager write gate, an owned field drifted, or
  a key it would remove is still referenced by other configuration. BGP,
  DHCPRelay and buffer configuration is never deleted by the agent: the
  dropped claim is reported as blocked and stays. MLAG, EVPN, EVPNPeer and
  FRRMigration configuration is not deleted either; the manager does not ask
  for it, so the configuration of a deleted object stays without a report. The
  same holds for management and system configuration. A dropped Port claim only removes the agent's record; the
  port stays as it is. So does a dropped VLAN claim, unless its `SwitchVLAN`
  had `reconcilePolicy: Owned` with `deletionPolicy: Delete`: then the members
  and the VLAN that the operator added are removed. A delete of a VLAN that
  still has other members or is still referenced (a VLAN interface, an L2VNI
  mapping, a DHCP relay, an ACL rule, ...) is blocked (`DeleteBlocked`): nothing
  is written, the claim stays, and it is tried again with later generations
  until the references are gone (see [VLANs](vlans.md#deleting-the-vlan-deletionpolicy-delete)).
- **OwnershipUnknown.** A switch that starts without an ownership file and
  holds no network records starts with an empty record. If the file is
  missing or unusable on a switch that holds network records, the agent
  reports `OwnershipUnknown`, applies generations without deleting anything,
  and does not write the file. An operator confirms the claims of the
  current generation by annotating the SwitchConfig with
  `sonic.k8c.io/confirm-ownership=<generation>`; once that generation is
  applied, its claims become the record. Configuration of objects dropped
  before the confirmation stays on the switch.

The SwitchConfig `Configured` condition reports `OwnershipUnknown` and
blocked deletes (`DeleteBlocked`).

## Transactions

With `--switchconfig-transactions`, every SwitchConfig generation runs
through one sequence: snapshot of the table groups it writes (CONFIG_DB, the
network journal and the saved configuration `/etc/sonic/config_db.json`),
an fsynced journal entry, apply, verify, confirm, persist and report.
Apply and verify must finish within the deadline minus the confirm window
(a quarter of the deadline).

- **Verify at runtime.** A generation must be in CONFIG_DB and take effect.
  The agent waits up to 15 seconds for the switch to converge and otherwise
  rolls the generation back. It checks this again at confirmation.
  - VRFs, L3 interfaces and port channels must be in effect (APPL_DB, kernel,
    teamd), unless they were configured but not in effect before the
    generation already. That exception covers only entries the generation
    leaves as they are: changing one requires it to work as a whole.
  - The other kinds are only reported in `runtimeVerified`. Their checks also
    depend on something else, such as a reachable next hop, or on evidence
    the platform may not offer. BGP is among them, because its check also
    fails on FRR configuration that was not made by the operator. A check
    that cannot be carried out at all still fails the generation.
  - `swss`, `syncd`, `teamd` and `bgp` must still run and must not have
    restarted, if their systemd units were active before. This needs the
    system D-Bus; without it the agent logs that daemon health is not
    checked. A restart by the agent itself, to repair traditional BGP, does
    not count. Any other restart between apply and confirm, also a manual
    one, rolls the generation back.
  - Checks of static routes and BGP look into the `bgp` container and need
    [container access](#sonic-container-access) with the published image.
- **Persist after confirm.** Writes inside a transaction do not save the
  configuration. It is saved once, after confirmation, so an unconfirmed
  generation does not reach `config_db.json` and does not come back after a
  reboot during the confirm window. Until then the agent reports
  `persistenceVerified=false` for every network resource, so the controller
  neither skips an unconfirmed entry as in sync nor records the generation
  as applied. The save goes to SONiC's host service
  (`org.SONiC.HostService`) over the system D-Bus. Before a transaction of
  the network kinds writes anything, the snapshot checks that the bus
  answers and that the host service is on it (or the bus can start it), and
  that `/etc/sonic/config_db.json` can be read. Otherwise the generation is
  refused with nothing written and not latched; the message names the mount
  (`-v /var/run/dbus:/var/run/dbus:rw`, `-v /etc/sonic:/etc/sonic:ro`) or
  `sonic-hostservice.service`. Before this check such a generation was
  written, verified and confirmed, and failed only at the save, which then
  rolled it back.
- **Snapshots hold the full CONFIG_DB.** A transaction snapshot contains the
  whole CONFIG_DB and the saved `config_db.json`, which may include secrets.
  The files are written with mode 0600 in the 0700 journal directory and
  removed when the transaction is confirmed or rolled back.

- **Commit-confirm.** The agent answers the first delivery of a generation
  with status `CONFIRMATION_REQUIRED` (301). The controller confirms it by
  sending the same generation again over a new connection. Without that
  confirmation before the deadline, the agent restores the snapshot. A change
  that cuts the management path is therefore rolled back. A confirmation
  that arrives less than `--transaction-confirm-settle` after verification
  is refused as too early, and the controller sends it again over a new
  connection, so a cut that shows a few seconds late is not confirmed. A
  cut that shows later than that is not detected. The controller sends only
  the entries that are not in sync, so after a controller restart during the
  confirm window it may send the same generation with more entries: a
  request that contains every entry of the in-flight transaction unchanged
  confirms it, and its additional entries are then applied as a new
  transaction that needs its own confirmation.
- **Confirm-only requests.** When the controller sends an entry of the
  generation in flight again without repeating its own checks for it (for
  example an MLAG entry whose peer's agent does not answer), it marks the
  request `confirm_only`. Such a request only confirms the transaction in
  flight that it matches or contains, and never starts one. When none is in
  flight, for example because an agent restart rolled it back, the agent
  answers `NOT_IN_FLIGHT` (307) and writes nothing; entries beyond the
  confirmed transaction are not applied either. The agent reports
  `confirm_only_supported`, and the controller sends such entries again only
  to an agent that does.
- **Rollback restores the saved configuration.** Restore puts back the
  CONFIG_DB fields the generation wrote and leaves `config_db.json` alone
  when it is unchanged since the snapshot. Only when it changed (the
  generation reached persist and then failed, or something else saved) is
  the restored running configuration saved, because the agent cannot write
  `config_db.json` directly.
- **Writes are frozen** while a generation is in flight, from before its
  snapshot is taken: network, VLAN, breakout, interface, management and
  system (NTP, SNMP) writes outside it are refused until it is confirmed or
  rolled back. Management and system settings that are already in place are
  still read back and reported.
- **A generation waits for unfinished operations.** While a management
  change awaits its confirmation, or a network, VLAN, breakout or artifact
  operation is pending, a generation is not attempted. It is not latched as
  failed; the controller sends it again. An artifact operation that starts
  while a generation is being applied still fails that generation; its
  rollback finishes.
- **Outside changes are kept.** A rollback does not touch resources the
  generation did not write, also when someone changes them meanwhile.
- **Crash recovery.** On start, a journal entry that never reached persist
  is rolled back and counted as an attempt. Writes are refused until this
  recovery has completed. A delivery request that ends while its generation
  is applied (client timeout, controller restart) is counted the same way:
  the generation is rolled back, and latched only on the second time.
- **Failed-generation latch.** A generation that is rolled back, or that the
  agent restarted on twice, is answered with `ROLLED_BACK` (302). The
  controller records it in `status.failedGeneration` and neither side tries
  it again until the generation changes. The latch holds for the generation
  number with any entry set: a later request of that generation with other
  entries, for example after a replacement object with the same content and
  a different owner, or from a controller that restarted before it saw the
  rollback, is answered `ROLLED_BACK` and applies nothing. A transaction
  that is already in flight still confirms. The crash counter and a
  confirmation use the generation with its exact entry set (the request
  digest).

### Independent rollback watchdog

The deadline timer inside the agent is backed by an independent watchdog: the
`sonic-operator-host-recovery` binary, run every 5 seconds by its own systemd
timer on the host. It is a separate artifact from the agent and is installed
and upgraded separately. When its recovery configuration
(`/etc/sonic/sonic-operator-host-recovery.json`) sets `transactionJournalDir`
(and `networkJournalDir`, the same directories the agent uses), every run is
also one pass over the transaction journal, with the same journal code and
table group drivers as the agent:

- A generation that passed its deadline on this boot without confirmation is
  restored from its snapshot and latched as failed. The watchdog waits 3
  seconds past the deadline, so a running agent rolls back first.
- An incomplete rollback is resumed.
- An entry from an earlier boot is rolled back and counted as a crash, as the
  agent does on start.
- A generation inside its deadline is left alone, also when the agent is not
  running.

After every successful pass the watchdog writes a heartbeat
(`watchdog.json`) into the transaction journal directory. The agent refuses
to apply a generation unless the heartbeat is from this boot, at most 20
seconds old and covers every table group it writes; with the watchdog's
timer stopped, apply is refused within 20 seconds.

The watchdog takes the journal lock. The agent holds it while it applies and
verifies a generation, not while the generation waits for confirmation, so a
generation that cuts the management path is rolled back also when the agent
was killed or hangs during the confirm window. An agent that hangs while it
holds the lock (inside apply or verify) blocks the watchdog until it is
killed.

An agent started while a recovery configuration is installed refuses to
start unless that configuration names exactly its own journals, including
`transactionJournalDir` when it runs with `--switchconfig-transactions`
(and therefore `--host-journal-dir` as well). On a switch with the fleet
host bootstrap (below), an agent without `--switchconfig-transactions` also
accepts a configuration that sets `transactionJournalDir`: it writes no
transaction journal, and the watchdog's pass over the unused journal changes
nothing.

Before every generation the agent also checks the installed configuration
itself, and refuses the generation, with status `SERVER_ERROR` and nothing
written, when:

- `/etc/sonic/sonic-operator-host-recovery.json` does not exist (no watchdog
  is installed);
- it cannot be read safely (not a valid JSON file owned by root with mode
  0600);
- it sets no `transactionJournalDir`, for example on a switch bootstrapped
  with the fleet layout `FleetHostV1`. The message names the layout;
- its `transactionJournalDir` is not the agent's `--transaction-journal-dir`.
  The message names both directories.

Then the heartbeat is checked as described above.
`--allow-transactions-without-watchdog` skips both checks (lab use only).

#### The fleet layouts

A watchdog installed through `SwitchArtifact`
`spec.bootstrap.hostRecovery` uses one of two fixed journal layouts, chosen
with `journalLayout`. Both keep every journal on `/host`, which survives a
change of the SONiC image (`/var/lib` is in the per-image overlay):

| `journalLayout` | `transactionJournalDir` | SwitchConfig transactions |
| --- | --- | --- |
| `FleetHostV1` | not set | refused: the watchdog does not watch the transaction journal |
| `FleetHostV2` | `/host/sonic-operator-transaction-journal` | accepted with an agent started with `--switchconfig-transactions --transaction-journal-dir=/host/sonic-operator-transaction-journal` |

The `FleetHostV2` bootstrap creates the transaction journal as a private
(0700) root-owned directory before it installs anything. An existing
directory is adopted with its contents; one that is not private is refused
("transaction journal ... must be a private (0700) directory owned by
root"), and nothing is installed. Its watchdog binary must be from this
release or later: an older one fails the installation check during
activation, and the bootstrap stays unconfirmed.

The artifact supervisor also refuses an artifact operation while a
SwitchConfig transaction is in flight in
`/host/sonic-operator-transaction-journal`, whenever that directory exists.

An agent installed natively by a `SwitchArtifact` gets these flags from the
typed option `agent.switchConfigTransactions`, which the API server accepts
only together with `journalLayout: FleetHostV2`. The options
`agent.switchConfigOwnership`, `agent.sonicContainerAccess` and
`agent.writeCeiling` add `--switchconfig-ownership-file` (fixed record
`/host/sonic-operator-switchconfig-ownership/ownership.json`),
`--sonic-container-socket` and `--write-ceiling`. See [Transaction engine
options](../site-artifacts.md#transaction-engine-options).

#### Switches bootstrapped with `FleetHostV1`

A switch keeps the layout it was bootstrapped with: the installation receipt
pins the recovery configuration's bytes, and the `SwitchArtifact` API keeps
`spec.bootstrap.hostRecovery` unchanged. On such a switch:

- Nothing changes while the agent runs without `--switchconfig-transactions`.
- An agent with `--switchconfig-transactions` refuses every generation with
  "this switch's host recovery was bootstrapped with journalLayout
  FleetHostV1, which has none; SwitchConfig transactions need journalLayout
  FleetHostV2". Its host service is also disabled, because the installed
  configuration does not name its transaction journal. Start it without
  `--switchconfig-transactions` again.
- A `SwitchArtifact` or rollout template that sets
  `agent.switchConfigTransactions` with `journalLayout: FleetHostV1` is
  refused by the API server ("switchConfigTransactions requires
  bootstrap.hostRecovery with journalLayout FleetHostV2 ..."); the switch
  refuses such a bundle as well.
- A `SwitchArtifact` that declares `FleetHostV2` for it is refused by the
  switch with "host recovery journal layout cannot change in place: the
  switch was bootstrapped with FleetHostV1 and the artifact declares
  FleetHostV2". Nothing on the switch changes. Declare `FleetHostV1` for that
  switch.

There is no supported in-place move from `FleetHostV1` to `FleetHostV2`
yet; it needs the separate watchdog upgrade tracked in issue #168. Do not
edit the recovery configuration or the receipt in
`/host/sonic-operator-host-bootstrap` by hand: the agent and the watchdog
refuse an installation whose files differ from its receipt, and host
management stops on that switch. Use `FleetHostV2` for switches that are
bootstrapped from now on and that will apply SwitchConfig transactions.

The lab installs its own watchdog with
`test/emulation/clos/install_watchdog.sh`, with journals under `/var/lib`.
It is not a fleet layout.

### Recovery without the controller

With the manager flag `--switchconfig-recovery-on-switch` (off by default,
needs `--deliver-switchconfig`), the manager no longer drives recovery of the
kinds that SwitchConfig delivers. The agent's transaction engine and the
watchdog complete or roll back those writes:

- The manager binds only the target of a delivered object. It adds no
  `sonic.k8c.io/network-recovery` finalizer and no
  `sonic.k8c.io/network-request` annotation, and it calls no
  `RecoverNetworkResource` for these objects.
- An object that still carries the finalizer from the per-kind path is
  recovered once. Then the finalizer and the recorded request are removed.
  A pending network journal record would otherwise block every transaction
  on the switch ("network operation ... is pending").
- Every delivery sets `require_transaction`. An agent without
  `--switchconfig-transactions` refuses it with `TRANSACTION_REQUIRED` (304)
  and writes nothing. The objects report `Applied=False`, reason
  `NotTransactional`. An agent that answers without `transactional` (one
  built before this field) has applied the generation without the engine.
  The manager reports `NotTransactional` and sends nothing more to that
  switch until it restarts. That block is kept in memory, so after a manager
  restart such an agent gets one more generation without the engine.
- Before a generation that sets `require_transaction`, an agent with
  `--switchconfig-transactions` looks at its pending network journal
  records. A record can be left by an earlier write that crashed, for example
  one of an agent without the engine. The agent completes a record, with
  `RecoverNetworkResource` and the request the record holds, only when the
  delivery authorises it. Three conditions must all hold:
  - the record's kind is delivered through SwitchConfig;
  - the kind is inside the local write ceiling;
  - the delivery carries an entry for the same kind, owner and target.

  The manager stages an entry only when every manager and resource write gate
  of its object is open (including `ManagementPolicy: Manage`), its recovery
  finalizer is drained, and its target and claims are checked. So completing
  that object's recorded operation needs no authority the manager did not
  give. Every other record stays pending for its own recovery: the
  controller's recovery finalizer, under the gates of the per-kind recovery,
  or a later delivery that carries the object. Examples are a record of a
  kind that is not delivered such as FRRMigration, or one of an object the
  manager did not stage because of `--allow-redundancy=false` or `Observe`. In that case, or when
  completion fails, the agent does not start the transaction and writes
  nothing. It answers `NETWORK_OPERATION_PENDING` (305) and names each record
  and why it stays. The objects report `Applied=False`, reason
  `NetworkOperationPending`, and the manager sends the generation again on
  its next round. A generation that is latched as failed is answered
  `ROLLED_BACK` before pending records are looked at: no record is completed
  for it.

What stays on its own write path (FRRMigration, authoritative VLANs and
breakout) and every per-kind
`Ensure` write keep controller-driven recovery, finalizers and their own
journals.

### Management and system in a generation

`SwitchManagement` and `SwitchSystem` entries carry the host request and are
applied only inside the transaction engine; an agent without
`--switchconfig-transactions` refuses them. They need `host` in the write
ceiling and `--host-journal-dir`. Each host kind has its own table group
(`management`, `system`), listed after `network` in the plan, so its restore
runs before the network group's, which decides whether the saved
configuration has to be written again. The `management` group's deadline is
120 seconds and raises the generation's deadline; see
[Delivery through SwitchConfig](host-resources.md#delivery-through-switchconfig).
The watchdog must restore every group of the generation: the agent arms a
transaction only when the watchdog's heartbeat lists all its groups, so a
watchdog of an older release refuses host entries instead of meeting a
journal it cannot restore. A pending change of the host write path blocks
the transaction until its own recovery has finished.

### Ports, MLAG and EVPN in a generation

- **Checks that depend on other objects.** Directly before the manager sends a
  generation it repeats the checks of the MLAG peer, of the mappings an EVPN
  object refers to and of the BGP neighbor an EVPN peer extends. An object
  that fails is left out (`Applied` reports `DependencyChanged`) and is sent in
  a later round of the same generation.
- **Several rounds.** An MLAG waits until both agents report its LAGs and peer
  address in place, and an EVPN peer until its BGP neighbor is saved. They
  follow in a later round, so the generation is applied only after that.
- **Waiting for SONiC.** Some of the agent's checks read FRR, the kernel and the
  ASIC database, which lag behind entries written a moment ago. Inside
  a transaction a failed check is repeated for up to 15 seconds, shared by all
  entries of the generation. If it still fails, the generation is rolled back
  and, like every rolled-back generation, not attempted again until the
  `SwitchConfig` changes. That includes a port whose speed, MTU or FEC differs
  from the configured value: ports are adopted, not changed. It also includes
  an EVPN underlay that is down while the generation is applied.
- **An unreachable MLAG peer** does not hold back a switch whose own MLAG
  configuration is applied and saved. It shows on the `SwitchMLAG`
  (`PeerNotReady`).
- **Port admin state** of a `SwitchInterface` with the annotation
  `sonic.k8c.io/manage-admin-state: "true"` is part of its Port entry
  (`managedAdminState`), so it is verified, rolled back and staged with the
  generation and saved only after confirmation. It is set, not adopted: any
  value `up` or `down` may be replaced. Removing the annotation leaves the port
  as it is. An agent without this support refuses the entry instead of
  ignoring it. The `SwitchInterface` reconciler then only observes the port and
  reports `AdminPersistenceReady=Unknown`, reason `DeliveredThroughSwitchConfig`.
