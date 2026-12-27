package store_test

import (
	"database/sql"
	"errors"
	"reflect"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestDownloadPipelineColumnsFreshAndRepeatable(t *testing.T) {
	_, _, path := newStoreAt(t)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	columns := [][2]string{{"episode", "runtime_minutes"}, {"download_attempt", "submit_count"}, {"download_attempt", "stall_since"}, {"download_attempt", "last_downloaded"}, {"library_ingest", "staged_bytes"}, {"library_ingest", "format"}, {"library_ingest", "cleaned_at"}, {"library_ingest", "scan_notified_at"}}
	for _, column := range columns {
		var count int
		if err := raw.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, column[0], column[1]).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("%s.%s missing", column[0], column[1])
		}
	}
}

func TestWaitingResumeMustEqualPausedState(t *testing.T) {
	s, ctx := newStore(t)
	job, err := s.CreateJob(ctx, tvJob(9901, 1, 1, "1080p"))
	if err != nil {
		t.Fatal(err)
	}
	searching, err := s.TransitionJob(ctx, job.ID, job.Version, registry.JobSearching, registry.JobTransition{})
	if err != nil {
		t.Fatal(err)
	}
	at := int64(123)
	if _, err := s.TransitionJob(ctx, searching.ID, searching.Version, registry.JobWaiting, registry.JobTransition{ResumeState: registry.JobQueued, WaitReason: "wrong", NextAttemptAt: &at}); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("mismatched resume_state = %v", err)
	}
	waiting, err := s.TransitionJob(ctx, searching.ID, searching.Version, registry.JobWaiting, registry.JobTransition{ResumeState: registry.JobSearching, WaitReason: "right", NextAttemptAt: &at})
	if err != nil {
		t.Fatal(err)
	}
	if waiting.ResumeState == nil || *waiting.ResumeState != "searching" {
		t.Fatalf("waiting=%+v", waiting)
	}
}

