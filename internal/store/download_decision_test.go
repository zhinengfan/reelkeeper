package store_test

import (
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestDownloadDecisionJobsBoundsAndScopesEvidence(t *testing.T) {
	s, ctx := newStore(t)
	var job registry.DownloadJob
	for i := 0; i < 12; i++ {
		var err error
		job, err = s.CreateJob(ctx, tvJob(123, 1, 12, "1080p"))
		if err != nil {
			t.Fatal(err)
		}
		if i < 11 {
			if _, err := s.TransitionJob(ctx, job.ID, job.Version, registry.JobFailed, registry.JobTransition{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := 0; i < 13; i++ {
		attempt, err := s.CreateAttempt(ctx, registry.DownloadAttempt{JobID: job.ID})
		if err != nil {
			t.Fatal(err)
		}
		episode := 12
		if i == 12 {
			episode = 13
		}
		if _, err := s.PrepareIngest(ctx, registry.LibraryIngest{
			AttemptID: attempt.ID, TMDBID: 123, MediaType: "tv", Season: job.Season, Episode: &episode,
			StagingPath: "staged", StagedDev: 1, StagedIno: 2, StagedSHA256: "digest", FinalPath: "final",
		}); err != nil {
			t.Fatal(err)
		}
	}
	jobs, omitted, err := s.DownloadDecisionJobs(ctx, 123, 1, 12)
	if err != nil || omitted == 0 || len(jobs)+omitted != 12 || jobs[0].ID != job.ID {
		t.Fatalf("jobs: %+v, omitted %d, err %v", jobs, omitted, err)
	}
	j := jobs[0]
	if j.AttemptsOmitted == 0 || len(j.Attempts)+j.AttemptsOmitted != 13 ||
		j.IngestsOmitted == 0 || len(j.Ingests)+j.IngestsOmitted != 12 ||
		j.Ingests[0].AttemptID != j.Attempts[1].ID {
		t.Fatalf("incorrect evidence counts or cross-episode ingest: %+v", j)
	}
}
