package main

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"time"
)

// Samples contain public identifiers and reason codes only, never raw errors.
type healthSample struct {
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

type healthTimes struct {
	LastAttemptAt       int64 `json:"last_attempt_at,omitempty"`
	LastSuccessAt       int64 `json:"last_success_at,omitempty"`
	LastCompleteAt      int64 `json:"last_complete_at,omitempty"`
	ConsecutiveFailures int   `json:"consecutive_failures"`
	RecoveredAt         int64 `json:"recovered_at,omitempty"`
}

type stageHealth struct {
	healthSample
	healthTimes
	UpdatedAt       int64 `json:"updated_at"`
	IntervalSeconds int64 `json:"interval_seconds"`
	Stale           bool  `json:"stale"`
}

type waitingJob struct {
	ID        int64 `json:"id"`
	CreatedAt int64 `json:"created_at"`
}

type businessHealth struct {
	State         string         `json:"state"`
	Stages        []stageHealth  `json:"stages"`
	Snapshot      snapshotHealth `json:"snapshot"`
	OldestWaiting *waitingJob    `json:"oldest_waiting,omitempty"`
	NextRetryAt   int64          `json:"next_retry_at,omitempty"`
	Warnings      []string       `json:"warnings,omitempty"`
}

var healthCode = regexp.MustCompile(`^[\p{L}\p{N}_.-]{1,100}$`)

func (s healthSample) valid() bool {
	if !healthCode.MatchString(s.Stage) || s.Interval < 0 {
		return false
	}
	for _, code := range []string{s.Source, s.Account, s.Reason, s.NextStep} {
		if code != "" && !healthCode.MatchString(code) {
			return false
		}
	}
	switch s.State {
	case "ok", "idle", "disabled", "unauthorized", "incomplete", "no_results",
		"timeout", "missing_metadata", "capacity", "verification_failed",
		"registration_failed", "pending_review", "failed":
		return true
	}
	return false
}

func (h *healthTimes) observe(at int64, complete, success bool) {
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

func (h *stageHealth) observeSample(at int64, s healthSample) {
	h.UpdatedAt = at
	if s.Interval == 0 && s.State != "disabled" {
		s.Interval = defaultAutoInterval
	}
	h.IntervalSeconds = int64(s.Interval / time.Second)
	if s.Interval%time.Second != 0 {
		h.IntervalSeconds++
	}
	switch s.State {
	case "disabled":
		s.Complete, s.Retryable, s.NextRetryAt = false, false, 0
		h.healthSample = s
		return
	case "ok", "idle":
		if !s.Complete {
			s.State = "incomplete"
		}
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
	h.observe(at, s.Complete, success || s.State == "no_results" && s.Complete)
	h.healthSample = s
}

func recordBusinessHealth(dir string, now time.Time, samples ...healthSample) error {
	for _, s := range samples {
		if !s.valid() {
			return errors.New("expected a health state and public identifiers")
		}
	}
	return updateHealth(dir, func(h *healthHistory) {
		for _, s := range samples {
			var row stageHealth
			i := slices.IndexFunc(h.Stages, func(v stageHealth) bool {
				return v.Stage == s.Stage && v.Source == s.Source && v.Account == s.Account
			})
			if i >= 0 {
				row = h.Stages[i]
				if now.Unix() < row.UpdatedAt {
					continue
				}
				h.Stages = slices.Delete(h.Stages, i, i+1)
			}
			row.observeSample(now.Unix(), s)
			h.Stages = append(h.Stages, row)
		}
		if len(h.Stages) > maxHealthStages {
			h.Stages = h.Stages[len(h.Stages)-maxHealthStages:]
		}
	})
}

func readBusinessHealth(ctx context.Context, dir string, now time.Time) businessHealth {
	db, err := openStatusDB(ctx, filepath.Join(dir, "registry.db"))
	if err != nil {
		return collectBusinessHealth(ctx, nil, dir, now, nil)
	}
	defer db.Close()
	probes, err := readStatusProbes(ctx, db, statusDeadEventScanLimit)
	result := collectBusinessHealth(ctx, db, dir, now, probes)
	if err != nil {
		result.Warnings = append(result.Warnings, "probes_unavailable")
		result.State = "degraded"
	}
	return result
}

func collectBusinessHealth(ctx context.Context, db *sql.DB, dir string, now time.Time, probes map[string][]statusProbe) businessHealth {
	h, err := loadHealth(dir)
	b := businessHealth{Stages: h.Stages, Snapshot: readSnapshotHealth(ctx, db, dir, now, h)}
	if err != nil {
		b.Warnings = append(b.Warnings, "health_history_unavailable")
	}
	switch b.Snapshot.CapacityReason {
	case "snapshot_budget", "disk_full", "estimate_unavailable":
		b.Warnings = append(b.Warnings, b.Snapshot.CapacityReason)
	}
	if db == nil {
		b.Warnings = append(b.Warnings, "registry_unavailable")
	} else {
		var job waitingJob
		err := db.QueryRowContext(ctx, `
SELECT id, created_at, COALESCE(min(next_attempt_at) OVER (), 0)
FROM download_job WHERE state = 'waiting' ORDER BY created_at, id LIMIT 1`).Scan(&job.ID, &job.CreatedAt, &b.NextRetryAt)
		if err == nil {
			b.OldestWaiting = &job
		} else if !errors.Is(err, sql.ErrNoRows) {
			b.Warnings = append(b.Warnings, "waiting_jobs_unavailable")
		}
	}
	b.addSourceProbes(probes)
	slices.SortFunc(b.Stages, func(a, b stageHealth) int {
		return cmp.Or(cmp.Compare(a.Stage, b.Stage), cmp.Compare(a.Source, b.Source), cmp.Compare(a.Account, b.Account))
	})
	b.State = b.summary(now)
	return b
}

// Older source.probe events have no interval. Use the default round cadence for
// those historical observations until the service records its own samples.
func (b *businessHealth) addSourceProbes(probes map[string][]statusProbe) {
	for source, historical := range probes {
		byRole := make(map[string]stageHealth)
		for i := len(historical) - 1; i >= 0; i-- {
			p := historical[i]
			s := healthSample{Stage: p.Role, Source: source, State: statusProbeLabel(p.OK), Complete: p.OK}
			if !s.valid() {
				continue
			}
			if !p.OK {
				s.Reason, s.NextStep = "probe_failed", "check_source"
			}
			row := byRole[p.Role]
			row.observeSample(p.At, s)
			byRole[p.Role] = row
		}
		for role, row := range byRole {
			if !slices.ContainsFunc(b.Stages, func(s stageHealth) bool {
				return s.Stage == role && s.Source == source && s.Account == ""
			}) {
				b.Stages = append(b.Stages, row)
			}
		}
	}
}

func (b *businessHealth) summary(now time.Time) string {
	if b.Stages == nil {
		b.Stages = []stageHealth{}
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
		if s.Stale && (s.State == "ok" || s.State == "idle") {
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
