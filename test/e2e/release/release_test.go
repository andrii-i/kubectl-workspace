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
// kubectl, and has krew install and upgrade it from an index the workflow's push
// script filled.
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

// dist is GoReleaser's output directory at the module root, manifest the krew
// manifest inside it, and pushScript what release.yml runs to push that manifest to
// the krew index.
var (
	dist       = filepath.Join("..", "..", "..", "dist")
	manifest   = filepath.Join(dist, "krew", "workspace.yaml")
	pushScript = filepath.Join("..", "..", "..", ".github", "scripts", "push-krew-manifest.sh")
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
	err := harness.RequireTools("kubectl", "kubectl-krew", "git", "bash")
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
	index := newIndex(t)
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
			index := newIndex(t)
			pushManifest(t, index, "https://archives.invalid", c.first)
			head := indexHead(t, index)
			pushManifest(t, index, "https://archives.invalid", c.second)
			if moved := indexHead(t, index) != head; moved != c.moves {
				t.Errorf("pushing %s after %s moved the index: %t, want %t", c.second, c.first, moved, c.moves)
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

// newIndex makes the repository that stands in for the krew index, with a first
// commit, and returns its path. From here on git reads no configuration of the
// developer's.
func newIndex(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	index, seed := filepath.Join(t.TempDir(), "krew-index.git"), t.TempDir()
	for _, args := range [][]string{
		{"init", "--quiet", "--bare", "--initial-branch=main", index},
		{"clone", "--quiet", index, seed},
		{"-C", seed, "-c", "user.name=release suite", "-c", "user.email=suite@example.com",
			"commit", "--quiet", "--allow-empty", "-m", "first commit"},
		{"-C", seed, "push", "--quiet", "origin", "HEAD:main"},
	} {
		harness.Run(t, "git", args...)
	}
	return index
}

// indexHead is the commit the index's branch points at.
func indexHead(t *testing.T, index string) string {
	t.Helper()
	return strings.TrimSpace(harness.Run(t, "git", "--git-dir", index, "rev-parse", "main"))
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
