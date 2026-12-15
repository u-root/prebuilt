// Package builder defines the Builder interface, registry, deterministic
// .tar.gz packaging, and built-in artifact builders (linux, uroot, freebsd,
// exec).
package builder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/u-root/prebuilt/builder/pkg/runner"
	"gopkg.in/yaml.v3"
)

// Request holds all inputs and runtime handles for a single artifact build.
type Request struct {
	ID        string
	Workspace runner.Workspace
	Runner    runner.Runner
	Params    map[string]any
	Stdout    io.Writer
	Stderr    io.Writer
}

// Builder builds one category of artifact (for example, a Linux kernel or
// u-root initramfs) into Request.Workspace.OutDir.
type Builder interface {
	// Name returns the identifier matched against `builder:` in
	// artifact.yaml.
	Name() string
	// Version returns a recipe version folded into BuildKey. Bump this
	// whenever a builder logic change alters build outputs.
	Version() string
	// Validate checks builder-specific YAML params (and, when specDir is
	// non-empty, verifies referenced files exist inside specDir) before any
	// sources are fetched or commands run.
	Validate(specDir string, params map[string]any) error
	// Build compiles the artifact and writes its output files into
	// req.Workspace.OutDir.
	Build(ctx context.Context, req Request) error
}

// Registry maps builder names to Builder implementations.
type Registry struct {
	builders map[string]Builder
}

// NewRegistry builds a Registry from the given builders, rejecting empty or
// duplicate names.
func NewRegistry(builders ...Builder) (*Registry, error) {
	reg := &Registry{builders: make(map[string]Builder, len(builders))}
	for _, b := range builders {
		if b == nil {
			return nil, fmt.Errorf("builder must not be nil")
		}
		name := b.Name()
		if name == "" {
			return nil, fmt.Errorf("builder name must not be empty")
		}
		if _, exists := reg.builders[name]; exists {
			return nil, fmt.Errorf("duplicate builder %q", name)
		}
		reg.builders[name] = b
	}
	return reg, nil
}

// DefaultRegistry returns a Registry preloaded with all built-in builders.
func DefaultRegistry() *Registry {
	reg, err := NewRegistry(
		Linux{},
		URoot{},
		FreeBSD{},
		Exec{},
	)
	if err != nil {
		panic(fmt.Sprintf("default builder registry: %v", err))
	}
	return reg
}

// Get looks up a builder by name.
func (r *Registry) Get(name string) (Builder, bool) {
	b, ok := r.builders[name]
	return b, ok
}

// Names returns all registered builder names in sorted order.
func (r *Registry) Names() []string {
	return slices.Sorted(maps.Keys(r.builders))
}

// decodeParams converts a generic YAML params map into a typed struct while
// rejecting unknown keys.
func decodeParams(params map[string]any, dst any) error {
	if len(params) == 0 {
		return nil
	}
	raw, err := yaml.Marshal(params)
	if err != nil {
		return fmt.Errorf("encode params: %w", err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid params: %w", err)
	}
	return nil
}

// validateRelPath checks that p is a clean, non-empty relative slash path that
// stays within its root directory.
func validateRelPath(field, p string) error {
	if !fs.ValidPath(p) || p == "." || strings.ContainsAny(p, "\\\x00") {
		return fmt.Errorf("%s %q must be a clean relative slash path", field, p)
	}
	return nil
}

func validateOutputs(prefix string, outputs []string) error {
	if len(outputs) == 0 {
		return fmt.Errorf("%s: outputs must not be empty", prefix)
	}
	seenBase := make(map[string]string, len(outputs))
	for _, out := range outputs {
		if err := validateRelPath(prefix+": outputs", out); err != nil {
			return err
		}
		base := path.Base(out)
		if prev, ok := seenBase[base]; ok {
			return fmt.Errorf("%s: duplicate output basename %q (%q and %q)", prefix, base, prev, out)
		}
		seenBase[base] = out
	}
	return nil
}

// openRegularInRoot opens relPath strictly within rootDir via os.OpenRoot so
// symlinks pointing outside rootDir cannot be followed, and verifies the file
// is regular both before and after opening (preventing blocking opens on FIFOs
// and guarding against TOCTOU).
func openRegularInRoot(rootDir, relPath string) (*os.File, error) {
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	preInfo, err := root.Stat(relPath)
	if err != nil {
		return nil, err
	}
	if !preInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", relPath)
	}

	f, err := root.Open(relPath)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("%s is not a regular file", relPath)
	}
	return f, nil
}

func mkdirAllRoot(root *os.Root, rel string) error {
	if rel == "" || rel == "." {
		return nil
	}
	var cur string
	for seg := range strings.SplitSeq(rel, "/") {
		cur = path.Join(cur, seg)
		if err := root.Mkdir(cur, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return nil
}

func verifySpecFile(specDir, relPath string) error {
	if specDir == "" {
		return nil
	}
	f, err := openRegularInRoot(specDir, relPath)
	if err != nil {
		return fmt.Errorf("spec file %s: %w", relPath, err)
	}
	return f.Close()
}

// createExclusiveInRoot creates relPath strictly inside rootDir using O_EXCL
// so pre-existing files or symlinks planted by a container build fail instead
// of redirecting host writes outside rootDir.
func createExclusiveInRoot(rootDir, relPath string, mode os.FileMode) (*os.File, error) {
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	if err := mkdirAllRoot(root, path.Dir(relPath)); err != nil {
		return nil, err
	}
	return root.OpenFile(relPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
}

func copyRegularBetweenRoots(srcRoot, relSrc, dstRoot, relDst string, mode os.FileMode) (err error) {
	in, err := openRegularInRoot(srcRoot, relSrc)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := createExclusiveInRoot(dstRoot, relDst, mode)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := out.Close(); err == nil && cerr != nil {
			err = cerr
		}
	}()
	_, err = io.Copy(out, in)
	return err
}

func ensureWorkSubdirs(workDir string, names ...string) error {
	for _, name := range names {
		if err := os.MkdirAll(filepath.Join(workDir, name), 0o755); err != nil {
			return fmt.Errorf("create work subdir %s: %w", name, err)
		}
	}
	return nil
}
