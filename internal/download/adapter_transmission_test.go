package download

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
)

func transmissionDriver(t *testing.T, url string) *TransmissionDownloader {
	t.Helper()
	client, err := bt.NewTransmission(bt.TransmissionConfig{URL: url})
	if err != nil {
		t.Fatal(err)
	}
	driver, err := NewTransmissionDownloader("device", client)
	if err != nil {
		t.Fatal(err)
	}
	return driver
}

func TestTransmissionReadOnlyProtocol(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Method string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "session-get":
			fmt.Fprint(w, `{"result":"success","arguments":{"rpc-version":16}}`)
		case "torrent-get":
			fmt.Fprint(w, `{"result":"success","arguments":{"torrents":[]}}`)
		default:
			t.Errorf("unexpected command: %s", req.Method)
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	driver := transmissionDriver(t, srv.URL)
	if err := driver.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, err := driver.SelectionSupported(ctx); err != nil || ok || driver.Capabilities().Submit {
		t.Fatalf("advertised automatic submission without atomic labels: %t %v", ok, err)
	}
}

type transmissionMock struct {
	mu                                sync.Mutex
	t                                 *testing.T
	mode, hash, dir                   string
	data                              []byte
	files                             []ExternalFile
	labels                            []string
	visible                           bool
	status, adds, sets, starts, stops int
	readback                          bool
}

func (d *transmissionMock) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var req struct {
		Method    string
		Arguments struct {
			IDs, Fields, Labels []string
			Paused              bool
			Metainfo            []byte
			Dir                 string `json:"download-dir"`
			Wanted              []int  `json:"files-wanted"`
			Skip                []int  `json:"files-unwanted"`
		}
	}
	if r.URL.Path != "/transmission/rpc" || json.NewDecoder(r.Body).Decode(&req) != nil {
		d.t.Error("bad Transmission request")
		http.Error(w, "bad request", 400)
		return
	}
	p := req.Arguments
	if strings.HasPrefix(req.Method, "torrent-") && req.Method != "torrent-add" && !slices.Equal(p.IDs, []string{d.hash}) {
		d.t.Error("unexpected torrent target")
	}
	out := map[string]any{}
	switch req.Method {
	case "session-get":
		out["rpc-version"] = 17
	case "torrent-add":
		d.adds++
		if !p.Paused || p.Dir != d.dir || !slices.Equal(p.Metainfo, d.data) || !slices.Contains(p.Labels, "rk-category:rk-tv") {
			d.t.Error("expected a stopped add with the original torrent, path and category")
		}
		d.visible = true
		result := "torrent-added"
		if d.mode == "duplicate" {
			result = "torrent-duplicate"
		} else {
			d.labels = p.Labels
		}
		out[result] = map[string]any{"hashString": d.hash, "id": 73, "name": "fixture"}
		if d.mode == "lost add" {
			d.visible = false
			http.Error(w, "lost reply", 502)
			return
		}
	case "torrent-get":
		if !d.visible {
			out["torrents"] = []any{}
			break
		}
		row := map[string]any{"hashString": d.hash, "downloadDir": d.dir, "status": d.status, "labels": d.labels, "error": 0, "sizeWhenDone": 120, "leftUntilDone": 90, "activityDate": 12, "file-count": len(d.files)}
		if slices.Contains(p.Fields, "files") {
			var files []map[string]any
			var wanted []int
			for _, f := range d.files {
				files = append(files, map[string]any{"length": f.Size, "bytesCompleted": f.Completed, "name": f.Name})
				wanted = append(wanted, f.Priority)
			}
			row["files"], row["wanted"] = files, wanted
			if d.sets > 0 {
				d.readback = true
			}
		}
		out["torrents"] = []any{row}
	case "torrent-set":
		d.sets++
		skip := []int{0, 2}
		if d.mode == "cancel" && d.sets == 2 {
			skip = []int{1}
		}
		if d.status != 0 || !slices.Equal(p.Skip, skip) || p.Wanted != nil {
			d.t.Error("wrong selection or task was still running")
			return
		}
		if d.mode != "ignored selection" {
			for _, i := range p.Skip {
				d.files[i].Priority = 0
			}
		}
	case "torrent-start":
		d.starts++
		if !d.readback || d.files[0].Priority != 0 || d.files[1].Priority != 1 || d.files[2].Priority != 0 {
			d.t.Error("start before selection readback")
		}
		d.status = 4
		if d.mode == "lost start" {
			http.Error(w, "lost reply", 502)
			return
		}
	case "torrent-stop":
		d.stops++
		d.status = 0
	default:
		d.t.Errorf("unexpected command %q", req.Method)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"result": "success", "arguments": out})
}

