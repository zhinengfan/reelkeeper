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

// newTMDBStubServer serves canned JSON and records the request.
func newTMDBStubServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(handler))
	t.Cleanup(server.Close)
	return server
}

// newTestTMDB builds a TMDB source against the stub.
func newTestTMDB(baseURL string) *discover.TMDB {
	return discover.NewTMDB(discover.TMDBConfig{
		APIKey:  "test-key",
		BaseURL: baseURL,
	})
}

// TestTMDBPullTrending (trending half): fields map onto
// the Candidate contract and the request carries the key, language and page.
func TestTMDBPullTrending(t *testing.T) {
	server := newTMDBStubServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/trending/tv/week" {
			t.Errorf("path = %q, want /trending/tv/week", r.URL.Path)
		}
		query := r.URL.Query()
		for key, want := range map[string]string{
			"api_key":  "test-key",
			"language": "zh-CN",
			"page":     "1",
		} {
			if got := query.Get(key); got != want {
				t.Errorf("query %s = %q, want %q", key, got, want)
			}
		}
		if got := query.Get("with_origin_country"); got != "" {
			t.Errorf("with_origin_country = %q, want empty for trending", got)
		}
		fmt.Fprint(w, `{"page":1,"total_pages":1,"results":[
			{"id":94796,"name":"爱的迫降","original_name":"사랑의 불시착",
			 "first_air_date":"2019-12-14","origin_country":["KR"],
			 "popularity":120.5,"vote_average":8.2},
			{"id":220542,"name":"","title":"药屋少女的呢喃",
			 "original_name":"薬屋のひとりごと","original_title":"",
			 "first_air_date":"","release_date":"2023-10-22","origin_country":[],
			 "popularity":0,"vote_average":0}
		]}`)
	})

	candidates, err := newTestTMDB(server.URL).Pull(context.Background(), discover.Options{Limit: 5})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(candidates) != 2 {
		t.Fatalf("len(candidates) = %d, want 2", len(candidates))
	}

	first := candidates[0]
	if first.Title != "爱的迫降" {
		t.Errorf("Title = %q, want 爱的迫降", first.Title)
	}
	if first.Year != 2019 {
		t.Errorf("Year = %d, want 2019", first.Year)
	}
	if first.Origin != "KR" {
		t.Errorf("Origin = %q, want KR", first.Origin)
	}
	if first.ExternalID != "94796" {
		t.Errorf("ExternalID = %q, want 94796", first.ExternalID)
	}
	if first.Source != "tmdb" || first.MediaType != discover.MediaTV {
		t.Errorf("Source/MediaType = %q/%q", first.Source, first.MediaType)
	}
	if first.Score != 120.5 {
		t.Errorf("Score = %v, want popularity 120.5", first.Score)
	}
	if first.Remark != "★8.2" {
		t.Errorf("Remark = %q, want ★8.2", first.Remark)
	}

	// The second item has no name: title is the fallback, release_date supplies
	// the year, and missing popularity/vote/origin stay zero/empty.
	second := candidates[1]
	if second.Title != "药屋少女的呢喃" {
		t.Errorf("second.Title = %q", second.Title)
	}
	if second.Year != 2023 {
		t.Errorf("second.Year = %d, want 2023 from release_date", second.Year)
	}
	if second.Origin != "" || second.Score != 0 || second.Remark != "" {
		t.Errorf("second = %+v, want empty origin, zero score and empty remark", second)
	}
}

// TestTMDBPullDiscoverRegion (discover half): Region
// switches endpoint and adds with_origin_country.
func TestTMDBPullDiscoverRegion(t *testing.T) {
	server := newTMDBStubServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/discover/tv" {
			t.Errorf("path = %q, want /discover/tv", r.URL.Path)
		}
		query := r.URL.Query()
		if got := query.Get("with_origin_country"); got != "KR" {
			t.Errorf("with_origin_country = %q, want KR", got)
		}
		if got := query.Get("sort_by"); got != "popularity.desc" {
			t.Errorf("sort_by = %q, want popularity.desc", got)
		}
		fmt.Fprint(w, `{"page":1,"total_pages":1,"results":[
			{"id":33238,"name":"Running Man","original_name":"런닝맨",
			 "first_air_date":"2010-07-11","origin_country":["KR"],
			 "popularity":408.1,"vote_average":8.2}
		]}`)
	})

	source := newTestTMDB(server.URL)
	candidates, err := source.Pull(context.Background(), discover.Options{Limit: 5, Region: "kr"})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(candidates) != 1 || candidates[0].Origin != "KR" {
		t.Fatalf("candidates = %+v, want one KR item", candidates)
	}
	if got := source.Endpoint(discover.Options{Region: "kr"}); got != "discover:KR" {
		t.Errorf("Endpoint = %q, want discover:KR", got)
	}
}

