package main

// Assembly-level acceptance: a configured `transfer.qas` block
// really wires the share → mount handoff in front of the copy, the landing still
// needs the routing permission, and the staging is only cleaned after the
// artifact row exists. The QAS side is an HTTP fixture speaking the documented
// contract; the mount and the library are temporary directories.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/pan"
)

const handoffShareURL = "https://drive.example/s/rkhandoff"

// streamOnlyPermitRules is the shipped default at the rules level: no download
// block, so an automated round may only stream.
const streamOnlyPermitRules = `match:
  auto_accept_score: 0.85
routing: []
lifecycle:
  prune:
    enabled: false
`

// qasStub is an HTTP fixture of the documented QAS API. Only the three endpoints
// a landing uses are implemented; any tasklist mutation is recorded and fails the
// test (a landing must never rewrite the operator's QAS configuration).
type qasStub struct {
	mu        sync.Mutex
	token     string
	files     map[string][]map[string]any
	requests  []string
	deleted   []string
	forbidden []string
	// onRun simulates QAS + 飞牛 making the inline run's files visible.
	onRun func(taskName string)
}

func newQASStub(t *testing.T) (*qasStub, *httptest.Server) {
	t.Helper()
	stub := &qasStub{
		token: "rk-qas-token",
		files: map[string][]map[string]any{},
	}
	server := httptest.NewServer(http.HandlerFunc(stub.handle))
	t.Cleanup(server.Close)
	return stub, server
}

