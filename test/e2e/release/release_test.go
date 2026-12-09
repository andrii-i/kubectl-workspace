//go:build e2e

/*
Copyright (c) Amazon Web Services
Distributed under the terms of the MIT license
*/

// Package release checks what a release hands to users: the archives GoReleaser
// writes into dist/, the krew manifest next to them, and the krew index the release
// workflow pushes that manifest to. `make test-e2e-release` builds them as a snapshot,
// without publishing; this package reads the archives, installs the plugin from the
// manifest with krew for every platform, runs the one for this machine through
// kubectl, has krew install and upgrade it from an index the workflow's push script
// filled, runs the workflow's publish script against a stand-in repository, and runs the
// README's install commands against the archives.
package release

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/jupyter-infra/kubectl-workspace/internal/sshconfig"
	"github.com/jupyter-infra/kubectl-workspace/internal/testutil"
	"github.com/jupyter-infra/kubectl-workspace/test/e2e/internal/harness"
)

const (
	plugin  = "kubectl-workspace"
	linux   = "linux"
	windows = "windows"
	// rootOwner is how an archive entry's owner reads when user and group are root.
	rootOwner = "root(0):root(0)"
)

// dist is GoReleaser's output directory at the module root and manifest the krew manifest
// inside it. pushScript and publishScript are what release.yml runs to push that manifest
// to the krew index and to publish the release; readme holds the install commands.
var (
	root          = filepath.Join("..", "..", "..")
	dist          = filepath.Join(root, "dist")
	manifest      = filepath.Join(dist, "krew", "workspace.yaml")
	pushScript    = filepath.Join(root, ".github", "scripts", "push-krew-manifest.sh")
	publishScript = filepath.Join(root, ".github", "scripts", "publish-release.sh")
	readme        = filepath.Join(root, "README.md")
)

// platform is an operating system and architecture a release ships for.
type platform struct{ os, arch string }

var (
	platforms = []platform{
		{"darwin", "amd64"},
		{"darwin", "arm64"},
		{linux, "amd64"},
		{linux, "arm64"},
		{windows, "amd64"},
	}
	host = platform{runtime.GOOS, runtime.GOARCH}
)

func (p platform) String() string { return p.os + "_" + p.arch }

// archive is the path of the platform's archive in dist/.
func (p platform) archive() string {
	extension := ".tar.gz"
	if p.os == windows {
		extension = ".zip"
	}
	return filepath.Join(dist, plugin+"_"+p.String()+extension)
}

// binary is the name of the plugin's file inside the archive.
func (p platform) binary() string {
	if p.os == windows {
		return plugin + ".exe"
	}
	return plugin
}

