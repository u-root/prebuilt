package source

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/u-root/prebuilt/builder/pkg/spec"
)

func TestFetchGitLocalRepoAndUnshallowFallback(t *testing.T) {
	repo := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	run("init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "hello.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "hello.txt")
	run("commit", "-q", "-m", "v1")
	commit1 := run("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(repo, "hello.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "hello.txt")
	run("commit", "-q", "-m", "v2")
	branch := run("rev-parse", "--abbrev-ref", "HEAD")

	// Disable arbitrary-SHA fetch so fetchCommit exercises shallow ref +
	// --unshallow fallback to reach commit1 behind branch tip.
	run("config", "uploadpack.allowReachableSHA1InWant", "false")
	run("config", "uploadpack.allowAnySHA1InWant", "false")

	dest := t.TempDir()
	src := spec.Source{Git: "file://" + repo, Ref: branch, Commit: commit1}
	if err := Fetch(context.Background(), src, dest); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "v1\n" {
		t.Errorf("hello.txt = %q, want v1\\n", string(got))
	}
}

func TestExtractTarGzRejectsChainedSymlinkEscape(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	entries := []struct {
		hdr  *tar.Header
		body string
	}{
		{hdr: &tar.Header{Name: "a", Typeflag: tar.TypeDir, Mode: 0o755}},
		{hdr: &tar.Header{Name: "a/b", Typeflag: tar.TypeSymlink, Linkname: ".."}},
		{hdr: &tar.Header{Name: "a/b/out", Typeflag: tar.TypeSymlink, Linkname: "../.."}},
		{hdr: &tar.Header{Name: "out/evil", Typeflag: tar.TypeReg, Mode: 0o644, Size: 4}, body: "evil"},
	}
	for _, e := range entries {
		if err := tw.WriteHeader(e.hdr); err != nil {
			t.Fatal(err)
		}
		if e.body != "" {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	parent := t.TempDir()
	archive := filepath.Join(parent, "exploit.tar.gz")
	if err := os.WriteFile(archive, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(parent, "sub", "dest")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := extractTarGz(archive, dest); err == nil {
		t.Fatal("extractTarGz succeeded on chained symlink escape, want error")
	}
	if _, err := os.Stat(filepath.Join(parent, "evil")); !os.IsNotExist(err) {
		t.Fatalf("chained symlink escape created file outside dest!")
	}

	// Reject chained symlinks whose targets pass lexical path.Clean but
	// escape dest via another symlink (including reverse order).
	var buf2 bytes.Buffer
	gz2 := gzip.NewWriter(&buf2)
	tw2 := tar.NewWriter(gz2)
	for _, hdr := range []*tar.Header{
		{Name: "a/b/c/escape", Typeflag: tar.TypeSymlink, Linkname: "up/../../../etc/passwd"},
		{Name: "a/b/c/up", Typeflag: tar.TypeSymlink, Linkname: "../../.."},
	} {
		if err := tw2.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw2.Close()
	_ = gz2.Close()

	archive2 := filepath.Join(parent, "chained2.tar.gz")
	if err := os.WriteFile(archive2, buf2.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	dest2 := filepath.Join(parent, "dest2")
	if err := os.MkdirAll(dest2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := extractTarGz(archive2, dest2); err == nil {
		t.Fatal("extractTarGz succeeded on reverse-order chained symlink escape, want error")
	}
}

func TestFetchURLQueryStringTarball(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := []byte("hello-url")
	if err := tw.WriteHeader(&tar.Header{Name: "file.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gz.Close()

	sum := sha256.Sum256(buf.Bytes())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(buf.Bytes())
	}))
	defer srv.Close()

	dest := t.TempDir()
	src := spec.Source{
		URL:    srv.URL + "/releases/src.tar.gz?token=abc",
		SHA256: hex.EncodeToString(sum[:]),
	}
	if err := Fetch(context.Background(), src, dest); err != nil {
		t.Fatalf("Fetch(URL with query): %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "file.txt"))
	if err != nil {
		t.Fatalf("expected extracted file.txt: %v", err)
	}
	if string(got) != "hello-url" {
		t.Errorf("file.txt = %q, want hello-url", string(got))
	}
}
