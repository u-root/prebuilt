// Package spec loads, validates, and hashes checked-in artifact specifications
// (artifact.yaml) into deterministic offline BuildKeys.
package spec

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/u-root/prebuilt/manifest"
	"gopkg.in/yaml.v3"
)

// Filename is the required specification file in each artifact directory.
const Filename = "artifact.yaml"

// BuildKeySchemaVersion is folded into every BuildKey hash so schema changes
// invalidate cached builds cleanly.
const BuildKeySchemaVersion = 1

// Artifact is the declarative specification loaded from artifact.yaml.
type Artifact struct {
	ID        string         `yaml:"id"`
	Builder   string         `yaml:"builder"`
	Toolchain string         `yaml:"toolchain,omitempty"`
	Source    Source         `yaml:"source,omitempty"`
	Params    map[string]any `yaml:"params,omitempty"`

	// Dir is the absolute directory containing artifact.yaml and sibling
	// config/patch/script files.
	Dir string `yaml:"-"`
}

// Source describes pinned upstream source inputs for an artifact.
type Source struct {
	Git    string `yaml:"git,omitempty"`
	URL    string `yaml:"url,omitempty"`
	Ref    string `yaml:"ref,omitempty"`
	Commit string `yaml:"commit,omitempty"`
	SHA256 string `yaml:"sha256,omitempty"`
	// Track is optional advisory metadata for automated bump tooling and
	// is excluded from BuildKey so tracking changes do not rebuild.
	Track string `yaml:"track,omitempty"`
}

// ManifestSource converts s into the provenance metadata written into
// manifest.json.
func (s Source) ManifestSource() manifest.SourceInfo {
	return manifest.SourceInfo{
		Git:    s.Git,
		URL:    s.URL,
		Ref:    s.Ref,
		Commit: s.Commit,
		SHA256: s.SHA256,
	}
}

// Validate checks structural invariants on a.
func (a *Artifact) Validate() error {
	if err := manifest.ValidateID(a.ID); err != nil {
		return err
	}
	if a.Builder == "" {
		return fmt.Errorf("artifact %q: builder must not be empty", a.ID)
	}
	if a.Toolchain != "" {
		if err := ValidatePinnedImage(a.Toolchain); err != nil {
			return fmt.Errorf("artifact %q: %w", a.ID, err)
		}
	}
	if err := a.Source.Validate(); err != nil {
		return fmt.Errorf("artifact %q: %w", a.ID, err)
	}
	return nil
}

// Validate verifies that s specifies either a pinned git commit, a pinned HTTP
// tarball digest, or no upstream source at all.
func (s Source) Validate() error {
	switch {
	case s.Git != "" && s.URL != "":
		return fmt.Errorf("source must specify only one of git or url")
	case s.Git != "":
		if err := validateCLIArg("source.git", s.Git); err != nil {
			return err
		}
		if strings.HasPrefix(strings.ToLower(s.Git), "ext::") {
			return fmt.Errorf("source.git must not use ext:: helper")
		}
		if s.Ref != "" {
			if err := validateCLIArg("source.ref", s.Ref); err != nil {
				return err
			}
		}
		if err := validateGitCommit(s.Commit); err != nil {
			return fmt.Errorf("git source requires pinned commit: %w", err)
		}
		if s.SHA256 != "" {
			return fmt.Errorf("git source must not set sha256")
		}
	case s.URL != "":
		u, err := url.Parse(s.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("source.url %q must be a valid http or https URL", s.URL)
		}
		if err := manifest.ValidateSHA256(s.SHA256); err != nil {
			return fmt.Errorf("url source requires pinned sha256: %w", err)
		}
		if s.Commit != "" {
			return fmt.Errorf("url source must not set commit")
		}
	default:
		if s.Commit != "" || s.SHA256 != "" || s.Ref != "" {
			return fmt.Errorf("source has ref/commit/sha256 without git or url")
		}
	}
	return nil
}

// ValidatePinnedImage verifies that ref is a safe OCI image reference pinned
// with a lowercase @sha256:<64hex> digest.
func ValidatePinnedImage(ref string) error {
	if err := validateCLIArg("toolchain", ref); err != nil {
		return err
	}
	idx := strings.LastIndex(ref, "@sha256:")
	if idx <= 0 {
		return fmt.Errorf("toolchain %q must be pinned with @sha256:<digest>", ref)
	}
	digest := ref[idx+len("@sha256:"):]
	if err := manifest.ValidateSHA256(digest); err != nil {
		return fmt.Errorf("toolchain %q has invalid digest: %w", ref, err)
	}
	return nil
}

func validateCLIArg(field, s string) error {
	if s == "" {
		return fmt.Errorf("%s must not be empty", field)
	}
	if strings.HasPrefix(s, "-") {
		return fmt.Errorf("%s %q must not start with '-'", field, s)
	}
	for i := range len(s) {
		if s[i] <= 0x20 || s[i] == 0x7f {
			return fmt.Errorf("%s %q contains invalid whitespace or control character", field, s)
		}
	}
	return nil
}

