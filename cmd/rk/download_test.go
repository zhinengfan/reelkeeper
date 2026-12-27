package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/download"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// fakeDownloadOps is the counting executor seam: every delegation test uses a
// fresh instance, so the fake counts below are exact and no Prowlarr/qB call
// can escape the process. rounds records the round id each call saw, parallel
// to calls, so a test can pin that one caller invocation is one round.
type fakeDownloadOps struct {
	calls      []string
	rounds     []string
	runErr     error
	recovery   download.RecoveryReport
	recoverErr error
	cancelJob  registry.DownloadJob
	cancelErr  error
	lastLimit  int
}

func (f *fakeDownloadOps) RunDue(ctx context.Context, limit int) (download.RunReport, error) {
	f.calls = append(f.calls, "RunDue")
	f.rounds = append(f.rounds, rklog.RoundFrom(ctx))
	f.lastLimit = limit
	if f.runErr != nil {
		return download.RunReport{}, f.runErr
	}
	return download.RunReport{Advanced: 1, Steps: []download.JobStep{{JobID: 7, From: registry.JobRequested, To: registry.JobSearching}}}, nil
}

func (f *fakeDownloadOps) Recover(ctx context.Context) (download.RecoveryReport, error) {
	f.calls = append(f.calls, "Recover")
	f.rounds = append(f.rounds, rklog.RoundFrom(ctx))
	return f.recovery, f.recoverErr
}

func (f *fakeDownloadOps) Cancel(_ context.Context, jobID, version int64) (registry.DownloadJob, error) {
	f.calls = append(f.calls, fmt.Sprintf("Cancel:%d@%d", jobID, version))
	if f.cancelErr != nil {
		return registry.DownloadJob{}, f.cancelErr
	}
	out := f.cancelJob
	if out.ID == 0 {
		out.ID = jobID
	}
	out.State = registry.JobCanceled
	return out, nil
}

func (f *fakeDownloadOps) Plan(context.Context, time.Time) (download.PlanReport, error) {
	f.calls = append(f.calls, "Plan")
	return download.PlanReport{}, nil
}

func commandBuffer() (*cobra.Command, *bytes.Buffer) {
	cmd := &cobra.Command{Use: "test"}
	// A bare command has no ctx until Execute runs; ExecuteC guarantees a
	// non-nil ctx, so tests mimic that here instead of guarding for nil.
	cmd.SetContext(context.Background())
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	return cmd, &out
}

func newDownloadTestStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func seedDownloadJob(t *testing.T, s *store.Store, tmdbID int64, state registry.JobState) registry.DownloadJob {
	t.Helper()
	season, episode := 1, 2
	ctx := context.Background()
	job, err := s.CreateJob(ctx, registry.DownloadJob{
		TMDBID: tmdbID, MediaType: "tv", Season: &season, Episode: &episode,
		TargetQuality: "1080p", Authorization: registry.JobAuthorizationManual,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	if state == registry.JobRequested {
		return job
	}
	if state == registry.JobFailed {
		job, err = s.TransitionJob(ctx, job.ID, job.Version, registry.JobFailed,
			registry.JobTransition{ErrorClass: "no_candidate", ErrorDetail: "all candidates rejected"})
		if err != nil {
			t.Fatalf("TransitionJob(failed): %v", err)
		}
		return job
	}
	for _, next := range []registry.JobState{
		registry.JobSearching, registry.JobQueued, registry.JobDownloading,
		registry.JobVerifying, registry.JobIngesting, registry.JobCompleted,
	} {
		job, err = s.TransitionJob(ctx, job.ID, job.Version, next, registry.JobTransition{})
		if err != nil {
			t.Fatalf("TransitionJob(%s): %v", next, err)
		}
		if next == state {
			return job
		}
	}
	t.Fatalf("unsupported seed state %s", state)
	return job
}

func TestDownloadRunDelegatesOnceWithBoundedLimit(t *testing.T) {
	fake := &fakeDownloadOps{}
	cmd, out := commandBuffer()
	opts := &downloadOptions{once: true, limit: 2}
	if err := executeDownloadRun(cmd, &downloadRuntime{ops: fake}, &globalOptions{}, opts); err != nil {
		t.Fatalf("executeDownloadRun: %v", err)
	}
	if len(fake.calls) != 1 || fake.calls[0] != "RunDue" || fake.lastLimit != 2 {
		t.Fatalf("fake calls = %v, limit=%d; want exactly one bounded RunDue", fake.calls, fake.lastLimit)
	}
	if !strings.Contains(out.String(), "advanced=1") {
		t.Fatalf("run output = %q", out.String())
	}

	fake2 := &fakeDownloadOps{}
	cmd2, _ := commandBuffer()
	if err := runDownloadOnce(cmd2, &globalOptions{}, &downloadOptions{limit: 1}, func(*globalOptions, bool, string) (*downloadRuntime, error) {
		t.Error("resolved runtime before validating --once")
		return &downloadRuntime{ops: fake2}, nil
	}); err == nil ||
		!strings.Contains(err.Error(), "--once") {
		t.Fatalf("run without --once: err=%v", err)
	}
	if len(fake2.calls) != 0 {
		t.Fatalf("run without --once called executor: %v", fake2.calls)
	}
}

func TestDownloadReconcileRecoversBeforeRunDue(t *testing.T) {
	fake := &fakeDownloadOps{recovery: download.RecoveryReport{Ingests: 2, Reconciled: 3}}
	cmd, out := commandBuffer()
	if err := executeDownloadReconcile(cmd, &downloadRuntime{ops: fake}, &globalOptions{}, &downloadOptions{}); err != nil {
		t.Fatalf("executeDownloadReconcile: %v", err)
	}
	if len(fake.calls) != 2 || fake.calls[0] != "Recover" || fake.calls[1] != "RunDue" {
		t.Fatalf("reconcile order = %v, want Recover then RunDue", fake.calls)
	}
	if !strings.Contains(out.String(), "recovered=2 reconciled=3") {
		t.Fatalf("reconcile output = %q", out.String())
	}
}

// TestDownloadReconcileSharesOneRound pins that one `rk download reconcile`
// invocation is one round in the log: the entry point stamps the round id once,
// so Recover and RunDue see the same id — each of them only fills in a missing
// id internally, and that derived context never reaches back to the caller.
func TestDownloadReconcileSharesOneRound(t *testing.T) {
	fake := &fakeDownloadOps{}
	cmd, _ := commandBuffer()
	if err := executeDownloadReconcile(cmd, &downloadRuntime{ops: fake}, &globalOptions{}, &downloadOptions{}); err != nil {
		t.Fatalf("executeDownloadReconcile: %v", err)
	}
	if len(fake.rounds) != 2 || fake.rounds[0] == "" || fake.rounds[0] != fake.rounds[1] {
		t.Fatalf("rounds = %v, want one shared non-empty round for Recover then RunDue", fake.rounds)
	}
}

// TestRunDownloadRoundSharesOneRound pins the same for the serve download tick:
// the recover pass and the due pass are one round, and a caller that already
// stamped the round (a test harness, a future wrapper) keeps its id.
func TestRunDownloadRoundSharesOneRound(t *testing.T) {
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	fake := &fakeDownloadOps{}
	run := func(parent context.Context, ops downloadOps) {
		ctx, cancel := context.WithCancel(parent)
		defer cancel()
		cycle := saveCycle{ops: ops}
		cycle.status.Download.every(time.Minute, 0)
		cycle.run(ctx, nil, func(state saveStatus) {
			if state.Download.Last > 0 {
				cancel()
			}
		})
	}
	run(context.Background(), fake)
	if len(fake.rounds) != 2 || fake.rounds[0] == "" || fake.rounds[0] != fake.rounds[1] {
		t.Fatalf("rounds = %v, want one shared non-empty round for recover then due", fake.rounds)
	}

	fake2 := &fakeDownloadOps{}
	stamped := rklog.WithRound(context.Background(), "round-xyz")
	run(stamped, fake2)
	if len(fake2.rounds) != 2 || fake2.rounds[0] != "round-xyz" || fake2.rounds[1] != "round-xyz" {
		t.Fatalf("rounds = %v, want the caller's round on both passes", fake2.rounds)
	}
}

func TestDownloadRunAndReconcileJSON(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*cobra.Command, *downloadRuntime, *globalOptions, *downloadOptions) error
	}{
		{"run", executeDownloadRun},
		{"reconcile", executeDownloadReconcile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, out := commandBuffer()
			opts := &downloadOptions{once: true, limit: 1}
			rt := &downloadRuntime{ops: &fakeDownloadOps{}}
			if err := tc.run(cmd, rt, &globalOptions{json: true}, opts); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			var document map[string]any
			if err := json.Unmarshal(out.Bytes(), &document); err != nil {
				t.Fatalf("%s JSON %q: %v", tc.name, out.String(), err)
			}
		})
	}
}

