package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

const (
	favoriteAccountFields = `"server_id":"screen","subject_id":"viewer",`
	emptyFavorites        = `{"code":0,"data":{` + favoriteAccountFields + `"total":0,"list":[]}}`
	nullFavorites         = `{"code":0,"data":{` + favoriteAccountFields + `"total":0,"list":null}}`
	firstFavorite         = `{"guid":"series","type":"TV","trim_id":"tt123","title":"Example","is_favorite":1}`
	showFavorites         = `{"code":0,"data":{` + favoriteAccountFields + `"total":1,"list":[` + firstFavorite + `]}}`
	noPlayback            = `{"code":0,"data":[]}`
)

func feiniuFavorites(t *testing.T, token, plays string, pages ...string) *FeiniuClient {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireFeiniuAuth(t, r, token)
		switch r.URL.Path {
		case "/v/api/v1/server/info", "/v/api/v1/user/info":
			w.WriteHeader(http.StatusNotFound)
		case "/v/api/v1/mediadb/sum":
			io.WriteString(w, `{"code":0,"data":{"favorite":1}}`)
		case "/v/api/v1/play/list":
			io.WriteString(w, plays)
		case "/v/api/v1/favorite/list":
			n := int(calls.Add(1))
			if n > len(pages) {
				t.Errorf("unexpected read %d", n)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if pages[n-1] == "unavailable" {
				http.Error(w, "private fixture body", http.StatusServiceUnavailable)
				return
			}
			io.WriteString(w, pages[n-1])
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(func() {
		server.Close()
		if n := int(calls.Load()); n != len(pages) {
			t.Errorf("read %d favorite responses, want %d", n, len(pages))
		}
	})
	return NewFeiniuClient(FeiniuConfig{BaseURL: server.URL, Token: token})
}

func followSeason(t *testing.T, env *testEnv, n int) {
	t.Helper()
	_, err := env.st.EnableFavoriteFollow(context.Background(), registry.FavoriteEnrollment{
		Account: registry.FavoriteAccount{ServerID: "screen", SubjectID: "viewer"},
		Policy:  registry.FavoritePolicy{Seasons: []int{n}, Kinds: []string{"bt"}},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSyncLibrarySeparatesProofAndPlayback(t *testing.T) {
	setTestAuthX(t)
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 123, registry.StateAvailable, "Example")
	env.seedEpisode(t, 123, 2, 1, "materialized")
	planner := &fixtureReports{}
	engine := env.newEngine(WithLandingReports(planner))
	run := func(client *FeiniuClient) *SyncResult {
		t.Helper()
		r, err := SyncLibrary(ctx, engine, client)
		if err != nil || !r.OK {
			t.Fatalf("sync=%+v %v", r, err)
		}
		return r
	}
	first := run(feiniuFavorites(t, "session-one", noPlayback, showFavorites))
	if first.Favorites != nil || first.UserStates != 1 {
		t.Fatalf("display=%+v", first)
	}
	if plans, err := env.st.ListSaveIntents(ctx, 123, true); err != nil || len(plans) != 0 {
		t.Fatalf("disabled follow=%+v %v", plans, err)
	}
	followSeason(t, env, 2)
	failed := run(feiniuFavorites(t, "session-one", noPlayback, favoriteListFixture))
	if failed.Favorites == nil || failed.Favorites.Reason != store.ErrFavoriteIdentity.Error() {
		t.Fatalf("accepted a list without identity: %+v", failed)
	}
	base := run(feiniuFavorites(t, "session-one", noPlayback, nullFavorites, emptyFavorites))
	if base.Favorites.Count != 0 || base.Favorites.Created != 0 {
		t.Fatalf("baseline=%+v", base.Favorites)
	}
	added := run(feiniuFavorites(t, "session-two", noPlayback, showFavorites))
	if added.Favorites.Created != 1 || added.Favorites.Count != 1 || added.Favorites.Version.Generation != base.Favorites.Version.Generation {
		t.Fatalf("token refresh=%+v", added.Favorites)
	}
	key := registry.EpisodeKey{MediaType: "tv", TMDBID: 123, Season: 2, Episode: 1}
	d, err := env.st.DecideEpisodeSave(ctx, key)
	if err != nil || !d.AllowsKind("bt") {
		t.Fatalf("grant=%+v %v", d, err)
	}
	play := `{"code":0,"data":[{"tv_title":"Example","season_number":1,"episode_number":3,"is_favorite":0,"watched_ts":1711111111}]}`
	failed = run(feiniuFavorites(t, "session-two", play, "unavailable"))
	if failed.Watching != 1 || failed.Favorites.Reason != store.ErrFavoriteUnavailable.Error() || failed.Skipped != 0 || len(planner.calls) != 0 {
		t.Fatalf("partial sync=%+v planner=%v", failed, planner.calls)
	}
	raw, err := json.Marshal(failed)
	if err != nil || strings.Contains(string(raw), "private fixture body") || strings.Contains(string(raw), "session-two") {
		t.Fatal("raw failure or token in diagnostic")
	}
	user, found, err := env.aux.GetUserState(ctx, 123)
	if err != nil || !found || user.Favorited == nil || !*user.Favorited || user.WatchedTo == nil || *user.WatchedTo != 3 {
		t.Fatalf("merged facts=%+v %v", user, err)
	}
	if d, err := env.st.DecideEpisodeSave(ctx, key); err != nil || d.AllowsKind("bt") || d.Reason != store.ErrFavoriteUnavailable.Error() {
		t.Fatalf("unexpected grant=%+v %v", d, err)
	}
	if err := env.aux.PutUserState(ctx, &registry.UserState{TMDBID: 123, Favorited: boolPtr(false)}); err != nil {
		t.Fatal(err)
	}
	for _, page := range []string{
		`{"code":0,"data":{}}`,
		`{"code":0,"data":{` + favoriteAccountFields + `"total":1,"list":[]}}`,
		strings.Replace(emptyFavorites, "viewer", "different", 1),
	} {
		if x := run(feiniuFavorites(t, "session-two", noPlayback, page)); x.Favorites.Reason == "" {
			t.Fatalf("accepted %s", page)
		}
		if yes, err := env.st.IsFavorited(ctx, 123); err != nil || !yes {
			t.Fatalf("unverified change lost favorite %v %v", yes, err)
		}
	}
	if r := run(feiniuFavorites(t, "session-two", noPlayback, nullFavorites, showFavorites)); r.Favorites.Reason != store.ErrFavoriteUnconfirmed.Error() {
		t.Fatalf("inconsistent empty=%+v", r)
	}
	if r := run(feiniuFavorites(t, "session-two", noPlayback, showFavorites)); r.Favorites.Created != 0 || r.Favorites.Reason != "" {
		t.Fatalf("recovery=%+v", r)
	}
	if r := run(NewFeiniuClient(FeiniuConfig{})); r.Favorites.Reason != store.ErrFavoriteIdentity.Error() {
		t.Fatalf("no token=%+v", r)
	}
	if r := run(feiniuFavorites(t, "session-three", noPlayback, nullFavorites, nullFavorites)); r.Favorites.Ended != 1 {
		t.Fatalf("empty=%+v", r.Favorites)
	}
	user, found, err = env.aux.GetUserState(ctx, 123)
	if err != nil || !found || user.Favorited == nil || *user.Favorited || user.WatchedTo == nil || *user.WatchedTo != 3 {
		t.Fatalf("clear lost progress=%+v %v", user, err)
	}
	if jobs, err := env.st.ListJobs(ctx, store.JobFilter{}); err != nil || len(jobs) != 0 {
		t.Fatalf("sync planned jobs=%+v %v", jobs, err)
	}
}

func TestFeiniuFavoriteSnapshotRequiresCompletePages(t *testing.T) {
	setTestAuthX(t)
	first := `{"code":200,"data":{` + favoriteAccountFields + `"total":2,"page":1,"page_size":1,"has_more":true,"list":[` + firstFavorite + `]}}`
	last := `{"code":0,"data":{` + favoriteAccountFields + `"total":2,"page":2,"page_size":1,"has_more":false,"list":[{"guid":"other","type":"TV","trim_id":null}]}}`
	ctx := context.Background()
	got, err := feiniuFavorites(t, "session", noPlayback, first, last).FetchFavoriteSnapshot(ctx)
	if err != nil || !got.Complete || got.Total != 2 || len(got.Entries) != 2 || got.Entries[0].TMDBID != 123 || got.Entries[1].TMDBID != 0 {
		t.Fatalf("snapshot=%+v %v", got, err)
	}
	for _, tc := range []struct {
		name  string
		pages []string
		want  error
	}{
		{"login", []string{strings.Replace(showFavorites, `"code":0`, `"code":401`, 1)}, store.ErrFavoriteIncomplete},
		{"missing code", []string{strings.Replace(showFavorites, `"code":0,`, "", 1)}, store.ErrFavoriteIncomplete},
		{"absent array", []string{strings.Replace(emptyFavorites, `,"list":[]`, "", 1)}, store.ErrFavoriteIncomplete},
		{"nonempty null", []string{strings.Replace(nullFavorites, `"total":0`, `"total":1`, 1)}, store.ErrFavoriteIncomplete},
		{"empty but more pages", []string{strings.Replace(nullFavorites, `"total":0`, `"total":0,"has_more":true`, 1)}, store.ErrFavoriteIncomplete},
		{"movie as TV", []string{strings.Replace(showFavorites, "tt123", "tm123", 1)}, store.ErrFavoriteIncomplete},
		{"ambiguous shape", []string{strings.Replace(emptyFavorites, `"list":[]`, `"list":[],"items":[{}]`, 1)}, store.ErrFavoriteIncomplete},
		{"outer paging", []string{strings.Replace(emptyFavorites, `"code":0`, `"code":0,"has_more":true`, 1)}, store.ErrFavoriteIncomplete},
		{"extra envelope", []string{emptyFavorites + showFavorites}, store.ErrFavoriteIncomplete},
		{"missing id", []string{strings.Replace(showFavorites, `"guid":"series",`, "", 1)}, store.ErrFavoriteIncomplete},
		{"invalid flag", []string{strings.Replace(showFavorites, `"is_favorite":1`, `"is_favorite":false`, 1)}, store.ErrFavoriteIncomplete},
		{"conflicting flags", []string{strings.Replace(showFavorites, `"is_favorite":1`, `"is_favorite":1,"favorite":false`, 1)}, store.ErrFavoriteIncomplete},
		{"malformed id", []string{strings.Replace(showFavorites, "tt123", "tt-1", 1)}, store.ErrFavoriteIncomplete},
		{"inconsistent ids", []string{strings.Replace(showFavorites, `"trim_id"`, `"tmdb_id":44,"trim_id"`, 1)}, store.ErrFavoriteIncomplete},
		{"unknown pagination", []string{strings.Replace(showFavorites, `"total":1`, `"total":2`, 1)}, store.ErrFavoriteIncomplete},
		{"repeated page", []string{first, first}, store.ErrFavoriteIncomplete},
		{"duplicate id", []string{first, strings.Replace(last, "other", "series", 1)}, store.ErrFavoriteIncomplete},
		{"server changes", []string{first, strings.Replace(last, "screen", "different", 1)}, store.ErrFavoriteIdentity},
		{"account changes", []string{first, strings.Replace(last, "viewer", "different", 1)}, store.ErrFavoriteIdentity},
		{"missing page", []string{first, strings.Replace(last, `"page":2`, `"page":3`, 1)}, store.ErrFavoriteIncomplete},
		{"missing end", []string{first, strings.Replace(last, "false", "true", 1)}, store.ErrFavoriteIncomplete},
		{"second page fails", []string{first, "unavailable"}, store.ErrFavoriteUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap, err := feiniuFavorites(t, "session", noPlayback, tc.pages...).FetchFavoriteSnapshot(ctx)
			if !errors.Is(err, tc.want) || snap.Complete || len(snap.Entries) > 0 {
				t.Fatalf("snapshot=%+v %v", snap, err)
			}
		})
	}
}

func TestFavoriteMovieAndTV(t *testing.T) {
	setTestAuthX(t)
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 123, registry.StateAvailable, "Example")
	env.seedEpisode(t, 123, 1, 1, "materialized")
	followSeason(t, env, 1)
	const film = `{"guid":"film","type":"Movie","trim_id":"tm456","title":"Sample Film"}`
	const movie = `{"code":0,"data":{` + favoriteAccountFields + `"total":1,"list":[` + film + `]}}`
	const mixed = `{"code":0,"data":{` + favoriteAccountFields + `"total":2,"list":[` + film + `,` + firstFavorite + `]}}`
	one, err := feiniuFavorites(t, "session", noPlayback, movie).FetchFavoriteSnapshot(ctx)
	if err != nil || !one.Complete || len(one.Entries) != 1 || one.Entries[0].MediaType != "movie" || one.Entries[0].TMDBID != 456 {
		t.Fatalf("movie=%+v err=%v", one, err)
	}
	engine := env.newEngine()
	if got, err := SyncLibrary(ctx, engine, feiniuFavorites(t, "session", noPlayback, movie)); err != nil || !got.FavoritesRead || got.Favorites.Created != 0 {
		t.Fatalf("movie baseline=%+v err=%v", got, err)
	}
	got, err := SyncLibrary(ctx, engine, feiniuFavorites(t, "session", noPlayback, mixed))
	if err != nil || !got.FavoritesRead || got.Favorites.Count != 2 || got.Favorites.Created != 1 {
		t.Fatalf("mixed favorites=%+v err=%v", got, err)
	}
	if plans, err := env.st.ListSaveIntents(ctx, 123, true); err != nil || len(plans) != 1 {
		t.Fatalf("TV plans=%+v err=%v", plans, err)
	}
}

func TestSyncLibraryPlaybackSurvivesFavoriteIDCollision(t *testing.T) {
	setTestAuthX(t)
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	title := &registry.Title{TMDBID: 123, NameZH: stringPtr("示例电影"), MediaType: "movie", State: registry.StateAvailable}
	if err := env.st.CreateTitle(ctx, title); err != nil {
		t.Fatal(err)
	}
	env.putUserState(t, 123, boolPtr(true), intPtr(1), int64Ptr(12345))
	const play = `{"code":0,"data":[{"guid":"play","title":"示例电影","watched_to":4,"watched_ts":12346}]}`
	report, err := SyncLibrary(ctx, env.newEngine(), feiniuFavorites(t, "session", play, showFavorites))
	if err != nil || !report.FavoritesRead || !report.PlaybackRead || report.Watching != 1 {
		t.Fatalf("sync=%+v err=%v", report, err)
	}
	state, found, err := env.aux.GetUserState(ctx, 123)
	if err != nil || !found || state.Favorited == nil || *state.Favorited ||
		state.WatchedTo == nil || *state.WatchedTo != 4 || state.LastSeen == nil || *state.LastSeen != 12346 {
		t.Fatalf("movie progress=%+v err=%v", state, err)
	}
}

func TestSyncLibraryWithoutFollowReconcilesRemovals(t *testing.T) {
	setTestAuthX(t)
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	engine := env.newEngine()
	env.seedTitle(t, 123, registry.StateMatched, "Series")
	env.putUserState(t, 456, boolPtr(true), intPtr(4), int64Ptr(12345))
	sync := func(page string) {
		t.Helper()
		result, err := SyncLibrary(ctx, engine, feiniuFavorites(t, "session", noPlayback, page))
		if err != nil || !result.OK || result.Favorites != nil {
			t.Fatalf("sync=%+v err=%v", result, err)
		}
	}
	check := func(id int64, want bool) {
		t.Helper()
		state, found, err := env.aux.GetUserState(ctx, id)
		if err != nil || !found || state.Favorited == nil || *state.Favorited != want {
			t.Fatalf("id=%d expected favorite=%v, got %+v %v", id, want, state, err)
		}
		if id == 456 && (state.WatchedTo == nil || *state.WatchedTo != 4 || state.LastSeen == nil || *state.LastSeen != 12345) {
			t.Fatalf("lost playback progress %+v", state)
		}
	}
	for _, page := range []string{
		"unavailable", `{"code":0,"data":{"total":0}}`,
		`{"code":0,"data":{"total":1,"list":null}}`,
		`{"code":0,"data":{"total":0,"list":[],"has_more":true}}`,
		strings.Replace(showFavorites, `"total":1`, `"total":2`, 1),
		strings.Replace(showFavorites, "tt123", "tt-invalid", 1),
	} {
		sync(page)
		check(456, true)
	}
	sync(showFavorites)
	check(456, false)
	check(123, true)
	sync(`{"code":0,"total":1,"list":[{"guid":"film","trim_id":"tm123"}]}`)
	check(123, false)
	sync(showFavorites)
	check(123, true)
	sync(`{"code":0,"data":{"total":0,"list":null}}`)
	check(123, false)
	check(456, false)
}

func TestFeiniuFavoriteErrorsHideEndpointAndBody(t *testing.T) {
	setTestAuthX(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"code":401,"msg":"private fixture message"}`)
	}))
	defer server.Close()
	client := NewFeiniuClient(FeiniuConfig{BaseURL: server.URL, Token: "session"})
	for _, phase := range []string{"body", "transport"} {
		if phase == "transport" {
			server.Close()
		}
		r, err := client.FetchUserState(context.Background())
		if err == nil || len(r.Warnings) == 0 {
			t.Fatalf("expected %s error", phase)
		}
		diagnostics := err.Error() + strings.Join(r.Warnings, " ")
		if strings.Contains(diagnostics, "private fixture message") || strings.Contains(diagnostics, server.URL) {
			t.Fatalf("exposed %s in diagnostics", phase)
		}
	}
}

func TestFavoriteSnapshotWithSeparateAuthenticatedIdentity(t *testing.T) {
	setTestAuthX(t)
	for _, tc := range []struct {
		name, server, user string
		ok                 bool
	}{
		{"stable", "screen", "viewer", true},
		{"different user", "screen", "other", false},
		{"different server", "elsewhere", "viewer", false},
		{"missing user", "screen", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lists atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requireFeiniuAuth(t, r, "viewer-session")
				var id string
				switch r.URL.Path {
				case "/v/api/v1/favorite/list":
					if lists.Add(1) == 1 {
						io.WriteString(w, `{"code":0,"data":{"total":0,"list":[]}}`)
					} else {
						io.WriteString(w, favoriteListFixture)
					}
					return
				case "/v/api/v1/server/info":
					id = "screen"
					if lists.Load() > 1 {
						id = tc.server
					}
				case "/v/api/v1/user/info":
					id = "viewer"
					if lists.Load() > 1 {
						id = tc.user
					}
				default:
					t.Errorf("unexpected path %q", r.URL.Path)
				}
				if r.Method != http.MethodGet {
					t.Error("identity read must use GET")
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"guid": id, "name": "display only"}})
			}))
			defer server.Close()
			client := NewFeiniuClient(FeiniuConfig{BaseURL: server.URL, Token: "viewer-session"})
			snap, err := client.FetchFavoriteSnapshot(context.Background())
			if tc.ok {
				if err != nil || !snap.Complete || snap.Account.SubjectID != tc.user || snap.Account.ServerID != tc.server || len(snap.Entries) != 1 || snap.Entries[0].TMDBID != 900001 {
					t.Fatalf("snapshot=%+v err=%v", snap, err)
				}
			} else if !errors.Is(err, store.ErrFavoriteIdentity) || snap.Complete || len(snap.Entries) != 0 {
				t.Fatalf("cross-account snapshot=%+v err=%v", snap, err)
			}
		})
	}
}
