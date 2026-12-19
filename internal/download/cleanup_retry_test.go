package download

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// TestJobTransitionLogsCarryJobAndAttemptID pins phase 2 minimal
// observability for internal/download: every job state transition writes one
// structured line with job_id, from and to, and attempt_id once an attempt
// exists, so a job's journey is reconstructable from the log alone.
func TestJobTransitionLogsCarryJobAndAttemptID(t *testing.T) {
	f := newFixture(t)
	var buf bytes.Buffer
	f.cfg.Logger = rklog.New(&buf, rklog.LevelInfo)
	f.plan(t)
	f.runUntil(t, f.runner(t), registry.JobCompleted, 10)

	completed := 0
	for _, line := range structuredLines(t, &buf) {
		if line["msg"] != "download.job_transition" {
			continue
		}
		jobID, ok := line["job_id"].(float64)
		if !ok || jobID <= 0 {
			t.Errorf("job_id = %v, want a positive job id", line["job_id"])
		}
		if line["from"] == nil || line["to"] == nil {
			t.Errorf("transition line missing from/to: %v", line)
		}
		if line["to"] == "completed" {
			completed++
			if attemptID, ok := line["attempt_id"].(float64); !ok || attemptID <= 0 {
				t.Errorf("completed transition attempt_id = %v, want the job's attempt id", line["attempt_id"])
			}
		}
	}
	if completed == 0 {
		t.Error("no download.job_transition line for to=completed; the job's final state is unlogged")
	}
}

