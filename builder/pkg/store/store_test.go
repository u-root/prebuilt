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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/u-root/prebuilt/manifest"
)

func TestLocalFSRoundTrip(t *testing.T) {
	root := t.TempDir()
	st := NewLocalFS(root)
	ctx := context.Background()

	if _, err := st.GetManifest(ctx, "latest"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty store GetManifest(latest) = %v, want ErrNotFound", err)
	}

	blob := []byte("fake-tar-gz-bytes")
	sum := sha256.Sum256(blob)
	hexSum := hex.EncodeToString(sum[:])
	blobPath := filepath.Join(t.TempDir(), "kernel__linux_amd64.tar.gz")
	if err := os.WriteFile(blobPath, blob, 0o644); err != nil {
		t.Fatal(err)
	}

	m := &manifest.Manifest{
		SchemaVersion: manifest.SchemaVersion,
		Release:       "v0.1.0",
		CreatedAt:     time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC),
		Artifacts: map[string]manifest.Artifact{
			"kernel/linux_amd64": {
				ID:             "kernel/linux_amd64",
				Builder:        "linux",
				BuildKey:       "sha256:abc",
				BuiltInRelease: "v0.1.0",
				AssetName:      "kernel__linux_amd64.tar.gz",
				URL:            st.AssetURL("v0.1.0", "kernel__linux_amd64.tar.gz"),
				SHA256:         hexSum,
				Size:           int64(len(blob)),
				Files:          []string{"bzImage"},
			},
		},
	}

	notes := RenderReleaseNotes(m)
	if !strings.Contains(notes, "1 built, 0 promoted") {
		t.Errorf("unexpected release notes:\n%s", notes)
	}

	assets := []Asset{{Name: "kernel__linux_amd64.tar.gz", Path: blobPath}}
	if err := st.PublishRelease(ctx, "v0.1.0", m, assets, notes); err != nil {
		t.Fatalf("PublishRelease: %v", err)
	}

	// Publishing the same release twice must fail cleanly.
	if err := st.PublishRelease(ctx, "v0.1.0", m, assets, notes); err == nil {
		t.Fatal("expected error republishing existing release")
	}

	gotM, err := st.GetManifest(ctx, "latest")
	if err != nil {
		t.Fatalf("GetManifest(latest): %v", err)
	}
	if gotM.Release != "v0.1.0" {
		t.Errorf("Release = %q, want v0.1.0", gotM.Release)
	}

	var dl bytes.Buffer
	if err := st.Download(ctx, gotM.Artifacts["kernel/linux_amd64"].URL, &dl); err != nil {
		t.Fatalf("Download: %v", err)
	}
	if !bytes.Equal(dl.Bytes(), blob) {
		t.Errorf("downloaded bytes mismatch")
	}

	// Path traversal outside root must be rejected.
	if err := st.Download(ctx, "/etc/passwd", &dl); err == nil {
		t.Fatal("expected error for download path outside root")
	}
	if err := st.Download(ctx, "../escape.tar.gz", &dl); err == nil {
		t.Fatal("expected error for relative traversal download path")
	}

	// Relocating the store directory must keep manifests/downloads valid.
	moved := filepath.Join(t.TempDir(), "relocated-store")
	if err := os.Rename(root, moved); err != nil {
		t.Fatal(err)
	}
	stMoved := NewLocalFS(moved)
	gotMoved, err := stMoved.GetManifest(ctx, "latest")
	if err != nil {
		t.Fatalf("GetManifest after relocate: %v", err)
	}
	dl.Reset()
	if err := stMoved.Download(ctx, gotMoved.Artifacts["kernel/linux_amd64"].URL, &dl); err != nil {
		t.Fatalf("Download after relocate: %v", err)
	}
	if !bytes.Equal(dl.Bytes(), blob) {
		t.Errorf("downloaded bytes mismatch after relocate")
	}

	// Reserved metadata asset names and duplicates must be rejected.
	if err := stMoved.PublishRelease(ctx, "v0.1.1", &manifest.Manifest{
		SchemaVersion: manifest.SchemaVersion,
		Release:       "v0.1.1",
		Artifacts:     map[string]manifest.Artifact{},
	}, []Asset{{Name: manifest.Filename, Path: blobPath}}, ""); err == nil {
		t.Fatal("expected error for reserved asset name manifest.json")
	}
}

