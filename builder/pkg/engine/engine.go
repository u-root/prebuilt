// Package engine orchestrates planning, building, promoting, and publishing
// umbrella releases across configured Builders, Runners, and Stores.
package engine

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/u-root/prebuilt/builder/pkg/builder"
	"github.com/u-root/prebuilt/builder/pkg/runner"
	"github.com/u-root/prebuilt/builder/pkg/source"
	"github.com/u-root/prebuilt/builder/pkg/spec"
	"github.com/u-root/prebuilt/builder/pkg/store"
	"github.com/u-root/prebuilt/manifest"
)

// Action indicates whether an artifact needs rebuilding or can be promoted.
type Action string

const (
	ActionBuild   Action = "build"
	ActionPromote Action = "promote"
)

// PromotePolicy controls how unchanged artifacts are carried forward into a
// new umbrella release.
type PromotePolicy string

const (
	// PromoteCopy downloads unchanged blobs from the prior release,
	// verifies their SHA-256, and re-uploads them into the new release so
	// every release is self-contained and old releases can be pruned.
	PromoteCopy PromotePolicy = "copy"
	// PromoteReference leaves unchanged blobs in their original release and
	// records their prior URL in the new manifest.json.
	PromoteReference PromotePolicy = "reference"
)

// ParsePromotePolicy parses "copy" (default when empty) or "reference".
func ParsePromotePolicy(s string) (PromotePolicy, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", string(PromoteCopy):
		return PromoteCopy, nil
	case string(PromoteReference):
		return PromoteReference, nil
	default:
		return "", fmt.Errorf("unknown promote policy %q (want copy or reference)", s)
	}
}

// Engine coordinates artifact verification, planning, building, and publishing.
type Engine struct {
	Registry *builder.Registry
	// ContainerRuntime optionally overrides docker/podman auto-detection.
	ContainerRuntime string
}

// New returns an Engine using reg (or builder.DefaultRegistry if reg is nil).
func New(reg *builder.Registry) *Engine {
	if reg == nil {
		reg = builder.DefaultRegistry()
	}
	return &Engine{Registry: reg}
}

type resolvedSpec struct {
	builder      builder.Builder
	runnerDigest string
	buildKey     string
}

// resolveSpec validates s against its registered Builder, determines the
// effective runner digest, and computes the offline BuildKey in one pass.
func (e *Engine) resolveSpec(s *spec.Artifact, local bool) (resolvedSpec, error) {
	b, ok := e.Registry.Get(s.Builder)
	if !ok {
		return resolvedSpec{}, fmt.Errorf("artifact %q: unknown builder %q (available: %v)",
			s.ID, s.Builder, e.Registry.Names())
	}
	if err := b.Validate(s.Dir, s.Params); err != nil {
		return resolvedSpec{}, fmt.Errorf("artifact %q: %w", s.ID, err)
	}
	digest := "local"
	if !local {
		if s.Toolchain == "" {
			return resolvedSpec{}, fmt.Errorf("artifact %q: toolchain is required unless --local is set", s.ID)
		}
		digest = s.Toolchain
	}
	key, err := spec.BuildKey(s, b.Version(), digest)
	if err != nil {
		return resolvedSpec{}, fmt.Errorf("artifact %q: %w", s.ID, err)
	}
	return resolvedSpec{
		builder:      b,
		runnerDigest: digest,
		buildKey:     key,
	}, nil
}

// Verify loads and validates all artifact specs under specsDir, including
// builder-specific YAML params and spec-directory file integrity. If
// requireToolchain is true, every artifact must declare a pinned toolchain.
func (e *Engine) Verify(specsDir string, requireToolchain bool) ([]*spec.Artifact, error) {
	specs, err := spec.LoadDir(specsDir)
	if err != nil {
		return nil, err
	}
	if len(specs) == 0 {
		return nil, fmt.Errorf("no %s files found under %s", spec.Filename, specsDir)
	}
	for _, s := range specs {
		if requireToolchain && s.Toolchain == "" {
			return nil, fmt.Errorf("artifact %q: toolchain is required", s.ID)
		}
		// resolveSpec validates builder params and computes BuildKey,
		// also checking spec-dir file integrity (no symlinks/FIFOs).
		if _, err := e.resolveSpec(s, s.Toolchain == ""); err != nil {
			return nil, err
		}
	}
	return specs, nil
}

