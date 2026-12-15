package builder

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"slices"
	"time"

	"github.com/u-root/prebuilt/builder/pkg/runner"
)

// URoot builds a u-root initramfs archive from a pinned u-root source tree.
type URoot struct{}

type urootParams struct {
	GOOS        string   `yaml:"goos,omitempty"`
	GOARCH      string   `yaml:"goarch"`
	Commands    []string `yaml:"commands,omitempty"`
	Format      string   `yaml:"format,omitempty"`
	OutputName  string   `yaml:"output_name,omitempty"`
	Compression string   `yaml:"compression,omitempty"`
	ExtraArgs   []string `yaml:"extra_args,omitempty"`
}

// Name implements Builder.
func (URoot) Name() string { return "uroot" }

// Version implements Builder.
func (URoot) Version() string { return "1" }

// Validate implements Builder.
func (URoot) Validate(_ string, params map[string]any) error {
	_, err := parseURootParams(params)
	return err
}

func parseURootParams(params map[string]any) (*urootParams, error) {
	var p urootParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if p.GOOS == "" {
		p.GOOS = "linux"
	}
	if p.GOARCH == "" {
		return nil, fmt.Errorf("uroot params: goarch is required")
	}
	if p.Format == "" {
		p.Format = "cpio"
	}
	switch p.Compression {
	case "", "none", "gzip":
	default:
		return nil, fmt.Errorf("uroot params: unsupported compression %q (want none or gzip)", p.Compression)
	}
	if p.OutputName == "" {
		p.OutputName = "initramfs." + p.Format
		if p.Compression == "gzip" {
			p.OutputName += ".gz"
		}
	}
	if err := validateRelPath("uroot params: output_name", p.OutputName); err != nil {
		return nil, err
	}
	return &p, nil
}

// Build implements Builder.
func (URoot) Build(ctx context.Context, req Request) error {
	p, err := parseURootParams(req.Params)
	if err != nil {
		return err
	}
	if err := ensureWorkSubdirs(req.Workspace.WorkDir, "bin", "home", "tmp", "gocache", "gomodcache", "gopath"); err != nil {
		return err
	}

	paths := req.Runner.Paths(req.Workspace)
	workSlash := filepath.ToSlash(paths.WorkDir)
	srcSlash := filepath.ToSlash(paths.SourceDir)
	toolBin := path.Join(workSlash, "bin", "u-root")
	runRawPath := path.Join(workSlash, "initramfs.raw")

	baseEnv := []string{
		"GOTOOLCHAIN=local",
		"GOPACKAGESDRIVER=off",
		"GOFLAGS=-modcacherw",
		"HOME=" + path.Join(workSlash, "home"),
		"TMPDIR=" + path.Join(workSlash, "tmp"),
		"GOCACHE=" + path.Join(workSlash, "gocache"),
		"GOMODCACHE=" + path.Join(workSlash, "gomodcache"),
		"GOPATH=" + path.Join(workSlash, "gopath"),
	}

	// Build the u-root generator binary for the host architecture first so
	// cross-arch initramfs builds (e.g. arm64 on amd64) can execute it
	// before switching GOOS/GOARCH for target commands. Use -buildvcs=false
	// so go build avoids invoking git on a :ro mount with another UID.
	if err := req.Runner.Run(ctx, req.Workspace, runner.Cmd{
		Args:   []string{"go", "build", "-buildvcs=false", "-o", toolBin, "."},
		Dir:    srcSlash,
		Env:    slices.Concat(baseEnv, []string{"GOOS=", "GOARCH=", "CGO_ENABLED=0"}),
		Stdout: req.Stdout,
		Stderr: req.Stderr,
	}); err != nil {
		return fmt.Errorf("build u-root generator: %w", err)
	}

	targetEnv := slices.Concat(baseEnv, []string{
		"GOOS=" + p.GOOS,
		"GOARCH=" + p.GOARCH,
		"CGO_ENABLED=0",
	})

	args := []string{toolBin, "-format", p.Format, "-o", runRawPath}
	args = append(args, p.ExtraArgs...)
	args = append(args, p.Commands...)

	if err := req.Runner.Run(ctx, req.Workspace, runner.Cmd{
		Args:   args,
		Dir:    srcSlash,
		Env:    targetEnv,
		Stdout: req.Stdout,
		Stderr: req.Stderr,
	}); err != nil {
		return fmt.Errorf("u-root build: %w", err)
	}

	if p.Compression == "gzip" {
		if err := compressGzipDeterministic(req.Workspace.WorkDir, "initramfs.raw", req.Workspace.OutDir, p.OutputName); err != nil {
			return fmt.Errorf("gzip u-root initramfs: %w", err)
		}
		return nil
	}
	if err := copyRegularBetweenRoots(req.Workspace.WorkDir, "initramfs.raw", req.Workspace.OutDir, p.OutputName, 0o644); err != nil {
		return fmt.Errorf("stage u-root initramfs: %w", err)
	}
	return nil
}

func compressGzipDeterministic(srcRoot, relSrc, dstRoot, relDst string) (err error) {
	in, err := openRegularInRoot(srcRoot, relSrc)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := createExclusiveInRoot(dstRoot, relDst, 0o644)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := out.Close(); err == nil && cerr != nil {
			err = cerr
		}
	}()

	gz, err := gzip.NewWriterLevel(out, gzip.BestCompression)
	if err != nil {
		return err
	}
	gz.ModTime = time.Time{}
	gz.OS = 255
	if _, err := io.Copy(gz, in); err != nil {
		_ = gz.Close()
		return err
	}
	return gz.Close()
}
