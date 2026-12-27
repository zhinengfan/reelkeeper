package download

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type selectionRPC struct {
	*transmissionMock
	url, reject string
	code, left  int
	requests    int
	launches    [][]int
}

func (d *selectionRPC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	var q struct {
		Method    string
		Arguments struct {
			IDs  []string
			Want []int `json:"files-wanted"`
			Skip []int `json:"files-unwanted"`
		}
	}
	if err != nil || json.Unmarshal(body, &q) != nil {
		d.t.Error("invalid RPC request")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	d.mu.Lock()
	d.requests++
	if q.Method != "torrent-set" && q.Method != "torrent-start" {
		d.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		d.transmissionMock.ServeHTTP(w, r)
		return
	}
	defer d.mu.Unlock()
	if !slices.Equal(q.Arguments.IDs, []string{d.hash}) {
		d.t.Error("command sent to a different torrent")
	}
	if q.Method == "torrent-set" {
		d.sets++
	} else {
		d.starts++
	}
	if q.Method == d.reject && d.left > 0 {
		d.left--
		if d.code == http.StatusConflict {
			w.Header().Set("X-Transmission-Session-Id", fmt.Sprint("session-", d.requests))
		}
		w.WriteHeader(d.code)
		return
	}
	if q.Method == "torrent-start" {
		if !d.readback || d.status != 0 {
			d.t.Error("start without a stopped, checked selection")
		}
		d.status = 4
		d.launches = append(d.launches, d.selected())
	} else {
		d.readback = false
		for _, i := range q.Arguments.Skip {
			d.files[i].Priority = 0
		}
		for _, i := range q.Arguments.Want {
			d.files[i].Priority = 1
		}
	}
	fmt.Fprint(w, `{"result":"success","arguments":{}}`)
}

func (d *selectionRPC) selected() []int {
	var selected []int
	for i, f := range d.files {
		if f.Priority == 1 {
			selected = append(selected, 11+i)
		}
	}
	return selected
}

func (d *selectionRPC) refuse(method string, code, count int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reject, d.code, d.left = method, code, count
}

func (d *selectionRPC) requestCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.requests
}

func selectionFixture(t *testing.T, episodes ...int) (*fixture, *selectionRPC, []int64) {
	t.Helper()
	f, index := packFixture(t)
	hash := index.addPack(t, f, "season", 11, 13)
	files := slices.Clone(index.fileMap[hash])
	slices.Reverse(files)
	d := &selectionRPC{transmissionMock: &transmissionMock{t: t, hash: hash, dir: f.savePath, data: index.candidates[0].Payload, files: files}}
	server := httptest.NewServer(d)
	t.Cleanup(server.Close)
	d.url = server.URL
	f.cfg.Indexer = index
	f.cfg.Adapter = transmissionDriver(t, d.url)
	f.cfg.Now = func() time.Time { return f.now }
	f.policy.cfg.MaxAttempts = 2
	f.policy.cfg.PollInterval = time.Minute
	ids := packJobs(t, f, episodes...)
	packStep(t, f, ids, 0)
	return f, d, ids
}

func (d *selectionRPC) restart(t *testing.T, f *fixture) {
	t.Helper()
	f.cfg.Adapter = transmissionDriver(t, d.url)
	r := f.reopen(t)
	if rep, err := r.Recover(f.ctx); err != nil || len(rep.Errors) != 0 {
		t.Fatal(rep.Errors, err)
	}
	if rep, err := r.RunDue(f.ctx, 1); err != nil || len(rep.Errors) != 0 {
		t.Fatal(rep.Errors, err)
	}
}

func (d *selectionRPC) expectIdle(t *testing.T, f *fixture) {
	t.Helper()
	before := d.requestCount()
	d.restart(t, f)
	r, _ := ForService(f.runner(t))
	if rep, err := r.RunDue(f.ctx, 1); err != nil || len(rep.Errors) != 0 {
		t.Fatal(rep.Errors, err)
	}
	if calls := d.requestCount() - before; calls != 0 {
		t.Fatalf("unexpected RPCs while waiting: %d", calls)
	}
}

