package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/pipeline"
	"github.com/zhinengfan/reelkeeper/internal/play"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

type seasonKey struct {
	id     int64
	season int
}

// The auto stack lives across serve rounds. The configured site list bounds
// source state. Title history is disposable, including after a restart.
type maintenanceState struct {
	dir       string
	now       func() time.Time
	revision  string
	round     int
	recovered int
	history   map[seasonKey]seasonHistory
	sources   map[string]pipeline.MaintainSource
}

type seasonHistory struct {
	last          int
	metadataDue   time.Time
	missing       []int
	favorite      bool
	recovered     int
	stage, reason string
	failed        bool
	failures      int
	retryAt       *time.Time
}

const maintainHistoryLimit = 4096

func (s *maintenanceState) begin(seed int) {
	s.round = max(s.round+1, seed+1)
	if s.now == nil {
		s.now = time.Now
	}
	if snapshot, err := rules.ReadSnapshot(s.dir); err == nil {
		revision := snapshot.Revision()
		if s.revision != revision {
			s.revision = revision
			s.history = nil
		}
	}
	if s.history == nil {
		s.history = make(map[seasonKey]seasonHistory)
	}
}

func (s *maintenanceState) remember(key seasonKey, h seasonHistory) {
	if _, exists := s.history[key]; !exists && len(s.history) >= maintainHistoryLimit {
		var oldest seasonKey
		for k, v := range s.history {
			if oldest.id == 0 || v.last < s.history[oldest].last {
				oldest = k
			}
		}
		delete(s.history, oldest)
	}
	s.history[key] = h
}

func retryTime(now time.Time, failures int) *time.Time {
	delay := time.Minute << min(failures-1, 9)
	at := now.Add(min(6*time.Hour, delay+rand.N(delay/10)))
	return &at
}

func (h seasonHistory) matches(c maintainCandidate, recovered int) bool {
	return h.favorite == c.favorited && slices.Equal(h.missing, c.missing) &&
		(h.stage != "search" || h.recovered == recovered)
}

func (h seasonHistory) waiting(c maintainCandidate, now time.Time, recovered int) bool {
	return h.reason != "" && h.matches(c, recovered) && (h.retryAt == nil || now.Before(*h.retryAt))
}

func earlierRetry(first, next *time.Time) *time.Time {
	if next != nil && (first == nil || next.Before(*first)) {
		return next
	}
	return first
}

func recordCooling(report *pipeline.MaintainReport, count int, reason string, retryAt *time.Time, failed bool) {
	report.Cooling += count
	report.Reasons[reason] += count
	if failed || reason == "verification" {
		report.CoolingFailure = true
		report.CoolingRetryAt = earlierRetry(report.CoolingRetryAt, retryAt)
	}
}

func (h seasonHistory) recheckMetadata(now time.Time) bool {
	return h.stage == "search" && h.retryAt != nil && !now.Before(h.metadataDue)
}

func (m *maintainer) record(c maintainCandidate, row *pipeline.MaintainRow) {
	s := m.state
	key := c.key()
	h := s.history[key]
	retryVerification := row.Filled > 0 && row.Reason == "verification" && row.StillMissing == len(row.Unverified)
	if row.Reason == "" || row.Action == maintainActionNeedsRepair || row.Filled > 0 && !retryVerification {
		s.remember(key, seasonHistory{last: s.round, metadataDue: h.metadataDue})
		return
	}
	if retryVerification {
		c.missing = row.Unverified
	}
	if h.reason != row.Reason || h.stage != row.Stage || !h.matches(c, s.recovered) {
		h.failures = 0
	}
	h.last, h.favorite, h.recovered = s.round, c.favorited, s.recovered
	h.reason, h.stage, h.missing = row.Reason, row.Stage, slices.Clone(c.missing)
	h.failed = row.Action == maintainActionFailed
	h.failures++
	switch row.Reason {
	case "permission", "disabled", "preflight", "path_conflict", "access_denied":
		h.retryAt = nil
	default:
		h.retryAt = retryTime(s.now(), h.failures)
	}
	if row.Stage == "search" {
		if h.metadataDue.IsZero() {
			h.metadataDue = s.now().Add(maintainMetadataInterval)
		}
		if blocker := m.sourceBlocker(); blocker != nil {
			h.retryAt = blocker.RetryAt
		}
	}
	row.RetryAt = h.retryAt
	s.remember(key, h)
}

func sourcePaused(status pipeline.MaintainSource, now time.Time) bool {
	return status.Failures > 0 && (status.RetryAt == nil || now.Before(*status.RetryAt))
}

