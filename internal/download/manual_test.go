package download

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type ManualDryRun struct {
	ManualEpisode
	Candidates []CandidateView `json:"candidates"`
}

func (r *Runner) PlanEpisode(ctx context.Context, now time.Time, tmdbID int64, season, episode int) (ManualPlan, error) {
	batch, err := r.PlanEpisodes(ctx, now, ManualRequest{TMDBID: tmdbID, Season: season, Episodes: []int{episode}})
	if err != nil {
		return ManualPlan{}, err
	}
	return batch.Plans[0], nil
}

func (r *Runner) PlanEpisodeDryRun(ctx context.Context, now time.Time, tmdbID int64, season, episode int) (ManualDryRun, error) {
	batch, err := r.PlanEpisodes(ctx, now, ManualRequest{TMDBID: tmdbID, Season: season, Episodes: []int{episode}, DryRun: true})
	if err != nil {
		return ManualDryRun{}, err
	}
	return ManualDryRun{ManualEpisode: batch.Plans[0].ManualEpisode, Candidates: batch.Candidates}, nil
}

func manualPlan(t *testing.T, f *fixture) ManualPlan {
	t.Helper()
	plan, err := f.runner(t).PlanEpisode(f.ctx, f.now, 101, 1, 1)
	if err != nil {
		t.Fatalf("PlanEpisode: %v", err)
	}
	return plan
}

func assertNoExternalCalls(t *testing.T, f *fixture) {
	t.Helper()
	search, submit, inspect, files, hydrate, cancel, deleteCount := f.adapter.counts()
	if search != 0 || submit != 0 || inspect != 0 || files != 0 || hydrate != 0 || cancel != 0 || deleteCount != 0 {
		t.Fatalf("external counts = %d/%d/%d/%d/%d/%d/%d, want all zero",
			search, submit, inspect, files, hydrate, cancel, deleteCount)
	}
}

func TestPlanEpisodeManualBypassesAutoButKeepsNoIntent(t *testing.T) {
	f := newFixture(t)
	f.policy.cfg.Auto = false // the explicit command is the authorization
	plan := manualPlan(t, f)
	if !plan.Created || plan.Job.Authorization != registry.JobAuthorizationManual {
		t.Fatalf("plan = %+v, want a newly created manual job", plan)
	}
	if plan.Job.IntentID != nil || plan.Job.IntentRevision != nil {
		t.Fatalf("manual job carries a save intent: %+v", plan.Job)
	}
	if plan.TargetQuality != "1080p" || len(plan.Titles) == 0 {
		t.Fatalf("plan evidence = %+v", plan.ManualEpisode)
	}
	assertNoExternalCalls(t, f)

	again := manualPlan(t, f)
	if again.Created || again.Job.ID != plan.Job.ID || again.Job.Authorization != registry.JobAuthorizationManual {
		t.Fatalf("duplicate plan = %+v, want the same job (Created=false)", again)
	}
	if len(f.jobs(t)) != 1 {
		t.Fatalf("jobs = %d, want 1", len(f.jobs(t)))
	}
	assertNoExternalCalls(t, f)
}

func TestPlanEpisodeManualGateTable(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*fixture)
	}{
		{"route_stream", func(f *fixture) {
			f.policy.decisions[101] = rules.RouteDecision{Action: rules.ActionStream, Download: false}
		}},
		{"bt_not_allowed", func(f *fixture) {
			f.policy.decisions[101] = rules.RouteDecision{Action: rules.ActionDownload, Download: true, DownloadKinds: []string{"pan"}}
		}},
		{"withdrawal", func(f *fixture) {
			if _, _, err := f.st.AddWithdrawal(f.ctx, registry.Withdrawal{TMDBID: 101, Scope: "episode", Season: intPtr(1), Episode: intPtr(1)}); err != nil {
				t.Fatal(err)
			}
		}},
		{"exclusion", func(f *fixture) {
			if _, _, err := f.st.AddExclusion(f.ctx, registry.LocalSaveExclusion{TMDBID: 101, MediaType: "tv", Season: intPtr(1), Episode: intPtr(1), Reason: "owner"}); err != nil {
				t.Fatal(err)
			}
		}},
		{"local_file_present", func(f *fixture) {
			path := filepath.Join(f.mediaRoot, "tv", "测试剧 (2024)", "测试剧 S01E01.1080p.mkv")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("exists"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tc.setup(f)
			_, err := f.runner(t).PlanEpisode(f.ctx, f.now, 101, 1, 1)
			if err == nil {
				t.Fatal("PlanEpisode succeeded although a gate should block it")
			}
			if len(f.jobs(t)) != 0 {
				t.Fatalf("jobs = %+v, want none", f.jobs(t))
			}
			assertNoExternalCalls(t, f)
		})
	}
}