type casConflictStore struct {
	downloadJobStore
}

func (s casConflictStore) TransitionJob(context.Context, int64, int64, registry.JobState, registry.JobTransition) (registry.DownloadJob, error) {
	return registry.DownloadJob{}, fmt.Errorf("cas: %w", store.ErrVersionConflict)
}

func TestDownloadRetryIllegalStateAndCAS(t *testing.T) {
	s := newDownloadTestStore(t)
	requested := seedDownloadJob(t, s, 401, registry.JobRequested)
	if err := s.CreateTitle(context.Background(), &registry.Title{TMDBID: 402, MediaType: "tv", State: registry.StateWatching}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertEpisode(context.Background(), &registry.Episode{TMDBID: 402, Season: 1, Episode: 2}); err != nil {
		t.Fatal(err)
	}
	failed := seedDownloadJob(t, s, 402, registry.JobFailed)
	rt := &downloadRuntime{jobs: s}

	cmd, _ := commandBuffer()
	err := executeDownloadRetry(cmd, rt, &globalOptions{}, &downloadOptions{jobID: requested.ID})
	if err == nil || !strings.Contains(err.Error(), "Only failed jobs or steps awaiting review can be retried") {
		t.Fatalf("retry on %s: err=%v", requested.State, err)
	}

	cmd, out := commandBuffer()
	if err := executeDownloadRetry(cmd, rt, &globalOptions{json: true}, &downloadOptions{jobID: failed.ID}); err != nil {
		t.Fatalf("retry failed job: %v", err)
	}
	var result struct {
		From registry.JobState `json:"from"`
		To   registry.JobState `json:"to"`
	}
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("decode retry JSON: %v", err)
	}
	if result.From != registry.JobFailed || result.To != registry.JobRequested {
		t.Fatalf("retry result = %+v", result)
	}
	current, err := s.GetJob(context.Background(), failed.ID)
	if err != nil || current.State != registry.JobRequested || current.Version != failed.Version+1 {
		t.Fatalf("job after retry = %+v err=%v", current, err)
	}

	failed2 := seedDownloadJob(t, s, 403, registry.JobFailed)
	cmd, _ = commandBuffer()
	err = executeDownloadRetry(cmd, &downloadRuntime{jobs: casConflictStore{downloadJobStore: s}},
		&globalOptions{}, &downloadOptions{jobID: failed2.ID})
	if err == nil || !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("retry lost CAS: err=%v", err)
	}
}

