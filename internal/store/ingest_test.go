package store_test

// Persistence contract for library_ingest.
//
// Key invariants: the publish credentials (staging dev/ino/sha, final path, old strm
// identity, rollback path) must be on disk in prepared state before the file becomes
// visible; version is an optimistic CAS counter; a rollback must record its reason;
// one attempt allows only one open ingest at a time.

import (
	"context"
	"errors"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func ingestFixture(t *testing.T, s *store.Store, ctx context.Context, tmdbID int64) (registry.DownloadJob, registry.LibraryIngest) {
	t.Helper()
	job, err := s.CreateJob(ctx, tvJob(tmdbID, 1, 1, "1080p"))
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	attempt, err := s.CreateAttempt(ctx, registry.DownloadAttempt{
		JobID: job.ID, DownloaderKind: "qbittorrent", DownloaderInstanceID: "qb-main",
	})
	if err != nil {
		t.Fatalf("CreateAttempt: %v", err)
	}
	ingest, err := s.PrepareIngest(ctx, registry.LibraryIngest{
		AttemptID: attempt.ID, MediaType: "tv", TMDBID: tmdbID,
		Season: p(1), Episode: p(1),
		StagingPath: "/tmp/rk-staging/stage-1.mkv",
		StagedDev:   700, StagedIno: 42, StagedSHA256: "stage-sha-1",
		FinalPath:           "/media/tv/剧名 (2024)/剧名 S01E01.mkv",
		OldStrmArtifactID:   p(int64(99)),
		OldStrmPath:         p("/media/tv/剧名 (2024)/剧名 S01E01.strm"),
		OldStrmSHA256:       p("strm-sha-1"),
		RollbackArchivePath: p("/tmp/rk-archive/rollback-1.strm"),
	})
	if err != nil {
		t.Fatalf("PrepareIngest: %v", err)
	}
	return job, ingest
}

// TestPrepareIngestPersistsEvidenceBeforePublish: every publish credential is
// readable from the prepared row, and the version bookkeeping starts consistent.
func TestPrepareIngestPersistsEvidenceBeforePublish(t *testing.T) {
	s, ctx := newStore(t)
	_, ingest := ingestFixture(t, s, ctx, 8801)

	if ingest.State != registry.IngestPrepared {
		t.Fatalf("state = %s, want prepared", ingest.State)
	}
	if ingest.Version != 1 || ingest.PreparedVersion != 1 || ingest.CommittedVersion != nil {
		t.Fatalf("version bookkeeping = v%d/prepared v%d/committed %v, want 1/1/nil",
			ingest.Version, ingest.PreparedVersion, ingest.CommittedVersion)
	}
	if ingest.StagedDev != 700 || ingest.StagedIno != 42 || ingest.StagedSHA256 != "stage-sha-1" {
		t.Fatalf("staging fingerprint = %d/%d/%s, want 700/42/stage-sha-1",
			ingest.StagedDev, ingest.StagedIno, ingest.StagedSHA256)
	}
	if ingest.FinalPath == "" || ingest.OldStrmPath == nil || ingest.OldStrmSHA256 == nil ||
		ingest.RollbackArchivePath == nil {
		t.Fatalf("publish credentials incomplete: %+v", ingest)
	}

	got, err := s.GetIngest(ctx, ingest.ID)
	if err != nil {
		t.Fatalf("GetIngest: %v", err)
	}
	if got.FinalPath != ingest.FinalPath || got.StagedSHA256 != ingest.StagedSHA256 {
		t.Fatalf("read-back mismatch: %+v vs %+v", got, ingest)
	}

	// A second open ingest for the same attempt is a caller bug.
	if _, err := s.PrepareIngest(ctx, registry.LibraryIngest{
		AttemptID: ingest.AttemptID, MediaType: "tv", TMDBID: 8801,
		Season: p(1), Episode: p(1),
		StagingPath: "/tmp/x", StagedDev: 1, StagedIno: 2, StagedSHA256: "sha", FinalPath: "/media/x.mkv",
	}); !errors.Is(err, store.ErrExists) {
		t.Fatalf("second open ingest = %v, want ErrExists", err)
	}
}

// TestIngestPublishFlow: prepared → published → committed records
// committed_version, and the terminal row leaves the active set.
func TestIngestPublishFlow(t *testing.T) {
	s, ctx := newStore(t)
	_, ingest := ingestFixture(t, s, ctx, 8802)

	if _, err := s.CommitIngest(ctx, ingest.ID, ingest.Version); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("prepared → committed = %v, want ErrInvalidTransition", err)
	}

	published, err := s.TransitionIngest(ctx, ingest.ID, ingest.Version, registry.IngestPublished, "")
	if err != nil {
		t.Fatalf("TransitionIngest(published): %v", err)
	}
	if published.State != registry.IngestPublished || published.Version != ingest.Version+1 {
		t.Fatalf("published row = state %s version %d, want published/%d",
			published.State, published.Version, ingest.Version+1)
	}

	committed, err := s.CommitIngest(ctx, published.ID, published.Version)
	if err != nil {
		t.Fatalf("CommitIngest: %v", err)
	}
	if committed.State != registry.IngestCommitted || committed.CommittedVersion == nil ||
		*committed.CommittedVersion != committed.Version {
		t.Fatalf("committed row = %+v, want committed_version stamped with the new version", committed)
	}
	if committed.FinishedAt == nil {
		t.Fatalf("committed row has no finished_at")
	}

	active, err := s.ListIngests(ctx, store.IngestFilter{AttemptID: ingest.AttemptID, ActiveOnly: true})
	if err != nil {
		t.Fatalf("ListIngests(ActiveOnly): %v", err)
	}
	if len(active) != 0 {
		t.Fatalf("active ingests = %d rows, want 0 after commit", len(active))
	}
	all, err := s.ListIngests(ctx, store.IngestFilter{AttemptID: ingest.AttemptID})
	if err != nil {
		t.Fatalf("ListIngests: %v", err)
	}
	if len(all) != 1 || all[0].State != registry.IngestCommitted {
		t.Fatalf("ingest history = %+v, want the committed row kept", all)
	}
}

