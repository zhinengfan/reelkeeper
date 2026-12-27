package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/panel"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

const matchSeries = `{"guid":"private-guid-series","type":"TV","title":"星港来信"}`

type matchLibrary struct {
	source v3Run
	reads  atomic.Int32
	read   store.FavoriteReader
}

func matchFixture(t *testing.T) (*setupApplication, *store.Store, *wiringEnv, *matchLibrary) {
	t.Helper()
	a, st, env := agentFixture(t)
	lib := &matchLibrary{}
	lib.source.feed()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != v3Token {
			t.Error("missing library authorization")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v/api/v1/mediadb/sum":
			io.WriteString(w, `{"code":0,"data":{"favorite":1}}`)
		case "/v/api/v1/play/list":
			io.WriteString(w, `{"code":0,"data":[]}`)
		case "/v/api/v1/favorite/list":
			lib.reads.Add(1)
			io.WriteString(w, lib.source.favorites.Load().(string))
		default:
			t.Error("unexpected library request")
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	applySetup(t, a, changeSetup(t, a, "enable", setup.Draft{
		Library: &setup.Library{Base: server.URL, Sync: true, Token: v3Token, Salt: "fixture-salt", Key: setup.Key{APIKey: "fixture-key"}},
		Saving:  &setup.Saving{Follow: true, Kinds: []string{"bt"}, Preferred: "2160p", Minimum: "1080p", Seasons: []int{2}},
	}))
	doc, err := config.LoadSources(filepath.Join(a.dir, rules.SourcesFile))
	if err != nil {
		t.Fatal(err)
	}
	lib.read = func(ctx context.Context) (registry.FavoriteSnapshot, error) {
		return readAccount(ctx, &setup.Plan{Sources: doc, Vault: config.Credentials{DataDir: a.dir}})
	}
	a.saves.active = st
	if r, err := st.ReconcileFavorites(context.Background(), lib.read); err != nil || r.Count != 0 {
		t.Fatal("could not establish the empty baseline", err)
	}
	lib.source.feed(matchSeries)
	if r, err := st.ReconcileFavorites(context.Background(), lib.read); err != nil || r.Pending != 1 || r.Created != 0 {
		t.Fatal("new favorite did not wait for a match", err)
	}
	return a, st, env, lib
}

func previewMatch(t *testing.T, a *setupApplication, tmdbID int64) (panel.Change[setup.Draft], *favoriteMatchView) {
	t.Helper()
	s := adminStatus(t, a)
	if s.Favorites == nil || len(s.Favorites.Pending) != 1 || !s.Favorites.Pending[0].CanMatch {
		t.Fatal("expected one manual match candidate")
	}
	m := &setup.FavoriteMatch{ID: s.Favorites.Pending[0].ID, TMDBID: tmdbID}
	c := panel.Change[setup.Draft]{RequestID: "match-series", BaseRevision: s.Revision, Draft: &setup.Draft{Match: m}}
	files := registrySnapshot(t, a.dir)
	raw, err := a.AdminPreview(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(files, registrySnapshot(t, a.dir)) {
		t.Fatal("preview wrote setup or registry files")
	}
	r := raw.(setupReport)
	if r.Applied || r.Reason != "" || r.Favorites == nil || r.Favorites.Match == nil || r.Favorites.Match.Confirm == "" {
		t.Fatal("expected a read-only match preview")
	}
	m.Confirm = r.Favorites.Match.Confirm
	return c, r.Favorites.Match
}

func TestAdminFavoriteMatchRequiresSeparateTakeover(t *testing.T) {
	ctx := context.Background()
	a, st, _, _ := estimateFixture(t, nil)
	applySetup(t, a, changeSetup(t, a, "take-known", setup.Draft{Takeover: adminStatus(t, a).Favorites.Takeover}))
	if _, err := st.ReconcileFavorites(ctx, estimateFeed); err != nil {
		t.Fatal(err)
	}
	if v := adminStatus(t, a).Favorites; v.Ignored != 1 || v.Takeover != "" {
		t.Fatal("takeover authorized an unknown work or offered an empty takeover")
	}
	c, preview := previewMatch(t, a, 51)
	if preview.Authorized || preview.Action != "none" || len(preview.Seasons) != 0 || preview.Reason != "favorite_takeover_required" {
		t.Fatal("matching an old favorite offered a new grant")
	}
	applySetup(t, a, c)
	if yes, err := st.IsFavorited(ctx, 51); err != nil || !yes {
		t.Fatal("matching did not update the library", err)
	}
	if r, err := st.ReconcileFavorites(ctx, estimateFeed); err != nil || r.Created != 0 {
		t.Fatal("a routine poll authorized an ignored member", err)
	}
	intents, err := st.ListSaveIntents(ctx, 51, true)
	if err != nil || len(intents) != 1 || intents[0].Mode != registry.SaveModeOn {
		t.Fatal("matching changed the manual decision or started following", err)
	}
	v := adminStatus(t, a).Favorites
	if len(v.Pending) != 0 || len(v.Plans) != 1 || v.Plans[0].TMDBID != 51 || v.Takeover == "" {
		t.Fatal("matched old favorite was not offered for a separate takeover")
	}
	applySetup(t, a, changeSetup(t, a, "take-matched", setup.Draft{Takeover: v.Takeover}))
	if got, err := st.ListSaveIntents(ctx, 51, true); err != nil || len(got) != 2 || got[1].Mode != registry.SaveModeFollowFavorite {
		t.Fatal("explicit takeover did not create a follow plan", err)
	}
}

func TestAdminFavoriteMatchEligibilityAndPrivacy(t *testing.T) {
	ctx := context.Background()
	a, st, _, lib := matchFixture(t)
	seedManualTitle(t, st, 53, "星港来信", "Letters", 2025)
	seedManualTitle(t, st, 54, "https://hidden.example/asset", "", 2026)
	seedManualTitle(t, st, 55, "private-guid-series", "", 2026)
	for _, title := range []registry.Title{
		{TMDBID: -3, MediaType: "tv", State: registry.StateDiscovered},
		{TMDBID: 99, MediaType: "movie", State: registry.StateWatching},
	} {
		if err := st.CreateTitle(ctx, &title); err != nil {
			t.Fatal(err)
		}
	}
	lib.source.feed(matchSeries,
		`{"guid":"private-guid-film","title":"Cookie: test-value","type":"movie"}`,
		`{"guid":"private-guid-key","title":"API key test-value","type":"movie"}`,
		`{"guid":"private-guid-explicit","type":"tv","tmdb_id":991,"title":"https://hidden.example/path"}`,
		`{"guid":"private-guid-trim","type":"tv","trim_id":"tt992","title":"viewer"}`,
		`{"guid":"private-guid-other","type":"sensitive-kind","title":"private-guid-other"}`,
		`{"guid":"private-guid-registered","type":"tv","tmdb_id":52}`)
	if _, err := st.ReconcileFavorites(ctx, lib.read); err != nil {
		t.Fatal(err)
	}
	calls := lib.reads.Load()
	status := adminStatus(t, a)
	v := status.Favorites
	if v == nil || v.Ignored != 0 || v.Unmatched != 6 || len(v.Pending) != 6 || len(v.Targets) != 5 || v.Takeover != "" {
		t.Fatal("missing pending entries or unexpected registered targets")
	}
	body, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"private-guid", "library", "viewer", "://", "hidden.example", "Cookie", "test-value", "sensitive-kind", "fixture-key", v3Token} {
		if strings.Contains(string(body), private) {
			t.Fatal("private data in favorite status")
		}
	}
	if !slices.Contains(v.Targets, favoriteTarget{TMDBID: 53, Title: "星港来信", Year: 2025}) {
		t.Fatal("registered TV name or year missing")
	}
	for _, target := range v.Targets {
		if target.TMDBID < 51 || target.TMDBID > 55 {
			t.Fatal("movie or unresolved title offered as a target")
		}
	}
	seen := make(map[string]bool)
	var choice string
	for _, m := range v.Pending {
		if !m.Authorized || m.ID == "" || seen[m.ID] {
			t.Fatal("missing authorization or ambiguous opaque ID")
		}
		seen[m.ID] = true
		if m.Title == "星港来信" {
			if !m.CanMatch || m.TMDBID != 0 || m.MediaType != "tv" || m.Reason != "favorite_unmatched" {
				t.Fatal("GUID-only television favorite cannot be matched")
			}
			choice = m.ID
			continue
		}
		if m.CanMatch || m.MediaType == "tv" && (m.TMDBID != 991 && m.TMDBID != 992 || m.Reason != "favorite_unregistered") {
			t.Fatal("explicit identity or unsupported media offered for rebinding")
		}
		d := setup.Draft{Match: &setup.FavoriteMatch{ID: m.ID, TMDBID: 53}}
		if _, err := a.AdminPreview(ctx, changeSetup(t, a, "rebind", d)); !errors.Is(err, panel.ErrConflict) {
			t.Fatal("non-matchable entry reached confirmation", err)
		}
	}
	if choice == "" {
		t.Fatal("no readable source title")
	}
	for _, id := range []int64{99, 999} {
		d := setup.Draft{Match: &setup.FavoriteMatch{ID: choice, TMDBID: id}}
		if _, err := a.AdminPreview(ctx, changeSetup(t, a, "invalid-target", d)); !errors.Is(err, panel.ErrConflict) {
			t.Fatal("accepted a movie or unregistered target", err)
		}
	}
	if lib.reads.Load() != calls {
		t.Fatal("preview contacted the library")
	}
}

func TestAdminFavoriteMatchProofAndReplay(t *testing.T) {
	ctx := context.Background()
	a, st, env, lib := matchFixture(t)
	media := registrySnapshot(t, env.mediaRoot)
	calls := lib.reads.Load()
	p, q := env.counts()
	c, preview := previewMatch(t, a, 52)
	if !preview.Authorized || preview.Action != "create" || !slices.Equal(preview.Seasons, []int{2}) || preview.TMDBID != 52 || preview.Reason != "" {
		t.Fatal("incorrect follow plan")
	}
	if !reflect.DeepEqual(media, registrySnapshot(t, env.mediaRoot)) {
		t.Fatal("preview wrote media files")
	}
	if lib.reads.Load() != calls {
		t.Fatal("preview contacted the library")
	}
	for range 3 {
		if _, err := st.ReconcileFavorites(ctx, lib.read); err != nil {
			t.Fatal(err)
		}
		if same, _ := previewMatch(t, a, 52); !reflect.DeepEqual(c, same) {
			t.Fatal("identical poll expired the review")
		}
	}
	before := lib.reads.Load()
	first := applySetup(t, a, c)
	if repeated := applySetup(t, a, c); !reflect.DeepEqual(first, repeated) || lib.reads.Load() != before+1 {
		t.Fatal("initial apply did not recheck the account once or retry repeated the operation")
	}
	c.Draft.Match.TMDBID = 51
	if _, err := a.AdminApply(ctx, c); !errors.Is(err, panel.ErrConflict) {
		t.Fatal("request ID reused for a different binding", err)
	}
	if r, err := st.ReconcileFavorites(ctx, lib.read); err != nil || r.Pending != 0 || r.Created != 0 {
		t.Fatal("binding did not survive a refresh", err)
	}
	if v := adminStatus(t, a).Favorites; v.Unmatched != 0 || len(v.Pending)+len(v.Targets) != 0 {
		t.Fatal("completed binding still offered")
	}
	intents, err := st.ListSaveIntents(ctx, 52, true)
	if err != nil || len(intents) != 1 || intents[0].Mode != registry.SaveModeFollowFavorite || !slices.Equal(intents[0].AllowedSeasons, []int{2}) {
		t.Fatal("expected exactly the reviewed follow intent", err)
	}
	if jobs, err := st.ListJobs(ctx, store.JobFilter{}); err != nil || len(jobs) != 0 {
		t.Fatal("binding created a download job", err)
	}
	if gotP, gotQ := env.counts(); gotP != p || !reflect.DeepEqual(gotQ, q) {
		t.Fatal("matching contacted a search service or downloader")
	}
}

func TestAdminFavoriteMatchRechecksLiveCollection(t *testing.T) {
	ctx := context.Background()
	for _, change := range []string{"another account", "removed", "same GUID renamed", "ID supplied", "other entry added", "missing page"} {
		t.Run(change, func(t *testing.T) {
			a, st, _, lib := matchFixture(t)
			c, _ := previewMatch(t, a, 52)
			body := lib.source.favorites.Load().(string)
			switch change {
			case "another account":
				lib.source.favorites.Store(strings.Replace(body, "viewer", "different", 1))
			case "removed":
				lib.source.feed()
			case "same GUID renamed":
				lib.source.feed(strings.Replace(matchSeries, "星港来信", "另一部剧", 1))
			case "ID supplied":
				lib.source.feed(strings.Replace(matchSeries, `"type":`, `"tmdb_id":52,"type":`, 1))
			case "other entry added":
				lib.source.feed(matchSeries, `{"guid":"extra","type":"TV"}`)
			case "missing page":
				lib.source.favorites.Store(strings.Replace(body, `"total":1`, `"total":2`, 1))
			}
			before := lib.reads.Load()
			raw, err := a.AdminApply(ctx, c)
			if err != nil || raw.(setupReport).Applied || raw.(setupReport).Reason != "favorite_review_required" || lib.reads.Load() <= before {
				t.Fatal("did not reject a changed collection", err)
			}
			if yes, err := st.IsFavorited(ctx, 52); err != nil || yes {
				t.Fatal("stale confirmation wrote a binding", err)
			}
			if plans, err := st.ListSaveIntents(ctx, 52, true); err != nil || len(plans) != 0 {
				t.Fatal("stale confirmation granted a plan", err)
			}
		})
	}
}

func TestAdminFavoriteMatchRejectsStaleReviewBeforeNetwork(t *testing.T) {
	ctx := context.Background()
	for _, change := range []string{"disabled", "missing proof", "outage", "re-added", "new season", "manual override"} {
		t.Run(change, func(t *testing.T) {
			a, st, _, lib := matchFixture(t)
			c, _ := previewMatch(t, a, 52)
			var err error
			switch change {
			case "disabled":
				applySetup(t, a, changeSetup(t, a, "off", setup.Draft{Saving: &setup.Saving{}}))
				c.BaseRevision = adminStatus(t, a).Revision
			case "missing proof":
				a.saves.active = nil
			case "outage":
				if _, err = st.ReconcileFavorites(ctx, nil); !errors.Is(err, store.ErrFavoriteUnavailable) {
					t.Fatal(err)
				}
				_, err = st.ReconcileFavorites(ctx, lib.read)
			case "re-added":
				lib.source.feed()
				if _, err = st.ReconcileFavorites(ctx, lib.read); err != nil {
					t.Fatal(err)
				}
				lib.source.feed(matchSeries)
				_, err = st.ReconcileFavorites(ctx, lib.read)
			case "new season":
				err = st.UpsertEpisode(ctx, &registry.Episode{TMDBID: 52, Season: 3, Episode: 1})
			case "manual override":
				_, err = st.CreateSaveOff(ctx, registry.SaveIntentKey{TMDBID: 52, MediaType: "tv", Scope: registry.SaveScopeTitle})
			}
			if err != nil {
				t.Fatal(err)
			}
			before := lib.reads.Load()
			if _, err = a.AdminApply(ctx, c); !errors.Is(err, panel.ErrConflict) || lib.reads.Load() != before {
				t.Fatal("obsolete review reached the library", err)
			}
			if yes, err := st.IsFavorited(ctx, 52); err != nil || yes {
				t.Fatal("stale review wrote a binding", err)
			}
		})
	}
}

func TestAdminFavoriteMatchRechecksConfigurationDuringRead(t *testing.T) {
	var path atomic.Value
	a, st, _, _ := estimateFixture(t, func(_ *store.Store) {
		if err := os.WriteFile(path.Load().(string), []byte("download: {auto: false}\n"), 0600); err != nil {
			t.Error(err)
		}
	})
	path.Store(filepath.Join(a.dir, rules.RulesFile))
	c, _ := previewMatch(t, a, 51)
	ctx := context.Background()
	raw, err := a.AdminApply(ctx, c)
	if err != nil || raw.(setupReport).Applied || raw.(setupReport).Reason != "favorite_review_required" {
		t.Fatal("configuration changed during the account check", err)
	}
	if yes, err := st.IsFavorited(ctx, 51); err != nil || yes {
		t.Fatal("bound a favorite after configuration changed", err)
	}
}
