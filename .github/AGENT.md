# CI Workflows

## Workflows

| Workflow | Trigger | Purpose |
|----------|---------|---------|
| `lint.yml` | push to main, PR, manual, and called by `release.yml` | golangci-lint |
| `test.yml` | push to main, PR, manual, and called by `release.yml` | A `go mod tidy` drift check, the tests with the race detector on Linux, macOS and Windows, and the release build as a GoReleaser snapshot, nothing published, whose archives the release suite reads and installs with krew |
| `e2e.yml` | push to main, PR, manual, and called by `release.yml` | Two jobs: `ssh` and `sftp` through the plugin against the published sidecar and SSH server images in containers on the runner, and `ssh` through a Kind cluster with the operator, the auth middleware and Traefik, once on the oldest supported operator release and once on the latest |
| `release.yml` | manual, with the version to release | The three workflows above, then GoReleaser: archives, checksums, the GitHub release and its tag, the krew manifest pushed to the index, and a build provenance attestation |

## Artifacts

One archive per platform, named `kubectl-workspace_<os>_<arch>.tar.gz` (`.zip` on
Windows), each holding the binary, `LICENSE` and `README.md`, plus `checksums.txt`.
Platforms: darwin and linux on amd64 and arm64, windows on amd64. The names carry no
version, so `releases/latest/download/<name>` is one URL per platform across releases;
the README's install command depends on it.

Version format: `vX.Y.Z`, or `vX.Y.Z-rc.N` for a release candidate, which becomes a
GitHub pre-release and stays out of the krew index.

## Release Flow

```
gh workflow run release.yml --ref main -f version=vX.Y.Z      (or Actions > Release > Run workflow)
  -> validate: the version format, no tag of that name yet, the run is on main
  -> lint.yml, test.yml, e2e.yml: the checks every pull request runs
  -> release
      -> the tag, in the job's checkout only
      -> the deploy key can push to the krew index, unless the version is a pre-release
      -> goreleaser release --clean
          -> dist/: archives, checksums.txt, krew/workspace.yaml
          -> the GitHub release with the archives; GitHub creates the tag on the released commit
          -> jupyter-infra/krew-index: plugins/workspace.yaml, unless the version is a pre-release
      -> actions/attest: build provenance for the archives
```

Nothing is public before GoReleaser publishes the release, so a run that failed earlier
is started again with the same version; a failure while the archives upload leaves a
draft release behind, to delete by hand. Once the release is published its version is taken. When
the push to the krew index is the step that failed, the archives are attested all the
same, and the run's `dist` artifact holds `krew/workspace.yaml` to commit to the index
as `plugins/workspace.yaml`.

`-f dry_run=true` runs the same checks and builds the same archives under that version
without publishing; it also runs from a branch other than main. The `dist` artifact of
the run holds the archives, the checksums, the release notes and the krew manifest.

The release notes list the commits since the previous tag. A release that follows its
own release candidates therefore lists what changed since the last candidate; edit the
notes on the release page when the full list matters.

Secret: `KREW_INDEX_DEPLOY_KEY`, the private half of a deploy key of
`jupyter-infra/krew-index` with write access (`ssh-keygen -t ed25519 -N ''`, the public
half under the index repository's deploy keys with "Allow write access"). The job's own
`GITHUB_TOKEN` creates the release but cannot push to another repository. GoReleaser
skips the push without failing when the key is empty, so the release job checks the key
before anything is published.

Users install from the index:

```
kubectl krew index add jupyter-infra https://github.com/jupyter-infra/krew-index.git
kubectl krew install jupyter-infra/workspace
```

Publishing to the central krew-index is a follow-up to consider once the plugin has
matured; the plugin name would then be reviewed against krew's naming guide.

## Testing a release locally

`make release-snapshot` runs GoReleaser without publishing and leaves the archives and
the krew manifest in `dist/`. `make test-e2e-release` checks them: the archive of every
platform and what it holds, a krew install of every platform from the manifest, and the
installed plugin run through `kubectl`. To try the result by hand:

```
kubectl krew install --manifest=dist/krew/workspace.yaml --archive=dist/kubectl-workspace_darwin_arm64.tar.gz
kubectl workspace --version
kubectl krew uninstall workspace
```

`KREW_OS` and `KREW_ARCH` select another platform's entry of the manifest.

## Testing workflow changes

`lint.yml`, `test.yml` and `e2e.yml` run on every pull request, so a change to them is
tested by the PR that carries it; `test.yml`'s snapshot build also exercises
`.goreleaser.yaml` on every PR. `release.yml` runs only when started by hand, and GitHub
starts a workflow by hand only once the file is on the default branch; test a change to
it with a dry run from the branch that carries the change. The Makefile
pins what the end-to-end rigs run against: the sidecar image
and the SSH server image (`E2E_SIDECAR_IMAGE`, `E2E_SSH_SERVER_IMAGE`, bumped
together) and the cert-manager and Traefik chart versions. The Kind job lists the
operator versions it runs on in its matrix; the auth middleware image in
`test/e2e/testdata/kind/authmiddleware.yaml` takes the operator version when the
Makefile applies it. `e2e.yml` pins the kind binary. `lint.yml` pins the golangci-lint
version; `.golangci.yml` is in its v2 format. `.tool-versions` pins GoReleaser for
`test.yml` and `release.yml`; `test.yml` pins krew.
