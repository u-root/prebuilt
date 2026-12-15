package fetch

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
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/u-root/prebuilt/manifest"
)

func makeTarGz(t *testing.T, files map[string]string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(body)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader(%q): %v", name, err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatalf("Write(%q): %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func TestSourceURLs(t *testing.T) {
	gh := GitHub("u-root", "prebuilt")
	got, err := gh.ManifestURL("v1.0.0")
	if err != nil || got != "https://github.com/u-root/prebuilt/releases/download/v1.0.0/manifest.json" {
		t.Fatalf("GitHub(v1.0.0) = %q, %v", got, err)
	}
	got, err = gh.ManifestURL("latest")
	if err != nil || got != "https://github.com/u-root/prebuilt/releases/latest/download/manifest.json" {
		t.Fatalf("GitHub(latest) = %q, %v", got, err)
	}

	gl := GitLab("https://gitlab.example.com", "12345", "prebuilt")
	got, err = gl.ManifestURL("v1.0.0")
	if err != nil || got != "https://gitlab.example.com/api/v4/projects/12345/packages/generic/prebuilt/v1.0.0/manifest.json" {
		t.Fatalf("GitLab(v1.0.0) = %q, %v", got, err)
	}
	if _, err := gl.ManifestURL("latest"); err == nil {
		t.Errorf("GitLab(latest) succeeded, want error")
	}
}

func TestFetchHTTPAndCacheHit(t *testing.T) {
	blob, digest := makeTarGz(t, map[string]string{
		"Image": "fake-arm64-kernel",
	})

	var assetHits atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0.0/manifest.json":
			m := &manifest.Manifest{
				SchemaVersion: manifest.SchemaVersion,
				Release:       "v1.0.0",
				CreatedAt:     time.Now().UTC(),
				Artifacts: map[string]manifest.Artifact{
					"kernel/linux_arm64": {
						ID:             "kernel/linux_arm64",
						Builder:        "linux",
						BuildKey:       "sha256:" + digest,
						BuiltInRelease: "v1.0.0",
						AssetName:      "kernel__linux_arm64.tar.gz",
						URL:            srv.URL + "/v1.0.0/kernel__linux_arm64.tar.gz",
						SHA256:         digest,
						Size:           int64(len(blob)),
						Files:          []string{"Image"},
					},
				},
			}
			_ = manifest.Write(w, m)
		case "/v1.0.0/kernel__linux_arm64.tar.gz":
			assetHits.Add(1)
			_, _ = w.Write(blob)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cacheDir := t.TempDir()
	client := New(URL(srv.URL), WithCacheDir(cacheDir), WithHTTPClient(srv.Client()))

	res, err := client.Fetch(context.Background(), "kernel/linux_arm64", "v1.0.0", WithExpectedSHA256(digest))
	if err != nil {
		t.Fatalf("first Fetch: %v", err)
	}
	imgPath, err := res.File("Image")
	if err != nil {
		t.Fatalf("res.File(Image): %v", err)
	}
	got, err := os.ReadFile(imgPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got) != "fake-arm64-kernel" {
		t.Errorf("content = %q, want fake-arm64-kernel", string(got))
	}

	// Second fetch should reuse the CAS cache without re-downloading.
	if _, err := client.Fetch(context.Background(), "kernel/linux_arm64", "v1.0.0"); err != nil {
		t.Fatalf("second Fetch: %v", err)
	}
	if hits := assetHits.Load(); hits != 1 {
		t.Errorf("asset download count = %d, want 1", hits)
	}

	// Expected SHA mismatch must fail.
	badSHA := strings.Repeat("f", 64)
	if _, err := client.Fetch(context.Background(), "kernel/linux_arm64", "v1.0.0", WithExpectedSHA256(badSHA)); err == nil {
		t.Errorf("Fetch with wrong expected SHA256 succeeded, want error")
	}
}

func TestFetchRejectsCorruptDownloadAndZipSlip(t *testing.T) {
	t.Run("sha256 mismatch", func(t *testing.T) {
		blob, _ := makeTarGz(t, map[string]string{"Image": "tampered"})
		wrongSHA := strings.Repeat("1", 64)
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/manifest.json":
				_ = manifest.Write(w, &manifest.Manifest{
					SchemaVersion: manifest.SchemaVersion,
					Release:       "v1",
					Artifacts: map[string]manifest.Artifact{
						"k/a": {
							ID:        "k/a",
							BuildKey:  "sha256:" + wrongSHA,
							AssetName: "k__a.tar.gz",
							URL:       srv.URL + "/v1/k__a.tar.gz",
							SHA256:    wrongSHA,
							Size:      int64(len(blob)),
						},
					},
				})
			case "/v1/k__a.tar.gz":
				_, _ = w.Write(blob)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := New(URL(srv.URL), WithCacheDir(t.TempDir()), WithHTTPClient(srv.Client()))
		if _, err := c.Fetch(context.Background(), "k/a", "v1"); err == nil {
			t.Fatal("Fetch succeeded on corrupt blob, want sha256 mismatch error")
		}
	})

	t.Run("zipslip path traversal", func(t *testing.T) {
		blob, _ := makeTarGz(t, map[string]string{"../escape": "evil"})
		dir := t.TempDir()
		archive := filepath.Join(dir, "evil.tar.gz")
		if err := os.WriteFile(archive, blob, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := extractTarGz(archive, filepath.Join(dir, "out")); err == nil {
			t.Fatal("extractTarGz succeeded on ../escape, want error")
		}
	})
}

func TestFetchLocalDirAndLatest(t *testing.T) {
	storeDir := t.TempDir()
	relDir := filepath.Join(storeDir, "v1.0.0")
	if err := os.MkdirAll(relDir, 0o755); err != nil {
		t.Fatal(err)
	}
	blob, digest := makeTarGz(t, map[string]string{"initramfs.cpio.gz": "cpio-bytes"})
	if err := os.WriteFile(filepath.Join(relDir, "initramfs__uroot_amd64.tar.gz"), blob, 0o644); err != nil {
		t.Fatal(err)
	}
	var mbuf bytes.Buffer
	err := manifest.Write(&mbuf, &manifest.Manifest{
		SchemaVersion: manifest.SchemaVersion,
		Release:       "v1.0.0",
		Artifacts: map[string]manifest.Artifact{
			"initramfs/uroot_amd64": {
				ID:             "initramfs/uroot_amd64",
				Builder:        "uroot",
				BuildKey:       "sha256:" + digest,
				BuiltInRelease: "v1.0.0",
				AssetName:      "initramfs__uroot_amd64.tar.gz",
				URL:            "file://" + filepath.Join(relDir, "initramfs__uroot_amd64.tar.gz"),
				SHA256:         digest,
				Size:           int64(len(blob)),
				Files:          []string{"initramfs.cpio.gz"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(relDir, manifest.Filename), mbuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(storeDir, "latest"), []byte("v1.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	client := New(LocalDir(storeDir), WithCacheDir(t.TempDir()))
	res, err := client.Fetch(context.Background(), "initramfs/uroot_amd64", "latest")
	if err != nil {
		t.Fatalf("Fetch(latest): %v", err)
	}
	p, err := res.File("initramfs.cpio.gz")
	if err != nil {
		t.Fatalf("res.File: %v", err)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "cpio-bytes" {
		t.Errorf("data = %q, want cpio-bytes", string(data))
	}
	if !filepath.IsAbs(p) {
		t.Errorf("res.File returned non-absolute path %q", p)
	}
}

func TestFetchStripsBearerTokenOnCrossOriginRedirect(t *testing.T) {
	blob, digest := makeTarGz(t, map[string]string{"f.txt": "ok"})

	var leakedAuth string
	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakedAuth = r.Header.Get("Authorization")
		_, _ = w.Write(blob)
	}))
	defer otherSrv.Close()

	var originAuth string
	var originSrv *httptest.Server
	originSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originAuth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/v1/manifest.json":
			_ = manifest.Write(w, &manifest.Manifest{
				SchemaVersion: manifest.SchemaVersion,
				Release:       "v1",
				Artifacts: map[string]manifest.Artifact{
					"a/b": {
						ID:        "a/b",
						BuildKey:  "sha256:" + digest,
						AssetName: "a__b.tar.gz",
						URL:       originSrv.URL + "/redirect-blob",
						SHA256:    digest,
						Size:      int64(len(blob)),
					},
				},
			})
		case "/redirect-blob":
			http.Redirect(w, r, otherSrv.URL+"/blob", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer originSrv.Close()

	client := New(
		URL(originSrv.URL),
		WithCacheDir(t.TempDir()),
		WithHTTPClient(nil), // verify nil client is safely ignored
		WithBearerToken("secret-token"),
	)
	if _, err := client.Fetch(context.Background(), "a/b", "v1"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if originAuth != "Bearer secret-token" {
		t.Errorf("origin Authorization = %q, want Bearer secret-token", originAuth)
	}
	if leakedAuth != "" {
		t.Errorf("cross-origin redirect leaked Authorization = %q", leakedAuth)
	}
}
