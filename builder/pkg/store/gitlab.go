package store

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/u-root/prebuilt/manifest"
)

const (
	defaultGitLabBaseURL = "https://gitlab.com"
	defaultGitLabPackage = "prebuilt"
)

// GitLab is a pure-stdlib GitLab Generic Package Registry Reader and Publisher.
// Its download URLs match fetch.GitLab(BaseURL, ProjectID, PackageName).
type GitLab struct {
	BaseURL     string
	ProjectID   string
	PackageName string
	Token       string
	// AuthHeader selects the GitLab auth header ("PRIVATE-TOKEN",
	// "JOB-TOKEN", or "Authorization"). Defaults to "PRIVATE-TOKEN".
	AuthHeader string
	HTTPClient *http.Client
}

// NewGitLab returns a GitLab store for projectID (numeric ID or raw project
// path such as "u-root/prebuilt") and generic package name pkgName.
func NewGitLab(baseURL, projectID, pkgName, token string) *GitLab {
	return &GitLab{
		BaseURL:     cmp.Or(baseURL, defaultGitLabBaseURL),
		ProjectID:   projectID,
		PackageName: cmp.Or(pkgName, defaultGitLabPackage),
		Token:       token,
		AuthHeader:  "PRIVATE-TOKEN",
		HTTPClient:  http.DefaultClient,
	}
}

func (g *GitLab) baseURL() string {
	return strings.TrimRight(cmp.Or(g.BaseURL, defaultGitLabBaseURL), "/")
}

func (g *GitLab) pkgName() string {
	return cmp.Or(g.PackageName, defaultGitLabPackage)
}

func (g *GitLab) client() *http.Client {
	return cmp.Or(g.HTTPClient, http.DefaultClient)
}

func (g *GitLab) setAuth(req *http.Request) {
	if g.Token == "" {
		return
	}
	hdr := cmp.Or(g.AuthHeader, "PRIVATE-TOKEN")
	if strings.EqualFold(hdr, "Authorization") && !strings.Contains(g.Token, " ") {
		req.Header.Set("Authorization", "Bearer "+g.Token)
		return
	}
	req.Header.Set(hdr, g.Token)
}

func (g *GitLab) authClient(authOriginURL string) *http.Client {
	base := g.client()
	if g.Token == "" {
		return base
	}
	return stripAuthOnRedirect(base, authOriginURL, "PRIVATE-TOKEN", "JOB-TOKEN", "Authorization", g.AuthHeader)
}

// AssetURL implements Reader.
func (g *GitLab) AssetURL(release, assetName string) string {
	return fmt.Sprintf("%s/api/v4/projects/%s/packages/generic/%s/%s/%s",
		g.baseURL(),
		url.PathEscape(g.ProjectID),
		url.PathEscape(g.pkgName()),
		url.PathEscape(release),
		url.PathEscape(assetName),
	)
}

type glPackage struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// GetManifest implements Reader. When release is "latest", versions are
// checked newest-first so an incomplete or in-progress publish without a
// manifest.json is skipped in favor of the latest complete release.
func (g *GitLab) GetManifest(ctx context.Context, release string) (*manifest.Manifest, error) {
	if g.ProjectID == "" {
		return nil, fmt.Errorf("gitlab store requires non-empty project ID")
	}
	if release != "latest" {
		return g.getManifestForVersion(ctx, release)
	}
	versions, err := g.listPackageVersions(ctx)
	if err != nil {
		return nil, err
	}
	for _, ver := range versions {
		m, err := g.getManifestForVersion(ctx, ver)
		if err == nil {
			return m, nil
		}
		if errors.Is(err, ErrNotFound) {
			continue
		}
		return nil, err
	}
	return nil, fmt.Errorf("%w: latest", ErrNotFound)
}

func (g *GitLab) getManifestForVersion(ctx context.Context, target string) (*manifest.Manifest, error) {
	if err := manifest.ValidateRelease(target); err != nil {
		return nil, err
	}
	rawURL := g.AssetURL(target, manifest.Filename)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	g.setAuth(req)

	resp, err := g.authClient(g.baseURL()).Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch gitlab manifest %s: %w", target, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, target)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, readHTTPError("fetch gitlab manifest "+target, resp)
	}
	m, err := manifest.Read(io.LimitReader(resp.Body, maxManifestResponseBytes))
	if err != nil {
		return nil, err
	}
	if m.Release != target {
		return nil, fmt.Errorf("gitlab manifest release %q does not match requested release %q", m.Release, target)
	}
	return m, nil
}

