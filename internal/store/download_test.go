package store_test

// Persistence contracts for download jobs / attempts / segments / the
// per-episode ledger.
//
// Key constraints: one episode allows only one active job
// (terminal jobs stay as history and yield); a version CAS conflict must error
// and leave the row unchanged; illegal transitions are rejected; multiple
// candidate attempts of the same job keep their history; the qB infohash belongs
// to download_torrent only, and an attempt references it via external_id; the
// ledger is idempotent per (attempt, season, episode).

import (
	"context"
	"errors"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func jobRow(tmdbID int64, season, episode *int, quality string) registry.DownloadJob {
	return registry.DownloadJob{
		Authorization: registry.JobAuthorizationManual, MediaType: "tv",
		TMDBID:        tmdbID,
		Season:        season,
		Episode:       episode,
		TargetQuality: quality,
	}
}

func tvJob(tmdbID int64, season, episode int, quality string) registry.DownloadJob {
	return jobRow(tmdbID, &season, &episode, quality)
}

func TestJobActiveUniqueness(t *testing.T) {
	s, ctx := newStore(t)

	first, err := s.CreateJob(ctx, tvJob(8701, 1, 1, "1080p"))
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	if first.State != registry.JobRequested || first.Version != 1 || first.AttemptNo != 0 {
		t.Fatalf("job = %+v, want requested/version 1/attempt_no 0", first)
	}
	if first.IdemKey != "tv:8701:S01E01:1080p" {
		t.Fatalf("idem_key = %q, want tv:8701:S01E01:1080p", first.IdemKey)
	}

	if _, err := s.CreateJob(ctx, tvJob(8701, 1, 1, "1080p")); !errors.Is(err, store.ErrExists) {
		t.Fatalf("duplicate active job = %v, want ErrExists", err)
	}
	if _, err := s.CreateJob(ctx, tvJob(8701, 1, 1, "2160p")); !errors.Is(err, store.ErrExists) {
		t.Fatalf("concurrent quality change must conflict, got %v", err)
	}
	if _, err := s.CreateJob(ctx, tvJob(8701, 1, 2, "1080p")); err != nil {
		t.Fatalf("job for another episode: %v", err)
	}
	if _, err := s.CreateJob(ctx, tvJob(8702, 1, 1, "1080p")); err != nil {
		t.Fatalf("job for another work: %v", err)
	}

	// A movie job has NULL coordinates; the index folds NULLs so a duplicate is
	// still caught.
	movie := jobRow(8703, nil, nil, "1080p")
	movie.MediaType = "movie"
	if _, err := s.CreateJob(ctx, movie); err != nil {
		t.Fatalf("movie job: %v", err)
	}
	movie2 := jobRow(8703, nil, nil, "1080p")
	movie2.MediaType = "movie"
	if _, err := s.CreateJob(ctx, movie2); !errors.Is(err, store.ErrExists) {
		t.Fatalf("duplicate movie job = %v, want ErrExists (NULL coordinates must still collide)", err)
	}

	// Completing the first job frees the coordinate; the historical row remains.
	done, err := s.TransitionJob(ctx, first.ID, first.Version, registry.JobSearching, registry.JobTransition{})
	if err != nil {
		t.Fatalf("TransitionJob(searching): %v", err)
	}
	for _, step := range []registry.JobState{registry.JobQueued, registry.JobDownloading, registry.JobVerifying, registry.JobIngesting, registry.JobCompleted} {
		done, err = s.TransitionJob(ctx, done.ID, done.Version, step, registry.JobTransition{})
		if err != nil {
			t.Fatalf("TransitionJob(%s): %v", step, err)
		}
	}
	if done.FinishedAt == nil {
		t.Fatalf("completed job has no finished_at")
	}
	second, err := s.CreateJob(ctx, tvJob(8701, 1, 1, "1080p"))
	if err != nil {
		t.Fatalf("job after completion: %v", err)
	}
	if second.ID == first.ID {
		t.Fatal("a new generation must be a new row, not a reuse of the terminal one")
	}
	jobs, err := s.ListJobs(ctx, store.JobFilter{TMDBID: 8701})
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	if len(jobs) != 3 {
		t.Fatalf("ListJobs = %d rows, want 3 (terminal history remains)", len(jobs))
	}
	active, err := s.ListJobs(ctx, store.JobFilter{TMDBID: 8701, ActiveOnly: true})
	if err != nil {
		t.Fatalf("ListJobs(ActiveOnly): %v", err)
	}
	if len(active) != 2 {
		t.Fatalf("active jobs = %d rows, want 2 (completed leaves the active set)", len(active))
	}
}

func registerRetryEpisode(t *testing.T, s *store.Store, ctx context.Context, id int64) {
	t.Helper()
	if err := s.CreateTitle(ctx, &registry.Title{TMDBID: id, MediaType: "tv", State: registry.StateWatching}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertEpisode(ctx, &registry.Episode{TMDBID: id, Season: 1, Episode: 1}); err != nil {
		t.Fatal(err)
	}
}

func TestCreateAndRetryCompeteForOneEpisode(t *testing.T) {
	s, ctx, path := newStoreAt(t)
	registerRetryEpisode(t, s, ctx, 8701)
	other, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	first, err := s.CreateJob(ctx, tvJob(8701, 1, 1, "720p"))
	if err != nil {
		t.Fatal(err)
	}
	failed, err := s.TransitionJob(ctx, first.ID, first.Version, registry.JobFailed, registry.JobTransition{ErrorClass: "no_candidate"})
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	go func() {
		_, err := s.TransitionJob(ctx, failed.ID, failed.Version, registry.JobRequested, registry.JobTransition{})
		results <- err
	}()
	go func() { _, err := other.CreateJob(ctx, tvJob(8701, 1, 1, "1080p")); results <- err }()
	a, b := <-results, <-results
	if !((a == nil && errors.Is(b, store.ErrExists)) || (b == nil && errors.Is(a, store.ErrExists))) {
		t.Fatalf("one writer should win, got %v / %v", a, b)
	}
}

// TestJobTransitionCASAndInvalidEdges: the version CAS rejects a stale caller,
// illegal edges are rejected, and waiting carries its resume evidence.
func TestJobTransitionCASAndInvalidEdges(t *testing.T) {
	s, ctx := newStore(t)

	registerRetryEpisode(t, s, ctx, 8711)
	notRequested := tvJob(8711, 1, 1, "1080p")
	notRequested.State = registry.JobCompleted
	if _, err := s.CreateJob(ctx, notRequested); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("create completed job = %v, want ErrInvalidTransition", err)
	}
	job, err := s.CreateJob(ctx, tvJob(8711, 1, 1, "1080p"))
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	if _, err := s.TransitionJob(ctx, job.ID, job.Version+5, registry.JobSearching, registry.JobTransition{}); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("stale version = %v, want ErrVersionConflict", err)
	}
	after, err := s.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if after.State != registry.JobRequested || after.Version != job.Version {
		t.Fatalf("row changed by a failed CAS: state=%s version=%d", after.State, after.Version)
	}

	if _, err := s.TransitionJob(ctx, job.ID, job.Version, registry.JobCompleted, registry.JobTransition{}); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("requested → completed = %v, want ErrInvalidTransition", err)
	}
	if _, err := s.TransitionJob(ctx, job.ID, job.Version, registry.JobDownloading, registry.JobTransition{}); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("requested → downloading = %v, want ErrInvalidTransition", err)
	}

	next, err := s.TransitionJob(ctx, job.ID, job.Version, registry.JobSearching, registry.JobTransition{})
	if err != nil {
		t.Fatalf("TransitionJob(searching): %v", err)
	}
	if next.Version != job.Version+1 || next.State != registry.JobSearching {
		t.Fatalf("after transition = state %s version %d, want searching/%d", next.State, next.Version, job.Version+1)
	}

	// waiting without resume evidence is rejected even from a resume-capable
	// state; the recorded evidence is covered by TestJobWaitingRoundTrip.
	if _, err := s.TransitionJob(ctx, next.ID, next.Version, registry.JobWaiting, registry.JobTransition{}); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("waiting without evidence = %v, want ErrInvalidTransition", err)
	}

	failed, err := s.TransitionJob(ctx, next.ID, next.Version, registry.JobFailed, registry.JobTransition{
		ErrorClass: "source_unavailable", ErrorDetail: "no candidates",
	})
	if err != nil {
		t.Fatalf("TransitionJob(failed): %v", err)
	}
	if failed.ErrorClass == nil || *failed.ErrorClass != "source_unavailable" {
		t.Fatalf("failed job error_class = %v, want source_unavailable", failed.ErrorClass)
	}

	// failed is an operator decision: retry restarts the line, or the coordinate
	// is closed for good.
	retried, err := s.TransitionJob(ctx, failed.ID, failed.Version, registry.JobRequested, registry.JobTransition{})
	if err != nil {
		t.Fatalf("TransitionJob(retry): %v", err)
	}
	if retried.ResumeState != nil || retried.WaitReason != nil || retried.ErrorClass != nil {
		t.Fatalf("retry left stale evidence: %+v", retried)
	}
	canceled, err := s.TransitionJob(ctx, retried.ID, retried.Version, registry.JobCanceled, registry.JobTransition{})
	if err != nil {
		t.Fatalf("TransitionJob(cancel): %v", err)
	}
	if !canceled.State.Terminal() || !canceled.State.ClosesCoordinate() {
		t.Fatalf("canceled = %s, want a terminal state that closes the coordinate", canceled.State)
	}
	if _, err := s.TransitionJob(ctx, canceled.ID, canceled.Version, registry.JobRequested, registry.JobTransition{}); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("revive a terminal job = %v, want ErrInvalidTransition", err)
	}
}