func TestTransmissionRetriesRejectedSelection(t *testing.T) {
	for _, method := range []string{"torrent-set", "torrent-start"} {
		t.Run(method, func(t *testing.T) {
			f, d, ids := selectionFixture(t, 12, 13)
			d.refuse(method, http.StatusConflict, 1)
			first := packStep(t, f, ids, 0)
			if first.State != registry.JobWaiting || first.NextAttemptAt == nil || strValue(first.ResumeState) != "queued" {
				t.Fatalf("lost the original pack: %s resume=%s", first.State, strValue(first.ResumeState))
			}
			f.now = time.Unix(*first.NextAttemptAt-1, 0)
			d.expectIdle(t, f)
			f.now = f.now.Add(time.Second)
			d.restart(t, f)
			d.restart(t, f)
			for _, job := range f.jobs(t) {
				if job.State != registry.JobDownloading || job.AttemptNo != 1 {
					t.Fatalf("E%d state=%s attempt=%d", *job.Episode, job.State, job.AttemptNo)
				}
			}
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.adds != 1 || d.sets+d.starts != 3 || len(d.launches) != 1 || !slices.Equal(d.launches[0], []int{12, 13}) {
				t.Fatalf("adds=%d sets=%d starts=%d launched=%v", d.adds, d.sets, d.starts, d.launches)
			}
		})
	}
}

func TestTransmissionRetriesRejectedWithdrawal(t *testing.T) {
	for _, episodes := range [][]int{{12}, {12, 13}} {
		t.Run(fmt.Sprint(episodes), func(t *testing.T) {
			f, d, ids := selectionFixture(t, episodes...)
			job := packStep(t, f, ids, 0)
			d.refuse("torrent-set", http.StatusConflict, 1)
			canceled, err := f.runner(t).Cancel(f.ctx, job.ID, job.Version)
			if !errors.Is(err, ErrSelectionPending) || canceled.State != registry.JobCanceled {
				t.Fatal(canceled.State, err)
			}
			if len(episodes) == 1 {
				d.expectIdle(t, f)
			}
			f.now = f.now.Add(time.Minute)
			d.restart(t, f)
			a, err := f.runner(t).latestAttempt(f.ctx, job.ID)
			if err != nil || a.FailureClass != nil {
				t.Fatal("withdrawal still pending", strValue(a.FailureClass), err)
			}
			if len(episodes) == 2 && f.jobs(t)[1].State != registry.JobDownloading {
				t.Fatal("sibling no longer downloading")
			}
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.adds != 1 || d.sets != 3 || d.starts != 1 || !slices.Equal(d.selected(), episodes[1:]) ||
				(len(episodes) == 2 && (d.stops != 0 || d.status != 4)) || (len(episodes) == 1 && (d.stops != 1 || d.status != 0)) {
				t.Fatalf("adds=%d sets=%d starts=%d stops=%d selected=%v", d.adds, d.sets, d.starts, d.stops, d.selected())
			}
		})
	}
}