func (m *maintainer) sourceBlocker() *pipeline.MaintainSource {
	f := m.stack.finder
	if f == nil || len(f.sites) == 0 || m.opts.dryRun {
		return nil
	}
	now := m.state.now()
	var first *pipeline.MaintainSource
	for _, site := range f.sites {
		status := m.state.sources[site.Key]
		if !sourcePaused(status, now) {
			return nil
		}
		if first == nil || status.RetryAt != nil && (first.RetryAt == nil || status.RetryAt.Before(*first.RetryAt)) {
			first = &status
		}
	}
	return first
}

func cmsFailure(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "eof"
	case cms.IsSiteRateLimited(err):
		return "rate_limited"
	case errors.Is(err, cms.ErrEndpointQuota):
		return "quota_exhausted"
	case errors.Is(err, cms.ErrRecoveryProbeInFlight):
		return "probe_pending"
	}
	if attempts := cms.FailuresOf(err); len(attempts) > 0 {
		return string(attempts[len(attempts)-1].Kind)
	}
	if errors.Is(err, cms.ErrEndpointsCoolingDown) {
		return "cooldown"
	}
	return "unavailable"
}

type cmsSearchResult struct {
	hits   []cmsSearchHit
	err    error
	reason string
}

// A slow site may spend its own timeout, without holding up a healthy
// neighbor. Fold the answers in configuration order for deterministic ties.
func (f *autoSourceFinder) searchCMS(ctx context.Context, name string, season int) []cmsSearchResult {
	terms := []string{name}
	if season > 1 && f.backfill != nil {
		terms = play.SeasonSearchTitles(name, season)
	}
	results := make([]cmsSearchResult, len(f.sites))
	queue := make(chan int, len(f.sites))
	for i, site := range f.sites {
		if f.health != nil {
			status := f.health.sources[site.Key]
			if sourcePaused(status, f.health.now()) {
				results[i].reason = status.Reason
				results[i].err = fmt.Errorf("search paused (%s)", status.Reason)
				continue
			}
		}
		queue <- i
	}
	close(queue)
	probe := func(i int) {
		site := f.sites[i]
		cfg := cmsConfigFromSite(site)
		cfg.Timeout = f.timeout
		cfg.Purpose = cms.PurposeBackground
		client := cms.New(cfg).ShareRoundState(f.cache, f.gates)
		// All spellings and mirrors of a site share its search budget.
		searchCtx, cancel := context.WithTimeout(ctx, client.Config().Timeout)
		defer cancel()
		for _, term := range terms {
			items, err := client.Search(searchCtx, term)
			if err != nil {
				results[i].err = err
				return
			}
			for _, item := range items {
				if f.backfill == nil || season <= 1 || cms.ParseSeasonMarker(item.VodName) == season {
					results[i].hits = append(results[i].hits, cmsSearchHit{site: site, item: item})
				}
			}
			if len(results[i].hits) > 0 {
				return
			}
		}
	}
	var wg sync.WaitGroup
	workers := 1
	if f.health != nil {
		workers = min(3, len(queue))
	}
	for i := 1; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range queue {
				probe(i)
			}
		}()
	}
	for i := range queue {
		probe(i)
	}
	wg.Wait()
	for i := range results {
		probe := &results[i]
		if probe.reason != "" || ctx.Err() != nil || errors.Is(probe.err, context.Canceled) {
			continue
		}
		if probe.err != nil {
			probe.reason = cmsFailure(probe.err)
		}
		if f.health != nil {
			f.recordCMS(f.sites[i].Key, *probe)
		}
	}
	return results
}

func (f *autoSourceFinder) recordCMS(key string, result cmsSearchResult) {
	s := f.health
	status := s.sources[key]
	err := result.err
	if err == nil && status.Failures == 0 {
		return
	}
	until, siteFailed := cms.BackgroundSiteFailure(err)
	if err != nil && !siteFailed && !errors.Is(err, context.DeadlineExceeded) {
		return
	}
	now := s.now()
	status.Source = "cms:" + key
	status.LastAttempt = now
	if err == nil {
		s.recovered++
		status.Reason, status.Failures, status.RetryAt, status.RecoveredAt = "", 0, nil, &now
	} else {
		status.RecoveredAt = nil
		status.Reason = result.reason
		status.Failures++
		status.RetryAt = retryTime(now, status.Failures)
		if until.After(*status.RetryAt) {
			status.RetryAt = &until
		}
		if status.Reason == "access_denied" {
			status.RetryAt = nil
		}
		if f.gates != nil {
			f.gates.PauseBackground(key)
		}
	}
	if s.sources == nil {
		s.sources = make(map[string]pipeline.MaintainSource)
	}
	s.sources[key] = status
}
