# prebuilt

Declarative builder, umbrella-release publisher, and zero-dependency Go fetch
client for prebuilt kernels, initramfs images, and other binary artifacts.

## Overview

- **Checked-in specs (`artifacts/`):** Each artifact lives in its own directory
  using Go `os_arch` naming (for example `artifacts/kernel/linux_arm64/`), with
  an `artifact.yaml` pinning its exact upstream commit SHA (or tarball SHA-256),
  pinned `@sha256` toolchain container image, and checked-in configs/scripts.
- **Smart rebuild skipping (umbrella releases + copy-forward promote):** Every
  release tag (e.g. `v2026.12.11`) computes an offline `BuildKey` per artifact
  and compares it against the previous release's `manifest.json`.
  - **Dirty artifacts** build in parallel inside `--network=none` containers.
  - **Unchanged artifacts** are **promoted**: downloaded from the previous
    release, verified against their recorded `sha256`, and re-uploaded into the
    new release so every release is self-contained and old releases can be
    deleted safely. (Use `--promote=reference` for quota-limited stores.)
- **Zero-dependency consumer module:** The root module
  `github.com/u-root/prebuilt` (`manifest/` and `fetch/`) uses only the Go
  standard library. The builder CLI lives in a separate nested module
  (`builder/go.mod`) so consumers pull zero transitive dependencies.
- **Forge-agnostic:** Reads use static HTTPS release download URLs (GitHub,
  GitLab, generic HTTP servers, or local directories), avoiding GitHub's
  unauthenticated REST API rate limit. Publishers implement `store.Publisher`
  (`localfs` and pure-stdlib `github` in Phase 1).

## Repository Layout

```text
.
├── go.mod                   # Zero-dependency root module (manifest/ + fetch/)
├── manifest/                # manifest.json (schema v1) & SHA256SUMS
├── fetch/                   # Pure-stdlib consumer library + CAS cache
├── builder/                 # Nested module: CLI + builder engine
│   ├── cmd/prebuilt/        # verify, plan, build, publish, fetch
│   └── pkg/
│       ├── spec/            # artifact.yaml loader & offline BuildKey
│       ├── source/          # Pinned git & HTTP tarball fetcher
│       ├── runner/          # ContainerRunner (--network=none) & LocalRunner
│       ├── builder/         # Builder interface: linux, uroot, exec + .tar.gz
│       ├── store/           # Reader/Publisher: localfs, github + release notes
│       └── engine/          # Plan, build, promote, publish orchestration
├── toolchains/              # Containerfiles pushed to GHCR and pinned by @sha256
├── artifacts/               # Checked-in artifact configs
└── .github/workflows/       # pr.yml, release.yml, toolchains.yml
```

## Go Consumer Usage (`github.com/u-root/prebuilt/fetch`)

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/u-root/prebuilt/fetch"
)

func main() {
	client := fetch.New(
		fetch.GitHub("u-root", "prebuilt"),
		// Also: fetch.GitLab(baseURL, projectID, pkgName),
		//       fetch.URL(baseURL),
		//       fetch.LocalDir(dir)
	)

	res, err := client.Fetch(context.Background(), "kernel/linux_arm64", "latest")
	if err != nil {
		log.Fatal(err)
	}
	imagePath, err := res.File("Image")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(imagePath)
}
```

Non-Go callers can invoke the CLI or parse `manifest.json` directly:

```sh
cd builder && go run ./cmd/prebuilt fetch --file Image kernel/linux_arm64@latest
```

## Local Development & Verification

Run both test suites and validate all checked-in specs:

```sh
go test -race ./...
(cd builder && go test -race ./...)
(cd builder && go run ./cmd/prebuilt verify --dir ../artifacts)
```

Preview a local plan against an empty local store:

```sh
(cd builder && go run ./cmd/prebuilt plan \
  --dir ../artifacts --store localfs --local-dir /tmp/prebuilt-local --local)
```

## First-Time GitHub Setup

1. Run `.github/workflows/toolchains.yml` (via `workflow_dispatch` or push to
   `main`) to build and push `ghcr.io/<owner>/prebuilt-linux` and
   `ghcr.io/<owner>/prebuilt-go` (make the GHCR packages public if external fork
   PRs should also run containerized `build-touched` checks).
2. Copy the `@sha256:...` digests printed in the workflow summary into the
   `toolchain:` field of each `artifacts/*/*/artifact.yaml`.
3. Tag a release (for example `git tag v0.1.0 && git push origin v0.1.0`) to
   trigger `.github/workflows/release.yml`.