func validateGitCommit(commit string) error {
	if len(commit) != 40 && len(commit) != 64 {
		return fmt.Errorf("commit %q must be 40 or 64 lowercase hex characters", commit)
	}
	if commit != strings.ToLower(commit) {
		return fmt.Errorf("commit %q must be lowercase hex", commit)
	}
	if _, err := hex.DecodeString(commit); err != nil {
		return fmt.Errorf("invalid commit %q: %w", commit, err)
	}
	return nil
}

// LoadFile parses and validates a single artifact.yaml file.
func LoadFile(path string) (*Artifact, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	var a Artifact
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if err := dec.Decode(&a); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	absDir, err := filepath.Abs(filepath.Dir(filepath.Clean(path)))
	if err != nil {
		return nil, fmt.Errorf("resolve dir for %s: %w", path, err)
	}
	a.Dir = absDir
	if err := a.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &a, nil
}

// LoadDir recursively discovers and validates all artifact.yaml files under
// artifactsDir, enforcing that each artifact's ID matches its relative path.
func LoadDir(artifactsDir string) ([]*Artifact, error) {
	cleanRoot := filepath.Clean(artifactsDir)
	var specs []*Artifact

	err := filepath.WalkDir(cleanRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || d.Name() != Filename {
			return nil
		}
		a, err := LoadFile(p)
		if err != nil {
			return err
		}
		relDir, err := filepath.Rel(cleanRoot, filepath.Dir(p))
		if err != nil {
			return err
		}
		wantID := filepath.ToSlash(relDir)
		if a.ID != wantID {
			return fmt.Errorf("%s: id %q does not match directory path %q", p, a.ID, wantID)
		}
		specs = append(specs, a)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(specs, func(a, b *Artifact) int {
		return strings.Compare(a.ID, b.ID)
	})
	return specs, nil
}

type buildKeyPayload struct {
	Schema         int            `json:"schema"`
	ID             string         `json:"id"`
	Builder        string         `json:"builder"`
	BuilderVersion string         `json:"builder_version"`
	RunnerDigest   string         `json:"runner_digest"`
	Source         buildKeySource `json:"source"`
	Params         map[string]any `json:"params,omitempty"`
	SpecFiles      []fileDigest   `json:"spec_files,omitempty"`
}

type buildKeySource struct {
	Git    string `json:"git,omitempty"`
	URL    string `json:"url,omitempty"`
	Commit string `json:"commit,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

type fileDigest struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Exec   bool   `json:"exec,omitempty"`
}

// BuildKey computes the deterministic offline SHA-256 build key for a. It
// hashes all build-affecting fields of artifact.yaml, builderVersion,
// runnerDigest, and every sibling file inside a.Dir (excluding artifact.yaml
// itself so comments, whitespace, or track metadata changes do not trigger
// rebuilds).
func BuildKey(a *Artifact, builderVersion, runnerDigest string) (string, error) {
	if err := a.Validate(); err != nil {
		return "", err
	}
	if builderVersion == "" {
		return "", fmt.Errorf("builderVersion must not be empty")
	}
	if runnerDigest == "" {
		return "", fmt.Errorf("runnerDigest must not be empty")
	}

	specFiles, err := hashSpecDir(a.Dir)
	if err != nil {
		return "", fmt.Errorf("hash spec dir %s: %w", a.Dir, err)
	}

	payload := buildKeyPayload{
		Schema:         BuildKeySchemaVersion,
		ID:             a.ID,
		Builder:        a.Builder,
		BuilderVersion: builderVersion,
		RunnerDigest:   runnerDigest,
		Source: buildKeySource{
			Git:    a.Source.Git,
			URL:    a.Source.URL,
			Commit: a.Source.Commit,
			SHA256: a.Source.SHA256,
		},
		Params:    a.Params,
		SpecFiles: specFiles,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal build key payload: %w", err)
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func hashSpecDir(dir string) ([]fileDigest, error) {
	if dir == "" {
		return nil, nil
	}
	var digests []fileDigest
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink %s is not allowed inside artifact spec directory", p)
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		slashRel := filepath.ToSlash(rel)
		if slashRel == Filename {
			return nil
		}
		if d.Name() == Filename {
			return fmt.Errorf("nested %s (%s) is not allowed inside artifact spec directory", Filename, p)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("non-regular file %s is not allowed inside artifact spec directory", p)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		sum, err := hashFile(p)
		if err != nil {
			return err
		}
		digests = append(digests, fileDigest{
			Path:   slashRel,
			SHA256: sum,
			Exec:   info.Mode()&0o111 != 0,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(digests, func(a, b fileDigest) int {
		return strings.Compare(a.Path, b.Path)
	})
	return digests, nil
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
