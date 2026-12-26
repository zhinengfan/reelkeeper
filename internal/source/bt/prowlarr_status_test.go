package bt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newSearchClient(t *testing.T, timeout time.Duration, handler http.HandlerFunc) *ProwlarrClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := NewProwlarr(ProwlarrConfig{URL: server.URL + "/base", APIKey: "fixture-key", Timeout: timeout})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestProwlarrIsolatesSlowAndDisabledIndexers(t *testing.T) {
	var slow, fast atomic.Int32
	client := newSearchClient(t, 200*time.Millisecond, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "fixture-key" {
			t.Error("missing key")
		}
		switch r.URL.Path {
		case "/base/api/v1/indexer":
			fmt.Fprint(w, `[{"id":1,"enable":true,"protocol":"torrent"},{"id":2,"enable":true},{"id":3,"enable":false},{"id":4,"enable":false},{"id":5,"enable":false},{"id":6,"enable":false}]`)
		case "/base/api/v1/indexerstatus":
			fmt.Fprint(w, "[]")
		case "/base/api/v1/search":
			params := r.URL.Query()
			if len(params["indexerIds"]) != 1 || params.Get("categories") != "5000" {
				t.Error("expected one explicit indexer and the TV category")
			}
			switch params.Get("indexerIds") {
			case "1":
				slow.Add(1)
				select {
				case <-r.Context().Done():
				case <-time.After(2 * time.Second):
					t.Error("slow request was not canceled")
				}
			case "2":
				fast.Add(1)
				fmt.Fprint(w, `[{"indexerId":2,"title":"Show S01","indexer":"fixture-key","downloadUrl":"/file?apikey=fixture-key","guid":"private-guid"}]`)
			default:
				t.Error("disabled or unscoped search")
			}
		default:
			t.Error("unexpected route")
		}
	})
	var observed []string
	result, err := client.SearchWithStatus(context.Background(), []string{"Show", "Alias"}, []int{5000}, func(q string, n int, failure error) {
		observed = append(observed, q)
		if n != 1 || (q == "Show" && !errors.Is(failure, ErrTimeout)) {
			t.Errorf("observation %s = %d, %v", q, n, failure)
		}
	})
	if err != nil || result.Status != SearchPartial || len(result.Releases) != 1 || result.Releases[0].Title != "Show S01" ||
		!slices.Equal(observed, []string{"Show", "Alias"}) || slow.Load() != 1 || fast.Load() != 2 {
		t.Fatalf("status=%v, observed=%v, slow=%d, fast=%d, err=%v", result.Status, observed, slow.Load(), fast.Load(), err)
	}
	var disabled int
	for _, src := range result.Sources {
		if src.IndexerID == 1 && (src.Reason != "timeout" || src.RetryAt == nil) {
			t.Errorf("slow diagnostic = %+v", src)
		}
		if src.Status == SourceDisabled {
			disabled++
		}
	}
	if disabled != 4 {
		t.Errorf("disabled sources = %d", disabled)
	}
	report, err := json.Marshal(result)
	if err != nil || strings.Contains(string(report), "fixture-key") || strings.Contains(string(report), "private-guid") {
		t.Error("search receipt exposed private data")
	}
	next, err := client.SearchWithStatus(context.Background(), []string{"Show"}, []int{5000}, nil)
	if err != nil || next.Status != SearchPartial || len(next.Releases) != 1 || slow.Load() != 1 || fast.Load() != 3 {
		t.Errorf("cooldown should only skip the slow indexer, got %+v, err=%v", next.Sources, err)
	}
}

