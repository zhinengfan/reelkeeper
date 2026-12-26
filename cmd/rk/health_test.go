//go:build linux || darwin

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/events"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func healthFixture(t *testing.T) (string, *store.Store) {
	t.Helper()
	for _, key := range []string{"FNTV_BASE", "FLYNIU_BASE", "FNTV_TOKEN", "FLYNIU_TOKEN", "RK_SOURCES"} {
		t.Setenv(key, "")
	}
	dir := t.TempDir()
	return dir, openQueueCLIStore(t, dir)
}

func cliHealth(t *testing.T, dir string) businessHealth {
	t.Helper()
	out, _, err := runRoot(t, "status", "--config", dir, "--json")
	if err != nil {
		t.Fatal(err)
	}
	var report statusReport
	if err = json.Unmarshal([]byte(out), &report); err != nil || report.BusinessHealth.State == "" {
		t.Fatal("missing business_health", err)
	}
	return report.BusinessHealth
}

func TestBusinessHealthIdleAndStale(t *testing.T) {
	ctx := context.Background()
	dir, _ := healthFixture(t)
	if _, err := store.RegistrySnapshots(ctx, dir, false); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	s := healthSample{Stage: "sync", Account: "viewer", State: "idle", Complete: true, Interval: time.Minute}
	if err := recordBusinessHealth(dir, now, s); err != nil {
		t.Fatal(err)
	}
	atBoundary := readBusinessHealth(ctx, dir, now.Add(2*time.Minute))
	if atBoundary.State != "idle" || len(atBoundary.Stages) != 1 || atBoundary.Stages[0].Stale {
		t.Fatal(atBoundary)
	}
	expired := readBusinessHealth(ctx, dir, now.Add(2*time.Minute+time.Second))
	if expired.State != "stale" || !expired.Stages[0].Stale || expired.Stages[0].State != "stale" || expired.Stages[0].LastSuccessAt != now.Unix() {
		t.Fatal(expired)
	}
	s.Complete = false
	if err := recordBusinessHealth(dir, now.Add(3*time.Minute), s); err != nil {
		t.Fatal(err)
	}
	b := cliHealth(t, dir)
	if b.State != "degraded" || b.Stages[0].State != "incomplete" || b.Stages[0].LastCompleteAt != now.Unix() {
		t.Fatal("incomplete check presented as idle", b)
	}
	s.State, s.Reason = "disabled", "auto_interval_zero"
	if err := recordBusinessHealth(dir, now.Add(4*time.Minute), s); err != nil {
		t.Fatal(err)
	}
	s.State, s.Reason, s.Complete = "ok", "", true
	if err := recordBusinessHealth(dir, now.Add(3*time.Minute+time.Second), s); err != nil {
		t.Fatal(err)
	}
	b = readBusinessHealth(ctx, dir, now.Add(time.Hour))
	if b.State != "disabled" || b.Stages[0].Stale {
		t.Fatal(b)
	}
}

func TestBusinessHealthFailuresAndRecovery(t *testing.T) {
	ctx := context.Background()
	dir, _ := healthFixture(t)
	base := time.Now().Truncate(time.Second).Add(-5 * time.Minute)
	a := healthSample{Stage: "search", Source: "index", Account: "one", State: "ok", Complete: true, Interval: time.Minute}
	b := a
	b.Account = "two"
	if err := recordBusinessHealth(dir, base, a, b); err != nil {
		t.Fatal(err)
	}
	a.State, a.Reason, a.Complete, a.Retryable = "timeout", "upstream_timeout", false, true
	a.NextStep, a.NextRetryAt = "retry_search", base.Add(10*time.Minute).Unix()
	for i := 1; i <= 3; i++ {
		if err := recordBusinessHealth(dir, base.Add(time.Duration(i)*time.Minute), a); err != nil {
			t.Fatal(err)
		}
	}
	cli := cliHealth(t, dir)
	panel := readBusinessHealth(ctx, dir, time.Now())
	if cli.State != "degraded" || len(cli.Stages) != 2 || !reflect.DeepEqual(cli.Stages, panel.Stages) {
		t.Fatal(cli, panel)
	}
	idx := slices.IndexFunc(cli.Stages, func(s stageHealth) bool { return s.Account == "one" })
	if idx < 0 || cli.Stages[1-idx].ConsecutiveFailures != 0 {
		t.Fatal("one failing account affected its peer", cli.Stages)
	}
	failed := cli.Stages[idx]
	if failed.LastSuccessAt != base.Unix() || failed.LastCompleteAt != base.Unix() || failed.LastAttemptAt != base.Unix()+180 ||
		failed.ConsecutiveFailures != 3 || failed.Reason != "upstream_timeout" || !failed.Retryable ||
		failed.NextStep != "retry_search" || failed.NextRetryAt != a.NextRetryAt {
		t.Fatal(failed)
	}
	b.Account = a.Account
	when := base.Add(4 * time.Minute)
	if err := recordBusinessHealth(dir, when, b); err != nil {
		t.Fatal(err)
	}
	if err := recordBusinessHealth(dir, base, a); err != nil {
		t.Fatal(err)
	}
	after := cliHealth(t, dir)
	if len(after.Stages) != 2 {
		t.Fatal(after)
	}
	row := after.Stages[idx]
	if row.Account != "one" || row.ConsecutiveFailures != 0 || row.RecoveredAt != when.Unix() || row.Reason != "" || row.NextRetryAt != 0 {
		t.Fatal(row)
	}
}

