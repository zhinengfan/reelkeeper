package download

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type otherDevice struct{ *fakeAdapter }

func (a otherDevice) InstanceID() string { return "other" }

func TestSwitchDefaultPreservesOriginalDevice(t *testing.T) {
	for _, state := range []registry.JobState{registry.JobRequested, registry.JobQueued, registry.JobWaiting, registry.JobDownloading} {
		t.Run(string(state), func(t *testing.T) {
			f := newFixture(t)
			other := otherDevice{newFakeAdapter()}
			f.cfg.Instances = map[string]Instance{
				f.adapter.InstanceID(): {Driver: f.adapter, SavePath: f.savePath, Category: "rk-tv", Identity: "original"},
				other.InstanceID():     {Driver: other, SavePath: f.savePath, Category: "rk-tv", Identity: "second"},
			}
			f.cfg.Indexer = f.adapter
			if state == registry.JobWaiting {
				f.adapter.autoState = false
				f.adapter.states = map[string]ExternalState{}
				f.adapter.submitErr = context.DeadlineExceeded
			}
			f.plan(t)
			if state == registry.JobQueued {
				f.adapter.inspectErr = context.DeadlineExceeded
				waiting := f.runUntil(t, f.runner(t), registry.JobWaiting, 5)
				now := time.Unix(*waiting.NextAttemptAt, 0)
				f.cfg.Now = func() time.Time { return now }
				f.adapter.inspectErr = nil
			}
			job := f.runUntil(t, f.runner(t), state, 6)
			f.cfg.Adapter = other
			f.cfg.AdapterInstanceID = other.InstanceID()
			if job.NextAttemptAt != nil {
				now := time.Unix(*job.NextAttemptAt, 0)
				f.cfg.Now = func() time.Time { return now }
			}
			r := f.runner(t)
			if _, err := r.Recover(f.ctx); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 4; i++ {
				report, err := r.RunDue(f.ctx, 1)
				if err != nil || len(report.Errors) != 0 {
					t.Fatal(report, err)
				}
			}
			if other.submit != 0 || other.inspect != 0 || f.adapter.submit != 1 {
				t.Fatalf("new: %d submits/%d inspections, old: %d submits", other.submit, other.inspect, f.adapter.submit)
			}
			if err := f.st.UpsertEpisode(f.ctx, &registry.Episode{TMDBID: 101, Season: 1, Episode: 2, AirDate: stringPtr("20200102")}); err != nil {
				t.Fatal(err)
			}
			newJob, err := r.PlanEpisode(f.ctx, f.now, 101, 1, 2)
			if err != nil || !newJob.Created {
				t.Fatalf("new job %+v: %v", newJob, err)
			}
			candidate := f.adapter.candidates[0]
			candidate.Title = "测试剧 S01E02 1080p"
			candidate.ExternalID, candidate.Payload = singleTorrent(t, "测试剧 S01E02.mkv", candidate.Size)
			f.adapter.candidates = []Candidate{candidate}
			for i := 0; i < 3 && other.submit == 0; i++ {
				if _, _, err := r.AdvanceJob(f.ctx, newJob.Job.ID); err != nil {
					t.Fatal(err)
				}
			}
			if other.submit != 1 || f.adapter.submit != 1 {
				t.Fatalf("old=%d new=%d", f.adapter.submit, other.submit)
			}
		})
	}
}

func TestCanceledUnconfirmedAddHoldsEpisodeUntilVerified(t *testing.T) {
	f := newFixture(t)
	f.adapter.autoState = false
	f.adapter.states = map[string]ExternalState{}
	f.adapter.submitErr = context.DeadlineExceeded
	f.plan(t)
	r := f.runner(t)
	job := f.runUntil(t, r, registry.JobWaiting, 4)
	canceled, err := r.Cancel(f.ctx, job.ID, job.Version)
	if err != nil {
		t.Fatal(err)
	}
	key := registry.EpisodeKey{MediaType: "tv", TMDBID: job.TMDBID, Season: *job.Season, Episode: *job.Episode}
	preview, err := r.PlanSelection(f.ctx, f.now, key, true)
	if err != nil || len(preview.Created) != 0 || len(preview.Skipped) != 1 || preview.Skipped[0].Reason != "active_job" {
		t.Errorf("agent preview lost unconfirmed submission: %+v %v", preview, err)
	}
	manual := ManualRequest{TMDBID: key.TMDBID, Season: key.Season, Episodes: []int{key.Episode}, DryRun: true, LocalPreview: true}
	batch, err := r.PlanEpisodes(f.ctx, f.now, manual)
	if !errors.Is(err, ErrAuthorization) || len(batch.Plans) != 1 || batch.Plans[0].SkipReason != "active_job" {
		t.Errorf("manual preview lost unconfirmed submission: %+v %v", batch, err)
	}
	next := registry.DownloadJob{TMDBID: job.TMDBID, MediaType: "tv", Season: job.Season, Episode: job.Episode, TargetQuality: "2160p", Authorization: registry.JobAuthorizationManual}
	if _, err := f.st.CreateJob(f.ctx, next); !errors.Is(err, store.ErrExists) {
		t.Fatalf("overlapping job: %v", err)
	}
	a, err := r.latestAttempt(f.ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.MarkAttemptSubmitted(f.ctx, a.ID, "new-tag"); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatal(err)
	}
	f.cfg.Now = func() time.Time { return f.now.Add(24 * time.Hour) }
	before := f.adapter.inspect
	if _, err := f.runner(t).Recover(f.ctx); err != nil || f.adapter.inspect != before+1 || f.adapter.submit != 1 {
		t.Fatal("expected inspection without replay", err)
	}
	if err := f.st.ResolveSubmission(f.ctx, a.ID, job.Version, "ended"); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatal(err)
	}
	if err := f.st.ResolveSubmission(f.ctx, a.ID, canceled.Version, "ended"); err != nil {
		t.Fatal(err)
	}
	preview, err = r.PlanSelection(f.ctx, f.now, key, true)
	if err != nil || len(preview.Created) != 1 {
		t.Fatalf("resolved submission still held: %+v %v", preview, err)
	}
	batch, err = r.PlanEpisodes(f.ctx, f.now, manual)
	if err != nil || len(batch.Plans) != 1 || batch.Plans[0].SkipReason != "" {
		t.Fatalf("manual preview kept a resolved submission: %v %v", batch.Plans, err)
	}
	if _, err := f.st.CreateJob(f.ctx, next); err != nil {
		t.Fatal(err)
	}
}