// PlanOptions configures Engine.Plan.
type PlanOptions struct {
	SpecsDir string
	// BaseRelease is the prior release to diff against (default "latest").
	BaseRelease string
	// Local uses the "local" runner digest instead of pinned toolchains.
	Local bool
	// Force rebuilds all artifacts even when unchanged.
	Force     bool
	FilterIDs []string
}

// PlanItem describes the planned action for one artifact.
type PlanItem struct {
	ID       string             `json:"id"`
	Builder  string             `json:"builder"`
	Action   Action             `json:"action"`
	Reason   string             `json:"reason"`
	BuildKey string             `json:"build_key"`
	Previous *manifest.Artifact `json:"previous,omitempty"`
}

// Plan summarizes which artifacts must be built vs. promoted for the next
// release.
type Plan struct {
	BaseRelease string     `json:"base_release,omitempty"`
	Items       []PlanItem `json:"items"`
}

// BuildIDs returns the sorted artifact IDs scheduled to be built.
func (p *Plan) BuildIDs() []string { return p.idsFor(ActionBuild) }

// PromoteIDs returns the sorted artifact IDs scheduled to be promoted.
func (p *Plan) PromoteIDs() []string { return p.idsFor(ActionPromote) }

func (p *Plan) idsFor(action Action) []string {
	ids := []string{}
	for _, item := range p.Items {
		if item.Action == action {
			ids = append(ids, item.ID)
		}
	}
	return ids
}

// Plan compares checked-in specs against the prior release manifest from
// reader and classifies each selected artifact as build or promote.
func (e *Engine) Plan(ctx context.Context, reader store.Reader, opts PlanOptions) (*Plan, error) {
	specs, err := spec.LoadDir(opts.SpecsDir)
	if err != nil {
		return nil, err
	}
	if len(specs) == 0 {
		return nil, fmt.Errorf("no %s files found under %s", spec.Filename, opts.SpecsDir)
	}
	if len(opts.FilterIDs) > 0 {
		specs, err = filterSpecs(specs, opts.FilterIDs)
		if err != nil {
			return nil, err
		}
	}

	resolved := make([]resolvedSpec, len(specs))
	for i, s := range specs {
		r, err := e.resolveSpec(s, opts.Local)
		if err != nil {
			return nil, err
		}
		resolved[i] = r
	}

	var prev *manifest.Manifest
	if reader != nil && !opts.Force {
		baseRel := cmp.Or(opts.BaseRelease, "latest")
		var err error
		prev, err = reader.GetManifest(ctx, baseRel)
		if err != nil {
			if baseRel != "latest" || !errors.Is(err, store.ErrNotFound) {
				return nil, fmt.Errorf("read base manifest %q: %w", baseRel, err)
			}
			prev = nil
		}
	}

	plan := &Plan{}
	if prev != nil {
		plan.BaseRelease = prev.Release
	}

	for i, s := range specs {
		key := resolved[i].buildKey
		item := PlanItem{
			ID:       s.ID,
			Builder:  s.Builder,
			BuildKey: key,
		}
		var prevArt manifest.Artifact
		var hasPrev bool
		if prev != nil {
			prevArt, hasPrev = prev.Artifacts[s.ID]
		}
		switch {
		case opts.Force:
			item.Action = ActionBuild
			item.Reason = "forced rebuild"
		case prev == nil:
			item.Action = ActionBuild
			item.Reason = "no previous release"
		case !hasPrev:
			item.Action = ActionBuild
			item.Reason = "new artifact"
		case prevArt.BuildKey != key:
			item.Action = ActionBuild
			item.Reason = "inputs changed"
		default:
			item.Action = ActionPromote
			item.Reason = fmt.Sprintf("unchanged since %s", prevArt.BuiltInRelease)
			item.Previous = &prevArt
		}
		plan.Items = append(plan.Items, item)
	}
	return plan, nil
}

// BuildOptions configures Engine.Build.
type BuildOptions struct {
	SpecsDir string
	ID       string
	OutDir   string // Destination directory for <asset>.tar.gz + .meta.json
	Local    bool
	Stdout   io.Writer
	Stderr   io.Writer
}

