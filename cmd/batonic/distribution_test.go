package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"debug/buildinfo"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// Check the packaging contract without invoking GoReleaser or a cross compiler.
func TestDistribution(t *testing.T) {
	data, err := os.ReadFile("../../.goreleaser.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Builds []struct {
			Main, Binary               string
			Goos, Goarch, Env, Ldflags []string
		}
		Archives []struct {
			Formats, Files []string
			Name           string `yaml:"name_template"`
		}
		Checksum struct {
			Name      string `yaml:"name_template"`
			Algorithm string
		}
		Release struct{ Disable bool }
	}
	if err := yaml.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	if len(config.Builds) != 1 || len(config.Archives) != 1 || !config.Release.Disable {
		t.Fatal("expected a single snapshot build and archive definition with releases disabled")
	}
	build := config.Builds[0]
	if build.Main != "./cmd/batonic" || build.Binary != "batonic" ||
		!slices.Equal(build.Goos, []string{"darwin", "linux", "windows"}) ||
		!slices.Equal(build.Goarch, []string{"amd64", "arm64"}) ||
		!slices.Contains(build.Env, "CGO_ENABLED=0") ||
		!slices.Contains(build.Ldflags, "-X main.version={{ .Version }}") {
		t.Errorf("unexpected build: %+v", build)
	}
	archive := config.Archives[0]
	if archive.Name != "batonic_{{ .Version }}_{{ .Os }}_{{ .Arch }}" ||
		!slices.Equal(archive.Formats, []string{"zip"}) ||
		!slices.Equal(archive.Files, []string{"LICENSE", "README.md"}) ||
		config.Checksum.Name != "checksums.txt" || config.Checksum.Algorithm != "sha256" {
		t.Errorf("unexpected archive or checksum: %+v %+v", archive, config.Checksum)
	}
}

// Only opt in for trusted local builds. This executes the native archive.
func TestSnapshotUpgrade(t *testing.T) {
	root := os.Getenv("BATONIC_TEST_SNAPSHOTS")
	if root == "" {
		t.Skip("set BATONIC_TEST_SNAPSHOTS to the local snapshot pair")
	}
	home := t.TempDir()
	dir := filepath.Join(home, "Tools & Agents")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	name := "batonic"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(dir, name)
	first := verifySnapshot(t, root, "local1")
	second := verifySnapshot(t, root, "local2")
	check := func(version string) {
		t.Helper()
		for _, arg := range []string{"version", "--version", "help", "--help"} {
			cmd := exec.CommandContext(t.Context(), path, arg)
			cmd.Dir = dir
			cmd.Env = []string{"HOME=" + home, "USERPROFILE=" + home, "BATONIC_HOME=" + filepath.Join(home, "State")}
			out, err := cmd.CombinedOutput()
			want := "batonic " + version + "\n"
			if strings.HasSuffix(arg, "help") {
				want = help + "\nVersion: " + version + "\n"
			}
			if err != nil || string(out) != want {
				t.Fatalf("%s %s: %v, output %q", version, arg, err, out)
			}
		}
	}
	if err := os.WriteFile(path, first, 0700); err != nil {
		t.Fatal(err)
	}
	check("0.0.0-snapshot-local1")
	backup := path + ".previous"
	if err := os.Rename(path, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, second, 0700); err != nil {
		t.Fatal(err)
	}
	check("0.0.0-snapshot-local2")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backup, path); err != nil {
		t.Fatal(err)
	}
	check("0.0.0-snapshot-local1")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

func verifySnapshot(t *testing.T, root, label string) []byte {
	t.Helper()
	dir := filepath.Join(root, label, "dist")
	version := "0.0.0-snapshot-" + label
	manifest, err := os.ReadFile(filepath.Join(dir, "checksums.txt"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(manifest)), "\n")
	if len(lines) != 6 {
		t.Fatalf("expected six checksums, got %d", len(lines))
	}
	var native []byte
	for _, system := range []string{"darwin", "linux", "windows"} {
		for _, arch := range []string{"amd64", "arm64"} {
			name := fmt.Sprintf("batonic_%s_%s_%s.zip", version, system, arch)
			raw, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(lines, fmt.Sprintf("%x  %s", sha256.Sum256(raw), name)) {
				t.Fatalf("missing or invalid checksum for %s", name)
			}
			z, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
			if err != nil {
				t.Fatal(err)
			}
			if len(z.File) != 3 {
				t.Fatalf("unexpected file count in %s", name)
			}
			for _, doc := range []string{"LICENSE", "README.md"} {
				want, err := os.ReadFile(filepath.Join("../..", doc))
				if err != nil {
					t.Fatal(err)
				}
				got, err := fs.ReadFile(z, doc)
				if err != nil || !bytes.Equal(want, got) {
					t.Fatalf("%s: invalid %s", name, doc)
				}
			}
			exe := "batonic"
			if system == "windows" {
				exe += ".exe"
			}
			binary, err := fs.ReadFile(z, exe)
			if err != nil || !bytes.Contains(binary, []byte(version)) {
				t.Fatalf("%s: missing binary or version", name)
			}
			info, err := buildinfo.Read(bytes.NewReader(binary))
			if err != nil {
				t.Fatal(err)
			}
			settings := map[string]string{}
			for _, setting := range info.Settings {
				settings[setting.Key] = setting.Value
			}
			if settings["GOOS"] != system || settings["GOARCH"] != arch || settings["CGO_ENABLED"] != "0" {
				t.Fatalf("incorrect target in %s", name)
			}
			if system == runtime.GOOS && arch == runtime.GOARCH {
				native = binary
			}
		}
	}
	if native == nil {
		t.Fatal("no native snapshot")
	}
	return native
}
