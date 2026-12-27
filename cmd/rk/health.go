package main

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/health"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func recordBusinessHealth(dir string, now time.Time, samples ...health.Sample) error {
	for _, s := range samples {
		if !s.Valid() {
			return errors.New("expected a health state and public identifiers")
		}
	}
	return updateHealth(dir, func(h *healthHistory) {
		for _, s := range samples {
			h.recordStage(now.Unix(), s)
		}
		if len(h.Stages) > maxHealthStages {
			h.Stages = h.Stages[len(h.Stages)-maxHealthStages:]
		}
	})
}

func (h *healthHistory) recordStage(at int64, sample health.Sample) {
	if sample.ObservedAt != 0 {
		at = sample.ObservedAt
	}
	if sample.Stage == "sync" {
		for _, old := range h.Stages {
			if old.Stage == "sync" && old.UpdatedAt > at {
				return
			}
		}
		h.Stages = slices.DeleteFunc(h.Stages, func(old health.Stage) bool {
			return old.Stage == "sync" && old.Account != sample.Account
		})
	}
	if sample.State == "disabled" {
		h.Stages = slices.DeleteFunc(h.Stages, func(old health.Stage) bool {
			if old.UpdatedAt > at {
				return false
			}
			switch sample.Stage {
			case "maintenance":
				return old.Stage == "cms"
			case "download":
				return old.Stage == "bt_search" || old.Stage == "pan_search"
			}
			return false
		})
	}
	var row health.Stage
	i := slices.IndexFunc(h.Stages, func(v health.Stage) bool {
		return v.Stage == sample.Stage && v.Source == sample.Source && v.Account == sample.Account
	})
	if i >= 0 {
		row = h.Stages[i]
		if at < row.UpdatedAt || (sample.ObservedAt != 0 && at == row.UpdatedAt && sample.State == row.State && sample.Reason == row.Reason) {
			return
		}
		h.Stages = slices.Delete(h.Stages, i, i+1)
	}
	row.ObserveSample(at, sample, defaultAutoInterval)
	h.Stages = append(h.Stages, row)
}

func readBusinessHealth(ctx context.Context, dir string, now time.Time) health.Report {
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

// Only the control sockets and disabled timer history may exist before setup.
// Even an empty backup directory is enough to warrant a missing-registry alarm.
func awaitingSetup(dir string, h healthHistory) bool {
	if h.Snapshot.LastAttemptAt != 0 || len(h.VerifiedFiles) > 0 {
		return false
	}
	for _, row := range h.Stages {
		if row.State != "disabled" || row.LastAttemptAt != 0 {
			return false
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		switch entry.Name() {
		case "agent", "control", "runtime-health":
			if !entry.IsDir() {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func collectBusinessHealth(ctx context.Context, db *sql.DB, dir string, now time.Time, probes map[string][]statusProbe) health.Report {
	h, err := loadHealth(dir)
	if db == nil && err == nil && awaitingSetup(dir, h) {
		return health.Report{State: "setup_required", Stages: h.Stages, Snapshot: health.Snapshot{State: "setup_required"}}
	}
	b := health.Report{Stages: h.Stages, Snapshot: readSnapshotHealth(ctx, db, dir, now, h)}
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
		var job health.WaitingJob
		var submission, verification bool
		err := db.QueryRowContext(ctx, `
SELECT id, created_at, COALESCE(min(NULLIF(next_attempt_at, 0)) OVER (), 0),
       max(wait_reason IS ?2) OVER (), max(wait_reason IS ?3) OVER ()
FROM download_job WHERE state = 'waiting' AND wait_reason IS NOT ?1
ORDER BY created_at, id LIMIT 1`, registry.PausedByAgent, registry.SubmissionReview, registry.VerificationReview).
			Scan(&job.ID, &job.CreatedAt, &b.NextRetryAt, &submission, &verification)
		if err == nil {
			b.OldestWaiting = &job
			if submission {
				b.Warnings = append(b.Warnings, registry.SubmissionReview)
			}
			if verification {
				b.Warnings = append(b.Warnings, registry.VerificationReview)
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			b.Warnings = append(b.Warnings, "waiting_jobs_unavailable")
		}
	}
	addSourceProbes(&b, probes)
	slices.SortFunc(b.Stages, func(a, b health.Stage) int {
		return cmp.Or(cmp.Compare(a.Stage, b.Stage), cmp.Compare(a.Source, b.Source), cmp.Compare(a.Account, b.Account))
	})
	b.State = b.Summary(now)
	return b
}

// Older source.probe events have no interval. Use the default round cadence for
// those historical observations until the service records its own samples.
func addSourceProbes(b *health.Report, probes map[string][]statusProbe) {
	for source, historical := range probes {
		byRole := make(map[string]health.Stage)
		for i := len(historical) - 1; i >= 0; i-- {
			p := historical[i]
			s := health.Sample{Stage: p.Role, Source: source, State: statusProbeLabel(p.OK), Complete: p.OK}
			if !s.Valid() {
				continue
			}
			if !p.OK {
				s.Reason, s.NextStep = "probe_failed", "check_source"
			}
			row := byRole[p.Role]
			row.ObserveSample(p.At, s, defaultAutoInterval)
			byRole[p.Role] = row
		}
		for role, row := range byRole {
			if !slices.ContainsFunc(b.Stages, func(s health.Stage) bool {
				return s.Stage == role && s.Source == source && s.Account == ""
			}) {
				b.Stages = append(b.Stages, row)
			}
		}
	}
}