// BuildMeta is written alongside each built .tar.gz archive as
// <asset_name>.meta.json so a separate publish job can verify and assemble the
// umbrella manifest without rebuilding.
type BuildMeta struct {
	ID        string              `json:"id"`
	Builder   string              `json:"builder"`
	BuildKey  string              `json:"build_key"`
	AssetName string              `json:"asset_name"`
	SHA256    string              `json:"sha256"`
	Size      int64               `json:"size"`
	Files     []string            `json:"files"`
	Source    manifest.SourceInfo `json:"source,omitzero"`
	Toolchain string              `json:"toolchain,omitempty"`
}

// MetaFilename returns the sidecar metadata filename for an asset archive.
func MetaFilename(assetName string) string {
	return assetName + ".meta.json"
}

// Build fetches pinned sources, executes the target artifact's Builder, packs
// its outputs into a deterministic .tar.gz archive, and writes the sidecar
// .meta.json file into opts.OutDir. Only the target artifact's spec directory
// is loaded and verified.
func (e *Engine) Build(ctx context.Context, opts BuildOptions) (*BuildMeta, error) {
	if opts.OutDir == "" {
		return nil, fmt.Errorf("build output directory must not be empty")
	}
	if err := manifest.ValidateID(opts.ID); err != nil {
		return nil, err
	}

	specPath := filepath.Join(opts.SpecsDir, filepath.FromSlash(opts.ID), spec.Filename)
	target, err := spec.LoadFile(specPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("artifact %q not found under %s", opts.ID, opts.SpecsDir)
		}
		return nil, err
	}
	if target.ID != opts.ID {
		return nil, fmt.Errorf("%s: id %q does not match requested %q", specPath, target.ID, opts.ID)
	}

	res, err := e.resolveSpec(target, opts.Local)
	if err != nil {
		return nil, err
	}
	run, err := e.makeRunner(res.runnerDigest, opts.Local)
	if err != nil {
		return nil, fmt.Errorf("artifact %q: %w", target.ID, err)
	}
	assetName, err := manifest.AssetName(target.ID)
	if err != nil {
		return nil, err
	}

	tmpRoot, err := os.MkdirTemp("", "prebuilt-build-*")
	if err != nil {
		return nil, fmt.Errorf("create build workspace: %w", err)
	}
	defer func() { removeAllWritable(tmpRoot) }()

	absTmp, err := filepath.Abs(tmpRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve build workspace: %w", err)
	}
	tmpRoot = absTmp

	ws := runner.Workspace{
		SpecDir:   target.Dir,
		SourceDir: filepath.Join(tmpRoot, "src"),
		WorkDir:   filepath.Join(tmpRoot, "work"),
		OutDir:    filepath.Join(tmpRoot, "out"),
	}
	for _, dir := range []string{ws.SourceDir, ws.WorkDir, ws.OutDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create workspace dir: %w", err)
		}
	}

	if err := source.Fetch(ctx, target.Source, ws.SourceDir); err != nil {
		return nil, fmt.Errorf("fetch source for %s: %w", target.ID, err)
	}
	if err := res.builder.Build(ctx, builder.Request{
		ID:        target.ID,
		Workspace: ws,
		Runner:    run,
		Params:    target.Params,
		Stdout:    opts.Stdout,
		Stderr:    opts.Stderr,
	}); err != nil {
		return nil, fmt.Errorf("build %s: %w", target.ID, err)
	}

	if err := os.MkdirAll(opts.OutDir, 0o755); err != nil {
		return nil, fmt.Errorf("create out dir %s: %w", opts.OutDir, err)
	}
	archivePath := filepath.Join(opts.OutDir, assetName)
	packed, err := builder.PackTarGz(ws.OutDir, archivePath)
	if err != nil {
		return nil, fmt.Errorf("pack %s: %w", target.ID, err)
	}

	meta := &BuildMeta{
		ID:        target.ID,
		Builder:   target.Builder,
		BuildKey:  res.buildKey,
		AssetName: assetName,
		SHA256:    packed.SHA256,
		Size:      packed.Size,
		Files:     packed.Files,
		Source:    target.Source.ManifestSource(),
		Toolchain: run.Digest(),
	}
	var metaBuf bytes.Buffer
	enc := json.NewEncoder(&metaBuf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(meta); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(opts.OutDir, MetaFilename(assetName)), metaBuf.Bytes(), 0o644); err != nil {
		return nil, fmt.Errorf("write build metadata: %w", err)
	}
	return meta, nil
}

