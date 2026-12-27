package download

import (
	"context"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestPlanRefreshesOnlyAllowedSeasonAndHonorsLibraryDate(t *testing.T) {
	f := newFixture(t)
	if _, err := f.st.CreateSaveIntent(f.ctx, registry.LocalSaveIntent{TMDBID: 101, MediaType: "tv", Scope: registry.SaveScopeSeason, Season: intPtr(2), Mode: registry.SaveModeOn, TargetQuality: "1080p"}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		if err := f.st.UpsertEpisode(f.ctx, &registry.Episode{TMDBID: 101, Season: 2, Episode: i}); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	f.cfg.Location = time.FixedZone("library", 8*3600)
	f.cfg.RefreshDates = func(ctx context.Context, id int64, season int) string {
		calls++
		if id != 101 || season != 2 {
			t.Fatalf("requested %d S%d", id, season)
		}
		for i, day := range []string{"20261002", "20261003"} {
			if err := f.st.UpsertEpisode(ctx, &registry.Episode{TMDBID: id, Season: season, Episode: i + 1, AirDate: &day}); err != nil {
				t.Fatal(err)
			}
		}
		return "tmdb_no_date"
	}
	now := time.Date(2026, 10, 1, 16, 1, 0, 0, time.UTC)
	f.policy.cfg.Auto = false
	if _, err := f.runner(t).Plan(f.ctx, now); err != nil || calls != 0 {
		t.Fatalf("disabled plan queried dates %d err=%v", calls, err)
	}
	f.policy.cfg.Auto = true
	result, err := f.runner(t).Plan(f.ctx, now)
	if err != nil || calls != 1 || len(result.Created) != 2 || *result.Created[1].Season != 2 || *result.Created[1].Episode != 1 || len(result.Skipped) != 2 {
		t.Fatalf("report=%+v calls=%d err=%v", result, calls, err)
	}
	if result.Skipped[0].Reason != "episode_unaired" || result.Skipped[0].Detail != "2026-10-03" || result.Skipped[1].Reason != "episode_dates_missing" || result.Skipped[1].Detail != "tmdb_no_date" {
		t.Fatalf("missing specific reasons %+v", result.Skipped)
	}
}
