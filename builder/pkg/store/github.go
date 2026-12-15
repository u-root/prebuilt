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
	"time"

	"github.com/u-root/prebuilt/manifest"
)

const (
	defaultGitHubAPIBase      = "https://api.github.com"
	defaultGitHubUploadBase   = "https://uploads.github.com"
	defaultGitHubDownloadBase = "https://github.com"
)

// GitHub is a pure-stdlib GitHub Releases Reader and Publisher.
type GitHub struct {
	Owner           string
	Repo            string
	Token           string
	APIBaseURL      string
	UploadBaseURL   string
	DownloadBaseURL string
	HTTPClient      *http.Client
}

// NewGitHub returns a GitHub store configured for owner/repo. token is optional
// for reading public releases and required for PublishRelease (or private
// repositories).
func NewGitHub(owner, repo, token string) *GitHub {
	return &GitHub{
		Owner:           owner,
		Repo:            repo,
		Token:           token,
		APIBaseURL:      defaultGitHubAPIBase,
		UploadBaseURL:   defaultGitHubUploadBase,
		DownloadBaseURL: defaultGitHubDownloadBase,
		HTTPClient:      http.DefaultClient,
	}
}

func (g *GitHub) apiBase() string {
	return strings.TrimRight(cmp.Or(g.APIBaseURL, defaultGitHubAPIBase), "/")
}

func (g *GitHub) uploadBase() string {
	return strings.TrimRight(cmp.Or(g.UploadBaseURL, defaultGitHubUploadBase), "/")
}

func (g *GitHub) downloadBase() string {
	return strings.TrimRight(cmp.Or(g.DownloadBaseURL, defaultGitHubDownloadBase), "/")
}

func (g *GitHub) client() *http.Client {
	return cmp.Or(g.HTTPClient, http.DefaultClient)
}

// authClient returns an *http.Client that strips Authorization on any redirect
// whose scheme, host, or port differs from authOriginURL (preventing token
// leakage and avoiding HTTP 400 on presigned object-storage redirects).
func (g *GitHub) authClient(authOriginURL string) *http.Client {
	base := g.client()
	if g.Token == "" {
		return base
	}
	return stripAuthOnRedirect(base, authOriginURL, "Authorization")
}

func (g *GitHub) releasesURL(suffix string) string {
	return fmt.Sprintf("%s/repos/%s/%s/releases%s",
		g.apiBase(), url.PathEscape(g.Owner), url.PathEscape(g.Repo), suffix)
}

// AssetURL implements Reader.
func (g *GitHub) AssetURL(release, assetName string) string {
	return fmt.Sprintf("%s/%s/%s/releases/download/%s/%s",
		g.downloadBase(),
		url.PathEscape(g.Owner),
		url.PathEscape(g.Repo),
		url.PathEscape(release),
		url.PathEscape(assetName),
	)
}

type ghRelease struct {
	ID        int64     `json:"id"`
	TagName   string    `json:"tag_name"`
	UploadURL string    `json:"upload_url"`
	Assets    []ghAsset `json:"assets"`
}

type ghAsset struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	URL  string `json:"url"`
}

// GetManifest implements Reader. When Token is empty, it fetches manifest.json
// from GitHub's static CDN download route (avoiding the 60 req/hr API cap).
// When Token is set, it uses the authenticated Releases API so private repos
// also work seamlessly.
func (g *GitHub) GetManifest(ctx context.Context, release string) (*manifest.Manifest, error) {
	if g.Owner == "" || g.Repo == "" {
		return nil, fmt.Errorf("github store requires owner and repo")
	}
	if release != "latest" {
		if err := manifest.ValidateRelease(release); err != nil {
			return nil, err
		}
	}

	var m *manifest.Manifest
	var err error
	if g.Token == "" {
		m, err = g.getManifestCDN(ctx, release)
	} else {
		m, err = g.getManifestAPI(ctx, release)
	}
	if err != nil {
		return nil, err
	}
	if release != "latest" && m.Release != release {
		return nil, fmt.Errorf("manifest release %q does not match requested %q", m.Release, release)
	}
	return m, nil
}

func (g *GitHub) getManifestAPI(ctx context.Context, release string) (*manifest.Manifest, error) {
	var buf bytes.Buffer
	if err := g.downloadReleaseAsset(ctx, release, manifest.Filename, &buf, maxManifestResponseBytes); err != nil {
		return nil, err
	}
	return manifest.Read(&buf)
}

