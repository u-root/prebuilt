package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
)

// LocalRunner executes commands directly on the host machine. It is intended
// for local iteration and tests rather than hermetic releases.
type LocalRunner struct {
	digest string
}

// NewLocal constructs a LocalRunner. If digest is empty, Digest() returns
// "local".
func NewLocal(digest string) *LocalRunner {
	if digest == "" {
		digest = "local"
	}
	return &LocalRunner{digest: digest}
}

// Digest returns the runner digest string.
func (r *LocalRunner) Digest() string {
	return r.digest
}

// Paths returns the host paths unmodified.
func (r *LocalRunner) Paths(host Workspace) Workspace {
	return host
}

// Run executes cmd directly on the host.
func (r *LocalRunner) Run(ctx context.Context, _ Workspace, cmd Cmd) error {
	if len(cmd.Args) == 0 {
		return fmt.Errorf("runner command args must not be empty")
	}
	c := exec.CommandContext(ctx, cmd.Args[0], cmd.Args[1:]...)
	c.Dir = cmd.Dir
	c.Env = append(os.Environ(), cmd.Env...)
	c.Stdout = cmd.Stdout
	if c.Stdout == nil {
		c.Stdout = os.Stdout
	}
	c.Stderr = cmd.Stderr
	if c.Stderr == nil {
		c.Stderr = os.Stderr
	}
	return c.Run()
}
