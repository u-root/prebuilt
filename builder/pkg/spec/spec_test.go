package spec

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadDirAndBuildKeyStability(t *testing.T) {
	root := t.TempDir()
	artDir := filepath.Join(root, "kernel", "linux_arm64")
	if err := os.MkdirAll(artDir, 0o755); err != nil {
		t.Fatal(err)
	}

	commit := strings.Repeat("a", 40)
	imgDigest := strings.Repeat("b", 64)
	yaml1 := `id: kernel/linux_arm64
builder: linux
toolchain: ghcr.io/u-root/prebuilt-linux@sha256:` + imgDigest + `
source:
  git: https://example.com/linux.git
  ref: v6.12.1
  commit: ` + commit + `
  track: v6.12.*
params:
  arch: arm64
  config: defconfig
`
	if err := os.WriteFile(filepath.Join(artDir, Filename), []byte(yaml1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artDir, "defconfig"), []byte("CONFIG_NET=y\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	specs, err := LoadDir(root)
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	if len(specs) != 1 {
		t.Fatalf("len(specs) = %d, want 1", len(specs))
	}

	key1, err := BuildKey(specs[0], "1", specs[0].Toolchain)
	if err != nil {
		t.Fatalf("BuildKey(1): %v", err)
	}

	// Changing YAML key order, comments, ref, and track must not change
	// BuildKey.
	yaml2 := `# comment added
builder: linux
id: kernel/linux_arm64
toolchain: ghcr.io/u-root/prebuilt-linux@sha256:` + imgDigest + `
params:
  config: defconfig
  arch: arm64
source:
  commit: ` + commit + `
  git: https://example.com/linux.git
  ref: v6.12.1-renamed
  track: v6.13.*
`
	if err := os.WriteFile(filepath.Join(artDir, Filename), []byte(yaml2), 0o644); err != nil {
		t.Fatal(err)
	}
	specs2, err := LoadDir(root)
	if err != nil {
		t.Fatalf("LoadDir(2): %v", err)
	}
	key2, err := BuildKey(specs2[0], "1", specs2[0].Toolchain)
	if err != nil {
		t.Fatalf("BuildKey(2): %v", err)
	}
	if key1 != key2 {
		t.Errorf("BuildKey changed on comment/order/track edit: %s != %s", key1, key2)
	}

	// Modifying a sibling config file MUST change BuildKey.
	if err := os.WriteFile(filepath.Join(artDir, "defconfig"), []byte("CONFIG_NET=n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	key3, err := BuildKey(specs2[0], "1", specs2[0].Toolchain)
	if err != nil {
		t.Fatalf("BuildKey(3): %v", err)
	}
	if key3 == key1 {
		t.Errorf("BuildKey did not change after defconfig edit")
	}

	// Changing builderVersion or runnerDigest MUST change BuildKey.
	key4, err := BuildKey(specs2[0], "2", specs2[0].Toolchain)
	if err != nil {
		t.Fatal(err)
	}
	if key4 == key3 {
		t.Errorf("BuildKey did not change after builderVersion bump")
	}
}

func TestValidationRejectsUnpinnedInputs(t *testing.T) {
	validCommit := strings.Repeat("c", 40)
	cases := []struct {
		name string
		art  Artifact
	}{
		{
			name: "unpinned toolchain tag",
			art:  Artifact{ID: "a/b", Builder: "linux", Toolchain: "ghcr.io/u-root/linux:latest"},
		},
		{
			name: "leading dash toolchain flag injection",
			art:  Artifact{ID: "a/b", Builder: "linux", Toolchain: "-v=/:/host@sha256:" + strings.Repeat("a", 64)},
		},
		{
			name: "whitespace in toolchain",
			art:  Artifact{ID: "a/b", Builder: "linux", Toolchain: "ghcr.io/u-root/x y@sha256:" + strings.Repeat("a", 64)},
		},
		{
			name: "leading dash git option injection",
			art:  Artifact{ID: "a/b", Builder: "linux", Source: Source{Git: "--upload-pack=sh", Commit: validCommit}},
		},
		{
			name: "leading dash git ref option injection",
			art:  Artifact{ID: "a/b", Builder: "linux", Source: Source{Git: "https://example.com/r.git", Ref: "--upload-pack=sh", Commit: validCommit}},
		},
		{
			name: "ext helper git source",
			art:  Artifact{ID: "a/b", Builder: "linux", Source: Source{Git: "ext::sh -c evil", Commit: validCommit}},
		},
		{
			name: "git without commit",
			art:  Artifact{ID: "a/b", Builder: "linux", Source: Source{Git: "https://example.com/r.git", Ref: "main"}},
		},
		{
			name: "url without sha256",
			art:  Artifact{ID: "a/b", Builder: "exec", Source: Source{URL: "https://example.com/src.tar.gz"}},
		},
		{
			name: "both git and url",
			art: Artifact{
				ID:      "a/b",
				Builder: "exec",
				Source: Source{
					Git:    "https://example.com/r.git",
					Commit: validCommit,
					URL:    "https://example.com/src.tar.gz",
					SHA256: strings.Repeat("d", 64),
				},
			},
		},
	}
	for _, tc := range cases {
		if err := tc.art.Validate(); err == nil {
			t.Errorf("%s: Validate() succeeded, want error", tc.name)
		}
	}
}
