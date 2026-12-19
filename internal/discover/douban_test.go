package discover_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/discover"
)

// doubanStubSubject mirrors the wire format. Tests use literals so the struct
// under test stays independent of the fixture.
func doubanStubSubject(id, title, episodes, rate string) string {
	return fmt.Sprintf(`{"title":%q,"id":%q,"episodes_info":%q,"rate":%q,"is_new":false}`, title, id, episodes, rate)
}

// newDoubanStubServer serves one canned page. handler receives the query.
func newDoubanStubServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(handler))
	t.Cleanup(server.Close)
	return server
}

// newTestDouban builds a source with the delay disabled (no real sleeping).
func newTestDouban(baseURL string) *discover.Douban {
	return discover.NewDouban(discover.DoubanConfig{BaseURL: baseURL, Delay: -1})
}

// TestDoubanPullMapsSubjects (normal case) and part of
// item 4: the request must carry UA + Referer and every documented field must
// land on the Candidate contract.
func TestDoubanPullMapsSubjects(t *testing.T) {
	subjects := "[" +
		doubanStubSubject("37042229", "醉梦", "18集全", "") + "," +
		doubanStubSubject("37485048", "新手上路", "", "6.8") + "," +
		doubanStubSubject("37654321", "尘落", "", "") +
		"]"
	server := newDoubanStubServer(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("User-Agent"); !strings.Contains(got, "Mozilla/5.0") {
			t.Errorf("User-Agent = %q, want a browser UA", got)
		}
		if got := r.Header.Get("Referer"); got != "https://movie.douban.com/" {
			t.Errorf("Referer = %q, want https://movie.douban.com/", got)
		}
		query := r.URL.Query()
		for key, want := range map[string]string{
			"type":       "tv",
			"tag":        "热门",
			"sort":       "recommend",
			"page_limit": "20",
			"page_start": "0",
		} {
			if got := query.Get(key); got != want {
				t.Errorf("query %s = %q, want %q", key, got, want)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"subjects":%s}`, subjects)
	})

	candidates, err := newTestDouban(server.URL).Pull(context.Background(), discover.Options{Limit: 3, Tag: "热门"})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(candidates) != 3 {
		t.Fatalf("len(candidates) = %d, want 3", len(candidates))
	}

	first := candidates[0]
	if first.Title != "醉梦" || first.ExternalID != "37042229" {
		t.Errorf("first = %+v", first)
	}
	if first.Remark != "18集全" {
		t.Errorf("first.Remark = %q, want 18集全", first.Remark)
	}
	if first.Score != 0 {
		t.Errorf("first.Score = %v, want 0 for an empty rate", first.Score)
	}
	if first.Year != 0 {
		t.Errorf("first.Year = %d, want 0 (douban gives no year)", first.Year)
	}
	if first.Source != "douban" || first.MediaType != discover.MediaTV {
		t.Errorf("first.Source/MediaType = %q/%q", first.Source, first.MediaType)
	}

	second := candidates[1]
	if second.Remark != "6.8" {
		t.Errorf("second.Remark = %q, want 6.8 (rate fallback)", second.Remark)
	}
	if second.Score != 6.8 {
		t.Errorf("second.Score = %v, want 6.8", second.Score)
	}

	third := candidates[2]
	if third.Remark != "" || third.Score != 0 {
		t.Errorf("third = %+v, want empty remark and zero score", third)
	}
}

// TestDoubanPullErrors: 403 / empty subjects / bad JSON
// must all be explicit errors, never a silent empty list.
func TestDoubanPullErrors(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		wantSub string
	}{
		{name: "403", status: http.StatusForbidden, body: `<html>blocked</html>`, wantSub: "403"},
		{name: "empty subjects", status: http.StatusOK, body: `{"subjects":[]}`, wantSub: "empty subjects"},
		{name: "bad json", status: http.StatusOK, body: `{"subjects":[`, wantSub: "decode"},
		{name: "server error", status: http.StatusBadGateway, body: `boom`, wantSub: "502"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := newDoubanStubServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(test.status)
				fmt.Fprint(w, test.body)
			})
			candidates, err := newTestDouban(server.URL).Pull(context.Background(), discover.Options{Limit: 5})
			if err == nil {
				t.Fatalf("Pull returned %d candidates, want an error", len(candidates))
			}
			if !strings.Contains(err.Error(), test.wantSub) {
				t.Errorf("error = %v, want substring %q", err, test.wantSub)
			}
			if len(candidates) != 0 {
				t.Errorf("candidates = %d, want 0 on error", len(candidates))
			}
		})
	}
}

// TestDoubanPagination: Limit=45 → exactly 3 requests
// (20 + 20 + 5) with the documented page_start values.
func TestDoubanPagination(t *testing.T) {
	var requests int32
	server := newDoubanStubServer(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		start := 0
		fmt.Sscanf(r.URL.Query().Get("page_start"), "%d", &start)

		count := 20
		if start == 40 {
			count = 5
		}
		subjects := make([]string, 0, count)
		for i := 0; i < count; i++ {
			subjects = append(subjects, doubanStubSubject(
				fmt.Sprintf("%d", 1000+start+i),
				fmt.Sprintf("剧集%d", start+i),
				"",
				"",
			))
		}
		fmt.Fprintf(w, `{"subjects":[%s]}`, strings.Join(subjects, ","))
	})

	candidates, err := newTestDouban(server.URL).Pull(context.Background(), discover.Options{Limit: 45})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(candidates) != 45 {
		t.Fatalf("len(candidates) = %d, want 45", len(candidates))
	}
	if got := atomic.LoadInt32(&requests); got != 3 {
		t.Errorf("requests = %d, want 3 (20+20+5)", got)
	}
}

// TestDoubanOriginInference.
func TestDoubanOriginInference(t *testing.T) {
	tests := map[string]string{
		"韩剧":   "KR",
		"美剧":   "US",
		"日剧":   "JP",
		"国产剧":  "CN",
		"热门":   "",
		"最新":   "",
		" 韩剧 ": "KR",
	}
	for tag, want := range tests {
		if got := discover.DoubanOriginFromTag(tag); got != want {
			t.Errorf("DoubanOriginFromTag(%q) = %q, want %q", tag, got, want)
		}
	}
}

// TestDoubanPullOriginFromTag checks that the inferred country reaches the
// Candidate, not only the helper.
func TestDoubanPullOriginFromTag(t *testing.T) {
	server := newDoubanStubServer(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("tag"); got != "韩剧" {
			t.Errorf("tag = %q, want 韩剧", got)
		}
		fmt.Fprint(w, `{"subjects":[`+doubanStubSubject("1", "某韩剧", "", "8.0")+`]}`)
	})
	candidates, err := newTestDouban(server.URL).Pull(context.Background(), discover.Options{Limit: 1, Tag: "韩剧"})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(candidates) != 1 || candidates[0].Origin != "KR" {
		t.Fatalf("candidates = %+v, want one with Origin KR", candidates)
	}
}

// TestDoubanMovieType checks the type=tv|movie switch and the tv default.
func TestDoubanMovieType(t *testing.T) {
	var requestedType string
	server := newDoubanStubServer(t, func(w http.ResponseWriter, r *http.Request) {
		requestedType = r.URL.Query().Get("type")
		fmt.Fprint(w, `{"subjects":[`+doubanStubSubject("1", "电影", "", "7.2")+`]}`)
	})

	source := discover.NewDouban(discover.DoubanConfig{BaseURL: server.URL, MediaType: discover.MediaMovie, Delay: -1})
	candidates, err := source.Pull(context.Background(), discover.Options{Limit: 1})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if requestedType != "movie" {
		t.Errorf("type = %q, want movie", requestedType)
	}
	if len(candidates) != 1 || candidates[0].MediaType != discover.MediaMovie {
		t.Errorf("candidates = %+v, want MediaMovie", candidates)
	}
}

// TestDoubanLimitTruncatesLastPage makes sure a page larger than the remaining
// Limit is truncated locally instead of overshooting.
func TestDoubanLimitTruncatesLastPage(t *testing.T) {
	server := newDoubanStubServer(t, func(w http.ResponseWriter, r *http.Request) {
		subjects := make([]string, 0, 20)
		for i := 0; i < 20; i++ {
			subjects = append(subjects, doubanStubSubject(fmt.Sprintf("%d", i), fmt.Sprintf("剧%d", i), "", ""))
		}
		fmt.Fprintf(w, `{"subjects":[%s]}`, strings.Join(subjects, ","))
	})
	candidates, err := newTestDouban(server.URL).Pull(context.Background(), discover.Options{Limit: 5})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(candidates) != 5 {
		t.Errorf("len(candidates) = %d, want 5", len(candidates))
	}
}

// TestDoubanContextCancelStopsPagination ensures a cancelled context never
// turns into a silent partial success.
func TestDoubanContextCancelStopsPagination(t *testing.T) {
	server := newDoubanStubServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"subjects":[`+doubanStubSubject("1", "剧", "", "")+`]}`)
	})
	source := discover.NewDouban(discover.DoubanConfig{BaseURL: server.URL, Delay: -1})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	candidates, err := source.Pull(ctx, discover.Options{Limit: 30})
	if err == nil {
		t.Fatalf("Pull with a cancelled context returned %d candidates and no error", len(candidates))
	}
	if len(candidates) != 0 {
		t.Errorf("candidates = %d, want 0 on a cancelled context", len(candidates))
	}
}

func TestDoubanNonFiniteRating(t *testing.T) {
	server := newDoubanStubServer(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"subjects":[{"id":"42","title":"Example","rate":"NaN"}]}`)
	})
	rows, err := newTestDouban(server.URL).Pull(context.Background(), discover.Options{})
	if err != nil || len(rows) != 1 {
		t.Fatalf("Pull = %+v, %v", rows, err)
	}
	if rows[0].Score != 0 {
		t.Errorf("score = %v, want 0", rows[0].Score)
	}
}
