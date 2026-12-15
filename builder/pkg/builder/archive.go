package builder

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// ArchiveResult summarizes a packaged .tar.gz artifact.
type ArchiveResult struct {
	SHA256 string
	Size   int64
	Files  []string
}

// PackTarGz creates a deterministic .tar.gz archive at dstPath containing all
// regular files under srcDir. Entries are sorted lexicographically with zeroed
// timestamps and ownership so identical build outputs hash identically.
func PackTarGz(srcDir, dstPath string) (res *ArchiveResult, err error) {
	cleanSrc := filepath.Clean(srcDir)
	var files []string
	err = filepath.WalkDir(cleanSrc, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink %s is not allowed in artifact output", p)
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("non-regular file %s is not allowed in artifact output", p)
		}
		rel, err := filepath.Rel(cleanSrc, p)
		if err != nil {
			return err
		}
		slashRel := filepath.ToSlash(rel)
		if !fs.ValidPath(slashRel) || slashRel == "." || strings.ContainsAny(slashRel, "\\\x00") {
			return fmt.Errorf("invalid output path %q", slashRel)
		}
		files = append(files, slashRel)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scan output dir %s: %w", srcDir, err)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("output dir %s produced no files", srcDir)
	}
	slices.Sort(files)

	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return nil, fmt.Errorf("create archive dir: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".pack-*.tmp")
	if err != nil {
		return nil, fmt.Errorf("create temp archive: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	gz, err := gzip.NewWriterLevel(io.MultiWriter(tmp, hasher), gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	gz.ModTime = time.Time{}
	gz.OS = 255 // unknown OS for reproducible headers

	tw := tar.NewWriter(gz)
	for _, rel := range files {
		full := filepath.Join(cleanSrc, filepath.FromSlash(rel))
		if err := addTarFile(tw, full, rel); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("close tar writer: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("close gzip writer: %w", err)
	}
	info, err := tmp.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat temp archive: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		return nil, fmt.Errorf("chmod temp archive: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("close temp archive: %w", err)
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return nil, fmt.Errorf("rename archive to %s: %w", dstPath, err)
	}

	return &ArchiveResult{
		SHA256: hex.EncodeToString(hasher.Sum(nil)),
		Size:   info.Size(),
		Files:  files,
	}, nil
}

func addTarFile(tw *tar.Writer, fullPath, archiveName string) error {
	f, err := os.Open(fullPath)
	if err != nil {
		return err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return err
	}
	mode := int64(0o644)
	if info.Mode()&0o111 != 0 {
		mode = 0o755
	}
	hdr := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     archiveName,
		Size:     info.Size(),
		Mode:     mode,
		ModTime:  time.Unix(0, 0).UTC(),
		Format:   tar.FormatPAX,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("write tar header %s: %w", archiveName, err)
	}
	if _, err := io.Copy(tw, f); err != nil {
		return fmt.Errorf("write tar body %s: %w", archiveName, err)
	}
	return nil
}
