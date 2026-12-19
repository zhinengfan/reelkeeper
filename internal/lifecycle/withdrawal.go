package lifecycle

// The read-only withdrawal view the engine consults before it writes or downloads anything.
// The persisted marker is owned by store (table `withdrawal`); this file is the engine-side
// projection. It deliberately does not cache across rounds: a restore must take effect on the
// next advance, and a withdraw inserted during a slow L1 probe must be visible to the final
// pre-write check. The engine loads the index once per step (one small indexed SELECT) and
// passes both the snapshot and a live callback to the materializer.

import (
	"context"
	"fmt"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

// withdrawalLister is the optional store capability. Kept out of the Store
// interface for the same reason as artifactLister: every existing lifecycle test
// fake would otherwise have to grow a method it never calls. A store without it
// means "no markers known" — production *store.Store implements it.
type withdrawalLister interface {
	ListWithdrawals(ctx context.Context, tmdbID int64) ([]registry.Withdrawal, error)
	WithdrawalBlocks(ctx context.Context, tmdbID int64, season, episode int) (bool, error)
}

// withdrawalEpisodeKey is one episode marker keyed with its work, so a single
// index loaded for the whole registry (doctor/capacity) and one loaded for a
// single title share the same check.
type withdrawalEpisodeKey struct {
	tmdbID          int64
	season, episode int
}

// withdrawalIndex is a set of markers projected for O(1) checks.
type withdrawalIndex struct {
	titles   map[int64]struct{}
	episodes map[withdrawalEpisodeKey]struct{}
	// rows keeps the original markers for reporting (one line per marker).
	rows []registry.Withdrawal
}

// blocks reports whether (tmdbID, season, episode) is withdrawn. Title scope
// covers every coordinate, including coordinates that do not exist yet.
func (w *withdrawalIndex) blocks(tmdbID int64, season, episode int) bool {
	if w == nil {
		return false
	}
	if _, ok := w.titles[tmdbID]; ok {
		return true
	}
	if season <= 0 || episode <= 0 {
		return false
	}
	_, ok := w.episodes[withdrawalEpisodeKey{tmdbID: tmdbID, season: season, episode: episode}]
	return ok
}

// active reports whether any marker exists at all.
func (w *withdrawalIndex) active() bool {
	return w != nil && (len(w.titles) > 0 || len(w.episodes) > 0)
}

// activeFor reports whether the given work has any marker.
func (w *withdrawalIndex) activeFor(tmdbID int64) bool {
	if w == nil {
		return false
	}
	if _, ok := w.titles[tmdbID]; ok {
		return true
	}
	for key := range w.episodes {
		if key.tmdbID == tmdbID {
			return true
		}
	}
	return false
}

// episodesFor returns the episode markers of one work, sorted.
func (w *withdrawalIndex) episodesFor(tmdbID int64) []EpisodeRef {
	if w == nil {
		return nil
	}
	var refs []EpisodeRef
	for key := range w.episodes {
		if key.tmdbID == tmdbID {
			refs = append(refs, EpisodeRef{Season: key.season, Episode: key.episode})
		}
	}
	sortEpisodeRefs(refs)
	return refs
}

// loadWithdrawals reads one work's markers. A store that does not expose the
// capability yields an empty index (the feature is then unwired, not blocking).
func (e *Engine) loadWithdrawals(ctx context.Context, tmdbID int64) (*withdrawalIndex, error) {
	index := &withdrawalIndex{
		titles:   make(map[int64]struct{}),
		episodes: make(map[withdrawalEpisodeKey]struct{}),
	}
	if e == nil || e.store == nil {
		return index, nil
	}
	lister, ok := e.store.(withdrawalLister)
	if !ok {
		return index, nil
	}
	rows, err := lister.ListWithdrawals(ctx, tmdbID)
	if err != nil {
		return nil, fmt.Errorf("load withdrawals for title %d: %w", tmdbID, err)
	}
	for i := range rows {
		row := rows[i]
		index.rows = append(index.rows, row)
		if row.Scope == registry.WithdrawalScopeTitle {
			index.titles[row.TMDBID] = struct{}{}
			continue
		}
		if row.Season != nil && row.Episode != nil && *row.Season > 0 && *row.Episode > 0 {
			index.episodes[withdrawalEpisodeKey{tmdbID: row.TMDBID, season: *row.Season, episode: *row.Episode}] = struct{}{}
		}
	}
	return index, nil
}

// stillWithdrawn is the live re-check handed to the materializer: it answers
// from the database, not from the snapshot, immediately before a file is
// published. A missing capability means "not blocked" (see loadWithdrawals).
func (e *Engine) stillWithdrawn(ctx context.Context, tmdbID int64) func(season, episode int) (bool, error) {
	return func(season, episode int) (bool, error) {
		if e == nil || e.store == nil {
			return false, nil
		}
		lister, ok := e.store.(withdrawalLister)
		if !ok {
			return false, nil
		}
		blocked, err := lister.WithdrawalBlocks(ctx, tmdbID, season, episode)
		if err != nil {
			// Fail closed: a guard that cannot read the marker must not write.
			return true, fmt.Errorf("re-check withdrawal for title %d S%02dE%02d: %w", tmdbID, season, episode, err)
		}
		return blocked, nil
	}
}

// splitWithdrawn partitions pending episodes into "may write" and "withdrawn".
// The returned withdrawn slice is sorted like pending.
func splitWithdrawn(index *withdrawalIndex, tmdbID int64, pending []EpisodeRef) (kept, withdrawn []EpisodeRef) {
	if index == nil || !index.activeFor(tmdbID) {
		return pending, nil
	}
	kept = make([]EpisodeRef, 0, len(pending))
	for _, ref := range pending {
		if index.blocks(tmdbID, ref.Season, ref.Episode) {
			withdrawn = append(withdrawn, ref)
			continue
		}
		kept = append(kept, ref)
	}
	return kept, withdrawn
}

// filterWithdrawnSources drops source rows whose coordinates a marker covers. A landing row
// with no episode coordinate is kept only when the work has no episode-scope marker: with one
// present, "which episode would this row download?" is unknown and a download could re-fill
// the withdrawn episode — the caller reports that row as ambiguous instead of guessing.
func filterWithdrawnSources(index *withdrawalIndex, tmdbID int64, rows []registry.Source) (kept, blocked []registry.Source, ambiguous bool) {
	if index == nil || !index.activeFor(tmdbID) {
		return rows, nil, false
	}
	for _, row := range rows {
		exclude, unknownEpisode := index.blocksSource(tmdbID, row)
		if exclude {
			blocked = append(blocked, row)
			ambiguous = ambiguous || unknownEpisode
		} else {
			kept = append(kept, row)
		}
	}
	return kept, blocked, ambiguous
}

// A CMS row without coordinates maps to S01E01. A landing row with no
// coordinates may contain any episode, so any episode withdrawal covers that
// request.
func (w *withdrawalIndex) blocksSource(tmdbID int64, row registry.Source) (blocked, ambiguous bool) {
	ref, exact := sourceEpisodeExact(row)
	if w.blocks(tmdbID, ref.Season, ref.Episode) {
		return true, false
	}
	ambiguous = !exact && rules.IsDownloadKind(sourceKind(row)) && w.activeFor(tmdbID)
	return ambiguous, ambiguous
}

func (e *Engine) checkLandingWithdrawal(ctx context.Context, title *registry.Title, source registry.Source) *Step {
	index, err := e.loadWithdrawals(ctx, title.TMDBID)
	if err != nil {
		return blockedStep(title.TMDBID, title.State, ActionMaterialize, "download pan source", err)
	}
	if blocked, _ := index.blocksSource(title.TMDBID, source); !blocked {
		return nil
	}
	return &Step{TMDBID: title.TMDBID, From: title.State, To: title.State, Action: ActionMaterialize,
		Reason: ReasonWithdrawn, Detail: "withdrawal active, stopped writing files. Use rk library restore --apply to restore"}
}
