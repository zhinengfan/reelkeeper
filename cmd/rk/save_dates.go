package main

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/store"
	"github.com/zhinengfan/reelkeeper/internal/tmdb"
)

type seasonDateKey struct {
	title  int64
	season int
}

type dateCheck struct {
	next   time.Time
	reason string
}

func seasonDates(st *store.Store, cfg tmdb.Config) func(context.Context, int64, int) string {
	client := tmdb.New(cfg)
	checked := map[seasonDateKey]dateCheck{}
	var admissions []time.Time
	var mu sync.Mutex
	return func(ctx context.Context, id int64, season int) string {
		if cfg.APIKey == "" {
			return "tmdb_key_missing"
		}
		k := seasonDateKey{id, season}
		now := time.Now()
		mu.Lock()
		if entry, ok := checked[k]; ok && now.Before(entry.next) {
			mu.Unlock()
			return entry.reason
		}
		for len(admissions) > 0 && now.Sub(admissions[0]) >= time.Minute {
			admissions = admissions[1:]
		}
		if len(admissions) >= 8 {
			mu.Unlock()
			return "metadata_budget"
		}
		admissions = append(admissions, now)
		checked[k] = dateCheck{now.Add(time.Minute), "metadata_pending"}
		mu.Unlock()
		probe, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		data, err := client.Season(probe, id, season)
		reason := ""
		switch {
		case errors.Is(probe.Err(), context.DeadlineExceeded):
			reason = "tmdb_timeout"
		case err != nil:
			reason = "tmdb_unavailable"
		case data == nil || data.Number != season || len(data.Episodes) == 0:
			reason = "tmdb_no_record"
		default:
			result := refreshEpisodeAirDates(ctx, st, id, season, data.Episodes, airDateRefreshOptions{Apply: true})
			switch {
			case len(result.Errors) > 0:
				reason = "episode_dates_write_failed"
			case result.Deferred > 0:
				reason = "episode_dates_deferred"
			case result.WithoutDate > 0:
				reason = "tmdb_no_date"
			}
		}
		mu.Lock()
		checked[k] = dateCheck{now.Add(30 * time.Minute), reason}
		mu.Unlock()
		return reason
	}
}
