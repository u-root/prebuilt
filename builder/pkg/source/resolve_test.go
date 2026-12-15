package source

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveTrack(t *testing.T) {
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

	commitFile := func(name, content string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		run("add", name)
		run("commit", "-m", "add "+name)
		return run("rev-parse", "HEAD")
	}

	run("init", "-b", "main")
	c1 := commitFile("a.txt", "1\n")
	run("tag", "v6.12.9")

	c2 := commitFile("a.txt", "2\n")
	// Annotated tag: ResolveTrack must return the peeled commit SHA (c2),
	// not the annotated tag object SHA.
	run("tag", "-a", "v6.12.121", "-m", "release v6.12.121")

	c3 := commitFile("a.txt", "3\n")
	run("tag", "v6.12.122-rc1")
	run("tag", "release/14.5.0-p5")
	run("tag", "release/14.5.0-p5-rc1")

	got, err := ResolveTrack(ctx, repoDir, "v6.12.*")
	if err != nil {
		t.Fatalf("ResolveTrack(v6.12.*): %v", err)
	}
	if got.Ref != "v6.12.121" || got.Commit != c2 {
		t.Fatalf("ResolveTrack(v6.12.*) = %+v, want Ref=v6.12.121 Commit=%s (c1=%s c3=%s)", got, c2, c1, c3)
	}

	// Security patch suffixes like FreeBSD's -p5 are not pre-releases, and
	// a hyphenated pattern like release/14.5.0-p* must still skip -rc1.
	gotPatch, err := ResolveTrack(ctx, repoDir, "release/14.*")
	if err != nil {
		t.Fatalf("ResolveTrack(release/14.*): %v", err)
	}
	if gotPatch.Ref != "release/14.5.0-p5" || gotPatch.Commit != c3 {
		t.Fatalf("ResolveTrack(release/14.*) = %+v, want Ref=release/14.5.0-p5 Commit=%s", gotPatch, c3)
	}
	gotHyphen, err := ResolveTrack(ctx, repoDir, "release/14.5.0-p*")
	if err != nil {
		t.Fatalf("ResolveTrack(release/14.5.0-p*): %v", err)
	}
	if gotHyphen.Ref != "release/14.5.0-p5" || gotHyphen.Commit != c3 {
		t.Fatalf("ResolveTrack(release/14.5.0-p*) = %+v, want Ref=release/14.5.0-p5 Commit=%s", gotHyphen, c3)
	}

	// Explicit pre-release pattern should match -rc1.
	gotRC, err := ResolveTrack(ctx, repoDir, "v6.12.*-rc*")
	if err != nil {
		t.Fatalf("ResolveTrack(v6.12.*-rc*): %v", err)
	}
	if gotRC.Ref != "v6.12.122-rc1" || gotRC.Commit != c3 {
		t.Fatalf("ResolveTrack(v6.12.*-rc*) = %+v, want Ref=v6.12.122-rc1 Commit=%s", gotRC, c3)
	}

	// Branch tracking resolves refs/heads/main.
	gotBranch, err := ResolveTrack(ctx, repoDir, "branch:main")
	if err != nil {
		t.Fatalf("ResolveTrack(branch:main): %v", err)
	}
	if gotBranch.Ref != "main" || gotBranch.Commit != c3 {
		t.Fatalf("ResolveTrack(branch:main) = %+v, want Ref=main Commit=%s", gotBranch, c3)
	}

	if _, err := ResolveTrack(ctx, repoDir, "v9.9.*"); err == nil {
		t.Fatal("expected error when no tags match")
	}
	if _, err := ResolveTrack(ctx, "ext::sh -c true", "v6.12.*"); err == nil {
		t.Fatal("expected error for ext:: URL")
	}
	if _, err := ResolveTrack(ctx, repoDir, "--upload-pack=evil"); err == nil {
		t.Fatal("expected error for flag-like track")
	}
}