func (g *GitHub) downloadReleaseAsset(ctx context.Context, release, name string, dst io.Writer, maxBytes int64) error {
	rel, err := g.getReleaseAPI(ctx, release)
	if err != nil {
		return err
	}
	for _, a := range rel.Assets {
		if a.Name == name {
			if err := g.downloadAPIAsset(ctx, a.URL, dst, maxBytes); err != nil {
				return fmt.Errorf("download %s: %w", name, err)
			}
			return nil
		}
	}
	return fmt.Errorf("asset %q not found in release %q", name, rel.TagName)
}

func (g *GitHub) getManifestCDN(ctx context.Context, release string) (*manifest.Manifest, error) {
	var u string
	if release == "latest" {
		u = fmt.Sprintf("%s/%s/%s/releases/latest/download/%s",
			g.downloadBase(), url.PathEscape(g.Owner), url.PathEscape(g.Repo), manifest.Filename)
	} else {
		u = g.AssetURL(release, manifest.Filename)
	}
	rc, err := g.httpGet(ctx, u)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return manifest.Read(io.LimitReader(rc, maxManifestResponseBytes))
}

// Download implements Reader.
func (g *GitHub) Download(ctx context.Context, rawURL string, dst io.Writer) error {
	if g.Token != "" {
		if tag, name, ok := g.parseDownloadURL(rawURL); ok {
			return g.downloadReleaseAsset(ctx, tag, name, dst, 0)
		}
	}
	rc, err := g.httpGet(ctx, rawURL)
	if err != nil {
		return err
	}
	defer rc.Close()
	_, err = io.Copy(dst, rc)
	return err
}

func (g *GitHub) httpGet(ctx context.Context, rawURL string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := g.client().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		_ = resp.Body.Close()
		return nil, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("GET %s: unexpected HTTP %d", rawURL, resp.StatusCode)
	}
	return resp.Body, nil
}

func (g *GitHub) parseDownloadURL(rawURL string) (tag, name string, ok bool) {
	prefix := fmt.Sprintf("%s/%s/%s/releases/download/",
		g.downloadBase(), url.PathEscape(g.Owner), url.PathEscape(g.Repo))
	rest, found := strings.CutPrefix(rawURL, prefix)
	if !found {
		return "", "", false
	}
	escTag, escName, found := strings.Cut(rest, "/")
	if !found || escTag == "" || escName == "" || strings.Contains(escName, "/") {
		return "", "", false
	}
	t, err1 := url.PathUnescape(escTag)
	n, err2 := url.PathUnescape(escName)
	if err1 != nil || err2 != nil {
		return "", "", false
	}
	return t, n, true
}

// PublishRelease implements Publisher. It creates a draft GitHub Release,
// uploads all assets plus manifest.json and SHA256SUMS, and then atomically
// marks the release published (draft: false). If any upload fails, the newly
// created draft is deleted to avoid orphaned half-uploaded releases.
func (g *GitHub) PublishRelease(ctx context.Context, release string, m *manifest.Manifest, assets []Asset, notes string) (err error) {
	if g.Owner == "" || g.Repo == "" {
		return fmt.Errorf("github store requires owner and repo")
	}
	if g.Token == "" {
		return fmt.Errorf("github store requires a token to publish releases")
	}
	manifestBytes, sumsBytes, err := preparePublish(release, m, assets)
	if err != nil {
		return err
	}

	existing, lookupErr := g.getReleaseAPI(ctx, release)
	if lookupErr == nil {
		return fmt.Errorf("github release %q already exists (id=%d)", release, existing.ID)
	}
	if !errors.Is(lookupErr, ErrNotFound) {
		return fmt.Errorf("check existing release %q: %w", release, lookupErr)
	}

	payload := map[string]any{
		"tag_name": release,
		"name":     release,
		"body":     notes,
		"draft":    true,
	}
	if m.Commit != "" {
		payload["target_commitish"] = m.Commit
	}
	var draft ghRelease
	if err := g.doAPIJSON(ctx, http.MethodPost, g.releasesURL(""), payload, http.StatusCreated, &draft); err != nil {
		return fmt.Errorf("create draft release: %w", err)
	}
	defer func() {
		if err != nil {
			cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			_ = g.deleteRelease(cleanCtx, draft.ID)
		}
	}()

	uploadEndpoint := g.resolveUploadEndpoint(&draft)
	for _, asset := range assets {
		ct := cmp.Or(asset.ContentType, "application/octet-stream")
		if err := g.uploadAssetFile(ctx, uploadEndpoint, asset.Name, ct, asset.Path); err != nil {
			return fmt.Errorf("upload asset %s: %w", asset.Name, err)
		}
	}
	if err := g.uploadAssetBytes(ctx, uploadEndpoint, manifest.Filename, "application/json", manifestBytes); err != nil {
		return fmt.Errorf("upload %s: %w", manifest.Filename, err)
	}
	if err := g.uploadAssetBytes(ctx, uploadEndpoint, manifest.ChecksumsFilename, "text/plain; charset=utf-8", sumsBytes); err != nil {
		return fmt.Errorf("upload %s: %w", manifest.ChecksumsFilename, err)
	}

	finalize := map[string]any{"draft": false}
	if err := g.doAPIJSON(ctx, http.MethodPatch, g.releasesURL(fmt.Sprintf("/%d", draft.ID)), finalize, http.StatusOK, nil); err != nil {
		return fmt.Errorf("publish draft release: %w", err)
	}
	return nil
}

