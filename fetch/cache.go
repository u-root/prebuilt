package fetch

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

type cache struct {
	root string
}

func newCache(dir string) (*cache, error) {
	if dir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return nil, fmt.Errorf("resolve user cache dir: %w", err)
		}
		dir = filepath.Join(base, "prebuilt")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve cache dir: %w", err)
	}
	for _, sub := range []string{"blobs/sha256", "extracted/sha256", "locks"} {
		if err := os.MkdirAll(filepath.Join(absDir, sub), 0o755); err != nil {
			return nil, fmt.Errorf("create cache dir: %w", err)
		}
	}
	return &cache{root: absDir}, nil
}

func (c *cache) blobPath(digest string) string {
	return filepath.Join(c.root, "blobs", "sha256", digest+".tar.gz")
}

func (c *cache) extractPath(digest string) string {
	return filepath.Join(c.root, "extracted", "sha256", digest)
}

func (c *cache) withLock(digest string, fn func() error) error {
	lockPath := filepath.Join(c.root, "locks", digest+".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return fmt.Errorf("open cache lock: %w", err)
	}
	defer f.Close()
	if err := lockFile(f); err != nil {
		return fmt.Errorf("acquire cache lock: %w", err)
	}
	defer unlockFile(f)
	return fn()
}

// storeBlob streams r into the CAS blob path atomically while verifying its
// SHA-256 digest and optional expected size.
func (c *cache) storeBlob(digest string, wantSize int64, r io.Reader) (err error) {
	blobDir := filepath.Join(c.root, "blobs", "sha256")
	tmp, err := os.CreateTemp(blobDir, digest+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp blob: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	src := r
	if wantSize > 0 {
		// Bound reads to wantSize+1 so oversized responses abort early
		// instead of exhausting disk space.
		src = io.LimitReader(r, wantSize+1)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), src)
	if err != nil {
		return fmt.Errorf("write blob: %w", err)
	}
	if wantSize > 0 && n != wantSize {
		return fmt.Errorf("blob size mismatch: got %d bytes, want %d", n, wantSize)
	}
	gotDigest := hex.EncodeToString(h.Sum(nil))
	if gotDigest != digest {
		return fmt.Errorf("blob sha256 mismatch: got %s, want %s", gotDigest, digest)
	}
	if err := tmp.Chmod(0o644); err != nil {
		return fmt.Errorf("chmod temp blob: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync temp blob: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp blob: %w", err)
	}
	if err := os.Rename(tmpPath, c.blobPath(digest)); err != nil {
		return fmt.Errorf("commit blob: %w", err)
	}
	return nil
}

// ensureExtracted unpacks the verified CAS blob into extracted/sha256/<digest>
// atomically if it does not already exist.
func (c *cache) ensureExtracted(digest string) (err error) {
	dest := c.extractPath(digest)
	if info, statErr := os.Stat(dest); statErr == nil && info.IsDir() {
		return nil
	}

	parent := filepath.Dir(dest)
	tmpDir, err := os.MkdirTemp(parent, digest+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp extract dir: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	if err := extractTarGz(c.blobPath(digest), tmpDir); err != nil {
		return err
	}
	if err := os.Chmod(tmpDir, 0o755); err != nil {
		return fmt.Errorf("chmod extract dir: %w", err)
	}
	if err := os.Rename(tmpDir, dest); err != nil {
		// Another process may have raced when flock is a no-op.
		if info, statErr := os.Stat(dest); statErr == nil && info.IsDir() {
			_ = os.RemoveAll(tmpDir)
			return nil
		}
		return fmt.Errorf("commit extract dir: %w", err)
	}
	return nil
}

// extractTarGz safely unpacks regular files and directories from a .tar.gz
// archive into destDir, rejecting path traversal, symlinks, hardlinks, and
// device/FIFO entries.
func extractTarGz(archivePath, destDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("open gzip stream: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read tar header: %w", err)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}

		rel, err := cleanRelPath(hdr.Name)
		if err != nil {
			return fmt.Errorf("archive entry %q: %w", hdr.Name, err)
		}
		if rel == "." {
			continue
		}
		target := filepath.Join(destDir, filepath.FromSlash(rel))

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return fmt.Errorf("create dir %q: %w", rel, err)
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return fmt.Errorf("create parent dir for %q: %w", rel, err)
			}
			mode := os.FileMode(0o644)
			if hdr.Mode&0o111 != 0 {
				mode = 0o755
			}
			if err := writeTarFile(target, mode, tr); err != nil {
				return fmt.Errorf("extract %q: %w", rel, err)
			}
		default:
			return fmt.Errorf("archive entry %q has unsupported tar type %q", hdr.Name, hdr.Typeflag)
		}
	}
}

func writeTarFile(target string, mode os.FileMode, r io.Reader) (err error) {
	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := out.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
	}()
	_, err = io.Copy(out, r)
	return err
}

func cleanRelPath(name string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("empty path")
	}
	if strings.Contains(name, "\\") || strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("contains invalid characters")
	}
	if strings.HasPrefix(name, "/") {
		return "", fmt.Errorf("must be relative")
	}
	cleaned := path.Clean(name)
	if !filepath.IsLocal(filepath.FromSlash(cleaned)) {
		return "", fmt.Errorf("escapes root")
	}
	return cleaned, nil
}
