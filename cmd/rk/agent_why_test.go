package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/download/decision"
	"github.com/zhinengfan/reelkeeper/internal/panel"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func queryAgentWhy(t *testing.T, app *setupApplication, title int64, episode int) panel.AgentReport {
	t.Helper()
	d := panel.AgentDraft{Action: panel.ActionWhy, TMDBID: title, Season: 2, Episode: episode}
	report, err := app.AgentPreview(context.Background(), panel.Change[panel.AgentDraft]{Draft: &d})
	if err != nil || report.Why == nil || !report.Safe() {
		t.Fatal("missing or unsafe restricted explanation", err)
	}
	return report
}

func createWhyJob(t *testing.T, st *store.Store, episode, generation int, route string) registry.DownloadJob {
	t.Helper()
	job, err := st.CreateJob(context.Background(), registry.DownloadJob{
		TMDBID: 52, MediaType: "tv", Season: intPtrCLI(2), Episode: &episode,
		Authorization: registry.JobAuthorizationManual, TargetQuality: "1080p", AttemptNo: generation, Route: route,
	})
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func TestRestrictedAgentWhyNoJob(t *testing.T) {
	ctx := context.Background()
	app, st, env := agentFixture(t)
	if err := st.UpsertEpisode(ctx, &registry.Episode{TMDBID: 51, Season: 2, Episode: 2, AirDate: strPtr("29990101")}); err != nil {
		t.Fatal(err)
	}
	d := panel.AgentDraft{Action: panel.ActionSubmit, TMDBID: 51, Season: 2, Episode: 2}
	plan, err := app.AgentApply(ctx, agentChange(t, app, "future", d))
	if err != nil || plan.JobID != 0 || plan.Reason != "episode_unaired" || plan.Why != nil {
		t.Fatal("planner did not record the unaired episode", err)
	}
	intents, err := st.ListSaveIntents(ctx, 51, false)
	if err != nil || len(intents) != 1 {
		t.Fatal("missing save plan", err)
	}
	intent := intents[0]
	if err := decision.Record(ctx, st, decision.Round{TMDBID: 51, Season: 2, Episodes: []decision.Episode{
		{Episode: 1, IntentID: &intent.ID, IntentRevision: &intent.Revision, Authorization: "intent", Outcome: "not_searched", Reason: "route_permission"},
		{Episode: 3, IntentID: &intent.ID, IntentRevision: &intent.Revision, Authorization: "intent", Outcome: "not_searched", Reason: "favorite_unmatched"},
	}}); err != nil {
		t.Fatal(err)
	}
	searches, devices := env.counts()
	for _, tc := range []struct {
		title        int64
		episode      int
		reason, next string
	}{
		{51, 1, "route_permission", "review_plan"},
		{51, 2, "episode_unaired", "await_plan"},
		{51, 3, "favorite_unmatched", "review_plan"},
		{52, 1, "intent_missing", "explicit_authorization"},
		{52, 4, "episode_unregistered", "check_registration"},
		{53, 1, "title_unregistered", "check_registration"},
	} {
		r := queryAgentWhy(t, app, tc.title, tc.episode)
		if r.JobID != 0 || r.Version != 0 || r.State != "" || r.Reason != tc.reason ||
			*r.Why != (panel.AgentWhy{Reason: tc.reason, NextStep: tc.next}) {
			t.Errorf("why for %d E%d = %+v, expected %s and %s", tc.title, tc.episode, r.Why, tc.reason, tc.next)
		}
	}
	if _, err := st.PauseSaveIntent(ctx, intent.ID, intent.Revision); err != nil {
		t.Fatal(err)
	}
	if got := queryAgentWhy(t, app, 51, 2); got.Reason != "intent_paused" || got.Why.NextStep != "review_plan" {
		t.Fatal("historical plan overrode a current denial")
	}
	if jobs, err := st.ListJobs(ctx, store.JobFilter{}); err != nil || len(jobs) != 0 {
		t.Fatal("why created jobs", err)
	}
	if n, d := env.counts(); searches != n || !maps.Equal(devices, d) {
		t.Fatal("why contacted a service")
	}
}

func TestRestrictedAgentWhyQueuedAndPaused(t *testing.T) {
	ctx := context.Background()
	app, st, _ := agentFixture(t)
	for _, tc := range []struct {
		episode         int
		route, instance string
	}{
		{1, `{"kinds":["bt"],"instance":"original","save_path":"/fixture-private","category":"fixture-private"}`, "original"},
		{2, "", ""},
		{3, `{"kinds":["pan"],"instance":"unrelated","drives":[{"id":"other"}]}`, ""},
		{4, `{"kinds":["bt"],"instance":"https://storage.example/fixture-private"}`, ""},
	} {
		job := createWhyJob(t, st, tc.episode, 0, tc.route)
		r := queryAgentWhy(t, app, 52, tc.episode)
		want := panel.AgentWhy{NextStep: "run_executor", InstanceID: tc.instance}
		if tc.instance != "" {
			want.Channel = "bt"
		}
		if r.DefaultDownloaderID != "library" || r.JobID != job.ID || *r.Why != want {
			t.Fatalf("incorrect pre-submission binding for E%d", tc.episode)
		}
		pause := panel.AgentDraft{Action: panel.ActionPause, JobID: job.ID, IfVersion: job.Version}
		paused, err := app.AgentApply(ctx, agentChange(t, app, fmt.Sprintf("hold-%d", tc.episode), pause))
		if err != nil || paused.Why != nil {
			t.Fatal("pause failed or returned extra fields", err)
		}
		r = queryAgentWhy(t, app, 52, tc.episode)
		want.Reason, want.NextStep = registry.PausedByAgent, "resume_job"
		if r.Reason != registry.PausedByAgent || r.Version != paused.Version || *r.Why != want {
			t.Fatal("pause lost the original binding or promised a retry")
		}
	}
}

func TestRestrictedAgentWhyPauseAndClosedProbe(t *testing.T) {
	ctx := context.Background()
	app, st, _ := agentFixture(t)
	job := createWhyJob(t, st, 1, 1, "")
	a, err := st.CreateAttempt(ctx, registry.DownloadAttempt{
		JobID: job.ID, DownloaderKind: "bt", DownloaderInstanceID: "origin", SubmissionState: "confirmed",
		LastSeenAt: int64PtrCLI(1700000000),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []registry.JobState{registry.JobSearching, registry.JobQueued, registry.JobDownloading, registry.JobWaiting} {
		opts := registry.JobTransition{}
		if state == registry.JobWaiting {
			opts = registry.JobTransition{ResumeState: registry.JobDownloading, WaitReason: "manual_pause", NextAttemptAt: int64PtrCLI(1700000900)}
		}
		job, err = st.TransitionJob(ctx, job.ID, job.Version, state, opts)
		if err != nil {
			t.Fatal(err)
		}
	}
	paused := queryAgentWhy(t, app, 52, 1)
	if paused.Why.Reason != "manual_pause" || paused.Why.NextStep != "check_downloader" || paused.Why.NextCheckAt != 0 {
		t.Fatal("manual pause promised a retry")
	}
	if _, err := st.TransitionJob(ctx, job.ID, job.Version, registry.JobCanceled, registry.JobTransition{}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordRecoveryProbe(ctx, a, 1700001000, false); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("probe from before cancellation returned %v, want version conflict", err)
	}
	a, err = st.GetAttempt(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordRecoveryProbe(ctx, a, 1700001000, false); err != nil {
		t.Fatal(err)
	}
	closed := queryAgentWhy(t, app, 52, 1)
	if closed.State != "canceled" || closed.Why.Reason != "action_open" || closed.Why.NextStep != "check_downloader" ||
		closed.Why.NextCheckAt != 0 || closed.Why.LastSeenAt != 0 {
		t.Fatal("canceled job promised a retry or treated an inconclusive probe as a sighting")
	}
}

func TestRestrictedAgentWhyUsesCurrentGeneration(t *testing.T) {
	ctx := context.Background()
	app, st, _ := agentFixture(t)
	old := createWhyJob(t, st, 1, 1, "")
	if _, err := st.TransitionJob(ctx, old.ID, old.Version, registry.JobFailed, registry.JobTransition{ErrorClass: "external_conflict"}); err != nil {
		t.Fatal(err)
	}
	job := createWhyJob(t, st, 1, 2, "")
	const seen, next int64 = 1700000000, 1700000900
	for _, a := range []registry.DownloadAttempt{
		{JobID: old.ID, Generation: 1, FailureClass: strPtr("selection_pending"), DownloaderInstanceID: "old-job"},
		{JobID: job.ID, Generation: 1, FailureClass: strPtr("selection_pending"), DownloaderInstanceID: "old-generation"},
		{JobID: job.ID, Generation: 3, DownloaderInstanceID: "other-generation", LastSeenAt: int64PtrCLI(seen + 10)},
	} {
		a.DownloaderKind, a.SubmissionState = "bt", "confirmed"
		if _, err := st.CreateAttempt(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	waiting, err := st.TransitionJob(ctx, job.ID, job.Version, registry.JobWaiting, registry.JobTransition{
		ResumeState: registry.JobRequested, WaitReason: "capacity", NextAttemptAt: int64PtrCLI(next),
	})
	if err != nil {
		t.Fatal(err)
	}
	r := queryAgentWhy(t, app, 52, 1)
	want := panel.AgentWhy{Reason: "capacity", NextStep: "check_environment", NextCheckAt: next}
	if r.JobID != job.ID || r.Version != waiting.Version || r.Reason != want.NextStep || *r.Why != want {
		t.Fatal("historical or unmatched generation supplied a diagnosis or timestamp")
	}
	current, err := st.CreateAttempt(ctx, registry.DownloadAttempt{
		JobID: job.ID, Generation: 2, DownloaderKind: "bt", DownloaderInstanceID: "origin", SubmissionState: "confirmed",
		LastSeenAt: int64PtrCLI(seen), UpdatedAt: seen + 23, ExternalID: strPtr("fixture-private"), Tags: strPtr("fixture-private"),
	})
	if err != nil {
		t.Fatal(err)
	}
	r = queryAgentWhy(t, app, 52, 1)
	want.AttemptID, want.Channel, want.InstanceID, want.SubmissionState, want.LastSeenAt = current.ID, "bt", "origin", "confirmed", seen
	if r.JobID != job.ID || r.Version != waiting.Version || *r.Why != want {
		t.Fatalf("wrong job or attempt evidence %+v", r.Why)
	}
}

func TestRestrictedAgentWhyDeliveryTimes(t *testing.T) {
	app, st, _ := agentFixture(t)
	const seen = 1700000000
	for n, tc := range []struct {
		kind, state, channel string
		lastSeen             int64
	}{
		{"pan", "transfer_confirmed", "pan", seen},
		{"pan", "fetch_confirmed", "pan", 0},
		{registry.DeliveryBTFile, "fetch_confirmed", "bt", 0},
	} {
		job := createWhyJob(t, st, n+1, 1, "")
		attempt, err := st.CreateAttempt(context.Background(), registry.DownloadAttempt{
			JobID: job.ID, DownloaderKind: tc.kind, DownloaderInstanceID: "origin",
			SubmissionState: "confirmed", ExternalState: &tc.state, LastSeenAt: int64PtrCLI(seen),
		})
		if err != nil {
			t.Fatal(err)
		}
		why := queryAgentWhy(t, app, 52, n+1).Why
		if why.Channel != tc.channel || why.AttemptID != attempt.ID || why.InstanceID != "origin" || why.LastSeenAt != tc.lastSeen {
			t.Fatalf("wrong external observation for %s %s", tc.kind, tc.state)
		}
	}
}

func TestRestrictedAgentWhyOmitsPrivateEvidence(t *testing.T) {
	ctx := context.Background()
	app, st, _ := agentFixture(t)
	hash := strings.Repeat("a", 40)
	for ep, instance := range []string{"https://storage.example/fixture-private", hash, "fixture-private"} {
		job := createWhyJob(t, st, ep+1, 1, `{"kinds":["bt"],"instance":"not-the-attempt","share_ref":"fixture-private"}`)
		a, err := st.CreateAttempt(ctx, registry.DownloadAttempt{
			JobID: job.ID, Generation: 1, DownloaderKind: "bt", DownloaderInstanceID: instance,
			SubmissionState: "submitted", LastSeenAt: int64PtrCLI(1700000000), CandidateSnapshot: strPtr("fixture-private"),
			ExternalID: &hash, ExternalState: strPtr("fixture-private"), Tags: strPtr("fixture-private"),
			SavePath: strPtr("/fixture-private"), FailureClass: strPtr("looks_like_a_code"),
		})
		if err != nil {
			t.Fatal(err)
		}
		failed, err := st.TransitionJob(ctx, job.ID, job.Version, registry.JobFailed, registry.JobTransition{
			ErrorClass: "looks_like_a_code", ErrorDetail: "https://storage.example/fixture-private",
		})
		if err != nil {
			t.Fatal(err)
		}
		r := queryAgentWhy(t, app, 52, ep+1)
		raw, err := json.Marshal(r)
		if err != nil || r.Version != failed.Version || *r.Why != (panel.AgentWhy{
			NextStep: "check_downloader", AttemptID: a.ID, Channel: "bt", SubmissionState: "submitted",
		}) {
			t.Fatal("untrusted data or an unproven time entered the explanation")
		}
		for _, private := range []string{hash, "fixture-private", "looks_like_a_code", "not-the-attempt", "://", "last_seen_at", "next_check_at"} {
			if strings.Contains(string(raw), private) {
				t.Fatal("private evidence or unknown time leaked in JSON")
			}
		}
	}
}

func TestStepReviewResume(t *testing.T) {
	for _, tc := range []struct {
		reason, next string
		step         registry.JobState
	}{
		{registry.SubmissionReview, "check_downloader", registry.JobQueued},
		{registry.VerificationReview, "check_environment", registry.JobVerifying},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			for _, client := range []string{"agent", "cli", "revoked"} {
				t.Run(client, func(t *testing.T) {
					ctx := context.Background()
					a, st, _ := agentFixture(t)
					d := panel.AgentDraft{Action: panel.ActionSubmit, TMDBID: 51, Season: 2, Episode: 2}
					add, err := a.AgentApply(ctx, agentChange(t, a, "submit", d))
					if err != nil {
						t.Fatal(err)
					}
					j, err := st.GetJob(ctx, add.JobID)
					if err != nil || j.IntentID == nil {
						t.Fatal("missing original job", err)
					}
					for _, state := range []registry.JobState{registry.JobSearching, registry.JobQueued, registry.JobDownloading, registry.JobVerifying} {
						j, err = st.TransitionJob(ctx, j.ID, j.Version, state, registry.JobTransition{})
						if err != nil {
							t.Fatal(err)
						}
						if j.State == tc.step {
							break
						}
					}
					zero := int64(0)
					j, err = st.TransitionJob(ctx, j.ID, j.Version, registry.JobWaiting, registry.JobTransition{WaitReason: tc.reason, ResumeState: tc.step, NextAttemptAt: &zero, StepFailed: true})
					if err != nil || !j.Paused() || j.StepFailures != 1 {
						t.Fatal("review not held", err)
					}
					another := createWhyJob(t, st, 1, 0, "")
					due := int64(2100000000)
					if _, err = st.TransitionJob(ctx, another.ID, another.Version, registry.JobWaiting, registry.JobTransition{WaitReason: "capacity", ResumeState: another.State, NextAttemptAt: &due}); err != nil {
						t.Fatal(err)
					}
					report := queryAgentWhy(t, a, 51, 2)
					if report.Why.NextStep != tc.next || report.Why.Reason != tc.reason || report.Why.NextCheckAt != 0 {
						t.Fatalf("why=%+v", report.Why)
					}
					status, err := a.AgentStatus(ctx)
					if err != nil || status.BusinessHealth == nil || !slices.Contains(status.BusinessHealth.Warnings, tc.reason) || status.BusinessHealth.NextRetryAt != due {
						t.Fatal("review obscured scheduled work", err)
					}
					if client == "revoked" {
						if _, err = st.CancelSaveIntent(ctx, *j.IntentID, *j.IntentRevision); err != nil {
							t.Fatal(err)
						}
					}
					if client != "cli" {
						c := agentChange(t, a, "retry", panel.AgentDraft{Action: panel.ActionRetry, JobID: j.ID, IfVersion: j.Version})
						if _, err = a.AgentApply(ctx, c); client == "agent" && err != nil || client == "revoked" && !errors.Is(err, panel.ErrDenied) {
							t.Fatalf("agent retry: %v", err)
						}
					}
					if client != "agent" {
						cmd, _ := commandBuffer()
						err = executeDownloadRetry(cmd, &downloadRuntime{jobs: st}, &globalOptions{}, &downloadOptions{jobID: j.ID})
						if client == "cli" && err != nil || client == "revoked" && !errors.Is(err, store.ErrRetryDenied) {
							t.Fatalf("cli retry: %v", err)
						}
					}
					got, err := st.GetJob(ctx, j.ID)
					if err != nil {
						t.Fatal(err)
					}
					if client == "revoked" {
						if !got.Paused() || got.Version != j.Version {
							t.Fatal("revoked review changed")
						}
					} else if got.State != tc.step || got.StepFailures != 0 || got.AttemptNo != j.AttemptNo {
						t.Fatalf("resumed %s with %d step failures", got.State, got.StepFailures)
					}
				})
			}
		})
	}
}
