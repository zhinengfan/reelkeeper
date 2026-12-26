package download

import (
	"context"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

type seasonKey struct {
	tmdb   int64
	season int
}

func (r *Runner) planEpisodes(ctx context.Context, now time.Time, auth jobAuthorization, intent registry.LocalSaveIntent, intents []registry.LocalSaveIntent, checks map[seasonKey]string) ([]registry.Episode, error) {
	episodes, err := r.episodesForIntent(ctx, intent)
	if err != nil || r.cfg.RefreshDates == nil {
		return episodes, err
	}
	probes := episodes
	if len(probes) == 0 && intent.Season != nil {
		ep := 1
		if intent.Episode != nil {
			ep = *intent.Episode
		}
		probes = []registry.Episode{{TMDBID: intent.TMDBID, Season: *intent.Season, Episode: ep}}
	}
	changed := false
	for _, row := range probes {
		key := seasonKey{intent.TMDBID, row.Season}
		if _, ok := checks[key]; ok || row.Season <= 0 || row.AirDate != nil && *row.AirDate != "" {
			continue
		}
		selected, ok := registry.ResolveSaveIntent(intents, intent.MediaType, intent.TMDBID, row.Season, row.Episode)
		if !ok || selected.ID != intent.ID {
			continue
		}
		gate, err := r.evaluateGate(ctx, auth, gateInput{coord: coordinate{row.Season, row.Episode}, now: now, target: intent.TargetQuality, intent: &selected, episode: &row})
		if err != nil {
			return nil, err
		}
		if gate.skip != "episode_dates_missing" {
			continue
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		checks[key] = r.cfg.RefreshDates(ctx, intent.TMDBID, row.Season)
		changed = true
	}
	if changed {
		return r.episodesForIntent(ctx, intent)
	}
	return episodes, nil
}