// TestIngestVersionConflict: a stale expectedVersion is rejected and the row is
// left exactly as it was.
func TestIngestVersionConflict(t *testing.T) {
	s, ctx := newStore(t)
	_, ingest := ingestFixture(t, s, ctx, 8803)

	if _, err := s.CommitIngest(ctx, ingest.ID, ingest.Version+9); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("stale version = %v, want ErrVersionConflict", err)
	}
	after, err := s.GetIngest(ctx, ingest.ID)
	if err != nil {
		t.Fatalf("GetIngest: %v", err)
	}
	if after.State != registry.IngestPrepared || after.Version != ingest.Version {
		t.Fatalf("row changed by a failed CAS: state=%s version=%d", after.State, after.Version)
	}

	published, err := s.TransitionIngest(ctx, ingest.ID, ingest.Version, registry.IngestPublished, "")
	if err != nil {
		t.Fatalf("TransitionIngest(published): %v", err)
	}
	if _, err := s.CommitIngest(ctx, ingest.ID, ingest.Version); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("commit with the pre-published version = %v, want ErrVersionConflict", err)
	}
	if _, err := s.CommitIngest(ctx, published.ID, published.Version); err != nil {
		t.Fatalf("CommitIngest: %v", err)
	}
}

// TestIngestRollbackRequiresReasonAndTerminal: a rollback records why, finishes
// as rolled_back, and a terminal row accepts no further transitions.
func TestIngestRollbackRequiresReasonAndTerminal(t *testing.T) {
	s, ctx := newStore(t)
	_, ingest := ingestFixture(t, s, ctx, 8804)

	if _, err := s.RollbackIngest(ctx, ingest.ID, ingest.Version, "  "); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("rollback without a reason = %v, want ErrInvalidTransition", err)
	}
	if _, err := s.TransitionIngest(ctx, ingest.ID, ingest.Version, registry.IngestRolledBack, ""); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("rolled_back without a reason = %v, want ErrInvalidTransition", err)
	}

	rolling, err := s.RollbackIngest(ctx, ingest.ID, ingest.Version, "final path occupied")
	if err != nil {
		t.Fatalf("RollbackIngest: %v", err)
	}
	if rolling.State != registry.IngestRollingBack ||
		rolling.RollbackReason == nil || *rolling.RollbackReason != "final path occupied" {
		t.Fatalf("rolling row = %+v, want rolling_back with the reason", rolling)
	}

	rolled, err := s.TransitionIngest(ctx, rolling.ID, rolling.Version, registry.IngestRolledBack, "final path occupied")
	if err != nil {
		t.Fatalf("TransitionIngest(rolled_back): %v", err)
	}
	if !rolled.State.Terminal() || rolled.FinishedAt == nil {
		t.Fatalf("rolled row = %+v, want terminal with finished_at", rolled)
	}
	if _, err := s.CommitIngest(ctx, rolled.ID, rolled.Version); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("transition out of rolled_back = %v, want ErrInvalidTransition", err)
	}

	// The terminal row is history: a retry attempt prepares a new ingest.
	if _, err := s.PrepareIngest(ctx, registry.LibraryIngest{
		AttemptID: ingest.AttemptID, MediaType: "tv", TMDBID: 8804,
		Season: p(1), Episode: p(1),
		StagingPath: "/tmp/x2", StagedDev: 3, StagedIno: 4, StagedSHA256: "sha2", FinalPath: "/media/x2.mkv",
	}); err != nil {
		t.Fatalf("PrepareIngest after rollback: %v", err)
	}
	active, err := s.ListIngests(ctx, store.IngestFilter{AttemptID: ingest.AttemptID, ActiveOnly: true})
	if err != nil {
		t.Fatalf("ListIngests(ActiveOnly): %v", err)
	}
	if len(active) != 1 {
		t.Fatalf("active ingests = %d rows, want 1 (the new prepared row)", len(active))
	}
}