func (g *GitHub) getReleaseAPI(ctx context.Context, release string) (*ghRelease, error) {
	suffix := "/tags/" + url.PathEscape(release)
	if release == "latest" {
		suffix = "/latest"
	}
	var rel ghRelease
	if err := g.doAPIJSON(ctx, http.MethodGet, g.releasesURL(suffix), nil, http.StatusOK, &rel); err != nil {
		return nil, err
	}
	return &rel, nil
}

func (g *GitHub) deleteRelease(ctx context.Context, releaseID int64) error {
	err := g.doAPIJSON(ctx, http.MethodDelete, g.releasesURL(fmt.Sprintf("/%d", releaseID)), nil, http.StatusNoContent, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

func (g *GitHub) doAPIJSON(ctx context.Context, method, endpoint string, reqBody any, wantStatus int, out any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := g.newAPIRequest(ctx, method, endpoint, bodyReader)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.authClient(g.apiBase()).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound && (method == http.MethodGet || method == http.MethodDelete) {
		return ErrNotFound
	}
	if resp.StatusCode != wantStatus {
		return readHTTPError(method+" "+endpoint, resp)
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}

func (g *GitHub) downloadAPIAsset(ctx context.Context, assetAPIURL string, dst io.Writer, maxBytes int64) error {
	if !sameOrigin(assetAPIURL, g.apiBase()) {
		return fmt.Errorf("asset API URL %q does not match GitHub API origin %q", assetAPIURL, g.apiBase())
	}
	req, err := g.newAPIRequest(ctx, http.MethodGet, assetAPIURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/octet-stream")
	resp, err := g.authClient(g.apiBase()).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return readHTTPError("GET "+assetAPIURL, resp)
	}
	var src io.Reader = resp.Body
	if maxBytes > 0 {
		src = io.LimitReader(resp.Body, maxBytes)
	}
	_, err = io.Copy(dst, src)
	return err
}

func (g *GitHub) resolveUploadEndpoint(rel *ghRelease) string {
	if rel.UploadURL != "" {
		if idx := strings.Index(rel.UploadURL, "{"); idx > 0 {
			return rel.UploadURL[:idx]
		}
		return rel.UploadURL
	}
	return fmt.Sprintf("%s/repos/%s/%s/releases/%d/assets",
		g.uploadBase(), url.PathEscape(g.Owner), url.PathEscape(g.Repo), rel.ID)
}

func (g *GitHub) uploadAssetFile(ctx context.Context, endpoint, name, contentType, filePath string) error {
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	return g.uploadAssetReader(ctx, endpoint, name, contentType, f, info.Size())
}

func (g *GitHub) uploadAssetBytes(ctx context.Context, endpoint, name, contentType string, data []byte) error {
	return g.uploadAssetReader(ctx, endpoint, name, contentType, bytes.NewReader(data), int64(len(data)))
}

func (g *GitHub) uploadAssetReader(ctx context.Context, endpoint, name, contentType string, body io.Reader, size int64) error {
	if !sameOrigin(endpoint, g.uploadBase()) && !sameOrigin(endpoint, g.apiBase()) {
		return fmt.Errorf("upload endpoint %q does not match GitHub upload/API origin", endpoint)
	}
	u := endpoint + "?name=" + url.QueryEscape(name)
	req, err := g.newAPIRequest(ctx, http.MethodPost, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", contentType)
	req.ContentLength = size
	resp, err := g.authClient(endpoint).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return readHTTPError("upload "+name, resp)
	}
	return nil
}

func (g *GitHub) newAPIRequest(ctx context.Context, method, endpoint string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "u-root-prebuilt")
	if g.Token != "" {
		req.Header.Set("Authorization", "Bearer "+g.Token)
	}
	return req, nil
}