func TestGitHubPublishAndRead(t *testing.T) {
	var (
		mu         sync.Mutex
		nextID     int64 = 100
		releases         = make(map[int64]*ghRelease)
		assetBytes       = make(map[int64][]byte)
		byTag            = make(map[string]int64)
		latestID   int64
	)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		// CDN route for unauthenticated GetManifest.
		if strings.HasPrefix(r.URL.Path, "/u-root/prebuilt/releases/") {
			if latestID == 0 {
				http.NotFound(w, r)
				return
			}
			rel := releases[latestID]
			for _, a := range rel.Assets {
				if strings.HasSuffix(r.URL.Path, "/"+a.Name) {
					_, _ = w.Write(assetBytes[a.ID])
					return
				}
			}
			http.NotFound(w, r)
			return
		}

		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/u-root/prebuilt/releases/latest":
			if latestID == 0 {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(releases[latestID])
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/u-root/prebuilt/releases/tags/"):
			tag := strings.TrimPrefix(r.URL.Path, "/repos/u-root/prebuilt/releases/tags/")
			id, ok := byTag[tag]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(releases[id])
		case r.Method == http.MethodPost && r.URL.Path == "/repos/u-root/prebuilt/releases":
			var body struct {
				TagName string `json:"tag_name"`
				Draft   bool   `json:"draft"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			nextID++
			id := nextID
			rel := &ghRelease{
				ID:        id,
				TagName:   body.TagName,
				UploadURL: srv.URL + "/upload/releases/" + body.TagName + "{?name,label}",
			}
			releases[id] = rel
			byTag[body.TagName] = id
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(rel)
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/upload/releases/"):
			tag := strings.TrimPrefix(r.URL.Path, "/upload/releases/")
			name := r.URL.Query().Get("name")
			data, _ := io.ReadAll(r.Body)
			id := byTag[tag]
			nextID++
			assetID := nextID
			assetBytes[assetID] = data
			releases[id].Assets = append(releases[id].Assets, ghAsset{
				ID:   assetID,
				Name: name,
				URL:  srv.URL + "/repos/u-root/prebuilt/releases/assets/" + name,
			})
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/repos/u-root/prebuilt/releases/"):
			for id := range releases {
				latestID = id
			}
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(releases[latestID])
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/u-root/prebuilt/releases/assets/"):
			name := strings.TrimPrefix(r.URL.Path, "/repos/u-root/prebuilt/releases/assets/")
			for _, rel := range releases {
				for _, a := range rel.Assets {
					if a.Name == name {
						_, _ = w.Write(assetBytes[a.ID])
						return
					}
				}
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	gh := NewGitHub("u-root", "prebuilt", "test-token")
	gh.APIBaseURL = srv.URL
	gh.UploadBaseURL = srv.URL
	gh.DownloadBaseURL = srv.URL
	gh.HTTPClient = srv.Client()

	ctx := context.Background()
	if _, err := gh.GetManifest(ctx, "latest"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty GetManifest = %v, want ErrNotFound", err)
	}

	blob := []byte("tarball-data")
	sum := sha256.Sum256(blob)
	hexSum := hex.EncodeToString(sum[:])
	blobPath := filepath.Join(t.TempDir(), "misc__demo.tar.gz")
	if err := os.WriteFile(blobPath, blob, 0o644); err != nil {
		t.Fatal(err)
	}

	m := &manifest.Manifest{
		SchemaVersion: manifest.SchemaVersion,
		Release:       "v0.1.0",
		CreatedAt:     time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC),
		Artifacts: map[string]manifest.Artifact{
			"misc/demo": {
				ID:             "misc/demo",
				Builder:        "exec",
				BuildKey:       "sha256:123",
				BuiltInRelease: "v0.1.0",
				AssetName:      "misc__demo.tar.gz",
				URL:            gh.AssetURL("v0.1.0", "misc__demo.tar.gz"),
				SHA256:         hexSum,
				Size:           int64(len(blob)),
				Files:          []string{"demo.txt"},
			},
		},
	}

	if err := gh.PublishRelease(ctx, "v0.1.0", m, []Asset{{Name: "misc__demo.tar.gz", Path: blobPath}}, "notes"); err != nil {
		t.Fatalf("PublishRelease: %v", err)
	}

	// Authenticated read.
	gotM, err := gh.GetManifest(ctx, "latest")
	if err != nil {
		t.Fatalf("GetManifest (auth): %v", err)
	}
	if gotM.Release != "v0.1.0" {
		t.Errorf("Release = %q, want v0.1.0", gotM.Release)
	}

	// Unauthenticated CDN read.
	pubGH := NewGitHub("u-root", "prebuilt", "")
	pubGH.DownloadBaseURL = srv.URL
	pubGH.HTTPClient = srv.Client()
	gotPub, err := pubGH.GetManifest(ctx, "latest")
	if err != nil {
		t.Fatalf("GetManifest (CDN): %v", err)
	}
	if gotPub.Release != "v0.1.0" {
		t.Errorf("CDN Release = %q, want v0.1.0", gotPub.Release)
	}

	// Download via authenticated store (used during promote).
	var dl bytes.Buffer
	if err := gh.Download(ctx, gotM.Artifacts["misc/demo"].URL, &dl); err != nil {
		t.Fatalf("Download: %v", err)
	}
	if !bytes.Equal(dl.Bytes(), blob) {
		t.Errorf("Download body = %q, want %q", dl.String(), string(blob))
	}
}

func TestGitHubStripsAuthOnAssetRedirect(t *testing.T) {
	var leakedAuth string
	storageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakedAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte("presigned-bytes"))
	}))
	defer storageSrv.Close()

	var apiSrv *httptest.Server
	apiSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gh-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/repos/u-root/prebuilt/releases/tags/v1":
			_ = json.NewEncoder(w).Encode(ghRelease{
				ID:      1,
				TagName: "v1",
				Assets: []ghAsset{{
					ID:   2,
					Name: "a__b.tar.gz",
					URL:  apiSrv.URL + "/repos/u-root/prebuilt/releases/assets/2",
				}},
			})
		case "/repos/u-root/prebuilt/releases/assets/2":
			http.Redirect(w, r, storageSrv.URL+"/blob", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	gh := NewGitHub("u-root", "prebuilt", "gh-secret")
	gh.APIBaseURL = apiSrv.URL
	gh.DownloadBaseURL = apiSrv.URL
	gh.HTTPClient = apiSrv.Client()

	var buf bytes.Buffer
	if err := gh.Download(context.Background(), gh.AssetURL("v1", "a__b.tar.gz"), &buf); err != nil {
		t.Fatalf("Download: %v", err)
	}
	if buf.String() != "presigned-bytes" {
		t.Errorf("body = %q, want presigned-bytes", buf.String())
	}
	if leakedAuth != "" {
		t.Errorf("redirect leaked Authorization = %q", leakedAuth)
	}
}
