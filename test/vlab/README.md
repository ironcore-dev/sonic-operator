# Virtual lab (VLAB)

The virtual lab runs the operator from this checkout against SONiC-VS switches
and checks it with a set of scenarios. The switches are the CLOS lab in
[`test/emulation/clos`](../emulation/clos): SONiC virtual machines on
[Clabernetes](https://containerlab.dev/manual/clabernetes/) in the kind cluster
`clos-lab-kind`. VLAB does not deploy anything itself; it drives that lab's
scripts and adds the manager, the scenarios and artifact collection on top.

The GitHub Actions workflow [`vlab.yml`](../../.github/workflows/vlab.yml) runs
it on demand.

## Layout

| File | Purpose |
| --- | --- |
| `lib.sh` | Settings (overridable from the environment) and helpers |
| `up.sh` | Brings up the lab with `deploy.sh`, makes sure the agents use this checkout's lab CA, installs the CRDs and starts the manager |
| `run.sh` | Runs scenarios and prints a summary |
| `selftest.sh` | Tests `run.sh` and the switch-side scripts of `085` (restore, IPv6 replay) against stubs, without a lab; about a minute |
| `switchlet.sh` | Helpers of the switchlet scenarios `050` to `070` |
| `collect.sh` | Collects logs and object state into `$VLAB_WORK_DIR/artifacts` |
| `down.sh` | Stops the manager and tears the lab down with `destroy.sh` |
| `scenarios/NNN-name.sh` | One scenario per file, run in name order |

### What `up.sh` does

1. Runs `test/emulation/clos/deploy.sh`. On a fresh host that creates the kind
   cluster, builds the SONiC image (cached in `~/.cache/sonic-operator-lab`),
   installs Clabernetes and kube-vip, deploys the topology, starts the agent
   built from this checkout on every switch with mutual TLS on port 57400
   (`redeploy_agent.sh`, write-enabled by default), and creates one `Switch`
   per switch. Against a lab that is already up it only does what is missing.
2. Checks over TLS that every agent presents a certificate from
   `test/emulation/clos/.lab-tls/ca.crt`. If one does not (for example the lab
   was deployed from another checkout), it runs `redeploy_agent.sh`.
3. Installs the CRDs of this checkout (`make install`) and labels the lab's
   `Switch` objects `vlab.sonic.k8c.io/lab=clos`.
4. Builds the manager (`go build ./cmd`) and starts it on the host
   with the lab's client certificate (`SONIC_AGENT_TLS_*`). It runs on the
   host because the switches' load-balancer addresses are on the kind Docker
   network, which the host reaches directly. The manager runs with its
   defaults (observe-only); pass extra flags in `VLAB_MANAGER_ARGS`.

A from-scratch `up.sh` takes about 10 to 15 minutes with the SONiC image
already downloaded. Running `up.sh` again against a running lab restarts the
manager with a fresh build.

## Running locally

Needs Linux with KVM (`/dev/kvm`), Docker, kind, kubectl, sshpass, openssl,
jq, curl, make and Go, and passwordless `sudo` for `docker` (the lab runs
clabverter through `sudo docker run`). Every switch takes 4 GB of RAM and 2
vCPUs; plan for about 25 GB of free disk for the first deployment.

```bash
make vlab-up
make vlab-test                            # all scenarios
make vlab-test VLAB_SCENARIOS=convergence
make vlab-collect
make vlab-down
```

| Variable | Default | Meaning |
| --- | --- | --- |
| `VLAB_TOPOLOGY` | `clos.clab.yml` | Topology in `test/emulation/clos`. `clos-small.clab.yml` runs one spine and one leaf |
| `VLAB_WORK_DIR` | `$TMPDIR/sonic-vlab` or `/tmp/sonic-vlab` | Manager binary, kubeconfig and log, artifacts |
| `VLAB_MANAGER_ARGS` | empty | Extra manager flags, for example `--observe-only=false --allow-network-config` |
| `VLAB_CONVERGE_TIMEOUT` | `600` | Seconds a scenario waits for a switch to converge |
| `VLAB_SCENARIO_TIMEOUT` | `1800` | Seconds `run.sh` gives each scenario. A scenario that needs longer says so with a line `# vlab-scenario-timeout: SECONDS` (`080` asks for 2700). A scenario that times out gets `SIGTERM` and runs its cleanup, with its diagnostics, as for any other failure |
| `VLAB_SCENARIO_KILL_AFTER` | `600` | Seconds a timed-out scenario has for its cleanup before `run.sh` kills it. A scenario whose cleanup needs longer says so with a line `# vlab-scenario-kill-after: SECONDS` (`085` asks for 1800) |
| `VLAB_RUN_DEADLINE` | empty | Seconds since the epoch. `run.sh` starts a scenario only if its timeout and kill grace both fit before then; otherwise the scenario is not started and counts as failed. A timeout is never shortened. The workflow sets it to its `timeout-minutes` minus 15 minutes |
| `VLAB_ENROLLMENT` | empty | `1` sets up switch enrollment for `050` to `070` (see below) |
| `VLAB_CERT_LIFETIME` | `10m` | Lifetime of enrolled switch certificates with `VLAB_ENROLLMENT=1` |
| `VLAB_PROVISIONING_PORT` | `18090` | Port of the provisioning server with `VLAB_ENROLLMENT=1` |

The lab cluster is `clos-lab-kind`; `up.sh` and `down.sh` switch the current
kubectl context to it, because the lab scripts use the current context.
`down.sh` deletes the cluster, the local image registry and the lab TLS
material; the SONiC image cache stays.

### Switch enrollment (`VLAB_ENROLLMENT=1`)

The switchlet scenarios need the cluster side of enrollment, which the
manager refuses to run with the cluster-admin kubeconfig. With
`VLAB_ENROLLMENT=1` (the workflow sets it), `up.sh` also:

1. applies the RBAC, namespaces and admission policies of `config/default`,
   `config/switchconfig`, `config/enrollment` and `config/switch-access`,
   without their Deployments;
2. writes kubeconfigs with bound tokens of the ServiceAccounts
   `sonic-operator-controller-manager` and `sonic-operator-csr-approver` into
   `VLAB_WORK_DIR` (private files, never collected as artifacts);
3. starts the CSR approver (`--enable-csr-approver`) on the host under its
   ServiceAccount, log in `approver.log`;
4. starts the manager under its ServiceAccount, with `--enable-enrollment`,
   `--ztp-mode=generated`, the provisioning server on the kind network's
   gateway address (which the switches reach),
   `--enrollment-apiserver-url` set to the kind control plane's address on
   that network, `--enrollment-certificate-lifetime=${VLAB_CERT_LIFETIME}` and
   `--enable-switchlet-delivery`. Every other scenario then runs against the
   manager with the RBAC it ships with.

The scenarios themselves (helpers in `switchlet.sh`) emulate first boot: the
leaf runs its generated ZTP script, fetched from the provisioning server,
and its agent container is restarted with `--switchlet` and a lab serial
number. The leaf is not reinstalled and SONiC's own ZTP service is not used.
`050` leaves the leaf delivered by its switchlet, `060` keeps it so, and
`070` hands it back to push delivery. `050` and `060` do not hand the leaf
back, not even when they fail: run `070` after them (`060` and `070` enroll
the leaf first if needed), or the lab stays with a switchlet leaf, whose
agent then serves no push delivery. To hand it back, run `070`, or
`up.sh` again on a new lab. `070` proves the hand-back: it adds and removes
a VRF by push and checks both in CONFIG_DB.

## Scenarios

A scenario is an executable Bash script in `scenarios/` named
`NNN-short-name.sh`. It sources `../lib.sh` and exits with:

- `0` when it passes,
- `77` when it is skipped (call `vlab::skip "reason"`),
- `78` (`VLAB_UNCLEAN_CODE`) when it failed and its cleanup left the lab
  unclean, for example backups kept or an agent stopped,
- anything else when it fails.

A scenario that cannot put the lab back writes a cleanup report to
`artifacts/scenarios/NAME-cleanup.log` (`NAME` without the number), with one
line per thing it left that contains `LEFT ON ` and names the manual step,
and exits `78`. `run.sh` treats either one, the exit code or a `LEFT ON `
line, as a lab left unclean: it prints the report and starts no further
scenario; those count as failed ("not started: NAME left the lab
unclean").

`run.sh` runs each scenario with a timeout, stores its output under
`artifacts/scenarios/`, and fails if any scenario failed. `vlab::ssh` sends
keepalives (`ServerAliveInterval=15`, `ServerAliveCountMax=4`), so an ssh
session to a hung switch ends after about a minute instead of holding up the
scenario's cleanup. Scenarios run
against the same lab in order, so each one must leave the lab converged for
the next. After a scenario ends, `run.sh` kills any local process it left
running.

A scenario that times out gets `SIGTERM` and runs its cleanup. If the cleanup
does not finish within the kill grace, `run.sh` kills the scenario. The lab's
state is then unknown, so the remaining scenarios are not started and count
as failed. On Ctrl-C the running scenario gets `SIGINT` and runs its cleanup;
`run.sh` then starts no further scenario and prints the summary. A scenario that writes a cleanup report to
`artifacts/scenarios/NAME-cleanup.log` as it goes (`085`, `090`) has that
report printed: its last line names the step that did not finish, and its
`LEFT ON` lines name the manual steps.

### Manual cleanup after a killed scenario

If a killed scenario wrote no cleanup report, or its report ends in the middle
of a step:

1. Read the scenario's header and its log in `artifacts/scenarios/` for what
   it changes, and how far it got.
2. Delete the Kubernetes objects it created; they carry its name or a
   `vlab.sonic.k8c.io/scenario` label. Wait until their finalizers are gone
   and every `SwitchConfig` has `status.appliedGeneration` equal to
   `metadata.generation`.
3. If it restarted an agent with other flags, redeploy the agent with
   `test/emulation/clos/redeploy_agent.sh`.
4. If it kept backups on a switch (`/root/vlab-*`), first check on that
   switch that no restore or `config reload` is still running, for example
   `pgrep -af 'config reload|vlab-085'`: an `085` restore ignores the end of
   its ssh session and finishes on its own. Then restore from the backups as
   the scenario's header describes. For `085`, follow the `LEFT ON` lines of
   `frr-migration-cleanup.log`. If there are none, the restore did not start
   or did not finish. With the agent and `sonic-operator-host-recovery.timer`
   stopped and no recovery running:
   - check that the network journal's `network.json` differs from the
     backup's only in `FRRMigration|*` records;
   - put back the backup's `network.json` and `frr-migration` directory;
   - copy `/root/vlab-085-config_db.json` to `/etc/sonic/config_db.json` and
     run `sudo config reload -y`;
   - set the VM hostname back;
   - remove the backups;
   - start the timer and redeploy the agent.
5. When in doubt, tear the lab down with `down.sh` and bring it up again.

| Scenario | Status |
| --- | --- |
| `010-convergence` | Every lab `Switch` reports firmware, MAC, SKU and ports, matching what the switch reports over SSH, its interfaces are adopted as `SwitchInterface` objects, and it stays that way through a requeue period with the manager reaching every agent. Extended to `SwitchConfig` in migration step 1 |
| `020-mgmt-route-cut-rollback` | A SwitchConfig generation that routes the replies to the lab host out of a front-panel port is rolled back by the agent's transaction engine within the deadline, reported in `status.failedGeneration` and not attempted again. Needs the agent with `-switchconfig-transactions -transaction-journal-dir /var/lib/sonic-operator-txn` (in `AGENT_ARGS`), the rollback watchdog (`test/emulation/clos/install_watchdog.sh`; the agent refuses to apply without it) and the manager with SwitchConfig delivery and network writes; skipped otherwise |
| `030-rollback-agent-killed` | The same management-path cut as `020`, but the agent container is killed (from a loop on the switch) as soon as it has applied and verified the generation. The independent rollback watchdog restores the switch within the deadline without the agent, the saved configuration stays unchanged, and once the agent is back the generation is reported in `status.failedGeneration` and not retried. Needs what `020` needs and the watchdog installed with `test/emulation/clos/install_watchdog.sh`; skipped otherwise. With the watchdog installed, the agent must also run with `-host-journal-dir /var/lib/sonic-operator-host-journal` (in `AGENT_ARGS`), or it does not start again after the kill |
| `040-brownfield-adoption` | Seeds foreign CONFIG_DB keys and a foreign field on a VRF, then adopts that VRF, creates a VRF and an address on a port that already has the lab's interface configuration, adds a second address (the network engine writes additively, so a change cannot remove an owned address) and deletes all three: created keys go, the adopted keys keep their foreign fields, and every other key stays exactly as before. Wiping the agent's ownership record gives `OwnershipUnknown` on `Configured` and no deletes; with the record back the dropped VRF is deleted, and the annotation `sonic.k8c.io/confirm-ownership` rebuilds a lost record. Restarting the agent with `-write-ceiling=observe-only` refuses and reports a generation with owned keys. Needs the agent with `-switchconfig-transactions` and `-switchconfig-ownership-file` and the manager with `--switchconfig-ownership` (see the scenario header); skipped otherwise |
| `042-vlan-delivery` | A `SwitchVLAN` with `reconcilePolicy: Owned` adopts a VLAN with a foreign member, adds a port, replaces it by another, and the freed port moves to a second VLAN; the foreign member stays. With `vlanmgrd` halted a removal does not take effect, and the generation is rolled back, reported in `status.failedGeneration` and not saved. Deleting the `SwitchVLAN`s keeps the VLANs. The lab addresses of three ports without a link are removed for the scenario and restored. Needs what `040` needs; skipped otherwise |
| `044-port-adoption` | A `SwitchInterface` with `managementPolicy: Manage` adopts the MTU of a port without a link through a SwitchConfig generation; the port row stays as it is. An MTU that differs from the configured one is refused: the generation is rolled back, reported in `status.failedGeneration` and not saved, and the next correct one is applied. Needs what `040` needs; skipped otherwise |
| `045-kubectl-sonic` | `kubectl sonic status` lists every lab switch with the state, delivery, SwitchConfig generation and applied generation the objects hold, and `kubectl sonic status SWITCH` shows `Configured` True. `kubectl sonic diff` of a push-delivered switch writes only its `SwitchCommand` (owned by the `Switch`) and reports that the switch did not answer; diff against a switchlet needs `050`. Needs the manager with `--enable-switchconfig-compiler --deliver-switchconfig`; skipped otherwise |
| `046-management-system` | A `SwitchManagement` whose addresses drop the switch's agent address is refused before anything is sent (`ManagementAddressChange`). A `SwitchSystem` with an NTP server is delivered as an entry of the switch's SwitchConfig generation and applied inside the agent's transaction engine; the lab's SONiC-VS switches have no qualified host profile and the agent runs in its distroless image, so the agent refuses it and the generation is rolled back, reported in `status.failedGeneration`, and neither CONFIG_DB nor the saved configuration changes (on a switch that can apply it, the NTP server is checked in CONFIG_DB and the saved configuration instead). Deleting the object gives a generation that applies. The scenario sets the Switch's `spec.macAddress` (a placeholder in the lab) to the MAC address in its status for the host kinds, and puts the placeholder back. Restarts the agent with `host` added to its write ceiling and with its own flags at the end, as `040` does. Needs what `040` needs and the manager with `--allow-host-config`; skipped otherwise |
| `047-port-breakout` | A `SwitchPortBreakout` in `Observe` policy on a lab port is reported as not observable from the published agent image, with a message that names `python3`, and neither the port layout in CONFIG_DB nor the saved configuration changes. The lab's SONiC-VS platform has no `platform.json` and no `BREAKOUT_CFG`, so no breakout can be changed or rolled back in the lab (see `docs/usage/breakout.md`). Skipped when the agent image contains `python3` |
| `048-image-kinds` | The agent runs the published image (no `sh`, `ip`, `docker`, `python3` or `systemctl`) without SONiC container access and says so in its log. A `SwitchPortChannel` with a lab port as member and a `SwitchL3Interface` on a loopback are applied through one SwitchConfig generation; both kinds must be verified in effect, from Redis (`STATE_DB` `LAG_TABLE` of `tlm_teamd`) and netlink, or the generation would roll back. Deleting both objects deletes what they created; the lab's interface configuration of the port is restored. A `SwitchStaticRoute`, whose checks need the `bgp` container, is then refused before anything is written: its generation fails and is not applied, `STATIC_ROUTE` never gets the route and `config_db.json` is unchanged (#159). MLAG (two leaves) and EVPN (FRR in unified mode and container access) are not covered by the small topology. Needs what `040` needs; skipped otherwise |
| `050-enrollment` | A lab leaf with no key and no bootstrap gets a provisioning window, runs its generated ZTP script and starts its agent as switchlet. It redeems the join token, the CSR approver approves the request and writes the switch's RBAC, and the switchlet applies a SwitchConfig generation with a VRF: Applied and Persisted, in CONFIG_DB and `config_db.json`, and `kubectl sonic status` shows the switchlet connected and the generation applied. The switch's certificate reads its own SwitchConfig and not another switch's; the join token gets 401 from kube-apiserver and 409 with `EnrollmentConflict` on a second redemption; neither the token nor a private key shows in the logs or events. Leaves the leaf delivered by its switchlet |
| `055-switchlet-show` | The switchlet leaf from `050` is restarted with `--switchlet-commands` and SONiC container access (the Docker socket mounted). `kubectl sonic show SWITCH bgp-summary` and `ip-route` return FRR's JSON from `vtysh` in the `bgp` container, run through the Docker Engine API: the published agent image has no docker CLI. The switchlet is then restarted as `050` left it. Needs `VLAB_ENROLLMENT=1`; skipped otherwise, and when the agent image has a docker CLI |
| `060-revocation` | Bumping `spec.provisioningGeneration` of the switchlet leaf cuts the old identity's access at once (403 for the switch's own SwitchConfig and Lease, no RBAC grant left). The switchlet logs the refused Lease renewal and the manager reports `SwitchletConnected` False. A generation written after the revocation does not reach the switch, and the other switches still apply new generations by push. ZTP in the new window lets the running switchlet re-enroll as the next identity, which applies the generation it missed |
| `070-certificate-rotation` | With 10-minute certificates the switchlet renews its certificate through its renewal request before the old one expires; the manager reports it connected and the Lease renewed without a gap until a minute after the old certificate expired, and a new generation applies with the new certificate. Hands the leaf back to push delivery, revokes its switchlet identity and adds and removes a VRF by push, checked in CONFIG_DB |
| `080-upgrade` | On a spine, the docker agent is replaced by the agent built from this checkout running natively from the unit the artifact lifecycle generates. A `SwitchArtifact` (`managementPolicy: Manage`, `AgentRestart`) declares the bootstrap (the supervisor and a baseline policy for the lab's image that accepts the agent builds A and B) and bundle A, which is confirmed. Declaring binary B restarts the agent under the supervisor and is confirmed over a fresh mTLS connection. A bundle with a TLS pair from another CA is installed, never confirmed and rolled back by the supervisor within the five-minute deadline; the switch serves B with the lab certificate again and the controller does not stage the candidate again. A new generation with the confirmed content is confirmed. Then the `SwitchArtifact` is handed over to a `SwitchArtifactRollout` that selects the spine (stage `canary`) and a second switch (with an `Observe` `SwitchArtifact` handed over as well), batch size 1, with the TLS pair retained per switch and a client CA the manager is not signed by in the template: the spine rolls it back, the rollout pauses with reason `Failed` naming the spine and the artifact identity, and the second switch's `SwitchArtifact` is never written. With the second switch out of the selection, the lab CA in the template and a resume, the spine is confirmed and the rollout is `Complete`. The switchlet as an artifact ([#167](https://github.com/kubermatic-labs/sonic-operator/issues/167)) and the watchdog upgraded separately ([#168](https://github.com/kubermatic-labs/sonic-operator/issues/168)) do not exist yet; the scenario logs a `SKIP part` line for each. At the end the docker agent runs again. Needs the manager with `--observe-only=false --allow-artifacts`; skipped otherwise |
| `085-frr-migration` | On a spine, the routing configuration is removed (only empty routing migrates) and the agent is restarted with `frr-migration` in its write ceiling and `-sonic-container-socket /var/run/docker.sock`, so it runs the `bgp` container's commands through the Docker Engine API and restarts `bgp.service` over D-Bus. A `SwitchFRRMigration` migrates Traditional to Unified after its preview was approved (`frr_mgmt_framework_config` true, `docker_routing_config_mode` unified in CONFIG_DB and `config_db.json`, `frrcfgd` running, only `bgp.service` restarted) and back to Traditional with a fresh approval. At the end, once the resource is gone, the agent and the watchdog (its timer and a run in progress) are stopped, the migration's `FRRMigration|*` record and storage are taken out of the network journal (refused if any other record changed during the scenario), the configuration from before the scenario is put back and reloaded, the watchdog's timer is started again, the IPv6 addresses and routes of the VM's interfaces are replayed from a snapshot (without SLAAC addresses and routes from router advertisements) and checked, and the agent is restarted with its own flags. If the resource stays (a pending recovery), the switch is left as it is, the backups are kept and the scenario fails. The restore refuses if any other network journal record, the host journal, or the ownership record's claims other than `FRRMigration/*` changed during the scenario, or if a SwitchConfig, host or network transaction is pending; the scenario does not start with one pending either. A SwitchConfig transaction still in flight at the end (the manager delivers a new generation once the resource is gone) is first given up to 300 s to be confirmed or rolled back, with the agent and the watchdog running; the last check and the agent's stop hold the txn journal's lock, so no transaction begins in between, and the journal is checked again after the stop. A SwitchConfig generation latched as failed during the scenario is reported as left on the switch. If the restore refuses or fails, the agent stays stopped, the switch and the backups are left as they are, the cleanup report names the manual steps in `LEFT ON` lines, and the scenario exits `78`, so `run.sh` starts no further scenario; the next run refuses to start while those backups exist. Each cleanup step is written to `artifacts/scenarios/frr-migration-cleanup.log` as it goes. The agent's log from before the restart is kept in the artifacts. Needs the manager with `--allow-frr-migration`; skipped otherwise |
| `090-staged-rollout` | A leaf (stage `canary`) and a spine join a `Fabric` with `spec.rollout.batchSize: 1`. A change that adds a VRF on both switches is applied batch by batch: the spine's `SwitchConfig` is not written before the leaf applied its generation with `Configured`, `Running` and `Persisted` True, and no batch lists two switches. A second change adds another VRF on both and a leaf port MTU the agent refuses: the leaf rolls it back (`status.failedGeneration`), the rollout pauses with reason `Failed` and lists the leaf in `status.rollout.failed`, and the spine keeps its previous `SwitchConfig` generation with the new revision in `status.pendingSwitchConfig`, its CONFIG_DB and saved configuration unchanged. `spec.rollout.abort` holds the leaf's fix as well; `spec.rollout.resume` releases the leaf, then the spine, and the rollout is `Complete`. At the end, also on failure, `spec.rollout` is removed, the scenario's objects, labels and the `Fabric` are deleted, and both `SwitchConfig`s are back on their spec from before the scenario and applied. Needs what `040` needs and the manager with `--switchconfig-staged-rollout`; skipped otherwise |

A `Switch` is `Ready` as soon as the controller accepts it, also when its
agent is unreachable, so scenarios must not rely on `Ready` alone.

To add a scenario, replace the `vlab::skip` line in its placeholder, or add a
new file with a free number.

## CI

`.github/workflows/vlab.yml` runs on `workflow_dispatch`, every night
against `feat/switchlet`, and on pull requests to `main` and `feat/switchlet`
that are ready for review. Draft pull requests are skipped, and so are pull
requests that change only Markdown files or `docs/`. A new push cancels the
run for the older head. It is not a required check. The inputs select the ref to test (empty: the ref the workflow
runs on), scenarios, the topology and a runner label, and whether a failure
opens or updates the nightly failure issue. The ref must match
`^[A-Za-z0-9._/-]+$`, and the runner is a choice (only `ubuntu-latest` for
now). The checkout does not keep the token (`persist-credentials: false`), so
the lab and scenario code of the tested ref cannot read it.

GitHub runs a `schedule` only from the default branch's workflow files. Until
this workflow is on `main`, `main`'s `vlab-nightly.yml` dispatches it on
`feat/switchlet` every night with `report-failures`; remove that file once this
one is on `main`. A failed nightly run fails, and its `report` job (the only
job with `issues: write`) opens an issue titled `Nightly VLAB fails on
feat/switchlet`, or comments on the open one, with the run's link and result.
It also reports a lab job that hit its `timeout-minutes` or was cancelled,
which GitHub reports as `cancelled` rather than `failure`.

The default `small` topology (two switches) is sized for a standard 4 vCPU / 16 GB runner; the full `clos`
topology needs a larger runner. Artifacts are uploaded on every run, including
failed ones.

The workflow sets `AGENT_ARGS` and `VLAB_MANAGER_ARGS` (transaction engine,
ownership record, SwitchConfig delivery, network writes and the manager's host writes) and installs the
rollback watchdog after the lab is up, so `020`, `030`, `040`, `042`, `044` and `046` run instead
of skipping. It also sets `VLAB_ENROLLMENT=1`, so `050`, `060` and `070` run, and
`--allow-artifacts`, so `080` runs.
These flags are off by default in the product.
