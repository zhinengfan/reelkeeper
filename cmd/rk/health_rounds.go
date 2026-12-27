package main

import (
	"crypto/sha256"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/health"
	"github.com/zhinengfan/reelkeeper/internal/pipeline"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
	"github.com/zhinengfan/reelkeeper/internal/source/pan"
)

// Receipts are collected during the round so a slow disk never holds up
// searches, provider callbacks or the playback server.
type roundHealth struct {
	dir      string
	account  string
	interval time.Duration
	mu       sync.Mutex
	sources  map[string]health.Sample
}

func newRoundHealth(dir string, doc *config.Sources, interval time.Duration) *roundHealth {
	h := &roundHealth{dir: dir, interval: interval}
	enrollment, err := setup.Enrollment(config.Credentials{DataDir: dir}, doc.Automation.FavoriteRef)
	if err == nil && enrollment.Account.Valid() {
		h.account = fmt.Sprintf("%.12x", sha256.Sum256([]byte(enrollment.Account.ServerID+"\x00"+enrollment.Account.SubjectID)))
	}
	return h
}

func planDateNextStep(reason string) string {
	switch reason {
	case "tmdb_key_missing":
		return "check_tmdb_key"
	case "episode_dates_missing", "tmdb_no_record", "tmdb_no_date", "season_required":
		return "check_episode_dates"
	case "tmdb_timeout", "tmdb_unavailable", "metadata_pending", "metadata_budget", "episode_dates_deferred":
		return "retry"
	case "episode_dates_write_failed":
		return "check_registry"
	}
	return ""
}

func roundSample(name string, interval time.Duration, count int, reason string) health.Sample {
	if reason == "favorite_disabled" && name == "sync" {
		reason = ""
	}
	row := health.Sample{Stage: name, Interval: interval, Complete: reason == "", Reason: reason}
	switch reason {
	case "":
		row.State = "ok"
		if count == 0 {
			row.State = "idle"
		}
	case "disabled", "sync_disabled", "sync_user_state_disabled", "auto_interval_zero", "download_interval_zero", "download_auto_disabled", "setup_pending":
		row.State = "disabled"
	case "sync_not_configured", "fntv_authorization_required", "access_denied", "drive_authorization", "drive_confirmation", "drive_isolation", "unauthorized", "account_changed":
		row.State, row.NextStep = "unauthorized", "check_authorization"
	case "source_timeout", "timeout", "deadline_exceeded", "budget_exhausted":
		row.State = "timeout"
	case "episode_date_pending", "episode_unregistered", "missing_metadata", "title_metadata", "metadata_failed":
		row.State = "missing_metadata"
	case "no_results", "no_source", "no_candidate", "delivery_missing":
		row.State, row.Complete = "no_results", true
	case "capacity", "drive_quota", "disk_full", "episode_limit":
		row.State, row.NextStep = "capacity", "check_space"
	case "verify", "verify_failed", "verification", "verification_failed", "quality_unknown", "invalid_media", "staging_changed":
		row.State, row.NextStep = "verification_failed", "check_media"
		if name == "maintenance" && reason == "verification" {
			row.NextStep = "check_playback"
		}
	case "register", "registration_failed", "publish_failed", "ingest_failed":
		row.State = "registration_failed"
	case registry.SubmissionReview, registry.VerificationReview, "transfer_unknown", "fetch_unknown", "add_unknown", "transfer_unresolved", "fetch_unresolved", "drive_ambiguous", "external_conflict", "delivery_record", "favorite_setup_pending", "favorite_baseline_pending", "manual_delivery_required", "recovery_review":
		row.State, row.NextStep = "pending_review", "review_evidence"
	case "partial", "incomplete", "drive_search_partial", "sync_incomplete":
		row.State = "incomplete"
	default:
		row.State = "failed"
		if step := planDateNextStep(reason); name == "plan" && step != "" {
			row.State, row.NextStep = "missing_metadata", step
		}
	}
	row.Retryable = interval > 0 && !row.Complete && row.State != "disabled" && row.State != "unauthorized" && row.State != "pending_review"
	if !row.Valid() {
		row.Reason = "stage_failed"
	}
	return row
}

func saveSamples(dir string, now time.Time, rows ...health.Sample) {
	if dir == "" || len(rows) == 0 {
		return
	}
	if err := recordBusinessHealth(dir, now, rows...); err != nil {
		log.Print("rk serve: could not record stage health")
	}
}

