package download

import (
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// PlanTitle is the seam lifecycle calls as a strategy. These tests pin the two
// properties the seam exists for: it narrows the full planner to one title, and
// its de-duplication is the same active-job gate Plan uses.

func seedPlanTitleNeighbor(t *testing.T, f *fixture, tmdbID int64, mode string) {
	t.Helper()
	ctx := f.ctx
	name := "邻剧"
	if err := f.st.CreateTitle(ctx, &registry.Title{
		TMDBID: tmdbID, MediaType: "tv", NameZH: &name, Year: intPtr(2024),
		State: registry.StateAvailable,
	}); err != nil {
		t.Fatal(err)
	}
	runtime := 45
	if err := f.st.UpsertEpisode(ctx, &registry.Episode{
		TMDBID: tmdbID, Season: 1, Episode: 1, Name: stringPtr("第一集"),
		AirDate: stringPtr("20200101"), RuntimeMinutes: &runtime,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CreateSaveIntent(ctx, registry.LocalSaveIntent{
		TMDBID: tmdbID, MediaType: "tv", Scope: registry.SaveScopeEpisode,
		Season: intPtr(1), Episode: intPtr(1), Mode: mode, TargetQuality: "1080p",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPlanTitleFiltersToOneTMDBID(t *testing.T) {
	f := newFixture(t)
	seedPlanTitleNeighbor(t, f, 202, registry.SaveModeOn)

	report, err := f.runner(t).PlanTitle(f.ctx, f.now, 101)
	if err != nil {
		t.Fatalf("PlanTitle: %v", err)
	}
	if report.Considered != 1 || len(report.Created) != 1 {
		t.Fatalf("report = %+v, want one considered episode and one job", report)
	}
	if report.Created[0].TMDBID != 101 {
		t.Fatalf("created job for tmdb %d, want 101", report.Created[0].TMDBID)
	}
	jobs, err := f.st.ListJobs(f.ctx, store.JobFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].TMDBID != 101 {
		t.Fatalf("jobs = %+v, want only tmdb 101", jobs)
	}
	search, submit, inspect, files, hydrate, cancel, deleteCount := f.adapter.counts()
	if search+submit+inspect+files+hydrate+cancel+deleteCount != 0 {
		t.Fatalf("external adapter counts = %d/%d/%d/%d/%d/%d/%d, want all zero",
			search, submit, inspect, files, hydrate, cancel, deleteCount)
	}
}

func TestPlanTitleIsIdempotentAndCanTargetAnotherTitle(t *testing.T) {
	f := newFixture(t)
	seedPlanTitleNeighbor(t, f, 202, registry.SaveModeOn)
	runner := f.runner(t)

	first, err := runner.PlanTitle(f.ctx, f.now, 101)
	if err != nil {
		t.Fatalf("first PlanTitle: %v", err)
	}
	if len(first.Created) != 1 {
		t.Fatalf("first report = %+v, want one created job", first)
	}
	second, err := runner.PlanTitle(f.ctx, f.now, 101)
	if err != nil {
		t.Fatalf("second PlanTitle: %v", err)
	}
	if len(second.Created) != 0 || len(f.jobs(t)) != 1 {
		t.Fatalf("repeat report = %+v jobs = %+v, want no duplicate job", second, f.jobs(t))
	}
	// The same seam can be called for the other title: filtering is per call,
	// not a one-shot latch on the first tmdb_id it happened to see.
	neighbor, err := runner.PlanTitle(f.ctx, f.now, 202)
	if err != nil {
		t.Fatalf("neighbor PlanTitle: %v", err)
	}
	if len(neighbor.Created) != 1 || neighbor.Created[0].TMDBID != 202 {
		t.Fatalf("neighbor report = %+v, want one job for tmdb 202", neighbor)
	}
	if jobs := f.jobs(t); len(jobs) != 2 {
		t.Fatalf("jobs = %+v, want exactly one per title", jobs)
	}
}

func TestPlanTitleRejectsMissingTMDBID(t *testing.T) {
	f := newFixture(t)
	if _, err := f.runner(t).PlanTitle(f.ctx, f.now, 0); err == nil {
		t.Fatal("PlanTitle with tmdb_id=0 succeeded, want an error")
	}
	if jobs := f.jobs(t); len(jobs) != 0 {
		t.Fatalf("jobs = %+v, want none", jobs)
	}
}