func TestDownloadRetryLeavesMalformedLegacyJobFailed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "registry.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	failed := seedDownloadJob(t, s, 42, registry.JobFailed)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var trigger string
	if err := raw.QueryRow("SELECT sql FROM sqlite_schema WHERE name='download_job_grant_immutable'").Scan(&trigger); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`DROP TRIGGER download_job_grant_immutable; UPDATE download_job SET authorization = 'manual', intent_id = 7, intent_revision = 1 WHERE id = ?`, failed.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(trigger); err != nil {
		t.Fatal(err)
	}

	root := newRootCmd()
	root.SetArgs([]string{"--config", dir, "download", "retry", "--job-id", fmt.Sprint(failed.ID)})
	root.SetOut(new(bytes.Buffer))
	root.SetErr(new(bytes.Buffer))
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "invalid authorization") {
		t.Errorf("retry error = %v", err)
	}
	ctx := context.Background()
	after, err := s.GetJob(ctx, failed.ID)
	if err != nil || after.State != registry.JobFailed || after.Version != failed.Version {
		t.Errorf("after retry state=%s version=%d err=%v; want failed version=%d", after.State, after.Version, err, failed.Version)
	}
	if _, err := s.CreateJob(ctx, registry.DownloadJob{
		TMDBID: failed.TMDBID, MediaType: failed.MediaType, Season: failed.Season, Episode: failed.Episode,
		TargetQuality: failed.TargetQuality, Authorization: registry.JobAuthorizationManual,
	}); err != nil {
		t.Errorf("create corrected job: %v", err)
	}
}

