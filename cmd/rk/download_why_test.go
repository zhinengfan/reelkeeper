package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/download/decision"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func downloadWhy(dir string, args ...string) (string, error) {
	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(append([]string{"--config", dir, "download", "why", "--tmdb", "123", "--season", "1", "--episode", "12"}, args...))
	err := root.Execute()
	return out.String(), err
}

func TestDownloadWhyMissingAndEmpty(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{{"--tmdb", "0"}, {"--season", "-1"}, {"--episode", "0"}, {"--limit", "0"}, {"--limit", "11"}, {"--before", "-1"}} {
		if _, err := downloadWhy(dir, args...); err == nil || !strings.Contains(err.Error(), args[0]) {
			t.Errorf("invalid flags %v: %v", args, err)
		}
	}
	if out, err := downloadWhy(dir, "--json"); err == nil || !strings.Contains(err.Error(), "registry.db not found") || strings.Contains(err.Error(), dir) || out != "" {
		t.Fatalf("unexpected missing database result: %q %v", out, err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("query created files: %v %v", files, err)
	}
	s, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := downloadWhy(dir, "--json")
	if err != nil || !json.Valid([]byte(out)) || !strings.Contains(out, `"history": "no_history"`) ||
		!strings.Contains(out, `"rounds": []`) || !strings.Contains(out, `"jobs": []`) || !strings.Contains(out, `"last_search": null`) {
		t.Fatalf("empty registry: %s %v", out, err)
	}
}

func whyWithSavePlan(t *testing.T) (*store.Store, string) {
	t.Helper()
	ctx, dir := context.Background(), t.TempDir()
	s, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.UpsertEpisode(ctx, &registry.Episode{TMDBID: 123, Season: 1, Episode: 12}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateSaveIntent(ctx, registry.LocalSaveIntent{TMDBID: 123, MediaType: "tv", Scope: "title", Mode: "on"}); err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func TestDownloadWhyCurrentBlocks(t *testing.T) {
	ctx := context.Background()
	s, dir := whyWithSavePlan(t)
	check := func(excluded, withdrawn bool, step, text string) decision.Report {
		t.Helper()
		out, err := downloadWhy(dir, "--json")
		var r decision.Report
		if err != nil || json.Unmarshal([]byte(out), &r) != nil || !r.Current.IntentEnabled || len(r.Jobs) != 0 ||
			r.Current.Excluded != excluded || r.Current.Withdrawn != withdrawn || r.Current.NextStep != step {
			t.Errorf("want %s, got %s %v", step, out, err)
		}
		human, err := downloadWhy(dir)
		if err != nil || !strings.Contains(human, text) || strings.Contains(human, "Waiting for the next save plan round") != (step == "await_plan") ||
			strings.Contains(human, "This episode is excluded") != excluded || strings.Contains(human, "This episode is withdrawn") != withdrawn {
			t.Errorf("want %s, got %s %v", text, human, err)
		}
		return r
	}
	season, episode, other := 1, 12, 13
	if _, _, err := s.AddExclusion(ctx, registry.LocalSaveExclusion{TMDBID: 123, Season: &season, Episode: &other}); err != nil {
		t.Fatal(err)
	}
	id, _, err := s.AddExclusion(ctx, registry.LocalSaveExclusion{TMDBID: 123, Season: &season, Episode: &episode})
	if err != nil {
		t.Fatal(err)
	}
	if r := check(true, false, "review_exclusion", "remove the exclusion"); r.History != "no_history" {
		t.Fatalf("invented a past decision: %+v", r)
	}
	if err := decision.Record(ctx, s, decision.Round{TMDBID: 123, Season: 1, Episodes: []decision.Episode{
		{Episode: 12, Outcome: "not_searched", Reason: "exclusion"},
	}}); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.RestoreExclusion(ctx, id, 0); err != nil || !ok {
		t.Fatalf("restore: %t %v", ok, err)
	}
	if r := check(false, false, "await_plan", "No exclusion or withdrawal"); len(r.Rounds) != 1 || r.Rounds[0].Reason != "exclusion" {
		t.Fatalf("lost historical exclusion: %+v", r)
	}
	if _, _, err := s.AddWithdrawal(ctx, registry.Withdrawal{TMDBID: 123, Scope: "title"}); err != nil {
		t.Fatal(err)
	}
	check(false, true, "review_withdrawal", "undo the withdrawal")
	if _, _, err := s.AddExclusion(ctx, registry.LocalSaveExclusion{TMDBID: 123}); err != nil {
		t.Fatal(err)
	}
	check(true, true, "review_withdrawal", "undo the withdrawal")
}

func TestDownloadWhyCanceledFile(t *testing.T) {
	ctx := context.Background()
	s, dir := whyWithSavePlan(t)
	season, episode := 1, 12
	job, err := s.CreateJob(ctx, registry.DownloadJob{TMDBID: 123, MediaType: "tv", Season: &season, Episode: &episode,
		Authorization: registry.JobAuthorizationManual, TargetQuality: "1080p"})
	if err != nil {
		t.Fatal(err)
	}
	job, err = s.TransitionJob(ctx, job.ID, job.Version, registry.JobSearching, registry.JobTransition{})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, hash, name, size := `{"selective":true}`, "test", "S01E12.mkv", int64(123)
	torrent := registry.DownloadTorrent{DownloaderKind: "bt", DownloaderInstanceID: "test", Infohash: hash,
		Ownership: registry.TorrentOwnershipUnresolved, SelectionState: "staged"}
	created, err := s.CreateDownloadSubmissions(ctx, []store.DownloadSubmission{{JobVersion: job.Version, Torrent: torrent,
		Attempt: registry.DownloadAttempt{JobID: job.ID, DownloaderKind: "bt", DownloaderInstanceID: "test",
			CandidateSnapshot: &snapshot, PayloadRef: &hash, PayloadSHA256: &hash, ExternalID: &hash},
		Episode: registry.DownloadAttemptEpisode{Season: season, Episode: episode, SourceRelPath: &name, Bytes: &size},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.TransitionJob(ctx, job.ID, created[0].Job.Version, registry.JobCanceled, registry.JobTransition{}); err != nil {
		t.Fatal(err)
	}
	check := func(failure, step string) {
		t.Helper()
		out, err := downloadWhy(dir, "--json")
		var r decision.Report
		if err != nil || json.Unmarshal([]byte(out), &r) != nil || len(r.Jobs) != 1 || len(r.Jobs[0].Attempts) != 1 {
			t.Fatalf("canceled job: %s %v", out, err)
		}
		a := r.Jobs[0].Attempts[0]
		if a.FileState != "withdrawn" || a.FailureClass != failure || r.Current.NextStep != step || r.Current.Excluded || r.Current.Withdrawn {
			t.Errorf("want %s, got %s", step, out)
		}
		human, err := downloadWhy(dir)
		if err != nil || !strings.Contains(human, "episode request canceled") || strings.Contains(human, "file selection unconfirmed") != (failure != "") {
			t.Errorf("want %s, got %s %v", step, human, err)
		}
	}
	check("selection_pending", "check_downloader")
	if err := s.FinishSelection(ctx, torrent); err != nil {
		t.Fatal(err)
	}
	check("", "await_plan")
}

func TestDownloadWhyLegacyTaskReadOnly(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "registry.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	season, episode := 1, 12
	create := func(number int) registry.DownloadJob {
		t.Helper()
		job, err := s.CreateJob(ctx, registry.DownloadJob{MediaType: "tv", TMDBID: 123, Season: &season, Episode: &number,
			Authorization: registry.JobAuthorizationManual, TargetQuality: "1080p"})
		if err != nil {
			t.Fatal(err)
		}
		return job
	}
	create(112)
	old := create(episode)
	const canary = "HIDDEN_VALUE"
	raw := "https://tracker.invalid/?token=" + canary
	a, err := s.CreateAttempt(ctx, registry.DownloadAttempt{JobID: old.ID, CandidateSnapshot: &raw, ProwlarrGUID: &raw,
		ExternalID: &raw, ExternalState: &raw, SavePath: &raw, FailureClass: &raw, SubmissionState: registry.SubmissionFailed})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.TransitionJob(ctx, old.ID, old.Version, registry.JobFailed, registry.JobTransition{
		ErrorClass: "no_candidate", ErrorDetail: raw,
	}); err != nil {
		t.Fatal(err)
	}
	job := create(episode)
	retry := int64(1800000000)
	if _, err := s.TransitionJob(ctx, job.ID, job.Version, registry.JobWaiting, registry.JobTransition{
		ResumeState: registry.JobRequested, WaitReason: "capacity", NextAttemptAt: &retry,
	}); err != nil {
		t.Fatal(err)
	}
	attempt, err := s.CreateAttempt(ctx, registry.DownloadAttempt{JobID: job.ID, SubmissionState: registry.SubmissionConfirmed})
	if err != nil {
		t.Fatal(err)
	}
	ingest, err := s.PrepareIngest(ctx, registry.LibraryIngest{
		AttemptID: attempt.ID, TMDBID: 123, MediaType: "tv", Season: &season, Episode: &episode,
		StagingPath: "/" + canary, StagedDev: 1, StagedIno: 2, StagedSHA256: canary, FinalPath: "/" + canary,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Import the inconsistent legacy row directly. New registrations require a verified ledger.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE library_ingest SET state='committed', committed_version=3, version=3, finished_at=updated_at WHERE id=?`, ingest.ID); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendEvent(ctx, "download.job.transition", map[string]any{"job_id": old.ID, "error": raw}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out, err := downloadWhy(dir, "--json")
	if err != nil {
		t.Fatal(err)
	}
	var report decision.Report
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if report.History != "no_history" || report.LastSearch != nil || len(report.Rounds) != 0 || len(report.Jobs) != 2 {
		t.Fatalf("interpreted old jobs as search history: %s", out)
	}
	current, failed := report.Jobs[0], report.Jobs[1]
	if current.ID != job.ID || current.WaitReason != "capacity" || current.NextAttemptAt == nil || *current.NextAttemptAt != retry ||
		len(current.Ingests) != 1 || current.Ingests[0].State != "committed" || current.Ingests[0].AttemptID != attempt.ID ||
		failed.ID != old.ID || failed.ErrorClass != "no_candidate" || len(failed.Attempts) != 1 || failed.Attempts[0].ID != a.ID ||
		failed.Attempts[0].SubmissionState != "failed" || failed.Attempts[0].FailureClass != "unknown" {
		t.Fatalf("incorrect current evidence: %s", out)
	}
	human, err := downloadWhy(dir)
	if err != nil || !strings.Contains(human, "Search and selection details are unavailable") || !strings.Contains(human, "next retry") ||
		!strings.Contains(human, "imported") || strings.Contains(human, "returned no results") {
		t.Fatalf("human explanation: %s %v", human, err)
	}
	for _, forbidden := range []string{canary, "tracker.invalid", "https:", "error_detail", "external_id", "save_path", "final_path", "snapshot", "payload"} {
		if strings.Contains(out+human, forbidden) {
			t.Fatalf("leaked %q: %s %s", forbidden, out, human)
		}
	}
	after, err := os.ReadFile(path)
	files, listErr := os.ReadDir(dir)
	if err != nil || listErr != nil || !bytes.Equal(before, after) || len(files) != 1 {
		t.Fatalf("read mutated registry: %v %v %v", err, listErr, files)
	}
}

func TestDownloadWhyRealSearchOnOlderPage(t *testing.T) {
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, round := range []decision.Round{
		{TMDBID: 123, Season: 1, Episodes: []decision.Episode{{Episode: 12, Outcome: "no_eligible", TargetQuality: "1080p"}},
			Queries:    []decision.Query{{Source: "索引", Text: "星河 S01", Status: "ok", Returned: 1}},
			Candidates: []decision.Candidate{{ID: "A", Title: "星河 S01E12", Quality: "720p", Reason: "below_target_quality"}}},
		{TMDBID: 123, Season: 1, Episodes: []decision.Episode{{Episode: 12, Outcome: "waiting", Reason: "active_job"}}},
	} {
		if err := decision.Record(context.Background(), s, round); err != nil {
			t.Fatal(err)
		}
	}
	human, err := downloadWhy(dir, "--limit", "1")
	if err != nil || !strings.Contains(human, "active job exists") || !strings.Contains(human, "Last search") ||
		!strings.Contains(human, "no candidates passed the filters") || !strings.Contains(human, "--before") {
		t.Fatalf("latest human output: %s %v", human, err)
	}
	out, err := downloadWhy(dir, "--limit", "1", "--json")
	var page decision.Report
	if err != nil || json.Unmarshal([]byte(out), &page) != nil || page.NextBefore == 0 || len(page.Rounds) != 1 ||
		page.Rounds[0].Outcome != "waiting" || page.LastSearch == nil || page.LastSearch.Outcome != "no_eligible" {
		t.Fatalf("latest JSON: %s %v", out, err)
	}
	human, err = downloadWhy(dir, "--before", strconv.FormatInt(page.NextBefore, 10))
	if err != nil || !strings.Contains(human, "星河 S01E12") || !strings.Contains(human, "below target quality") ||
		!strings.Contains(human, "coverage unknown") || strings.Contains(human, "active job exists") {
		t.Fatalf("older human output: %s %v", human, err)
	}
}
