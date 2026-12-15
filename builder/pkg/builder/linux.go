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

// Linux builds Linux kernel images out-of-tree using kbuild.
type Linux struct{}

type linuxParams struct {
	Arch            string   `yaml:"arch"`
	Config          string   `yaml:"config"`
	ConfigFragments []string `yaml:"config_fragments,omitempty"`
	Target          string   `yaml:"target"`
	Outputs         []string `yaml:"outputs"`
	CrossCompile    string   `yaml:"cross_compile,omitempty"`
	MakeArgs        []string `yaml:"make_args,omitempty"`
	Jobs            int      `yaml:"jobs,omitempty"`
}

// Name implements Builder.
func (Linux) Name() string { return "linux" }

// Version implements Builder.
func (Linux) Version() string { return "1" }

// Validate implements Builder.
func (Linux) Validate(specDir string, params map[string]any) error {
	p, err := parseLinuxParams(params)
	if err != nil {
		return err
	}
	if err := verifySpecFile(specDir, p.Config); err != nil {
		return fmt.Errorf("linux params: config: %w", err)
	}
	for _, frag := range p.ConfigFragments {
		if err := verifySpecFile(specDir, frag); err != nil {
			return fmt.Errorf("linux params: config_fragments: %w", err)
		}
	}
	return nil
}

func parseLinuxParams(params map[string]any) (*linuxParams, error) {
	var p linuxParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if p.Arch == "" {
		return nil, fmt.Errorf("linux params: arch is required")
	}
	if err := validateRelPath("linux params: config", p.Config); err != nil {
		return nil, err
	}
	for _, frag := range p.ConfigFragments {
		if err := validateRelPath("linux params: config_fragments", frag); err != nil {
			return nil, err
		}
	}
	if p.Target == "" {
		return nil, fmt.Errorf("linux params: target is required")
	}
	if err := validateOutputs("linux params", p.Outputs); err != nil {
		return nil, err
	}
	if p.Jobs < 0 {
		return nil, fmt.Errorf("linux params: jobs must be >= 0")
	}
	return &p, nil
}

// Build implements Builder.
func (Linux) Build(ctx context.Context, req Request) error {
	p, err := parseLinuxParams(req.Params)
	if err != nil {
		return err
	}
	if err := ensureWorkSubdirs(req.Workspace.WorkDir, "build", "home", "tmp"); err != nil {
		return err
	}

	hostBuildDir := filepath.Join(req.Workspace.WorkDir, "build")
	if err := copyRegularBetweenRoots(req.Workspace.SpecDir, p.Config, hostBuildDir, ".config", 0o644); err != nil {
		return fmt.Errorf("stage kernel config %s: %w", p.Config, err)
	}

	paths := req.Runner.Paths(req.Workspace)
	workSlash := filepath.ToSlash(paths.WorkDir)
	runBuildDir := path.Join(workSlash, "build")
	runSrcDir := filepath.ToSlash(paths.SourceDir)
	runSpecDir := filepath.ToSlash(paths.SpecDir)

	env := []string{
		"ARCH=" + p.Arch,
		"KBUILD_BUILD_TIMESTAMP=1970-01-01 00:00:00 UTC",
		"KBUILD_BUILD_USER=prebuilt",
		"KBUILD_BUILD_HOST=prebuilt",
		"KBUILD_BUILD_VERSION=1",
		"HOME=" + path.Join(workSlash, "home"),
		"TMPDIR=" + path.Join(workSlash, "tmp"),
	}
	if p.CrossCompile != "" {
		env = append(env, "CROSS_COMPILE="+p.CrossCompile)
	}

	// All commands run in writable runBuildDir (runSrcDir is mounted :ro).
	runInBuild := func(args []string) error {
		return req.Runner.Run(ctx, req.Workspace, runner.Cmd{
			Args:   args,
			Dir:    runBuildDir,
			Env:    env,
			Stdout: req.Stdout,
			Stderr: req.Stderr,
		})
	}

	if len(p.ConfigFragments) > 0 {
		mergeArgs := []string{
			"sh",
			path.Join(runSrcDir, "scripts/kconfig/merge_config.sh"),
			"-m",
			"-O", runBuildDir,
			path.Join(runBuildDir, ".config"),
		}
		for _, frag := range p.ConfigFragments {
			mergeArgs = append(mergeArgs, path.Join(runSpecDir, frag))
		}
		if err := runInBuild(mergeArgs); err != nil {
			return fmt.Errorf("merge kernel config fragments: %w", err)
		}
	}

	olddefArgs := []string{"make", "-C", runSrcDir, "O=" + runBuildDir}
	olddefArgs = append(olddefArgs, p.MakeArgs...)
	olddefArgs = append(olddefArgs, "olddefconfig")
	if err := runInBuild(olddefArgs); err != nil {
		return fmt.Errorf("make olddefconfig: %w", err)
	}

	jobs := p.Jobs
	if jobs == 0 {
		jobs = runtime.NumCPU()
	}
	buildArgs := []string{"make", "-C", runSrcDir, "O=" + runBuildDir, "-j" + strconv.Itoa(jobs)}
	buildArgs = append(buildArgs, p.MakeArgs...)
	buildArgs = append(buildArgs, p.Target)
	if err := runInBuild(buildArgs); err != nil {
		return fmt.Errorf("make %s: %w", p.Target, err)
	}

	for _, out := range p.Outputs {
		if err := copyRegularBetweenRoots(hostBuildDir, out, req.Workspace.OutDir, path.Base(out), 0o644); err != nil {
			return fmt.Errorf("collect output %s: %w", out, err)
		}
	}
	return nil
}
