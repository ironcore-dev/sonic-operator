# Architecture

`sonic-operator` is a Kubernetes operator that onboards and manages bare-metal
network switches running SONiC. This page describes what runs today. The
direction of travel is in the
[target architecture](/design/target-architecture-revised).

## Components

| Component | Runs | Does |
| --- | --- | --- |
| Manager (`cmd/main.go`) | In the cluster, Deployment `sonic-operator-controller-manager` | Reconciles the custom resources, compiles each switch's `SwitchConfig`, and with `--deliver-switchconfig` delivers it to the switch's agent. Optionally serves ZTP and ONIE (the provisioning server) and switch enrollment. |
| CSR approver (`--enable-csr-approver`) | In the cluster, its own Deployment and ServiceAccount (`config/switch-access`) | Approves switch client certificates and writes per-switch RBAC. Only for enrollment and the switchlet. |
| Agent (`cmd/agent`) | On each switch | gRPC server with mandatory mutual TLS. Reads and writes SONiC's Redis databases (CONFIG_DB, APPL_DB, STATE_DB, ASIC_DB) and the kernel, within its local write ceiling. With `--switchconfig-transactions` it applies each `SwitchConfig` generation through its transaction engine. |
| Rollback watchdog (`cmd/host-recovery`) | On each switch, a systemd timer, independent of the agent | Rolls back a transaction that was not confirmed before its deadline, also when the agent crashed or hangs. |
| Switchlet (`internal/switchlet`) | On a switch in `configDelivery: Switchlet` | Watches its own `SwitchConfig` in kube-apiserver and applies it locally. See [Switchlet](/usage/switchlet). |

## Push delivery with the transaction engine (today)

```mermaid
flowchart LR
  User[User / GitOps] -->|device objects| API[kube-apiserver]
  API --> Manager
  Manager -->|compiles| SC[SwitchConfig<br/>sonic-switches]
  Manager -->|gRPC, mTLS: ApplySwitchConfig| Agent[Agent on the switch]
  Agent -->|transaction| DB[(CONFIG_DB)]
  Watchdog[Rollback watchdog] -.->|deadline passed| DB
```

1. A `Switch` names the switch's management endpoint (`spec.management`).
   The manager dials the agent there, observes the device, and creates a
   `SwitchInterface` per interface it finds.
2. Device objects (`SwitchVRF`, `SwitchL3Interface`, `SwitchBGP`, ...) name
   their switch. Each is in `managementPolicy: Observe` (default) or `Manage`.
3. With `--enable-switchconfig-compiler`, the manager compiles the objects of
   each switch into one `SwitchConfig` in the `sonic-switches` namespace.
4. With `--deliver-switchconfig`, the manager sends each new generation to
   the agent. The agent snapshots what the generation writes, journals it,
   applies, verifies, and waits for the manager's confirmation over a new
   connection. Only a confirmed generation is saved to `config_db.json`;
   anything else is rolled back, by the agent or by the watchdog.
5. The manager reports `appliedGeneration` and the `Configured`, `Running` and
   `Persisted` conditions on the `SwitchConfig`, and `Applied` on each source
   object.

Writes need three opt-ins that must all agree: the manager's flags
(`--observe-only=false` and the `--allow-*` gate of the kind), the object's
`managementPolicy: Manage`, and the agent's local write ceiling, which the
manager cannot raise. Kinds that are not delivered through the `SwitchConfig`
(for example port breakout) are still written by their own reconcilers over
the same gRPC connection.

Install profiles for this model: [Install with Kustomize](/installation/kustomize).
A walkthrough: [First switch](/installation/first-switch).

## Switchlet (the target)

In the target architecture the manager never connects to a switch. Each
switch enrolls once, receives a per-switch client certificate, and its
switchlet watches its own `SwitchConfig` in kube-apiserver and applies it with
the same transaction engine. The switchlet and enrollment exist
(`--enable-switchlet-delivery`, `--enable-enrollment`); removing push delivery
is tracked in #58. See the
[target architecture](/design/target-architecture-revised) and
[Switchlet](/usage/switchlet).

## Provisioning

The provisioning server (in the manager, off in observe-only mode) serves ZTP
scripts at `GET /ztp`, rendered from `Switch` objects with
`--ztp-mode=generated`, and ONIE installers. See
[Provisioning](/usage/provisioning).
