package fetch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/u-root/prebuilt/manifest"
)

const maxManifestBytes = 16 << 20 // 16 MiB

// Client fetches, verifies, caches, and extracts prebuilt artifacts.
type Client struct {
	source     Source
	cacheDir   string
	httpClient *http.Client
	token      string
}

// Option configures a Client.
type Option func(*Client)

// WithCacheDir overrides the default cache directory
// ($XDG_CACHE_HOME/prebuilt or os.UserCacheDir()/prebuilt).
func WithCacheDir(dir string) Option {
	return func(c *Client) { c.cacheDir = dir }
}

// WithHTTPClient sets a custom HTTP client for remote downloads. A nil client
// is ignored.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) {
		if hc != nil {
			c.httpClient = hc
		}
	}
}

// WithBearerToken attaches an Authorization: Bearer header to requests strictly
// matching the source's manifest origin (scheme + host + port), stripping it on
// any cross-origin or scheme-downgrade redirect. Intended for private HTTP and
// GitLab Generic Package Registry servers (GitHub Releases CDN download URLs
// only serve public repositories).
func WithBearerToken(token string) Option {
	return func(c *Client) { c.token = token }
}

// New constructs a Client reading from src.
func New(src Source, opts ...Option) *Client {
	c := &Client{
		source:     src,
		httpClient: http.DefaultClient,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// FetchOption customizes an individual Fetch call.
type FetchOption func(*fetchConfig)

type fetchConfig struct {
	expectedSHA256 string
}

// WithExpectedSHA256 requires the fetched artifact archive to match hexDigest
// (64 lowercase hex characters) before trusting cache or download contents.
func WithExpectedSHA256(hexDigest string) FetchOption {
	return func(cfg *fetchConfig) { cfg.expectedSHA256 = hexDigest }
}

// Result holds local absolute paths and metadata for a fetched artifact.
type Result struct {
	Artifact    manifest.Artifact
	ArchivePath string
	Dir         string
}

// File returns the verified absolute path of a file inside Result.Dir.
func (r *Result) File(relPath string) (string, error) {
	cleaned, err := cleanRelPath(relPath)
	if err != nil || cleaned == "." {
		return "", fmt.Errorf("invalid relative file path %q", relPath)
	}
	p := filepath.Join(r.Dir, filepath.FromSlash(cleaned))
	if _, err := os.Stat(p); err != nil {
		return "", err
	}
	return p, nil
}

// Manifest downloads and validates manifest.json for release.
func (c *Client) Manifest(ctx context.Context, release string) (*manifest.Manifest, error) {
	if c.source == nil {
		return nil, fmt.Errorf("fetch client has nil source")
	}
	rc, err := c.openManifest(ctx, release)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	m, err := manifest.Read(io.LimitReader(rc, maxManifestBytes))
	if err != nil {
		return nil, err
	}
	if release != "latest" && m.Release != release {
		return nil, fmt.Errorf("manifest release %q does not match requested %q", m.Release, release)
	}
	return m, nil
}

func (c *Client) openManifest(ctx context.Context, release string) (io.ReadCloser, error) {
	if opener, ok := c.source.(sourceOpener); ok {
		return opener.openManifest(release)
	}
	u, err := c.source.ManifestURL(release)
	if err != nil {
		return nil, err
	}
	rc, err := c.httpGet(ctx, u, u)
	if err != nil {
		return nil, fmt.Errorf("fetch manifest %s: %w", u, err)
	}
	return rc, nil
}

// Fetch resolves artifactID in release, verifies its SHA-256 digest, caches
// and extracts the .tar.gz archive locally, and returns local file paths.
func (c *Client) Fetch(ctx context.Context, artifactID, release string, opts ...FetchOption) (*Result, error) {
	if err := manifest.ValidateID(artifactID); err != nil {
		return nil, err
	}
	var cfg fetchConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.expectedSHA256 != "" {
		if err := manifest.ValidateSHA256(cfg.expectedSHA256); err != nil {
			return nil, err
		}
	}

	m, err := c.Manifest(ctx, release)
	if err != nil {
		return nil, err
	}
	art, ok := m.Artifacts[artifactID]
	if !ok {
		return nil, fmt.Errorf("artifact %q not found in release %q", artifactID, m.Release)
	}
	if cfg.expectedSHA256 != "" && art.SHA256 != cfg.expectedSHA256 {
		return nil, fmt.Errorf("artifact %q sha256 %s does not match expected %s",
			artifactID, art.SHA256, cfg.expectedSHA256)
	}

	cas, err := newCache(c.cacheDir)
	if err != nil {
		return nil, err
	}

	err = cas.withLock(art.SHA256, func() error {
		if !verifyExistingFile(cas.blobPath(art.SHA256), art.SHA256) {
			rc, err := c.openAsset(ctx, m.Release, art)
			if err != nil {
				return err
			}
			defer rc.Close()
			if err := cas.storeBlob(art.SHA256, art.Size, rc); err != nil {
				return err
			}
		}
		return cas.ensureExtracted(art.SHA256)
	})
	if err != nil {
		return nil, err
	}

	return &Result{
		Artifact:    art,
		ArchivePath: cas.blobPath(art.SHA256),
		Dir:         cas.extractPath(art.SHA256),
	}, nil
}

func (c *Client) openAsset(ctx context.Context, resolvedRelease string, art manifest.Artifact) (io.ReadCloser, error) {
	if opener, ok := c.source.(sourceOpener); ok {
		return opener.openAsset(resolvedRelease, art)
	}
	parsed, err := url.Parse(art.URL)
	if err != nil {
		return nil, fmt.Errorf("parse artifact url %q: %w", art.URL, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("unsupported artifact url scheme %q", parsed.Scheme)
	}
	manifestURL, err := c.source.ManifestURL(resolvedRelease)
	if err != nil {
		return nil, err
	}
	return c.httpGet(ctx, art.URL, manifestURL)
}

func (c *Client) httpGet(ctx context.Context, targetURL, authOriginURL string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	hc := c.httpClient
	if c.token != "" && sameOrigin(targetURL, authOriginURL) {
		req.Header.Set("Authorization", "Bearer "+c.token)
		// Clone the client so redirects to another scheme, host, or
		// port never leak the Bearer token.
		cloned := *c.httpClient
		prevCheck := c.httpClient.CheckRedirect
		cloned.CheckRedirect = func(r *http.Request, via []*http.Request) error {
			if !sameOrigin(r.URL.String(), authOriginURL) {
				r.Header.Del("Authorization")
			}
			if prevCheck != nil {
				return prevCheck(r, via)
			}
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			return nil
		}
		hc = &cloned
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("GET %s: unexpected HTTP %d", targetURL, resp.StatusCode)
	}
	return resp.Body, nil
}

func sameOrigin(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

func verifyExistingFile(filePath, wantSHA string) bool {
	f, err := os.Open(filePath)
	if err != nil {
		return false
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false
	}
	return hex.EncodeToString(h.Sum(nil)) == wantSHA
}
