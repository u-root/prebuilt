// Package source fetches and cryptographically verifies pinned upstream
// sources (git commits or HTTP tarballs) into a build workspace.
package source

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/u-root/prebuilt/builder/pkg/spec"
)

// Fetch downloads and verifies src into destDir. If src has no upstream repo
// or URL, destDir is ensured to exist as an empty directory.
func Fetch(ctx context.Context, src spec.Source, destDir string) error {
	if err := src.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return fmt.Errorf("create source dir: %w", err)
	}
	switch {
	case src.Git != "":
		return fetchGit(ctx, src, destDir)
	case src.URL != "":
		return fetchURL(ctx, src, destDir)
	default:
		return nil
	}
}

func fetchGit(ctx context.Context, src spec.Source, destDir string) error {
	initArgs := []string{"init", "-q"}
	if len(src.Commit) == 64 {
		initArgs = append(initArgs, "--object-format=sha256")
	}
	if err := runGit(ctx, destDir, initArgs...); err != nil {
		return err
	}
	if err := runGit(ctx, destDir, "remote", "add", "--", "origin", src.Git); err != nil {
		return err
	}
	if err := fetchCommit(ctx, destDir, src); err != nil {
		return err
	}
	if err := runGit(ctx, destDir, "checkout", "-q", "--detach", src.Commit); err != nil {
		return err
	}

	out, err := gitOutput(ctx, destDir, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if got := strings.TrimSpace(out); got != src.Commit {
		return fmt.Errorf("checked out commit %s does not match pinned %s", got, src.Commit)
	}
	return nil
}

// fetchCommit prefers a shallow fetch by exact SHA, falling back to a shallow
// fetch of src.Ref, and finally an unshallowed/full fetch of origin.
func fetchCommit(ctx context.Context, destDir string, src spec.Source) error {
	if err := runGit(ctx, destDir, "fetch", "--depth=1", "--", "origin", src.Commit); err == nil {
		return nil
	}
	if src.Ref != "" {
		if err := runGit(ctx, destDir, "fetch", "--depth=1", "--", "origin", src.Ref); err == nil {
			if err := runGit(ctx, destDir, "cat-file", "-e", src.Commit+"^{commit}"); err == nil {
				return nil
			}
		}
	}
	args := []string{"fetch"}
	if _, err := os.Stat(filepath.Join(destDir, ".git", "shallow")); err == nil {
		args = append(args, "--unshallow")
	}
	args = append(args, "origin")
	if err := runGit(ctx, destDir, args...); err != nil {
		return fmt.Errorf("git fetch %s (%s): %w", src.Git, src.Commit, err)
	}
	return nil
}

func runGit(ctx context.Context, dir string, args ...string) error {
	_, err := gitOutput(ctx, dir, args...)
	return err
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	fullArgs := append([]string{"-c", "protocol.ext.allow=never"}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func fetchURL(ctx context.Context, src spec.Source, destDir string) error {
	parsedURL, err := url.Parse(src.URL)
	if err != nil {
		return fmt.Errorf("parse source url %q: %w", src.URL, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.URL, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", src.URL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: HTTP %d", src.URL, resp.StatusCode)
	}

	tmp, err := os.CreateTemp("", "prebuilt-src-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}()

	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), resp.Body); err != nil {
		return fmt.Errorf("read %s: %w", src.URL, err)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != src.SHA256 {
		return fmt.Errorf("source %s sha256 mismatch: got %s, want %s", src.URL, got, src.SHA256)
	}

	lowerPath := strings.ToLower(parsedURL.Path)
	if strings.HasSuffix(lowerPath, ".tar.gz") || strings.HasSuffix(lowerPath, ".tgz") {
		return extractTarGz(tmpPath, destDir)
	}
	base := path.Base(parsedURL.Path)
	if base == "" || base == "." || base == ".." || strings.ContainsAny(base, "/\\\x00") {
		base = "source"
	}
	return copyFile(tmpPath, filepath.Join(destDir, base))
}

// extractTarGz unpacks a verified source tarball into destDir via os.OpenRoot,
// symlink-ancestor checks, and post-extraction root.Stat verification so
// chained symlinks cannot escape destDir in any entry order.
func extractTarGz(archivePath, destDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()

	cleanDest := filepath.Clean(destDir)
	root, err := os.OpenRoot(cleanDest)
	if err != nil {
		return err
	}
	defer root.Close()

	var symlinks []string
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		if hdr.Name == "" || strings.HasPrefix(hdr.Name, "/") ||
			strings.Contains(hdr.Name, "\\") || strings.ContainsRune(hdr.Name, 0) {
			return fmt.Errorf("invalid source archive path %q", hdr.Name)
		}
		cleaned := path.Clean(hdr.Name)
		if cleaned == "." {
			continue
		}
		if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
			return fmt.Errorf("source archive path %q escapes destination", hdr.Name)
		}
		if err := rejectSymlinkComponents(root, cleaned); err != nil {
			return fmt.Errorf("source archive path %q: %w", hdr.Name, err)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := mkdirAllRoot(root, cleaned); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := mkdirAllRoot(root, path.Dir(cleaned)); err != nil {
				return err
			}
			mode := os.FileMode(0o644)
			if hdr.Mode&0o111 != 0 {
				mode = 0o755
			}
			if err := writeRootFile(root, cleaned, mode, tr); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if hdr.Linkname == "" || strings.HasPrefix(hdr.Linkname, "/") ||
				strings.Contains(hdr.Linkname, "\\") || strings.ContainsRune(hdr.Linkname, 0) {
				return fmt.Errorf("source archive symlink %q -> %q must be a clean relative path", hdr.Name, hdr.Linkname)
			}
			resolved := path.Clean(path.Join(path.Dir(cleaned), hdr.Linkname))
			if resolved == ".." || strings.HasPrefix(resolved, "../") {
				return fmt.Errorf("source archive symlink %q -> %q escapes destination", hdr.Name, hdr.Linkname)
			}
			if err := mkdirAllRoot(root, path.Dir(cleaned)); err != nil {
				return err
			}
			target := filepath.Join(cleanDest, filepath.FromSlash(cleaned))
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
			symlinks = append(symlinks, cleaned)
		default:
			return fmt.Errorf("unsupported source archive entry type %q for %q", hdr.Typeflag, hdr.Name)
		}
	}

	// Verify every extracted symlink resolves strictly inside root
	// (catching chained symlink escapes regardless of archive entry order).
	for _, sym := range symlinks {
		if _, err := root.Stat(sym); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("source archive symlink %q escapes destination: %w", sym, err)
		}
	}
	return nil
}

// rejectSymlinkComponents ensures neither rel nor any of its parent prefixes
// already exists as a symlink inside root.
func rejectSymlinkComponents(root *os.Root, rel string) error {
	var cur string
	for seg := range strings.SplitSeq(rel, "/") {
		cur = path.Join(cur, seg)
		info, err := root.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("traverses or overwrites symlink %q", cur)
		}
	}
	return nil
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

func writeRootFile(root *os.Root, rel string, mode os.FileMode, r io.Reader) (err error) {
	f, err := root.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil && cerr != nil {
			err = cerr
		}
	}()
	_, err = io.Copy(f, r)
	return err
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