func TestProwlarrSearchStatus(t *testing.T) {
	const enabled = `[{"id":7,"enable":true},{"id":8,"enable":true}]`
	for _, tc := range []struct {
		name, list, health, response string
		want                         SearchStatus
		ids                          []string
	}{
		{"empty", enabled, "[]", "[]", SearchNoResults, []string{"7", "8"}},
		{"one failure and no hits", enabled, "[]", "mixed", SearchPartial, []string{"7", "8"}},
		{"all failed", enabled, "[]", "failed", SearchFailed, []string{"7", "8"}},
		{"disabled", `[{"id":7,"enable":false}]`, "[]", "[]", SearchFailed, nil},
		{"no enabled torrent search", `[{"id":7,"enable":true,"protocol":"usenet"},{"id":8,"enable":true,"supportsSearch":false}]`, "[]", "[]", SearchFailed, nil},
		{"discovery unavailable", "failed", "[]", "[]", SearchFailed, nil},
		{"invalid id", `[{"id":0,"enable":true}]`, "[]", "[]", SearchFailed, nil},
		{"missing enable flag", `[{"id":7}]`, "[]", "[]", SearchFailed, nil},
		{"missing health", enabled, "failed", "[]", SearchPartial, []string{"7", "8"}},
		{"malformed health", enabled, `[{"indexerId":0}]`, "[]", SearchPartial, []string{"7", "8"}},
		{"one malformed indexer", `[{"id":7,"enable":true},{"id":8}]`, "[]", "[]", SearchPartial, []string{"7"}},
		{"contradictory state", `[{"id":8,"enable":false},{"id":7,"enable":true},{"id":8,"enable":true}]`, "[]", "[]", SearchPartial, []string{"7"}},
		{"temporarily blocked", enabled, `[{"indexerId":7,"disabledTill":"2100-01-01T00:00:00Z"}]`, "[]", SearchPartial, []string{"8"}},
		{"recovered", enabled, `[{"indexerId":7,"disabledTill":"2001-01-01T00:00:00Z"}]`, "[]", SearchNoResults, []string{"7", "8"}},
		{"wrong indexer", enabled, "[]", `[{"indexerId":99,"title":"Show"}]`, SearchFailed, []string{"7", "8"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var got []string
			client := newSearchClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
				body := tc.list
				switch r.URL.Path {
				case "/base/api/v1/indexer":
				case "/base/api/v1/indexerstatus":
					body = tc.health
				case "/base/api/v1/search":
					id := r.URL.Query().Get("indexerIds")
					mu.Lock()
					got = append(got, id)
					mu.Unlock()
					body = tc.response
					if body == "mixed" {
						body = "[]"
						if id == "7" {
							body = "failed"
						}
					}
				default:
					t.Error("unexpected path")
				}
				if body == "failed" {
					http.Error(w, "fixture-key", http.StatusServiceUnavailable)
					return
				}
				fmt.Fprint(w, body)
			})
			result, err := client.SearchWithStatus(context.Background(), []string{"Show"}, nil, nil)
			mu.Lock()
			defer mu.Unlock()
			slices.Sort(got)
			if result.Status != tc.want || (err != nil) != (tc.want == SearchFailed) || !slices.Equal(got, tc.ids) || len(result.Sources) == 0 {
				t.Errorf("want %s with %v, got %s with %v, diagnostics=%+v err=%v", tc.want, tc.ids, result.Status, got, result.Sources, err)
			}
			if err != nil && strings.Contains(err.Error(), "fixture-key") {
				t.Error("error exposed body")
			}
			if tc.health == "failed" && !slices.ContainsFunc(result.Sources, func(s SourceStatus) bool { return s.Stage == "health" && s.Reason == "http_503" }) {
				t.Errorf("missing health diagnostic: %+v", result.Sources)
			}
		})
	}
}

