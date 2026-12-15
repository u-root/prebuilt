package source

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
)

// ResolvedRef is the upstream ref and commit SHA resolved for a source.track
// specification.
type ResolvedRef struct {
	Ref    string
	Commit string
}

// ResolveTrack resolves track against repoURL using git ls-remote.
//
// Supported track forms:
//   - "branch:<name>": resolves refs/heads/<name> to its head commit SHA.
//   - "<tag-glob>": resolves the highest version-sorted tag matching
//     refs/tags/<tag-glob> (e.g. "v6.12.*", "v0.16.*", "release/14.*"),
//     preferring peeled commit SHAs (^{}) for annotated tags. Common
//     pre-release suffixes (-rc, -alpha, -beta, -pre, -dev) are skipped unless
//     track itself includes one, while patch suffixes like -p5 are allowed.
func ResolveTrack(ctx context.Context, repoURL, track string) (ResolvedRef, error) {
	if repoURL == "" {
		return ResolvedRef{}, fmt.Errorf("resolve track: git repository URL is empty")
	}
	if strings.HasPrefix(repoURL, "-") || strings.HasPrefix(strings.ToLower(repoURL), "ext::") {
		return ResolvedRef{}, fmt.Errorf("resolve track: invalid git repository URL %q", repoURL)
	}
	track = strings.TrimSpace(track)
	if track == "" || strings.HasPrefix(track, "-") {
		return ResolvedRef{}, fmt.Errorf("resolve track: invalid track %q", track)
	}

	if branch, ok := strings.CutPrefix(track, "branch:"); ok {
		branch = strings.TrimSpace(branch)
		if branch == "" || strings.HasPrefix(branch, "-") {
			return ResolvedRef{}, fmt.Errorf("resolve track: invalid branch name in %q", track)
		}
		return resolveBranch(ctx, repoURL, branch)
	}
	return resolveTag(ctx, repoURL, track)
}

func resolveBranch(ctx context.Context, repoURL, branch string) (ResolvedRef, error) {
	refName := "refs/heads/" + branch
	out, err := gitOutput(ctx, "", "ls-remote", "--heads", "--", repoURL, refName)
	if err != nil {
		return ResolvedRef{}, fmt.Errorf("resolve branch %q from %s: %w", branch, repoURL, err)
	}
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == refName {
			return ResolvedRef{Ref: branch, Commit: fields[0]}, nil
		}
	}
	return ResolvedRef{}, fmt.Errorf("branch %q not found in %s", branch, repoURL)
}

func resolveTag(ctx context.Context, repoURL, pattern string) (ResolvedRef, error) {
	if _, err := path.Match(pattern, ""); err != nil {
		return ResolvedRef{}, fmt.Errorf("invalid tag track pattern %q: %w", pattern, err)
	}
	// Pass both the pattern and pattern^{} so annotated tags include their
	// peeled commit SHAs.
	out, err := gitOutput(ctx, "", "ls-remote", "--tags", "--", repoURL, "refs/tags/"+pattern, "refs/tags/"+pattern+"^{}")
	if err != nil {
		return ResolvedRef{}, fmt.Errorf("resolve tag %q from %s: %w", pattern, repoURL, err)
	}

	allowPrerelease := isPrereleaseTag(pattern)
	// Map tag name -> commit SHA, preferring peeled (^{}) entries over raw
	// annotated tag object SHAs.
	commits := make(map[string]string)
	peeled := make(map[string]bool)

	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		sha, fullRef := fields[0], fields[1]
		tag, ok := strings.CutPrefix(fullRef, "refs/tags/")
		if !ok {
			continue
		}
		tag, isPeeled := strings.CutSuffix(tag, "^{}")
		matched, err := path.Match(pattern, tag)
		if err != nil || !matched {
			continue
		}
		if !allowPrerelease && isPrereleaseTag(tag) {
			continue
		}
		if isPeeled || !peeled[tag] {
			commits[tag] = sha
			if isPeeled {
				peeled[tag] = true
			}
		}
	}

	if len(commits) == 0 {
		return ResolvedRef{}, fmt.Errorf("no tags matching %q found in %s", pattern, repoURL)
	}

	tags := slices.SortedFunc(maps.Keys(commits), compareVersionStrings)
	best := tags[len(tags)-1]
	return ResolvedRef{Ref: best, Commit: commits[best]}, nil
}

// isPrereleaseTag reports whether tag carries a common pre-release suffix
// (such as -rc1, -alpha, -beta, -pre, -dev) while allowing security patch
// suffixes like FreeBSD's -p5.
func isPrereleaseTag(tag string) bool {
	lower := strings.ToLower(tag)
	for _, marker := range []string{"-rc", "-alpha", "-beta", "-pre", "-dev"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// compareVersionStrings compares two version-like strings using natural
// numeric ordering for digit runs (so "v6.12.121" > "v6.12.9"), with a
// deterministic lexical tie-breaker for numerically equal strings (e.g.
// "v1.01" vs "v1.1").
func compareVersionStrings(a, b string) int {
	origA, origB := a, b
	for len(a) > 0 && len(b) > 0 {
		aDigit := isASCIIDigit(a[0])
		bDigit := isASCIIDigit(b[0])
		if aDigit && bDigit {
			aNum, aRest := takeDigits(a)
			bNum, bRest := takeDigits(b)
			if c := compareNumericStrings(aNum, bNum); c != 0 {
				return c
			}
			a, b = aRest, bRest
			continue
		}
		if c := cmp.Compare(a[0], b[0]); c != 0 {
			return c
		}
		a, b = a[1:], b[1:]
	}
	if c := cmp.Compare(len(a), len(b)); c != 0 {
		return c
	}
	return strings.Compare(origA, origB)
}

func isASCIIDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

func takeDigits(s string) (digits, rest string) {
	i := 0
	for i < len(s) && isASCIIDigit(s[i]) {
		i++
	}
	return s[:i], s[i:]
}

func compareNumericStrings(a, b string) int {
	aTrim := strings.TrimLeft(a, "0")
	bTrim := strings.TrimLeft(b, "0")
	if c := cmp.Compare(len(aTrim), len(bTrim)); c != 0 {
		return c
	}
	return strings.Compare(aTrim, bTrim)
}