func TestTransmissionSelectionRequiresReview(t *testing.T) {
	for _, tc := range []struct {
		method string
		first  int
	}{{"torrent-set", 0}, {"torrent-start", 1}} {
		t.Run(tc.method, func(t *testing.T) {
			f, d, ids := selectionFixture(t, 12, 13)
			d.refuse(tc.method, http.StatusConflict, 10)
			packStep(t, f, ids, 0)
			for range 6 {
				f.now = f.now.Add(time.Hour)
				d.restart(t, f)
			}
			jobs := f.jobs(t)
			for _, j := range jobs {
				if !j.Paused() || strValue(j.WaitReason) != registry.SubmissionReview || j.StepFailures != 2 {
					t.Fatalf("E%d state=%s reason=%s failures=%d", *j.Episode, j.State, strValue(j.WaitReason), j.StepFailures)
				}
			}
			d.expectIdle(t, f)
			d.mu.Lock()
			if d.left != 8 || d.adds != 1 || len(d.launches) != 0 {
				t.Errorf("limit exceeded: adds=%d sets=%d starts=%d", d.adds, d.sets, d.starts)
			}
			d.mu.Unlock()
			d.refuse("", 0, 0)
			for _, i := range []int{tc.first, 1 - tc.first} {
				retryAfterReview(t, f, jobs[i])
				if j := packStep(t, f, ids, i); j.State != registry.JobDownloading || j.AttemptNo != 1 {
					t.Fatalf("E%d did not resume: %s", *j.Episode, j.State)
				}
			}
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.adds != 1 || len(d.launches) != 2 || !slices.Equal(d.launches[0], []int{12 + tc.first}) || !slices.Equal(d.launches[1], []int{12, 13}) {
				t.Fatalf("adds=%d launched=%v", d.adds, d.launches)
			}
		})
	}
}