// TestIngestRejectsIncompleteEvidence: the prepared row is the crash-recovery
// contract, so a row without staging fingerprint or final path must not exist.
func TestIngestRollbackRetainsCommittedVersion(t *testing.T) {
	s, ctx := newStore(t)
	_, ingest := ingestFixture(t, s, ctx, 8806)
	published, err := s.TransitionIngest(ctx, ingest.ID, ingest.Version, registry.IngestPublished, "")
	if err != nil {
		t.Fatalf("TransitionIngest(published): %v", err)
	}
	committed, err := s.CommitIngest(ctx, published.ID, published.Version)
	if err != nil {
		t.Fatalf("CommitIngest: %v", err)
	}
	rolling, err := s.RollbackIngest(ctx, committed.ID, committed.Version, "local file missing")
	if err != nil {
		t.Fatalf("RollbackIngest: %v", err)
	}
	wantCommittedVersion := int64(0)
	if committed.CommittedVersion != nil {
		wantCommittedVersion = *committed.CommittedVersion
	}
	if rolling.CommittedVersion == nil || *rolling.CommittedVersion != wantCommittedVersion {
		t.Fatalf("rollback lost committed_version: got %v, want %d", rolling.CommittedVersion, wantCommittedVersion)
	}
}

func TestIngestRejectsIncompleteEvidence(t *testing.T) {
	s, ctx := newStore(t)
	job, err := s.CreateJob(ctx, tvJob(8805, 1, 1, "1080p"))
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	attempt, err := s.CreateAttempt(ctx, registry.DownloadAttempt{JobID: job.ID})
	if err != nil {
		t.Fatalf("CreateAttempt: %v", err)
	}

	cases := map[string]registry.LibraryIngest{
		"no staging path": {
			AttemptID: attempt.ID, MediaType: "tv", TMDBID: 8805,
			Season: p(1), Episode: p(1), StagedDev: 1, StagedIno: 2,
			StagedSHA256: "sha", FinalPath: "/media/x.mkv",
		},
		"no staged sha": {
			AttemptID: attempt.ID, MediaType: "tv", TMDBID: 8805,
			Season: p(1), Episode: p(1), StagingPath: "/tmp/x", StagedDev: 1, StagedIno: 2,
			FinalPath: "/media/x.mkv",
		},
		"no final path": {
			AttemptID: attempt.ID, MediaType: "tv", TMDBID: 8805,
			Season: p(1), Episode: p(1), StagingPath: "/tmp/x", StagedDev: 1, StagedIno: 2,
			StagedSHA256: "sha",
		},
		"zero staged identity": {
			AttemptID: attempt.ID, MediaType: "tv", TMDBID: 8805,
			Season: p(1), Episode: p(1), StagingPath: "/tmp/x", StagedIno: 2,
			StagedSHA256: "sha", FinalPath: "/media/x.mkv",
		},
		"partial old strm identity": {
			AttemptID: attempt.ID, MediaType: "tv", TMDBID: 8805,
			Season: p(1), Episode: p(1), StagingPath: "/tmp/x", StagedDev: 1, StagedIno: 2,
			StagedSHA256: "sha", FinalPath: "/media/x.mkv", OldStrmPath: p("/media/x.strm"),
		},
	}
	for name, ingest := range cases {
		if _, err := s.PrepareIngest(ctx, ingest); err == nil {
			t.Errorf("PrepareIngest(%s) = nil, want a rejection", name)
		}
	}
}
