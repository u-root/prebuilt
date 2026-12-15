package builder

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"runtime"
	"strconv"

	"github.com/u-root/prebuilt/builder/pkg/runner"
)

// FreeBSD cross-builds FreeBSD kernels on Linux (or FreeBSD) hosts using
// FreeBSD's native tools/build/make.py bootstrap driver.
type FreeBSD struct{}

type freebsdParams struct {
	Target      string   `yaml:"target"`
	TargetArch  string   `yaml:"target_arch,omitempty"`
	Kernconf    string   `yaml:"kernconf,omitempty"`
	Config      string   `yaml:"config,omitempty"`
	CrossBinDir string   `yaml:"cross_bindir,omitempty"`
	Outputs     []string `yaml:"outputs,omitempty"`
	MakeArgs    []string `yaml:"make_args,omitempty"`
	Jobs        int      `yaml:"jobs,omitempty"`
}

// Name implements Builder.
func (FreeBSD) Name() string { return "freebsd" }

// Version implements Builder.
func (FreeBSD) Version() string { return "1" }

// Validate implements Builder.
func (FreeBSD) Validate(specDir string, params map[string]any) error {
	p, err := parseFreeBSDParams(params)
	if err != nil {
		return err
	}
	if p.Config != "" {
		if err := verifySpecFile(specDir, p.Config); err != nil {
			return fmt.Errorf("freebsd params: config: %w", err)
		}
	}
	return nil
}

func parseFreeBSDParams(params map[string]any) (*freebsdParams, error) {
	var p freebsdParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if p.Target == "" {
		return nil, fmt.Errorf("freebsd params: target is required")
	}
	if p.TargetArch == "" {
		p.TargetArch = p.Target
	}
	if p.Kernconf == "" {
		p.Kernconf = "GENERIC"
	}
	if err := validateRelPath("freebsd params: kernconf", p.Kernconf); err != nil {
		return nil, err
	}
	if path.Dir(p.Kernconf) != "." {
		return nil, fmt.Errorf("freebsd params: kernconf %q must be a bare name", p.Kernconf)
	}
	if p.Config != "" {
		if err := validateRelPath("freebsd params: config", p.Config); err != nil {
			return nil, err
		}
	}
	if len(p.Outputs) == 0 {
		p.Outputs = []string{"boot/kernel/kernel"}
	}
	if err := validateOutputs("freebsd params", p.Outputs); err != nil {
		return nil, err
	}
	if p.Jobs < 0 {
		return nil, fmt.Errorf("freebsd params: jobs must be >= 0")
	}
	return &p, nil
}

// Build implements Builder.
func (FreeBSD) Build(ctx context.Context, req Request) error {
	p, err := parseFreeBSDParams(req.Params)
	if err != nil {
		return err
	}
	if err := ensureWorkSubdirs(req.Workspace.WorkDir, "obj", "dest", "conf", "home", "tmp"); err != nil {
		return err
	}

	paths := req.Runner.Paths(req.Workspace)
	workSlash := filepath.ToSlash(paths.WorkDir)
	srcSlash := filepath.ToSlash(paths.SourceDir)
	objDir := path.Join(workSlash, "obj")
	destDir := path.Join(workSlash, "dest")
	confDir := path.Join(workSlash, "conf")

	var extraKernArgs []string
	if p.Config != "" {
		hostConfDir := filepath.Join(req.Workspace.WorkDir, "conf")
		if err := copyRegularBetweenRoots(req.Workspace.SpecDir, p.Config, hostConfDir, p.Kernconf, 0o644); err != nil {
			return fmt.Errorf("stage freebsd kernel config %s: %w", p.Config, err)
		}
		extraKernArgs = append(extraKernArgs, "KERNCONFDIR="+confDir)
	}

	jobs := p.Jobs
	if jobs == 0 {
		jobs = runtime.NumCPU()
	}

	env := []string{
		"MAKEOBJDIRPREFIX=" + objDir,
		"HOME=" + path.Join(workSlash, "home"),
		"TMPDIR=" + path.Join(workSlash, "tmp"),
	}

	baseArgs := func(parallel bool) []string {
		args := []string{"python3", path.Join(srcSlash, "tools/build/make.py")}
		if p.CrossBinDir != "" {
			args = append(args, "--cross-bindir="+p.CrossBinDir)
		}
		if parallel {
			args = append(args, "-j"+strconv.Itoa(jobs))
		}
		args = append(args,
			"TARGET="+p.Target,
			"TARGET_ARCH="+p.TargetArch,
		)
		args = append(args, p.MakeArgs...)
		return args
	}

	runMake := func(args []string) error {
		return req.Runner.Run(ctx, req.Workspace, runner.Cmd{
			Args:   args,
			Dir:    srcSlash,
			Env:    env,
			Stdout: req.Stdout,
			Stderr: req.Stderr,
		})
	}

	tcArgs := append(baseArgs(true), "kernel-toolchain")
	if err := runMake(tcArgs); err != nil {
		return fmt.Errorf("freebsd kernel-toolchain: %w", err)
	}

	bkArgs := baseArgs(true)
	bkArgs = append(bkArgs, "KERNCONF="+p.Kernconf)
	bkArgs = append(bkArgs, extraKernArgs...)
	bkArgs = append(bkArgs, "buildkernel")
	if err := runMake(bkArgs); err != nil {
		return fmt.Errorf("freebsd buildkernel: %w", err)
	}

	ikArgs := baseArgs(false)
	ikArgs = append(ikArgs, "KERNCONF="+p.Kernconf)
	ikArgs = append(ikArgs, extraKernArgs...)
	ikArgs = append(ikArgs, "DESTDIR="+destDir, "-DNO_ROOT", "installkernel")
	if err := runMake(ikArgs); err != nil {
		return fmt.Errorf("freebsd installkernel: %w", err)
	}

	for _, out := range p.Outputs {
		if err := copyRegularBetweenRoots(req.Workspace.WorkDir, path.Join("dest", out), req.Workspace.OutDir, path.Base(out), 0o644); err != nil {
			return fmt.Errorf("collect output %s: %w", out, err)
		}
	}
	return nil
}
