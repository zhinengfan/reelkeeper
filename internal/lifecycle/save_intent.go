package lifecycle

// Active save intent protection for automatic prune and physical cleanup: an explicit active
// "on" save intent keeps its files out of automatic prune/cleanup. The pure coverage predicate
// lives next to the contract in internal/registry; this file is the only place that reads
// intents for the two lifecycle paths, so both use exactly the same semantics.

import (
	"context"
	"fmt"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// Machine-readable reasons. save_intent_protected is used as the whole reason
// of a pruned-title skip and as the Reason of a protected cleanup action;
// save_intent_lookup_error marks a fail-closed lookup failure.
const (
	ReasonSaveIntentProtected   = "save_intent_protected"
	ReasonSaveIntentLookupError = "save_intent_lookup_error"
)

// saveIntentLister is the narrow read capability prune and cleanup need. *store.Store
// implements it; keeping it out of the wide Store interface means existing test fakes still
// compile. A store without the capability is treated as having no intents (preserving those
// fakes' behaviour; production always uses *store.Store). A real read error is never treated
// as "no intent" (see activeSaveIntents).
type saveIntentLister interface {
	ListTitleSaveIntents(ctx context.Context, tmdbID int64) ([]registry.LocalSaveIntent, error)
}

// activeSaveIntents reads the non-canceled intents of one work. Canceled rows
// are history, but the coverage predicate still checks state/mode/canceled_at
// so a stale or hand-edited row cannot protect anything by accident.
func activeSaveIntents(ctx context.Context, st Store, tmdbID int64) ([]registry.LocalSaveIntent, error) {
	if st == nil || tmdbID <= 0 {
		return nil, nil
	}
	lister, ok := st.(saveIntentLister)
	if !ok {
		return nil, nil
	}
	intents, err := lister.ListTitleSaveIntents(ctx, tmdbID)
	if err != nil {
		// Fail closed: the caller must skip the work, never prune/delete on a
		// failed read.
		return nil, fmt.Errorf("read save intents for tmdb=%d: %w", tmdbID, err)
	}
	return intents, nil
}

// saveIntentProtectsTitle gates Stale→Pruned. A live intent at any scope for
// this title is enough: even one protected episode would be deletable after a
// terminal state mark.
func saveIntentProtectsTitle(ctx context.Context, st Store, tmdbID int64) (bool, error) {
	intents, err := activeSaveIntents(ctx, st, tmdbID)
	if err != nil {
		return false, err
	}
	return registry.SaveIntentsCoverTitle(intents, tmdbID), nil
}

// saveIntentProtects gates one physical cleanup action. Title scope covers all
// coordinates, season scope one season and episode scope one exact episode.
func saveIntentProtects(ctx context.Context, st Store, tmdbID int64, season, episode int) (bool, error) {
	intents, err := activeSaveIntents(ctx, st, tmdbID)
	if err != nil {
		return false, err
	}
	return registry.SaveIntentsCover(intents, tmdbID, season, episode), nil
}