func TestPlanEpisodeManualRejectsMissingAndUnairedEpisode(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		f := newFixture(t)
		if _, err := f.runner(t).PlanEpisode(f.ctx, f.now, 101, 2, 1); err == nil {
			t.Fatal("accepted an episode that is not in the registry")
		}
		assertNoExternalCalls(t, f)
	})
	t.Run("unaired", func(t *testing.T) {
		f := newFixture(t)
		future := "20991231"
		if err := f.st.UpsertEpisode(f.ctx, &registry.Episode{TMDBID: 101, Season: 1, Episode: 1, AirDate: &future}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.runner(t).PlanEpisode(f.ctx, f.now, 101, 1, 1); err == nil {
			t.Fatal("accepted an unaired episode")
		}
		assertNoExternalCalls(t, f)
	})
}

func TestAdvanceJobOnlyAdvancesItsTarget(t *testing.T) {
	f := newFixture(t)
	// An intent job for another episode is created first, so it sorts
	// before the manual job in RunDue. Advancing the manual job must leave it
	// untouched even though a full RunDue would pick the lower id.
	intent, err := f.st.GetSaveIntent(f.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	intentJob, err := f.st.CreateJob(f.ctx, registry.DownloadJob{
		TMDBID: 101, MediaType: "tv", Season: intPtr(1), Episode: intPtr(2),
		TargetQuality: "720p", State: registry.JobRequested,
		Authorization: registry.JobAuthorizationIntent, IntentID: int64Ptr(intent.ID), IntentRevision: int64Ptr(intent.Revision),
	})
	if err != nil {
		t.Fatal(err)
	}
	manual := manualPlan(t, f)
	if manual.Job.ID <= intentJob.ID {
		t.Fatalf("job ids: intent=%d manual=%d", intentJob.ID, manual.Job.ID)
	}
	runner := f.runner(t)
	out, step, err := runner.AdvanceJob(f.ctx, manual.Job.ID)
	if err != nil {
		t.Fatalf("AdvanceJob: %v", err)
	}
	if out.State != registry.JobSearching || step.JobID != manual.Job.ID {
		t.Fatalf("advanced = %+v step=%+v", out, step)
	}
	stillRequested, err := f.st.GetJob(f.ctx, intentJob.ID)
	if err != nil || stillRequested.State != registry.JobRequested {
		t.Fatalf("unrelated job changed: %+v err=%v", stillRequested, err)
	}
}

func TestManualJobRunsThroughSharedPipelineAndLeavesNoIntent(t *testing.T) {
	f := newFixture(t)
	plan := manualPlan(t, f)
	runner := f.runner(t)
	var job registry.DownloadJob
	for i := 0; i < 12; i++ {
		var err error
		job, _, err = runner.AdvanceJob(f.ctx, plan.Job.ID)
		if err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		if job.State == registry.JobCompleted || job.State == registry.JobFailed {
			break
		}
	}
	if job.State != registry.JobCompleted {
		t.Fatalf("job state = %s, want completed", job.State)
	}
	intents, err := f.st.ListSaveIntents(f.ctx, 101, true)
	if err != nil || len(intents) != 1 {
		t.Fatalf("save intents = %+v err=%v (the fixture's original intent must be the only one)", intents, err)
	}
	artifacts, err := f.st.ListArtifactsFiltered(f.ctx, store.ArtifactFilter{TMDBID: 101})
	if err != nil {
		t.Fatal(err)
	}
	var produced []registry.Artifact
	for _, artifact := range artifacts {
		if artifact.TaskID != nil && *artifact.TaskID == plan.Job.ID {
			produced = append(produced, artifact)
		}
	}
	if len(produced) != 1 || produced[0].Path == nil || produced[0].Format == nil || produced[0].Bytes == nil || *produced[0].Bytes <= 0 {
		t.Fatalf("artifacts = %+v, want one with task_id/format/bytes", produced)
	}
	search, submit, inspect, files, hydrate, cancel, deleteCount := f.adapter.counts()
	t.Logf("fake adapter counts search/submit/inspect/files/hydrate/cancel/delete = %d/%d/%d/%d/%d/%d/%d",
		search, submit, inspect, files, hydrate, cancel, deleteCount)
	if search < 1 || submit < 1 || inspect < 1 || files < 1 || hydrate < 1 {
		t.Fatalf("external counts = %d/%d/%d/%d/%d/%d/%d, want search/submit/inspect/files/hydrate",
			search, submit, inspect, files, hydrate, cancel, deleteCount)
	}
	if cancel != 0 || deleteCount != 0 {
		t.Fatalf("cancel=%d delete=%d, want zero (qB task and data are retained)", cancel, deleteCount)
	}
}

func TestManualJobDoesNotAutoRepairAfterFileDeletion(t *testing.T) {
	f := newFixture(t)
	plan := manualPlan(t, f)
	runner := f.runner(t)
	job, _, err := runner.AdvanceJob(f.ctx, plan.Job.ID)
	if err != nil {
		t.Fatal(err)
	}
	_ = job
	var completed registry.DownloadJob
	for i := 0; i < 12; i++ {
		completed, _, err = runner.AdvanceJob(f.ctx, plan.Job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if completed.State == registry.JobCompleted || completed.State == registry.JobFailed {
			break
		}
	}
	if completed.State != registry.JobCompleted {
		t.Fatalf("state = %s, want completed", completed.State)
	}
	if err := os.Remove(f.finalPath); err != nil {
		t.Fatal(err)
	}
	intent, err := f.st.GetSaveIntent(f.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CancelSaveIntent(f.ctx, intent.ID, intent.Revision); err != nil {
		t.Fatal(err)
	}
	// A manual job is a one-shot authorization. With no save intent for the
	// coordinate, the planner must not create a repair job on the next round.
	report, err := runner.Plan(f.ctx, f.now)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Created) != 0 || len(report.Waiting) != 0 {
		t.Fatalf("plan after deletion = %+v, want no repair job", report)
	}
	intents, _ := f.st.ListSaveIntents(f.ctx, 101, true)
	if len(intents) != 1 {
		t.Fatalf("save intents = %d, want the fixture's original one only", len(intents))
	}
}

func TestAdvanceJobWaitsUntilNextAttemptAt(t *testing.T) {
	f := newFixture(t)
	plan := manualPlan(t, f)
	runner := f.runner(t)
	job, _, err := runner.AdvanceJob(f.ctx, plan.Job.ID)
	if err != nil || job.State != registry.JobSearching {
		t.Fatalf("first step = %+v err=%v", job, err)
	}
	// Force a waiting state with a future resume time; the command-level
	// timeout loop relies on AdvanceJob being a no-op until that time.
	future := f.now.Add(time.Hour).Unix()
	job, err = f.st.TransitionJob(f.ctx, job.ID, job.Version, registry.JobWaiting, registry.JobTransition{
		ResumeState: registry.JobSearching, WaitReason: "test", NextAttemptAt: &future,
	})
	if err != nil {
		t.Fatal(err)
	}
	out, step, err := runner.AdvanceJob(f.ctx, job.ID)
	if err != nil || out.State != registry.JobWaiting || step.Reason != "waiting" {
		t.Fatalf("waiting step = %+v %+v err=%v", out, step, err)
	}
}

type unavailablePlanLog struct{ Store }

func (unavailablePlanLog) AppendDownloadPlan(context.Context, string, any) error {
	return errors.New("private-plan-log-error")
}

func TestManualBatchReportsMissingHistoryWithoutAbortingJobs(t *testing.T) {
	f := newFixture(t)
	f.cfg.Store = unavailablePlanLog{f.st}
	batch, err := f.runner(t).PlanEpisodes(f.ctx, f.now, ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{1, 999}})
	if err != nil || len(batch.Plans) != 2 || !batch.Plans[0].Created || batch.Plans[1].SkipReason != "episode_unregistered" || len(batch.Warnings) != 1 || strings.Contains(batch.Warnings[0], "private") {
		t.Fatalf("manual batch after log failure = %+v err=%v", batch, err)
	}
}

type failedIndex struct{ *fakeAdapter }

func (failedIndex) Search(_ context.Context, q SearchQuery) ([]Candidate, error) {
	err := errors.New("GET https://private.test/download?apikey=private-key: invalid request")
	q.Observe("Test Show S01", 0, err)
	return nil, err
}

func TestManualPreviewHidesServiceFailure(t *testing.T) {
	f := newFixture(t)
	f.cfg.Adapter = failedIndex{f.adapter}
	batch, err := f.runner(t).PlanEpisodes(f.ctx, f.now, ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{1}, DryRun: true})
	if err == nil || strings.Contains(err.Error(), "private") || !batch.Partial || len(batch.Queries) != 1 || len(f.jobs(t)) > 0 {
		t.Fatalf("failed preview: %+v error=%v", batch, err)
	}
}