func TestDownloadSubmissionBundleIsAtomic(t *testing.T) {
	s, ctx := newStore(t)
	job, err := s.CreateJob(ctx, tvJob(9902, 1, 1, "1080p"))
	if err != nil {
		t.Fatal(err)
	}
	searching, err := s.TransitionJob(ctx, job.ID, job.Version, registry.JobSearching, registry.JobTransition{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateDownloadTorrent(ctx, registry.DownloadTorrent{DownloaderKind: "bt", DownloaderInstanceID: "main", Infohash: "a", Ownership: registry.TorrentOwnershipExternal, ExpectedSavePath: p("/downloads"), ExpectedCategory: p("rk")}); err != nil {
		t.Fatal(err)
	}
	_, err = s.CreateDownloadSubmissions(ctx, []store.DownloadSubmission{{JobVersion: searching.Version,
		Attempt: registry.DownloadAttempt{JobID: job.ID, CandidateSnapshot: p(`{"title":"x"}`), PayloadRef: p("/private/a"), PayloadSHA256: p("b"), DownloaderKind: "bt", DownloaderInstanceID: "main", ExternalID: p("a")},
		Torrent: registry.DownloadTorrent{DownloaderKind: "bt", DownloaderInstanceID: "main", Infohash: "a", Ownership: registry.TorrentOwnershipUnresolved, ExpectedSavePath: p("/downloads"), ExpectedCategory: p("rk")},
		Episode: registry.DownloadAttemptEpisode{Season: 1, Episode: 1},
	}})
	if !errors.Is(err, store.ErrExists) {
		t.Fatalf("external association error = %v", err)
	}
	attempts, err := s.ListAttempts(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 0 {
		t.Fatalf("partial attempt survived rollback: %+v", attempts)
	}
	after, _ := s.GetJob(ctx, job.ID)
	if after.Version != searching.Version || after.AttemptNo != 0 {
		t.Fatalf("job changed by rolled-back bundle: %+v", after)
	}
}

func TestCommitDownloadIngestTransactionBExactlyOnce(t *testing.T) {
	s, ctx := newStore(t)
	if err := s.CreateTitle(ctx, &registry.Title{TMDBID: 9903, MediaType: "tv", State: registry.StateAvailable}); err != nil {
		t.Fatal(err)
	}
	job, err := s.CreateJob(ctx, tvJob(9903, 1, 1, "1080p"))
	if err != nil {
		t.Fatal(err)
	}
	searching, err := s.TransitionJob(ctx, job.ID, job.Version, registry.JobSearching, registry.JobTransition{})
	if err != nil {
		t.Fatal(err)
	}
	created, err := s.CreateDownloadSubmissions(ctx, []store.DownloadSubmission{{JobVersion: searching.Version,
		Attempt: registry.DownloadAttempt{JobID: job.ID, CandidateSnapshot: p(`{"title":"x"}`), PayloadRef: p("/private/a"), PayloadSHA256: p("b"), DownloaderKind: "bt", DownloaderInstanceID: "main", ExternalID: p("a"), SavePath: p("/downloads"), Category: p("rk")},
		Torrent: registry.DownloadTorrent{DownloaderKind: "bt", DownloaderInstanceID: "main", Infohash: "a", Ownership: registry.TorrentOwnershipUnresolved, ExpectedSavePath: p("/downloads"), ExpectedCategory: p("rk")},
		Episode: registry.DownloadAttemptEpisode{Season: 1, Episode: 1},
	}})
	if err != nil {
		t.Fatal(err)
	}
	job, attempt := created[0].Job, created[0].Attempt
	stored, err := s.GetAttempt(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(attempt, stored) {
		t.Errorf("returned attempt differs from stored row: got %+v, want %+v", attempt, stored)
	}
	if err := s.UpsertEpisode(ctx, &registry.Episode{TMDBID: job.TMDBID, Season: 1, Episode: 1, State: statePtr(registry.State(store.EpisodeStateSourced))}); err != nil {
		t.Fatal(err)
	}
	ledger, _ := s.ListAttemptEpisodes(ctx, attempt.ID)
	ledger[0].State = registry.AttemptEpisodeVerified
	ledger[0].Bytes, ledger[0].SHA256, ledger[0].LibraryPath = p(int64(123)), p("abc"), p("/media/show.mkv")
	if err := s.UpsertAttemptEpisode(ctx, ledger[0]); err != nil {
		t.Fatal(err)
	}
	ingest, err := s.PrepareIngest(ctx, registry.LibraryIngest{AttemptID: attempt.ID, MediaType: "tv", TMDBID: job.TMDBID, Season: p(1), Episode: p(1), StagingPath: "/stage/show.mkv", StagedDev: 1, StagedIno: 2, StagedSHA256: "abc", StagedBytes: 123, Format: "mkv", FinalPath: "/media/show.mkv"})
	if err != nil {
		t.Fatal(err)
	}
	published, err := s.TransitionIngest(ctx, ingest.ID, ingest.Version, registry.IngestPublished, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CommitDownloadIngest(ctx, published.ID, published.Version); !errors.Is(err, store.ErrRegistrationDenied) {
		t.Fatalf("registration before ingestion: %v", err)
	}
	for _, state := range []registry.JobState{registry.JobQueued, registry.JobDownloading, registry.JobVerifying, registry.JobIngesting} {
		job, err = s.TransitionJob(ctx, job.ID, job.Version, state, registry.JobTransition{})
		if err != nil {
			t.Fatal(err)
		}
	}
	committed, err := s.CommitDownloadIngest(ctx, published.ID, published.Version)
	if err != nil {
		t.Fatal(err)
	}
	assertCommittedIngest(t, s, ctx, committed)
	artifacts, err := s.ListArtifactsByPath(ctx, "/media/show.mkv")
	if err != nil || len(artifacts) != 1 {
		t.Fatalf("artifacts=%+v err=%v", artifacts, err)
	}
	artifact := artifacts[0]
	if artifact.TaskID == nil || *artifact.TaskID != job.ID || artifact.Kind == nil || *artifact.Kind != "mp4" || artifact.Format == nil || *artifact.Format != "mkv" || artifact.Bytes == nil || *artifact.Bytes != 123 {
		t.Fatalf("artifact=%+v", artifact)
	}
	episode, err := s.GetEpisode(ctx, job.TMDBID, 1, 1)
	if err != nil || episode.State == nil || string(*episode.State) != store.EpisodeStateMaterialized {
		t.Fatalf("episode=%+v err=%v", episode, err)
	}
	ledger, _ = s.ListAttemptEpisodes(ctx, attempt.ID)
	if ledger[0].State != registry.AttemptEpisodeRegistered || ledger[0].ArtifactID == nil || *ledger[0].ArtifactID != artifact.ID {
		t.Fatalf("ledger=%+v", ledger[0])
	}
	events, err := s.EventsSince(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	commitEvents := 0
	for _, event := range events {
		if event.Topic != nil && *event.Topic == "download.ingest.committed" {
			commitEvents++
		}
	}
	if commitEvents != 1 {
		t.Fatalf("commit events=%d", commitEvents)
	}
	if _, err := s.CommitDownloadIngest(ctx, committed.ID, committed.Version); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("replay = %v", err)
	}
	artifacts, _ = s.ListArtifactsByPath(ctx, "/media/show.mkv")
	if len(artifacts) != 1 {
		t.Fatal("replay duplicated artifact")
	}
	assertScan := func(sent bool, state string) {
		t.Helper()
		rows, _, err := s.DownloadDecisionJobs(ctx, job.TMDBID, 1, 1)
		if err != nil || len(rows) != 1 || len(rows[0].Ingests) != 1 || rows[0].Ingests[0].ScanNotified != sent || rows[0].Ingests[0].ScanState != state {
			t.Fatalf("scan sent=%v state=%s: %+v, %v", sent, state, rows, err)
		}
	}
	assertScan(false, "awaiting_confirmation")
	if _, err := s.MarkIngestScanNotified(ctx, committed.ID, committed.Version, committed.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	assertScan(true, "awaiting_confirmation")
	if err := s.MarkArtifactScanned(ctx, committed.FinalPath); err != nil {
		t.Fatal(err)
	}
	assertScan(true, "confirmed")
}

func TestPackRollbackRetryDoesNotStealAnotherActiveBinding(t *testing.T) {
	s, ctx, path := newStoreAt(t)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`
INSERT INTO download_job(media_type,tmdb_id,season,episode,target_quality,state,attempt_no,created_at,updated_at,authorization)
VALUES ('tv',101,1,12,'1080p','downloading',1,1,1,'manual'),('tv',101,1,12,'2160p','searching',1,1,1,'manual');
INSERT INTO download_torrent(downloader_kind,downloader_instance_id,infohash,ownership,selection_state,created_at)
VALUES ('bt','main','pack','managed','running',1);
INSERT INTO download_attempt(job_id,generation,downloader_kind,downloader_instance_id,external_id,created_at,updated_at)
VALUES(1,1,'bt','main','pack',1,1),(2,1,'bt','main','pack',1,1);
INSERT INTO download_attempt_episode(attempt_id,season,episode,state,source_rel_path,bytes,updated_at)
VALUES(1,1,12,'planned','S01E12.mkv',123,1),(2,1,12,'published','S01E12.mkv',123,1);
INSERT INTO library_ingest(attempt_id,media_type,tmdb_id,season,episode,state,media_root_id,staging_path,staged_dev,
 staged_ino,staged_sha256,staged_bytes,format,final_path,rollback_reason,created_at,updated_at)
VALUES(2,'tv',101,1,12,'rolled_back','1:2','/stage/new',1,4,'hash',123,'mkv','/new.mkv','revoked',1,1);`)
	if err != nil {
		t.Fatal(err)
	}
	retry := []store.DownloadSubmission{{
		JobVersion: 1,
		Attempt:    registry.DownloadAttempt{JobID: 2, CandidateSnapshot: p(`{"title":"pack"}`), PayloadRef: p("/private/pack"), PayloadSHA256: p("hash"), DownloaderKind: "bt", DownloaderInstanceID: "main", ExternalID: p("pack")},
		Torrent:    registry.DownloadTorrent{DownloaderKind: "bt", DownloaderInstanceID: "main", Infohash: "pack", Ownership: registry.TorrentOwnershipUnresolved, SelectionState: "staged"},
		Episode:    registry.DownloadAttemptEpisode{Season: 1, Episode: 12, SourceRelPath: p("S01E12.mkv"), Bytes: p(int64(123))},
	}}
	if _, err := s.CreateDownloadSubmissions(ctx, retry); !errors.Is(err, store.ErrExists) {
		t.Fatalf("retry took another job's active binding: %v", err)
	}
	if attempts, err := s.ListAttempts(ctx, 2); err != nil || len(attempts) != 1 {
		t.Fatalf("attempts after conflict=%d, err=%v", len(attempts), err)
	}
	if _, err := s.TransitionJob(ctx, 1, 1, registry.JobCanceled, registry.JobTransition{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateDownloadSubmissions(ctx, retry); !errors.Is(err, store.ErrExists) {
		t.Fatalf("canceled binding still awaits deselection: %v", err)
	}
	if err := s.FinishSelection(ctx, retry[0].Torrent); err != nil {
		t.Fatal(err)
	}
	reserved, err := s.CreateDownloadSubmissions(ctx, retry)
	if err != nil || len(reserved) != 1 || reserved[0].Attempt.Generation != 2 {
		t.Fatalf("retry after competing job canceled: %+v %v", reserved, err)
	}
}

func TestCrossInstancePackReservationIsAtomic(t *testing.T) {
	s, ctx := newStore(t)
	var all []store.DownloadSubmission
	for i, instance := range []string{"one", "two", "two"} {
		j, err := s.CreateJob(ctx, tvJob(201, 1, i+1, "1080p"))
		if err != nil {
			t.Fatal(err)
		}
		j, err = s.TransitionJob(ctx, j.ID, j.Version, registry.JobSearching, registry.JobTransition{})
		if err != nil {
			t.Fatal(err)
		}
		hash := "shared"
		if i == 1 {
			hash = "new"
		}
		all = append(all, store.DownloadSubmission{
			JobVersion: j.Version,
			Attempt:    registry.DownloadAttempt{JobID: j.ID, CandidateSnapshot: p("{}"), PayloadRef: p("file"), PayloadSHA256: p("digest"), DownloaderKind: "bt", DownloaderInstanceID: instance, ExternalID: p(hash)},
			Torrent:    registry.DownloadTorrent{DownloaderKind: "bt", DownloaderInstanceID: instance, Infohash: hash, Ownership: registry.TorrentOwnershipUnresolved},
			Episode:    registry.DownloadAttemptEpisode{Season: 1, Episode: i + 1},
		})
	}
	bound, err := s.CreateDownloadSubmissions(ctx, all[:1])
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.CreateDownloadSubmissions(ctx, all[1:]); !errors.Is(err, store.ErrExists) {
		t.Fatalf("conflict=%v", err)
	}
	if attempts, err := s.ListAttempts(ctx, all[1].Attempt.JobID); err != nil || len(attempts) > 0 {
		t.Fatalf("partial reservation: %v %v", attempts, err)
	}
	j := bound[0].Job
	if _, err = s.TransitionJob(ctx, j.ID, j.Version, registry.JobCanceled, registry.JobTransition{}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CreateDownloadSubmissions(ctx, all[1:]); err != nil {
		t.Fatalf("unsent stale history blocked a new reservation: %v", err)
	}
}
