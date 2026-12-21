# Getting started

To install the operator on a cluster, use the install profiles: see
[Install with Kustomize](/installation/kustomize), and
[First switch](/installation/first-switch) for bringing a switch under the
operator. This page covers building and deploying from a checkout, for
development.

## Prerequisites
- Go, the version in `go.mod`
- docker
- kubectl
- A Kubernetes 1.30 or later cluster (`config/default` installs a `ValidatingAdmissionPolicy`)

## Build and deploy from source
1. Build and push the image:

```sh
make docker-build docker-push IMG=<some-registry>/sonic-operator:tag
```

2. Install the CRDs:

```sh
make install
```

3. Deploy the controller from `config/default`:

```sh
make deploy IMG=<some-registry>/sonic-operator:tag
```

`config/default` is the kubebuilder base the install profiles build on. It does
not mount the agent client certificate, so the manager it deploys cannot reach
any agent, and it does not create the `sonic-switches` namespace. For anything
beyond a smoke test use a profile from `config/install`.

## Create resources
Apply the sample manifests, then edit them for your environment:

```sh
kubectl apply -k config/samples/
```

The controller starts with `--observe-only=true` by default: it reads device state but makes no device writes and does not serve ZTP/ONIE provisioning. See the individual usage pages for the opt-ins required to write configuration.

## Uninstall
```sh
kubectl delete -k config/samples/
make undeploy
make uninstall
```