func TestBusinessHealthConcurrentWriters(t *testing.T) {
	dir, _ := healthFixture(t)
	results := make(chan error, 4)
	for _, name := range []string{"sync", "plan", "download"} {
		go func(stage string) {
			results <- recordBusinessHealth(dir, time.Now(), healthSample{
				Stage: stage, State: "ok", Complete: true, Interval: time.Minute,
			})
		}(name)
	}
	go func() {
		s := snapshotScheduler{dir: dir}
		s.run(context.Background(), time.Now)
		results <- nil
	}()
	for i := 0; i < cap(results); i++ {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	b := cliHealth(t, dir)
	if b.State != "ok" || len(b.Stages) != 3 || b.Snapshot.Count != 1 || b.Snapshot.LastSuccessAt == 0 {
		t.Fatal("lost a concurrent health update", b)
	}
}

func TestBusinessHealthSourceProbeHistory(t *testing.T) {
	ctx := context.Background()
	dir, st := healthFixture(t)
	for _, ok := range []bool{true, false, false} {
		if err := events.RecordSourceProbe(ctx, st, events.SourceProbe{Site: "demo", Kind: "cms", OK: ok, Detail: "private details"}); err != nil {
			t.Fatal(err)
		}
	}
	b := readBusinessHealth(ctx, dir, time.Now().Add(2*defaultAutoInterval+time.Second))
	if len(b.Stages) != 1 || !b.Stages[0].Stale || b.Stages[0].ConsecutiveFailures != 2 ||
		b.Stages[0].LastSuccessAt == 0 || b.Stages[0].Reason != "probe_failed" {
		t.Fatal(b)
	}
	body, err := json.Marshal(b)
	if err != nil || strings.Contains(string(body), "private details") || strings.Contains(string(body), dir) {
		t.Fatal("health exposed raw probe or file details", err)
	}
}

func TestBusinessHealthWaitingJobs(t *testing.T) {
	ctx := context.Background()
	dir, st := healthFixture(t)
	now := time.Now().Unix()
	var oldest int64
	for i, delay := range []int64{600, 60} {
		job, err := st.CreateJob(ctx, registry.DownloadJob{
			TMDBID: int64(40 + i), MediaType: "movie", CreatedAt: now - 120 + int64(i), TargetQuality: "1080p",
			Authorization: registry.JobAuthorizationManual,
		})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			oldest = job.ID
		}
		retry := now + delay
		if _, err = st.TransitionJob(ctx, job.ID, job.Version, registry.JobWaiting, registry.JobTransition{
			ResumeState: registry.JobRequested, WaitReason: "source_cooldown", NextAttemptAt: &retry,
		}); err != nil {
			t.Fatal(err)
		}
	}
	b := cliHealth(t, dir)
	if b.OldestWaiting == nil || b.OldestWaiting.ID != oldest || b.OldestWaiting.CreatedAt != now-120 || b.NextRetryAt != now+60 {
		t.Fatal(b)
	}
}

func TestBusinessHealthPrivateAndReadOnly(t *testing.T) {
	dir, _ := healthFixture(t)
	root := healthDirectory(dir)
	if b := cliHealth(t, dir); !b.Snapshot.Missing || b.Snapshot.State != "missing" || b.State != "degraded" {
		t.Fatal(b)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatal("status created a health directory", err)
	}
	s := healthSample{Stage: "search", State: "failed", Reason: "https://fake.example/item?value=private"}
	if err := recordBusinessHealth(dir, time.Now(), s); err == nil {
		t.Fatal("accepted raw error")
	}
	s.Reason = "unavailable"
	if err := recordBusinessHealth(dir, time.Now(), s); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "current.json")
	if st, err := os.Lstat(path); err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("health status is not private", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "test")
	if err := os.WriteFile(target, []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if err := recordBusinessHealth(dir, time.Now(), s); err == nil {
		t.Fatal("followed untrusted state")
	}
	if b := cliHealth(t, dir); !slices.Contains(b.Warnings, "health_history_unavailable") {
		t.Fatal(b)
	}
	if raw, err := os.ReadFile(target); err != nil || string(raw) != "unchanged" {
		t.Fatal("changed unrelated data", err)
	}
}
