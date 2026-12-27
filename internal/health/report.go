package health

import (
	"regexp"
	"time"
)

type SearchHints struct {
	LoginRequired       int `json:"login_required,omitempty"`
	ManifestUnavailable int `json:"manifest_unavailable,omitempty"`
}

// Samples contain public identifiers and reason codes only, never raw errors.
type Sample struct {
	SearchHints
	ObservedAt      int64         `json:"-"`
	Cooling         bool          `json:"-"`
	Remaining       int           `json:"remaining,omitempty"`
	Stage           string        `json:"stage"`
	Source          string        `json:"source,omitempty"`
	Account         string        `json:"account,omitempty"`
	Interval        time.Duration `json:"-"`
	State           string        `json:"state"`
	Complete        bool          `json:"complete"`
	Reason          string        `json:"reason,omitempty"`
	Retryable       bool          `json:"retryable"`
	NextStep        string        `json:"next_step,omitempty"`
	NextRetryAt     int64         `json:"next_retry_at,omitempty"`
	OldestWaitingAt int64         `json:"oldest_waiting_at,omitempty"`
}

type Times struct {
	LastAttemptAt       int64 `json:"last_attempt_at,omitempty"`
	LastSuccessAt       int64 `json:"last_success_at,omitempty"`
	LastCompleteAt      int64 `json:"last_complete_at,omitempty"`
	ConsecutiveFailures int   `json:"consecutive_failures"`
	RecoveredAt         int64 `json:"recovered_at,omitempty"`
}

type Stage struct {
	Sample
	Times
	UpdatedAt       int64 `json:"updated_at"`
	IntervalSeconds int64 `json:"interval_seconds"`
	Stale           bool  `json:"stale"`
}

type WaitingJob struct {
	ID        int64 `json:"id"`
	CreatedAt int64 `json:"created_at"`
}

type Report struct {
	State         string      `json:"state"`
	Stages        []Stage     `json:"stages"`
	Snapshot      Snapshot    `json:"snapshot"`
	OldestWaiting *WaitingJob `json:"oldest_waiting,omitempty"`
	NextRetryAt   int64       `json:"next_retry_at,omitempty"`
	Warnings      []string    `json:"warnings,omitempty"`
}

var healthCode = regexp.MustCompile(`^[\p{L}\p{N}_.-]{1,100}$`)

func (s Sample) Valid() bool {
	if !healthCode.MatchString(s.Stage) || s.Interval < 0 || s.Remaining < 0 || s.LoginRequired < 0 || s.ManifestUnavailable < 0 {
		return false
	}
	for _, code := range []string{s.Source, s.Account, s.Reason, s.NextStep} {
		if code != "" && !healthCode.MatchString(code) {
			return false
		}
	}
	switch s.State {
	case "ok", "idle", "in_progress", "disabled", "unauthorized", "incomplete", "no_results",
		"timeout", "missing_metadata", "capacity", "verification_failed",
		"registration_failed", "pending_review", "failed":
		return true
	}
	return false
}

func (h *Times) Observe(at int64, complete, success bool) {
	h.LastAttemptAt = at
	if complete {
		h.LastCompleteAt = at
	}
	if !success {
		h.ConsecutiveFailures++
		return
	}
	if h.ConsecutiveFailures > 0 {
		h.RecoveredAt = at
	}
	h.LastSuccessAt = at
	h.ConsecutiveFailures = 0
}

func (h *Stage) ObserveSample(at int64, s Sample, defaultInterval time.Duration) {
	h.UpdatedAt = at
	if s.Interval == 0 && s.State != "disabled" {
		s.Interval = defaultInterval
	}
	h.IntervalSeconds = int64(s.Interval / time.Second)
	if s.Interval%time.Second != 0 {
		h.IntervalSeconds++
	}
	switch s.State {
	case "disabled":
		s.Complete, s.Retryable, s.NextRetryAt = false, false, 0
		h.Sample = s
		return
	case "ok", "idle":
		if !s.Complete {
			s.State = "incomplete"
		}
	}
	if s.State == "in_progress" {
		h.LastAttemptAt = at
		h.Sample = s
		return
	}
	success := s.State == "ok" || s.State == "idle"
	if !success {
		if s.Reason == "" {
			s.Reason = s.State
		}
		if s.NextStep == "" {
			s.NextStep = "inspect_stage"
			if s.Retryable {
				s.NextStep = "retry"
			}
		}
	}
	// During backoff the next deadline can change without a new failed attempt.
	if !s.Cooling || h.ConsecutiveFailures == 0 {
		h.Observe(at, s.Complete, success || s.State == "no_results" && s.Complete)
	}
	h.Sample = s
}

func (b *Report) Summary(now time.Time) string {
	if b.Stages == nil {
		b.Stages = []Stage{}
	}
	enabled, active, stale := false, false, false
	degraded := len(b.Warnings) != 0 || b.Snapshot.State != "ok"
	for i := range b.Stages {
		s := &b.Stages[i]
		if s.State == "disabled" {
			continue
		}
		enabled = true
		s.Stale = s.IntervalSeconds > 0 && now.Unix()-s.LastAttemptAt > 2*s.IntervalSeconds
		if s.Stale && (s.State == "ok" || s.State == "idle" || s.State == "in_progress") {
			s.State, s.Reason, s.NextStep = "stale", "probe_stale", "check_scheduler"
		}
		stale = stale || s.Stale
		active = active || s.State != "idle"
		degraded = degraded || s.ConsecutiveFailures > 0
	}
	switch {
	case degraded:
		return "degraded"
	case stale:
		return "stale"
	case len(b.Stages) == 0:
		return "unknown"
	case !enabled:
		return "disabled"
	case active:
		return "ok"
	default:
		return "idle"
	}
}

type SnapshotAttempt struct {
	Times
	Reason      string `json:"reason,omitempty"`
	NextRetryAt int64  `json:"next_retry_at,omitempty"`
}

type Snapshot struct {
	SnapshotAttempt
	State           string `json:"state"`
	Retryable       bool   `json:"retryable"`
	NextStep        string `json:"next_step,omitempty"`
	NextAt          int64  `json:"next_at,omitempty"`
	AgeSeconds      *int64 `json:"age_seconds,omitempty"`
	Missing         bool   `json:"missing"`
	FirstCopyFailed bool   `json:"first_copy_failed"`
	Overdue         bool   `json:"overdue"`
	InventoryError  string `json:"inventory_error,omitempty"`
	Count           int    `json:"count"`
	UsedBytes       int64  `json:"used_bytes"`
	BudgetBytes     int64  `json:"budget_bytes"`
	AvailableBytes  int64  `json:"available_bytes"`
	NextBytes       int64  `json:"next_bytes,omitempty"`
	PeakBytes       int64  `json:"peak_bytes,omitempty"`
	CapacityReason  string `json:"capacity_reason,omitempty"`
}

func ValidCode(code string) bool { return healthCode.MatchString(code) }

func (r *Report) Safe() bool {
	if r == nil {
		return true
	}
	codes := []string{r.State, r.Snapshot.State, r.Snapshot.InventoryError, r.Snapshot.Reason, r.Snapshot.CapacityReason, r.Snapshot.NextStep}
	for _, code := range append(codes, r.Warnings...) {
		if code != "" && !ValidCode(code) {
			return false
		}
	}
	for _, row := range r.Stages {
		if row.Stale && row.State == "stale" {
			row.State = "incomplete"
		}
		if !row.Valid() {
			return false
		}
	}
	return true
}
