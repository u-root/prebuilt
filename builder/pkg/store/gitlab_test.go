package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/u-root/prebuilt/manifest"
)

func TestGitLabPublishAndRead(t *testing.T) {
	var (
		mu          sync.Mutex
		files       = make(map[string][]byte)
		uploadOrder []string
		versions    []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/packages") {
			if len(versions) == 0 {
				_, _ = w.Write([]byte("[]"))
				return
			}
			// Include a fuzzy-matched sibling package and an
			// incomplete newest release (no manifest.json) ahead
			// of the real one to verify latest skips both.
			out := []glPackage{
				{Name: "prebuilt-staging", Version: "v9.9.9"},
				{Name: "prebuilt", Version: "v0.2.0-incomplete"},
				{Name: "prebuilt", Version: versions[len(versions)-1]},
			}
			_ = json.NewEncoder(w).Encode(out)
			return
		}

		// Expect /api/v4/projects/<id>/packages/generic/<p>/<v>/<f>
		const marker = "/packages/generic/"
		idx := strings.Index(r.URL.Path, marker)
		if idx < 0 {
			http.NotFound(w, r)
			return
		}
		rest := r.URL.Path[idx+len(marker):]
		parts := strings.Split(rest, "/")
		if len(parts) != 3 {
			http.NotFound(w, r)
			return
		}
		ver, file := parts[1], parts[2]
		key := ver + "/" + file

		switch r.Method {
		case http.MethodPut:
			if r.Header.Get("JOB-TOKEN") != "ci-secret" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			data, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			files[key] = data
			uploadOrder = append(uploadOrder, file)
			if !slices.Contains(versions, ver) {
				versions = append(versions, ver)
			}
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			data, ok := files[key]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	gl := NewGitLab(srv.URL, "42", "prebuilt", "ci-secret")
	gl.AuthHeader = "JOB-TOKEN"

	// Before first release, latest returns ErrNotFound.
	if _, err := gl.GetManifest(ctx, "latest"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetManifest(latest) before publish = %v, want ErrNotFound", err)
	}

	blob := []byte("fake-tar-gz-payload")
	sum := sha256.Sum256(blob)
	blobPath := filepath.Join(t.TempDir(), "kernel__linux_amd64.tar.gz")
	if err := os.WriteFile(blobPath, blob, 0o644); err != nil {
		t.Fatal(err)
	}

	m := &manifest.Manifest{
		SchemaVersion: manifest.SchemaVersion,
		Release:       "v0.1.0",
		Artifacts: map[string]manifest.Artifact{
			"kernel/linux_amd64": {
				ID:             "kernel/linux_amd64",
				Builder:        "linux",
				BuildKey:       "sha256:" + strings.Repeat("a", 64),
				BuiltInRelease: "v0.1.0",
				AssetName:      "kernel__linux_amd64.tar.gz",
				URL:            gl.AssetURL("v0.1.0", "kernel__linux_amd64.tar.gz"),
				SHA256:         hex.EncodeToString(sum[:]),
				Size:           int64(len(blob)),
				Files:          []string{"bzImage"},
			},
		},
	}

	err := gl.PublishRelease(ctx, "v0.1.0", m, []Asset{{
		Name: "kernel__linux_amd64.tar.gz",
		Path: blobPath,
	}}, "# Release v0.1.0\n")
	if err != nil {
		t.Fatalf("PublishRelease: %v", err)
	}

	// manifest.json must be uploaded last.
	if len(uploadOrder) == 0 || uploadOrder[len(uploadOrder)-1] != manifest.Filename {
		t.Fatalf("uploadOrder = %v, want %s last", uploadOrder, manifest.Filename)
	}

	got, err := gl.GetManifest(ctx, "latest")
	if err != nil {
		t.Fatalf("GetManifest(latest): %v", err)
	}
	if got.Release != "v0.1.0" {
		t.Fatalf("got release %q, want v0.1.0", got.Release)
	}

	var dl bytes.Buffer
	if err := gl.Download(ctx, got.Artifacts["kernel/linux_amd64"].URL, &dl); err != nil {
		t.Fatalf("Download: %v", err)
	}
	if !bytes.Equal(dl.Bytes(), blob) {
		t.Fatalf("downloaded %q, want %q", dl.Bytes(), blob)
	}

	// Publishing the same release twice must fail (release immutability).
	if err := gl.PublishRelease(ctx, "v0.1.0", m, []Asset{{
		Name: "kernel__linux_amd64.tar.gz",
		Path: blobPath,
	}}, ""); err == nil {
		t.Fatal("expected error overwriting existing gitlab release")
	}
}

func TestGitLabStripsAuthOnCrossOriginRedirect(t *testing.T) {
	var leakedHeader string
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, h := range []string{"PRIVATE-TOKEN", "JOB-TOKEN", "Authorization", "X-Custom-Auth"} {
			if v := r.Header.Get(h); v != "" {
				leakedHeader = h + "=" + v
			}
		}
		_, _ = w.Write([]byte("blob-from-cdn"))
	}))
	defer cdn.Close()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, cdn.URL+"/blob", http.StatusFound)
	}))
	defer api.Close()

	gl := NewGitLab(api.URL, "42", "prebuilt", "super-secret")
	gl.AuthHeader = "X-Custom-Auth"

	var buf bytes.Buffer
	if err := gl.Download(context.Background(), gl.AssetURL("v0.1.0", "a.tar.gz"), &buf); err != nil {
		t.Fatalf("Download redirect: %v", err)
	}
	if leakedHeader != "" {
		t.Fatalf("cross-origin redirect leaked auth header %q", leakedHeader)
	}
	if buf.String() != "blob-from-cdn" {
		t.Fatalf("downloaded %q, want blob-from-cdn", buf.String())
	}

	// Direct download from a non-matching origin must not attach auth.
	buf.Reset()
	if err := gl.Download(context.Background(), cdn.URL+"/direct", &buf); err != nil {
		t.Fatalf("Download non-origin: %v", err)
	}
	if leakedHeader != "" {
		t.Fatalf("non-origin download sent auth header %q", leakedHeader)
	}
}
