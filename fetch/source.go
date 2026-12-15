// Package fetch downloads, verifies, caches, and extracts prebuilt artifacts
// using only the Go standard library.
package fetch

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/u-root/prebuilt/manifest"
)

// Source resolves release tags to manifest locations.
type Source interface {
	// ManifestURL returns the HTTPS/HTTP URL (or local path for LocalDir)
	// for a release's manifest.json.
	ManifestURL(release string) (string, error)
}

// sourceOpener is implemented by local filesystem sources so Client can open
// manifests and blobs without embedding localfs conventions into HTTP logic.
type sourceOpener interface {
	Source
	openManifest(release string) (io.ReadCloser, error)
	openAsset(resolvedRelease string, art manifest.Artifact) (io.ReadCloser, error)
}

type githubSource struct {
	baseURL string
	owner   string
	repo    string
}

// GitHub returns a Source backed by GitHub Releases static CDN download URLs
// for public repositories, avoiding the 60 req/hr unauthenticated REST API cap.
func GitHub(owner, repo string) Source {
	return GitHubEnterprise("https://github.com", owner, repo)
}

// GitHubEnterprise returns a Source for a custom GitHub host (static release
// download route).
func GitHubEnterprise(baseURL, owner, repo string) Source {
	return githubSource{
		baseURL: strings.TrimRight(baseURL, "/"),
		owner:   owner,
		repo:    repo,
	}
}

func (g githubSource) ManifestURL(release string) (string, error) {
	if g.owner == "" || g.repo == "" {
		return "", fmt.Errorf("github source requires non-empty owner and repo")
	}
	owner := url.PathEscape(g.owner)
	repo := url.PathEscape(g.repo)
	if release == "latest" {
		return fmt.Sprintf("%s/%s/%s/releases/latest/download/%s",
			g.baseURL, owner, repo, manifest.Filename), nil
	}
	if err := manifest.ValidateRelease(release); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s/%s/%s/releases/download/%s/%s",
		g.baseURL, owner, repo, url.PathEscape(release), manifest.Filename), nil
}

type gitlabSource struct {
	baseURL   string
	projectID string
	pkgName   string
}

// GitLab returns a Source backed by the GitLab Generic Package Registry static
// download route. projectID may be a numeric project ID or a raw project path
// (e.g. "u-root/prebuilt"), which is URL-escaped automatically.
func GitLab(baseURL, projectID, pkgName string) Source {
	if baseURL == "" {
		baseURL = "https://gitlab.com"
	}
	return gitlabSource{
		baseURL:   strings.TrimRight(baseURL, "/"),
		projectID: projectID,
		pkgName:   pkgName,
	}
}

func (g gitlabSource) ManifestURL(release string) (string, error) {
	if g.projectID == "" || g.pkgName == "" {
		return "", fmt.Errorf("gitlab source requires non-empty projectID and pkgName")
	}
	if err := manifest.ValidateRelease(release); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s/api/v4/projects/%s/packages/generic/%s/%s/%s",
		g.baseURL,
		url.PathEscape(g.projectID),
		url.PathEscape(g.pkgName),
		url.PathEscape(release),
		manifest.Filename,
	), nil
}

type urlSource struct {
	baseURL string
}

// URL returns a Source serving releases from {baseURL}/{release}/manifest.json.
func URL(baseURL string) Source {
	return urlSource{baseURL: strings.TrimRight(baseURL, "/")}
}

func (u urlSource) ManifestURL(release string) (string, error) {
	if u.baseURL == "" {
		return "", fmt.Errorf("url source requires a non-empty base URL")
	}
	if release != "latest" {
		if err := manifest.ValidateRelease(release); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("%s/%s/%s", u.baseURL, url.PathEscape(release), manifest.Filename), nil
}

type localDirSource struct {
	dir string
}

// LocalDir returns a Source reading releases directly from a local directory
// formatted by the localfs publisher (<dir>/<release>/manifest.json).
func LocalDir(dir string) Source {
	return localDirSource{dir: filepath.Clean(dir)}
}

func (l localDirSource) ManifestURL(release string) (string, error) {
	resolved, err := l.resolveRelease(release)
	if err != nil {
		return "", err
	}
	return filepath.Join(l.dir, resolved, manifest.Filename), nil
}

func (l localDirSource) resolveRelease(release string) (string, error) {
	if release != "latest" {
		if err := manifest.ValidateRelease(release); err != nil {
			return "", err
		}
		return release, nil
	}
	data, err := os.ReadFile(filepath.Join(l.dir, "latest"))
	if err != nil {
		return "", fmt.Errorf("read local latest pointer: %w", err)
	}
	target := strings.TrimSpace(string(data))
	if err := manifest.ValidateRelease(target); err != nil {
		return "", fmt.Errorf("invalid local latest pointer: %w", err)
	}
	return target, nil
}

func (l localDirSource) openManifest(release string) (io.ReadCloser, error) {
	p, err := l.ManifestURL(release)
	if err != nil {
		return nil, err
	}
	return os.Open(p)
}

func (l localDirSource) openAsset(resolvedRelease string, art manifest.Artifact) (io.ReadCloser, error) {
	root, err := os.OpenRoot(l.dir)
	if err != nil {
		return nil, fmt.Errorf("open local store %s: %w", l.dir, err)
	}
	defer root.Close()

	var candidates []string
	addCandidate := func(rel string) {
		if !slices.Contains(candidates, rel) {
			candidates = append(candidates, rel)
		}
	}
	if !strings.Contains(art.URL, "://") {
		if relURL := filepath.Clean(filepath.FromSlash(art.URL)); filepath.IsLocal(relURL) && relURL != "." {
			addCandidate(relURL)
		}
	}
	addCandidate(filepath.Join(resolvedRelease, art.AssetName))
	if art.BuiltInRelease != "" && art.BuiltInRelease != resolvedRelease {
		addCandidate(filepath.Join(art.BuiltInRelease, art.AssetName))
	}

	var lastErr error
	for _, rel := range candidates {
		f, err := root.Open(rel)
		if err == nil {
			return f, nil
		}
		lastErr = fmt.Errorf("open local asset %s: %w", filepath.Join(l.dir, rel), err)
		if !errors.Is(err, os.ErrNotExist) {
			return nil, lastErr
		}
	}
	return nil, lastErr
}
