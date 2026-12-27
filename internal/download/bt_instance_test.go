package download

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type secondSelector struct{ *selectAdapter }

func (secondSelector) InstanceID() string { return "second" }

func twoBTDevices(t *testing.T) (*fixture, *selectAdapter, secondSelector, string) {
	t.Helper()
	f := newFixture(t)
	setQuality(f, "2160p", "1080p")
	f.policy.cfg.AllowPack = rules.PackManual
	a := &selectAdapter{fakeAdapter: f.adapter}
	b := secondSelector{&selectAdapter{fakeAdapter: newFakeAdapter()}}
	b.autoState = true
	hash := a.addPack(t, f, "season", 1, 3, "2160p", "2160p", "2160p")
	for key, files := range a.fileMap {
		b.fileMap[key] = slices.Clone(files)
	}
	f.cfg.Indexer, f.cfg.Adapter = a, a
	f.cfg.Instances = map[string]Instance{
		a.InstanceID(): {Driver: a, SavePath: f.savePath, Category: f.cfg.Category, Identity: "original"},
		b.InstanceID(): {Driver: b, SavePath: f.savePath, Category: f.cfg.Category, Identity: "second"},
	}
	return f, a, b, hash
}

func TestBTSwitchDefaultSkipsManagedPackAfterRestart(t *testing.T) {
	f, a, b, hash := twoBTDevices(t)
	single := a.candidates[0].ExternalID
	old := packJobs(t, f, 2)
	packStep(t, f, old, 0)
	packStep(t, f, old, 0)
	a.fileMap[hash][1].Progress = 1
	f.verifier.verification.Width, f.verifier.verification.Height = 3840, 2160
	driveRun(t, f, registry.JobCompleted)
	f.cfg.Adapter = b
	delete(f.cfg.Instances, a.InstanceID())
	r := reopenBTRegistry(t, f)
	preview, err := r.PlanEpisodes(f.ctx, f.now, ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{1}, DryRun: true})
	if err != nil || len(preview.Candidates) != 2 {
		t.Fatal("preview", err)
	}
	for _, candidate := range preview.Candidates {
		if len(candidate.Confirmed) > 1 && (candidate.Eligible || candidate.Reason != "external_conflict") {
			t.Errorf("preview offered another device's pack: eligible=%v reason=%s", candidate.Eligible, candidate.Reason)
		}
	}
	ids := packJobs(t, f, 1)
	packStep(t, f, ids, 0)
	job := packStep(t, f, ids, 0)
	if job.State != registry.JobDownloading || a.submit != 1 || b.submit != 1 || b.stoppedAdds != 0 || !slices.Equal(a.selected(hash), []int{2}) {
		t.Fatalf("state=%s old adds=%d new adds=%d new packs=%d", job.State, a.submit, b.submit, b.stoppedAdds)
	}
	state, ok := b.states[single]
	if !ok {
		t.Fatal("new default did not receive the independent single")
	}
	state.Complete, state.Progress = true, 1
	b.states[single] = state
	f.verifier.verification.Width, f.verifier.verification.Height = 1920, 1080
	for i := 0; i < 8 && job.State != registry.JobCompleted; i++ {
		job = packStep(t, f, ids, 0)
	}
	if job.State != registry.JobCompleted || b.submit != 1 || b.writes != 0 {
		t.Fatalf("single=%s adds=%d selection changes=%d", job.State, b.submit, b.writes)
	}
}

func TestBTUnknownOnOtherInstanceHoldsPackUntilResolved(t *testing.T) {
	f, a, b, hash := twoBTDevices(t)
	j, old := interruptBTAdd(t, f, packJobs(t, f, 2))
	canceled, err := f.runner(t).Cancel(f.ctx, j.ID, j.Version)
	if !errors.Is(err, ErrSelectionPending) {
		t.Fatal(err)
	}
	f.cfg.Adapter = b
	reopenBTRegistry(t, f)
	ids := packJobs(t, f, 3)
	packStep(t, f, ids, 0)
	job := packStep(t, f, ids, 0)
	if job.State != registry.JobWaiting || job.NextAttemptAt == nil || *job.NextAttemptAt <= f.now.Unix() || a.submit+b.submit != 0 {
		t.Fatalf("unresolved pack state=%s adds=%d", job.State, a.submit+b.submit)
	}
	if err := f.st.ResolveSubmission(f.ctx, old.ID, canceled.Version, "not_sent"); err != nil {
		t.Fatal(err)
	}
	f.cfg.Now = func() time.Time { return time.Unix(*job.NextAttemptAt, 0) }
	reopenBTRegistry(t, f)
	packStep(t, f, ids, 0)
	retried := packStep(t, f, ids, 0)
	if retried.State != registry.JobDownloading || a.submit != 0 || b.submit != 1 || !slices.Equal(b.selected(hash), []int{3}) {
		t.Fatalf("resolved pack state=%s old adds=%d new adds=%d selected=%v", retried.State, a.submit, b.submit, b.selected(hash))
	}
}

type competingReservation struct {
	Store
	reserve func()
}

func (s competingReservation) CreateDownloadSubmissions(ctx context.Context, batch []store.DownloadSubmission) ([]store.SubmittedEpisode, error) {
	s.reserve()
	return s.Store.CreateDownloadSubmissions(ctx, batch)
}

func TestBTConcurrentReservationBacksOffWholeBatch(t *testing.T) {
	f, a, b, _ := twoBTDevices(t)
	first := f.runner(t)
	old := packJobs(t, f, 2)
	packStep(t, f, old, 0)
	f.cfg.Adapter = b
	ids := packJobs(t, f, 1, 3)
	packStep(t, f, ids, 0)
	f.cfg.Store = competingReservation{Store: f.st, reserve: func() {
		j, _, err := first.AdvanceJob(f.ctx, old[0])
		if err != nil || j.State != registry.JobDownloading {
			t.Fatalf("competing reservation state=%s err=%v", j.State, err)
		}
	}}
	packStep(t, f, ids, 0)
	f.cfg.Store = f.st
	for _, id := range ids {
		job, err := f.st.GetJob(f.ctx, id)
		if err != nil || job.State != registry.JobWaiting || job.NextAttemptAt == nil || *job.NextAttemptAt <= f.now.Unix() || strValue(job.ResumeState) != "searching" {
			t.Fatalf("contended job=%d state=%s err=%v", id, job.State, err)
		}
		if attempts, err := f.st.ListAttempts(f.ctx, id); err != nil || len(attempts) != 0 {
			t.Fatal("partial reservation", err)
		}
	}
	if a.submit != 1 || b.submit != 0 {
		t.Fatalf("old adds=%d new adds=%d", a.submit, b.submit)
	}
}