func (g *GitLab) listPackageVersions(ctx context.Context) ([]string, error) {
	u := fmt.Sprintf("%s/api/v4/projects/%s/packages?package_type=generic&package_name=%s&order_by=created_at&sort=desc&per_page=100",
		g.baseURL(),
		url.PathEscape(g.ProjectID),
		url.QueryEscape(g.pkgName()),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	g.setAuth(req)

	resp, err := g.authClient(g.baseURL()).Do(req)
	if err != nil {
		return nil, fmt.Errorf("list gitlab packages: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: latest", ErrNotFound)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, readHTTPError("list gitlab packages", resp)
	}
	var pkgs []glPackage
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxManifestResponseBytes)).Decode(&pkgs); err != nil {
		return nil, fmt.Errorf("decode gitlab packages: %w", err)
	}
	wantName := g.pkgName()
	var versions []string
	for _, pkg := range pkgs {
		// GitLab's package_name query filter is a substring match, so
		// verify the exact package name.
		if pkg.Name == wantName && pkg.Version != "" {
			versions = append(versions, pkg.Version)
		}
	}
	if len(versions) == 0 {
		return nil, fmt.Errorf("%w: latest", ErrNotFound)
	}
	return versions, nil
}

// Download implements Reader.
func (g *GitLab) Download(ctx context.Context, rawURL string, dst io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	if sameOrigin(rawURL, g.baseURL()) {
		g.setAuth(req)
	}
	resp, err := g.authClient(g.baseURL()).Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", rawURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return readHTTPError("download "+rawURL, resp)
	}
	_, err = io.Copy(dst, resp.Body)
	return err
}

// PublishRelease implements Publisher. Releases are immutable: publishing fails
// if release already exists. Blobs are uploaded before manifest.json so
// consumers never observe a manifest referencing missing package files.
func (g *GitLab) PublishRelease(ctx context.Context, release string, m *manifest.Manifest, assets []Asset, notes string) error {
	if g.ProjectID == "" {
		return fmt.Errorf("gitlab store requires non-empty project ID")
	}
	if g.Token == "" {
		return fmt.Errorf("gitlab PublishRelease requires an authentication token")
	}
	manifestBytes, sumsBytes, err := preparePublish(release, m, assets)
	if err != nil {
		return err
	}
	if _, err := g.GetManifest(ctx, release); err == nil {
		return fmt.Errorf("gitlab release %q already exists", release)
	} else if !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("check existing gitlab release %q: %w", release, err)
	}

	for _, a := range assets {
		ct := cmp.Or(a.ContentType, "application/octet-stream")
		if err := g.uploadFile(ctx, release, a.Name, a.Path, ct); err != nil {
			return err
		}
	}
	if err := g.uploadBytes(ctx, release, manifest.ChecksumsFilename, sumsBytes, "text/plain; charset=utf-8"); err != nil {
		return err
	}
	if notes != "" {
		if err := g.uploadBytes(ctx, release, releaseNotesFilename, []byte(notes), "text/markdown; charset=utf-8"); err != nil {
			return err
		}
	}
	return g.uploadBytes(ctx, release, manifest.Filename, manifestBytes, "application/json")
}

func (g *GitLab) uploadFile(ctx context.Context, release, name, filePath, contentType string) error {
	f, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("open asset %s: %w", filePath, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat asset %s: %w", filePath, err)
	}
	return g.putAsset(ctx, release, name, f, fi.Size(), contentType)
}

func (g *GitLab) uploadBytes(ctx context.Context, release, name string, data []byte, contentType string) error {
	return g.putAsset(ctx, release, name, bytes.NewReader(data), int64(len(data)), contentType)
}

func (g *GitLab) putAsset(ctx context.Context, release, name string, body io.Reader, size int64, contentType string) error {
	rawURL := g.AssetURL(release, name)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, rawURL, body)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", contentType)
	g.setAuth(req)

	resp, err := g.authClient(g.baseURL()).Do(req)
	if err != nil {
		return fmt.Errorf("upload gitlab asset %s: %w", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return readHTTPError("upload gitlab asset "+name, resp)
	}
	return nil
}
