// Package runner abstracts where build commands execute (a pinned OCI
// container or the local host) so Builders share one code path across both.
package runner

import (
	"context"
	"io"
)

// Workspace holds the four standard directories passed to every Builder.
type Workspace struct {
	SpecDir   string // Checked-in artifact directory (read-only).
	SourceDir string // Fetched upstream source directory (read-only).
	WorkDir   string // Scratch directory for intermediate build files (rw).
	OutDir    string // Final output files directory (rw).
}

// Cmd describes a single command executed inside a Runner.
type Cmd struct {
	Args   []string
	Dir    string   // Working directory in the runner's path namespace.
	Env    []string // Extra KEY=VALUE pairs.
	Stdout io.Writer
	Stderr io.Writer
}

// Runner executes build commands inside a reproducible environment (or
// locally).
type Runner interface {
	// Digest returns an immutable environment identifier folded into
	// BuildKey (e.g. "ghcr.io/u-root/prebuilt-linux@sha256:..." / "local").
	Digest() string
	// Paths translates host Workspace paths into the path namespace seen by
	// commands invoked via Run.
	Paths(host Workspace) Workspace
	// Run executes cmd with host's directories available at Paths(host).
	Run(ctx context.Context, host Workspace, cmd Cmd) error
}
