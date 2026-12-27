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

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/events"
	"github.com/zhinengfan/reelkeeper/internal/health"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
	"github.com/zhinengfan/reelkeeper/internal/source/pan"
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

func cliHealth(t *testing.T, dir string) health.Report {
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
	s := health.Sample{Stage: "sync", Account: "viewer", State: "idle", Complete: true, Interval: time.Minute}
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
	a := health.Sample{Stage: "search", Source: "index", Account: "one", State: "ok", Complete: true, Interval: time.Minute}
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
	idx := slices.IndexFunc(cli.Stages, func(s health.Stage) bool { return s.Account == "one" })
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
			results <- recordBusinessHealth(dir, time.Now(), health.Sample{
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
	for i, delay := range []int64{600, 60, 0} {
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
		retry, reason := now+delay, "source_cooldown"
		if delay == 0 {
			retry, reason = 0, registry.PausedByAgent
		}
		if _, err = st.TransitionJob(ctx, job.ID, job.Version, registry.JobWaiting, registry.JobTransition{
			ResumeState: registry.JobRequested, WaitReason: reason, NextAttemptAt: &retry,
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
	s := health.Sample{Stage: "search", State: "failed", Reason: "https://fake.example/item?value=private"}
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

func TestBusinessHealthUsesSamePrivateReport(t *testing.T) {
	ctx := context.Background()
	dir, _ := healthFixture(t)
	if _, err := store.RegistrySnapshots(ctx, dir, false); err != nil {
		t.Fatal(err)
	}
	c := newSaveController(&globalOptions{config: dir}, &serveOptions{})
	app, err := newSetupApplication(c)
	if err != nil {
		t.Fatal(err)
	}
	h := newRoundHealth(dir, &config.Sources{}, time.Minute)
	retry := time.Now().Add(10 * time.Minute)
	h.index("index", bt.SearchResult{Status: bt.SearchPartial, Sources: []bt.SourceStatus{
		{IndexerID: 4, Status: bt.SourceDisabled},
		{IndexerID: 5, Status: bt.SearchFailed, Reason: "timeout", RetryAt: &retry},
		{IndexerID: 6, Status: bt.SearchOK, Returned: 2},
	}})
	h.cloud("builtin", pan.SearchReport{Partial: true, Sources: []pan.SourceStatus{{ID: "plugin:sample", Status: "ok"}}}, nil)
	h.finish("sync", stageStatus{Interval: time.Minute, Reason: "fntv_authorization_required"})
	h.finish("plan", stageStatus{Reason: "download_interval_zero"})
	h.finish("download", stageStatus{Interval: time.Minute, Reason: "transfer_unknown"})
	admin := adminStatus(t, app)
	agent, err := app.AgentStatus(ctx)
	if err != nil || agent.BusinessHealth == nil || !agent.BusinessHealth.Safe() {
		t.Fatal("missing limited health", err)
	}
	cli := cliHealth(t, dir)
	want := map[string]string{"plan": "disabled", "sync": "unauthorized", "download": "pending_review", "bt_searchindex.4": "disabled", "bt_searchindex.5": "timeout", "bt_searchindex.6": "ok", "pan_searchbuiltin": "incomplete", "pan_searchplugin.sample": "ok"}
	for _, report := range []health.Report{cli, admin.BusinessHealth, *agent.BusinessHealth} {
		if report.State != "degraded" || report.Snapshot.Count != 1 || len(report.Stages) != len(want) {
			t.Fatalf("summary %+v", report)
		}
		for _, row := range report.Stages {
			if row.State != want[row.Stage+row.Source] || row.Source == "index.5" && row.NextRetryAt != retry.Unix() {
				t.Fatalf("bad stage %+v", row)
			}
		}
	}
	agent.BusinessHealth.Stages[0].Reason = "https://bad.invalid/?private"
	if agent.BusinessHealth.Safe() {
		t.Fatal("untrusted raw diagnostic allowed")
	}
}

func TestSchedulerRecordsOnlyFinishedChecks(t *testing.T) {
	dir, _ := healthFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := saveCycle{ops: newLoopingOps(), reports: &saveReports{}, health: newRoundHealth(dir, &config.Sources{}, time.Minute)}
	s.status.Sync.block("auto_interval_zero")
	s.status.Plan.block("auto_interval_zero")
	s.status.Download.every(time.Minute, 0)
	s.run(ctx, make(chan struct{}), func(status saveStatus) {
		if status.Download.Last != 0 {
			cancel()
		}
	})
	h, err := loadHealth(dir)
	if err != nil || len(h.Stages) != 3 {
		t.Fatal(h, err)
	}
	for _, row := range h.Stages {
		if row.Stage == "download" {
			if !row.Complete || row.State != "ok" || row.LastSuccessAt == 0 {
				t.Fatal("missing execution sample", row)
			}
		} else if row.State != "disabled" || row.LastAttemptAt != 0 {
			t.Fatal("disabled stage appears active", row)
		}
	}
}

func TestServeDisabledTimersRetireStaleStages(t *testing.T) {
	env := newRoundSyncEnv(t, "sync_user_state: false")
	seedRoundSyncTitle(t, env.dir, 900001, registry.StateAvailable, "示例长片")
	old := time.Now().Add(-time.Hour)
	err := recordBusinessHealth(env.dir, old,
		health.Sample{Stage: "sync", Account: "former", State: "timeout", Reason: "timeout", Interval: time.Minute},
		health.Sample{Stage: "maintenance", State: "ok", Complete: true, Interval: time.Minute},
		health.Sample{Stage: "cms", Source: "former", State: "failed", Reason: "upstream_failed", Interval: time.Minute},
		health.Sample{Stage: "bt_search", Source: "original", State: "failed", Reason: "timeout", Interval: time.Minute},
		health.Sample{Stage: "pan_search", Source: "inactive", State: "ok", Complete: true, Interval: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runServe(ctx, &globalOptions{config: env.dir}, &serveOptions{addr: "127.0.0.1:0", autoExplicit: true, downloadExplicit: true})
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	waitForRoundSync(t, "disabled stages", 5*time.Second, func() bool {
		h, err := loadHealth(env.dir)
		return err == nil && slices.ContainsFunc(h.Stages, func(s health.Stage) bool { return s.Stage == "download" && s.State == "disabled" })
	})
	seen := map[string]bool{}
	for _, row := range readBusinessHealth(ctx, env.dir, time.Now()).Stages {
		if row.State != "disabled" || row.Account != "" || row.Source != "" || row.Stale || seen[row.Stage] {
			t.Fatalf("retired stage still active: %+v", row)
		}
		seen[row.Stage] = true
	}
	if !seen["maintenance"] || !seen["plan"] || !seen["download"] || !seen["sync"] || env.feiniu.count() != 0 {
		t.Fatal("unexpected stages or calls", seen, env.feiniu.count())
	}
}

func TestHealthAccountChangeDropsPreviousSyncOnly(t *testing.T) {
	dir, _ := healthFixture(t)
	now := time.Now()
	err := recordBusinessHealth(dir, now,
		health.Sample{Stage: "sync", Account: "former", State: "timeout", Reason: "timeout"},
		health.Sample{Stage: "search", Account: "former", Source: "index", State: "ok", Complete: true},
		health.Sample{Stage: "sync", Account: "current", State: "ok", Complete: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := recordBusinessHealth(dir, now.Add(-time.Minute), health.Sample{Stage: "sync", Account: "former", State: "ok", Complete: true}); err != nil {
		t.Fatal(err)
	}
	rows := cliHealth(t, dir).Stages
	if len(rows) != 2 || rows[0].Stage != "search" || rows[0].Account != "former" || rows[1].Stage != "sync" || rows[1].Account != "current" || rows[1].ConsecutiveFailures != 0 {
		t.Fatal(rows)
	}
}
