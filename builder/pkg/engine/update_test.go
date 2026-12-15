package engine

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/u-root/prebuilt/builder/pkg/spec"
)

func TestEngineUpdate(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()

	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "f"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "f")
	run("commit", "-m", "v1")
	c1 := run("rev-parse", "HEAD")
	run("tag", "v1.0.0")

	if err := os.WriteFile(filepath.Join(repoDir, "f"), []byte("2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "f")
	run("commit", "-m", "v2")
	c2 := run("rev-parse", "HEAD")
	run("tag", "v1.0.1")

	specsDir := t.TempDir()
	trackedDir := filepath.Join(specsDir, "demo", "tracked")
	untrackedDir := filepath.Join(specsDir, "demo", "untracked")
	for _, d := range []string{trackedDir, untrackedDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	trackedYAML := fmt.Sprintf(`id: demo/tracked
builder: exec
source:
  git: %s
  ref: v1.0.0
  commit: %s
  track: v1.0.*
params:
  script: build.sh
`, repoDir, c1)
	if err := os.WriteFile(filepath.Join(trackedDir, spec.Filename), []byte(trackedYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	untrackedYAML := fmt.Sprintf(`id: demo/untracked
builder: exec
source:
  git: %s
  ref: v1.0.0
  commit: %s
params:
  script: build.sh
`, repoDir, c1)
	if err := os.WriteFile(filepath.Join(untrackedDir, spec.Filename), []byte(untrackedYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	eng := New(nil)
	dryRes, err := eng.Update(ctx, UpdateOptions{SpecsDir: specsDir, DryRun: true})
	if err != nil {
		t.Fatalf("Update(dry-run): %v", err)
	}
	if len(dryRes.Updated) != 1 || dryRes.Updated[0] != "demo/tracked" {
		t.Fatalf("dry-run Updated = %v, want [demo/tracked]", dryRes.Updated)
	}
	// Dry-run must leave artifact.yaml untouched.
	afterDry, err := spec.LoadFile(filepath.Join(trackedDir, spec.Filename))
	if err != nil {
		t.Fatal(err)
	}
	if afterDry.Source.Commit != c1 {
		t.Fatalf("dry-run modified commit to %s", afterDry.Source.Commit)
	}

	// Real update writes new pin.
	res, err := eng.Update(ctx, UpdateOptions{SpecsDir: specsDir})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if len(res.Updated) != 1 || res.Updated[0] != "demo/tracked" {
		t.Fatalf("Updated = %v, want [demo/tracked]", res.Updated)
	}
	afterWrite, err := spec.LoadFile(filepath.Join(trackedDir, spec.Filename))
	if err != nil {
		t.Fatal(err)
	}
	if afterWrite.Source.Ref != "v1.0.1" || afterWrite.Source.Commit != c2 {
		t.Fatalf("updated spec has ref=%q commit=%q, want v1.0.1 / %s", afterWrite.Source.Ref, afterWrite.Source.Commit, c2)
	}

	// Second update should report unchanged.
	res2, err := eng.Update(ctx, UpdateOptions{SpecsDir: specsDir})
	if err != nil {
		t.Fatalf("Update second pass: %v", err)
	}
	if len(res2.Updated) != 0 {
		t.Fatalf("second pass Updated = %v, want empty", res2.Updated)
	}
}
