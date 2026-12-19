package lifecycle

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// Acceptance 11: no token is a successful no-op, not an error, and it must not
// touch the network.
func setTestAuthX(t *testing.T) {
	t.Helper()
	t.Setenv("FNTV_AUTHX_SALT", "fixture-salt")
	t.Setenv("FNTV_AUTHX_API_KEY", "fixture-key")
}

func TestSyncLibraryWithoutTokenIsGraceful(t *testing.T) {
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		http.Error(w, "must not be called without a token", http.StatusInternalServerError)
	}))
	defer server.Close()

	client := NewFeiniuClient(FeiniuConfig{BaseURL: server.URL, Token: ""})
	result, err := SyncLibrary(context.Background(), nil, client)
	if err != nil {
		t.Fatalf("SyncLibrary without token returned an error: %v", err)
	}
	if result == nil {
		t.Fatal("SyncLibrary returned a nil result")
	}
	if !result.OK {
		t.Fatal("result.OK = false, want true (graceful degradation)")
	}
	if result.TokenConfigured {
		t.Fatal("result.TokenConfigured = true, want false")
	}
	if called {
		t.Fatal("no-token sync called the network; it must be a pure local no-op")
	}
	if !containsWarning(result.Warnings, "FNTV_TOKEN") {
		t.Fatalf("warnings = %v, want an explicit FNTV_TOKEN notice", result.Warnings)
	}
}

