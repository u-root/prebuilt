// Package manifest defines the wire format for prebuilt release manifests
// (manifest.json) and SHA256SUMS files shared by publishers and fetch clients.
package manifest

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"time"
)

// SchemaVersion is the current manifest.json wire schema version.
const SchemaVersion = 1

// Filename is the canonical manifest asset filename in every release.
const Filename = "manifest.json"

// ChecksumsFilename is the canonical SHA-256 checksums filename in every
// release.
const ChecksumsFilename = "SHA256SUMS"

// Manifest describes all artifacts included in a single umbrella release.
type Manifest struct {
	SchemaVersion int                 `json:"schema_version"`
	Release       string              `json:"release"`
	Commit        string              `json:"commit,omitempty"`
	CreatedAt     time.Time           `json:"created_at"`
	Artifacts     map[string]Artifact `json:"artifacts"`
}

// Artifact describes one packaged (.tar.gz) artifact entry in a release.
type Artifact struct {
	ID             string     `json:"id"`
	Builder        string     `json:"builder"`
	BuildKey       string     `json:"build_key"`
	BuiltInRelease string     `json:"built_in_release"`
	AssetName      string     `json:"asset_name"`
	URL            string     `json:"url"`
	SHA256         string     `json:"sha256"`
	Size           int64      `json:"size"`
	Files          []string   `json:"files"`
	Source         SourceInfo `json:"source,omitzero"`
	Toolchain      string     `json:"toolchain,omitempty"`
}

