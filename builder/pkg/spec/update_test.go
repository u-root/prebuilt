package spec

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUpdateSourcePinPreservesComments(t *testing.T) {
	dir := t.TempDir()
	specPath := filepath.Join(dir, Filename)
	initial := `id: kernel/linux_amd64
builder: linux
# Keep this toolchain comment.
source:
  git: https://git.kernel.org/pub/scm/linux/kernel/git/stable/linux.git
  ref: v6.12.1
  commit: 1111111111111111111111111111111111111111
  track: v6.12.*
params:
  arch: x86_64
`
	if err := os.WriteFile(specPath, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	newSHA := "2222222222222222222222222222222222222222"
	if err := UpdateSourcePin(specPath, "v6.12.121", newSHA); err != nil {
		t.Fatalf("UpdateSourcePin: %v", err)
	}

	raw, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "# Keep this toolchain comment.") {
		t.Fatalf("comment was dropped:\n%s", raw)
	}
	art, err := LoadFile(specPath)
	if err != nil {
		t.Fatalf("LoadFile after update: %v", err)
	}
	if art.Source.Ref != "v6.12.121" || art.Source.Commit != newSHA {
		t.Fatalf("got ref=%q commit=%q, want v6.12.121 / %s", art.Source.Ref, art.Source.Commit, newSHA)
	}

	if err := UpdateSourcePin(specPath, "v6.12.122", "not-a-sha"); err == nil {
		t.Fatal("expected error for invalid commit SHA")
	}
}
