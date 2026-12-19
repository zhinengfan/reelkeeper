package pan

// QAS API client tests against an HTTP fixture that speaks the documented
// contract (skills/quark-auto-save/scripts/qas_client.py).

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const testQASToken = "rk-test-token-0123456789"

// qasFixture is a minimal QAS server. It records what the client asked for and
// answers with the documented shapes.
//
// It deliberately implements only the two endpoints this client may use. Any
// request that would mutate the operator's tasklist (`/data`, `/api/add_task`,
// `/update`) or delete remote content (`/delete_file`) is recorded and fails the
// test: a landing never rewrites QAS configuration or removes cloud files.
type qasFixture struct {
	t *testing.T

	mu sync.Mutex
	// savePaths maps a save path to its listing.
	savePaths map[string][]QASFile
	// requests records "<METHOD> <path>" for every request.
	requests []string
	// tasklistMutations records forbidden tasklist mutations.
	tasklistMutations []string
	// runBodies records the /run_script_now payloads.
	runBodies []string
	// runLines is the SSE payload /run_script_now answers with.
	runLines []string
	// failStatus forces an HTTP status ("" = none).
	failStatus int
}

func newQASFixture(t *testing.T) (*qasFixture, *httptest.Server) {
	t.Helper()
	fixture := &qasFixture{
		t:         t,
		savePaths: map[string][]QASFile{},
		runLines:  []string{"✅ 任务开始", "转存完成 2 个文件", "[DONE]"},
	}
	server := httptest.NewServer(http.HandlerFunc(fixture.handle))
	t.Cleanup(server.Close)
	return fixture, server
}