// TestJobWaitingRoundTrip: a waiting job records resume evidence and resumes
// into the recorded state.
func TestJobWaitingRoundTrip(t *testing.T) {
	s, ctx := newStore(t)

	job, err := s.CreateJob(ctx, tvJob(8712, 1, 1, "1080p"))
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	states := []registry.JobState{registry.JobSearching, registry.JobQueued}
	current := job
	for _, step := range states {
		current, err = s.TransitionJob(ctx, current.ID, current.Version, step, registry.JobTransition{})
		if err != nil {
			t.Fatalf("TransitionJob(%s): %v", step, err)
		}
	}

	waiting, err := s.TransitionJob(ctx, current.ID, current.Version, registry.JobWaiting, registry.JobTransition{
		ResumeState: registry.JobQueued, WaitReason: "add_unknown", NextAttemptAt: p(int64(300)),
	})
	if err != nil {
		t.Fatalf("TransitionJob(waiting): %v", err)
	}
	if waiting.ResumeState == nil || *waiting.ResumeState != "queued" ||
		waiting.WaitReason == nil || *waiting.WaitReason != "add_unknown" ||
		waiting.NextAttemptAt == nil || *waiting.NextAttemptAt != 300 {
		t.Fatalf("waiting row = %+v, want resume evidence preserved", waiting)
	}
	if _, err := s.TransitionJob(ctx, waiting.ID, waiting.Version, registry.JobDownloading, registry.JobTransition{}); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("resume into a state other than resume_state = %v, want ErrInvalidTransition", err)
	}

	resumed, err := s.TransitionJob(ctx, waiting.ID, waiting.Version, registry.JobQueued, registry.JobTransition{})
	if err != nil {
		t.Fatalf("TransitionJob(resume): %v", err)
	}
	if resumed.ResumeState != nil || resumed.WaitReason != nil || resumed.NextAttemptAt != nil {
		t.Fatalf("resumed row still carries wait evidence: %+v", resumed)
	}
}

