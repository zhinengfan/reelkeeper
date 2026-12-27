package download

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestRevokedCapacityWaitReleasesEpisode(t *testing.T) {
	f := newFixture(t)
	f.cfg.Capacity = fakeCapacity{}
	job := f.plan(t).Created[0]
	f.policy.cfg.Auto = false
	f.cfg.Now = func() time.Time { return time.Unix(*job.NextAttemptAt, 0) }
	report, err := f.runner(t).RunDue(f.ctx, 1)
	if err != nil || len(report.Steps) != 1 || report.Steps[0].From != registry.JobWaiting || report.Steps[0].To != registry.JobFailed {
		t.Fatalf("%+v %v", report, err)
	}
	if !manualPlan(t, f).Created {
		t.Fatal("episode still occupied")
	}
}

type unavailableTitle struct{ Store }

func (s unavailableTitle) GetTitle(context.Context, int64) (*registry.Title, error) {
	return nil, context.DeadlineExceeded
}

func TestManualWaitingVerification(t *testing.T) {
	for _, tick := range []bool{true, false} {
		f := newFixture(t)
		f.cfg.Policy = writeDownloadFixtureRules(t, f, false)
		e := newE2EServers(t, f)
		e.expectNewTorrent()
		attachE2EAdapter(t, f, e, e2eVerifier{})
		manualPlan(t, f)
		r := f.runner(t)
		j := f.runUntil(t, r, registry.JobVerifying, 6)
		w, err := r.wait(f.ctx, j, "capacity", "", f.now)
		if err != nil {
			t.Fatal(err)
		}
		r.cfg.Store = unavailableTitle{f.st}
		got, _, err := r.AdvanceJob(f.ctx, w.ID)
		if !errors.Is(err, context.DeadlineExceeded) || got.Version != w.Version {
			t.Fatalf("temporary failure changed job %+v %v", got, err)
		}
		r.cfg.Store = f.st
		if tick {
			if _, _, err := f.st.AddWithdrawal(f.ctx, registry.Withdrawal{TMDBID: 101, Scope: "episode", Season: intPtr(1), Episode: intPtr(1)}); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(filepath.Join(f.root, "rules.yaml"), []byte("routing:\n  - action: stream\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if tick {
			_, err = r.RunDue(f.ctx, 1)
		} else {
			_, _, err = r.AdvanceJob(f.ctx, w.ID)
		}
		_, adds, deletes := e.counts()
		if _, statErr := os.Stat(f.finalPath); !os.IsNotExist(statErr) || adds != 1 || deletes != 0 {
			t.Fatalf("path=%v adds=%d deletes=%d", statErr, adds, deletes)
		}
		if err != nil || f.jobs(t)[0].State != registry.JobFailed {
			t.Fatalf("revoked wait %+v %v", f.jobs(t), err)
		}
	}
}

func TestRevokedUnknownSubmissionStaysTracked(t *testing.T) {
	f := newFixture(t)
	f.adapter.autoState = false
	f.adapter.states = map[string]ExternalState{}
	f.adapter.submitErr = context.DeadlineExceeded
	f.plan(t)
	j := f.runUntil(t, f.runner(t), registry.JobWaiting, 4)
	f.policy.cfg.Auto = false
	f.cfg.Now = func() time.Time { return time.Unix(*j.NextAttemptAt, 0) }
	_, _, before, _, _, _, _ := f.adapter.counts()
	got, step, err := f.runner(t).AdvanceJob(f.ctx, j.ID)
	_, submit, inspect, _, _, _, _ := f.adapter.counts()
	if err != nil || step.Reason != "add_unknown" || got.State != registry.JobWaiting || *got.NextAttemptAt <= *j.NextAttemptAt || inspect != before+1 || submit != 1 {
		t.Fatalf("%+v %+v %v inspect=%d submit=%d", got, step, err, inspect, submit)
	}
	a, err := f.runner(t).latestAttempt(f.ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.adapter.states[*a.ExternalID] = ExternalState{SavePath: f.savePath, Category: "rk-tv", Tags: []string{*a.Tags}}
	f.cfg.Now = func() time.Time { return time.Unix(*got.NextAttemptAt, 0) }
	final, _, err := f.runner(t).AdvanceJob(f.ctx, j.ID)
	tracked, readErr := f.st.GetAttempt(f.ctx, a.ID)
	if err != nil || readErr != nil || final.State != registry.JobFailed || tracked.SubmissionState != registry.SubmissionConfirmed || f.adapter.submit != 1 {
		t.Fatalf("job=%+v attempt=%+v %v %v", final, tracked, err, readErr)
	}
}

func TestCapacityResumeRechecksIntentAndRoute(t *testing.T) {
	for _, mode := range []string{"valid", "paused", "canceled", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			f.cfg.Policy = writeDownloadFixtureRules(t, f, true)
			f.cfg.Capacity = fakeCapacity{}
			j := f.plan(t).Created[0]
			f.cfg.Now = func() time.Time { return time.Unix(*j.NextAttemptAt, 0) }
			r := f.runner(t)
			var err error
			want := registry.JobFailed
			switch mode {
			case "valid":
				want = registry.JobRequested
			case "paused":
				_, err = f.st.PauseSaveIntent(f.ctx, *j.IntentID, *j.IntentRevision)
			case "canceled":
				_, err = f.st.CancelSaveIntent(f.ctx, *j.IntentID, *j.IntentRevision)
			case "disabled":
				writeDownloadFixtureRules(t, f, false)
			}
			if err != nil {
				t.Fatal(err)
			}
			got, step, err := r.AdvanceJob(f.ctx, j.ID)
			if err != nil || step.From != registry.JobWaiting || got.State != want || got.Version != j.Version+1 {
				t.Fatalf("job=%+v step=%+v err=%v", got, step, err)
			}
		})
	}
}

func TestWaitingIngestRespectsCommitBoundary(t *testing.T) {
	for _, boundary := range []string{"ordinary", "prepared", "published", "transaction_b_after"} {
		t.Run(boundary, func(t *testing.T) {
			var f *fixture
			if boundary == "ordinary" {
				f = newFixture(t)
				f.plan(t)
				runUpgradeTo(t, f, "published")
			} else {
				f = managedOriginal(t)
				startManagedUpgrade(t, f)
				if boundary == "transaction_b_after" {
					f.cfg.Hooks = &faultHooks{boundary: boundary, err: errors.New("interrupt")}
				}
				runUpgradeTo(t, f, boundary)
			}
			jobs := f.jobs(t)
			r := f.runner(t)
			j, err := r.wait(f.ctx, jobs[len(jobs)-1], "capacity", "", f.now)
			if err != nil {
				t.Fatal(err)
			}
			f.policy.decisions[101] = rules.RouteDecision{Action: rules.ActionStream}
			got, _, err := r.AdvanceJob(f.ctx, j.ID)
			if err != nil {
				t.Fatal(err)
			}
			if boundary == "ordinary" {
				if got.State != registry.JobWaiting || got.WaitReason == nil || *got.WaitReason != "registration_review" ||
					upgradeLedger(t, f, 1).ArtifactID != nil || upgradeBytes(t, f.finalPath) != upgradeBytes(t, f.sourcePath) || f.scan.count() != 0 {
					t.Fatal("published file must wait for review after revocation")
				}
				return
			}
			next := upgradeIngest(t, f)
			if boundary == "transaction_b_after" {
				if next.State != registry.IngestCommitted || next.CleanedAt == nil || got.State != registry.JobCompleted || upgradeBytes(t, next.FinalPath) != upgradeBody {
					t.Fatalf("committed upgrade %+v", next)
				}
			} else if boundary == "published" {
				if next.State != registry.IngestPublished || got.State != registry.JobWaiting || upgradeBytes(t, next.FinalPath) != upgradeBody ||
					upgradeBytes(t, f.finalPath) != upgradeBytes(t, f.sourcePath) {
					t.Fatal("both files must survive a revoked upgrade")
				}
			} else {
				if next.State != registry.IngestRolledBack || got.State != registry.JobFailed || upgradeBytes(t, f.finalPath) != upgradeBytes(t, f.sourcePath) {
					t.Fatalf("revoked upgrade %+v", next)
				}
				if _, err := os.Lstat(next.FinalPath); !os.IsNotExist(err) {
					t.Fatal("revoked link survived")
				}
			}
			if boundary != "prepared" && upgradeBytes(t, *next.RollbackArchivePath) != upgradeBytes(t, f.sourcePath) {
				t.Fatal("original backup lost")
			}
		})
	}
}

type unavailablePath struct{ Library }

func (unavailablePath) ExpectedPath(*registry.Title, int, int, string, string) (string, error) {
	return "", context.DeadlineExceeded
}

func TestUpgradeReadFailureKeepsPublishedLink(t *testing.T) {
	f := managedOriginal(t)
	startManagedUpgrade(t, f)
	runUpgradeTo(t, f, "published")
	r := f.runner(t)
	r.cfg.Library = unavailablePath{r.cfg.Library}
	j := f.jobs(t)[1]
	got, _, err := r.AdvanceJob(f.ctx, j.ID)
	next := upgradeIngest(t, f)
	if !errors.Is(err, context.DeadlineExceeded) || got.Version != j.Version || next.State != registry.IngestPublished || upgradeBytes(t, next.FinalPath) != upgradeBody {
		t.Fatalf("job=%+v ingest=%+v err=%v", got, next, err)
	}
	runUpgradeTo(t, f, "completed")
}

func TestSeasonPackAuthorizesEachGrant(t *testing.T) {
	f, a := packFixture(t)
	f.policy.cfg.AllowPack = rules.PackAuto
	a.addPack(t, f, "mixed", 1, 2)
	f.plan(t)
	if _, err := f.runner(t).PlanEpisode(f.ctx, f.now, 101, 1, 2); err != nil {
		t.Fatal(err)
	}
	r := f.runner(t)
	for range 2 {
		if report, err := r.RunDue(f.ctx, 1); err != nil || len(report.Errors) > 0 {
			t.Fatalf("%+v %v", report, err)
		}
	}
	jobs := f.jobs(t)
	if len(jobs) != 2 || jobs[0].State != registry.JobDownloading || jobs[1].State != registry.JobDownloading || jobs[0].Authorization == jobs[1].Authorization || a.search != 1 {
		t.Fatalf("jobs=%+v searches=%d", jobs, a.search)
	}
}

type badGrant struct {
	Store
	kind registry.JobAuthorization
}

func (s badGrant) GetJob(ctx context.Context, id int64) (registry.DownloadJob, error) {
	j, err := s.Store.GetJob(ctx, id)
	j.Authorization = s.kind
	if s.kind == registry.JobAuthorizationIntent {
		j.IntentID, j.IntentRevision = nil, nil
	}
	return j, err
}

func TestExecutionRejectsMalformedGrant(t *testing.T) {
	for _, kind := range []registry.JobAuthorization{"", registry.JobAuthorizationManual, registry.JobAuthorizationIntent} {
		f := newFixture(t)
		j := f.plan(t).Created[0]
		r := f.runner(t)
		r.cfg.Store = badGrant{f.st, kind}
		got, _, err := r.AdvanceJob(f.ctx, j.ID)
		if err != nil || got.State != registry.JobFailed {
			t.Fatalf("%q: %+v %v", kind, got, err)
		}
		assertNoExternalCalls(t, f)
	}
}

type unavailableWithdrawals struct{ Store }

func (unavailableWithdrawals) ListWithdrawals(context.Context, int64) ([]registry.Withdrawal, error) {
	return nil, context.DeadlineExceeded
}

type unavailableExclusions struct{ Store }

func (unavailableExclusions) ListExclusions(context.Context, int64, bool) ([]registry.LocalSaveExclusion, error) {
	return nil, context.DeadlineExceeded
}

type unavailableLocal struct{ Store }

func (unavailableLocal) ListArtifactsFiltered(context.Context, store.ArtifactFilter) ([]registry.Artifact, error) {
	return nil, context.DeadlineExceeded
}

func TestPendingSubmissionSurvivesReadErrors(t *testing.T) {
	f := newFixture(t)
	f.cfg.Hooks = &faultHooks{boundary: "submitted_before", err: errors.New("interrupt")}
	f.plan(t)
	r := f.runner(t)
	j := f.runUntil(t, r, registry.JobQueued, 3)
	for _, st := range []Store{unavailableWithdrawals{f.st}, unavailableExclusions{f.st}, unavailableLocal{f.st}} {
		r.cfg.Store = st
		got, _, err := r.AdvanceJob(f.ctx, j.ID)
		if !errors.Is(err, context.DeadlineExceeded) || got.Version != j.Version || got.State != registry.JobQueued || f.adapter.submit != 0 {
			t.Fatalf("%T: %+v %v", st, got, err)
		}
	}
	r.cfg.Store = f.st
	r.cfg.Policy = writeDownloadFixtureRules(t, f, true)
	if err := os.WriteFile(filepath.Join(f.root, "rules.yaml"), []byte("download: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	got, _, err := r.AdvanceJob(f.ctx, j.ID)
	if err == nil || deniedGrant(err) || got.Version != j.Version || f.adapter.submit != 0 {
		t.Fatalf("policy: %+v %v", got, err)
	}
}

type unavailablePublisher struct{ Library }

func (unavailablePublisher) Publish(context.Context, string, string, PreparedFile) (PublishedFile, error) {
	return PublishedFile{}, context.DeadlineExceeded
}

func TestPublishTimeoutPreservesPreparedUpgrade(t *testing.T) {
	for _, existing := range []bool{false, true} {
		f := managedOriginal(t)
		startManagedUpgrade(t, f)
		runUpgradeTo(t, f, "prepared")
		next := upgradeIngest(t, f)
		if existing {
			if err := os.Link(f.finalPath, *next.RollbackArchivePath); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(next.StagingPath, next.FinalPath); err != nil {
				t.Fatal(err)
			}
		}
		r := f.runner(t)
		r.cfg.Library = unavailablePublisher{r.cfg.Library}
		j := f.jobs(t)[1]
		got, _, err := r.AdvanceJob(f.ctx, j.ID)
		if !errors.Is(err, context.DeadlineExceeded) || got.Version != j.Version || upgradeIngest(t, f).State != registry.IngestPrepared {
			t.Fatalf("existing=%v job=%+v err=%v", existing, got, err)
		}
		if upgradeBytes(t, next.StagingPath) != upgradeBody || (existing && upgradeBytes(t, next.FinalPath) != upgradeBody) || upgradeBytes(t, *next.RollbackArchivePath) != upgradeBytes(t, f.finalPath) {
			t.Fatal("temporary publish failure lost upgrade files")
		}
		runUpgradeTo(t, f, "completed")
	}
}

func TestRevokedPackPeerAfterConfirmationCrash(t *testing.T) {
	for _, mode := range []string{"stream", "withdraw"} {
		t.Run(mode, func(t *testing.T) {
			f, a := packFixture(t)
			hash := a.addPack(t, f, "A", 11, 14)
			ids := packJobs(t, f, 12, 13)
			packStep(t, f, ids, 0)
			r := f.runner(t)
			r.cfg.Store = &casConflictStore{Store: f.st, jobID: ids[1]}
			if _, _, err := r.AdvanceJob(f.ctx, ids[0], ids...); !errors.Is(err, store.ErrVersionConflict) {
				t.Fatal(err)
			}
			peer := f.jobs(t)[1]
			attempt, err := r.latestAttempt(f.ctx, peer.ID)
			if err != nil || peer.State != registry.JobQueued || attempt.SubmissionState != registry.SubmissionConfirmed || attempt.SubmittedAt != nil {
				t.Fatalf("job=%+v attempt=%+v err=%v", peer, attempt, err)
			}
			var want []int
			wantStops := 1
			if mode == "stream" {
				f.policy.decisions[101] = rules.RouteDecision{Action: rules.ActionStream}
			} else {
				want = []int{12}
				wantStops = 0
				if _, _, err := f.st.AddWithdrawal(f.ctx, registry.Withdrawal{TMDBID: 101, Scope: "episode", Season: intPtr(1), Episode: intPtr(13)}); err != nil {
					t.Fatal(err)
				}
				state := a.states[hash]
				foreign := state
				foreign.Tags = []string{"reelkeeper", "job-1"}
				a.states[hash] = foreign
				writes := a.writes
				waiting := packStep(t, f, ids, 1)
				if waiting.State != registry.JobWaiting || waiting.WaitReason == nil || *waiting.WaitReason != "add_unknown" || waiting.NextAttemptAt == nil || a.writes != writes || a.stops != 0 {
					t.Fatalf("unproven peer=%+v writes=%d stops=%d", waiting, a.writes, a.stops)
				}
				a.states[hash] = state
				f.cfg.Now = func() time.Time { return time.Unix(*waiting.NextAttemptAt, 0) }
			}
			got := packStep(t, f, ids, 1)
			if got.State != registry.JobFailed || got.ErrorClass == nil || *got.ErrorClass != "authorization" || f.jobs(t)[0].State != registry.JobDownloading {
				t.Fatalf("jobs=%+v", f.jobs(t))
			}
			if !slices.Equal(a.selected(hash), want) || a.submit != 1 || a.starts != 1 || a.stops != wantStops {
				t.Fatalf("selected=%v adds=%d starts=%d stops=%d", a.selected(hash), a.submit, a.starts, a.stops)
			}
		})
	}
}

func TestRevokedQueuedRetryRecognizesPriorSubmission(t *testing.T) {
	f := managedOriginal(t)
	startManagedUpgrade(t, f)
	runUpgradeTo(t, f, "prepared")
	f.policy.decisions[101] = rules.RouteDecision{Action: rules.ActionStream}
	runUpgradeTo(t, f, "rolled_back")
	delete(f.policy.decisions, 101)
	job := f.jobs(t)[1]
	if _, err := f.st.TransitionJob(f.ctx, job.ID, job.Version, registry.JobRequested, registry.JobTransition{}); err != nil {
		t.Fatal(err)
	}
	r := f.runner(t)
	r.cfg.Store = &casConflictStore{Store: f.st, jobID: job.ID}
	if _, _, err := r.AdvanceJob(f.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.AdvanceJob(f.ctx, job.ID); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("confirmation = %v", err)
	}
	a, err := r.latestAttempt(f.ctx, job.ID)
	if err != nil || a.SubmissionState != registry.SubmissionConfirmed || a.SubmittedAt != nil {
		t.Fatalf("attempt=%+v err=%v", a, err)
	}
	f.policy.decisions[101] = rules.RouteDecision{Action: rules.ActionStream}
	got, step, err := f.runner(t).AdvanceJob(f.ctx, job.ID)
	if err != nil || got.State != registry.JobFailed || step.Reason != "authorization" || f.adapter.submit != 2 {
		t.Fatalf("job=%+v step=%+v adds=%d err=%v", got, step, f.adapter.submit, err)
	}
}

type unavailableAliases struct{ Store }

func (unavailableAliases) ListAliasesByTitle(context.Context, int64) ([]store.AliasRef, error) {
	return nil, context.DeadlineExceeded
}

func TestAliasTimeoutStopsPlanningAndSearch(t *testing.T) {
	f := newFixture(t)
	r := f.runner(t)
	r.cfg.Store = unavailableAliases{f.st}
	if _, err := r.PlanEpisode(f.ctx, f.now, 101, 1, 1); !errors.Is(err, context.DeadlineExceeded) || len(f.jobs(t)) != 0 {
		t.Fatalf("plan error=%v jobs=%+v", err, f.jobs(t))
	}
	f.plan(t)
	job := f.runUntil(t, f.runner(t), registry.JobSearching, 2)
	if _, _, err := r.AdvanceJob(f.ctx, job.ID); !errors.Is(err, context.DeadlineExceeded) || f.jobs(t)[0].Version != job.Version {
		t.Fatalf("search error=%v jobs=%+v", err, f.jobs(t))
	}
	assertNoExternalCalls(t, f)
}

func TestAliasTimeoutPreservesWaitingJobAndPublishedUpgrade(t *testing.T) {
	for _, stage := range []string{"verifying", "published"} {
		t.Run(stage, func(t *testing.T) {
			var f *fixture
			if stage == "published" {
				f = managedOriginal(t)
				startManagedUpgrade(t, f)
			} else {
				f = newFixture(t)
				f.plan(t)
			}
			if err := f.st.PutAlias(f.ctx, "Alternate Name", 101, "confirmed"); err != nil {
				t.Fatal(err)
			}
			f.adapter.candidates[0].Title = "Alternate Name S01E01 " + f.adapter.candidates[0].Quality + " WEB-DL"
			if stage == "published" {
				runUpgradeTo(t, f, "published")
			} else {
				f.runUntil(t, f.runner(t), registry.JobVerifying, 7)
			}
			jobs := f.jobs(t)
			r := f.runner(t)
			waiting, err := r.wait(f.ctx, jobs[len(jobs)-1], "capacity", "", f.now)
			if err != nil {
				t.Fatal(err)
			}
			r.cfg.Store = unavailableAliases{f.st}
			_, _, err = r.AdvanceJob(f.ctx, waiting.ID)
			saved, readErr := f.st.GetJob(f.ctx, waiting.ID)
			if !errors.Is(err, context.DeadlineExceeded) || readErr != nil || saved.State != registry.JobWaiting || saved.Version != waiting.Version {
				t.Fatalf("job=%+v err=%v read=%v", saved, err, readErr)
			}
			want := registry.JobVerifying
			if stage == "published" {
				next := upgradeIngest(t, f)
				if next.State != registry.IngestPublished || upgradeBytes(t, next.FinalPath) != upgradeBody || upgradeBytes(t, *next.RollbackArchivePath) != upgradeBytes(t, f.finalPath) {
					t.Fatalf("upgrade changed: %+v", next)
				}
				want = registry.JobCompleted
			}
			got, _, err := f.runner(t).AdvanceJob(f.ctx, waiting.ID)
			if err != nil || got.State != want {
				t.Fatalf("retry=%+v err=%v", got, err)
			}
		})
	}
}

func publishWithoutStagingLink(t *testing.T, f *fixture) registry.LibraryIngest {
	t.Helper()
	runUpgradeTo(t, f, "prepared")
	rows, err := f.st.ListIngests(f.ctx, store.IngestFilter{AttemptID: 1})
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	i := rows[0]
	if err := os.MkdirAll(filepath.Dir(i.FinalPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(i.StagingPath, i.FinalPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(i.StagingPath); err != nil {
		t.Fatal(err)
	}
	return i
}

func TestPreparedFinalSurvivesMissingStage(t *testing.T) {
	for _, action := range []string{"cancel", "recover"} {
		t.Run(action, func(t *testing.T) {
			f := newFixture(t)
			f.plan(t)
			i := publishWithoutStagingLink(t, f)
			r := f.runner(t)
			if action == "cancel" {
				j := f.jobs(t)[0]
				if _, err := r.Cancel(f.ctx, j.ID, j.Version); err != nil {
					t.Fatal(err)
				}
			}
			for n := 0; n < 2; n++ {
				rep, err := r.Recover(f.ctx)
				if err != nil || len(rep.Errors) != 0 {
					t.Fatal(rep.Errors, err)
				}
			}
			if err := checkIngestBytes(i.FinalPath, i); err != nil {
				t.Fatal("published file lost", err)
			}
			if action == "cancel" {
				if upgradeLedger(t, f, 1).ArtifactID != nil || f.scan.count() != 0 {
					t.Fatal("canceled publication was registered or scanned")
				}
			} else if upgradeLedger(t, f, 1).ArtifactID == nil || f.scan.count() != 1 {
				t.Fatal("expected one registration and scan")
			}
		})
	}
}

type episodeReadFailure struct {
	Store
	err error
}

func (s episodeReadFailure) GetEpisode(context.Context, int64, int, int) (registry.Episode, error) {
	return registry.Episode{}, s.err
}

func TestEpisodeReadBeforeStaging(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want registry.JobState
	}{
		{"timeout", context.DeadlineExceeded, registry.JobWaiting},
		{"missing", store.ErrNotFound, registry.JobFailed},
		{"unknown", errors.New("invalid metadata"), registry.JobFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.policy.cfg.PollInterval = time.Minute
			f.plan(t)
			j := f.runUntil(t, f.runner(t), registry.JobVerifying, 6)
			f.cfg.Store = episodeReadFailure{f.st, tc.err}
			got, _, err := f.runner(t).AdvanceJob(f.ctx, j.ID)
			if err != nil || got.State != tc.want {
				t.Fatalf("state=%s err=%v", got.State, err)
			}
			staged, err := filepath.Glob(filepath.Join(f.stagingDir, "*", "*"))
			if err != nil || len(staged) != 0 {
				t.Fatal(staged, err)
			}
			if got.State == registry.JobWaiting {
				if got.ResumeState == nil || *got.ResumeState != string(registry.JobVerifying) || got.NextAttemptAt == nil || *got.NextAttemptAt != f.now.Add(time.Minute).Unix() {
					t.Fatalf("unexpected retry: %+v", got)
				}
				f.cfg.Store = f.st
				f.cfg.Now = func() time.Time { return f.now.Add(time.Minute) }
				f.runUntil(t, f.runner(t), registry.JobCompleted, 8)
				if f.adapter.submit != 1 || f.scan.count() != 1 {
					t.Fatal("expected one submission and scan")
				}
			}
		})
	}
}
