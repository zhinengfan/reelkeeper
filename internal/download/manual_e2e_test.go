package download

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
)

// End-to-end checks through the real client and real Prowlarr/qB HTTP
// clients. The Runner, SQLite registry, publish and ingest code are the same
// ones automatic downloads use; only ffprobe is replaced by a deterministic
// verifier because this machine does not ship ffmpeg/ffprobe.

type e2eServers struct {
	prowlarr    *httptest.Server
	qb          *httptest.Server
	mu          sync.Mutex
	searches    int
	adds        int
	deletes     int
	tags        string
	preexisting bool
}

func newE2EServers(t *testing.T, f *fixture) *e2eServers {
	t.Helper()
	e := &e2eServers{preexisting: true}
	e2eInfohash := f.adapter.candidates[0].ExternalID
	e.prowlarr = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveIndexList(w, r) {
			return
		}
		if r.URL.Path == "/fixture.torrent" {
			_, _ = w.Write(f.payload)
			return
		}
		e.mu.Lock()
		e.searches++
		e.mu.Unlock()
		if r.Header.Get("X-Api-Key") != "e2e-prowlarr-key" {
			http.Error(w, "bad key", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]map[string]any{{
			"guid":        "magnet:?xt=urn:btih:" + e2eInfohash,
			"title":       "测试剧 S01E01 1080p WEB-DL",
			"size":        len(sourceBytesFor(f)),
			"seeders":     10,
			"indexer":     "e2e",
			"protocol":    "torrent",
			"magnetUrl":   "magnet:?xt=urn:btih:" + e2eInfohash,
			"downloadUrl": "http://" + r.Host + "/fixture.torrent",
			"categories":  []map[string]any{{"id": 5000, "name": "TV"}},
		}})
	}))
	t.Cleanup(e.prowlarr.Close)

	info := map[string]any{
		"hash": e2eInfohash, "name": "测试剧 S01E01 1080p WEB-DL", "size": len(sourceBytesFor(f)),
		"progress": 1, "state": "uploading", "save_path": f.savePath, "category": "rk-tv",
		"downloaded": len(sourceBytesFor(f)), "completion_on": f.now.Unix(),
	}
	files, _ := json.Marshal([]map[string]any{{
		"name": filepath.Base(f.sourcePath), "size": len(sourceBytesFor(f)),
		"progress": 1, "priority": 1, "is_seed": true,
	}})
	e.qb = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		switch r.URL.Path {
		case "/api/v2/torrents/add":
			e.adds++
			if !e.preexisting && r.ParseMultipartForm(1<<20) == nil {
				e.tags = r.FormValue("tags")
			}
		case "/api/v2/torrents/delete":
			e.deletes++
		}
		visible, tags := e.preexisting || e.adds > 0, e.tags
		e.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/auth/login":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/info":
			if visible {
				row := make(map[string]any, len(info)+1)
				for key, value := range info {
					row[key] = value
				}
				row["tags"] = tags
				_ = json.NewEncoder(w).Encode([]map[string]any{row})
			} else {
				_, _ = w.Write([]byte("[]"))
			}
		case "/api/v2/torrents/files":
			_, _ = w.Write(files)
		default:
			_, _ = w.Write([]byte("Ok."))
		}
	}))
	t.Cleanup(e.qb.Close)
	return e
}

func (e *e2eServers) expectNewTorrent() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.preexisting = false
}

func sourceBytesFor(f *fixture) []byte {
	raw, err := os.ReadFile(f.sourcePath)
	if err != nil {
		return []byte("not-real-video-but-exact-staged-bytes")
	}
	return raw
}

func (e *e2eServers) counts() (int, int, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.searches, e.adds, e.deletes
}