func (f *qasFixture) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if got := r.URL.Query().Get("token"); got != testQASToken {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"success":false,"message":"bad token"}`))
		return
	}
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	for _, forbidden := range []string{"/data", "/api/add_task", "/update", "/delete_file"} {
		if r.URL.Path == forbidden {
			f.tasklistMutations = append(f.tasklistMutations, r.Method+" "+forbidden)
			w.WriteHeader(http.StatusTeapot)
			_, _ = w.Write([]byte(`{"success":false,"message":"forbidden tasklist mutation"}`))
			return
		}
	}
	if f.failStatus != 0 && r.URL.Path != qasPathRunNow {
		w.WriteHeader(f.failStatus)
		_, _ = w.Write([]byte(`{"success":false,"message":"forced failure"}`))
		return
	}

	switch {
	case r.Method == http.MethodPost && r.URL.Path == qasPathRunNow:
		body, _ := io.ReadAll(r.Body)
		f.runBodies = append(f.runBodies, string(body))
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for _, line := range f.runLines {
			_, _ = io.WriteString(w, "data: "+line+"\n")
		}
	case r.Method == http.MethodGet && r.URL.Path == qasPathSavePathDetail:
		savePath := r.URL.Query().Get("path")
		writeJSON(w, map[string]any{"success": true, "data": map[string]any{
			"paths": []map[string]any{{"name": savePath}},
			"list":  f.savePaths[savePath],
		}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func writeJSON(w http.ResponseWriter, payload any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

func newTestQAS(t *testing.T, fixture *qasFixture, server *httptest.Server) *QASClient {
	t.Helper()
	client, err := NewQAS(QASConfig{
		BaseURL:    server.URL,
		Token:      testQASToken,
		HTTPClient: &http.Client{Timeout: 5 * time.Second},
		Timeout:    5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewQAS: %v", err)
	}
	return client
}

// TestNewQASRejectsHalfConfiguration: a channel with a base URL but no token is
// not a channel. Assembling it silently would surface at the first transfer.
func TestNewQASRejectsHalfConfiguration(t *testing.T) {
	if _, err := NewQAS(QASConfig{BaseURL: "http://legacy-host-13.example:5005"}); err == nil {
		t.Fatal("NewQAS accepted an empty token")
	}
	if _, err := NewQAS(QASConfig{Token: "x"}); err == nil {
		t.Fatal("NewQAS accepted an empty base URL")
	}
	if _, err := NewQAS(QASConfig{BaseURL: "legacy-host-13.example:5005", Token: "x"}); err == nil {
		t.Fatal("NewQAS accepted a base URL without a scheme")
	}
	if _, err := NewQAS(QASConfig{BaseURL: "http://legacy-host-13.example:5005", Token: "x"}); err != nil {
		t.Fatalf("NewQAS rejected a valid configuration: %v", err)
	}
}

func TestQASDirectRunUsesTheDocumentedContract(t *testing.T) {
	ctx := context.Background()
	fixture, server := newQASFixture(t)
	client := newTestQAS(t, fixture, server)

	task := QASTask{
		TaskName: "rk-0123456789abcdef",
		ShareURL: "https://drive.example/s/abc123",
		SavePath: "/rk/rk-0123456789abcdef",
		Pattern:  ".*",
	}
	// The run endpoint answers with the SSE-ish stream; both data lines and the
	// [DONE] marker are documented.
	stream, err := client.RunTask(ctx, task)
	if err != nil {
		t.Fatalf("RunTask: %v", err)
	}
	if !stream.Done {
		t.Fatalf("run stream Done = false, want the [DONE] marker: %+v", stream)
	}
	if len(stream.Lines) != 2 || !strings.Contains(stream.Lines[1], "转存完成") {
		t.Fatalf("run stream lines = %v, want the two log lines", stream.Lines)
	}
	fixture.mu.Lock()
	body := ""
	if len(fixture.runBodies) == 1 {
		body = fixture.runBodies[0]
	}
	fixture.mu.Unlock()
	// The task is sent inline as {"tasklist": [task]} — the documented body.
	if !strings.Contains(body, `"tasklist"`) || !strings.Contains(body, `"taskname":"`+task.TaskName+`"`) {
		t.Fatalf("run body = %s, want the inline tasklist", body)
	}

	fixture.mu.Lock()
	fixture.savePaths[task.SavePath] = []QASFile{{Name: "S01E01.mp4", Size: 1024}}
	fixture.mu.Unlock()
	detail, err := client.SavePathDetail(ctx, task.SavePath)
	if err != nil {
		t.Fatalf("SavePathDetail: %v", err)
	}
	if detail.Count() != 1 || detail.Files[0].Name != "S01E01.mp4" {
		t.Fatalf("save path detail = %+v, want the one file", detail)
	}

	fixture.mu.Lock()
	requests := append([]string(nil), fixture.requests...)
	mutations := append([]string(nil), fixture.tasklistMutations...)
	fixture.mu.Unlock()
	if len(mutations) != 0 {
		t.Fatalf("the client touched the QAS tasklist: %v (requests=%v)", mutations, requests)
	}
	for _, want := range []string{
		"POST " + qasPathRunNow,
		"GET " + qasPathSavePathDetail,
	} {
		found := false
		for _, got := range requests {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("QAS fixture never saw %s; requests=%v", want, requests)
		}
	}
}

// TestQASErrorsAreClassifiedAndTokenFree: the token lives in the query, so it
// appears in transport error text; every error must be sanitized, and the 401
// case must be recognizable as a configuration answer.
func TestQASErrorsAreClassifiedAndTokenFree(t *testing.T) {
	ctx := context.Background()
	fixture, server := newQASFixture(t)
	client := newTestQAS(t, fixture, server)

	// A successful read proves the happy path here (errors are classified below).
	if _, err := client.SavePathDetail(ctx, "/rk/x"); err != nil {
		t.Fatalf("SavePathDetail: %v", err)
	}
	bad, err := NewQAS(QASConfig{BaseURL: server.URL, Token: "wrong-token", HTTPClient: server.Client()})
	if err != nil {
		t.Fatalf("NewQAS: %v", err)
	}
	_, err = bad.SavePathDetail(ctx, "/rk/x")
	if !errors.Is(err, ErrQASUnauthorized) {
		t.Fatalf("SavePathDetail with a wrong token = %v, want ErrQASUnauthorized", err)
	}
	if strings.Contains(err.Error(), "wrong-token") {
		t.Fatalf("error leaks the token: %v", err)
	}

	// A transport failure: the URL (with the token) must not leak either.
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	deadClient, err := NewQAS(QASConfig{BaseURL: deadURL, Token: testQASToken, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("NewQAS: %v", err)
	}
	if _, err := deadClient.SavePathDetail(ctx, "/rk/x"); err == nil {
		t.Fatal("SavePathDetail against a closed server = nil error")
	} else if strings.Contains(err.Error(), testQASToken) {
		t.Fatalf("transport error leaks the token: %v", err)
	}

	// Cancellation is the caller's, not a QAS failure.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.SavePathDetail(cancelled, "/rk/x"); !errors.Is(err, context.Canceled) {
		t.Fatalf("SavePathDetail with a cancelled context = %v, want context.Canceled", err)
	}
}

// TestQASRunTaskValidatesRequiredFields: the official schema requires taskname,
// shareurl and savepath. A half task must never reach QAS.
func TestQASRunTaskValidatesRequiredFields(t *testing.T) {
	ctx := context.Background()
	fixture, server := newQASFixture(t)
	client := newTestQAS(t, fixture, server)
	if _, err := client.RunTask(ctx, QASTask{ShareURL: "https://drive.example/s/x", SavePath: "/rk/x"}); err == nil {
		t.Fatal("RunTask accepted an empty task name")
	}
	if _, err := client.RunTask(ctx, QASTask{TaskName: "rk-x", SavePath: "/rk/x"}); err == nil {
		t.Fatal("RunTask accepted an empty share url")
	}
	if _, err := client.RunTask(ctx, QASTask{TaskName: "rk-x", ShareURL: "ftp://example/x", SavePath: "/rk/x"}); err == nil {
		t.Fatal("RunTask accepted a non-http share url")
	}
	if _, err := client.RunTask(ctx, QASTask{TaskName: "rk-x", ShareURL: "https://drive.example/s/x"}); err == nil {
		t.Fatal("RunTask accepted an empty save path")
	}
	fixture.mu.Lock()
	requests := len(fixture.requests)
	fixture.mu.Unlock()
	if requests != 0 {
		t.Fatalf("a rejected task still sent %d request(s)", requests)
	}
}

func TestQASRunCanOutlastListingTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "data: [DONE]\n")
	}))
	defer server.Close()
	client, err := NewQAS(QASConfig{BaseURL: server.URL, Token: testQASToken, Timeout: time.Nanosecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	task := QASTask{TaskName: "rk-test", ShareURL: testShareURL, SavePath: "/rk/test"}
	stream, err := client.RunTask(ctx, task)
	if err != nil || !stream.Done {
		t.Errorf("run done = %t, err = %v", stream.Done, err)
	}
	if _, err := client.SavePathDetail(ctx, task.SavePath); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("listing error = %v, want deadline exceeded", err)
	}
}

func TestQASDistinguishesMissingListingFromEmpty(t *testing.T) {
	for _, tc := range []struct {
		body      string
		wantError bool
	}{
		{`{}`, true},
		{`{"success":true}`, true},
		{`{"success":true,"data":{"paths":[]}}`, true},
		{`{"success":true,"data":{"list":null}}`, false},
		{`{"success":true,"data":{"list":[]}}`, false},
	} {
		t.Run(tc.body, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			client, err := NewQAS(QASConfig{BaseURL: server.URL, Token: testQASToken})
			if err != nil {
				t.Fatal(err)
			}
			detail, err := client.SavePathDetail(context.Background(), "/rk/test")
			if tc.wantError {
				if !errors.Is(err, ErrQASBadResponse) {
					t.Errorf("SavePathDetail error = %v, want ErrQASBadResponse", err)
				}
			} else if err != nil || detail.Count() != 0 {
				t.Errorf("empty directory: count = %d, error = %v", detail.Count(), err)
			}
		})
	}
}

// TestParseQASRunStream keeps the stream parser honest: data prefixes are
// stripped, [DONE] ends the stream, and a plain body is not reported as a
// complete run.
func TestParseQASRunStream(t *testing.T) {
	lines, done := parseQASRunStream([]byte("data: a\n\ndata: b\ndata: [DONE]\n"))
	if !done || len(lines) != 2 || lines[0] != "a" || lines[1] != "b" {
		t.Fatalf("parse = %v done=%v", lines, done)
	}
	lines, done = parseQASRunStream([]byte("<html>gateway error</html>"))
	if done || len(lines) == 0 {
		t.Fatalf("a non-stream body must keep its evidence and not claim done: %v done=%v", lines, done)
	}
}
