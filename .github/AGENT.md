# CI Workflows

## Workflows

| Workflow | Trigger | Purpose |
|----------|---------|---------|
| `lint.yml` | push to main, PR, manual, and called by `release.yml` | golangci-lint |
| `test.yml` | push to main, PR, manual, and called by `release.yml` | A `go mod tidy` drift check, the tests with the race detector on Linux, macOS and Windows, and the release build as a GoReleaser snapshot, nothing published, which the suite in `test/e2e/release` checks |
| `e2e.yml` | push to main, PR, manual, and called by `release.yml` | Two jobs: `ssh` and `sftp` through the plugin against the published sidecar and SSH server images in containers on the runner, and `ssh` through a Kind cluster with the operator, the auth middleware and Traefik, once on the oldest supported operator release and once on the latest |
| `release.yml` | manual, with the version to release | The three workflows above, then GoReleaser builds the archives, and one job each attests them, publishes the release with its tag after a maintainer's approval, and pushes the krew manifest to the krew index |
| `secret-scan.yml` | push to main, PR, weekly, manual | gitleaks over the full git history; a reviewed finding goes into `.gitleaksignore` with the reason |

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
  -> build: the tag, in the job's checkout only, then goreleaser release --clean --skip=publish
      -> dist/: archives, checksums.txt, the release notes and krew/workspace.yaml, kept
         as the run's dist artifact
  -> attest: build provenance for the archives in checksums.txt
  -> publish: waits for a maintainer's approval, then .github/scripts/publish-release.sh
     pushes the tag for the built commit, creates the release from the dist artifact and
     compares the files the release holds with it
  -> krew-index: .github/scripts/push-krew-manifest.sh commits the manifest to
     jupyter-infra/krew-index as plugins/workspace.yaml, and krew installs the plugin
     from the index the way a user does; skipped for a pre-release
```

Nothing is public before the `publish` job, and the job that builds holds no token that
can write. When a run goes wrong:

| Situation | What to do |
|-----------|------------|
| A job failed | "Re-run failed jobs" runs it again with the jobs after it. The jobs after `build` read the run's `dist` artifact, kept for 30 days. |
| A fix has to land on `main` first, and the tag is not pushed | Reject the earlier run's pending approval, or cancel that run, then start the workflow again with the same version and approve the run on the commit that carries the fix. |
| `publish` failed after it pushed the tag | "Re-run failed jobs": it finds the tag on the built commit, removes a draft that an interrupted upload left, and goes on. A new run of that version stops in `validate` on the tag. |
| `publish` stops because the tag is on another commit | Another run of that version published first, and nothing is left to do. A tag that someone with the deploy key made by hand takes the version: release the next one. |
| `publish` stops because the release holds other files than the run built | Someone with write access replaced a file of the draft before it was published, or published a release of their own on the tag. Delete the release, which takes its version for good, and release the next version. |
| The release is published | Its version is taken: a new run and "Re-run all jobs" stop in `validate`. A bad release is followed by the next patch version. |
| `krew-index` failed | "Re-run failed jobs", at any time: the job leaves the index as it is when the index holds a later version. |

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

The `krew-index` job pushes the manifest to the index's default branch with a deploy
key. krew checks an archive against the checksum in the index and nothing else, so
whoever can push to the index decides what `kubectl krew install` installs. The setup,
once:

1. Create the index repository as public, with a first commit. Its `AGENT.md` describes
   its layout and its checks.
2. Create a key pair with `ssh-keygen -t ed25519 -N '' -f krew-index-key` and add the
   public half as a deploy key with write access on the index's settings page. A key
   added with `gh repo deploy-key add` disappears when the CLI's authorization is revoked.
3. Protect the index's default branch with a ruleset that blocks deletion and force
   pushes and requires a pull request, with deploy keys and the maintainers on its bypass
   list. The job's push then goes through, and every other change is reviewed.
4. In this repository create the environment `krew-index` and, under "Deployment branches
   and tags", choose "Selected branches and tags" and add `main`, so a workflow on another
   branch cannot read the key. The other choice, "Protected branches only", follows branch
   protection rules, which this repository does not use, and GitHub's documentation says
   that every branch can then deploy. Add the private half as the environment's secret
   `KREW_INDEX_DEPLOY_KEY`. Only the `krew-index` job names the environment, so the other
   jobs of a release never receive the key.

To move the index by hand, for example back to an earlier release, commit that release's
`krew/workspace.yaml`, from its run's `dist` artifact, to the index as
`plugins/workspace.yaml`.

## Release Environment

The workflow file cannot guard publishing by itself: a run started on another branch
uses that branch's copy of the file, checks removed or not. The guard therefore sits in
the repository's settings, set up once:

1. Create the environment `release` with `main` as its only deployment branch, chosen as
   for the `krew-index` environment, and the maintainers as required reviewers, and leave
   "Allow administrators to bypass" off. GitHub then starts the `publish` job only for a
   run on `main` and only after an approval. The approver can download the run's `dist`
   artifact first.
2. Create a key pair as for the krew index, add the public half as a deploy key of this
   repository with write access, and the private half as the environment's secret
   `RELEASE_TAG_KEY`. `publish` pushes the release tag with it.
3. Add a tag ruleset that restricts creating, updating and deleting every tag, with
   deploy keys alone on its bypass list. A release needs a tag, so nobody publishes one
   by hand, and a workflow that leaves the environment out has no key to push a tag with.
   The bypass covers every deploy key with write access, so the key of step 2 stays the
   repository's only one.
4. Turn on release immutability in the repository's settings, so that the archives and
   the tag of a published release cannot be changed.

A release run looks the same with the ruleset missing or switched off, so check it once.
This push has to be refused with "Cannot create ref due to creations being restricted":

```
git push https://github.com/jupyter-infra/kubectl-workspace.git HEAD:refs/tags/guard-check
```

The ruleset decides who creates a tag. While `publish` runs, someone with write access can
still replace a file of the draft, or publish a draft of their own once the tag is pushed.
`publish` therefore compares the files of the published release with the built ones and
fails when they differ.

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
attestation, the publishing and the krew index: a release candidate goes through the
first two and leaves the krew index alone.

The Makefile pins what the end-to-end rigs run against: the sidecar image
and the SSH server image (`E2E_SIDECAR_IMAGE`, `E2E_SSH_SERVER_IMAGE`, bumped
together) and the cert-manager and Traefik chart versions. The Kind job lists the
operator versions it runs on in its matrix; the auth middleware image in
`test/e2e/testdata/kind/authmiddleware.yaml` takes the operator version when the
Makefile applies it. `e2e.yml` pins the kind binary. `lint.yml` pins the golangci-lint
version; `.golangci.yml` is in its v2 format. `.tool-versions` pins GoReleaser for
`test.yml` and `release.yml`; `.github/scripts/install-krew.sh` pins krew and its checksum.
`secret-scan.yml` pins gitleaks and its checksum. `.github/scripts/deploy-key.sh` pins
github.com's host key, which GitHub publishes at https://api.github.com/meta; when GitHub
replaces it, `publish` and `krew-index` stop at their first push until the pin is updated.