// TestAttemptGenerationsPreserveHistory: attempts are numbered per job, a
// duplicate generation is rejected, and updates never renumber old evidence.
func TestAttemptGenerationsPreserveHistory(t *testing.T) {
	s, ctx := newStore(t)

	job, err := s.CreateJob(ctx, tvJob(8721, 1, 1, "1080p"))
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	first, err := s.CreateAttempt(ctx, registry.DownloadAttempt{
		JobID: job.ID, DownloaderKind: "qbittorrent", DownloaderInstanceID: "qb-main",
		CandidateSnapshot: p(`{"guid":"g1"}`), ProwlarrGUID: p("g1"),
	})
	if err != nil {
		t.Fatalf("CreateAttempt: %v", err)
	}
	if first.Generation != 1 || first.SubmissionState != registry.SubmissionPending {
		t.Fatalf("first attempt = generation %d state %s, want 1/pending", first.Generation, first.SubmissionState)
	}

	second, err := s.CreateAttempt(ctx, registry.DownloadAttempt{JobID: job.ID})
	if err != nil {
		t.Fatalf("second CreateAttempt: %v", err)
	}
	if second.Generation != 2 {
		t.Fatalf("second attempt generation = %d, want 2", second.Generation)
	}
	if _, err := s.CreateAttempt(ctx, registry.DownloadAttempt{JobID: job.ID, Generation: 1}); !errors.Is(err, store.ErrExists) {
		t.Fatalf("duplicate generation = %v, want ErrExists", err)
	}

	updated, err := s.UpdateAttempt(ctx, registry.DownloadAttempt{
		ID: first.ID, JobID: first.JobID, Generation: first.Generation,
		DownloaderKind: "qbittorrent", DownloaderInstanceID: "qb-main",
		ExternalID: p("infohash-1"), ExternalState: p("uploading"),
		SavePath: p("/data/downloads"), Category: p("rk-tv"),
		PayloadRef: p("payload-1"), PayloadSHA256: p("payload-sha-1"),
		SubmissionState: registry.SubmissionConfirmed,
	})
	if err != nil {
		t.Fatalf("UpdateAttempt: %v", err)
	}
	if updated.ExternalID == nil || *updated.ExternalID != "infohash-1" {
		t.Fatalf("updated attempt external_id = %v, want infohash-1", updated.ExternalID)
	}
	if updated.CandidateSnapshot == nil || *updated.CandidateSnapshot != `{"guid":"g1"}` ||
		updated.ProwlarrGUID == nil || *updated.ProwlarrGUID != "g1" {
		t.Fatalf("candidate evidence was overwritten: %+v", updated)
	}
	if updated.PayloadRef == nil || *updated.PayloadRef != "payload-1" ||
		updated.PayloadSHA256 == nil || *updated.PayloadSHA256 != "payload-sha-1" {
		t.Fatalf("payload evidence was not filled once: %+v", updated)
	}
	other, err := s.GetAttempt(ctx, second.ID)
	if err != nil {
		t.Fatalf("GetAttempt: %v", err)
	}
	if other.ExternalID != nil {
		t.Fatalf("attempt %d was modified by an update to attempt %d", other.ID, first.ID)
	}

	if _, err := s.UpdateAttempt(ctx, registry.DownloadAttempt{
		ID: 99999, JobID: job.ID, Generation: 1,
	}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("update a missing attempt = %v, want ErrNotFound", err)
	}
}

