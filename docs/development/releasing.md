# Releasing

A release is a `v*` tag on `main`. Pushing the tag starts two workflows:

- `.github/workflows/publish-docker.yml` builds, pushes, signs and attests the
  two container images.
- `.github/workflows/release.yml` builds the binaries, writes checksums and an
  SBOM, signs the checksums, attests the build provenance and attaches
  everything to the **draft** release that release-drafter prepared for the
  tag.

Nothing publishes the release automatically: `release-drafter.yml` runs
release-drafter without `publish: true`, and `release.yml` only uploads
assets to the draft. A maintainer reviews the draft and publishes it by hand.

> [!NOTE]
> The release workflow has not run yet. Do a [dry run](#dry-run) first and go
> through [What the first run must check](#what-the-first-run-must-check).

## What a release contains

| Asset | What it is |
| --- | --- |
| `host-artifact-agent-linux-amd64` | The switch agent (`cmd/agent`) |
| `host-artifact-supervisor-linux-amd64` | The artifact supervisor (`cmd/artifact-supervisor`) |
| `host-artifact-watchdog-linux-amd64` | Host recovery, the independent rollback watchdog (`cmd/host-recovery`) |
| `host-artifact-controller-linux-amd64` | The manager (`cmd`), the same build the release metadata records |
| `host-artifact-v1-<sha256>.json` | The `host-artifact-v1` release metadata for these four binaries, as `hack/host-artifact-release` writes it. `<sha256>` is the SHA256 of the file. |
| `kubectl-sonic-{linux,darwin}-{amd64,arm64}` | The kubectl plugin |
| `sonic-operator-<version>.spdx.json` | SPDX SBOM of the Go modules in all the binaries above |
| `images.txt` | The two container images of the release, pinned by digest |
| `SHA256SUMS` | SHA256 of every asset above |
| `SHA256SUMS.sigstore.json` | Keyless cosign signature of `SHA256SUMS` (Sigstore bundle) |

The container images are
`ghcr.io/kubermatic-labs/sonic-operator-controller-manager` and
`ghcr.io/kubermatic-labs/sonic-agent`, tagged `<version>` (for example
`v0.1.0`) and `<version without v>` (`0.1.0`), for linux/amd64 and
linux/arm64. Use the digests from `images.txt`, not the tags.

The host artifact binaries exist for Linux amd64 only: the release metadata
generator (`internal/releasebundle`) refuses any other architecture.

`provisioning-server` is not released. The manager serves ZTP and ONIE itself
(`--http-server-address`), with enrollment and CSR approval; the standalone
`cmd/provisioning-server` is a legacy development tool.

Every binary reports its build: `<binary> --version` prints the version (the
tag), the commit and the Go version; the manager, the agent and the
supervisor also log it at start. `--release-info` (agent, supervisor,
watchdog, manager) prints the release capabilities and the source commit.

## Before you release

1. **The lab is green on the commit you release.** Take the newest nightly
   `vlab.yml` run on `main`, or start one on that commit, and read its result
   from the log:

   ```sh
   gh run list --repo kubermatic-labs/sonic-operator --workflow vlab.yml --branch main --limit 5
   gh run view <id> --repo kubermatic-labs/sonic-operator --log | cut -f3- | cut -c30- | grep -E '^passed '
   ```

   Every scenario must pass. Do not release over a red or flaky lab run
   without an issue that explains the failure.
2. **CI is green on that commit**: tests, integration tests, lint, codegen.
3. **The notes are right.** release-drafter keeps one draft release for the
   next version, built from the merged pull requests and their labels. Open
   it under *Releases*, correct labels on pull requests that ended up in the
   wrong section (the draft updates with the next push to `main`), and edit
   the text. Add an *Upgrade notes* section for anything a user must do: new
   flags, changed defaults, CRD changes, manual steps on switches.
4. **Choose the version.** The project is pre-1.0 and the API is `v1alpha1`:
   - a new minor (`v0.2.0`) for new features and for any breaking change,
     including CRD changes that need user action;
   - a new patch (`v0.1.1`) for fixes only;
   - a pre-release (`v0.2.0-rc.1`) to test the pipeline or a candidate on
     real switches.

   release-drafter suggests a version from the `major`, `minor` and `patch`
   labels (default: patch). If you choose a different one, edit the draft so
   that its **tag** is the version you will push (the title follows the same
   pattern, `v<version>`). The release workflow refuses to run without
   exactly one draft whose tag matches.
5. **Release fixes that must never be rolled back below.** If the release
   contains a fix that switches must not fall below, add its full commit to
   `releasebundle.Floors` (or `ImportedMACFloors`) in
   `internal/releasebundle/release.go` in a pull request before you tag.

## Tag

Tag the commit of `main` that the lab ran on. Use an annotated tag and,
if you can, sign it:

```sh
git fetch origin
git tag -s v0.1.0 -m "sonic-operator v0.1.0" <commit>   # or -a without a signing key
git push origin v0.1.0
```

The workflow refuses a tag that is not a semantic version or whose commit is
on neither `main` nor a `release-*` branch.

Do not merge into `main` between pushing the tag and publishing the draft:
release-drafter rewrites the draft on every push to `main`, and a merged
`minor` or `major` label can move the draft to another version.

## What the workflows do

`release.yml`, jobs in order:

| Job | Permissions | What it does |
| --- | --- | --- |
| Prepare | `contents: read` | Checks the tag and decides whether this run publishes. |
| Host artifact binaries | `contents: read` | `make host-artifact-release`: builds the four binaries from the clean checkout (`CGO_ENABLED=0`, `-trimpath`, `-buildvcs=true`, `-ldflags='-s -w'`, no build cache) and runs `hack/host-artifact-release` on them, with the agent as its own fallback. Rebuilds them with an empty build cache and compares the bytes. Checks that each binary reports the tag and commit. |
| kubectl-sonic | `contents: read` | `make release-kubectl-sonic`: builds the plugin for linux and darwin, amd64 and arm64. |
| Container image digests | `contents: read`, `packages: read` | Publishing runs only. Waits (up to 80 minutes) until `publish-docker.yml` has pushed **and signed** both images for the tag, verifies the signatures and writes `images.txt`. |
| Checksums and SBOM | `contents: read` | Generates the SBOM with syft and writes `SHA256SUMS`. |
| Sign and attest | `contents: read`, `id-token: write`, `attestations: write` | Publishing runs only. Signs `SHA256SUMS` with cosign (keyless, GitHub OIDC), verifies the signature and creates a SLSA build provenance attestation for every file in `SHA256SUMS`. |
| Attach to the draft release | `contents: write` | Publishing runs only. Finds the one draft release for the tag and uploads all assets to it. It refuses a release that is already published. |

`publish-docker.yml` builds the manager and agent images for linux/amd64 and
linux/arm64 with BuildKit provenance and SBOM attestations, signs each pushed
image with cosign and attests its build provenance. It does this on every
push to `main` and every `v*` tag. Pull request images (label `ok-to-image`)
are not signed.

When both workflows are green, open the draft release, check the assets and
the notes, and publish it.

### If a run fails

Fix the cause, then run **Release** again from the *Actions* tab on the tag
(*Use workflow from* → the tag) with **dry-run unchecked**. It replaces the
assets of the draft. A failure in the code itself needs a new commit and a
new version; never move a pushed tag.

## Dry run

Run **Release** from the *Actions* tab on `main` (or any branch or tag) with
**dry-run checked** (the default):

```sh
gh workflow run release.yml --repo kubermatic-labs/sonic-operator --ref main -f dry-run=true
```

A dry run runs every build and check, the reproducibility comparison, the
release metadata generator and the SBOM, and keeps the result as workflow
artifacts for 14 days. It signs nothing, creates no attestation, waits for no
image and uploads nothing to a release. On a branch the version is the
output of `git describe`, for example `v0.1.0-3-g1234abc`, or a commit when
there is no tag yet.

To try the release metadata locally, from a clean checkout:

```sh
make host-artifact-release HOST_ARTIFACT_RELEASE_OUT=/tmp/host-artifact-release
make release-kubectl-sonic
```

Use a plain clone for this, not a git worktree that lies inside another
checkout: Go then stamps the outer checkout's commit and `vcs.modified=true`,
and the release metadata generator refuses the build.

### What the first run must check

The workflow has only been checked with actionlint. Its make targets, the
release metadata generator, the rebuild comparison, the version check, syft
and `SHA256SUMS` were run locally with Go 1.26. The first dry run and the
first real release must confirm:

- the reproducibility comparison passes on the runner;
- the binaries report the tag as their version (Go stamps it from the tag
  only when the checkout has the tag and is clean);
- the SBOM lists the Go modules of the binaries (the job fails under 20
  packages);
- `actions/download-artifact` puts all build artifacts flat into `dist/`;
- on the first tag: `publish-docker.yml` signs the images, the image job
  finds and verifies them, `cosign verify-blob` succeeds in the sign job,
  `actions/attest` accepts `SHA256SUMS` as `subject-checksums`, and `gh
  release upload` finds the draft release by its tag.

A pre-release tag such as `v0.1.0-rc.1` is a good first real run.
release-drafter does not draft pre-releases, so create the draft first, then
push the tag:

```sh
gh release create v0.1.0-rc.1 --repo kubermatic-labs/sonic-operator --draft --prerelease \
  --title v0.1.0-rc.1 --notes "Release candidate" --target main
```

## Verify a release

Download the assets you need plus `SHA256SUMS` and
`SHA256SUMS.sigstore.json`. With [cosign](https://docs.sigstore.dev/cosign/system_config/installation/) v3, which the workflow signs with:

```sh
VERSION=v0.1.0
cosign verify-blob SHA256SUMS \
  --bundle SHA256SUMS.sigstore.json \
  --certificate-identity "https://github.com/kubermatic-labs/sonic-operator/.github/workflows/release.yml@refs/tags/${VERSION}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
sha256sum --check --ignore-missing SHA256SUMS
```

The build provenance of any asset, with the GitHub CLI:

```sh
gh attestation verify host-artifact-agent-linux-amd64 --repo kubermatic-labs/sonic-operator
```

The container images, by the digests in `images.txt`:

```sh
cosign verify "ghcr.io/kubermatic-labs/sonic-operator-controller-manager@sha256:<digest>" \
  --certificate-identity "https://github.com/kubermatic-labs/sonic-operator/.github/workflows/publish-docker.yml@refs/tags/${VERSION}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
gh attestation verify oci://ghcr.io/kubermatic-labs/sonic-operator-controller-manager@sha256:<digest> \
  --repo kubermatic-labs/sonic-operator
```

## From a release to a SwitchArtifact

The release assets are the inputs of [site artifacts](../site-artifacts.md):

1. Verify the release as above.
2. Check the four host artifact binaries against the release metadata
   `host-artifact-v1-<sha256>.json`, which records their SHA256, sizes,
   source commit and capabilities:

   ```sh
   jq -r '.builds | to_entries[] | "\(.value.sha256)  host-artifact-\(.key)-linux-amd64"' host-artifact-v1-*.json | sha256sum --check
   ```

3. Generate the source manifests and the immutable ConfigMaps from a checkout
   of the release tag (the generator checks the source commit against the
   repository):

   ```sh
   git checkout v0.1.0
   go run ./hack/host-artifact-sources \
     --release host-artifact-v1-<sha256>.json --baseline "$BASELINE_NAME" \
     --profile config/agent/profiles/<profile>.json \
     --agent host-artifact-agent-linux-amd64 \
     --supervisor host-artifact-supervisor-linux-amd64 \
     --watchdog host-artifact-watchdog-linux-amd64
   ```

4. Continue with [Publishing](../site-artifacts.md#publishing): create the
   ConfigMaps, bind their UIDs in the `SwitchArtifact` and roll out.

The release metadata always carries `reviewRequired: true`: a release
describes a build; it does not authorize deploying it to a switch.

The release metadata lists the release's own agent as its only fallback. A
site that must keep an older agent as an accepted fallback generates its
metadata itself with `--fallbacks`, from a checkout of the release tag and
the two agent binaries; see [Building a release and
sources](../site-artifacts.md#building-a-release-and-sources).
