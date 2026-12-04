//go:build e2e

/*
Copyright (c) Amazon Web Services
Distributed under the terms of the MIT license
*/

// Package release checks what a release hands to users: the archives GoReleaser
// writes into dist/ and the krew manifest next to them. `make release-snapshot`
// builds both without publishing; this package reads the archives, installs the
// plugin from the manifest with krew for every platform, and runs the one for this
// machine through kubectl.
package release

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/jupyter-infra/kubectl-workspace/internal/testutil"
	"github.com/jupyter-infra/kubectl-workspace/test/e2e/internal/harness"
)

const (
	plugin  = "kubectl-workspace"
	windows = "windows"
)

// dist is GoReleaser's output directory at the module root; manifest is the krew
// manifest inside it.
var (
	dist     = filepath.Join("..", "..", "..", "dist")
	manifest = filepath.Join(dist, "krew", "workspace.yaml")
)

// platform is an operating system and architecture a release ships for.
type platform struct{ os, arch string }

var platforms = []platform{
	{"darwin", "amd64"},
	{"darwin", "arm64"},
	{"linux", "amd64"},
	{"linux", "arm64"},
	{windows, "amd64"},
}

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
	for _, bin := range []string{"kubectl", "kubectl-krew"} {
		if _, err := exec.LookPath(bin); err != nil {
			fmt.Fprintf(os.Stderr, "release rig: %s is not on PATH\n", bin)
			os.Exit(1)
		}
	}
	if _, err := os.Stat(manifest); err != nil {
		fmt.Fprintf(os.Stderr, "release rig: %v; run `make release-snapshot` first\n", err)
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
	if len(sums) != len(want) {
		t.Errorf("checksums.txt lists %d files, want the %d archives", len(sums), len(want))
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
			entries := archiveEntries(t, p.archive())
			var names []string
			for _, e := range entries {
				names = append(names, e.name)
				// Unpacked with sudo, tar keeps the uid and gid the archive names.
				if e.uid != 0 || e.gid != 0 {
					t.Errorf("%s belongs to uid %d, gid %d in the archive, want root", e.name, e.uid, e.gid)
				}
			}
			slices.Sort(names)
			if want := []string{"LICENSE", "README.md", p.binary()}; !slices.Equal(names, want) {
				t.Errorf("the archive holds %v, want %v", names, want)
			}
		})
	}
}

func TestKrewInstallsThePluginForEveryPlatform(t *testing.T) {
	for _, p := range platforms {
		t.Run(p.String(), func(t *testing.T) {
			t.Setenv("KREW_OS", p.os)
			t.Setenv("KREW_ARCH", p.arch)
			link := krewInstall(t, p)
			if _, err := os.Stat(link); err != nil {
				t.Errorf("krew's link does not lead to the plugin binary: %v", err)
			}
		})
	}
}

func TestKubectlRunsThePluginKrewInstalledAtTheManifestVersion(t *testing.T) {
	krewInstallOnPath(t)
	got, err := harness.Output("kubectl", "workspace", "--version")
	if err != nil {
		t.Fatal(err)
	}
	if want := "kubectl workspace " + manifestVersion(t) + "\n"; got != want {
		t.Errorf("kubectl workspace --version = %q, want %q", got, want)
	}
}

// krew's link is the path that stays valid: the store directory behind it carries
// the version in its name and is removed by `kubectl krew upgrade`.
func TestThePluginKrewInstalledWritesKrewsLinkIntoTheEntry(t *testing.T) {
	link := krewInstallOnPath(t)
	kubeconfig := testutil.Kubeconfig{Server: "https://127.0.0.1:1"}.Write(t)
	entry, err := harness.Output("kubectl", "workspace", "ssh-config", "--kubeconfig", kubeconfig, "--context", testutil.Context)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(entry, "ProxyCommand "+link+" connect ") {
		t.Errorf("the entry does not run krew's link %s:\n%s", link, entry)
	}
}

// krewInstall installs the plugin for the platform from dist/'s manifest and archive
// into a krew root of its own and returns the link krew made to the plugin binary.
func krewInstall(t *testing.T, p platform) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("KREW_ROOT", root)
	t.Setenv("KREW_NO_UPGRADE_CHECK", "1")
	out, err := harness.Command("kubectl", "krew", "install", "--manifest="+manifest, "--archive="+p.archive())
	if err != nil {
		t.Fatalf("krew install: %v\n%s", err, out)
	}
	return filepath.Join(root, "bin", p.binary())
}

// krewInstallOnPath installs the plugin for this machine and puts krew's bin directory
// first on PATH, under a HOME without an SSH configuration, and returns krew's link.
func krewInstallOnPath(t *testing.T) string {
	t.Helper()
	link := krewInstall(t, platform{runtime.GOOS, runtime.GOARCH})
	t.Setenv("PATH", filepath.Dir(link)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", t.TempDir())
	return link
}

// manifestVersion reads the version krew shows for the plugin out of the manifest.
func manifestVersion(t *testing.T) string {
	t.Helper()
	f, err := os.Open(manifest)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var parsed struct {
		Spec struct {
			Version string `json:"version"`
		} `json:"spec"`
	}
	if err := yaml.NewYAMLOrJSONDecoder(f, 4096).Decode(&parsed); err != nil {
		t.Fatalf("reading the krew manifest: %v", err)
	}
	if parsed.Spec.Version == "" {
		t.Fatal("the krew manifest names no version")
	}
	return parsed.Spec.Version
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

// entry is a file in an archive with its owner; a zip records none, which reads as 0.
type entry struct {
	name     string
	uid, gid int
}

// archiveEntries lists the files of a .tar.gz or .zip archive.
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
		entries = append(entries, entry{name: header.Name, uid: header.Uid, gid: header.Gid})
	}
}