func (s *qasStub) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.URL.Query().Get("token") != s.token {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"success":false,"message":"bad token"}`))
		return
	}
	s.requests = append(s.requests, r.Method+" "+r.URL.Path)
	for _, forbidden := range []string{"/data", "/api/add_task", "/update", "/delete_file"} {
		if r.URL.Path == forbidden {
			s.forbidden = append(s.forbidden, r.Method+" "+forbidden)
			w.WriteHeader(http.StatusTeapot)
			_, _ = w.Write([]byte(`{"success":false,"message":"forbidden tasklist mutation"}`))
			return
		}
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/run_script_now":
		// The documented run streams progress; for the fixture, a successful run
		// also means the files exist at the task's save path.
		var body struct {
			TaskList []struct {
				TaskName string `json:"taskname"`
				SavePath string `json:"savepath"`
			} `json:"tasklist"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, task := range body.TaskList {
			s.files[task.SavePath] = []map[string]any{
				{"file_name": "示例剧 S01E01.mp4", "size": 8},
			}
			if onRun := s.onRun; onRun != nil {
				onRun(task.TaskName)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: 转存完成\ndata: [DONE]\n")
	case r.Method == http.MethodGet && r.URL.Path == "/get_savepath_detail":
		savePath := r.URL.Query().Get("path")
		writeQASJSON(w, map[string]any{"success": true, "data": map[string]any{
			"paths": []map[string]any{{"name": savePath}},
			"list":  s.files[savePath],
		}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func writeQASJSON(w http.ResponseWriter, payload any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

// setFiles seeds what the cloud save path holds (the transfer already happened,
// e.g. on a retry).
func (s *qasStub) setFiles(savePath string, files ...map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[savePath] = files
}

func (s *qasStub) snapshot() (requests, deleted, forbidden []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...), append([]string(nil), s.deleted...), append([]string(nil), s.forbidden...)
}

// handoffSourcesYAML builds a sources.yaml with the transfer block pointing at
// the fixture.
func handoffSourcesYAML(qasBase, mountRoot, mediaRoot, tokenEnv string) string {
	return fmt.Sprintf(`cms: []
pan:
  - key: quark
    provider: quark
    base: https://pan.example.test
    mount_root: %s
fntv:
  media_root: %s
transfer:
  qas:
    base: %s
    token_env: %s
    save_root: /rk
    mount_subdir: rk
`, mountRoot, mediaRoot, qasBase, tokenEnv)
}

// TestAutoStackWiresTheTransferHandoffAndAuditsAfterRegistration is the
// end-to-end assembly check: permission → direct run → mount becomes readable →
// copy → artifact row → staging audit. The audit only reports; it never deletes
// the cloud copy or touches the QAS tasklist.
func TestAutoStackWiresTheTransferHandoffAndAuditsAfterRegistration(t *testing.T) {
	ctx := context.Background()
	stub, server := newQASStub(t)
	t.Setenv("RK_QAS_TOKEN", stub.token)

	mountRoot := filepath.Join(t.TempDir(), "mount")
	mediaRoot := filepath.Join(t.TempDir(), "media")
	dir := writeDownloaderConfigDir(t, downloadPermitRules,
		handoffSourcesYAML(server.URL, mountRoot, mediaRoot, "RK_QAS_TOKEN"))
	seedSourcedPanTitle(t, dir, 93001, "示例剧", handoffShareURL)

	taskName := pan.TaskNameFor("rk", pan.TransferIdentity{ShareURL: handoffShareURL, TMDBID: 93001})
	// QAS + 飞牛 make the run's files visible under the mount after the run.
	stub.mu.Lock()
	stub.onRun = func(got string) {
		showDir := filepath.Join(mountRoot, "rk", got)
		if err := os.MkdirAll(showDir, 0o755); err != nil {
			t.Errorf("mkdir mount show dir: %v", err)
			return
		}
		if err := os.WriteFile(filepath.Join(showDir, "示例剧 S01E01.mp4"), []byte("fake mp4"), 0o644); err != nil {
			t.Errorf("write mount video: %v", err)
		}
	}
	stub.mu.Unlock()

	stack, _, infos := newDownloaderTestStack(t, dir, mediaRoot)
	if stack.panHandoff == nil {
		t.Fatalf("panHandoff = nil with transfer.qas configured; infos=%v", *infos)
	}

	step, err := stack.engine.Advance(ctx, 93001)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if step.To != registry.StateMaterialized {
		t.Fatalf("step = %+v, want Sourced→Materialized", step)
	}

	// The transfer facts, the copy facts and the retained staging are separate.
	if !strings.Contains(step.Detail, "transfer staging="+taskName) {
		t.Fatalf("detail does not name the staging: %s", step.Detail)
	}
	if !strings.Contains(step.Detail, "save=/rk/"+taskName) {
		t.Fatalf("detail does not name the cloud save path: %s", step.Detail)
	}
	if !strings.Contains(step.Detail, "staging retained: local registration complete") {
		t.Fatalf("detail does not report the retained staging: %s", step.Detail)
	}
	if strings.Contains(step.Detail, "staging cleaned") {
		t.Fatalf("detail claims a cleanup this build must never perform: %s", step.Detail)
	}

	// The library copy exists and is registered as mp4.
	landed := filepath.Join(mediaRoot, "tv", "示例剧 (2024)", "示例剧 S01E01.mp4")
	if info, statErr := os.Stat(landed); statErr != nil || info.Size() == 0 {
		t.Fatalf("library file %q missing: %v", landed, statErr)
	}
	artifacts, listErr := stack.aux.ListArtifactsByTitle(ctx, 93001)
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(artifacts) != 1 || artifacts[0].Kind == nil || *artifacts[0].Kind != "mp4" {
		t.Fatalf("artifacts = %+v, want one mp4 row", artifacts)
	}

	// QAS saw the inline run and nothing else: no tasklist mutation, no delete.
	requests, _, forbidden := stub.snapshot()
	if len(forbidden) != 0 {
		t.Fatalf("the round touched forbidden QAS endpoints: %v (requests=%v)", forbidden, requests)
	}
	foundRun := false
	for _, got := range requests {
		if got == "POST /run_script_now" {
			foundRun = true
		}
	}
	if !foundRun {
		t.Fatalf("QAS fixture never saw the inline run; requests=%v", requests)
	}
	// The cloud copy is still there: this build retains staging.
	if _, statErr := os.Stat(filepath.Join(mountRoot, "rk", taskName)); statErr != nil {
		t.Fatalf("the mount staging was removed: %v", statErr)
	}
}

// TestAutoStackWithoutPermissionNeverCallsQAS is the wiring premise at the
// assembly level: a default (stream-only) deployment with a configured transfer
// channel makes no QAS request at all.
func TestAutoStackWithoutPermissionNeverCallsQAS(t *testing.T) {
	ctx := context.Background()
	stub, server := newQASStub(t)
	t.Setenv("RK_QAS_TOKEN", stub.token)

	mountRoot := filepath.Join(t.TempDir(), "mount")
	mediaRoot := filepath.Join(t.TempDir(), "media")
	dir := writeDownloaderConfigDir(t, streamOnlyPermitRules,
		handoffSourcesYAML(server.URL, mountRoot, mediaRoot, "RK_QAS_TOKEN"))
	seedSourcedPanTitle(t, dir, 93002, "示例剧", handoffShareURL)

	stack, _, _ := newDownloaderTestStack(t, dir, mediaRoot)
	if stack.panHandoff == nil {
		t.Fatal("panHandoff = nil; the channel should be assembled even when the rules do not permit a landing")
	}

	step, err := stack.engine.Advance(ctx, 93002)
	if err == nil || !strings.Contains(err.Error(), "not permitted") {
		t.Fatalf("Advance error = %v, want the permission refusal", err)
	}
	if step.Reason != "permission" {
		t.Fatalf("step.Reason = %q, want permission", step.Reason)
	}
	requests, deleted, forbidden := stub.snapshot()
	if len(requests) != 0 || len(deleted) != 0 || len(forbidden) != 0 {
		t.Fatalf("QAS was touched without a landing permission: requests=%v deleted=%v forbidden=%v",
			requests, deleted, forbidden)
	}

	// Sanity: the source row still carries the share identity, unmangled.
	rows, err := stack.aux.ListSourcesByTitle(ctx, 93002)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Locator == nil || *rows[0].Locator != handoffShareURL {
		t.Fatalf("source rows = %+v, want the share identity preserved in the locator", rows)
	}
}

// TestTransferQASHalfConfigurationIsRejected keeps a half transfer block from
// assembling: without a save root the handoff could not map a task onto the mount.
func TestTransferQASHalfConfigurationIsRejected(t *testing.T) {
	mountRoot := filepath.Join(t.TempDir(), "mount")
	mediaRoot := t.TempDir()
	cases := []struct{ name, yaml string }{
		{"no save root", `cms: []
pan: []
fntv:
  media_root: ` + mediaRoot + `
transfer:
  qas:
    base: http://qas.example.test:5005
`},
		{"no base", `cms: []
pan: []
fntv:
  media_root: ` + mediaRoot + `
transfer:
  qas:
    save_root: /rk
`},
		{"relative mount subdir", fmt.Sprintf(`cms: []
pan:
  - key: quark
    mount_root: %s
fntv:
  media_root: %s
transfer:
  qas:
    base: http://qas.example.test:5005
    save_root: /rk
    mount_subdir: /rk
`, mountRoot, mediaRoot)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeDownloaderConfigDir(t, downloadPermitRules, tc.yaml)
			var warnings []string
			stack, err := newAutoStack(&globalOptions{config: dir}, autoBuildOptions{
				sourcesPath: filepath.Join(dir, "sources.yaml"),
				mediaRoot:   mediaRoot,
				warnf:       func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) },
			})
			if err != nil {
				t.Fatalf("newAutoStack: %v", err)
			}
			defer stack.Close()
			// A half transfer block is a load-time validation error. sources.yaml is
			// optional at wiring time, so it surfaces as a warning — but the channel
			// must not be assembled.
			joined := strings.Join(warnings, "\n")
			if !strings.Contains(joined, "transfer.qas") {
				t.Fatalf("no warning names the invalid transfer block; warnings=%v", warnings)
			}
			if stack.panHandoff != nil {
				t.Fatalf("a half-configured transfer block was assembled")
			}
		})
	}
}