// SourceInfo records upstream provenance for a built artifact.
type SourceInfo struct {
	Git    string `json:"git,omitempty"`
	URL    string `json:"url,omitempty"`
	Ref    string `json:"ref,omitempty"`
	Commit string `json:"commit,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

// ValidateID checks that an artifact ID (e.g. "kernel/linux_arm64") is a clean,
// relative slash-separated identifier whose segments contain only ASCII
// alphanumerics, '.', '_', or '-', do not start or end with '_', and contain
// no double underscores ("__"). Together these rules guarantee AssetName is a
// collision-free mapping.
func ValidateID(id string) error {
	if id == "" {
		return fmt.Errorf("artifact id is empty")
	}
	if strings.HasPrefix(id, "/") || strings.HasSuffix(id, "/") {
		return fmt.Errorf("artifact id %q must not start or end with '/'", id)
	}
	for seg := range strings.SplitSeq(id, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("artifact id %q has invalid segment %q", id, seg)
		}
		if strings.HasPrefix(seg, "_") || strings.HasSuffix(seg, "_") {
			return fmt.Errorf("artifact id %q segment %q must not start or end with '_'", id, seg)
		}
		if strings.Contains(seg, "__") {
			return fmt.Errorf("artifact id %q segment %q must not contain \"__\"", id, seg)
		}
		for i := range len(seg) {
			c := seg[i]
			ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
				(c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
			if !ok {
				return fmt.Errorf("artifact id %q contains invalid character %q", id, c)
			}
		}
	}
	return nil
}

// AssetName returns the deterministic flat release filename for an artifact ID
// (e.g. "kernel/linux_arm64" -> "kernel__linux_arm64.tar.gz").
func AssetName(id string) (string, error) {
	if err := ValidateID(id); err != nil {
		return "", err
	}
	return strings.ReplaceAll(id, "/", "__") + ".tar.gz", nil
}

// ValidateRelease checks that release is a concrete, single clean path segment
// without separators, traversal segments, whitespace, or control characters
// (rejecting the lookup alias "latest").
func ValidateRelease(release string) error {
	if release == "latest" {
		return fmt.Errorf("invalid release %q: reserved alias", release)
	}
	return validateSingleSegment("release", release)
}

// ValidateAssetName checks that name is a single clean filename without path
// separators, traversal segments, whitespace, or control characters.
func ValidateAssetName(name string) error {
	return validateSingleSegment("asset_name", name)
}

func validateSingleSegment(kind, s string) error {
	if s == "" || s == "." || s == ".." {
		return fmt.Errorf("invalid %s %q", kind, s)
	}
	for i := range len(s) {
		c := s[i]
		if c == '/' || c == '\\' || c <= 0x20 || c == 0x7f {
			return fmt.Errorf("invalid %s %q", kind, s)
		}
	}
	return nil
}

// ValidateSHA256 checks that s is a 64-character lowercase hexadecimal SHA-256
// digest.
func ValidateSHA256(s string) error {
	if len(s) != 64 {
		return fmt.Errorf("sha256 %q must be 64 hex characters", s)
	}
	if s != strings.ToLower(s) {
		return fmt.Errorf("sha256 %q must be lowercase hex", s)
	}
	if _, err := hex.DecodeString(s); err != nil {
		return fmt.Errorf("invalid sha256 %q: %w", s, err)
	}
	return nil
}

// Validate verifies structural invariants on m and every artifact entry.
func (m *Manifest) Validate() error {
	if m.SchemaVersion != SchemaVersion {
		return fmt.Errorf("unsupported manifest schema_version %d (want %d)", m.SchemaVersion, SchemaVersion)
	}
	if err := ValidateRelease(m.Release); err != nil {
		return fmt.Errorf("manifest %w", err)
	}
	seenAssets := make(map[string]string, len(m.Artifacts))
	for id, art := range m.Artifacts {
		if err := ValidateID(id); err != nil {
			return err
		}
		if art.ID != "" && art.ID != id {
			return fmt.Errorf("artifact key %q disagrees with artifact.id %q", id, art.ID)
		}
		if err := art.Validate(); err != nil {
			return fmt.Errorf("artifact %q: %w", id, err)
		}
		if prev, ok := seenAssets[art.AssetName]; ok {
			return fmt.Errorf("duplicate asset_name %q for %q and %q", art.AssetName, prev, id)
		}
		seenAssets[art.AssetName] = id
	}
	return nil
}

// Validate verifies structural invariants on a single Artifact entry.
func (a *Artifact) Validate() error {
	if err := ValidateAssetName(a.AssetName); err != nil {
		return err
	}
	if a.BuiltInRelease != "" {
		if err := ValidateRelease(a.BuiltInRelease); err != nil {
			return fmt.Errorf("built_in_release: %w", err)
		}
	}
	if a.BuildKey == "" {
		return fmt.Errorf("build_key is empty")
	}
	if a.URL == "" {
		return fmt.Errorf("url is empty")
	}
	if err := ValidateSHA256(a.SHA256); err != nil {
		return err
	}
	if a.Size < 0 {
		return fmt.Errorf("size %d must be non-negative", a.Size)
	}
	for _, f := range a.Files {
		if !fs.ValidPath(f) || f == "." || strings.ContainsAny(f, "\\\x00") {
			return fmt.Errorf("invalid file path %q", f)
		}
	}
	return nil
}

// Read decodes and validates a Manifest from r.
func Read(r io.Reader) (*Manifest, error) {
	var m Manifest
	if err := json.NewDecoder(r).Decode(&m); err != nil {
		return nil, fmt.Errorf("decode manifest: %w", err)
	}
	for id, art := range m.Artifacts {
		if art.ID == "" {
			art.ID = id
			m.Artifacts[id] = art
		}
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// Write validates and encodes m as canonical indented JSON.
func Write(w io.Writer, m *Manifest) error {
	if err := m.Validate(); err != nil {
		return err
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(m)
}

// WriteSHA256SUMS writes a standard sha256sum-compatible checksum file sorted
// by asset name.
func WriteSHA256SUMS(w io.Writer, m *Manifest) error {
	if err := m.Validate(); err != nil {
		return err
	}
	assets := slices.SortedFunc(maps.Values(m.Artifacts), func(a, b Artifact) int {
		return strings.Compare(a.AssetName, b.AssetName)
	})
	for _, art := range assets {
		if _, err := fmt.Fprintf(w, "%s  %s\n", art.SHA256, art.AssetName); err != nil {
			return err
		}
	}
	return nil
}
