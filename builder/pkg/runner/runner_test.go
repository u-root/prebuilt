package runner

import (
	"bytes"
	"context"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestContainerRunnerArgs(t *testing.T) {
	img := "ghcr.io/u-root/prebuilt-linux@sha256:" + strings.Repeat("a", 64)
	r, err := NewContainer("docker", img)
	if err != nil {
		t.Fatalf("NewContainer: %v", err)
	}
	host := Workspace{
		SpecDir:   "/tmp/spec",
		SourceDir: "/tmp/src",
		WorkDir:   "/tmp/work",
		OutDir:    "/tmp/out",
	}
	p := r.Paths(host)
	if p.SpecDir != "/spec" || p.SourceDir != "/src" || p.WorkDir != "/work" || p.OutDir != "/out" {
		t.Fatalf("unexpected container paths: %+v", p)
	}

	args, err := r.buildArgs(host, Cmd{
		Args: []string{"make", "-j4"},
		Dir:  p.SourceDir,
		Env:  []string{"ARCH=arm64"},
	}, "prebuilt-test")
	if err != nil {
		t.Fatalf("buildArgs: %v", err)
	}
	for _, want := range []string{
		"run", "--rm", "--init", "--network=none", "--name", "prebuilt-test", "--user",
		"/tmp/spec:/spec:ro", "/tmp/src:/src:ro",
		"/tmp/work:/work:rw", "/tmp/out:/out:rw",
		"-w", "/src", "-e", "ARCH=arm64", img, "make", "-j4",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("args %v missing %q", args, want)
		}
	}

	pr, err := NewContainer("/usr/bin/podman", img)
	if err != nil {
		t.Fatalf("NewContainer(podman): %v", err)
	}
	pArgs, err := pr.buildArgs(host, Cmd{Args: []string{"true"}}, "prebuilt-pod")
	if err != nil {
		t.Fatalf("podman buildArgs: %v", err)
	}
	if os.Getuid() != 0 {
		if !slices.Contains(pArgs, "--userns=keep-id") {
			t.Errorf("podman args %v missing --userns=keep-id", pArgs)
		}
		if slices.Contains(pArgs, "--user") {
			t.Errorf("podman rootless args %v should not pass --user", pArgs)
		}
	}
}

func TestLocalRunnerExec(t *testing.T) {
	r := NewLocal("")
	if r.Digest() != "local" {
		t.Fatalf("Digest = %q, want local", r.Digest())
	}
	var out bytes.Buffer
	err := r.Run(context.Background(), Workspace{}, Cmd{
		Args:   []string{"sh", "-c", "printf '%s' \"$PREBUILT_TEST\""},
		Env:    []string{"PREBUILT_TEST=hello"},
		Stdout: &out,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.String() != "hello" {
		t.Errorf("stdout = %q, want hello", out.String())
	}
}
