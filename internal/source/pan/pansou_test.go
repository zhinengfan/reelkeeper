package pan

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newSearchServer starts a PanSou stub and returns it with the decoded request
// body of the next call (via a pointer the handler fills).
func newSearchServer(t *testing.T, status int, body string) (*httptest.Server, *searchRequest) {
	t.Helper()
	var got searchRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.URL.Path != "/api/search" {
			t.Errorf("path = %s, want /api/search", r.URL.Path)
		}
		if contentType := r.Header.Get("Content-Type"); !strings.Contains(contentType, "application/json") {
			t.Errorf("Content-Type = %q, want application/json", contentType)
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Errorf("decode request body %q: %v", raw, err)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server, &got
}

func TestSearchParsesResultsAndKeepsSource(t *testing.T) {
	body := `{"code":0,"message":"success","data":{"total":2,"merged_by_type":{"quark":[
		{"url":"https://drive.example/s/sample-one","password":"","note":"黑暗荣耀",
		 "datetime":"0001-01-01T00:00:00Z","source":"plugin:sample","images":["x"]},
		{"url":"https://drive.example/s/sample-two","password":"abcd","note":"黑暗荣耀 4K",
		 "datetime":"2024-01-01T12:00:00Z","source":"tg:sample"}
	]}}}`
	server, got := newSearchServer(t, http.StatusOK, body)
	client := New(Config{Base: server.URL, Timeout: 2 * time.Second})

	results, err := client.Search(context.Background(), "黑暗荣耀", 0)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("results = %d, want 2: %+v", len(results), results)
	}
	if results[0].URL != "https://drive.example/s/sample-one" || results[0].Note != "黑暗荣耀" {
		t.Errorf("results[0] = %+v", results[0])
	}
	// Acceptance #4: the source field must survive parsing.
	if results[0].Source != "plugin:sample" {
		t.Errorf("results[0].Source = %q, want plugin:sample", results[0].Source)
	}
	if results[1].Source != "tg:sample" || results[1].Password != "abcd" {
		t.Errorf("results[1] = %+v", results[1])
	}
	if results[1].DateTime != "2024-01-01T12:00:00Z" {
		t.Errorf("results[1].DateTime = %q", results[1].DateTime)
	}

	if got.KW != "黑暗荣耀" {
		t.Errorf("request kw = %q, want 黑暗荣耀", got.KW)
	}
	if got.Res != "merge" {
		t.Errorf("request res = %q, want merge", got.Res)
	}
	if len(got.CloudTypes) != 1 || got.CloudTypes[0] != "quark" {
		t.Errorf("request cloud_types = %v, want [quark]", got.CloudTypes)
	}
}