func TestProwlarrSearchBudgetContinuesAtSkippedID(t *testing.T) {
	var retry atomic.Bool
	var mu sync.Mutex
	var first, second []string
	ready := make(chan struct{})
	client := newSearchClient(t, 3*time.Second, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base/api/v1/indexer":
			fmt.Fprint(w, `[{"id":1,"enable":true},{"id":2,"enable":true},{"id":3,"enable":true},{"id":4,"enable":true},{"id":5,"enable":true},{"id":6,"enable":true}]`)
		case "/base/api/v1/indexerstatus":
			fmt.Fprint(w, "[]")
		case "/base/api/v1/search":
			id := r.URL.Query().Get("indexerIds")
			mu.Lock()
			if retry.Load() {
				second = append(second, id)
				if len(second) == 2 {
					close(ready)
				}
				mu.Unlock()
				select {
				case <-ready:
				case <-r.Context().Done():
					return
				}
			} else {
				first = append(first, id)
				mu.Unlock()
				if id != "1" {
					select {
					case <-r.Context().Done():
					case <-time.After(2 * time.Second):
						t.Error("search ran past the round budget")
					}
					return
				}
			}
			fmt.Fprint(w, `[{"title":"Show","downloadUrl":"/file/`+id+`"}]`)
		default:
			t.Error("unexpected path")
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()
	partial, err := client.SearchWithStatus(ctx, []string{"Show"}, nil, nil)
	if err != nil || partial.Status != SearchPartial || len(partial.Releases) != 1 || ctx.Err() != nil {
		t.Fatalf("no time left for the retained offer: %v, %v, %v", partial.Status, err, ctx.Err())
	}
	retry.Store(true)
	resumed, err := client.SearchWithStatus(context.Background(), []string{"Show"}, nil, nil)
	mu.Lock()
	defer mu.Unlock()
	slices.Sort(first)
	if !slices.Equal(first, []string{"1", "2", "3"}) || len(second) != 4 {
		t.Fatalf("unexpected requests: %v then %v", first, second)
	}
	slices.Sort(second[:2])
	if !slices.Equal(second[:2], []string{"4", "5"}) || err != nil || resumed.Status != SearchPartial || len(resumed.Releases) != 4 {
		t.Errorf("expected skipped sources first and one offer per ID, got %v and %d offers (%v)", second, len(resumed.Releases), err)
	}
}

func TestProwlarrHonorsRetryAfterAndRetainsEarlierAlias(t *testing.T) {
	var calls atomic.Int32
	client := newSearchClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base/api/v1/indexer":
			fmt.Fprint(w, `[{"id":9,"enable":true}]`)
		case "/base/api/v1/indexerstatus":
			fmt.Fprint(w, "[]")
		case "/base/api/v1/search":
			calls.Add(1)
			if r.URL.Query().Get("query") == "Show" {
				fmt.Fprint(w, `[{"title":"Show"}]`)
				return
			}
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusTooManyRequests)
		}
	})
	before := time.Now()
	got, err := client.SearchWithStatus(context.Background(), []string{"Show", "Alias", "Skip"}, nil, nil)
	if err != nil || got.Status != SearchPartial || len(got.Releases) != 1 || len(got.Sources) != 1 || got.Sources[0].RetryAt == nil ||
		got.Sources[0].RetryAt.Before(before.Add(time.Hour)) || got.Sources[0].Reason != "http_429" {
		t.Fatalf("rate limit receipt %+v, err=%v", got.Sources, err)
	}
	second, err := client.SearchWithStatus(context.Background(), []string{"Show"}, nil, nil)
	if !errors.Is(err, ErrSearchFailed) || second.Status != SearchFailed || second.Sources[0].Reason != "cooldown" || calls.Load() != 2 {
		t.Errorf("unexpected retry: %v, %v, calls=%d", second.Sources, err, calls.Load())
	}
}

func TestProwlarrRejectsRedirectLosingScope(t *testing.T) {
	var broad atomic.Int32
	client := newSearchClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base/api/v1/indexer":
			fmt.Fprint(w, `[{"id":9,"enable":true}]`)
		case "/base/api/v1/indexerstatus":
			fmt.Fprint(w, "[]")
		case "/base/api/v1/search":
			if r.URL.Query().Get("indexerIds") == "9" {
				http.Redirect(w, r, "/base/api/v1/search?query=all", http.StatusFound)
				return
			}
			broad.Add(1)
			fmt.Fprint(w, "[]")
		}
	})
	got, err := client.SearchWithStatus(context.Background(), []string{"Show"}, nil, nil)
	if !errors.Is(err, ErrSearchFailed) || got.Status != SearchFailed || broad.Load() != 0 {
		t.Errorf("followed broad redirect: %v err=%v requests=%d", got.Status, err, broad.Load())
	}
}

func TestProwlarrConcurrentRoundsLimitSearchesAndKeepResultsSeparate(t *testing.T) {
	var active, peak atomic.Int32
	both := make(chan struct{})
	var once sync.Once
	client := newSearchClient(t, time.Second, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base/api/v1/indexer":
			fmt.Fprint(w, `[{"id":7,"enable":true}]`)
		case "/base/api/v1/indexerstatus":
			fmt.Fprint(w, "[]")
		case "/base/api/v1/search":
			n := active.Add(1)
			defer active.Add(-1)
			for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
			}
			if n == 2 {
				once.Do(func() { close(both) })
			}
			select {
			case <-both:
			case <-r.Context().Done():
				return
			}
			time.Sleep(15 * time.Millisecond)
			json.NewEncoder(w).Encode([]map[string]string{{"title": r.URL.Query().Get("query")}})
		}
	})
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			title := fmt.Sprintf("Show %d", i)
			got, err := client.SearchWithStatus(context.Background(), []string{title}, nil, nil)
			if err != nil || got.Status != SearchOK || len(got.Releases) != 1 || got.Releases[0].Title != title {
				t.Errorf("results crossed rounds or failed: %s, %v", got.Status, err)
			}
		}()
	}
	wg.Wait()
	if peak.Load() != 2 {
		t.Errorf("peak searches = %d, want 2", peak.Load())
	}
}
