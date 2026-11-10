# CI Workflows

## Workflows

| Workflow | Trigger | Purpose |
|----------|---------|---------|
| `lint.yml` | push to main, PR, manual | golangci-lint |
| `test.yml` | push to main, PR, manual | A `go mod tidy` drift check, the tests with the race detector on Linux, macOS and Windows, and the release build of every platform's archive with GoReleaser (a snapshot, nothing published) |
| `e2e.yml` | push to main, PR, manual, and called by `release.yml` | Two jobs: `ssh` and `sftp` through the plugin against the published sidecar and SSH server images in containers on the runner, and `ssh` through a Kind cluster with the operator, the auth middleware and Traefik, once on the oldest supported operator release and once on the latest |
| `release.yml` | `v*` tag | The end-to-end suites first, then GoReleaser: archives, checksums, GitHub release, build provenance attestation, and the krew manifest when the index token is configured |

## Artifacts

One archive per platform, named `kubectl-workspace_<version>_<os>_<arch>.tar.gz`
(`.zip` on Windows), each holding the binary, `LICENSE` and `README.md`, plus
`checksums.txt`. Platforms: darwin and linux on amd64 and arm64, windows on amd64.

Git tag format: `vX.Y.Z`, or `vX.Y.Z-rc.N` for a release candidate, which GoReleaser
marks as a GitHub pre-release and leaves out of the krew index.

## Release Flow

```
git tag vX.Y.Z && git push upstream vX.Y.Z
  -> e2e.yml, the same suites every pull request runs
  -> lint + unit tests
  -> goreleaser release --clean
      -> dist/: archives, checksums.txt, krew/workspace.yaml
      -> GitHub release with the archives attached
      -> jupyter-infra/krew-index: plugins/workspace.yaml updated, when KREW_INDEX_TOKEN is set
         and the tag is not a pre-release
  -> actions/attest-build-provenance on the archives
```

Secrets: `KREW_INDEX_TOKEN`, a token with write access to `jupyter-infra/krew-index`.
The job's own `GITHUB_TOKEN` creates the release but cannot push to another
repository. While the secret is not set, the release skips the manifest publish and
ships everything else; the manifest still lands in `dist/krew/workspace.yaml`.

Once the index exists, users install from it:

```
kubectl krew index add jupyter-infra https://github.com/jupyter-infra/krew-index.git
kubectl krew install jupyter-infra/workspace
```

Publishing to the central krew-index is a follow-up to consider once the plugin has
matured; the plugin name would then be reviewed against krew's naming guide.

## Testing a release locally

`make release-snapshot` runs GoReleaser without publishing and leaves the archives
and the manifest in `dist/`. krew installs from them:

```
kubectl krew install --manifest=dist/krew/workspace.yaml --archive=dist/kubectl-workspace_<version>_darwin_arm64.tar.gz
kubectl workspace --version
kubectl krew uninstall workspace
```

`KREW_OS` and `KREW_ARCH` test the other platforms' entries of the manifest from one
machine.

## Testing workflow changes

`lint.yml`, `test.yml` and `e2e.yml` run on every pull request, so a change to them is
tested by the PR that carries it; `test.yml`'s snapshot build also exercises
`.goreleaser.yaml` on every PR. `release.yml` only runs on a tag; test a change to it
with a `vX.Y.Z-rc.N` tag on a fork, which publishes nothing to the index. The Makefile
pins what the end-to-end rigs run against: the sidecar image
and the SSH server image (`E2E_SIDECAR_IMAGE`, `E2E_SSH_SERVER_IMAGE`, bumped
together) and the cert-manager and Traefik chart versions. The Kind job lists the
operator versions it runs on in its matrix; the auth middleware image in
`test/e2e/testdata/kind/authmiddleware.yaml` takes the operator version when the
Makefile applies it. `e2e.yml` pins the kind binary. `lint.yml` pins the golangci-lint
version; `.golangci.yml` is in its v2 format.
