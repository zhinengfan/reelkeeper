package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"os"
	"syscall"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/store"
)

type snapshotAttempt struct {
	healthTimes
	Reason      string `json:"reason,omitempty"`
	NextRetryAt int64  `json:"next_retry_at,omitempty"`
}

type snapshotHealth struct {
	snapshotAttempt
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

func snapshotReason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, store.ErrSnapshotBudget):
		return "snapshot_budget"
	case errors.Is(err, store.ErrSnapshotSpace), errors.Is(err, syscall.ENOSPC):
		return "disk_full"
	case errors.Is(err, store.ErrSnapshotProtected):
		return "snapshot_protected"
	case errors.Is(err, store.ErrSnapshotLock):
		return "snapshot_locked"
	case errors.Is(err, store.ErrSnapshotVerification):
		return "verification_failed"
	case errors.Is(err, store.ErrSnapshotDirectory), errors.Is(err, os.ErrPermission):
		return "snapshot_permissions"
	case errors.Is(err, os.ErrNotExist):
		return "registry_missing"
	case errors.Is(err, store.ErrSnapshotRegistry):
		return "registry_unreadable"
	default:
		return "snapshot_failed"
	}
}

func snapshotNextStep(reason string) string {
	switch reason {
	case "snapshot_budget", "disk_full":
		return "back_up_and_move_older_copies"
	case "snapshot_protected", "snapshot_locked":
		return "retry"
	case "verification_failed":
		return "check_registry_and_snapshots"
	case "snapshot_permissions":
		return "check_owner_and_permissions"
	case "registry_missing", "registry_unreadable":
		return "check_registry"
	case "snapshot_overdue", "no_snapshot":
		return "check_snapshot_schedule"
	default:
		return "check_snapshot_storage"
	}
}

func snapshotBackoff(failures int) time.Duration {
	delay := time.Minute
	for i := 1; i < failures && delay < 6*time.Hour; i++ {
		delay *= 2
	}
	return min(delay, 6*time.Hour)
}

func recordSnapshot(dir string, at time.Time, result store.SnapshotReport, failure error) (snapshotAttempt, error) {
	var saved snapshotAttempt
	err := updateHealth(dir, func(h *healthHistory) {
		s := &h.Snapshot
		if failure == nil {
			h.VerifiedFiles = result.VerifiedFiles
			if result.Created == nil {
				at = result.LatestTime()
			}
		}
		if at.Unix() < s.LastAttemptAt || (failure == nil && result.Created == nil && at.Unix() == s.LastAttemptAt) {
			saved = *s
			return
		}
		s.observe(at.Unix(), failure == nil, failure == nil)
		s.Reason = snapshotReason(failure)
		s.NextRetryAt = 0
		if failure != nil {
			s.NextRetryAt = at.Add(snapshotBackoff(s.ConsecutiveFailures)).Unix()
		} else {
			s.LastSuccessAt = result.LatestTime().Unix()
		}
		saved = *s
	})
	return saved, err
}

func readSnapshotHealth(ctx context.Context, db *sql.DB, dir string, now time.Time, history healthHistory) snapshotHealth {
	s := snapshotHealth{snapshotAttempt: history.Snapshot}
	r, err := store.SnapshotStatus(ctx, dir, history.VerifiedFiles)
	if err != nil {
		s.InventoryError = snapshotReason(err)
		if s.Reason == "" {
			s.Reason = s.InventoryError
		}
	} else {
		s.describeCapacity(ctx, db, now, r)
		s.Missing = len(r.Snapshots) == 0
	}
	latest := r.LatestTime()
	if err == nil && !latest.IsZero() {
		s.LastSuccessAt = latest.Unix()
		s.NextAt = latest.Add(store.SnapshotInterval).Unix()
		if s.LastSuccessAt > s.LastAttemptAt {
			s.observe(s.LastSuccessAt, true, true)
			s.Reason, s.NextRetryAt = "", 0
		}
	} else if s.LastSuccessAt > 0 {
		latest = time.Unix(s.LastSuccessAt, 0)
	}
	if s.LastSuccessAt > 0 {
		age := max(now.Unix()-s.LastSuccessAt, 0)
		s.AgeSeconds = &age
		s.Overdue = now.Sub(latest) > store.SnapshotInterval
	}
	if s.NextRetryAt > 0 {
		s.NextRetryAt = max(s.NextAt, s.NextRetryAt)
		s.NextAt = s.NextRetryAt
	}
	switch {
	case s.ConsecutiveFailures > 0:
		s.State = "failed"
		s.FirstCopyFailed = s.LastSuccessAt == 0
	case err != nil:
		s.State = "unavailable"
	case s.Missing:
		s.State, s.Reason = "missing", "no_snapshot"
	case s.Overdue:
		s.State, s.Reason = "stale", "snapshot_overdue"
	default:
		s.State = "ok"
	}
	if s.State != "ok" {
		s.Retryable, s.NextStep = true, snapshotNextStep(s.Reason)
	} else if s.CapacityReason != "" {
		s.NextStep = snapshotNextStep(s.CapacityReason)
	}
	return s
}

func (s *snapshotHealth) describeCapacity(ctx context.Context, db *sql.DB, now time.Time, r store.SnapshotReport) {
	s.Count, s.UsedBytes = len(r.Snapshots), r.UsedBytes
	s.BudgetBytes, s.AvailableBytes = r.BudgetBytes, r.AvailableBytes
	if db == nil {
		return
	}
	size, err := r.NextSnapshot(ctx, db, now)
	if size <= 0 {
		s.CapacityReason = "estimate_unavailable"
		return
	}
	s.NextBytes, s.PeakBytes = size, r.UsedBytes+size
	s.CapacityReason = snapshotReason(err)
}

type snapshotScheduler struct {
	dir      string
	failures int
}

func (s *snapshotScheduler) run(ctx context.Context, clock func() time.Time) time.Time {
	h, _ := loadHealth(s.dir)
	now := clock()
	if retry := time.Unix(h.Snapshot.NextRetryAt, 0); retry.After(now) {
		return retry
	}
	result, err := store.RegistrySnapshotIfDue(ctx, s.dir, now)
	if ctx.Err() != nil {
		return time.Time{}
	}
	finished := clock()
	saved, writeErr := recordSnapshot(s.dir, finished, result, err)
	if writeErr != nil {
		log.Print("rk serve: could not save snapshot health")
	}
	if err == nil {
		s.failures = 0
		return result.LatestTime().Add(store.SnapshotInterval)
	}
	if writeErr == nil {
		s.failures = saved.ConsecutiveFailures
	} else {
		s.failures++
	}
	if s.failures == 1 || h.Snapshot.Reason != snapshotReason(err) {
		log.Printf("rk serve: registry snapshot failed (%s)", snapshotReason(err))
	}
	return finished.Add(snapshotBackoff(s.failures))
}

func startSnapshotLoop(ctx context.Context, dir string) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		s := snapshotScheduler{dir: dir}
		for ctx.Err() == nil {
			next := s.run(ctx, time.Now)
			if ctx.Err() != nil {
				return
			}
			timer := time.NewTimer(time.Until(next))
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
	return done
}