func TestSearchEmptyResult(t *testing.T) {
	for name, body := range map[string]string{
		"empty merged_by_type": `{"code":0,"data":{"total":0,"merged_by_type":{}}}`,
		"missing data":         `{"code":0,"message":"success"}`,
		"other cloud type":     `{"code":0,"data":{"total":3,"merged_by_type":{"aliyun":[{"url":"x"}]}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			server, _ := newSearchServer(t, http.StatusOK, body)
			client := New(Config{Base: server.URL, Timeout: 2 * time.Second})
			results, err := client.Search(context.Background(), "nothing", 0)
			if err != nil {
				t.Fatalf("Search: %v", err)
			}
			if results == nil {
				t.Fatal("results = nil, want an empty non-nil slice")
			}
			if len(results) != 0 {
				t.Fatalf("results = %+v, want empty", results)
			}
		})
	}
}

func TestSearchCodeNonZero(t *testing.T) {
	body := `{"code":7,"message":"upstream plugin failed","data":null}`
	server, _ := newSearchServer(t, http.StatusOK, body)
	client := New(Config{Base: server.URL, Timeout: 2 * time.Second})

	_, err := client.Search(context.Background(), "x", 0)
	if err == nil {
		t.Fatal("Search returned nil for code != 0")
	}
	for _, want := range []string{"code 7", "upstream plugin failed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to contain %q", err, want)
		}
	}
}

func TestSearchBadJSON(t *testing.T) {
	server, _ := newSearchServer(t, http.StatusOK, `{"code":0, not json`)
	client := New(Config{Base: server.URL, Timeout: 2 * time.Second})

	_, err := client.Search(context.Background(), "x", 0)
	if err == nil || !strings.Contains(err.Error(), "decode JSON") {
		t.Fatalf("error = %v, want a decode JSON error", err)
	}
}

func TestSearchNon200(t *testing.T) {
	server, _ := newSearchServer(t, http.StatusBadGateway, `bad gateway`)
	client := New(Config{Base: server.URL, Timeout: 2 * time.Second})

	_, err := client.Search(context.Background(), "x", 0)
	if err == nil {
		t.Fatal("Search returned nil for HTTP 502")
	}
	if !strings.Contains(err.Error(), "HTTP 502") || !strings.Contains(err.Error(), "bad gateway") {
		t.Errorf("error = %q, want status and body snippet", err)
	}
}

func TestSearchTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// Return as soon as the client gives up; the timer guarantees the
		// server handler cannot outlive the test if the context is not
		// cancelled by a client-side timeout.
		select {
		case <-r.Context().Done():
		case <-time.After(300 * time.Millisecond):
		}
	}))
	t.Cleanup(server.Close)

	client := New(Config{Base: server.URL, Timeout: 50 * time.Millisecond})
	start := time.Now()
	_, err := client.Search(context.Background(), "x", 0)
	if err == nil {
		t.Fatal("Search returned nil after the client timeout")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Search took %s, want it to honour the 50ms timeout", elapsed)
	}
}

func TestSearchLimit(t *testing.T) {
	body := `{"code":0,"data":{"total":5,"merged_by_type":{"quark":[
		{"url":"https://drive.example/s/1"},
		{"url":"https://drive.example/s/2"},
		{"url":"https://drive.example/s/3"},
		{"url":"https://drive.example/s/4"},
		{"url":"https://drive.example/s/5"}
	]}}}`
	server, _ := newSearchServer(t, http.StatusOK, body)
	client := New(Config{Base: server.URL, Timeout: 2 * time.Second})

	results, err := client.Search(context.Background(), "x", 2)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) != 2 || results[1].URL != "https://drive.example/s/2" {
		t.Fatalf("results = %+v, want the first two", results)
	}
}

func TestSearchTypesOrderAndDefault(t *testing.T) {
	body := `{"code":0,"data":{"total":3,"merged_by_type":{
		"quark":[{"url":"https://drive.example/s/q"}],
		"aliyun":[{"url":"https://second-drive.example/s/a"}]
	}}}`
	server, got := newSearchServer(t, http.StatusOK, body)

	// Empty Types means the documented quark default.
	defaultClient := New(Config{Base: server.URL, Timeout: 2 * time.Second})
	if types := defaultClient.Types(); len(types) != 1 || types[0] != "quark" {
		t.Fatalf("default Types = %v, want [quark]", types)
	}
	results, err := defaultClient.Search(context.Background(), "x", 0)
	if err != nil || len(results) != 1 || results[0].URL != "https://drive.example/s/q" {
		t.Fatalf("default search = %+v, %v", results, err)
	}
	if len(got.CloudTypes) != 1 || got.CloudTypes[0] != "quark" {
		t.Fatalf("default request cloud_types = %v", got.CloudTypes)
	}

	multiClient := New(Config{Base: server.URL, Timeout: 2 * time.Second, Types: []string{"aliyun", "quark", "aliyun"}})
	if types := multiClient.Types(); len(types) != 2 || types[0] != "aliyun" || types[1] != "quark" {
		t.Fatalf("multi Types = %v, want [aliyun quark]", types)
	}
	results, err = multiClient.Search(context.Background(), "x", 0)
	if err != nil {
		t.Fatalf("multi Search: %v", err)
	}
	if len(results) != 2 || results[0].URL != "https://second-drive.example/s/a" || results[1].URL != "https://drive.example/s/q" {
		t.Fatalf("multi results = %+v, want aliyun then quark", results)
	}
}

func TestSearchRejectsEmptyKeywordAndBadBase(t *testing.T) {
	client := New(Config{Base: "https://so.example.com", Timeout: time.Second})
	if _, err := client.Search(context.Background(), "  ", 0); err == nil || !strings.Contains(err.Error(), "empty keyword") {
		t.Fatalf("empty keyword error = %v", err)
	}

	bad := New(Config{Base: "not-a-url", Timeout: time.Second})
	if _, err := bad.Search(context.Background(), "x", 0); err == nil || !strings.Contains(err.Error(), "base URL") {
		t.Fatalf("bad base error = %v", err)
	}

	withQuery := New(Config{Base: "https://so.example.com/?token=x", Timeout: time.Second})
	if _, err := withQuery.Search(context.Background(), "x", 0); err == nil || !strings.Contains(err.Error(), "query or fragment") {
		t.Fatalf("query base error = %v", err)
	}
}

func TestNewAppliesDefaults(t *testing.T) {
	client := New(Config{})
	if _, err := client.Search(context.Background(), "show", 1); err == nil || !strings.Contains(err.Error(), "pan[].base") {
		t.Fatalf("search without configured base: %v", err)
	}
	if types := client.Types(); len(types) != 1 || types[0] != "quark" {
		t.Errorf("Types() = %v, want [quark]", types)
	}
}