func TestTransmissionRefusesUnsafeControls(t *testing.T) {
	f, index := packFixture(t)
	hash := index.addPack(t, f, "A", 11, 13)
	data := index.candidates[0].Payload
	tag := "rk-attempt-" + strings.Repeat("a", 32)
	h := ExternalHandle{InstanceID: "device", ID: hash}
	d := &transmissionMock{t: t, hash: hash, dir: f.savePath, files: index.fileMap[hash], visible: true}
	server := httptest.NewServer(d)
	defer server.Close()
	driver := transmissionDriver(t, server.URL)
	req := SubmitRequest{Handle: h, PayloadKind: "torrent", Payload: data, PayloadSHA256: fmt.Sprintf("%x", sha256.Sum256(data)),
		SavePath: f.savePath, Category: "series", Tags: []string{tag}}
	if err := driver.Submit(f.ctx, req); !errors.Is(err, bt.ErrCommandNotSent) {
		t.Fatalf("unstopped pack: %v", err)
	}
	for _, labels := range [][]string{
		{"rk-category:series"}, {tag}, {tag, "rk-category:series", "rk-category:other"},
		{tag, tag, "rk-category:series"}, {"rk-attempt-short", "rk-category:series"},
	} {
		d.mu.Lock()
		d.labels = labels
		d.mu.Unlock()
		for _, err := range []error{driver.Start(f.ctx, h), driver.Stop(f.ctx, h), driver.SetFilePriority(f.ctx, h, []int{0}, 0)} {
			if !errors.Is(err, bt.ErrCommandNotSent) || !errors.Is(err, ErrExternalConflict) {
				t.Fatalf("accepted unverified ownership: %v", err)
			}
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.adds+d.sets+d.starts+d.stops != 0 {
		t.Fatal("a rejected request reached the downloader")
	}
}

func TestTransmissionRunnerOwnershipAndRecovery(t *testing.T) {
	for _, mode := range []string{"new", "cancel", "crash before send", "lost add", "lost start", "foreign", "duplicate", "ignored selection", "manual pause", "manual selection", "changed tag", "changed path"} {
		t.Run(mode, func(t *testing.T) {
			f, index := packFixture(t)
			hash := index.addPack(t, f, "A", 11, 13)
			files := slices.Clone(index.fileMap[hash])
			slices.Reverse(files)
			d := &transmissionMock{t: t, mode: mode, hash: hash, dir: f.savePath, data: index.candidates[0].Payload, files: files,
				visible: mode == "foreign", labels: []string{"rk-category:rk-tv", "reelkeeper", "job-1", "rk-attempt-" + strings.Repeat("a", 32)}}
			server := httptest.NewServer(d)
			defer server.Close()
			f.cfg.Adapter = transmissionDriver(t, server.URL)
			f.cfg.Indexer = index
			ids := packJobs(t, f, 12)
			packStep(t, f, ids, 0)
			if mode == "crash before send" {
				interrupted := errors.New("interrupted")
				f.cfg.Hooks = &faultHooks{boundary: "submitted_before", err: interrupted}
				if _, _, err := f.runner(t).AdvanceJob(f.ctx, ids[0]); !errors.Is(err, interrupted) {
					t.Fatal(err)
				}
				f.cfg.Hooks = nil
				f.cfg.Adapter = transmissionDriver(t, server.URL)
			}
			job := packStep(t, f, ids, 0)
			if mode == "lost add" || mode == "crash before send" {
				if job.State != registry.JobWaiting || job.NextAttemptAt == nil || job.WaitReason == nil || *job.WaitReason != "add_unknown" {
					t.Fatalf("unknown attempt lost: %s %v", job.State, job.WaitReason)
				}
				d.mu.Lock()
				d.visible = mode == "lost add"
				d.mu.Unlock()
				now := time.Unix(*job.NextAttemptAt, 0)
				f.cfg.Now = func() time.Time { return now }
				f.cfg.Adapter = transmissionDriver(t, server.URL)
				packStep(t, f, ids, 0)
				job = packStep(t, f, ids, 0)
			}
			switch mode {
			case "foreign", "duplicate", "crash before send", "ignored selection":
				d.mu.Lock()
				defer d.mu.Unlock()
				if job.State == registry.JobDownloading || d.starts != 0 || d.stops != 0 || (d.sets != 0 && mode != "ignored selection") ||
					(mode == "foreign" || mode == "crash before send") && d.adds != 0 || mode == "duplicate" && d.adds != 1 {
					t.Fatalf("unsafe operation state=%s adds=%d writes=%d starts=%d stops=%d", job.State, d.adds, d.sets, d.starts, d.stops)
				}
				return
			}
			if job.State != registry.JobDownloading {
				t.Fatalf("not confirmed: %s reason=%v", job.State, job.WaitReason)
			}
			attempt, err := f.runner(t).latestAttempt(f.ctx, job.ID)
			if err != nil || attempt.SubmissionState != registry.SubmissionConfirmed || attempt.Tags == nil || !strings.HasPrefix(*attempt.Tags, "rk-attempt-") {
				t.Fatal("missing durable ownership evidence")
			}
			d.mu.Lock()
			owned := slices.Contains(d.labels, *attempt.Tags)
			switch mode {
			case "manual pause":
				d.status = 0
			case "manual selection":
				d.files[0].Priority = 1
			case "changed tag":
				d.labels = []string{"rk-category:rk-tv", "rk-attempt-" + strings.Repeat("b", 32)}
			case "changed path":
				d.dir = filepath.Join(d.dir, "moved")
			case "new":
				d.files[1].Completed = d.files[1].Size
			}
			d.mu.Unlock()
			if !owned {
				t.Fatal("download did not carry the stored random label")
			}
			f.cfg.Adapter = transmissionDriver(t, server.URL)
			switch mode {
			case "cancel":
				canceled, err := f.runner(t).Cancel(f.ctx, job.ID, job.Version)
				if err != nil || canceled.State != registry.JobCanceled {
					t.Fatalf("cancel: %s %v", canceled.State, err)
				}
				if _, err := f.runner(t).Recover(f.ctx); err != nil {
					t.Fatal(err)
				}
				d.mu.Lock()
				defer d.mu.Unlock()
				if d.adds != 1 || d.sets != 2 || d.starts != 1 || d.stops != 1 || d.status != 0 || d.files[1].Priority != 0 {
					t.Fatal("cancel must stop once and clear the last selected episode")
				}
				return
			case "new":
				for i := 0; i < 10 && job.State != registry.JobCompleted; i++ {
					job = packStep(t, f, ids, 0)
				}
				ledger, err := f.st.ListAttemptEpisodes(f.ctx, attempt.ID)
				if job.State != registry.JobCompleted || err != nil || len(ledger) != 1 || ledger[0].SourceFileIndex == nil || *ledger[0].SourceFileIndex != 1 {
					t.Fatalf("selected episode not ingested: %s %v", job.State, err)
				}
			case "manual pause", "manual selection", "changed tag":
				job = packStep(t, f, ids, 0)
				reason := map[string]string{"manual pause": "manual_pause", "manual selection": "selection_changed", "changed tag": "external_conflict"}[mode]
				if job.State != registry.JobWaiting || job.WaitReason == nil || *job.WaitReason != reason {
					t.Fatalf("expected %s, got %s %v", reason, job.State, job.WaitReason)
				}
				if _, err := f.runner(t).Cancel(f.ctx, job.ID, job.Version); !errors.Is(err, ErrSelectionPending) {
					t.Fatalf("cancellation: %v", err)
				}
				if _, err := f.runner(t).Recover(f.ctx); err != nil {
					t.Fatal(err)
				}
			case "changed path":
				got, step, err := f.runner(t).AdvanceJob(f.ctx, job.ID)
				if !errors.Is(err, ErrSelectionPending) || got.State != registry.JobFailed || step.Reason != "external_conflict" {
					t.Fatalf("moved torrent: %s %s %v", got.State, step.Reason, err)
				}
			}
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.adds != 1 || d.sets != 1 || d.starts != 1 || d.stops != 0 {
				t.Fatalf("unexpected mutations: adds=%d sets=%d starts=%d stops=%d", d.adds, d.sets, d.starts, d.stops)
			}
		})
	}
}

func TestTransmissionSubmissionAndPath(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	hash, data := singleTorrent(t, "ep.mkv", 3)
	handle := ExternalHandle{InstanceID: "device", ID: hash}
	tag := "rk-attempt-" + strings.Repeat("c", 32)
	req := SubmitRequest{Handle: handle, Payload: data, PayloadKind: "torrent", PayloadSHA256: fmt.Sprintf("%x", sha256.Sum256(data)), SavePath: root, Category: "series", Tags: []string{"reelkeeper", tag}}
	var adds int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Method string
			ID     int
			Params struct {
				Labels   []string
				Paused   bool
				Metainfo []byte
				Dir      string `json:"download_dir"`
			}
		}
		_ = json.NewDecoder(r.Body).Decode(&q)
		out := map[string]any{}
		switch q.Method {
		case "session-get":
			fmt.Fprint(w, `{"result":"success","arguments":{"rpc-version":18,"rpc-version-semver":"6.0.0"}}`)
			return
		case "torrent_add":
			adds++
			if q.Params.Dir != root || q.Params.Paused || !slices.Equal(q.Params.Metainfo, data) || !slices.Contains(q.Params.Labels, tag) || !slices.Contains(q.Params.Labels, "rk-category:series") {
				t.Error("wrong single torrent add")
			}
			key := "torrent_added"
			if adds > 1 {
				key = "torrent_duplicate"
			}
			out[key] = map[string]any{"hash_string": hash, "name": "ep.mkv", "id": 12}
		case "torrent_get":
			out["torrents"] = []any{map[string]any{"hash_string": hash, "download_dir": root, "labels": []string{"rk-category:series", tag}, "status": 6, "error": 0, "size_when_done": 3, "left_until_done": 0, "activity_date": 123, "file_count": 1,
				"files": []any{map[string]any{"name": "ep.mkv", "length": 3, "bytes_completed": 3}}, "wanted": []bool{true}}}
		default:
			t.Errorf("unexpected request %q", q.Method)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": q.ID, "result": out})
	}))
	defer server.Close()
	driver := transmissionDriver(t, server.URL)
	for _, change := range []func(*SubmitRequest){
		func(r *SubmitRequest) { r.Handle.InstanceID = "other" },
		func(r *SubmitRequest) { r.Handle.ID = strings.Repeat("d", 40) },
		func(r *SubmitRequest) { r.PayloadKind = "magnet" },
		func(r *SubmitRequest) { r.PayloadSHA256 = "wrong" },
		func(r *SubmitRequest) { r.Tags = []string{"reelkeeper", "job-1"} },
	} {
		bad := req
		change(&bad)
		if err := driver.Submit(ctx, bad); !errors.Is(err, bt.ErrCommandNotSent) {
			t.Fatalf("unsafe submit: %v", err)
		}
	}
	if err := driver.Submit(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := driver.Submit(ctx, req); !errors.Is(err, bt.ErrTransmissionDuplicate) || errors.Is(err, bt.ErrCommandNotSent) {
		t.Fatalf("duplicate: %v", err)
	}
	state, ok, err := driver.Inspect(ctx, handle)
	if err != nil || !ok || state.State != "uploading" || state.Downloaded != 3 || !state.Complete || state.Category != "series" || !slices.Contains(state.Tags, tag) {
		t.Fatalf("state=%+v err=%v", state, err)
	}
	if err := driver.ProbePath(ctx, root, "other"); !errors.Is(err, ErrPathUnverified) {
		t.Fatalf("category mismatch: %v", err)
	}
	if err := driver.ProbePath(ctx, root, "series"); !errors.Is(err, ErrPathMismatch) {
		t.Fatalf("missing file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "ep.mkv"), []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := driver.ProbePath(ctx, root, "series"); err != nil {
		t.Fatal(err)
	}
}