func TestMain(m *testing.M) {
	err := harness.RequireTools("kubectl", "kubectl-krew", "git", "bash", "curl", "jq")
	if err == nil {
		if _, err = os.Stat(manifest); err != nil {
			err = fmt.Errorf("%w; run the suite through `make test-e2e-release`", err)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "release rig:", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func TestDistHoldsOneArchivePerPlatformWithItsChecksum(t *testing.T) {
	want := make([]string, 0, len(platforms))
	for _, p := range platforms {
		want = append(want, filepath.Base(p.archive()))
	}
	slices.Sort(want)
	var got []string
	for _, pattern := range []string{"*.tar.gz", "*.zip"} {
		matches, err := filepath.Glob(filepath.Join(dist, pattern))
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range matches {
			got = append(got, filepath.Base(match))
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("archives in dist/ = %v, want %v", got, want)
	}

	sums := checksums(t)
	if listed := slices.Sorted(maps.Keys(sums)); !slices.Equal(listed, want) {
		t.Errorf("checksums.txt lists %v, want %v", listed, want)
	}
	for _, p := range platforms {
		name := filepath.Base(p.archive())
		if sum := sha256Of(t, p.archive()); sums[name] != sum {
			t.Errorf("checksums.txt has %q for %s, the archive hashes to %s", sums[name], name, sum)
		}
	}
}

func TestEachArchiveHoldsTheBinaryTheLicenseAndTheReadme(t *testing.T) {
	for _, p := range platforms {
		t.Run(p.String(), func(t *testing.T) {
			var names []string
			for _, e := range archiveEntries(t, p.archive()) {
				names = append(names, e.name)
			}
			slices.Sort(names)
			if want := []string{"LICENSE", "README.md", p.binary()}; !slices.Equal(names, want) {
				t.Errorf("the archive holds %v, want %v", names, want)
			}
		})
	}
}

// Unpacked with sudo, tar gives a file to the local user and group the archive names,
// and to the ids it records where the machine has no such name.
func TestTarArchivesGiveTheirFilesToRoot(t *testing.T) {
	for _, p := range platforms {
		// A zip records no owner.
		if p.os == windows {
			continue
		}
		t.Run(p.String(), func(t *testing.T) {
			for _, e := range archiveEntries(t, p.archive()) {
				if e.owner != rootOwner {
					t.Errorf("%s belongs to %s in the archive, want %s", e.name, e.owner, rootOwner)
				}
			}
		})
	}
}

// A binary linked against the build machine's C library starts only where that
// library exists at the same version or a later one.
func TestLinuxBinariesAreStaticallyLinked(t *testing.T) {
	for _, p := range platforms {
		if p.os != linux {
			continue
		}
		t.Run(p.String(), func(t *testing.T) {
			binary, err := elf.NewFile(bytes.NewReader(archiveFile(t, p.archive(), p.binary())))
			if err != nil {
				t.Fatal(err)
			}
			for _, segment := range binary.Progs {
				if segment.Type == elf.PT_INTERP {
					t.Error("the binary asks for a dynamic loader")
				}
			}
		})
	}
}

func TestKrewInstallsThePluginForEveryPlatform(t *testing.T) {
	for _, p := range platforms {
		t.Run(p.String(), func(t *testing.T) {
			link := krewInstall(t, p)
			if _, err := os.Stat(link); err != nil {
				t.Errorf("krew's link does not lead to the plugin binary: %v", err)
			}
		})
	}
}

// krew downloads a platform's archive from the manifest's uri, which an install from a
// file on disk, as in the tests above, never reads.
func TestTheManifestNamesEachPlatformsArchive(t *testing.T) {
	uris := map[string]string{}
	for _, entry := range readManifest(t).Spec.Platforms {
		labels := entry.Selector.MatchLabels
		uris[labels["os"]+"_"+labels["arch"]] = entry.URI
	}
	for _, p := range platforms {
		if want := "/" + filepath.Base(p.archive()); !strings.HasSuffix(uris[p.String()], want) {
			t.Errorf("the manifest's uri for %s is %q, want one ending in %s", p, uris[p.String()], want)
		}
	}
}

func TestThePluginKrewInstalledReportsTheManifestVersion(t *testing.T) {
	krewInstallOnPath(t)
	got, err := harness.Output("kubectl", "workspace", "--version")
	if err != nil {
		t.Fatal(err)
	}
	if want := "kubectl workspace " + readManifest(t).Spec.Version + "\n"; got != want {
		t.Errorf("kubectl workspace --version = %q, want %q", got, want)
	}
}

// krew's link stays valid across `kubectl krew upgrade`; the store directory behind
// it, named after the version, does not. Linux reports the store path as the running
// binary's own and macOS the link, so the plugin is also started by the store path.
func TestThePluginKrewInstalledWritesKrewsLinkIntoTheEntry(t *testing.T) {
	link := krewInstallOnPath(t)
	store, err := filepath.EvalSymlinks(link)
	if err != nil {
		t.Fatal(err)
	}
	kubeconfig := testutil.Kubeconfig{Server: "https://127.0.0.1:1"}.Write(t)
	want := "ProxyCommand " + sshconfig.ShellQuote(link) + " connect "
	for _, command := range [][]string{{"kubectl", "workspace"}, {store}} {
		args := append(command[1:], "ssh-config", "--kubeconfig", kubeconfig, "--context", testutil.Context)
		entry, err := harness.Output(command[0], args...)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(entry, want) {
			t.Errorf("started as %q, the plugin's entry does not run krew's link %s:\n%s", command, link, entry)
		}
	}
}

// One snapshot build stands in for two releases: pushManifest gives its manifest each
// version in turn and points its archives at a local server. Compared as text, v0.0.10
// would be the earlier of the two versions.
func TestKrewInstallsAndUpgradesThePluginFromTheIndexThePushScriptFills(t *testing.T) {
	archives := httptest.NewServer(http.FileServer(http.Dir(dist)))
	t.Cleanup(archives.Close)
	index := newRemote(t)
	link := filepath.Join(krewRoot(t, host), "bin", host.binary())
	t.Setenv("KREW_DEFAULT_INDEX_URI", index)

	pushManifest(t, index, archives.URL, "v0.0.9")
	krew(t, "install", "workspace")
	installed, err := filepath.EvalSymlinks(link)
	if err != nil {
		t.Fatal(err)
	}

	pushManifest(t, index, archives.URL, "v0.0.10")
	krew(t, "upgrade", "workspace")
	upgraded, err := filepath.EvalSymlinks(link)
	if err != nil {
		t.Fatal(err)
	}
	if upgraded == installed {
		t.Fatalf("krew's link still leads to %s after the upgrade", installed)
	}
	if _, err := os.Stat(installed); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the binary of the version before the upgrade is still there (%v)", err)
	}
	if _, err := harness.Output(link, "--version"); err != nil {
		t.Errorf("krew's link does not run the plugin after the upgrade: %v", err)
	}
}

// release.yml's krew-index job runs again alone when it failed, also after its push went
// through and after a later release pushed its own manifest. The script orders versions
// with sort -V, which puts a candidate after its release.
func TestASecondPushMovesTheIndexOnlyToALaterVersion(t *testing.T) {
	for name, c := range map[string]struct {
		first, second string
		moves         bool
	}{
		"the version the index holds":     {"v0.0.9", "v0.0.9", false},
		"an earlier version":              {"v0.0.10", "v0.0.9", false},
		"the release after its candidate": {"v0.0.10-rc.1", "v0.0.10", true},
	} {
		t.Run(name, func(t *testing.T) {
			index := newRemote(t)
			pushManifest(t, index, "https://archives.invalid", c.first)
			head := commitAt(t, index, "main")
			pushManifest(t, index, "https://archives.invalid", c.second)
			if moved := commitAt(t, index, "main") != head; moved != c.moves {
				t.Errorf("pushing %s after %s moved the index: %t, want %t", c.second, c.first, moved, c.moves)
			}
		})
	}
}

// release.yml's publish job runs again alone when it failed, at whichever step. A tag cannot
// be taken back, so nothing is tagged for a build that lacks a file of the release, and a
// tag on another commit belongs to another run. Write access is enough to change a draft or
// to publish one on the tag, so a release that holds other files than the built ones fails.
func TestPublishingTagsTheBuiltCommitAndReleasesTheBuiltArchives(t *testing.T) {
	const candidate = "v0.0.1-rc.1"
	for name, c := range map[string]struct {
		version string
		tagged  string // the commit that carries the tag before the run, if any
		release string // what GitHub holds for the tag before the run, if anything
		changed bool   // someone replaced a file of the release that GitHub holds
		lacks   string // a file of the release that the build lacks, if any
		creates bool
	}{
		"a first run":                    {version: "v0.0.1", creates: true},
		"a candidate":                    {version: candidate, creates: true},
		"after the tag went out":         {version: "v0.0.1", tagged: "built", creates: true},
		"after an upload failed":         {version: "v0.0.1", tagged: "built", release: "draft", creates: true},
		"after the release went out":     {version: "v0.0.1", tagged: "built", release: "published"},
		"with the tag on another commit": {version: "v0.0.1", tagged: "another"},
		"without the release notes":      {version: "v0.0.1", lacks: "CHANGELOG.md"},
		"without one of the archives":    {version: "v0.0.1", lacks: filepath.Base(host.archive())},
		"with the draft's files changed": {version: "v0.0.1", changed: true, creates: true},
		"after another release went out": {version: "v0.0.1", tagged: "built", release: "published", changed: true},
	} {
		t.Run(name, func(t *testing.T) {
			remote := newRemote(t)
			checkout := t.TempDir()
			harness.Run(t, "git", "clone", "--quiet", remote, checkout)
			commits := map[string]string{"built": commitAt(t, checkout, "HEAD")}
			emptyCommit(t, checkout, "another commit")
			commits["another"] = commitAt(t, checkout, "HEAD")
			if c.tagged != "" {
				harness.Run(t, "git", "-C", checkout, "push", "--quiet", remote, commits[c.tagged]+":refs/tags/"+c.version)
			}
			calls := fakeGH(t, c.release, releaseAnswer(t, c.changed))
			for name, value := range map[string]string{
				"VERSION":          c.version,
				"DIST":             releaseBuild(t, c.lacks),
				"REPOSITORY_URL":   "file://" + remote,
				"RELEASE_TAG_KEY":  "a file URL needs no key",
				"GH_REPO":          "jupyter-infra/kubectl-workspace",
				"GITHUB_SHA":       commits["built"],
				"GITHUB_WORKSPACE": checkout,
				"RUNNER_TEMP":      t.TempDir(),
			} {
				t.Setenv(name, value)
			}

			out, err := harness.Command("bash", publishScript)
			succeeds := (c.creates || c.release == "published") && !c.changed
			if (err == nil) != succeeds {
				t.Fatalf("the publish script ended with %v, want it to succeed: %t\n%s", err, succeeds, out)
			}
			if c.changed && !strings.Contains(out, "holds other files than this run built") {
				t.Errorf("the script does not say that the release holds other files:\n%s", out)
			}
			wantTag := commits[c.tagged]
			if c.tagged == "" && c.creates {
				wantTag = commits["built"]
			}
			tag, _ := harness.Command("git", "-C", remote, "rev-parse", "--verify", "--quiet", "refs/tags/"+c.version)
			if strings.TrimSpace(tag) != wantTag {
				t.Errorf("the tag is on %q, want %q", strings.TrimSpace(tag), wantTag)
			}
			created := created(calls(), c.version)
			if (created != "") != c.creates {
				t.Fatalf("gh was called with %q, want a release created: %t", calls(), c.creates)
			}
			if !c.creates {
				return
			}
			for _, p := range platforms {
				if !strings.Contains(created, filepath.Base(p.archive())) {
					t.Errorf("the release lacks %s: %s", filepath.Base(p.archive()), created)
				}
			}
			for _, part := range []string{"checksums.txt", "CHANGELOG.md"} {
				if !strings.Contains(created, part) {
					t.Errorf("the release lacks %s: %s", part, created)
				}
			}
			if marked := strings.Contains(created, "--prerelease"); marked != (c.version == candidate) {
				t.Errorf("the release is marked as a pre-release: %t, for %s", marked, c.version)
			}
			if c.release == "draft" && !strings.Contains(calls(), "release delete "+c.version) {
				t.Errorf("the draft an earlier attempt left is still there: %s", calls())
			}
		})
	}
}

// The README unpacks into a system directory with sudo, so its commands check the download
// against the release's checksums first.
func TestTheReadmesInstallCommandsUnpackOnlyAnArchiveThatMatchesItsChecksum(t *testing.T) {
	if host.os == windows {
		t.Skip("the commands are for macOS and Linux")
	}
	archive := filepath.Base(host.archive())
	for name, changed := range map[string]bool{"the released archive": false, "a changed archive": true} {
		t.Run(name, func(t *testing.T) {
			release, bin := t.TempDir(), t.TempDir()
			for _, file := range []string{archive, "checksums.txt"} {
				content, err := os.ReadFile(filepath.Join(dist, file))
				if err != nil {
					t.Fatal(err)
				}
				if changed && file == archive {
					content = append(content, 0)
				}
				if err := os.WriteFile(filepath.Join(release, file), content, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			server := httptest.NewServer(http.FileServer(http.Dir(release)))
			t.Cleanup(server.Close)

			commands := "cd " + sshconfig.ShellQuote(t.TempDir()) + "\n" + readmeInstallCommands(t, map[string]string{
				"https://github.com/jupyter-infra/kubectl-workspace/releases/latest/download": server.URL,
				"sudo tar":       "tar",
				"/usr/local/bin": bin,
			})
			script := filepath.Join(t.TempDir(), "install.sh")
			if err := os.WriteFile(script, []byte(commands), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := harness.Command("bash", script)
			installed := filepath.Join(bin, host.binary())
			if changed {
				if _, statErr := os.Stat(installed); err == nil || !errors.Is(statErr, fs.ErrNotExist) {
					t.Fatalf("the commands ended with %v and left %v at %s, want a refusal and no binary\n%s",
						err, statErr, installed, out)
				}
				return
			}
			if err != nil {
				t.Fatalf("the commands failed: %v\n%s", err, out)
			}
			if _, err := harness.Output(installed, "--version"); err != nil {
				t.Errorf("the unpacked plugin does not run: %v", err)
			}
		})
	}
}

// krewRoot points krew at a root of its own for the platform and returns the root.
func krewRoot(t *testing.T, p platform) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("KREW_ROOT", root)
	t.Setenv("KREW_OS", p.os)
	t.Setenv("KREW_ARCH", p.arch)
	t.Setenv("KREW_NO_UPGRADE_CHECK", "1")
	return root
}

func krew(t *testing.T, args ...string) {
	t.Helper()
	harness.Run(t, "kubectl", append([]string{"krew"}, args...)...)
}

// krewInstall installs the plugin for the platform from dist/'s manifest and archive
// into a krew root of its own and returns the link krew made to the plugin binary.
func krewInstall(t *testing.T, p platform) string {
	t.Helper()
	root := krewRoot(t, p)
	krew(t, "install", "--manifest="+manifest, "--archive="+p.archive())
	return filepath.Join(root, "bin", p.binary())
}

// krewInstallOnPath installs the plugin for this machine and puts krew's bin directory
// first on PATH, under a HOME without an SSH configuration, and returns krew's link.
func krewInstallOnPath(t *testing.T) string {
	t.Helper()
	link := krewInstall(t, host)
	t.Setenv("PATH", filepath.Dir(link)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", t.TempDir())
	return link
}

// newRemote makes the bare repository that stands in for one on GitHub, the krew index
// or this repository, with a first commit on main, and returns its path. From here on
// git reads no configuration of the developer's.
func newRemote(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	remote, seed := filepath.Join(t.TempDir(), "remote.git"), t.TempDir()
	harness.Run(t, "git", "init", "--quiet", "--bare", "--initial-branch=main", remote)
	harness.Run(t, "git", "clone", "--quiet", remote, seed)
	emptyCommit(t, seed, "first commit")
	harness.Run(t, "git", "-C", seed, "push", "--quiet", "origin", "HEAD:main")
	return remote
}

func emptyCommit(t *testing.T, repository, message string) {
	t.Helper()
	harness.Run(t, "git", "-C", repository, "-c", "user.name=release suite", "-c", "user.email=suite@example.com",
		"commit", "--quiet", "--allow-empty", "-m", message)
}

// commitAt is the commit a branch, a tag or HEAD of the repository points at.
func commitAt(t *testing.T, repository, ref string) string {
	t.Helper()
	return strings.TrimSpace(harness.Run(t, "git", "-C", repository, "rev-parse", ref))
}

// releaseBuild makes a directory with what a release build leaves in dist/: the snapshot's
// archives and checksums, and the release notes, which GoReleaser writes for a tagged build
// only. A file named by lacks is left out.
func releaseBuild(t *testing.T, lacks string) string {
	t.Helper()
	built, err := filepath.Abs(dist)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, file := range releaseFiles() {
		if file == lacks {
			continue
		}
		if err := os.Symlink(filepath.Join(built, file), filepath.Join(dir, file)); err != nil {
			t.Fatal(err)
		}
	}
	if lacks != "CHANGELOG.md" {
		if err := os.WriteFile(filepath.Join(dir, "CHANGELOG.md"), []byte("## Changelog\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// releaseFiles are the names of the files a release holds: the checksums and one archive
// per platform.
func releaseFiles() []string {
	files := make([]string, 0, len(platforms)+1)
	files = append(files, "checksums.txt")
	for _, p := range platforms {
		files = append(files, filepath.Base(p.archive()))
	}
	return files
}

// releaseAnswer is what GitHub's API answers for a release made from the build, as far as
// the publish script reads it: the name and the digest of each file. With changed, this
// machine's archive carries another digest, as it does after someone replaced the file.
func releaseAnswer(t *testing.T, changed bool) string {
	t.Helper()
	type asset struct {
		Name   string `json:"name"`
		Digest string `json:"digest"`
	}
	var release struct {
		Assets []asset `json:"assets"`
	}
	for _, file := range releaseFiles() {
		digest := sha256Of(t, filepath.Join(dist, file))
		if changed && file == filepath.Base(host.archive()) {
			digest = strings.Repeat("0", len(digest))
		}
		release.Assets = append(release.Assets, asset{Name: file, Digest: "sha256:" + digest})
	}
	answer, err := json.Marshal(release)
	if err != nil {
		t.Fatal(err)
	}
	return string(answer)
}

// fakeGH puts a gh on PATH that stands in for GitHub's release of one tag, which starts as
// published, as a draft or absent. It records its arguments, refuses to create a release
// from a file that does not exist, keeps what create and delete make of the release, and
// answers `gh release view` and `gh api` with GitHub's JSON, passed through the filter the
// call gives after --jq. A published release answers `gh api` with answer. It returns a
// function that reads what gh was called with, one call per line.
func fakeGH(t *testing.T, release, answer string) func() string {
	t.Helper()
	dir := t.TempDir()
	calls, state, held := filepath.Join(dir, "calls"), filepath.Join(dir, "state"), filepath.Join(dir, "release.json")
	for file, content := range map[string]string{state: release, held: answer} {
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script := `#!/usr/bin/env bash
echo "$*" >> ` + sshconfig.ShellQuote(calls) + `
state=` + sshconfig.ShellQuote(state) + `
filtered() {
  local json=$1
  while [ $# -gt 1 ] && [ "$1" != --jq ]; do shift; done
  if [ "$1" = --jq ]; then jq -r "$2" <<< "$json"; else echo "$json"; fi
}
case "$1 $2" in
  "release view")
    case $(cat "$state") in
      published) filtered '{"isDraft":false}' "$@" ;;
      draft) filtered '{"isDraft":true}' "$@" ;;
      *) exit 1 ;;
    esac ;;
  "release delete") : > "$state" ;;
  "release create")
    for argument in "$@"; do
      case $argument in */*) [ -e "$argument" ] || exit 1 ;; esac
    done
    echo published > "$state" ;;
  "api "*)
    [ "$(cat "$state")" = published ] && filtered "$(cat ` + sshconfig.ShellQuote(held) + `)" "$@" ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() string {
		recorded, err := os.ReadFile(calls)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		return string(recorded)
	}
}

// created is the call among calls that creates the release of version, if there is one.
func created(calls, version string) string {
	for _, call := range strings.Split(calls, "\n") {
		if strings.HasPrefix(call, "release create "+version+" ") {
			return call
		}
	}
	return ""
}

// readmeInstallCommands returns the README's block of install commands for macOS and
// Linux with each of the replacements made, which point it at the test's own release and
// directories.
func readmeInstallCommands(t *testing.T, replacements map[string]string) string {
	t.Helper()
	text, err := os.ReadFile(readme)
	if err != nil {
		t.Fatal(err)
	}
	for i, block := range strings.Split(string(text), "```\n") {
		if i%2 == 0 || !strings.Contains(block, "releases/latest/download") {
			continue
		}
		for old, replacement := range replacements {
			if strings.Count(block, old) != 1 {
				t.Fatalf("the README's install commands name %q %d times, want once:\n%s", old, strings.Count(block, old), block)
			}
			block = strings.Replace(block, old, replacement, 1)
		}
		return block
	}
	t.Fatal("the README has no block of commands that downloads from releases/latest/download")
	return ""
}

var (
	manifestVersionLine = regexp.MustCompile(`(?m)^( *version:).*$`)
	manifestURIPrefix   = regexp.MustCompile(`(?m)^( *uri:).*/`)
)

// pushManifest runs release.yml's push script against the index, on a copy of dist/'s
// manifest that carries the version and takes the archives from the server.
func pushManifest(t *testing.T, index, server, version string) {
	t.Helper()
	built, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	rewritten := manifestVersionLine.ReplaceAll(built, []byte("${1} "+version))
	rewritten = manifestURIPrefix.ReplaceAll(rewritten, []byte("${1} "+server+"/"))
	file := filepath.Join(t.TempDir(), "workspace.yaml")
	if err := os.WriteFile(file, rewritten, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RUNNER_TEMP", t.TempDir())
	t.Setenv("KREW_INDEX_URL", "file://"+index)
	t.Setenv("KREW_INDEX_DEPLOY_KEY", "a file URL needs no key")
	t.Setenv("VERSION", version)
	harness.Run(t, "bash", pushScript, file)
}

// krewManifest is what the tests read of dist/'s krew manifest: the version krew shows
// for the plugin and, per platform, where krew downloads its archive from.
type krewManifest struct {
	Spec struct {
		Version   string `json:"version"`
		Platforms []struct {
			URI      string `json:"uri"`
			Selector struct {
				MatchLabels map[string]string `json:"matchLabels"`
			} `json:"selector"`
		} `json:"platforms"`
	} `json:"spec"`
}

func readManifest(t *testing.T) krewManifest {
	t.Helper()
	f, err := os.Open(manifest)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var parsed krewManifest
	if err := yaml.NewYAMLOrJSONDecoder(f, 4096).Decode(&parsed); err != nil {
		t.Fatalf("reading the krew manifest: %v", err)
	}
	if parsed.Spec.Version == "" {
		t.Fatal("the krew manifest names no version")
	}
	return parsed
}

// checksums reads dist/checksums.txt into a map from file name to SHA-256.
func checksums(t *testing.T) map[string]string {
	t.Helper()
	f, err := os.Open(filepath.Join(dist, "checksums.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	sums := map[string]string{}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) != 2 {
			t.Fatalf("checksums.txt line %q is not a checksum and a file name", scanner.Text())
		}
		sums[fields[1]] = fields[0]
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return sums
}

func sha256Of(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// entry is a file in an archive; owner and content are read from a tar only: a zip
// records no owner, and no test reads the content of a zip's file.
type entry struct {
	name, owner string
	content     []byte
}

// archiveEntries reads the files of a .tar.gz or .zip archive.
func archiveEntries(t *testing.T, path string) []entry {
	t.Helper()
	var entries []entry
	if strings.HasSuffix(path, ".zip") {
		archive, err := zip.OpenReader(path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = archive.Close() }()
		for _, f := range archive.File {
			entries = append(entries, entry{name: f.Name})
		}
		return entries
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	unzipped, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	archive := tar.NewReader(unzipped)
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return entries
		}
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(archive)
		if err != nil {
			t.Fatal(err)
		}
		owner := fmt.Sprintf("%s(%d):%s(%d)", header.Uname, header.Uid, header.Gname, header.Gid)
		entries = append(entries, entry{name: header.Name, owner: owner, content: content})
	}
}

// archiveFile returns the content of one file of a .tar.gz archive.
func archiveFile(t *testing.T, path, name string) []byte {
	t.Helper()
	for _, e := range archiveEntries(t, path) {
		if e.name == name {
			return e.content
		}
	}
	t.Fatalf("%s holds no %s", path, name)
	return nil
}