func (h *roundHealth) observe(row health.Sample) {
	if h == nil || !row.Valid() {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sources == nil {
		h.sources = make(map[string]health.Sample)
	}
	h.sources[row.Stage+"/"+row.Source] = row
}

func (h *roundHealth) index(id string, result bt.SearchResult) {
	if h == nil {
		return
	}
	for _, s := range result.Sources {
		reason := s.Reason
		switch s.Status {
		case bt.SourceDisabled:
			reason = "disabled"
		case bt.SearchNoResults:
			reason = "no_results"
		case bt.SearchOK:
			reason = ""
		case bt.SourceSkipped:
			continue
		default:
			if reason == "" {
				reason = string(s.Status)
			}
		}
		row := roundSample("bt_search", h.interval, s.Returned, reason)
		row.Source = id
		if s.IndexerID != 0 {
			row.Source = fmt.Sprintf("%s.%d", id, s.IndexerID)
		}
		if s.RetryAt != nil {
			row.NextRetryAt = s.RetryAt.Unix()
		}
		h.observe(row)
	}
}

func (h *roundHealth) cloud(id string, result pan.SearchReport, err error) {
	if h == nil {
		return
	}
	reason := ""
	if err != nil {
		reason = "drive_search_failed"
	} else if result.Partial {
		reason = "partial"
	} else if len(result.Results) == 0 && len(result.Hints) == 0 {
		reason = "no_results"
	}
	row := roundSample("pan_search", h.interval, len(result.Results)+len(result.Hints), reason)
	if err == nil && result.Next.Offset > 0 && !result.Next.Failed {
		row.State, row.Reason, row.Retryable = "in_progress", "drive_search_progress", false
	}
	row.Remaining = result.Remaining
	row.SearchHints = hintCounts(result.Hints)
	row.Source = id
	h.observe(row)
	for _, s := range result.Sources {
		reason := s.Status
		if reason == "ok" {
			reason = ""
		}
		row := roundSample("pan_search", h.interval, 1, reason)
		row.Source = strings.ReplaceAll(s.ID, ":", ".")
		if !s.RetryAfter.IsZero() {
			row.NextRetryAt = s.RetryAfter.Unix()
		}
		h.observe(row)
	}
}

func (h *roundHealth) finish(name string, status stageStatus) {
	if h == nil {
		return
	}
	row := roundSample(name, status.Interval, status.Count, status.Reason)
	if name == "sync" {
		row.Account = h.account
	}
	if row.Retryable {
		row.NextRetryAt = status.Next
	}
	rows := []health.Sample{row}
	if name == "download" {
		h.mu.Lock()
		for _, s := range h.sources {
			rows = append(rows, s)
		}
		clear(h.sources)
		h.mu.Unlock()
	}
	saveSamples(h.dir, time.Now(), rows...)
}

func planIssue(result download.PlanReport) string {
	for _, w := range result.Waiting {
		if w.Reason == "capacity" || w.Reason == "episode_date_pending" {
			return w.Reason
		}
	}
	for _, skip := range result.Skipped {
		if skip.Reason != "episode_dates_missing" {
			continue
		}
		if planDateNextStep(skip.Detail) != "" {
			return skip.Detail
		}
		return skip.Reason
	}
	return ""
}

func downloadIssue(result download.RunReport) string {
	for _, step := range result.Steps {
		if step.To == registry.JobWaiting {
			switch step.Reason {
			case "waiting", "downloading", "drive_search_progress":
				continue
			}
		}
		if step.To == registry.JobFailed || step.To == registry.JobWaiting {
			if step.Reason != "" {
				return step.Reason
			}
			return "download_failed"
		}
	}
	return ""
}

func maintenanceSample(report *pipeline.RunReport, interval time.Duration) health.Sample {
	m := report.Maintain
	if m == nil {
		m = &pipeline.MaintainReport{}
	}
	count := report.Materialized + report.Available + m.Filled
	failed := report.Failed > 0 || len(report.Errors) > 0 || m.Failed > 0
	reason := ""
	retry := m.CoolingRetryAt
	verification := false
	for _, row := range m.Rows {
		if row.Action == maintainActionFailed || row.Reason == "verification" {
			retry = earlierRetry(retry, row.RetryAt)
		}
		if row.Reason == "verification" {
			verification = true
		}
	}
	switch {
	case verification || m.Reasons["verification"] > 0 && !failed:
		reason = "verification"
	case failed || m.CoolingFailure:
		reason = "maintenance_failed"
	case m.NoSource > 0:
		reason = "no_source"
	}
	sample := roundSample("maintenance", interval, count, reason)
	sample.Cooling = m.CoolingFailure && !failed && !verification
	if retry != nil {
		sample.NextRetryAt = retry.Unix()
	}
	return sample
}

func (c *saveController) recordMaintenance(report *pipeline.RunReport, err error) {
	if c == nil {
		return
	}
	dir, interval := resolveDataDir(c.global), c.opts.autoInterval
	if err != nil || report == nil {
		saveSamples(dir, time.Now(), roundSample("maintenance", interval, 0, "maintenance_failed"))
		return
	}
	var samples []health.Sample
	if m := report.Maintain; m != nil {
		for _, s := range m.Sources {
			if s.LastAttempt.IsZero() {
				continue
			}
			row := roundSample("cms", interval, 1, s.Reason)
			row.Source = strings.TrimPrefix(s.Source, "cms:")
			if !health.ValidCode(row.Source) {
				row.Source = fmt.Sprintf("source-%x", sha256.Sum256([]byte(s.Source)))
			}
			row.ObservedAt = s.LastAttempt.Unix()
			if s.RetryAt != nil {
				row.NextRetryAt = s.RetryAt.Unix()
			}
			if row.Valid() {
				samples = append(samples, row)
			}
		}
	}
	saveSamples(dir, time.Now(), append(samples, maintenanceSample(report, interval))...)
}
