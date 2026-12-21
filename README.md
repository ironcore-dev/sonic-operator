# sonic-operator
[![REUSE status](https://api.reuse.software/badge/github.com/kubermatic-labs/sonic-operator)](https://api.reuse.software/info/github.com/kubermatic-labs/sonic-operator)
[![GitHub License](https://img.shields.io/static/v1?label=License&message=Apache-2.0&color=blue)](LICENSE)
[![PRs Welcome](https://img.shields.io/badge/PRs-welcome-brightgreen.svg)](https://makeapullrequest.com)

A Kubernetes-native operator for onboarding and managing bare-metal network switches.

## What it does
- Manages switches and interfaces as declarative Kubernetes resources.
- Deploys a switch agent on the device to read and enforce state.
- Serves ZTP scripts and ONIE installer artifacts for zero-touch provisioning.

## Components
- **Controller manager**: reconciles CRDs and updates status.
- **Switch agent**: runs on the switch; gRPC API for device/interface operations.
- **Provisioning server**: serves ZTP scripts and ONIE installers over HTTP.

## CRDs
- `Switch`: physical switch and management connectivity.
- `SwitchInterface`: per-interface admin/operational state.
- `SwitchCredentials`: credentials (Secret-like schema).

## Docs
Start at `docs/README.md`.

## Installation

The operator is installed with Kustomize, in one of two profiles. There is no
Helm chart and no release bundle yet.

| Profile | What the manager does |
| --- | --- |
| `config/install/observe-only` (default) | Reads the switches and compiles each switch's `SwitchConfig`; writes nothing to a switch. |
| `config/install/push-managed` | Also delivers each `SwitchConfig` to the switch's agent through the agent's transaction engine, for objects in `managementPolicy: Manage`. |

Prerequisites: Kubernetes 1.30 or later, the manager's agent client
certificate (`hack/agent-pki.sh`, or cert-manager) and an agent on each
switch. Then:

```sh
kubectl apply --server-side -k config/install/observe-only
```

The full guide, with certificates, the flags of each profile, optional
components, upgrade and uninstall, is
[docs/installation/kustomize.md](docs/installation/kustomize.md). To bring the
first switch under the operator, see
[docs/installation/first-switch.md](docs/installation/first-switch.md). To
build and deploy from a checkout, see
[docs/usage/getting-started.md](docs/usage/getting-started.md).

## Contributing
// TODO(user): Add detailed information on how you would like others to contribute to this project

**NOTE:** Run `make help` for more information on all potential `make` targets

More information can be found via the [Kubebuilder Documentation](https://book.kubebuilder.io/introduction.html)

## Licensing

Copyright 2025 SAP SE or an SAP affiliate company and IronCore contributors. Please see our [LICENSE](LICENSE) for
copyright and license information. Detailed information including third-party components and their licensing/copyright
information is available [via the REUSE tool](https://api.reuse.software/info/github.com/kubermatic-labs/sonic-operator).

<p align="center"><img alt="Bundesministerium für Wirtschaft und Energie (BMWE)-EU funding logo" src="https://apeirora.eu/assets/img/BMWK-EU.png" width="400"/></p>
