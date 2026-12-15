// Package store defines storage backends for reading previous release manifests
// and publishing new umbrella releases (localfs, GitHub Releases, GitLab
// Generic Package Registry).
package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/u-root/prebuilt/manifest"
)

const maxManifestResponseBytes = 16 << 20 // 16 MiB

// ErrNotFound is returned by Reader.GetManifest when a release does not exist
// yet (for example, before the first release is published).
var ErrNotFound = errors.New("release not found")

const releaseNotesFilename = "RELEASE_NOTES.md"

// Asset describes a local file to attach to a release.
type Asset struct {
	Name        string
	Path        string
	ContentType string
}

// Reader reads previous release manifests and downloads blobs for promotion.
type Reader interface {
	// GetManifest fetches manifest.json for release (or "latest"). Returns
	// ErrNotFound if no such release exists.
	GetManifest(ctx context.Context, release string) (*manifest.Manifest, error)
	// Download streams the artifact blob at rawURL into dst.
	Download(ctx context.Context, rawURL string, dst io.Writer) error
	// AssetURL returns the canonical public download URL (or store-relative
	// path) for assetName inside release.
	AssetURL(release, assetName string) string
}

// Publisher reads previous releases and publishes new umbrella releases.
type Publisher interface {
	Reader
	// PublishRelease publishes release with manifest m, its generated
	// SHA256SUMS, all provided assets, and Markdown release notes.
	PublishRelease(ctx context.Context, release string, m *manifest.Manifest, assets []Asset, notes string) error
}

// preparePublish validates release, manifest m, and all asset names (rejecting
// duplicates and reserved release-metadata filenames), then encodes
// manifest.json and SHA256SUMS before any remote or local writes occur.
func preparePublish(release string, m *manifest.Manifest, assets []Asset) (manifestBytes, sumsBytes []byte, err error) {
	if err := manifest.ValidateRelease(release); err != nil {
		return nil, nil, err
	}
	if m == nil {
		return nil, nil, fmt.Errorf("manifest must not be nil")
	}
	if m.Release != release {
		return nil, nil, fmt.Errorf("manifest release %q does not match target release %q", m.Release, release)
	}
	seen := make(map[string]bool, len(assets))
	for _, a := range assets {
		if err := manifest.ValidateAssetName(a.Name); err != nil {
			return nil, nil, err
		}
		switch a.Name {
		case manifest.Filename, manifest.ChecksumsFilename, releaseNotesFilename:
			return nil, nil, fmt.Errorf("asset name %q collides with reserved release metadata", a.Name)
		}
		if seen[a.Name] {
			return nil, nil, fmt.Errorf("duplicate asset name %q", a.Name)
		}
		seen[a.Name] = true
	}
	var manifestBuf bytes.Buffer
	if err := manifest.Write(&manifestBuf, m); err != nil {
		return nil, nil, fmt.Errorf("invalid manifest: %w", err)
	}
	var sumsBuf bytes.Buffer
	if err := manifest.WriteSHA256SUMS(&sumsBuf, m); err != nil {
		return nil, nil, err
	}
	return manifestBuf.Bytes(), sumsBuf.Bytes(), nil
}

// stripAuthOnRedirect returns a shallow copy of base whose CheckRedirect
// deletes headers on any redirect whose scheme, host, or port differs from
// authOriginURL.
func stripAuthOnRedirect(base *http.Client, authOriginURL string, headers ...string) *http.Client {
	cloned := *base
	prevCheck := base.CheckRedirect
	cloned.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if !sameOrigin(r.URL.String(), authOriginURL) {
			for _, h := range headers {
				if h != "" {
					r.Header.Del(h)
				}
			}
		}
		if prevCheck != nil {
			return prevCheck(r, via)
		}
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		return nil
	}
	return &cloned
}

func sameOrigin(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

func readHTTPError(action string, resp *http.Response) error {
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	trimmed := strings.TrimSpace(string(msg))
	if trimmed != "" {
		return fmt.Errorf("%s: HTTP %d: %s", action, resp.StatusCode, trimmed)
	}
	return fmt.Errorf("%s: HTTP %d", action, resp.StatusCode)
}