// PublishOptions configures Engine.Publish.
type PublishOptions struct {
	SpecsDir string
	// BuiltDir holds .tar.gz and .meta.json files produced by Build.
	BuiltDir      string
	Release       string
	Commit        string
	BaseRelease   string
	PromotePolicy PromotePolicy
	Local         bool
	Force         bool
}

// Publish combines newly built artifacts from opts.BuiltDir with unchanged
// artifacts promoted from the prior release, verifies every SHA-256 digest,
// generates manifest.json + SHA256SUMS + release notes, and publishes to pub.
func (e *Engine) Publish(ctx context.Context, pub store.Publisher, opts PublishOptions) (*manifest.Manifest, error) {
	if pub == nil {
		return nil, fmt.Errorf("publisher must not be nil")
	}
	if err := manifest.ValidateRelease(opts.Release); err != nil {
		return nil, err
	}
	policy, err := ParsePromotePolicy(string(opts.PromotePolicy))
	if err != nil {
		return nil, err
	}

	plan, err := e.Plan(ctx, pub, PlanOptions{
		SpecsDir:    opts.SpecsDir,
		BaseRelease: opts.BaseRelease,
		Local:       opts.Local,
		Force:       opts.Force,
	})
	if err != nil {
		return nil, err
	}

	promoDir, err := os.MkdirTemp("", "prebuilt-promote-*")
	if err != nil {
		return nil, fmt.Errorf("create promote staging dir: %w", err)
	}
	defer os.RemoveAll(promoDir)

	m := &manifest.Manifest{
		SchemaVersion: manifest.SchemaVersion,
		Release:       opts.Release,
		Commit:        opts.Commit,
		CreatedAt:     time.Now().UTC(),
		Artifacts:     make(map[string]manifest.Artifact, len(plan.Items)),
	}

	var assets []store.Asset
	for _, item := range plan.Items {
		assetName, err := manifest.AssetName(item.ID)
		if err != nil {
			return nil, err
		}

		switch item.Action {
		case ActionBuild:
			art, asset, err := loadBuiltArtifact(opts.BuiltDir, opts.Release, pub, item, assetName)
			if err != nil {
				return nil, err
			}
			m.Artifacts[item.ID] = art
			assets = append(assets, asset)

		case ActionPromote:
			art, asset, err := promoteArtifact(ctx, pub, opts.Release, policy, promoDir, item.ID, *item.Previous, assetName)
			if err != nil {
				return nil, err
			}
			m.Artifacts[item.ID] = art
			if asset != nil {
				assets = append(assets, *asset)
			}

		default:
			return nil, fmt.Errorf("unknown plan action %q for %s", item.Action, item.ID)
		}
	}

	notes := store.RenderReleaseNotes(m)
	if err := pub.PublishRelease(ctx, opts.Release, m, assets, notes); err != nil {
		return nil, err
	}
	return m, nil
}

