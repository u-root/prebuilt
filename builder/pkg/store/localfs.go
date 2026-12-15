package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/u-root/prebuilt/manifest"
)

// LocalFS is a filesystem-backed Publisher matching fetch.LocalDir's layout:
//
//	<Root>/<release>/manifest.json
//	<Root>/<release>/SHA256SUMS
//	<Root>/<release>/RELEASE_NOTES.md
//	<Root>/<release>/<asset>.tar.gz
//	<Root>/latest   (regular file containing the latest release tag)
type LocalFS struct {
	Root string
}

// NewLocalFS returns a LocalFS publisher rooted at dir.
func NewLocalFS(dir string) *LocalFS {
	return &LocalFS{Root: filepath.Clean(dir)}
}

// AssetURL implements Reader. It returns a store-relative slash path so
// manifests remain portable across working directories and store relocations.
func (l *LocalFS) AssetURL(release, assetName string) string {
	return path.Join(release, assetName)
}

// GetManifest implements Reader.
func (l *LocalFS) GetManifest(_ context.Context, release string) (*manifest.Manifest, error) {
	resolved := release
	if release == "latest" {
		data, err := os.ReadFile(filepath.Join(l.Root, "latest"))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, ErrNotFound
			}
			return nil, fmt.Errorf("read latest release pointer: %w", err)
		}
		resolved = strings.TrimSpace(string(data))
		if err := manifest.ValidateRelease(resolved); err != nil {
			return nil, fmt.Errorf("invalid latest release pointer: %w", err)
		}
	} else if err := manifest.ValidateRelease(release); err != nil {
		return nil, err
	}

	p := filepath.Join(l.Root, resolved, manifest.Filename)
	f, err := os.Open(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("open manifest %s: %w", p, err)
	}
	defer f.Close()
	m, err := manifest.Read(f)
	if err != nil {
		return nil, err
	}
	if release != "latest" && m.Release != release {
		return nil, fmt.Errorf("manifest release %q does not match requested %q", m.Release, release)
	}
	return m, nil
}

// Download implements Reader. It opens a store-relative path strictly inside
// l.Root via os.OpenRoot so symlinks pointing outside l.Root cannot be
// followed.
func (l *LocalFS) Download(_ context.Context, rawURL string, dst io.Writer) error {
	rel := filepath.Clean(filepath.FromSlash(rawURL))
	if !filepath.IsLocal(rel) || rel == "." {
		return fmt.Errorf("localfs download path %q escapes root %q", rawURL, l.Root)
	}

	root, err := os.OpenRoot(l.Root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrNotFound
		}
		return err
	}
	defer root.Close()

	f, err := root.Open(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrNotFound
		}
		return err
	}
	defer f.Close()
	_, err = io.Copy(dst, f)
	return err
}

// PublishRelease implements Publisher. It stages all files into a temporary
// directory under l.Root and atomically renames the release into place before
// updating the "latest" pointer.
func (l *LocalFS) PublishRelease(_ context.Context, release string, m *manifest.Manifest, assets []Asset, notes string) (err error) {
	manifestBytes, sumsBytes, err := preparePublish(release, m, assets)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(l.Root, 0o755); err != nil {
		return fmt.Errorf("create localfs root: %w", err)
	}

	finalDir := filepath.Join(l.Root, release)
	if _, statErr := os.Stat(finalDir); statErr == nil {
		return fmt.Errorf("release %q already exists in %s", release, l.Root)
	}

	stageDir, err := os.MkdirTemp(l.Root, ".stage-"+release+"-*")
	if err != nil {
		return fmt.Errorf("create stage dir: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(stageDir)
		}
	}()

	for _, asset := range assets {
		if err := copyFile(asset.Path, filepath.Join(stageDir, asset.Name)); err != nil {
			return fmt.Errorf("stage asset %s: %w", asset.Name, err)
		}
	}
	if err := os.WriteFile(filepath.Join(stageDir, manifest.Filename), manifestBytes, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(stageDir, manifest.ChecksumsFilename), sumsBytes, 0o644); err != nil {
		return err
	}
	if notes != "" {
		if err := os.WriteFile(filepath.Join(stageDir, releaseNotesFilename), []byte(notes), 0o644); err != nil {
			return err
		}
	}
	if err := os.Chmod(stageDir, 0o755); err != nil {
		return fmt.Errorf("chmod localfs release %s: %w", release, err)
	}
	if err := os.Rename(stageDir, finalDir); err != nil {
		return fmt.Errorf("publish localfs release %s: %w", release, err)
	}
	return writeFileAtomic(filepath.Join(l.Root, "latest"), []byte(release+"\n"), 0o644)
}

func copyFile(src, dst string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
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

func writeFileAtomic(dst string, data []byte, mode os.FileMode) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, dst)
}