// TestTorrentIdentityAndOwnership: the (downloader, instance, infohash) identity
// is unique and ownership is recorded exactly as given — nothing is adopted.
func TestTorrentIdentityAndOwnership(t *testing.T) {
	s, ctx := newStore(t)

	torrent, err := s.CreateDownloadTorrent(ctx, registry.DownloadTorrent{
		DownloaderKind: "qbittorrent", DownloaderInstanceID: "qb-main",
		Infohash: "hash-1", ExpectedSavePath: p("/data/downloads"),
	})
	if err != nil {
		t.Fatalf("CreateDownloadTorrent: %v", err)
	}
	if torrent.Ownership != registry.TorrentOwnershipUnresolved {
		t.Fatalf("default ownership = %q, want unresolved", torrent.Ownership)
	}
	if _, err := s.CreateDownloadTorrent(ctx, registry.DownloadTorrent{
		DownloaderKind: "qbittorrent", DownloaderInstanceID: "qb-main", Infohash: "hash-1",
	}); !errors.Is(err, store.ErrExists) {
		t.Fatalf("duplicate torrent identity = %v, want ErrExists", err)
	}
	if _, err := s.CreateDownloadTorrent(ctx, registry.DownloadTorrent{
		DownloaderKind: "qbittorrent", DownloaderInstanceID: "qb-backup", Infohash: "hash-1",
	}); err != nil {
		t.Fatalf("torrent on another instance: %v", err)
	}

	byIdentity, err := s.GetDownloadTorrentByIdentity(ctx, "qbittorrent", "qb-main", "hash-1")
	if err != nil {
		t.Fatalf("GetDownloadTorrentByIdentity: %v", err)
	}
	if byIdentity.ID != torrent.ID {
		t.Fatalf("GetDownloadTorrentByIdentity = id %d, want %d", byIdentity.ID, torrent.ID)
	}
	if _, err := s.GetDownloadTorrentByIdentity(ctx, "qbittorrent", "qb-main", "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing torrent = %v, want ErrNotFound", err)
	}

	external, err := s.CreateDownloadTorrent(ctx, registry.DownloadTorrent{
		DownloaderKind: "qbittorrent", DownloaderInstanceID: "qb-main",
		Infohash: "hash-2", Ownership: registry.TorrentOwnershipExternal,
	})
	if err != nil {
		t.Fatalf("external torrent: %v", err)
	}
	if external.Ownership != registry.TorrentOwnershipExternal {
		t.Fatalf("ownership = %q, want external recorded as given", external.Ownership)
	}
}

