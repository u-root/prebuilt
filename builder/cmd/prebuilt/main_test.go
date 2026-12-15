package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/u-root/prebuilt/builder/pkg/engine"
)

func TestCLILocalWorkflow(t *testing.T) {
	ctx := context.Background()
	specsDir := t.TempDir()
	storeDir := t.TempDir()
	distDir := t.TempDir()
	cacheDir := t.TempDir()

	artDir := filepath.Join(specsDir, "misc", "hello")
	if err := os.MkdirAll(artDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artDir, "artifact.yaml"),
		[]byte("id: misc/hello\nbuilder: exec\nparams:\n  script: build.sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artDir, "build.sh"),
		[]byte("#!/bin/sh\nprintf 'world' > \"$PREBUILT_OUT_DIR/greeting.txt\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer

	// verify (text and json)
	if err := run(ctx, []string{"verify", "--dir", specsDir}, &stdout, &stderr); err != nil {
		t.Fatalf("verify: %v (%s)", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "misc/hello") {
		t.Errorf("verify output = %q", stdout.String())
	}
	stdout.Reset()
	if err := run(ctx, []string{"verify", "--dir", specsDir, "--format", "json"}, &stdout, &stderr); err != nil {
		t.Fatalf("verify json: %v (%s)", err, stderr.String())
	}
	var verified []verifiedArtifact
	if err := json.Unmarshal(stdout.Bytes(), &verified); err != nil {
		t.Fatalf("unmarshal verify json: %v", err)
	}
	if len(verified) != 1 || verified[0].ID != "misc/hello" {
		t.Errorf("verified = %+v", verified)
	}
	if err := run(ctx, []string{"verify", specsDir}, &stdout, &stderr); err == nil {
		t.Errorf("verify with unexpected positional arg succeeded, want error")
	}

	// plan --format=json
	stdout.Reset()
	stderr.Reset()
	if err := run(ctx, []string{
		"plan", "--dir", specsDir, "--store", "localfs", "--local-dir", storeDir,
		"--local", "--format", "json",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("plan: %v (%s)", err, stderr.String())
	}
	var plan1 engine.Plan
	if err := json.Unmarshal(stdout.Bytes(), &plan1); err != nil {
		t.Fatalf("unmarshal plan %q: %v", stdout.String(), err)
	}
	if got := plan1.BuildIDs(); !slices.Equal(got, []string{"misc/hello"}) {
		t.Fatalf("BuildIDs = %v, want [misc/hello]", got)
	}

	// build
	stdout.Reset()
	stderr.Reset()
	if err := run(ctx, []string{
		"build", "--dir", specsDir, "--id", "misc/hello", "--out", distDir, "--local",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("build: %v (%s)", err, stderr.String())
	}

	// publish
	stdout.Reset()
	stderr.Reset()
	if err := run(ctx, []string{
		"publish", "--dir", specsDir, "--built-dir", distDir, "--release", "v0.1.0",
		"--store", "localfs", "--local-dir", storeDir, "--local",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("publish: %v (%s)", err, stderr.String())
	}

	// plan again -> zero dirty builds, one promoted item
	stdout.Reset()
	stderr.Reset()
	if err := run(ctx, []string{
		"plan", "--dir", specsDir, "--store", "localfs", "--local-dir", storeDir,
		"--local", "--format", "json",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("second plan: %v (%s)", err, stderr.String())
	}
	var plan2 engine.Plan
	if err := json.Unmarshal(stdout.Bytes(), &plan2); err != nil {
		t.Fatalf("unmarshal second plan: %v", err)
	}
	if got := plan2.BuildIDs(); len(got) != 0 {
		t.Fatalf("second BuildIDs = %v, want empty", got)
	}
	if got := plan2.PromoteIDs(); !slices.Equal(got, []string{"misc/hello"}) {
		t.Fatalf("second PromoteIDs = %v, want [misc/hello]", got)
	}

	// fetch --file greeting.txt
	stdout.Reset()
	stderr.Reset()
	if err := run(ctx, []string{
		"fetch", "--store", "localfs", "--local-dir", storeDir, "--cache-dir", cacheDir,
		"--file", "greeting.txt", "misc/hello@latest",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("fetch: %v (%s)", err, stderr.String())
	}
	gotPath := strings.TrimSpace(stdout.String())
	data, err := os.ReadFile(gotPath)
	if err != nil {
		t.Fatalf("read fetched file %s: %v", gotPath, err)
	}
	if string(data) != "world" {
		t.Errorf("fetched content = %q, want world", data)
	}
}

func TestHelpDoesNotLeakGitHubToken(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "SUPER_SECRET_TOKEN_12345")
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"plan", "--help"}, &stdout, &stderr); err != nil {
		t.Fatalf("plan --help returned error: %v", err)
	}
	if strings.Contains(stderr.String(), "SUPER_SECRET_TOKEN_12345") ||
		strings.Contains(stdout.String(), "SUPER_SECRET_TOKEN_12345") {
		t.Fatalf("help output leaked GITHUB_TOKEN:\n%s\n%s", stdout.String(), stderr.String())
	}
}
