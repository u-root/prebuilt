// Command prebuilt verifies, plans, builds, publishes, and fetches declarative
// prebuilt artifacts.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/u-root/prebuilt/builder/pkg/engine"
	"github.com/u-root/prebuilt/builder/pkg/store"
	"github.com/u-root/prebuilt/fetch"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "prebuilt: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printUsage(stderr)
		return fmt.Errorf("missing subcommand")
	}
	var err error
	switch args[0] {
	case "verify":
		err = runVerify(args[1:], stdout, stderr)
	case "plan":
		err = runPlan(ctx, args[1:], stdout, stderr)
	case "build":
		err = runBuild(ctx, args[1:], stdout, stderr)
	case "publish":
		err = runPublish(ctx, args[1:], stdout, stderr)
	case "fetch":
		err = runFetch(ctx, args[1:], stdout, stderr)
	case "update":
		err = runUpdate(ctx, args[1:], stdout, stderr)
	case "-h", "--help", "help":
		printUsage(stdout)
		return nil
	default:
		printUsage(stderr)
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	return err
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage: prebuilt <command> [flags]

Commands:
  verify   Validate all artifact.yaml specs and builder params offline
  plan     Compare checked-in specs against a prior release (build vs. promote)
  build    Build a single artifact into a deterministic .tar.gz + .meta.json
  publish  Assemble newly built + promoted artifacts and publish a release
  fetch    Download, verify, cache, and extract an artifact (<id>@<release>)
  update   Resolve source.track refs and update pinned commits in artifact.yaml`)
}

type verifiedArtifact struct {
	ID        string `json:"id"`
	Builder   string `json:"builder"`
	Toolchain string `json:"toolchain,omitempty"`
}

func runVerify(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", "artifacts", "path to artifacts directory")
	requireToolchain := fs.Bool("require-toolchain", false, "require @sha256-pinned toolchain in every artifact.yaml")
	format := fs.String("format", "text", "output format: text or json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("verify accepts no positional arguments (unexpected %v)", fs.Args())
	}
	if *format != "text" && *format != "json" {
		return fmt.Errorf("unknown --format %q (want text or json)", *format)
	}

	eng := engine.New(nil)
	specs, err := eng.Verify(*dir, *requireToolchain)
	if err != nil {
		return err
	}
	if *format == "json" {
		out := make([]verifiedArtifact, 0, len(specs))
		for _, s := range specs {
			out = append(out, verifiedArtifact{
				ID:        s.ID,
				Builder:   s.Builder,
				Toolchain: s.Toolchain,
			})
		}
		return writeJSON(stdout, out)
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	for _, s := range specs {
		fmt.Fprintf(tw, "OK\t%s\t%s\t%s\n", s.ID, s.Builder, cmp.Or(s.Toolchain, "(local)"))
	}
	return tw.Flush()
}

type storeFlags struct {
	kind          string
	repo          string
	token         string
	gitlabURL     string
	gitlabProject string
	gitlabPackage string
	gitlabToken   string
	localDir      string
}

func addStoreFlags(fs *flag.FlagSet, allowNone bool) *storeFlags {
	sf := &storeFlags{}
	usage := "release store backend: github, gitlab, or localfs"
	if allowNone {
		usage = "release store backend: github, gitlab, localfs, or none"
	}
	fs.StringVar(&sf.kind, "store", "github", usage)
	fs.StringVar(&sf.repo, "repo", os.Getenv("GITHUB_REPOSITORY"), "GitHub owner/repo (for --store=github)")
	fs.StringVar(&sf.token, "github-token", "", "GitHub token (defaults to $GITHUB_TOKEN)")
	fs.StringVar(&sf.gitlabURL, "gitlab-url", os.Getenv("CI_SERVER_URL"), "GitLab base URL (for --store=gitlab, defaults to $CI_SERVER_URL or https://gitlab.com)")
	fs.StringVar(&sf.gitlabProject, "gitlab-project", os.Getenv("CI_PROJECT_ID"), "GitLab project ID or path (for --store=gitlab, defaults to $CI_PROJECT_ID)")
	fs.StringVar(&sf.gitlabPackage, "gitlab-package", "prebuilt", "GitLab generic package name (for --store=gitlab)")
	fs.StringVar(&sf.gitlabToken, "gitlab-token", "", "GitLab token (defaults to $GITLAB_TOKEN, then $CI_JOB_TOKEN)")
	fs.StringVar(&sf.localDir, "local-dir", "", "local release directory (for --store=localfs)")
	return sf
}

func (sf *storeFlags) openReader() (store.Reader, error) {
	if sf.kind == "none" {
		return nil, nil
	}
	return sf.openPublisher()
}

func (sf *storeFlags) openPublisher() (store.Publisher, error) {
	switch sf.kind {
	case "localfs":
		if sf.localDir == "" {
			return nil, fmt.Errorf("--local-dir is required for --store=localfs")
		}
		return store.NewLocalFS(sf.localDir), nil
	case "github":
		owner, repo, err := splitRepo(sf.repo)
		if err != nil {
			return nil, err
		}
		return store.NewGitHub(owner, repo, cmp.Or(sf.token, os.Getenv("GITHUB_TOKEN"))), nil
	case "gitlab":
		if sf.gitlabProject == "" {
			return nil, fmt.Errorf("--gitlab-project is required for --store=gitlab")
		}
		tok := cmp.Or(sf.gitlabToken, os.Getenv("GITLAB_TOKEN"))
		gl := store.NewGitLab(sf.gitlabURL, sf.gitlabProject, sf.gitlabPackage, tok)
		if tok == "" {
			if jobTok := os.Getenv("CI_JOB_TOKEN"); jobTok != "" {
				gl.Token = jobTok
				gl.AuthHeader = "JOB-TOKEN"
			}
		}
		return gl, nil
	default:
		return nil, fmt.Errorf("unsupported --store %q", sf.kind)
	}
}

func runPlan(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", "artifacts", "path to artifacts directory")
	base := fs.String("base", "latest", "previous release tag to diff against")
	local := fs.Bool("local", false, "plan using local host runner digest instead of pinned toolchains")
	force := fs.Bool("force", false, "force rebuilding all artifacts even if unchanged")
	format := fs.String("format", "text", "output format: text or json")
	sf := addStoreFlags(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *format != "text" && *format != "json" {
		return fmt.Errorf("unknown --format %q (want text or json)", *format)
	}

	reader, err := sf.openReader()
	if err != nil {
		return err
	}
	eng := engine.New(nil)
	plan, err := eng.Plan(ctx, reader, engine.PlanOptions{
		SpecsDir:    *dir,
		BaseRelease: *base,
		Local:       *local,
		Force:       *force,
		FilterIDs:   fs.Args(),
	})
	if err != nil {
		return err
	}

	if *format == "json" {
		return writeJSON(stdout, plan)
	}
	fmt.Fprintf(stdout, "Base release: %s\n", cmp.Or(plan.BaseRelease, "(none)"))
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	for _, item := range plan.Items {
		keyShort := item.BuildKey
		if len(keyShort) > 19 {
			keyShort = keyShort[:19]
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n",
			strings.ToUpper(string(item.Action)), item.ID, item.Reason, keyShort)
	}
	return tw.Flush()
}

func runBuild(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", "artifacts", "path to artifacts directory")
	id := fs.String("id", "", "artifact ID to build (e.g. kernel/linux_arm64)")
	outDir := fs.String("out", "dist", "directory for output .tar.gz and .meta.json")
	local := fs.Bool("local", false, "run build commands on local host instead of a pinned container")
	runtimeBin := fs.String("runtime", "", "container runtime binary (docker or podman)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	targetID := *id
	switch {
	case targetID != "" && fs.NArg() > 0:
		return fmt.Errorf("build accepts either --id or one positional argument, not both")
	case fs.NArg() > 1:
		return fmt.Errorf("build accepts at most one artifact ID (got %v)", fs.Args())
	case targetID == "" && fs.NArg() == 1:
		targetID = fs.Arg(0)
	case targetID == "":
		return fmt.Errorf("build requires --id <artifact-id>")
	}
	if *local {
		fmt.Fprintf(stderr, "warning: building %s with --local (non-hermetic host toolchain)\n", targetID)
	}

	eng := engine.New(nil)
	eng.ContainerRuntime = *runtimeBin
	meta, err := eng.Build(ctx, engine.BuildOptions{
		SpecsDir: *dir,
		ID:       targetID,
		OutDir:   *outDir,
		Local:    *local,
		Stdout:   stderr,
		Stderr:   stderr,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Built %s -> %s (%d bytes, sha256=%s)\n",
		meta.ID, meta.AssetName, meta.Size, meta.SHA256)
	return nil
}

func runPublish(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("publish", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", "artifacts", "path to artifacts directory")
	builtDir := fs.String("built-dir", "dist", "directory containing built .tar.gz and .meta.json files")
	release := fs.String("release", "", "release tag to publish (e.g. v2026.12.11)")
	commit := fs.String("commit", cmp.Or(os.Getenv("GITHUB_SHA"), os.Getenv("CI_COMMIT_SHA")), "git commit SHA of the prebuilt config repo")
	base := fs.String("base", "latest", "previous release tag to promote unchanged artifacts from")
	promoteStr := fs.String("promote", "copy", "promotion policy: copy or reference")
	local := fs.Bool("local", false, "match --local build keys")
	force := fs.Bool("force", false, "require fresh build outputs for all artifacts")
	sf := addStoreFlags(fs, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("publish accepts no positional arguments (unexpected %v)", fs.Args())
	}
	if *release == "" {
		return fmt.Errorf("publish requires --release <tag>")
	}
	policy, err := engine.ParsePromotePolicy(*promoteStr)
	if err != nil {
		return err
	}
	pub, err := sf.openPublisher()
	if err != nil {
		return err
	}

	eng := engine.New(nil)
	m, err := eng.Publish(ctx, pub, engine.PublishOptions{
		SpecsDir:      *dir,
		BuiltDir:      *builtDir,
		Release:       *release,
		Commit:        *commit,
		BaseRelease:   *base,
		PromotePolicy: policy,
		Local:         *local,
		Force:         *force,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Published %s (%d artifacts)\n", m.Release, len(m.Artifacts))
	return nil
}

func runFetch(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("fetch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	storeKind := fs.String("store", "github", "source backend: github, gitlab, url, or localfs")
	repo := fs.String("repo", "u-root/prebuilt", "GitHub owner/repo (for --store=github)")
	baseURL := fs.String("url", "", "base URL (for --store=url or --store=gitlab)")
	gitlabProject := fs.String("gitlab-project", "", "GitLab project ID (for --store=gitlab)")
	gitlabPackage := fs.String("gitlab-package", "prebuilt", "GitLab generic package name")
	localDir := fs.String("local-dir", "", "local release directory (for --store=localfs)")
	cacheDir := fs.String("cache-dir", "", "override local CAS cache directory")
	token := fs.String("token", "", "optional Bearer token for private HTTP/GitLab servers")
	expectedSHA := fs.String("sha256", "", "optional expected archive SHA-256 hex digest")
	relFile := fs.String("file", "", "optional relative file path inside extracted archive to print")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("fetch expects exactly one argument: <artifact-id>@<release>")
	}
	id, release, ok := strings.Cut(fs.Arg(0), "@")
	if !ok || id == "" || release == "" {
		return fmt.Errorf("argument %q must be formatted as <artifact-id>@<release>", fs.Arg(0))
	}

	var src fetch.Source
	switch *storeKind {
	case "github":
		owner, name, err := splitRepo(*repo)
		if err != nil {
			return err
		}
		src = fetch.GitHub(owner, name)
	case "gitlab":
		src = fetch.GitLab(*baseURL, *gitlabProject, *gitlabPackage)
	case "url":
		src = fetch.URL(*baseURL)
	case "localfs":
		if *localDir == "" {
			return fmt.Errorf("--local-dir is required for --store=localfs")
		}
		src = fetch.LocalDir(*localDir)
	default:
		return fmt.Errorf("unsupported --store %q", *storeKind)
	}

	client := fetch.New(src, fetch.WithCacheDir(*cacheDir), fetch.WithBearerToken(*token))
	res, err := client.Fetch(ctx, id, release, fetch.WithExpectedSHA256(*expectedSHA))
	if err != nil {
		return err
	}
	if *relFile != "" {
		p, err := res.File(*relFile)
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, p)
		return nil
	}
	fmt.Fprintln(stdout, res.Dir)
	return nil
}

func runUpdate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", "artifacts", "path to artifacts directory")
	dryRun := fs.Bool("dry-run", false, "resolve updates without modifying artifact.yaml files")
	format := fs.String("format", "text", "output format: text or json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *format != "text" && *format != "json" {
		return fmt.Errorf("unknown --format %q (want text or json)", *format)
	}

	eng := engine.New(nil)
	res, err := eng.Update(ctx, engine.UpdateOptions{
		SpecsDir:  *dir,
		DryRun:    *dryRun,
		FilterIDs: fs.Args(),
	})
	if err != nil {
		return err
	}
	if *format == "json" {
		return writeJSON(stdout, res)
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	for _, item := range res.Items {
		detail := item.Reason
		if item.Action == engine.ActionUpdated {
			oldShort := shortSHA(item.OldCommit)
			newShort := shortSHA(item.NewCommit)
			detail = fmt.Sprintf("%s (%s) -> %s (%s)", item.OldRef, oldShort, item.NewRef, newShort)
			if res.DryRun {
				detail += " [dry-run]"
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", strings.ToUpper(string(item.Action)), item.ID, detail)
	}
	return tw.Flush()
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func splitRepo(repo string) (string, string, error) {
	owner, name, ok := strings.Cut(strings.TrimSpace(repo), "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", "", errors.New("--repo must be formatted as owner/repo")
	}
	return owner, name, nil
}
