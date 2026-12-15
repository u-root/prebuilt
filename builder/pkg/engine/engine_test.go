package engine

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/u-root/prebuilt/builder/pkg/store"
	"github.com/u-root/prebuilt/fetch"
)

func TestEndToEndBuildPromoteAndFetch(t *testing.T) {
	ctx := context.Background()
	specsDir := t.TempDir()
	storeDir := t.TempDir()
	cacheDir := t.TempDir()

	writeSpec := func(id, payload string) {
		dir := filepath.Join(specsDir, filepath.FromSlash(id))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		yaml := "id: " + id + "\nbuilder: exec\nparams:\n  script: build.sh\n"
		if err := os.WriteFile(filepath.Join(dir, "artifact.yaml"), []byte(yaml), 0o644); err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\nset -eu\nprintf '%s' '" + payload + "' > \"$PREBUILT_OUT_DIR/out.txt\"\n"
		if err := os.WriteFile(filepath.Join(dir, "build.sh"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	writeSpec("kernel/demo_amd64", "kernel-v1")
	writeSpec("initramfs/demo_amd64", "initramfs-v1")

	eng := New(nil)
	st := store.NewLocalFS(storeDir)

	// Release v0.1.0: both artifacts must build.
	plan1, err := eng.Plan(ctx, st, PlanOptions{SpecsDir: specsDir, Local: true})
	if err != nil {
		t.Fatalf("Plan v0.1.0: %v", err)
	}
	wantBuild1 := []string{"initramfs/demo_amd64", "kernel/demo_amd64"}
	if got := plan1.BuildIDs(); !slices.Equal(got, wantBuild1) {
		t.Fatalf("v0.1.0 BuildIDs = %v, want %v", got, wantBuild1)
	}
	if got := plan1.PromoteIDs(); len(got) != 0 {
		t.Fatalf("v0.1.0 PromoteIDs = %v, want empty", got)
	}

	dist1 := t.TempDir()
	for _, id := range plan1.BuildIDs() {
		if _, err := eng.Build(ctx, BuildOptions{
			SpecsDir: specsDir,
			ID:       id,
			OutDir:   dist1,
			Local:    true,
		}); err != nil {
			t.Fatalf("Build(%s): %v", id, err)
		}
	}

	m1, err := eng.Publish(ctx, st, PublishOptions{
		SpecsDir: specsDir,
		BuiltDir: dist1,
		Release:  "v0.1.0",
		Commit:   "1111111111111111111111111111111111111111",
		Local:    true,
	})
	if err != nil {
		t.Fatalf("Publish v0.1.0: %v", err)
	}
	if len(m1.Artifacts) != 2 {
		t.Fatalf("v0.1.0 artifacts = %d, want 2", len(m1.Artifacts))
	}

	// Modify ONLY initramfs/demo_amd64; leave kernel/demo_amd64 untouched.
	writeSpec("initramfs/demo_amd64", "initramfs-v2")

	// Release v0.1.1: only initramfs builds; kernel is promoted.
	plan2, err := eng.Plan(ctx, st, PlanOptions{SpecsDir: specsDir, Local: true})
	if err != nil {
		t.Fatalf("Plan v0.1.1: %v", err)
	}
	if got := plan2.BuildIDs(); !slices.Equal(got, []string{"initramfs/demo_amd64"}) {
		t.Fatalf("v0.1.1 BuildIDs = %v, want [initramfs/demo_amd64]", got)
	}
	if got := plan2.PromoteIDs(); !slices.Equal(got, []string{"kernel/demo_amd64"}) {
		t.Fatalf("v0.1.1 PromoteIDs = %v, want [kernel/demo_amd64]", got)
	}

	dist2 := t.TempDir()
	for _, id := range plan2.BuildIDs() {
		if _, err := eng.Build(ctx, BuildOptions{
			SpecsDir: specsDir,
			ID:       id,
			OutDir:   dist2,
			Local:    true,
		}); err != nil {
			t.Fatalf("Build(%s) v0.1.1: %v", id, err)
		}
	}

	m2, err := eng.Publish(ctx, st, PublishOptions{
		SpecsDir:      specsDir,
		BuiltDir:      dist2,
		Release:       "v0.1.1",
		Commit:        "2222222222222222222222222222222222222222",
		PromotePolicy: PromoteCopy,
		Local:         true,
	})
	if err != nil {
		t.Fatalf("Publish v0.1.1: %v", err)
	}

	k2 := m2.Artifacts["kernel/demo_amd64"]
	if k2.BuiltInRelease != "v0.1.0" {
		t.Errorf("promoted kernel BuiltInRelease = %q, want v0.1.0", k2.BuiltInRelease)
	}
	if k2.SHA256 != m1.Artifacts["kernel/demo_amd64"].SHA256 {
		t.Errorf("promoted kernel SHA256 changed: %s vs %s", k2.SHA256, m1.Artifacts["kernel/demo_amd64"].SHA256)
	}
	if m2.Artifacts["initramfs/demo_amd64"].BuiltInRelease != "v0.1.1" {
		t.Errorf("rebuilt initramfs BuiltInRelease = %q, want v0.1.1", m2.Artifacts["initramfs/demo_amd64"].BuiltInRelease)
	}

	// Delete v0.1.0 completely to prove v0.1.1 is self-contained under
	// PromoteCopy.
	if err := os.RemoveAll(filepath.Join(storeDir, "v0.1.0")); err != nil {
		t.Fatal(err)
	}

	// Publish v0.1.2 with PromoteReference after v0.1.0 was pruned:
	// kernel/demo_amd64 has BuiltInRelease=v0.1.0 but lives at v0.1.1/.
	if _, err := eng.Publish(ctx, st, PublishOptions{
		SpecsDir:      specsDir,
		Release:       "v0.1.2",
		PromotePolicy: PromoteReference,
		Local:         true,
	}); err != nil {
		t.Fatalf("Publish v0.1.2 (PromoteReference after prune): %v", err)
	}

	// Verify consumer fetch library pulls both artifacts from "latest"
	// (v0.1.2, reference-promoted after v0.1.0 was deleted).
	client := fetch.New(fetch.LocalDir(storeDir), fetch.WithCacheDir(cacheDir))
	kRes, err := client.Fetch(ctx, "kernel/demo_amd64", "latest")
	if err != nil {
		t.Fatalf("fetch kernel from latest: %v", err)
	}
	kFile, err := kRes.File("out.txt")
	if err != nil {
		t.Fatal(err)
	}
	kBytes, err := os.ReadFile(kFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(kBytes) != "kernel-v1" {
		t.Errorf("fetched kernel payload = %q, want kernel-v1", kBytes)
	}

	iRes, err := client.Fetch(ctx, "initramfs/demo_amd64", "v0.1.1")
	if err != nil {
		t.Fatalf("fetch initramfs from v0.1.1: %v", err)
	}
	iFile, err := iRes.File("out.txt")
	if err != nil {
		t.Fatal(err)
	}
	iBytes, err := os.ReadFile(iFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(iBytes) != "initramfs-v2" {
		t.Errorf("fetched initramfs payload = %q, want initramfs-v2", iBytes)
	}
}

func TestPromoteReferencePolicy(t *testing.T) {
	ctx := context.Background()
	specsDir := t.TempDir()
	storeDir := t.TempDir()
	cacheDir := t.TempDir()

	dir := filepath.Join(specsDir, "misc", "only")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "artifact.yaml"), []byte("id: misc/only\nbuilder: exec\nparams:\n  script: run.sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte("#!/bin/sh\nprintf ok > \"$PREBUILT_OUT_DIR/a.txt\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	eng := New(nil)
	st := store.NewLocalFS(storeDir)
	dist := t.TempDir()
	if _, err := eng.Build(ctx, BuildOptions{SpecsDir: specsDir, ID: "misc/only", OutDir: dist, Local: true}); err != nil {
		t.Fatal(err)
	}
	m1, err := eng.Publish(ctx, st, PublishOptions{SpecsDir: specsDir, BuiltDir: dist, Release: "v0.1.0", Local: true})
	if err != nil {
		t.Fatal(err)
	}

	// Publish v0.1.1 with PromoteReference (no BuiltDir, no blob copy).
	m2, err := eng.Publish(ctx, st, PublishOptions{
		SpecsDir:      specsDir,
		Release:       "v0.1.1",
		PromotePolicy: PromoteReference,
		Local:         true,
	})
	if err != nil {
		t.Fatalf("Publish PromoteReference: %v", err)
	}
	if m2.Artifacts["misc/only"].URL != m1.Artifacts["misc/only"].URL {
		t.Errorf("PromoteReference URL = %q, want %q", m2.Artifacts["misc/only"].URL, m1.Artifacts["misc/only"].URL)
	}
	if _, err := os.Stat(filepath.Join(storeDir, "v0.1.1", "misc__only.tar.gz")); !os.IsNotExist(err) {
		t.Errorf("PromoteReference should not copy blob into v0.1.1")
	}

	client := fetch.New(fetch.LocalDir(storeDir), fetch.WithCacheDir(cacheDir))
	res, err := client.Fetch(ctx, "misc/only", "v0.1.1")
	if err != nil {
		t.Fatalf("fetch under PromoteReference: %v", err)
	}
	p, err := res.File("a.txt")
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "ok" {
		t.Errorf("payload = %q, want ok", got)
	}
}

func TestRelativeSpecsDirAndFilteredPlanPartialPinning(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	specsDir := filepath.Join(root, "artifacts")
	pinnedDir := filepath.Join(specsDir, "misc", "pinned")
	unpinnedDir := filepath.Join(specsDir, "misc", "unpinned")
	for _, d := range []string{pinnedDir, unpinnedDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	digest := "ghcr.io/u-root/test@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := os.WriteFile(filepath.Join(pinnedDir, "artifact.yaml"),
		[]byte("id: misc/pinned\nbuilder: exec\ntoolchain: "+digest+"\nparams:\n  script: build.sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pinnedDir, "build.sh"),
		[]byte("#!/bin/sh\nprintf ok > \"$PREBUILT_OUT_DIR/out.txt\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unpinnedDir, "artifact.yaml"),
		[]byte("id: misc/unpinned\nbuilder: exec\nparams:\n  script: build.sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unpinnedDir, "build.sh"),
		[]byte("#!/bin/sh\nprintf ok > \"$PREBUILT_OUT_DIR/out.txt\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	eng := New(nil)

	// Filtered non-local plan for misc/pinned must succeed even though
	// misc/unpinned has no toolchain set.
	plan, err := eng.Plan(ctx, nil, PlanOptions{
		SpecsDir:  specsDir,
		Local:     false,
		FilterIDs: []string{"misc/pinned"},
	})
	if err != nil {
		t.Fatalf("filtered Plan(misc/pinned): %v", err)
	}
	if got := plan.BuildIDs(); !slices.Equal(got, []string{"misc/pinned"}) {
		t.Fatalf("BuildIDs = %v, want [misc/pinned]", got)
	}

	// Relative --dir with --local must resolve SpecDir to an absolute path
	// so exec scripts run cleanly from temp WorkDir.
	t.Chdir(root)
	if _, err := eng.Build(ctx, BuildOptions{
		SpecsDir: "artifacts",
		ID:       "misc/unpinned",
		OutDir:   t.TempDir(),
		Local:    true,
	}); err != nil {
		t.Fatalf("Build with relative SpecsDir: %v", err)
	}

	// Explicit missing --base release must fail instead of treating all
	// artifacts as a fresh initial release.
	emptyStore := store.NewLocalFS(t.TempDir())
	if _, err := eng.Plan(ctx, emptyStore, PlanOptions{
		SpecsDir:    "artifacts",
		BaseRelease: "v9.9.9",
		Local:       true,
	}); err == nil {
		t.Fatal("Plan with explicit missing BaseRelease succeeded, want error")
	}
	// Force=true skips prior manifest lookup so bootstrapping works even
	// if the base release does not exist or lacks manifest.json.
	forcedPlan, err := eng.Plan(ctx, emptyStore, PlanOptions{
		SpecsDir:    "artifacts",
		BaseRelease: "v9.9.9",
		Force:       true,
		Local:       true,
	})
	if err != nil {
		t.Fatalf("Plan with Force=true failed: %v", err)
	}
	if len(forcedPlan.BuildIDs()) != 2 {
		t.Fatalf("forced BuildIDs = %v, want 2 items", forcedPlan.BuildIDs())
	}
	if _, err := eng.Publish(ctx, emptyStore, PublishOptions{
		SpecsDir: "artifacts",
		Release:  "latest",
		Local:    true,
	}); err == nil {
		t.Fatal("Publish with release=latest succeeded, want error")
	}
}