// attachE2EAdapter swaps the fixture's fake adapter for a real client backed
// by the httptest servers, leaving every other Runner dependency unchanged.
func attachE2EAdapter(t *testing.T, f *fixture, e *e2eServers, verifier Verifier) {
	t.Helper()
	prowlarr, err := bt.NewProwlarr(bt.ProwlarrConfig{URL: e.prowlarr.URL, APIKey: "e2e-prowlarr-key", Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	qb, err := bt.NewQB(bt.QBConfig{URL: e.qb.URL, Username: "u", Password: "p", Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	f.cfg.Indexer = ReleaseIndex{Client: prowlarr}
	adapter, err := NewQBDownloader("e2e-bt", qb)
	if err != nil {
		t.Fatal(err)
	}
	f.cfg.Adapter = adapter
	f.cfg.AdapterKind = adapter.Kind()
	f.cfg.AdapterInstanceID = adapter.InstanceID()
	f.cfg.Verifier = verifier
}

type e2eVerifier struct {
	mode string
}

func (v e2eVerifier) Verify(ctx context.Context, path string, _ VerifyPolicy) (Verification, error) {
	digest, bytes, err := libraryfile.HashLocalFile(ctx, path)
	if err != nil {
		return Verification{}, err
	}
	base := Verification{
		Complete: true, Width: 1920, Height: 1080, Duration: 45 * time.Minute,
		VideoStreams: 1, AudioStreams: 1, DecodedFrames: 1, Bytes: bytes, SHA256: digest,
	}
	switch v.mode {
	case "header_only":
		return Verification{}, errors.New("ffprobe: no video stream in header")
	case "truncated":
		base.Complete = false
	case "wrong_resolution":
		base.Width, base.Height = 640, 360
	case "short_duration":
		base.Duration = 30 * time.Second
	}
	return base, nil
}

func advanceManualUntil(t *testing.T, f *fixture, runner *Runner, jobID int64, max int) registry.DownloadJob {
	t.Helper()
	var job registry.DownloadJob
	for i := 0; i < max; i++ {
		out, _, err := runner.AdvanceJob(f.ctx, jobID)
		if err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		job = out
		if job.State == registry.JobCompleted || job.State == registry.JobFailed || job.State == registry.JobCanceled {
			return job
		}
	}
	t.Fatalf("job did not settle after %d steps: %+v", max, job)
	return job
}

func TestManualE2EThroughRealProwlarrAndQB(t *testing.T) {
	f := newFixture(t)
	e := newE2EServers(t, f)
	e.expectNewTorrent()
	attachE2EAdapter(t, f, e, e2eVerifier{})
	strm := f.addStrm(t)
	plan, err := f.runner(t).PlanEpisode(f.ctx, f.now, 101, 1, 1)
	if err != nil || !plan.Created {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	job := advanceManualUntil(t, f, f.runner(t), plan.Job.ID, 12)
	if job.State != registry.JobCompleted {
		t.Fatalf("job = %+v, want completed", job)
	}
	searches, adds, deletes := e.counts()
	t.Logf("httptest counts prowlarr searches=%d qb adds=%d qb deletes=%d", searches, adds, deletes)
	if searches < 1 || adds < 1 || deletes != 0 {
		t.Fatalf("prowlarr searches=%d qb adds=%d deletes=%d", searches, adds, deletes)
	}
	after, err := os.ReadFile(f.strmPath)
	if err != nil || string(after) != string(strm) {
		t.Fatalf("strm changed: %q err=%v", after, err)
	}
	if _, err := os.Stat(f.finalPath); err != nil {
		t.Fatalf("final artifact missing: %v", err)
	}
}

func TestManualE2EVerificationFailuresLeaveLibraryUnchanged(t *testing.T) {
	for _, mode := range []string{"truncated", "header_only", "wrong_resolution", "short_duration"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			e := newE2EServers(t, f)
			e.expectNewTorrent()
			f.policy.cfg.MaxAttempts = 1
			attachE2EAdapter(t, f, e, e2eVerifier{mode: mode})
			strm := f.addStrm(t)
			episodeBefore, err := f.st.GetEpisode(f.ctx, 101, 1, 1)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := f.runner(t).PlanEpisode(f.ctx, f.now, 101, 1, 1)
			if err != nil {
				t.Fatal(err)
			}
			job := advanceManualUntil(t, f, f.runner(t), plan.Job.ID, 12)
			if job.State != registry.JobFailed {
				t.Fatalf("job = %+v, want failed under %s", job, mode)
			}
			after, err := os.ReadFile(f.strmPath)
			if err != nil || string(after) != string(strm) {
				t.Fatalf("strm bytes changed under %s: %q err=%v", mode, after, err)
			}
			episodeAfter, err := f.st.GetEpisode(f.ctx, 101, 1, 1)
			beforeState, afterState := "", ""
			if episodeBefore.State != nil {
				beforeState = string(*episodeBefore.State)
			}
			if episodeAfter.State != nil {
				afterState = string(*episodeAfter.State)
			}
			if err != nil || afterState != beforeState {
				t.Fatalf("episode state changed under %s: before=%q after=%q err=%v",
					mode, beforeState, afterState, err)
			}
			if _, err := os.Stat(f.finalPath); !os.IsNotExist(err) {
				t.Fatalf("final artifact published under %s: %v", mode, err)
			}
			_, adds, deletes := e.counts()
			if adds < 1 || deletes != 0 {
				t.Fatalf("qb adds=%d deletes=%d", adds, deletes)
			}
		})
	}
}

func TestManualE2ECrashRecoveryAtPreparedAndPublished(t *testing.T) {
	for _, boundary := range []string{"prepared", "published"} {
		t.Run(boundary, func(t *testing.T) {
			f := newFixture(t)
			e := newE2EServers(t, f)
			e.expectNewTorrent()
			attachE2EAdapter(t, f, e, e2eVerifier{})
			f.cfg.Hooks = &faultHooks{boundary: boundary, err: fmt.Errorf("crash at %s", boundary)}
			plan, err := f.runner(t).PlanEpisode(f.ctx, f.now, 101, 1, 1)
			if err != nil {
				t.Fatal(err)
			}
			broken := f.runner(t)
			interrupted := false
			for i := 0; i < 12; i++ {
				job, _, stepErr := broken.AdvanceJob(f.ctx, plan.Job.ID)
				if stepErr != nil && strings.Contains(stepErr.Error(), "crash at "+boundary) {
					interrupted = true
					break
				}
				if job.State == registry.JobCompleted || job.State == registry.JobFailed {
					break
				}
			}
			if !interrupted {
				t.Fatal("the hook never fired; recovery path was not exercised")
			}
			// Simulate a restart: a fresh Runner with no fault hook converges
			// using the persisted prepared/published evidence only.
			f.cfg.Hooks = nil
			restarted := f.runner(t)
			report, err := restarted.Recover(f.ctx)
			if err != nil || len(report.Errors) != 0 {
				t.Fatalf("Recover=%+v err=%v", report, err)
			}
			job := advanceManualUntil(t, f, restarted, plan.Job.ID, 12)
			if job.State != registry.JobCompleted {
				t.Fatalf("job after recovery = %+v, want completed", job)
			}
			if _, err := os.Stat(f.finalPath); err != nil {
				t.Fatalf("artifact missing after recovery: %v", err)
			}
		})
	}
}
