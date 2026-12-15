package store

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/u-root/prebuilt/manifest"
)

// RenderReleaseNotes formats a Markdown release summary table for m.
func RenderReleaseNotes(m *manifest.Manifest) string {
	ids := slices.Sorted(maps.Keys(m.Artifacts))

	var built, promoted int
	var rows strings.Builder
	for _, id := range ids {
		art := m.Artifacts[id]
		status := "built"
		if art.BuiltInRelease != "" && art.BuiltInRelease != m.Release {
			promoted++
			status = fmt.Sprintf("promoted from `%s`", art.BuiltInRelease)
		} else {
			built++
		}
		fmt.Fprintf(&rows, "| `%s` | %s | %s | `%s` | %s |\n",
			id, status, formatSource(art.Source), shortHash(art.SHA256), formatBytes(art.Size))
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "## Prebuilt Release `%s`\n\n", m.Release)
	if m.Commit != "" {
		fmt.Fprintf(&sb, "- **Config commit:** `%s`\n", shortHash(m.Commit))
	}
	fmt.Fprintf(&sb, "- **Artifacts:** %d total (%d built, %d promoted)\n\n", len(ids), built, promoted)
	sb.WriteString("| Artifact | Status | Source | SHA-256 | Size |\n")
	sb.WriteString("| :--- | :--- | :--- | :--- | ---: |\n")
	sb.WriteString(rows.String())
	return sb.String()
}

func formatSource(s manifest.SourceInfo) string {
	switch {
	case s.Commit != "" && s.Ref != "":
		return fmt.Sprintf("`%s` (`%s`)", s.Ref, shortHash(s.Commit))
	case s.Commit != "":
		return fmt.Sprintf("`%s`", shortHash(s.Commit))
	case s.SHA256 != "":
		return fmt.Sprintf("url (`%s`)", shortHash(s.SHA256))
	default:
		return "local"
	}
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

func formatBytes(n int64) string {
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case n >= gib:
		return fmt.Sprintf("%.2f GiB", float64(n)/gib)
	case n >= mib:
		return fmt.Sprintf("%.2f MiB", float64(n)/mib)
	case n >= kib:
		return fmt.Sprintf("%.1f KiB", float64(n)/kib)
	default:
		return fmt.Sprintf("%d B", n)
	}
}
