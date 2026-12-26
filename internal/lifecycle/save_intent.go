package lifecycle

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

// SaveProtected includes file retention and open ingests. Older Store
// adapters can expose just the intent list.
type saveProtectionStore interface {
	SaveProtected(context.Context, int64, int, int) (bool, error)
}

type saveIntentLister interface {
	ListTitleSaveIntents(context.Context, int64) ([]registry.LocalSaveIntent, error)
}

func saveIntentProtectsTitle(ctx context.Context, st Store, tmdbID int64) (bool, error) {
	return saveIntentProtects(ctx, st, tmdbID, 0, 0)
}

func saveIntentProtects(ctx context.Context, st Store, tmdbID int64, season, episode int) (bool, error) {
	if protector, ok := st.(saveProtectionStore); ok {
		return protector.SaveProtected(ctx, tmdbID, season, episode)
	}
	lister, ok := st.(saveIntentLister)
	if !ok {
		return false, nil
	}
	intents, err := lister.ListTitleSaveIntents(ctx, tmdbID)
	if err != nil {
		return false, fmt.Errorf("read save intents for tmdb=%d: %w", tmdbID, err)
	}
	if season == 0 && episode == 0 {
		return registry.SaveIntentsCoverTitle(intents, tmdbID), nil
	}
	return registry.SaveIntentsCover(intents, tmdbID, season, episode), nil
}