func loadBuiltArtifact(builtDir, release string, reader store.Reader, item PlanItem, assetName string) (manifest.Artifact, store.Asset, error) {
	if builtDir == "" {
		return manifest.Artifact{}, store.Asset{}, fmt.Errorf("artifact %q requires build output, but built-dir is empty", item.ID)
	}
	metaPath := filepath.Join(builtDir, MetaFilename(assetName))
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return manifest.Artifact{}, store.Asset{}, fmt.Errorf("read built metadata for %s (%s): %w", item.ID, metaPath, err)
	}
	var meta BuildMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return manifest.Artifact{}, store.Asset{}, fmt.Errorf("decode %s: %w", metaPath, err)
	}
	if meta.ID != item.ID {
		return manifest.Artifact{}, store.Asset{}, fmt.Errorf("%s: meta id %q != expected %q", metaPath, meta.ID, item.ID)
	}
	if meta.BuildKey != item.BuildKey {
		return manifest.Artifact{}, store.Asset{}, fmt.Errorf("artifact %q: built build_key %s does not match planned %s",
			item.ID, meta.BuildKey, item.BuildKey)
	}
	if meta.AssetName != assetName {
		return manifest.Artifact{}, store.Asset{}, fmt.Errorf("artifact %q: asset_name %q != %q", item.ID, meta.AssetName, assetName)
	}

	blobPath := filepath.Join(builtDir, assetName)
	gotSHA, gotSize, err := hashAndSizeFile(blobPath)
	if err != nil {
		return manifest.Artifact{}, store.Asset{}, fmt.Errorf("verify built archive %s: %w", blobPath, err)
	}
	if gotSHA != meta.SHA256 {
		return manifest.Artifact{}, store.Asset{}, fmt.Errorf("artifact %q: archive sha256 %s != metadata %s",
			item.ID, gotSHA, meta.SHA256)
	}
	if gotSize != meta.Size {
		return manifest.Artifact{}, store.Asset{}, fmt.Errorf("artifact %q: archive size %d != metadata %d",
			item.ID, gotSize, meta.Size)
	}

	art := manifest.Artifact{
		ID:             meta.ID,
		Builder:        meta.Builder,
		BuildKey:       meta.BuildKey,
		BuiltInRelease: release,
		AssetName:      assetName,
		URL:            reader.AssetURL(release, assetName),
		SHA256:         meta.SHA256,
		Size:           meta.Size,
		Files:          meta.Files,
		Source:         meta.Source,
		Toolchain:      meta.Toolchain,
	}
	asset := store.Asset{
		Name:        assetName,
		Path:        blobPath,
		ContentType: "application/gzip",
	}
	return art, asset, nil
}

func promoteArtifact(ctx context.Context, reader store.Reader, release string, policy PromotePolicy, promoDir, id string, prev manifest.Artifact, assetName string) (manifest.Artifact, *store.Asset, error) {
	if prev.AssetName != assetName {
		return manifest.Artifact{}, nil, fmt.Errorf("promoted artifact %q: prior asset_name %q != canonical %q",
			id, prev.AssetName, assetName)
	}
	promoted := prev

	if policy == PromoteReference {
		return promoted, nil, nil
	}

	dstPath := filepath.Join(promoDir, assetName)
	gotSHA, gotSize, err := downloadAndHash(ctx, reader, prev.URL, dstPath)
	if err != nil {
		return manifest.Artifact{}, nil, fmt.Errorf("download prior artifact %s for promotion: %w", id, err)
	}
	if gotSHA != prev.SHA256 {
		return manifest.Artifact{}, nil, fmt.Errorf("promoted artifact %q sha256 mismatch: got %s, want %s",
			id, gotSHA, prev.SHA256)
	}
	if gotSize != prev.Size {
		return manifest.Artifact{}, nil, fmt.Errorf("promoted artifact %q size mismatch: got %d, want %d",
			id, gotSize, prev.Size)
	}

	promoted.URL = reader.AssetURL(release, assetName)
	asset := &store.Asset{
		Name:        assetName,
		Path:        dstPath,
		ContentType: "application/gzip",
	}
	return promoted, asset, nil
}

func (e *Engine) makeRunner(digest string, local bool) (runner.Runner, error) {
	if local {
		return runner.NewLocal(digest), nil
	}
	return runner.NewContainer(e.ContainerRuntime, digest)
}

func filterSpecs(specs []*spec.Artifact, ids []string) ([]*spec.Artifact, error) {
	byID := make(map[string]*spec.Artifact, len(specs))
	for _, s := range specs {
		byID[s.ID] = s
	}
	var out []*spec.Artifact
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		s, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("unknown artifact id %q", id)
		}
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b *spec.Artifact) int {
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

func hashAndSizeFile(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func downloadAndHash(ctx context.Context, reader store.Reader, rawURL, dstPath string) (digest string, size int64, err error) {
	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return "", 0, err
	}
	defer func() {
		if cerr := f.Close(); err == nil && cerr != nil {
			err = cerr
		}
		if err != nil {
			_ = os.Remove(dstPath)
		}
	}()

	h := sha256.New()
	if err = reader.Download(ctx, rawURL, io.MultiWriter(f, h)); err != nil {
		return "", 0, err
	}
	info, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), info.Size(), nil
}

// removeAllWritable removes dir, making any read-only subdirectories writable
// first if the initial removal fails (e.g. Go module caches or 0555 dirs).
func removeAllWritable(dir string) {
	if os.RemoveAll(dir) == nil {
		return
	}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	_ = os.RemoveAll(dir)
}