// TestAttemptEpisodeLedger: the ledger is keyed by (attempt, season, episode)
// and re-running the same episode updates it instead of duplicating it.
func TestAttemptEpisodeLedger(t *testing.T) {
	s, ctx := newStore(t)

	job, err := s.CreateJob(ctx, tvJob(8731, 1, 1, "1080p"))
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	attempt, err := s.CreateAttempt(ctx, registry.DownloadAttempt{JobID: job.ID})
	if err != nil {
		t.Fatalf("CreateAttempt: %v", err)
	}

	row := registry.DownloadAttemptEpisode{
		AttemptID: attempt.ID, Season: 1, Episode: 1, State: registry.AttemptEpisodePlanned,
		SourceRelPath: p("Show S01E01.mkv"), Bytes: p(int64(100)),
	}
	if err := s.UpsertAttemptEpisode(ctx, row); err != nil {
		t.Fatalf("UpsertAttemptEpisode: %v", err)
	}
	row.State = registry.AttemptEpisodeVerified
	row.SHA256 = p("abc")
	if err := s.UpsertAttemptEpisode(ctx, row); err != nil {
		t.Fatalf("UpsertAttemptEpisode(update): %v", err)
	}

	episodes, err := s.ListAttemptEpisodes(ctx, attempt.ID)
	if err != nil {
		t.Fatalf("ListAttemptEpisodes: %v", err)
	}
	if len(episodes) != 1 {
		t.Fatalf("ledger = %d rows, want 1 (the upsert must update, not duplicate)", len(episodes))
	}
	if episodes[0].State != registry.AttemptEpisodeVerified || episodes[0].SHA256 == nil || *episodes[0].SHA256 != "abc" {
		t.Fatalf("ledger row = %+v, want verified with sha abc", episodes[0])
	}

	row.Episode = 2
	if err := s.UpsertAttemptEpisode(ctx, row); err != nil {
		t.Fatalf("UpsertAttemptEpisode(E02): %v", err)
	}
	episodes, err = s.ListAttemptEpisodes(ctx, attempt.ID)
	if err != nil {
		t.Fatalf("ListAttemptEpisodes: %v", err)
	}
	if len(episodes) != 2 || episodes[0].Episode != 1 || episodes[1].Episode != 2 {
		t.Fatalf("ledger = %+v, want ordered E01/E02", episodes)
	}
}

func TestRetryRechecksConsentAfterPreview(t *testing.T) {
	for _, next := range []registry.JobState{registry.JobFailed, registry.JobRequested, registry.JobSearching} {
		t.Run(string(next), func(t *testing.T) {
			st, ctx := newStore(t)
			registerRetryEpisode(t, st, ctx, 8712)
			intent, err := st.CreateSaveIntent(ctx, registry.LocalSaveIntent{TMDBID: 8712, MediaType: "tv",
				Scope: registry.SaveScopeSeason, Season: p(1), Mode: registry.SaveModeOn, TargetQuality: "1080p"})
			if err != nil {
				t.Fatal(err)
			}
			j := tvJob(8712, 1, 1, "1080p")
			j.Authorization, j.IntentID, j.IntentRevision = registry.JobAuthorizationIntent, &intent.ID, &intent.Revision
			j, err = st.CreateJob(ctx, j)
			if err != nil {
				t.Fatal(err)
			}
			if next == registry.JobSearching {
				j, err = st.TransitionJob(ctx, j.ID, j.Version, next, registry.JobTransition{})
				if err != nil {
					t.Fatal(err)
				}
			}
			resume := next
			if next == registry.JobFailed {
				j, err = st.TransitionJob(ctx, j.ID, j.Version, next, registry.JobTransition{ErrorClass: "no_candidate"})
				resume = registry.JobRequested
			} else {
				j, err = st.TransitionJob(ctx, j.ID, j.Version, registry.JobWaiting, registry.JobTransition{
					WaitReason: registry.PausedByAgent, ResumeState: next, NextAttemptAt: p(int64(0))})
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.CheckJobRetry(ctx, j); err != nil {
				t.Fatalf("preview: %v", err)
			}
			if _, err := st.CancelSaveIntent(ctx, intent.ID, intent.Revision); err != nil {
				t.Fatal(err)
			}
			if _, err := st.TransitionJob(ctx, j.ID, j.Version, resume, registry.JobTransition{}); !errors.Is(err, store.ErrRetryDenied) {
				t.Fatalf("retry with withdrawn grant: %v", err)
			}
			if got, err := st.GetJob(ctx, j.ID); err != nil || got.Version != j.Version || got.State != j.State {
				t.Fatalf("denied retry changed state or version: %s/v%d, %v", got.State, got.Version, err)
			}
		})
	}
}

func TestAgentJobRespectsLatestDecision(t *testing.T) {
	s, ctx := newStore(t)
	job := tvJob(8802, 2, 1, "1080p")
	if _, err := s.CreateSaveOff(ctx, registry.SaveIntentKey{TMDBID: job.TMDBID, MediaType: "tv", Scope: registry.SaveScopeSeason, Season: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateAgentJob(ctx, job); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("stale request passed a newer off decision: %v", err)
	}
	if _, err := s.CreateSaveIntent(ctx, intentRow(job.TMDBID, "episode", p(2), p(1))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateAgentJob(ctx, job); err != nil {
		t.Fatalf("specific decision should allow the request: %v", err)
	}
}
