package download

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/mediaprobe"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func repeatedStepFailures(t *testing.T, f *fixture, steps int) registry.DownloadJob {
	t.Helper()
	f.cfg.Now = func() time.Time { return f.now }
	for i := 0; i < steps; i++ {
		f.now = f.now.Add(time.Hour)
		r, _ := ForService(f.reopen(t))
		if rep, err := r.RunDue(f.ctx, 1); err != nil || len(rep.Errors) != 0 {
			t.Fatal(rep.Errors, err)
		}
	}
	return f.jobs(t)[0]
}

func retryAfterReview(t *testing.T, f *fixture, j registry.DownloadJob) {
	t.Helper()
	if !j.Paused() || j.NextAttemptAt == nil || *j.NextAttemptAt != 0 {
		t.Fatalf("expected manual review, got state %s, reason %s", j.State, strValue(j.WaitReason))
	}
	if err := f.runner(t).CheckRetry(f.ctx, j); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.TransitionJob(f.ctx, j.ID, j.Version, registry.JobState(*j.ResumeState), registry.JobTransition{}); err != nil {
		t.Fatal(err)
	}
}

func TestTransmissionRejectedBeforeSendStopsUntilRetry(t *testing.T) {
	f, index := packFixture(t)
	f.policy.cfg.MaxAttempts = 2
	hash := index.addPack(t, f, "season", 11, 13)
	files := slices.Clone(index.fileMap[hash])
	slices.Reverse(files)
	d := &transmissionMock{t: t, hash: hash, dir: f.savePath, data: index.candidates[0].Payload, files: files}
	var rejected atomic.Int32
	var fixed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		var req struct{ Method string }
		if err != nil || json.Unmarshal(raw, &req) != nil {
			t.Error("invalid RPC request")
			w.WriteHeader(400)
			return
		}
		if req.Method == "torrent-add" && !fixed.Load() {
			w.Header().Set("X-Transmission-Session-Id", fmt.Sprintf("test-session-%d", rejected.Add(1)))
			w.WriteHeader(http.StatusConflict)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		d.ServeHTTP(w, r)
	}))
	defer server.Close()
	f.cfg.Adapter = transmissionDriver(t, server.URL)
	f.cfg.Indexer = index
	ids := packJobs(t, f, 12)
	packStep(t, f, ids, 0)
	j := repeatedStepFailures(t, f, 12)
	a, err := f.runner(t).latestAttempt(f.ctx, j.ID)
	if err != nil || rejected.Load() != 2 || strValue(j.WaitReason) != "submission_review" || a.SubmitCount != 0 || a.SubmittedAt != nil || a.SubmissionState != registry.SubmissionPending || a.Rechecks != 0 {
		t.Fatalf("rejected=%d receipt=%s submits=%d checks=%d state=%s reason=%s err=%v", rejected.Load(), a.SubmissionState, a.SubmitCount, a.Rechecks, j.State, strValue(j.WaitReason), err)
	}
	fixed.Store(true)
	retryAfterReview(t, f, j)
	after := packStep(t, f, ids, 0)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.adds != 1 || d.starts != 1 || after.State != registry.JobDownloading || after.AttemptNo != j.AttemptNo {
		t.Fatalf("after review: state=%s adds=%d starts=%d", after.State, d.adds, d.starts)
	}
}

func TestVerifierIndeterminateRequiresReview(t *testing.T) {
	for _, class := range []mediaprobe.ErrorClass{mediaprobe.ClassProbeFailed, mediaprobe.ClassProbeMalformed} {
		t.Run(string(class), func(t *testing.T) {
			f, c, _ := remoteFixture(t, "quark")
			f.policy.cfg.MaxAttempts = 2
			f.plan(t)
			f.verifier.err = &mediaprobe.Error{Class: class}
			first := driveRun(t, f, registry.JobWaiting)
			if strValue(first.WaitReason) != "verification" || first.NextAttemptAt == nil {
				t.Fatal("missing first backoff", first.State)
			}
			j := repeatedStepFailures(t, f, 16)
			if f.verifier.calls != 2 || strValue(j.WaitReason) != "verification_review" || c.sent != 1 || c.fetches != 1 || f.adapter.submit != 0 || f.scan.count() != 0 {
				t.Fatalf("probes=%d state=%s reason=%s transfers=%d fetches=%d BT=%d", f.verifier.calls, j.State, strValue(j.WaitReason), c.sent, c.fetches, f.adapter.submit)
			}
			f.verifier.err = nil
			retryAfterReview(t, f, j)
			after := driveRun(t, f, registry.JobCompleted)
			if after.ID != first.ID || after.AttemptNo != 1 || f.verifier.calls != 3 || c.sent != 1 || c.fetches != 1 || f.scan.count() != 1 {
				t.Fatal("the same staged file was not retried exactly once")
			}
		})
	}
}

func TestBTProbeFailureResumesExistingFile(t *testing.T) {
	f := newFixture(t)
	f.policy.cfg.MaxAttempts = 2
	f.plan(t)
	f.runUntil(t, f.runner(t), registry.JobVerifying, 5)
	f.verifier.err = &mediaprobe.Error{Class: mediaprobe.ClassProbeFailed}
	j := repeatedStepFailures(t, f, 11)
	if f.verifier.calls != 2 || f.adapter.submit != 1 || strValue(j.WaitReason) != registry.VerificationReview {
		t.Fatalf("probes=%d adds=%d state=%s", f.verifier.calls, f.adapter.submit, j.State)
	}
	a, err := f.runner(t).latestAttempt(f.ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := f.runner(t).ledgerFor(f.ctx, a.ID, j)
	if err != nil || ledger.SHA256 == nil {
		t.Fatal("missing staging digest", err)
	}
	f.verifier.err = nil
	retryAfterReview(t, f, j)
	after := f.runUntil(t, f.runner(t), registry.JobCompleted, 5)
	if after.AttemptNo != 1 || f.verifier.calls != 3 || f.adapter.submit != 1 || f.scan.count() != 1 {
		t.Fatal("did not resume original BT episode")
	}
}

func TestSubmissionReviewKeepsSiblingOutOfSelection(t *testing.T) {
	f, a := packFixture(t)
	f.policy.cfg.MaxAttempts = 1
	h := a.addPack(t, f, "A", 11, 14)
	f.cfg.Adapter = rejectedAdd{a}
	ids := packJobs(t, f, 12, 13)
	packStep(t, f, ids, 0)
	held := packStep(t, f, ids, 0)
	if !held.Paused() || strValue(held.WaitReason) != registry.SubmissionReview {
		t.Fatal("expected first episode to require review", held.State, strValue(held.WaitReason))
	}
	f.cfg.Adapter = a
	active := packStep(t, f, ids, 1)
	before, err := f.st.GetJob(f.ctx, held.ID)
	if err != nil || !before.Paused() || before.Version != held.Version || active.State != registry.JobDownloading || !slices.Equal(a.selected(h), []int{13}) || a.starts != 1 || a.submit != 1 {
		t.Fatalf("held=%s sibling=%s files=%v adds=%d starts=%d err=%v", before.State, active.State, a.selected(h), a.submit, a.starts, err)
	}
	retryAfterReview(t, f, before)
	resumed := packStep(t, f, ids, 0)
	if resumed.State != registry.JobDownloading || !slices.Equal(a.selected(h), []int{12, 13}) || a.submit != 1 {
		t.Fatalf("retried=%s files=%v adds=%d", resumed.State, a.selected(h), a.submit)
	}
}