// TestCleanupFailureKeepsScanAndRecovers: a staging cleanup failure
// after a committed ingest no longer skips finalization. The job stays
// Completed (the committed ingest is never rolled back), the scan
// notification still runs, CleanedAt stays nil, and the next Recover retries
// the cleanup instead of waiting for a restart.
func TestCleanupFailureKeepsScanAndRecovers(t *testing.T) {
	f := newFixture(t)
	f.plan(t)
	runner := f.runner(t)
	f.runUntil(t, runner, registry.JobIngesting, 5)
	if _, err := runner.RunDue(f.ctx, 1); err != nil {
		t.Fatal(err)
	} // ingest prepared
	ingests, _ := f.st.ListIngests(f.ctx, store.IngestFilter{AttemptID: 1})
	if len(ingests) != 1 {
		t.Fatalf("ingests=%+v", ingests)
	}
	if _, err := runner.RunDue(f.ctx, 1); err != nil {
		t.Fatal(err)
	} // ingest published

	// Sabotage the staging file so cleanupStaging refuses to remove it: the
	// exact-file guard sees a replaced path and errors.
	if err := os.Remove(ingests[0].StagingPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(ingests[0].StagingPath, 0o755); err != nil {
		t.Fatal(err)
	}

	report, err := runner.RunDue(f.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	jobs := f.jobs(t)
	if len(jobs) != 1 || jobs[0].State != registry.JobCompleted {
		t.Fatalf("jobs = %+v, want the single job Completed despite the cleanup failure", jobs)
	}
	ingests, _ = f.st.ListIngests(f.ctx, store.IngestFilter{AttemptID: 1})
	if len(ingests) != 1 {
		t.Fatalf("ingests=%+v", ingests)
	}
	ingest := ingests[0]
	if ingest.State != registry.IngestCommitted {
		t.Errorf("ingest state = %s, want committed (never rolled back)", ingest.State)
	}
	if ingest.CleanedAt != nil {
		t.Errorf("CleanedAt = %v, want nil: the cleanup failed and must be retried", ingest.CleanedAt)
	}
	if ingest.ScanNotifiedAt == nil {
		t.Errorf("ScanNotifiedAt = nil, want the scan notification to run despite the cleanup failure")
	}
	if f.scan.count() != 1 {
		t.Errorf("scan calls = %d, want 1", f.scan.count())
	}
	joined := strings.Join(report.Errors, "\n")
	if !strings.Contains(joined, "staging cleanup") {
		t.Errorf("report errors = %v, want the cleanup failure recorded in the round report", report.Errors)
	}

	// Repair the staging path and let the next Recover finish the job.
	if err := os.RemoveAll(ingests[0].StagingPath); err != nil {
		t.Fatal(err)
	}
	recovery, err := runner.Recover(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(recovery.Errors) != 0 {
		t.Errorf("recovery errors = %v, want none", recovery.Errors)
	}
	ingests, _ = f.st.ListIngests(f.ctx, store.IngestFilter{AttemptID: 1})
	if len(ingests) != 1 || ingests[0].CleanedAt == nil {
		t.Fatalf("ingests = %+v, want CleanedAt set by the Recover retry", ingests)
	}
	// The retry finishes the cleanup only: the scan notification already ran
	// (ScanNotifiedAt is set), so it must not fire a second time.
	if f.scan.count() != 1 {
		t.Errorf("scan calls after Recover = %d, want 1: the cleanup retry must not re-send the scan notification", f.scan.count())
	}
}

// faultStore fails MarkIngestCleaned once: the staging cleanup succeeded but
// the registry refused to record it. That is the pass-through path the round
// must keep visible (report + scan still runs) and retryable (CleanedAt stays
// nil, the next Recover finishes it). The injection itself lives in
// download_test.go's faultStore (markCleanedFail).

// TestMarkCleanedFailureKeepsScanAndRetries covers the other half:
// cleanup succeeds but MarkIngestCleaned fails. The job stays Completed, the
// scan notification still runs, CleanedAt stays nil, the round report carries
// the failure, and the next Recover retries the mark instead of losing it.
func TestMarkCleanedFailureKeepsScanAndRetries(t *testing.T) {
	f := newFixture(t)
	f.cfg.Store = &faultStore{Store: f.st, markCleanedFail: true}
	f.plan(t)
	runner := f.runner(t)
	f.runUntil(t, runner, registry.JobIngesting, 5)

	var finalize RunReport
	for i := 0; i < 8; i++ {
		jobs := f.jobs(t)
		if len(jobs) == 1 && jobs[0].State == registry.JobCompleted {
			break
		}
		report, err := runner.RunDue(f.ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		finalize = report
	}
	jobs := f.jobs(t)
	if len(jobs) != 1 || jobs[0].State != registry.JobCompleted {
		t.Fatalf("jobs = %+v, want the single job Completed despite the mark-cleaned failure", jobs)
	}
	joined := strings.Join(finalize.Errors, "\n")
	if !strings.Contains(joined, "mark ingest cleaned") {
		t.Errorf("report errors = %v, want the mark-cleaned failure recorded in the round report", finalize.Errors)
	}
	ingests, _ := f.st.ListIngests(f.ctx, store.IngestFilter{AttemptID: 1})
	if len(ingests) != 1 {
		t.Fatalf("ingests=%+v", ingests)
	}
	if ingests[0].CleanedAt != nil {
		t.Errorf("CleanedAt = %v, want nil: the mark-cleaned failure must stay retryable", ingests[0].CleanedAt)
	}
	if ingests[0].ScanNotifiedAt == nil {
		t.Errorf("ScanNotifiedAt = nil, want the scan notification to run despite the failure")
	}
	if f.scan.count() != 1 {
		t.Errorf("scan calls = %d, want 1", f.scan.count())
	}

	// The next Recover retries the mark (the injected fault fires once).
	recovery, err := runner.Recover(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(recovery.Errors) != 0 {
		t.Errorf("recovery errors = %v, want none", recovery.Errors)
	}
	ingests, _ = f.st.ListIngests(f.ctx, store.IngestFilter{AttemptID: 1})
	if len(ingests) != 1 || ingests[0].CleanedAt == nil {
		t.Fatalf("ingests = %+v, want CleanedAt set by the Recover retry", ingests)
	}
	if f.scan.count() != 1 {
		t.Errorf("scan calls after Recover = %d, want 1: the retry must not re-send the scan notification", f.scan.count())
	}
}

// TestFailedTransitionLogsWarnWithErrorDetail pins the phase 2 rework's major
// fix: a job landing on failed is a warn line carrying the human reason
// (error_detail) and the work coordinates — an operator filtering warn/error
// sees every download failure, and the line aligns with lifecycle.step.
func TestFailedTransitionLogsWarnWithErrorDetail(t *testing.T) {
	f := newFixture(t)
	var buf bytes.Buffer
	f.cfg.Logger = rklog.New(&buf, rklog.LevelInfo)
	// File progress 0.9: the exact-file gate rejects it and fails the job with
	// the invalid_torrent_file class and a detail string.
	fs := f.adapter.fileMap[f.adapter.candidates[0].ExternalID]
	fs[0].Progress = 0.9
	f.adapter.fileMap[f.adapter.candidates[0].ExternalID] = fs
	f.plan(t)
	job := f.runUntil(t, f.runner(t), registry.JobFailed, 6)
	if job.ErrorClass == nil || *job.ErrorClass != "invalid_torrent_file" {
		t.Fatalf("job = %+v, want failed with invalid_torrent_file", job)
	}

	var failed map[string]any
	transitions := 0
	for _, line := range structuredLines(t, &buf) {
		if line["msg"] != "download.job_transition" {
			continue
		}
		transitions++
		if line["to"] == "failed" && failed == nil {
			failed = line
		}
	}
	if transitions == 0 {
		t.Fatal("no download.job_transition lines at all; the job's journey is unlogged")
	}
	if failed == nil {
		t.Fatal("no download.job_transition line for to=failed; the failure is unlogged")
	}
	if failed["level"] != "warn" {
		t.Errorf("level = %v, want warn for a failed job (warn/error filtering must surface it)", failed["level"])
	}
	if failed["error_class"] != "invalid_torrent_file" {
		t.Errorf("error_class = %v, want invalid_torrent_file", failed["error_class"])
	}
	if detail, ok := failed["error_detail"].(string); !ok || detail == "" {
		t.Errorf("error_detail = %v, want the human reason on the line", failed["error_detail"])
	}
	if failed["tmdb_id"] != float64(101) {
		t.Errorf("tmdb_id = %v, want 101", failed["tmdb_id"])
	}
	if failed["season"] != float64(1) || failed["episode"] != float64(1) {
		t.Errorf("season/episode = %v/%v, want 1/1", failed["season"], failed["episode"])
	}
}

// TestJobTransitionLogsCarryRound pins the round correlation: every executor
// tick stamps its round id, so one tick's transition lines group together.
func TestJobTransitionLogsCarryRound(t *testing.T) {
	f := newFixture(t)
	var buf bytes.Buffer
	f.cfg.Logger = rklog.New(&buf, rklog.LevelInfo)
	f.ctx = rklog.WithRound(f.ctx, "round-xyz")
	f.plan(t)
	f.runUntil(t, f.runner(t), registry.JobCompleted, 10)

	transitions := 0
	for _, line := range structuredLines(t, &buf) {
		if line["msg"] != "download.job_transition" {
			continue
		}
		transitions++
		if line["round"] != "round-xyz" {
			t.Errorf("transition line round = %v, want round-xyz", line["round"])
		}
	}
	if transitions == 0 {
		t.Fatal("no download.job_transition lines; nothing to carry the round on")
	}
}

// structuredLines decodes every JSON line in the buffer.
func structuredLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(buf.String())
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	out := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var fields map[string]any
		if err := json.Unmarshal([]byte(line), &fields); err != nil {
			t.Fatalf("log line is not JSON: %v (%q)", err, line)
		}
		out = append(out, fields)
	}
	return out
}
