package discover_test

// The discover/tv genre filter is gone. The request must therefore not
// mention genres at all any more: "which content to keep" is decided by the
// write-time L0/L1 checks and by watch behaviour, not by a TMDB genre list.
//
// Every test here talks to an httptest server and asserts on the query string
// TMDB would receive; nothing touches the real TMDB.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/discover"
)

// tmdbDiscoverRecorded pulls once against a stub that records the query and
// returns one KR item, so the caller can assert the exact request.
func tmdbDiscoverRecorded(t *testing.T, opts discover.Options) url.Values {
	t.Helper()
	var recorded url.Values
	server := newTMDBStubServer(t, func(w http.ResponseWriter, r *http.Request) {
		recorded = r.URL.Query()
		fmt.Fprint(w, `{"page":1,"total_pages":1,"results":[
			{"id":33238,"name":"Running Man","original_name":"런닝맨",
			 "first_air_date":"2010-07-11","origin_country":["KR"],
			 "popularity":408.1,"vote_average":8.2}
		]}`)
	})
	source := newTestTMDB(server.URL)
	if _, err := source.Pull(context.Background(), opts); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if recorded == nil {
		t.Fatal("the stub never received a request")
	}
	return recorded
}

// TestTMDBDiscoverSendsNoGenreFilter: the discover/tv branch still filters by
// origin country, and now sends nothing about genres.
func TestTMDBDiscoverSendsNoGenreFilter(t *testing.T) {
	query := tmdbDiscoverRecorded(t, discover.Options{Limit: 5, Region: "KR"})
	if got := query.Get("with_origin_country"); got != "KR" {
		t.Errorf("with_origin_country = %q, want KR", got)
	}
	// No parameter name check on purpose: any key whose name mentions genres (or
	// an exclusion) would be the removed filter under another spelling.
	if encoded := query.Encode(); strings.Contains(encoded, "genre") || strings.Contains(encoded, "exclude") {
		t.Errorf("encoded query = %q, still expresses a genre filter", encoded)
	}
}
