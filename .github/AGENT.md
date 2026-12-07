# CI Workflows

## Workflows

| Workflow | Trigger | Purpose |
|----------|---------|---------|
| `lint.yml` | push to main, PR, manual, and called by `release.yml` | golangci-lint |
| `test.yml` | push to main, PR, manual, and called by `release.yml` | A `go mod tidy` drift check, the tests with the race detector on Linux, macOS and Windows, and the release build as a GoReleaser snapshot, nothing published, which the suite in `test/e2e/release` checks |
| `e2e.yml` | push to main, PR, manual, and called by `release.yml` | Two jobs: `ssh` and `sftp` through the plugin against the published sidecar and SSH server images in containers on the runner, and `ssh` through a Kind cluster with the operator, the auth middleware and Traefik, once on the oldest supported operator release and once on the latest |
| `release.yml` | manual, with the version to release | The three workflows above, then GoReleaser builds the archives into a draft release, and one job each attests the archives, publishes the release with its tag and pushes the krew manifest to the krew index |

## Artifacts

A release holds one archive per platform, named `kubectl-workspace_<os>_<arch>.tar.gz`
(`.zip` on Windows), and `checksums.txt` with their SHA-256 sums. Each archive holds the
binary, `LICENSE` and `README.md`. The platforms are darwin and linux on amd64 and
arm64, and windows on amd64. The names carry no version, so
`releases/latest/download/<name>` is one URL per platform across releases; the README's
install command depends on it.

A version is `vX.Y.Z`. With a suffix after a dash, such as `vX.Y.Z-rc.1`, the release
becomes a GitHub pre-release and stays out of the krew index.

## Release Flow

```
gh workflow run release.yml --ref main -f version=vX.Y.Z      (or Actions > Release > Run workflow)
  -> validate: the version format, no tag of that name yet, the run is on main
  -> lint.yml, test.yml, e2e.yml: the checks every pull request runs
  -> release: the tag, in the job's checkout only, then goreleaser release --clean
      -> dist/: archives, checksums.txt, krew/workspace.yaml, kept as the run's dist artifact
      -> a draft release with the archives
  -> attest: build provenance for the archives in checksums.txt
  -> publish: the draft becomes the release, and GitHub creates the tag on the
     released commit
  -> krew-index: .github/scripts/push-krew-manifest.sh commits the manifest to
     jupyter-infra/krew-index as plugins/workspace.yaml, unless the version is a pre-release
```

The release and its tag are not public before the `publish` job. When a job fails,
"Re-run failed jobs" runs it again with the jobs after it: `release` builds again and
GoReleaser replaces the draft it left, and `attest`, `publish` and `krew-index` read what
the `release` job left, the draft's id and the run's `dist` artifact, which is kept for
30 days. A new run with the same version works as well until the release is published.
It replaces the draft, and `publish` in the earlier run then finds no draft under its
id, so a version is published from one run only. Once the release is published its
version is taken: `validate` stops a new run and "Re-run all jobs" on the tag.
`krew-index` leaves the index as it is when the index holds a later version, so it can
run again at any time.

The workflow creates the release itself. A draft release made by hand for the same tag
stops the `release` job until that draft is deleted, because the job could not tell
which of the two drafts to publish.

A dry run goes through the same checks and builds the same archives under the version
without publishing, from main or any other branch:

```
gh workflow run release.yml --ref <branch> -f version=vX.Y.Z -f dry_run=true
```

Its `dist` artifact holds the archives, the checksums, the release notes and the krew
manifest.

The release notes list the subjects of the commits since the nearest tag before the
released commit. When that tag is a candidate of the same release, the notes hold only
what changed since the candidate; edit them on the release page when the full list
matters.

## Krew Index

`jupyter-infra/krew-index` is the krew index users install the plugin from:

```
kubectl krew index add jupyter-infra https://github.com/jupyter-infra/krew-index.git
kubectl krew install jupyter-infra/workspace
```

The `krew-index` job pushes to its default branch with a deploy key. That takes three
steps, once:

- Create the repository as public, with a first commit.
- Create a key pair with `ssh-keygen -t ed25519 -N '' -f krew-index-key` and add the
  public half as a deploy key with write access on the krew index's settings page. A key
  added with `gh repo deploy-key add` disappears when the CLI's authorization is revoked.
- In this repository create the environment `krew-index` with `main` as its only
  deployment branch, so a workflow on another branch cannot read the key, and add the
  private half as its secret `KREW_INDEX_DEPLOY_KEY`. Only the `krew-index` job names the
  environment, so the other jobs of a release never receive the key.

To update the index by hand, commit `krew/workspace.yaml` from the release run's `dist`
artifact to the index as `plugins/workspace.yaml`.

## Testing a release locally

`make test-e2e-release` builds the snapshot into `dist/` with GoReleaser, without
publishing, and runs the suite in `test/e2e/release` on it; `make release-snapshot`
builds alone. To try the built plugin by hand, in a krew root of its own:

```
export KREW_ROOT=$(mktemp -d)
export PATH="$KREW_ROOT/bin:$PATH"
kubectl krew install --manifest=dist/krew/workspace.yaml --archive=dist/kubectl-workspace_darwin_arm64.tar.gz
kubectl workspace --version
```

The archive is the one of this machine's platform, here an Apple silicon Mac. `KREW_OS`
and `KREW_ARCH` select another platform's entry of the manifest.

## Testing workflow changes

`lint.yml`, `test.yml` and `e2e.yml` run on every pull request, so a change to them is
tested by the PR that carries it; `test.yml`'s snapshot build also exercises
`.goreleaser.yaml` on every PR. `release.yml` runs only when started by hand, and GitHub
starts a workflow by hand only once the file is on the default branch; test a change to
it with a dry run from the branch that carries the change. A dry run stops before the
draft release, the attestation, the publishing and the krew index: a release candidate
goes through the first three and leaves the krew index alone. The Makefile
pins what the end-to-end rigs run against: the sidecar image
and the SSH server image (`E2E_SIDECAR_IMAGE`, `E2E_SSH_SERVER_IMAGE`, bumped
together) and the cert-manager and Traefik chart versions. The Kind job lists the
operator versions it runs on in its matrix; the auth middleware image in
`test/e2e/testdata/kind/authmiddleware.yaml` takes the operator version when the
Makefile applies it. `e2e.yml` pins the kind binary. `lint.yml` pins the golangci-lint
version; `.golangci.yml` is in its v2 format. `.tool-versions` pins GoReleaser for
`test.yml` and `release.yml`; `test.yml` pins krew and its checksum.
