package lifecycle

import (
	"context"
	"fmt"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// PruneSkip explains why one title was examined but not marked Stale. Skips
// are the common case by design: recycling is opt-in and conservative.
type PruneSkip struct {
	TMDBID int64          `json:"tmdb_id"`
	State  registry.State `json:"state"`
	Reason string         `json:"reason"`
}

// PruneReport is the full outcome of one prune pass. Prune itself returns only
// the Marked steps, but the extra fields are what make an
// empty result explainable instead of mysterious.
type PruneReport struct {
	Enabled bool        `json:"enabled"`
	Scanned int         `json:"scanned"`
	Marked  []Step      `json:"marked,omitempty"`
	Skipped []PruneSkip `json:"skipped,omitempty"`
	Note    string      `json:"note,omitempty"`
}

// Prune marks eligible titles Stale and returns the performed steps. It is deliberately toothless
// by default: with lifecycle.prune.enabled=false (the shipped configuration) it touches nothing.
// Only artifact.kind == "mp4" is eligible — strm files and cloud-drive mounts do not consume
// local disk, so §5.1 excludes them. This function never deletes a file; Pruned is a state mark
// and physical cleanup is a separate decision.
func (e *Engine) Prune(ctx context.Context) ([]Step, error) {
	report, err := e.PruneReport(ctx)
	if err != nil {
		return nil, err
	}
	if report == nil {
		return nil, nil
	}
	return report.Marked, nil
}

// PruneReport runs one prune pass and returns the reasoning and steps. The
// rule-driven scan intentionally considers only Watching titles.
func (e *Engine) PruneReport(ctx context.Context) (*PruneReport, error) {
	report := &PruneReport{Enabled: e.pruneEnabled()}
	if !report.Enabled {
		report.Note = "lifecycle.prune.enabled=false: nothing was scanned, no state changed"
		return report, nil
	}
	if e == nil || e.store == nil {
		return report, ErrNoStore
	}
	if e.rules == nil {
		return report, ErrNoRules
	}
	if e.userStates == nil {
		// Pruning without synced favorites/progress could delete exactly the
		// content the user loves. Refuse rather than guess.
		return report, ErrNoUserState
	}
	if e.artifacts == nil {
		return report, ErrNoArtifactStore
	}

	titles, err := e.store.ListTitlesByState(ctx, registry.StateWatching, 0)
	if err != nil {
		return report, fmt.Errorf("prune: list Watching titles: %w", err)
	}

	for _, title := range titles {
		report.Scanned++

		user, found, err := e.userStates.GetUserState(ctx, title.TMDBID)
		if err != nil {
			return report, fmt.Errorf("prune: read user_state for title %d: %w", title.TMDBID, err)
		}
		if !found || (user.Favorited == nil && user.WatchedTo == nil && user.LastSeen == nil) {
			report.Skipped = append(report.Skipped, PruneSkip{
				TMDBID: title.TMDBID,
				State:  title.State,
				Reason: "no synced user_state: conservatively kept (a favorite/progress may be unknown)",
			})
			continue
		}

		artifacts, err := e.artifacts.ListArtifactsByTitle(ctx, title.TMDBID)
		if err != nil {
			return report, fmt.Errorf("prune: list artifacts of title %d: %w", title.TMDBID, err)
		}

		matchedArtifact := ""
		for i := range artifacts {
			artifact := artifacts[i]
			// ShouldPrune already rejects non-mp4, but checking here keeps the
			// skip reason accurate and makes the rule visible to readers.
			if artifact.Kind == nil || !strings.EqualFold(strings.TrimSpace(*artifact.Kind), "mp4") {
				continue
			}
			if e.rules.ShouldPrune(&artifact, &user) {
				matchedArtifact = derefString(artifact.Path)
				break
			}
		}
		if matchedArtifact == "" {
			report.Skipped = append(report.Skipped, PruneSkip{
				TMDBID: title.TMDBID,
				State:  title.State,
				Reason: "no mp4 artifact matched a lifecycle.prune rule",
			})
			continue
		}

		step := e.transition(ctx, &title, registry.StateStale, ActionPrune,
			fmt.Sprintf("prune rule matched mp4 artifact %s (state mark only; file kept)", matchedArtifact))
		if step.Err != nil {
			report.Skipped = append(report.Skipped, PruneSkip{
				TMDBID: title.TMDBID,
				State:  title.State,
				Reason: step.Err.Error(),
			})
			continue
		}
		report.Marked = append(report.Marked, *step)
	}

	report.Note = fmt.Sprintf(
		"scanned=%d marked=%d skipped=%d; this scan considers only Watching titles; "+
			"only kind=mp4 is eligible and no file is deleted",
		report.Scanned, len(report.Marked), len(report.Skipped))
	return report, nil
}

// shouldStale answers "does a configured prune rule want this title gone?" — shared by
// Watching → Stale and by Prune, so both paths agree. With pruning disabled it returns false
// immediately.
func (e *Engine) shouldStale(ctx context.Context, title *registry.Title, user *registry.UserState) (bool, string, error) {
	if !e.pruneEnabled() {
		return false, "lifecycle.prune.enabled=false", nil
	}
	if e.artifacts == nil {
		return false, "", ErrNoArtifactStore
	}
	artifacts, err := e.artifacts.ListArtifactsByTitle(ctx, title.TMDBID)
	if err != nil {
		return false, "", fmt.Errorf("list artifacts of title %d: %w", title.TMDBID, err)
	}
	for i := range artifacts {
		artifact := artifacts[i]
		if artifact.Kind == nil || !strings.EqualFold(strings.TrimSpace(*artifact.Kind), "mp4") {
			continue
		}
		if e.rules.ShouldPrune(&artifact, user) {
			return true, fmt.Sprintf("lifecycle.prune rule matched mp4 artifact %s", derefString(artifact.Path)), nil
		}
	}
	return false, "no mp4 artifact matched a lifecycle.prune rule", nil
}

func derefString(value *string) string {
	if value == nil {
		return "<nil>"
	}
	return *value
}