// Acceptance 12: with a stubbed 飞牛 API, sync writes user_state and advances an
// Available title with watch progress to Watching.
func TestSyncLibraryWithTokenWritesUserStateAndWatching(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 2001, registry.StateAvailable, "爱的迫降")

	const token = "token-abc"
	var favoriteCalls, playCalls, summaryCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v/api/v1/mediadb/sum":
			summaryCalls++
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"code":0,"data":true}`)
		case "/v/api/v1/favorite/list":
			favoriteCalls++
			requireFeiniuAuth(t, r, token)
			if r.Method != http.MethodPost {
				t.Errorf("favorite/list method = %s, want POST", r.Method)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"code":0,"data":{"list":[{"tmdb_id":2001,"favorited":true}]}}`)
		case "/v/api/v1/play/list":
			playCalls++
			requireFeiniuAuth(t, r, token)
			if r.Method != http.MethodGet {
				t.Errorf("play/list method = %s, want GET", r.Method)
			}
			w.Header().Set("Content-Type", "application/json")
			// last_seen is milliseconds on purpose: the client must normalise it.
			_, _ = io.WriteString(w, `{"code":0,"data":{"list":[{"tmdb_id":2001,"watched_to":3,"last_seen":1700000000000}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	setTestAuthX(t)
	client := NewFeiniuClient(FeiniuConfig{BaseURL: server.URL, Token: token})
	engine := env.newEngine()
	result, err := SyncLibrary(ctx, engine, client)
	if err != nil {
		t.Fatalf("SyncLibrary: %v", err)
	}
	if result == nil || !result.OK {
		t.Fatalf("result = %+v, want OK", result)
	}
	if !result.TokenConfigured || !result.FeiniuReachable {
		t.Fatalf("result = %+v, want token_configured and reachable", result)
	}
	if result.Records != 1 || result.UserStates != 1 || result.Watching != 1 || result.Skipped != 0 {
		t.Fatalf("result = %+v, want records=1 user_states=1 watching=1 skipped=0", result)
	}
	if favoriteCalls != 1 || playCalls != 1 || summaryCalls != 1 {
		t.Fatalf("calls summary=%d favorite=%d play=%d, want 1 each", summaryCalls, favoriteCalls, playCalls)
	}

	user, found, err := env.aux.GetUserState(ctx, 2001)
	if err != nil {
		t.Fatalf("GetUserState: %v", err)
	}
	if !found {
		t.Fatal("user_state row was not written")
	}
	if user.Favorited == nil || !*user.Favorited {
		t.Fatalf("favorited = %v, want true", user.Favorited)
	}
	if user.WatchedTo == nil || *user.WatchedTo != 3 {
		t.Fatalf("watched_to = %v, want 3", user.WatchedTo)
	}
	if user.LastSeen == nil || *user.LastSeen != 1700000000 {
		t.Fatalf("last_seen = %v, want 1700000000 (normalised from ms)", user.LastSeen)
	}

	if got := env.state(t, 2001); got != registry.StateWatching {
		t.Fatalf("title state = %s, want Watching", got)
	}
	if count := env.topicCounts(t)["title.watching"]; count != 1 {
		t.Fatalf("title.watching events = %d, want 1", count)
	}
}

// A favorite alone is not watch progress: it must be persisted without moving
// the title out of Available.
func TestSyncLibraryFavoriteOnlyDoesNotWatch(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 2101, registry.StateAvailable, "收藏但没看")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v/api/v1/mediadb/sum":
			_, _ = io.WriteString(w, `{"code":0}`)
		case "/v/api/v1/favorite/list":
			_, _ = io.WriteString(w, `{"code":0,"data":{"list":[{"tmdb_id":2101,"favorited":true}]}}`)
		case "/v/api/v1/play/list":
			_, _ = io.WriteString(w, `{"code":0,"data":{"list":[]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	setTestAuthX(t)
	client := NewFeiniuClient(FeiniuConfig{BaseURL: server.URL, Token: "tok"})
	result, err := SyncLibrary(ctx, env.newEngine(), client)
	if err != nil {
		t.Fatalf("SyncLibrary: %v", err)
	}
	if result.Watching != 0 {
		t.Fatalf("result.Watching = %d, want 0", result.Watching)
	}
	if got := env.state(t, 2101); got != registry.StateAvailable {
		t.Fatalf("state = %s, want Available", got)
	}
	user, found, err := env.aux.GetUserState(ctx, 2101)
	if err != nil || !found {
		t.Fatalf("GetUserState: found=%v err=%v", found, err)
	}
	if user.Favorited == nil || !*user.Favorited {
		t.Fatalf("favorited = %v, want true", user.Favorited)
	}
}

// A record for a title the registry does not know still writes user_state, but
// it does not fail the whole sync.
func TestSyncLibraryUnknownTitleIsSkipped(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v/api/v1/mediadb/sum":
			_, _ = io.WriteString(w, `{"code":0}`)
		case "/v/api/v1/favorite/list":
			_, _ = io.WriteString(w, `{"code":0,"data":[{"tmdb_id":999999,"favorited":true}]}`)
		case "/v/api/v1/play/list":
			_, _ = io.WriteString(w, `{"code":0,"data":{"list":[]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	setTestAuthX(t)
	client := NewFeiniuClient(FeiniuConfig{BaseURL: server.URL, Token: "tok"})
	result, err := SyncLibrary(ctx, env.newEngine(), client)
	if err != nil {
		t.Fatalf("SyncLibrary: %v", err)
	}
	if result.UserStates != 1 || result.Skipped != 1 {
		t.Fatalf("result = %+v, want user_states=1 skipped=1", result)
	}
	if !containsWarning(result.Warnings, "999999") {
		t.Fatalf("warnings = %v, want a notice about the unknown title", result.Warnings)
	}
}

// The decoder is the part most exposed to API drift, so it gets its own tests.
func TestDecodeWatchRecordsShapes(t *testing.T) {
	yes := true
	cases := []struct {
		name string
		body string
		want int
	}{
		{"data.list", `{"code":0,"data":{"list":[{"tmdb_id":1},{"tmdb_id":2}]}}`, 2},
		{"data array", `{"code":0,"data":[{"tmdb_id":1}]}`, 1},
		{"top-level list", `{"code":0,"list":[{"tmdb_id":1}]}`, 1},
		{"items", `{"code":0,"data":{"items":[{"tmdbId":1}]}}`, 1},
		{"single record", `{"code":0,"data":{"tmdb_id":1,"watched_to":2}}`, 1},
		{"empty", `{"code":0,"data":{}}`, 0},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			records, err := decodeWatchRecords([]byte(testCase.body), &yes)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if len(records) != testCase.want {
				t.Fatalf("records = %d, want %d", len(records), testCase.want)
			}
			if testCase.want > 0 && records[0].Favorited == nil {
				t.Fatal("default favorited was not applied")
			}
		})
	}

	if _, err := decodeWatchRecords([]byte(`{"code":5000,"msg":"invalid sign"}`), nil); err == nil {
		t.Fatal("a non-zero API code must be an error")
	}
}

func TestMergeWatchRecordsKeepsPlayProgress(t *testing.T) {
	merged := mergeWatchRecords(
		[]WatchRecord{{TMDBID: 1, Favorited: boolPtr(true)}},
		[]WatchRecord{{TMDBID: 1, WatchedTo: intPtr(5), LastSeen: int64Ptr(time.Now().Unix())}},
	)
	if len(merged) != 1 {
		t.Fatalf("merged = %d rows, want 1", len(merged))
	}
	if merged[0].Favorited == nil || !*merged[0].Favorited {
		t.Fatal("favorited was lost while merging")
	}
	if merged[0].WatchedTo == nil || *merged[0].WatchedTo != 5 {
		t.Fatal("watched_to was lost while merging")
	}
}

func requireFeiniuAuth(t *testing.T, r *http.Request, token string) {
	t.Helper()
	if got := r.Header.Get("authorization"); got != token {
		t.Errorf("authorization = %q, want %q", got, token)
	}
	if got := r.Header.Get("Cookie"); !strings.Contains(got, "Trim-MC-token="+token) {
		t.Errorf("Cookie = %q, want Trim-MC-token=%s", got, token)
	}
	if got := r.Header.Get("x-trim-client"); got != "web" {
		t.Errorf("x-trim-client = %q, want web", got)
	}
	if got := r.Header.Get("authx"); got == "" {
		t.Error("authx header is missing")
	}
}

func containsWarning(warnings []string, needle string) bool {
	for _, warning := range warnings {
		if strings.Contains(warning, needle) {
			return true
		}
	}
	return false
}