// TestTMDBPullSkipsUnusableItems covers the missing-field branch: no title and
// id=0 entries are dropped instead of producing empty registry rows.
func TestTMDBPullSkipsUnusableItems(t *testing.T) {
	server := newTMDBStubServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"page":1,"total_pages":1,"results":[
			{"id":0,"name":"没有 ID","original_name":"no id","first_air_date":"2024-01-01"},
			{"id":7,"name":"","original_name":"","title":"","first_air_date":""},
			{"id":8,"name":"可用的剧","original_name":"ok","first_air_date":"2022-01-01",
			 "origin_country":["US"],"popularity":5,"vote_average":0}
		]}`)
	})
	candidates, err := newTestTMDB(server.URL).Pull(context.Background(), discover.Options{Limit: 5})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("len(candidates) = %d, want 1 (%+v)", len(candidates), candidates)
	}
	if candidates[0].Title != "可用的剧" || candidates[0].Year != 2022 {
		t.Errorf("candidate = %+v", candidates[0])
	}
}

// TestTMDBPullMovie checks the movie field names (title / release_date) and the
// type=move endpoint.
func TestTMDBPullMovie(t *testing.T) {
	server := newTMDBStubServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/trending/movie/week" {
			t.Errorf("path = %q, want /trending/movie/week", r.URL.Path)
		}
		fmt.Fprint(w, `{"page":1,"total_pages":1,"results":[
			{"id":999,"title":"某电影","original_title":"Some Movie",
			 "release_date":"2024-05-01","origin_country":["CN"],
			 "popularity":33.3,"vote_average":7.0}
		]}`)
	})
	source := discover.NewTMDB(discover.TMDBConfig{
		APIKey: "test-key", BaseURL: server.URL, MediaType: discover.MediaMovie,
	})
	candidates, err := source.Pull(context.Background(), discover.Options{Limit: 5})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("len(candidates) = %d, want 1", len(candidates))
	}
	movie := candidates[0]
	if movie.Title != "某电影" || movie.Year != 2024 || movie.MediaType != discover.MediaMovie {
		t.Errorf("movie = %+v", movie)
	}
}

// TestTMDBMissingAPIKey proves the key really comes from the environment (or
// config) only: with both empty, Pull fails before any request.
func TestTMDBMissingAPIKey(t *testing.T) {
	t.Setenv("TMDB_API_KEY", "")
	var requests int32
	server := newTMDBStubServer(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
	})
	source := discover.NewTMDB(discover.TMDBConfig{BaseURL: server.URL})
	candidates, err := source.Pull(context.Background(), discover.Options{Limit: 5})
	if err == nil {
		t.Fatalf("Pull returned %d candidates, want an error", len(candidates))
	}
	if !strings.Contains(err.Error(), "TMDB_API_KEY") {
		t.Errorf("error = %v, want a TMDB_API_KEY message", err)
	}
	if got := atomic.LoadInt32(&requests); got != 0 {
		t.Errorf("requests = %d, want 0 when the key is missing", got)
	}
}

// TestTMDBHTTPErrorDoesNotLeakKey checks both the status mapping and that the
// key never appears in an error string.
func TestTMDBHTTPErrorDoesNotLeakKey(t *testing.T) {
	server := newTMDBStubServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"status_message":"invalid api key"}`)
	})
	source := newTestTMDB(server.URL)
	_, err := source.Pull(context.Background(), discover.Options{Limit: 5})
	if err == nil {
		t.Fatal("Pull succeeded, want an error")
	}
	if !strings.Contains(err.Error(), "401") {
		t.Errorf("error = %v, want HTTP 401", err)
	}
	if strings.Contains(err.Error(), "test-key") {
		t.Errorf("error leaks the API key: %v", err)
	}
}

// TestTMDBPagination checks that Limit > 20 follows the page parameter and
// stops on the final page.
func TestTMDBPagination(t *testing.T) {
	var requests int32
	server := newTMDBStubServer(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		page := 1
		fmt.Sscanf(r.URL.Query().Get("page"), "%d", &page)
		count := 20
		if page == 2 {
			count = 5
		}
		results := make([]string, 0, count)
		for i := 0; i < count; i++ {
			id := (page-1)*20 + i + 1
			results = append(results, fmt.Sprintf(
				`{"id":%d,"name":"剧%d","first_air_date":"2024-01-01","popularity":1}`, id, id))
		}
		fmt.Fprintf(w, `{"page":%d,"total_pages":2,"results":[%s]}`, page, strings.Join(results, ","))
	})

	candidates, err := newTestTMDB(server.URL).Pull(context.Background(), discover.Options{Limit: 25})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(candidates) != 25 {
		t.Fatalf("len(candidates) = %d, want 25", len(candidates))
	}
	if got := atomic.LoadInt32(&requests); got != 2 {
		t.Errorf("requests = %d, want 2", got)
	}
}
