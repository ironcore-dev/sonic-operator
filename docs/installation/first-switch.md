# First switch

This walkthrough brings one bench switch under the operator with push
delivery: install the cluster side in observe-only mode, register the switch,
check what the operator sees, and then let it manage one object through the
agent's transaction engine. It was written for a Dell Z9100 with SONiC
202511; nothing in it is specific to that model.

Some steps depend on work that is not on `main` yet. They are marked **Not
yet available**. Do not replace them with commands from the lab scripts on a
production switch: the lab takes shortcuts (a shared certificate name, a
watchdog installed by a lab script, password SSH) that are wrong there.

## 1. Install the cluster side

Follow [Install with Kustomize](/installation/kustomize) up to and including
[Verify](/installation/kustomize#verify), with the `observe-only` profile.
Issue the switch's certificate with `hack/agent-pki.sh switch` for the address
you will put into `spec.management.host`, and copy it to the switch
([On the switch](/installation/kustomize#on-the-switch)).

## 2. The agent on the switch

The manager talks to the agent on the switch over gRPC with mutual TLS. For
this walkthrough the agent needs, in two stages:

| Stage | Agent settings ([Switch agent](/usage/agent)) |
| --- | --- |
| Observe | `--tls-cert-file`, `--tls-key-file`, `--tls-client-ca-file` (the files of [On the switch](/installation/kustomize#on-the-switch)); `--bind-address` set to the management address (the default `127.0.0.1` is not reachable from the cluster); `--port` equal to `spec.management.port`; `--write-ceiling=observe-only` |
| Manage | additionally `--write-ceiling=base,network`, `--switchconfig-transactions` with `--transaction-journal-dir` and `--network-journal-dir` (private, persistent, separate directories), the [independent rollback watchdog](/usage/agent#independent-rollback-watchdog) running with the same journal directories, and `--sonic-container-socket` for the checks of static routes and BGP ([SONiC container access](/usage/agent#sonic-container-access)) |

**Not yet available:**

- **A supported way to install and run the agent on a production switch.**
  The published image (`ghcr.io/kubermatic-labs/sonic-agent`) and the agent
  unit that `SwitchArtifact` installs ([Site artifacts](/site-artifacts)) exist,
  but the unit has no options for the transaction engine yet
  (`--switchconfig-transactions`, its journal directory, `--write-ceiling`,
  container access). Tracked in the agent unit options work on
  `internal/artifact/model.go` and the `SwitchArtifact` API.
- **The rollback watchdog with the transaction journal.** The fleet recovery
  layout does not set `transactionJournalDir` yet; only the lab installs the
  watchdog that way (`test/emulation/clos/install_watchdog.sh`). Without the
  watchdog's heartbeat the agent refuses every generation. Tracked in the
  watchdog fleet layout work on `internal/agent/host`.
  `--allow-transactions-without-watchdog` exists for the lab only: a crashed
  or hung agent then cannot roll back.
- **Checks that the published image cannot run.** Some checks start programs
  the distroless image does not contain. Tracked in #149.

The observe stage needs none of these and can be tried as soon as an agent
runs with the settings above. The lab's
`test/emulation/clos/redeploy_agent.sh` shows how the lab runs the agent as a
container; read it, do not run it against a production switch.

## 3. Register the switch

Find the switch's system MAC address on the switch:

```sh
sonic-db-cli CONFIG_DB hget 'DEVICE_METADATA|localhost' mac
```

Create the `Switch`. Set `spec.management` and `spec.macAddress` to their final
values now: every network object binds to them on its first write, and a later
change is refused with `TargetChanged` (#234).

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: Switch
metadata:
  name: bench-z9100
spec:
  macAddress: "aa:bb:cc:dd:ee:ff"   # from DEVICE_METADATA
  management:
    host: 192.0.2.10               # the SAN of the agent's certificate
    port: "50051"                  # the agent's --port
    credentials:
      name: bench-z9100            # required by the API; push delivery does not use it
```

```sh
kubectl apply -f bench-z9100.yaml
```

Do not set `spec.ztp`, `spec.containers` or `spec.nextBootMode`: they are for
the provisioning server, which is not part of this walkthrough.

## 4. What you should see

Within a minute:

```sh
kubectl get switch bench-z9100
```

shows `MACADDRESS`, `SKU` and `FIRMWARE` from the agent and `STATUS` `Ready`.
The manager also creates one `SwitchInterface` per port it found:

```sh
kubectl get switchinterfaces | grep bench-z9100
```

and compiles the switch's `SwitchConfig`, which is not delivered in this
profile:

```sh
kubectl get switch bench-z9100 -o jsonpath='{.status.conditions[?(@.type=="Compiled")]}'
kubectl get switchconfig -n sonic-switches bench-z9100 -o yaml
```

`STATUS` is `Ready` even when the agent cannot be reached: the state does not
wait for the agent. If `MACADDRESS` and `SKU` stay empty, the manager log
names the cause:

```sh
kubectl -n sonic-operator-system logs deploy/sonic-operator-controller-manager | grep 'agent is unavailable'
```

| The log says | Cause |
| --- | --- |
| `x509: certificate is valid for <A>, not <B>` | The agent's certificate does not name `spec.management.host`. Issue it again for `<B>`. |
| `x509: certificate signed by unknown authority` | The manager does not trust the CA of the agent's certificate: check the ConfigMap `sonic-operator-agent-ca-bundle`. |
| `remote error: tls: ...` (for example `unknown certificate authority` or `bad certificate`) | The agent refused the manager's certificate: check the agent's `--tls-client-ca-file` and the Secret `sonic-operator-agent-client-tls`. The agent's log names the reason. |
| `context deadline exceeded while waiting for connections to become ready`, `connection refused` | The manager does not reach the agent: address, port, `--bind-address`, a firewall. |

Compare `status.macAddress` with `spec.macAddress`. If they differ, correct
`spec.macAddress` now, before any object is managed.

## 5. Observe one object

Declare an object in `Observe` policy, for example a VRF that does not exist
yet:

```yaml
apiVersion: sonic.k8c.io/v1alpha1
kind: SwitchVRF
metadata:
  name: bench-z9100-vrfbench
spec:
  switchRef:
    name: bench-z9100
  managementPolicy: Observe
  name: VrfBench
```

```sh
kubectl apply -f vrf.yaml
kubectl get switchvrf bench-z9100-vrfbench -o wide
kubectl get switchvrf bench-z9100-vrfbench -o jsonpath='{.status}'
```

The status reports what the agent observes (`exists` is not `true`: the VRF
is not on the switch) and the `Compiled` and `Applied` conditions of the
compiler. Nothing is written.

## 6. Manage the object

1. Switch the agent to the manage stage of step 2 (**not yet available** on a
   production switch, see above).
2. Switch the manager to the `push-managed` profile:

   ```sh
   kubectl apply --server-side -k config/install/push-managed
   kubectl -n sonic-operator-system rollout status deploy/sonic-operator-controller-manager
   ```

3. Set the object to `Manage`:

   ```sh
   kubectl patch switchvrf bench-z9100-vrfbench --type merge -p '{"spec":{"managementPolicy":"Manage"}}'
   ```

4. Watch the generation go through:

   ```sh
   kubectl get switchconfig -n sonic-switches bench-z9100 -w
   ```

   `GENERATION` increases, then `CONFIGURED`, `RUNNING` and `PERSISTED` become
   `True` and `APPLIED` equals `GENERATION`. The agent applied the generation
   in one transaction, verified it, waited for the manager's confirmation over
   a new connection and only then saved it to `config_db.json`
   ([Transactions](/usage/agent#transactions)). `kubectl get switch
   bench-z9100` shows the same numbers in `CONFIG` and `APPLIED`.

5. Check the object and the switch:

   ```sh
   kubectl get switchvrf bench-z9100-vrfbench -o wide     # Ready True
   ```

   ```sh
   # on the switch
   sonic-db-cli CONFIG_DB keys 'VRF|VrfBench'
   ```

If the generation fails, `kubectl get switchconfig -n sonic-switches
bench-z9100 -o wide` shows `FAILED` and the reason, and the object's `Applied`
condition names what broke. The agent has rolled the generation back and does
not try it again until the `SwitchConfig` changes.

## Going back

- Set the object to `Observe` again: the manager stops writing it, and the VRF
  stays on the switch.
- Delete the object: without `--switchconfig-ownership` (not set in
  `push-managed`) the agent never deletes, so the VRF stays on the switch.
  Remove it there by hand if you want it gone.
- Apply the `observe-only` profile: the manager stops writing to every switch.
