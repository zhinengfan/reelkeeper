//go:build linux || darwin

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/health"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
	"golang.org/x/sys/unix"
)

func TestSnapshotLoopAndRestore(t *testing.T) {
	dir, st := healthFixture(t)
	seedQueueTitle(t, st, 11, registry.StateMatched)
	job := seedDownloadJob(t, st, 11, registry.JobRequested)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startSnapshotLoop(ctx, dir)
	deadline := time.Now().Add(5 * time.Second)
	for {
		h, err := loadHealth(dir)
		if err == nil && h.Snapshot.LastSuccessAt > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("startup did not create a verified copy", h.Snapshot, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown waited for the next daily run")
	}

	ctx = context.Background()
	copies, err := store.RegistrySnapshots(ctx, dir, true)
	if err != nil || len(copies.Snapshots) != 1 {
		t.Fatal(copies, err)
	}
	first := copies.Snapshots[0]
	scheduler := snapshotScheduler{dir: dir}
	due := scheduler.run(ctx, time.Now)
	if !due.Equal(first.CreatedAt.Add(24 * time.Hour)) {
		t.Fatal("restart ignored the verified copy", due)
	}
	cli := cliHealth(t, dir).Snapshot
	if cli.State != "ok" || cli.LastSuccessAt != first.CreatedAt.Unix() || cli.NextAt != due.Unix() ||
		cli.Count != 1 || cli.NextBytes != first.Bytes || cli.PeakBytes != first.Bytes*2 || cli.BudgetBytes != 1<<30 || cli.AgeSeconds == nil {
		t.Fatal(cli)
	}
	seedQueueTitle(t, st, 22, registry.StateMatched)
	seedDownloadJob(t, st, 22, registry.JobRequested)
	restored := t.TempDir()
	path := filepath.Join(restored, "registry.db")
	raw, err := os.ReadFile(first.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	out, _, err := runRoot(t, "db", "check", "--config", restored, "--json")
	var check struct {
		OK bool `json:"ok"`
	}
	if err != nil || json.Unmarshal([]byte(out), &check) != nil || !check.OK {
		t.Fatal("restored database failed db check", err)
	}
	verify, err := store.OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer verify.Close()
	titles, err := verify.ListTitlesByState(ctx, registry.StateMatched, 0)
	if err != nil || len(titles) != 1 || titles[0].TMDBID != 11 {
		t.Fatal("restored titles", titles, err)
	}
	jobs, err := verify.ListJobs(ctx, store.JobFilter{})
	if err != nil || len(jobs) != 1 || jobs[0].ID != job.ID || jobs[0].TMDBID != 11 || jobs[0].State != job.State {
		t.Fatal("restored jobs", jobs, err)
	}
}

func TestSharedSnapshotAndHealth(t *testing.T) {
	ctx := context.Background()
	dir, _ := healthFixture(t)
	root := filepath.Join(dir, "db-snapshots")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0777); err != nil {
		t.Fatal(err)
	}
	if err := store.ProbeSnapshotStorage(dir); err != nil {
		t.Fatal(err)
	}
	report, err := store.RegistrySnapshots(ctx, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := recordSnapshot(dir, time.Now(), report, nil); err != nil {
		t.Fatal(err)
	}
	history := filepath.Join(healthDirectory(dir), "current.json")
	modes := map[string]os.FileMode{root: 0777, report.Created.Path: 0700, healthDirectory(dir): 0777, history: 0664}
	for path, mode := range modes {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := updateHealth(dir, func(h *healthHistory) {}); err != nil {
		t.Fatal(err)
	}
	if h := cliHealth(t, dir).Snapshot; h.State != "ok" || h.Count != 1 {
		t.Fatal(h)
	}
	for path, mode := range modes {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != mode {
			t.Fatalf("shared mode %04o not preserved", mode)
		}
	}
}

func TestSnapshotBackoffSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	dir, _ := healthFixture(t)
	root := filepath.Join(dir, "db-snapshots")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	unknown := filepath.Join(root, "unexpected.db")
	if err := os.WriteFile(unknown, []byte("unrecognized"), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second).Add(-36 * time.Hour)
	for i, minutes := range []int{1, 2, 4, 8, 16, 32, 64, 128, 256, 360, 360} {
		s := snapshotScheduler{dir: dir}
		retry := s.run(ctx, func() time.Time { return now })
		if retry.Sub(now) != time.Duration(minutes)*time.Minute {
			t.Fatal("retry interval", i, retry.Sub(now))
		}
		restarted := snapshotScheduler{dir: dir}
		if next := restarted.run(ctx, func() time.Time { return retry.Add(-time.Second) }); !next.Equal(retry) {
			t.Fatal("restart bypassed backoff", next, retry)
		}
		h := cliHealth(t, dir).Snapshot
		if h.State != "failed" || !h.FirstCopyFailed || h.Reason != "verification_failed" || h.LastSuccessAt != 0 || h.LastAttemptAt != now.Unix() ||
			h.ConsecutiveFailures != i+1 || h.NextRetryAt != retry.Unix() || !h.Retryable || h.NextStep != "check_registry_and_snapshots" {
			t.Fatal("first copy failure was not preserved", h)
		}
		now = retry
	}
	if err := os.Remove(unknown); err != nil {
		t.Fatal(err)
	}
	s := snapshotScheduler{dir: dir}
	s.run(ctx, time.Now)
	h := cliHealth(t, dir).Snapshot
	if h.State != "ok" || h.FirstCopyFailed || h.RecoveredAt == 0 || h.ConsecutiveFailures != 0 || h.NextRetryAt != 0 || h.Count != 1 {
		t.Fatal(h)
	}
}

func TestSnapshotDueWhileLocked(t *testing.T) {
	ctx := context.Background()
	dir, _ := healthFixture(t)
	first, err := store.RegistrySnapshots(ctx, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := os.Open(first.Directory)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	due := first.Created.CreatedAt.Add(24 * time.Hour)
	s := snapshotScheduler{dir: dir}
	next := s.run(ctx, func() time.Time { return due })
	if next.Sub(due) != time.Minute {
		t.Fatal(next)
	}
	busy := cliHealth(t, dir).Snapshot
	if busy.InventoryError != "snapshot_locked" || busy.Missing {
		t.Fatal("locked directory reported as empty", busy)
	}
	if err = lock.Close(); err != nil {
		t.Fatal(err)
	}
	h := readBusinessHealth(ctx, dir, due.Add(time.Second)).Snapshot
	if h.State != "failed" || !h.Overdue || h.Reason != "snapshot_locked" || h.LastSuccessAt != first.Created.CreatedAt.Unix() ||
		h.Count != 1 || h.AgeSeconds == nil || *h.AgeSeconds != 86401 || h.NextRetryAt != next.Unix() {
		t.Fatal("lost overdue or failed state", h)
	}
	list, err := store.RegistrySnapshots(ctx, dir, true)
	if err != nil || !slices.Equal(list.Snapshots, first.Snapshots) {
		t.Fatal("changed old copies while busy", list, err)
	}
}

func TestSnapshotManualFailureAndReadOnlyList(t *testing.T) {
	dir, _ := healthFixture(t)
	for i := 0; i < 3; i++ {
		if _, _, err := runRoot(t, "db", "snapshot", "--config", dir, "--json"); err != nil {
			t.Fatal(err)
		}
	}
	before := cliHealth(t, dir).Snapshot
	if before.CapacityReason != "snapshot_protected" || before.Count != 3 || before.State != "ok" {
		t.Fatal(before)
	}
	if _, _, err := runRoot(t, "db", "snapshot", "--config", dir, "--json"); err == nil {
		t.Fatal("rotated a protected copy")
	}
	if _, _, err := runRoot(t, "db", "snapshot", "--list", "--config", dir, "--json"); err != nil {
		t.Fatal(err)
	}
	after := cliHealth(t, dir).Snapshot
	if after.State != "failed" || after.Reason != "snapshot_protected" || after.ConsecutiveFailures != 1 ||
		after.LastSuccessAt != before.LastSuccessAt || after.Count != 3 || after.UsedBytes != before.UsedBytes {
		t.Fatal("list hid the failed attempt or lost a copy", before, after)
	}
}

func TestSnapshotMissingRegistryStatus(t *testing.T) {
	dir := t.TempDir()
	s := snapshotScheduler{dir: dir}
	s.run(context.Background(), time.Now)
	out, _, err := runRoot(t, "status", "--config", dir, "--json")
	var r struct {
		OK     bool          `json:"ok"`
		Health health.Report `json:"business_health"`
	}
	if err == nil || json.Unmarshal([]byte(out), &r) != nil || r.OK || !r.Health.Snapshot.Missing ||
		r.Health.Snapshot.State != "failed" || r.Health.Snapshot.Reason != "registry_missing" {
		t.Fatal("first backup failure is invisible without a registry", r.Health, err)
	}
	if _, err = os.Stat(filepath.Join(dir, "registry.db")); !os.IsNotExist(err) {
		t.Fatal("missing registry created", err)
	}
}

func TestSnapshotCorruptRegistryStatus(t *testing.T) {
	dir, st := healthFixture(t)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runRoot(t, "db", "snapshot", "--config", dir, "--json"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "registry.db"), make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runRoot(t, "db", "snapshot", "--config", dir, "--json"); err == nil {
		t.Fatal("accepted corrupt source")
	}
	out, _, err := runRoot(t, "status", "--config", dir, "--json")
	var report statusReport
	if err == nil || json.Unmarshal([]byte(out), &report) != nil {
		t.Fatal("unreadable registry must leave diagnostics and a nonzero exit", err)
	}
	h := report.BusinessHealth.Snapshot
	if h.State != "failed" || h.FirstCopyFailed || h.Count != 1 || h.Reason != "registry_unreadable" || h.LastSuccessAt == 0 {
		t.Fatal(h)
	}
}

func TestSnapshotStatusDetectsChangedCopy(t *testing.T) {
	dir, _ := healthFixture(t)
	out, _, err := runRoot(t, "db", "snapshot", "--config", dir, "--json")
	var result store.SnapshotReport
	if err != nil || json.Unmarshal([]byte(out), &result) != nil || result.Created == nil {
		t.Fatal("manual backup failed", err)
	}
	if s := cliHealth(t, dir).Snapshot; s.State != "ok" || s.Count != 1 {
		t.Fatal(s)
	}
	path := result.Created.Path
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteAt([]byte("broken"), 0); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if s := cliHealth(t, dir).Snapshot; s.State != "unavailable" || s.Reason != "verification_failed" {
		t.Fatal("same-size edit hid behind a previous success", s)
	}
	if _, _, err = runRoot(t, "db", "snapshot", "--config", dir, "--json"); err == nil {
		t.Fatal("created a new snapshot after a failed ownership check")
	}
	if s := cliHealth(t, dir).Snapshot; s.State != "failed" || s.Reason != "verification_failed" || s.LastSuccessAt == 0 {
		t.Fatal("missing previous success or current failure", s)
	}
}

func TestFirstSetupCannotHideRegistryLoss(t *testing.T) {
	for _, name := range []string{"sources.yaml", "registry.db-wal", "db-snapshots", "downloads"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			if filepath.Ext(name) == "" {
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
			h := readBusinessHealth(context.Background(), dir, time.Now())
			if h.State != "degraded" || !slices.Contains(h.Warnings, "registry_unavailable") {
				t.Fatalf("history at %s treated as fresh: %+v", name, h)
			}
		})
	}
}
