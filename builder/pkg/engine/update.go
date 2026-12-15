package engine

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/u-root/prebuilt/builder/pkg/source"
	"github.com/u-root/prebuilt/builder/pkg/spec"
)

// UpdateAction describes the outcome of checking a single artifact's track pin.
type UpdateAction string

const (
	ActionUpdated   UpdateAction = "updated"
	ActionUnchanged UpdateAction = "unchanged"
	ActionSkipped   UpdateAction = "skipped"
)

// UpdateOptions controls Engine.Update.
type UpdateOptions struct {
	SpecsDir  string
	DryRun    bool
	FilterIDs []string
}

// UpdateItem is the per-artifact result of Engine.Update.
type UpdateItem struct {
	ID        string       `json:"id"`
	Action    UpdateAction `json:"action"`
	Track     string       `json:"track,omitempty"`
	OldRef    string       `json:"old_ref,omitempty"`
	NewRef    string       `json:"new_ref,omitempty"`
	OldCommit string       `json:"old_commit,omitempty"`
	NewCommit string       `json:"new_commit,omitempty"`
	Reason    string       `json:"reason,omitempty"`
}

// UpdateResult summarizes an Engine.Update run.
type UpdateResult struct {
	DryRun  bool         `json:"dry_run"`
	Updated []string     `json:"updated"`
	Items   []UpdateItem `json:"items"`
}

// Update resolves source.track for tracked git artifacts and updates their
// pinned source.ref and source.commit in artifact.yaml (unless opts.DryRun).
func (e *Engine) Update(ctx context.Context, opts UpdateOptions) (*UpdateResult, error) {
	specs, err := spec.LoadDir(opts.SpecsDir)
	if err != nil {
		return nil, err
	}
	selected := specs
	if len(opts.FilterIDs) > 0 {
		selected, err = filterSpecs(specs, opts.FilterIDs)
		if err != nil {
			return nil, err
		}
	}

	res := &UpdateResult{
		DryRun:  opts.DryRun,
		Updated: []string{},
		Items:   make([]UpdateItem, 0, len(selected)),
	}
	for _, s := range selected {
		if s.Source.Git == "" {
			res.Items = append(res.Items, UpdateItem{
				ID:     s.ID,
				Action: ActionSkipped,
				Reason: "non-git source",
			})
			continue
		}
		if s.Source.Track == "" {
			res.Items = append(res.Items, UpdateItem{
				ID:     s.ID,
				Action: ActionSkipped,
				Reason: "no track configured",
			})
			continue
		}

		resolved, err := source.ResolveTrack(ctx, s.Source.Git, s.Source.Track)
		if err != nil {
			return nil, fmt.Errorf("update %s: %w", s.ID, err)
		}

		item := UpdateItem{
			ID:        s.ID,
			Track:     s.Source.Track,
			OldRef:    s.Source.Ref,
			NewRef:    resolved.Ref,
			OldCommit: s.Source.Commit,
			NewCommit: resolved.Commit,
		}
		if resolved.Commit == s.Source.Commit && resolved.Ref == s.Source.Ref {
			item.Action = ActionUnchanged
			item.Reason = "up to date"
			res.Items = append(res.Items, item)
			continue
		}

		if !opts.DryRun {
			specPath := filepath.Join(s.Dir, spec.Filename)
			if err := spec.UpdateSourcePin(specPath, resolved.Ref, resolved.Commit); err != nil {
				return nil, fmt.Errorf("update %s: %w", s.ID, err)
			}
		}
		item.Action = ActionUpdated
		if opts.DryRun {
			item.Reason = "update available (dry-run)"
		} else {
			item.Reason = "updated pin"
		}
		res.Items = append(res.Items, item)
		res.Updated = append(res.Updated, s.ID)
	}
	return res, nil
}