func TestDownloadListShowReadOnlyAndExposeEvidence(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	s, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	job := seedDownloadJob(t, s, 401, registry.JobFailed)
	attempt, err := s.CreateAttempt(context.Background(), registry.DownloadAttempt{
		JobID: job.ID, SubmissionState: registry.SubmissionConfirmed,
		ExternalID: strPtr("aabbcc"), ExternalState: strPtr("downloading"),
	})
	if err != nil {
		t.Fatalf("CreateAttempt: %v", err)
	}
	season, episode := 1, 2
	_, err = s.PrepareIngest(context.Background(), registry.LibraryIngest{
		AttemptID: attempt.ID, MediaType: "tv", TMDBID: job.TMDBID,
		Season: &season, Episode: &episode, StagingPath: filepath.Join(dir, "stage", "x.mkv"),
		StagedDev: 1, StagedIno: 2, StagedSHA256: "abc123", FinalPath: "/media/show/S01E02.mkv",
	})
	if err != nil {
		t.Fatalf("PrepareIngest: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	global := &globalOptions{config: dir, json: true}
	cmd, out := commandBuffer()
	if err := executeDownloadList(cmd, &downloadRuntime{jobs: reopenStore(t, dir)}, global, &downloadOptions{}); err != nil {
		t.Fatalf("list: %v", err)
	}
	var list struct {
		Jobs []downloadJobView `json:"jobs"`
	}
	if err := json.Unmarshal(out.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Jobs) != 1 || list.Jobs[0].State != registry.JobFailed ||
		list.Jobs[0].Version != job.Version || len(list.Jobs[0].Attempts) != 1 ||
		len(list.Jobs[0].Ingests) != 1 {
		t.Fatalf("list jobs = %+v", list.Jobs)
	}

	cmd, out = commandBuffer()
	if err := executeDownloadShow(cmd, &downloadRuntime{jobs: reopenStore(t, dir)}, global,
		&downloadOptions{jobID: job.ID}); err != nil {
		t.Fatalf("show: %v", err)
	}
	var show downloadJobView
	if err := json.Unmarshal(out.Bytes(), &show); err != nil {
		t.Fatalf("decode show: %v", err)
	}
	if show.ErrorClass == nil || *show.ErrorClass == "" || show.Attempts[0].SubmissionState != registry.SubmissionConfirmed ||
		show.Ingests[0].State != string(registry.IngestPrepared) {
		t.Fatalf("show view = %+v", show)
	}

	human, _, err := runRK(t, "--config", dir, "download", "show", "--job-id", fmt.Sprint(job.ID))
	if err != nil || !strings.Contains(human, "intent=- revision=-") {
		t.Fatalf("show without save plan: %q, %v", human, err)
	}

	missing := filepath.Join(t.TempDir(), "empty")
	listOut, _, err := runRK(t, "--config", missing, "download", "list")
	if err == nil || !strings.Contains(err.Error(), "registry.db") {
		t.Fatalf("list on missing DB: err=%v stdout=%q", err, listOut)
	}
	if _, err := os.Stat(filepath.Join(missing, "registry.db")); !os.IsNotExist(err) {
		t.Fatalf("read-only list created registry.db: %v", err)
	}
	_, _, err = runRK(t, "--config", missing, "download", "show", "--job-id", "1")
	if err == nil || !strings.Contains(err.Error(), "registry.db") {
		t.Fatalf("show on missing DB: err=%v", err)
	}
}

func TestDownloadCancelDelegatesToRunner(t *testing.T) {
	fake := &fakeDownloadOps{cancelJob: registry.DownloadJob{ID: 9, State: registry.JobCanceled, Version: 4}}
	cmd, out := commandBuffer()
	rt := &downloadRuntime{ops: fake, jobs: newDownloadTestStore(t)}
	if err := executeDownloadCancel(cmd, rt, &globalOptions{}, &downloadOptions{jobID: 9, revision: 3}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if len(fake.calls) != 1 || fake.calls[0] != "Cancel:9@3" {
		t.Fatalf("cancel calls = %v", fake.calls)
	}
	if !strings.Contains(out.String(), "torrent and files retained") {
		t.Fatalf("cancel output = %q", out.String())
	}
}

func reopenStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func strPtr(value string) *string { return &value }

func TestDownloadSubcommandsThroughCobraWithFakeRunner(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      []string
		wantCalls []string
		wantErr   string
	}{
		{"run once", []string{"run", "--once", "--limit", "3", "--json"}, []string{"RunDue"}, ""},
		{"run requires once", []string{"run", "--json"}, nil, "--once"},
		{"reconcile", []string{"reconcile", "--json"}, []string{"Recover", "RunDue"}, ""},
		{"cancel", []string{"cancel", "--job-id", "9", "--revision", "3", "--json"}, []string{"Cancel:9@3"}, ""},
		{"list", []string{"list", "--json"}, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newDownloadTestStore(t)
			fake := &fakeDownloadOps{cancelJob: registry.DownloadJob{ID: 9}}
			global := &globalOptions{}
			resolver := func(*globalOptions, bool, string) (*downloadRuntime, error) {
				return &downloadRuntime{ops: fake, jobs: s}, nil
			}
			root := &cobra.Command{Use: "rk", SilenceUsage: true, SilenceErrors: true}
			root.PersistentFlags().StringVar(&global.config, "config", "", "")
			root.PersistentFlags().BoolVar(&global.json, "json", false, "")
			root.AddCommand(newDownloadCmdWithResolver(global, resolver))
			var out bytes.Buffer
			root.SetOut(&out)
			root.SetErr(&bytes.Buffer{})
			root.SetArgs(append([]string{"download"}, tc.args...))
			err := root.Execute()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("%v: err=%v, want %q", tc.args, err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatalf("%v: %v", tc.args, err)
			}
			if len(fake.calls) != len(tc.wantCalls) {
				t.Fatalf("%v: calls=%v, want %v", tc.args, fake.calls, tc.wantCalls)
			}
			for i, want := range tc.wantCalls {
				if fake.calls[i] != want {
					t.Fatalf("%v: calls=%v, want %v", tc.args, fake.calls, tc.wantCalls)
				}
			}
			if tc.wantErr == "" && !json.Valid(out.Bytes()) {
				t.Fatalf("%v: --json output is not JSON: %q", tc.args, out.String())
			}
		})
	}
}
