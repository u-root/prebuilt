package builder

import (
	"context"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/u-root/prebuilt/builder/pkg/runner"
)

// Exec is a generic escape-hatch Builder that runs a checked-in shell script
// from the artifact's spec directory inside the configured Runner.
type Exec struct{}

type execParams struct {
	Script string            `yaml:"script"`
	Args   []string          `yaml:"args,omitempty"`
	Env    map[string]string `yaml:"env,omitempty"`
}

// Name implements Builder.
func (Exec) Name() string { return "exec" }

// Version implements Builder.
func (Exec) Version() string { return "1" }

// Validate implements Builder.
func (Exec) Validate(specDir string, params map[string]any) error {
	p, err := parseExecParams(params)
	if err != nil {
		return err
	}
	if err := verifySpecFile(specDir, p.Script); err != nil {
		return fmt.Errorf("exec params: script: %w", err)
	}
	return nil
}

func parseExecParams(params map[string]any) (*execParams, error) {
	var p execParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if err := validateRelPath("exec params: script", p.Script); err != nil {
		return nil, err
	}
	for k := range p.Env {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			return nil, fmt.Errorf("exec params: invalid env key %q", k)
		}
	}
	return &p, nil
}

// Build implements Builder.
func (Exec) Build(ctx context.Context, req Request) error {
	p, err := parseExecParams(req.Params)
	if err != nil {
		return err
	}
	f, err := openRegularInRoot(req.Workspace.SpecDir, p.Script)
	if err != nil {
		return fmt.Errorf("open exec script %s: %w", p.Script, err)
	}
	_ = f.Close()
	if err := ensureWorkSubdirs(req.Workspace.WorkDir, "home", "tmp"); err != nil {
		return err
	}

	paths := req.Runner.Paths(req.Workspace)
	workSlash := filepath.ToSlash(paths.WorkDir)
	scriptPath := path.Join(filepath.ToSlash(paths.SpecDir), p.Script)

	env := []string{
		"PREBUILT_ID=" + req.ID,
		"PREBUILT_SPEC_DIR=" + filepath.ToSlash(paths.SpecDir),
		"PREBUILT_SOURCE_DIR=" + filepath.ToSlash(paths.SourceDir),
		"PREBUILT_WORK_DIR=" + workSlash,
		"PREBUILT_OUT_DIR=" + filepath.ToSlash(paths.OutDir),
		"HOME=" + path.Join(workSlash, "home"),
		"TMPDIR=" + path.Join(workSlash, "tmp"),
	}
	for _, k := range slices.Sorted(maps.Keys(p.Env)) {
		env = append(env, k+"="+p.Env[k])
	}

	args := append([]string{"sh", "--", scriptPath}, p.Args...)
	return req.Runner.Run(ctx, req.Workspace, runner.Cmd{
		Args:   args,
		Dir:    workSlash,
		Env:    env,
		Stdout: req.Stdout,
		Stderr: req.Stderr,
	})
}
