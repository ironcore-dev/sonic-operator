# AGENTS.md

Guidance for coding agents, and for humans, working in this repository. The
product documentation is in [docs/](docs/). This file covers how to change
the code safely and how to check a change.

## What this is

A Kubernetes operator (kubebuilder, API group `sonic.k8c.io`) that configures
SONiC switches, plus the agent that runs on each switch.

| Path | What it is |
| --- | --- |
| `api/v1alpha1` | CRD types. Generated from them: `zz_generated.*`, the applyconfigurations, the CRDs in `config/crd` and `docs/api-reference/api.md` |
| `cmd/` | Binaries: the manager (`main.go`), `agent`, `agent_cli`, `kubectl-sonic`, `provisioning-server`, `host-recovery` and `artifact-supervisor` |
| `internal/controller` | Manager controllers: Switch, SwitchConfig delivery, the intent compiler, SwitchArtifact and its rollouts, the CSR approver and switch access |
| `internal/agent/txn` | The agent's transaction engine: snapshot, journal, watchdog, apply, verify, confirm and rollback |
| `internal/agent/sonic` | CONFIG_DB backends: the network journal and ownership, the breakout journal and the host journal |
| `internal/agent/agent_server` | The agent's gRPC server |
| `internal/switchlet` | The switchlet, which delivers configuration on the switch side when the switch enrolls itself |
| `internal/enrollment`, `internal/ztp`, `internal/onie` | Enrollment, ZTP script rendering and ONIE |
| `test/vlab` | The virtual lab: SONiC-VS VMs, the scenarios and `run.sh`. See [test/vlab/README.md](test/vlab/README.md) |
| `test/e2e` | Kind-based e2e tests |

Active development happens on the integration branch **`feat/switchlet`**,
not on `main`. Unless you are told otherwise, branch from
`origin/feat/switchlet` and open pull requests against it.

Merging into `feat/switchlet` does not close issues through `Fixes #N`.
Close them by hand after the merge.

## Safety rules for switch-side changes

The agent writes to production switches. Every change to the agent, the
transaction engine, the journals or the delivery path must keep these three
properties. Reviews check exactly these:

1. **No foreign configuration is lost.** Keys and fields the operator did not
   create or adopt are never deleted or overwritten. When in doubt, refuse
   and report instead of writing.
2. **No unconfirmed change is saved.** Nothing reaches `config_db.json`, or
   any other persisted state, until the generation is confirmed.
3. **A rollback always finishes, or stops with a clear report.** A rollback
   that cannot finish safely stops, changes nothing further, and names the
   rows and the manual step.

In practice this means:

- Check before you write, and make the write conditional on what you
  checked. The CONFIG_DB compare-and-swap scripts compare against the snapshot
  the checks ran on.
- Fail closed. An unreadable journal, an unknown state or an unexpected row
  is a refusal, never "nothing to do".
- Every refusal names what it found and what the operator has to do.
- New table groups must pass the shared crash suite in
  `internal/agent/txn/txntest`. See `TestNetworkTransactionGroupSuite` for an
  example.
- A regression test must fail on the code from before your fix. Check that
  it does.

## Build and check

The Go version is set in `go.mod`. The Makefile downloads the tools
(controller-gen, envtest, golangci-lint) into `bin/`.

```sh
make generate manifests docs   # after any change in api/ or to kubebuilder markers
make fmt vet
make lint                      # golangci-lint; must report 0 issues
make test                      # unit and envtest tests, without e2e
make test-integration          # the tests with the `integration` build tag
make vlab-lint                 # bash -n, shellcheck and actionlint for the lab scripts
```

CI fails if generated files are stale (`check-codegen.yml`). Commit the
generated files together with the change that needs them.

### Tests: what to know

- The controller tests use envtest. Set `KUBEBUILDER_ASSETS` (the `make`
  targets do this) and give them time: `go test -timeout 30m
  ./internal/controller/`.
- The integration tests in `internal/agent/sonic` take 12–13 minutes. Use
  `-timeout 30m` or more.
- Without `SONIC_TEST_REDIS_SERVER`, every integration test starts its own
  Redis container. That is slow, and a killed test run leaves its containers
  running. Install `redis-server` and set
  `SONIC_TEST_REDIS_SERVER=$(command -v redis-server)`, as CI does.
- A killed envtest run leaves `etcd` and `kube-apiserver` processes and
  `/tmp/k8s_test_framework_*` directories behind. Stop the processes and
  remove the directories.
- If `/tmp` is small, for example a tmpfs with a quota, envtest fails with
  "disk quota exceeded" or etcd does not start. Point `TMPDIR` at a directory
  on a real disk, and remove that directory afterwards.
- Do not run `go clean -cache` while other builds or tests may be running on
  the same machine. It breaks them.
- Before you start a long test again, check whether an earlier run of it is
  still writing its output.
- The intent compiler tests have optional heavier runs. See
  [docs/development/dev-workflow.md](docs/development/dev-workflow.md).

## Virtual lab

The lab in `test/vlab` runs the manager and real agents against SONiC-VS VMs.
`.github/workflows/vlab.yml` runs it:

- on pull requests to `main` and `feat/switchlet` that are **ready for
  review**. Drafts are skipped, and so are pull requests that change only
  Markdown files or `docs/`;
- every night on `feat/switchlet`;
- on demand.

A run takes about 75–95 minutes.

- Read the result from the log, not from the artifacts:
  `gh run view <id> --log | cut -f3- | cut -c30- | grep -E '^passed '`.
  Don't download lab artifacts to shared places: they can contain lab
  credentials.
- The scenario conventions are in the README. If a scenario's cleanup leaves
  the lab unclean, it prints one `LEFT ON <switch>: …` line per leftover,
  naming the manual step, and exits `78`. `run.sh` then stops.
- A scenario that needs longer than the default 600 s to clean up declares
  `# vlab-scenario-kill-after: SECONDS` in its header.
- `test/vlab/selftest.sh` tests `run.sh` and the switch-side cleanup of
  scenario `085` against stubs, without a lab, in about a minute. Run it when
  you change either of them.
- A failure in a scenario your change does not touch can be a flake or a
  known issue on the base branch. Read that scenario's log before you change
  your code.

## Git and pull requests

- One topic per branch and pull request. Touch only the files the change
  needs.
- Never force-push a shared branch, and never push directly to `main` or
  `feat/switchlet`.
- Never use a bare `git stash`: the stash is shared between worktrees. Use a
  WIP commit instead, or `git stash push -m <unique-tag>` and then apply and
  drop that entry by its SHA.
- Keep a pull request as a draft while you work on it. Mark it ready only when
  it is done, because that starts the lab.
- The PR description lists:
  - the changes;
  - how they were tested;
  - for anything that touches the switch, a **Safety** section saying which
    of the three properties the change affects and why each still holds.
- New files carry the same SPDX license header as their neighbours.
  `make check-license` checks Go files; for other files, copy the header of
  an existing file of the same kind, or list the path in `REUSE.toml`.

## Docs

User-facing behaviour is documented in `docs/usage/`. When a change alters
what a user sees, such as a new refusal, a new condition reason, a new flag or
a manual step, update the matching page in the same pull request.

Write refusal and error messages so that an operator can act on them without
reading the code.
