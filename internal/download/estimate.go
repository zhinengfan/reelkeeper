package download

import (
	"context"
	"slices"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// PreviewFavoriteTakeover evaluates a registry preview without issuing grants,
// refreshing dates, creating jobs or recording planning events.
func (r *Runner) PreviewFavoriteTakeover(ctx context.Context, now time.Time, p store.FavoritePreview, held map[registry.EpisodeKey]bool) (PlanReport, error) {
	local := *r
	local.cfg.RefreshDates = nil
	return local.plan(ctx, now, planScope{takeover: &p, held: held, preview: true})
}

// Proposed intents have no database ID. ResolveSaveIntent therefore prefers
// every manual override and any season already covered by a live follow.
func proposedIntents(p *store.FavoritePreview) []registry.LocalSaveIntent {
	intents := make([]registry.LocalSaveIntent, 0, len(p.Plans)+len(p.UpdatedPlans))
	for _, plan := range slices.Concat(p.Plans, p.UpdatedPlans) {
		intents = append(intents, registry.LocalSaveIntent{
			TMDBID: plan.TMDBID, MediaType: "tv", Scope: registry.SaveScopeTitle,
			Mode: registry.SaveModeFollowFavorite, State: registry.SaveIntentActive, Revision: 1,
			FavoriteGeneration: &p.Version.Generation, AllowedSeasons: plan.Seasons,
			TargetQuality: p.Policy.TargetQuality, MinQuality: p.Policy.MinQuality,
		})
	}
	return intents
}