func TestTransmissionSelectionBackoffAfterMixedReplies(t *testing.T) {
	f, d, ids := selectionFixture(t, 12, 13)
	f.policy.cfg.MaxAttempts = 3
	d.refuse("torrent-start", http.StatusConflict, 1)
	packStep(t, f, ids, 0)
	f.now = f.now.Add(time.Minute)
	d.refuse("torrent-start", http.StatusBadGateway, 1)
	packStep(t, f, ids, 0)
	packStep(t, f, ids, 0)
	f.now = f.now.Add(2*time.Minute - time.Second)
	for range 3 {
		d.expectIdle(t, f)
	}
	f.now = f.now.Add(time.Second)
	r, _ := ForService(f.reopen(t))
	for range 4 {
		if rep, err := r.RunDue(f.ctx, 1); err != nil || len(rep.Errors) > 0 {
			t.Fatal(rep.Errors, err)
		}
	}
	for _, j := range f.jobs(t) {
		if !j.Paused() || j.StepFailures != 3 {
			t.Fatalf("E%d state=%s failures=%d", *j.Episode, j.State, j.StepFailures)
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.adds != 1 || d.starts != 2 || len(d.launches) > 0 {
		t.Fatalf("repeated an uncertain start: adds=%d starts=%d", d.adds, d.starts)
	}
}

func TestTransmissionUnknownSelectionReceipt(t *testing.T) {
	for _, method := range []string{"torrent-set", "torrent-start"} {
		t.Run(method, func(t *testing.T) {
			f, d, ids := selectionFixture(t, 12, 13)
			d.refuse(method, http.StatusBadGateway, 1)
			first := packStep(t, f, ids, 0)
			if first.NextAttemptAt == nil || strValue(first.ResumeState) != "queued" {
				t.Fatal("lost receipt did not reserve the original pack")
			}
			d.expectIdle(t, f)
			for range 6 {
				f.now = f.now.Add(time.Hour)
				d.restart(t, f)
			}
			a, err := f.runner(t).latestAttempt(f.ctx, first.ID)
			if err != nil || a.SubmissionState != registry.SubmissionUnknown || a.Rechecks != 2 {
				t.Fatalf("receipt=%s checks=%d err=%v", a.SubmissionState, a.Rechecks, err)
			}
			owner := f.jobs(t)[0]
			if owner.State != registry.JobFailed || strValue(owner.ErrorClass) != "receipt_required" || !errors.Is(f.runner(t).CheckRetry(f.ctx, owner), store.ErrExists) {
				t.Fatalf("receipt no longer held: %s %s", owner.State, strValue(owner.ErrorClass))
			}
			d.expectIdle(t, f)
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.adds != 1 || d.sets != 1 || len(d.launches) != 0 || d.starts > 1 {
				t.Fatalf("repeated uncertain command: adds=%d sets=%d starts=%d", d.adds, d.sets, d.starts)
			}
		})
	}
}

func TestTransmissionLateSelectionReceipt(t *testing.T) {
	for _, method := range []string{"torrent-set", "torrent-start"} {
		t.Run(method, func(t *testing.T) {
			f, d, ids := selectionFixture(t, 12, 13)
			d.refuse(method, http.StatusBadGateway, 1)
			j := packStep(t, f, ids, 0)
			d.mu.Lock()
			if method == "torrent-set" {
				d.files[0].Priority = 0
			} else {
				d.status = 4
			}
			d.mu.Unlock()
			if j.NextAttemptAt == nil {
				t.Fatal("no receipt check scheduled")
			}
			f.now = time.Unix(*j.NextAttemptAt, 0)
			f.cfg.Adapter = transmissionDriver(t, d.url)
			f.reopen(t)
			packStep(t, f, ids, 1)
			for _, job := range f.jobs(t) {
				if job.State != registry.JobDownloading {
					t.Fatalf("E%d state=%s", *job.Episode, job.State)
				}
			}
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.adds != 1 || d.sets != 1 || d.starts != 1 || !slices.Equal(d.selected(), []int{12, 13}) {
				t.Fatalf("adds=%d sets=%d starts=%d selected=%v", d.adds, d.sets, d.starts, d.selected())
			}
		})
	}
}

func TestTransmissionCanceledSelectionSharesReceiptLimit(t *testing.T) {
	for _, method := range []string{"torrent-set", "torrent-start"} {
		t.Run(method, func(t *testing.T) {
			f, d, ids := selectionFixture(t, 12, 13)
			d.refuse(method, http.StatusBadGateway, 1)
			j := packStep(t, f, ids, 0)
			if _, err := f.runner(t).Cancel(f.ctx, j.ID, j.Version); !errors.Is(err, ErrSelectionPending) {
				t.Fatal("cancellation dropped the receipt", err)
			}
			d.expectIdle(t, f)
			f.now = f.now.Add(time.Minute)
			d.restart(t, f)
			f.now = f.now.Add(time.Hour)
			d.expectIdle(t, f)
			a, err := f.runner(t).latestAttempt(f.ctx, j.ID)
			if err != nil || a.SubmissionState != registry.SubmissionUnknown || a.Rechecks != 2 || strValue(a.FailureClass) != "selection_pending" {
				t.Fatalf("receipt=%s checks=%d hold=%s err=%v", a.SubmissionState, a.Rechecks, strValue(a.FailureClass), err)
			}
		})
	}
}

func TestTransmissionClosedProbeSkipsStaleReceipt(t *testing.T) {
	f, d, ids := selectionFixture(t, 12)
	d.refuse("torrent-start", http.StatusBadGateway, 1)
	j := packStep(t, f, ids, 0)
	r := f.runner(t)
	before, err := r.latestAttempt(f.ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	canceled, err := r.Cancel(f.ctx, j.ID, j.Version)
	if !errors.Is(err, ErrSelectionPending) {
		t.Fatal("lost receipt on cancellation", err)
	}
	f.now = f.now.Add(time.Minute)
	if err := f.st.RecordClosedProbe(f.ctx, before, f.now.Unix(), true); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatal("accepted a receipt from before cancellation", err)
	}
	if err := f.st.RecordWithdrawalProbe(f.ctx, before, f.now.Unix()); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatal("charged a withdrawal using a receipt from before cancellation", err)
	}
	requests := d.requestCount()
	var report RecoveryReport
	if r.reconcileAttempt(f.ctx, canceled, before, f.now, &report) || len(report.Errors) != 0 {
		t.Fatal("processed a superseded probe", report.Errors)
	}
	if requests != d.requestCount() {
		t.Fatal("queried a superseded receipt")
	}
}

func TestTransmissionRejectedWithdrawalAfterLateAdd(t *testing.T) {
	f, d, ids := selectionFixture(t, 12, 13)
	d.mu.Lock()
	d.mode = "lost add"
	d.mu.Unlock()
	j := packStep(t, f, ids, 0)
	if _, err := f.runner(t).Cancel(f.ctx, j.ID, j.Version); !errors.Is(err, ErrSelectionPending) {
		t.Fatal("lost add no longer reserved", err)
	}
	f.now = f.now.Add(time.Minute)
	d.mu.Lock()
	d.visible = true
	d.mu.Unlock()
	d.refuse("torrent-set", http.StatusConflict, 1)
	packStep(t, f, ids, 1)
	a, err := f.runner(t).latestAttempt(f.ctx, j.ID)
	if err != nil || strValue(a.FailureClass) != "selection_pending" {
		t.Fatal("confirming the add released the canceled episode", err)
	}
	d.expectIdle(t, f)
	f.now = f.now.Add(time.Minute)
	if _, _, due, err := f.runner(t).closedProbe(f.ctx, a.ID, f.now, 2); err != nil || due {
		t.Fatal("stale add probe competed with the withdrawal", err)
	}
	d.restart(t, f)
	d.restart(t, f)
	a, err = f.runner(t).latestAttempt(f.ctx, j.ID)
	if err != nil || a.FailureClass != nil || f.jobs(t)[1].State != registry.JobDownloading {
		t.Fatal("did not finish the withdrawal", err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.adds != 1 || len(d.launches) != 1 || !slices.Equal(d.launches[0], []int{13}) {
		t.Fatalf("adds=%d launched=%v", d.adds, d.launches)
	}
}

func TestTransmissionWithdrawalLimit(t *testing.T) {
	for _, tc := range []struct {
		episodes          []int
		code, sets, stops int
	}{
		{[]int{12}, http.StatusConflict, 3, 1},
		{[]int{12}, http.StatusBadGateway, 2, 1},
		{[]int{12, 13}, http.StatusConflict, 3, 1},
		{[]int{12, 13}, http.StatusBadGateway, 2, 0},
	} {
		t.Run(fmt.Sprint(http.StatusText(tc.code), tc.episodes), func(t *testing.T) {
			f, d, ids := selectionFixture(t, tc.episodes...)
			j := packStep(t, f, ids, 0)
			d.refuse("torrent-set", tc.code, 10)
			if _, err := f.runner(t).Cancel(f.ctx, j.ID, j.Version); !errors.Is(err, ErrSelectionPending) {
				t.Fatal("withdrawal dropped the receipt", err)
			}
			if len(ids) == 2 {
				sibling := f.jobs(t)[1]
				before := d.requestCount()
				if _, err := f.runner(t).Cancel(f.ctx, sibling.ID, sibling.Version); !errors.Is(err, ErrSelectionPending) {
					t.Fatal("sibling dropped the receipt", err)
				}
				if d.requestCount() != before {
					t.Error("second cancellation bypassed the shared delay")
				}
			}
			d.expectIdle(t, f)
			f.now = f.now.Add(time.Minute)
			d.restart(t, f)
			f.now = f.now.Add(time.Hour)
			d.expectIdle(t, f)
			held, err := f.st.ListJobs(f.ctx, store.JobFilter{ReservingOnly: true})
			if err != nil || len(held) != len(ids) {
				t.Fatal("canceled episode no longer reserved", err)
			}
			for _, job := range held {
				if !slices.Contains(ids, job.ID) || job.State != registry.JobCanceled {
					t.Fatal("wrong reservation", job.ID, job.State)
				}
			}
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.adds != 1 || d.starts != 1 || d.stops != tc.stops || d.sets != tc.sets {
				t.Fatalf("adds=%d starts=%d stops=%d sets=%d", d.adds, d.starts, d.stops, d.sets)
			}
		})
	}
}

func TestTransmissionSelectionRespectsNewEvidence(t *testing.T) {
	for _, change := range []string{"withdrawn", "manual selection"} {
		t.Run(change, func(t *testing.T) {
			f, d, ids := selectionFixture(t, 12, 13)
			d.refuse("torrent-start", http.StatusConflict, 1)
			packStep(t, f, ids, 0)
			if change == "withdrawn" {
				if _, _, err := f.st.AddWithdrawal(f.ctx, registry.Withdrawal{TMDBID: 101, Scope: "episode", Season: intPtr(1), Episode: intPtr(12)}); err != nil {
					t.Fatal(err)
				}
			} else {
				d.mu.Lock()
				d.files[0].Priority = 1
				d.mu.Unlock()
			}
			for range 4 {
				f.now = f.now.Add(time.Minute)
				d.restart(t, f)
			}
			jobs := f.jobs(t)
			d.mu.Lock()
			defer d.mu.Unlock()
			if change == "withdrawn" {
				if jobs[0].State != registry.JobFailed || jobs[1].State != registry.JobDownloading || d.adds != 1 ||
					len(d.launches) != 1 || !slices.Equal(d.launches[0], []int{13}) {
					t.Fatalf("withdrawn=%s sibling=%s adds=%d launched=%v", jobs[0].State, jobs[1].State, d.adds, d.launches)
				}
			} else if d.adds != 1 || d.starts != 1 || d.sets != 1 || !slices.Equal(d.selected(), []int{11, 12, 13}) {
				t.Fatalf("overrode manual selection: adds=%d starts=%d sets=%d selected=%v", d.adds, d.starts, d.sets, d.selected())
			}
		})
	}
}

func TestShortEpisodesShareWithdrawalBudget(t *testing.T) {
	f, d, ids := selectionFixture(t, 12, 13)
	packStep(t, f, ids, 0)
	d.mu.Lock()
	for _, i := range []int{1, 2} {
		d.files[i].Completed = d.files[i].Size
	}
	d.mu.Unlock()
	f.verifier.verification.Duration = time.Minute
	for _, i := range []int{1, 0} {
		if j := packStep(t, f, ids, i); j.State != registry.JobVerifying {
			t.Fatal(j.ID, j.State)
		}
	}
	d.refuse("torrent-set", http.StatusConflict, 2)
	for _, i := range []int{1, 0} {
		if j := packStep(t, f, ids, i); j.State != registry.JobWaiting || strValue(j.ResumeState) != "searching" {
			t.Fatal(j.ID, j.State)
		}
	}

	r, _ := ForService(f.reopen(t))
	for range 12 {
		f.now = f.now.Add(time.Minute)
		if rep, err := r.RunDue(f.ctx, 1); err != nil || len(rep.Errors) != 0 {
			t.Fatal(rep.Errors, err)
		}
	}
	d.mu.Lock()
	d.visible = false
	d.mu.Unlock()
	before := d.requestCount()
	for _, i := range []int{1, 0} {
		j, err := f.st.GetJob(f.ctx, ids[i])
		if err != nil || j.State != registry.JobFailed || strValue(j.ErrorClass) != "receipt_required" {
			t.Fatalf("job %d: %s (%s): %v", ids[i], j.State, strValue(j.ErrorClass), err)
		}
		r := f.runner(t)
		a, err := r.latestAttempt(f.ctx, j.ID)
		if err != nil || a.Rechecks != 2 || !errors.Is(r.CheckRetry(f.ctx, j), store.ErrExists) {
			t.Fatal("unresolved withdrawal lost its reservation or budget", a.Rechecks, err)
		}
		if err := f.st.ResolveSubmission(f.ctx, a.ID, j.Version, "ended"); err != nil {
			t.Fatal(err)
		}
		f.now = f.now.Add(time.Hour)
		d.expectIdle(t, f)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.requests != before || d.adds != 1 || d.sets != 3 {
		t.Fatalf("extra requests after review: adds=%d sets=%d", d.adds, d.sets)
	}
}
