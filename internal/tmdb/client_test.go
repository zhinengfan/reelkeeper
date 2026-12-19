package tmdb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// searchStub answers every request with the handler and counts calls.
type searchStub struct {
	server *httptest.Server
	calls  int32
}

func newSearchStub(t *testing.T, handler http.HandlerFunc) *searchStub {
	t.Helper()
	stub := &searchStub{}
	stub.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&stub.calls, 1)
		handler(w, r)
	}))
	t.Cleanup(stub.server.Close)
	return stub
}

func (s *searchStub) client() *Client {
	return New(Config{APIKey: "test-key", BaseURL: s.server.URL, Language: "zh-CN", Timeout: 5 * time.Second})
}

func TestSearchTVParsesAndSendsParams(t *testing.T) {
	stub := newSearchStub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search/tv" {
			t.Errorf("path = %q, want /search/tv", r.URL.Path)
		}
		query := r.URL.Query()
		if query.Get("api_key") != "test-key" {
			t.Errorf("api_key = %q", query.Get("api_key"))
		}
		if query.Get("query") != "爱的迫降" {
			t.Errorf("query = %q", query.Get("query"))
		}
		if query.Get("language") != "zh-CN" {
			t.Errorf("language = %q", query.Get("language"))
		}
		if query.Get("year") != "2019" {
			t.Errorf("year = %q", query.Get("year"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[
		  {"id":94796,"name":"爱的迫降","original_name":"사랑의 불시착","first_air_date":"2019-12-14","origin_country":["KR"],"popularity":77.5,"overview":"爱情故事"}
		]}`))
	})

	results, err := stub.client().SearchTV(context.Background(), "爱的迫降", 2019)
	if err != nil {
		t.Fatalf("SearchTV: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("results = %d, want 1", len(results))
	}
	got := results[0]
	if got.ID != 94796 || got.Name != "爱的迫降" || got.OriginalName != "사랑의 불시착" {
		t.Errorf("result = %+v", got)
	}
	if got.Year != 2019 || len(got.Origin) != 1 || got.Origin[0] != "KR" {
		t.Errorf("year/origin = %+v", got)
	}
	if got.Popularity != 77.5 || got.Overview != "爱情故事" {
		t.Errorf("popularity/overview = %+v", got)
	}
	if stub.calls != 1 {
		t.Errorf("calls = %d, want 1", stub.calls)
	}
}

func TestSearchMovieParsesMovieFields(t *testing.T) {
	stub := newSearchStub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search/movie" {
			t.Errorf("path = %q, want /search/movie", r.URL.Path)
		}
		if r.URL.Query().Get("year") != "" {
			t.Errorf("year should be omitted when 0, got %q", r.URL.Query().Get("year"))
		}
		_, _ = w.Write([]byte(`{"results":[
		  {"id":603,"title":"The Matrix","original_title":"The Matrix","release_date":"1999-03-31","popularity":50}
		]}`))
	})

	results, err := stub.client().SearchMovie(context.Background(), "The Matrix", 0)
	if err != nil {
		t.Fatalf("SearchMovie: %v", err)
	}
	if len(results) != 1 || results[0].Name != "The Matrix" || results[0].Year != 1999 {
		t.Fatalf("results = %+v", results)
	}
}

func TestRetryOn500Once(t *testing.T) {
	var attempts int32
	stub := newSearchStub(t, func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&attempts, 1) == 1 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"id":1,"name":"x","first_air_date":"2020-01-01"}]}`))
	})
	results, err := stub.client().SearchTV(context.Background(), "x", 2020)
	if err != nil {
		t.Fatalf("SearchTV after retry: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("results = %+v", results)
	}
	if stub.calls != 2 {
		t.Errorf("calls = %d, want 2 (one retry)", stub.calls)
	}
}

func TestRetryOn429ThenFails(t *testing.T) {
	stub := newSearchStub(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "slow down", http.StatusTooManyRequests)
	})
	_, err := stub.client().SearchTV(context.Background(), "x", 0)
	if err == nil {
		t.Fatal("expected an error after two 429s")
	}
	if !strings.Contains(err.Error(), "429") {
		t.Errorf("error = %v, want status 429", err)
	}
	if stub.calls != 2 {
		t.Errorf("calls = %d, want 2", stub.calls)
	}
}

func TestNoRetryOn404(t *testing.T) {
	stub := newSearchStub(t, func(w http.ResponseWriter, _ *http.Request) {
		http.NotFound(w, nil)
	})
	if _, err := stub.client().SearchTV(context.Background(), "x", 0); err == nil {
		t.Fatal("expected an error")
	}
	if stub.calls != 1 {
		t.Errorf("calls = %d, want 1 (404 is not retriable)", stub.calls)
	}
}

// TestAPIKeyNeverAppearsInErrors enforces the "key must not reach logs" rule.
func TestAPIKeyNeverAppearsInErrors(t *testing.T) {
	const secret = "super-secret-key"
	stub := newSearchStub(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusBadRequest)
	})
	client := New(Config{APIKey: secret, BaseURL: stub.server.URL})
	_, err := client.SearchTV(context.Background(), "x", 0)
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaks the API key: %v", err)
	}

	// A transport error's url.Error text contains the full URL (with api_key);
	// sanitizeRequestError must strip it.
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()
	client = New(Config{APIKey: secret, BaseURL: closedURL, Timeout: time.Second})
	_, err = client.SearchTV(context.Background(), "x", 0)
	if err == nil {
		t.Fatal("expected a transport error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("transport error leaks the API key: %v", err)
	}
}

func TestEmptyAPIKey(t *testing.T) {
	t.Setenv("TMDB_API_KEY", "")
	client := New(Config{})
	_, err := client.SearchTV(context.Background(), "x", 0)
	if err == nil || !strings.Contains(err.Error(), "TMDB_API_KEY") {
		t.Fatalf("error = %v, want a missing TMDB_API_KEY message", err)
	}
}

func TestEmptyQuery(t *testing.T) {
	client := New(Config{APIKey: "test-key"})
	if _, err := client.SearchTV(context.Background(), "  ", 0); err == nil {
		t.Fatal("empty query accepted")
	}
}

func TestSearchSkipsHitsWithoutTMDBIdentity(t *testing.T) {
	stub := newSearchStub(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"name":"sample"},{"id":-1,"name":"sample"},{"id":42,"name":"sample"}]}`))
	})
	results, err := stub.client().SearchTV(context.Background(), "sample", 0)
	if err != nil || len(results) != 1 || results[0].ID != 42 {
		t.Fatalf("results=%+v err=%v, want only TMDB ID 42", results, err)
	}
}
