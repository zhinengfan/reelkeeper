package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/fntv"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestFollowFromEmptyLibrary(t *testing.T) {
	ctx := context.Background()
	app, st, _ := agentFixture(t)
	const empty = `{"code":0,"msg":"","data":{"total":0,"list":null}}`
	var favorites atomic.Value
	favorites.Store(empty)
	tv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v/api/v1/server/info":
			fmt.Fprint(w, `{"code":0,"data":{"guid":"screen"}}`)
		case "/v/api/v1/user/info":
			fmt.Fprint(w, `{"code":0,"data":{"guid":"viewer"}}`)
		case "/v/api/v1/favorite/list":
			fmt.Fprint(w, favorites.Load())
		case "/v/api/v1/mediadb/sum", "/v/api/v1/play/list":
			fmt.Fprint(w, `{"code":0,"data":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer tv.Close()
	t.Setenv(fntv.BaseEnv, tv.URL)
	applySetup(t, app, changeSetup(t, app, "enable", setup.Draft{
		Library: &setup.Library{Base: tv.URL, Sync: true, Token: "fixture-session", Salt: "fixture-salt", Key: setup.Key{APIKey: "fixture-key"}},
		Saving:  &setup.Saving{Follow: true, Kinds: []string{"bt"}, Preferred: "1080p", Minimum: "1080p", Seasons: []int{2}},
	}))
	sync := func(count int, want bool) {
		t.Helper()
		out, err := runCLI(t, "library", "sync", "--config", app.dir, "--json")
		var report lifecycle.SyncResult
		if err != nil || json.Unmarshal([]byte(out), &report) != nil || !report.FavoritesRead || report.Favorites == nil || report.Favorites.Count != count {
			t.Fatalf("sync count=%d report=%+v err=%v", count, report.Favorites, err)
		}
		fav, err := st.IsFavorited(ctx, 52)
		if err != nil || fav != want {
			t.Fatalf("favorite=%v, want %v, err=%v", fav, want, err)
		}
		plans, err := st.ListSaveIntents(ctx, 52, false)
		if err != nil || (len(plans) == 1) != want || len(plans) > 1 {
			t.Fatalf("plans=%+v, want active=%v err=%v", plans, want, err)
		}
	}
	sync(0, false)
	favorites.Store(`{"code":0,"data":{"total":1,"list":[{"guid":"film","type":"Movie","trim_id":"tm52"}]}}`)
	sync(1, false)
	favorites.Store(`{"code":0,"data":{"total":2,"list":[{"guid":"film","type":"Movie","trim_id":"tm52"},{"guid":"series","type":"TV","trim_id":"tt52"}]}}`)
	sync(2, true)
	favorites.Store(empty)
	sync(0, false)
	plans, err := st.ListSaveIntents(ctx, 52, true)
	if err != nil || len(plans) != 1 || plans[0].EndReason != "favorite_removed" {
		t.Fatalf("history=%+v err=%v", plans, err)
	}
}

func TestFollowLoginChange(t *testing.T) {
	ctx := context.Background()
	app, st, _ := agentFixture(t)
	var reads atomic.Int32
	var changed, reversed atomic.Bool
	tv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		if r.URL.Path != "/v/api/v1/favorite/list" {
			http.NotFound(w, r)
			return
		}
		user := map[string]string{"first": "viewer", "renewed": "viewer", "other": "second", "changed": "third"}[r.Header.Get("Authorization")]
		if user == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		entry := "unmatched"
		if changed.Load() {
			entry = "new-entry"
		}
		first := `{"guid":"old","type":"TV","tmdb_id":52}`
		second := fmt.Sprintf(`{"guid":%q,"type":"TV"}`, entry)
		if reversed.Load() {
			first, second = second, first
		}
		fmt.Fprintf(w, `{"code":0,"data":{"server_id":"screen","subject_id":%q,"total":2,"list":[%s,%s]}}`, user, first, second)
	}))
	defer tv.Close()
	t.Setenv(fntv.BaseEnv, tv.URL)
	applySetup(t, app, changeSetup(t, app, "follow", setup.Draft{
		Library: &setup.Library{Base: tv.URL, Sync: true, Token: "first", Salt: "fixture-salt", Key: setup.Key{APIKey: "fixture-key"}},
		Saving:  &setup.Saving{Follow: true, Kinds: []string{"bt"}, Seasons: []int{2}, FutureSeasons: true, Preferred: "2160p", Minimum: "1080p"},
	}))
	app.saves.active = st
	if _, err := st.ReconcileFavorites(ctx, estimateFeed); err != nil {
		t.Fatal(err)
	}
	applySetup(t, app, changeSetup(t, app, "takeover", setup.Draft{Takeover: adminStatus(t, app).Favorites.Takeover}))
	if _, err := st.ReconcileFavorites(ctx, estimateFeed); err != nil {
		t.Fatal(err)
	}
	status := func() registry.FavoriteSync {
		t.Helper()
		v, err := st.FavoriteStatus(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	document := func() *config.Sources {
		t.Helper()
		s, err := config.LoadSources(filepath.Join(app.dir, rules.SourcesFile))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	login := func(value string) setup.Draft {
		return setup.Draft{Library: &setup.Library{Base: tv.URL, Sync: true, Token: value}}
	}
	old := status()
	ref := document().Automation.FavoriteRef
	plans, err := st.ListSaveIntents(ctx, 52, true)
	if err != nil || len(plans) != 1 {
		t.Fatal("missing original plan", err)
	}
	job, err := st.CreateJob(ctx, registry.DownloadJob{
		TMDBID: 52, MediaType: "tv", Season: intPtrCLI(2), Episode: intPtrCLI(1), TargetQuality: "2160p",
		Authorization: registry.JobAuthorizationIntent, IntentID: &plans[0].ID, IntentRevision: &plans[0].Revision,
	})
	if err != nil {
		t.Fatal(err)
	}
	start := reads.Load()
	renew := changeSetup(t, app, "renew", login("renewed"))
	preview, err := app.AdminPreview(ctx, renew)
	if err != nil || preview.(setupReport).FollowChange != "check_account" || reads.Load() == start {
		t.Fatal("login preview did not check the enrolled account", err)
	}
	start = reads.Load()
	applySetup(t, app, renew)
	if reads.Load() == start || status().Generation != old.Generation || document().Automation.FavoriteRef != ref {
		t.Fatal("credential refresh replaced the enrollment")
	}
	if grant, err := st.CheckJobSaveGrant(ctx, job, "bt"); err != nil || !grant.AllowsKind("bt") {
		t.Fatal("same account lost its original grant", err)
	}

	for value, reason := range map[string]string{"invalid": "favorite_unavailable", "other": "review_account"} {
		c := changeSetup(t, app, value, login(value))
		raw, err := app.AdminApply(ctx, c)
		if err != nil || raw.(setupReport).Applied || raw.(setupReport).Reason != reason || adminStatus(t, app).Revision != c.BaseRevision {
			t.Fatal("unverified or unconfirmed credentials replaced the original login", err)
		}
	}
	change := changeSetup(t, app, "switch", login("other"))
	preview, err = app.AdminPreview(ctx, change)
	if err != nil || preview.(setupReport).FollowChange != "switch_account" {
		t.Fatal("missing account switch preview", err)
	}
	report := preview.(setupReport)
	if report.AccountReview == "" || report.Favorites == nil || report.Favorites.Count != 2 || status().Generation != old.Generation {
		t.Fatal("preview changed the enrollment or omitted the new baseline")
	}
	body, err := json.Marshal(report)
	if err != nil || strings.Contains(string(body), `"second"`) || strings.Contains(string(body), `"other"`) || strings.Contains(string(body), `:"unmatched"`) {
		t.Fatal("account preview exposed private fields")
	}
	change.Draft.ConfirmAccount = report.AccountReview
	rejectStale := func() {
		t.Helper()
		raw, err := app.AdminApply(ctx, change)
		if err != nil || raw.(setupReport).Applied || raw.(setupReport).Reason != "review_account" ||
			adminStatus(t, app).Revision != change.BaseRevision || status().Generation != old.Generation {
			t.Fatal("applied a different account or baseline than the one reviewed", err)
		}
	}
	change.Draft.Library.Token = "changed"
	rejectStale()
	change.Draft.Library.Token = "other"
	changed.Store(true)
	rejectStale()
	changed.Store(false)
	change.Draft.Saving = adminStatus(t, app).Draft.Saving
	change.Draft.Saving.Seasons = []int{1, 2}
	rejectStale()
	change.Draft.Saving = nil
	reversed.Store(true)
	applied := applySetup(t, app, change)
	next := status()
	if applied.Reason != "" || applied.FollowChange != "switch_account" || next.SubjectID != "second" ||
		next.Generation == old.Generation || next.Reason != store.FavoriteBaseline || !reflect.DeepEqual(old.Policy, next.Policy) ||
		document().Automation.FavoriteRef == ref {
		t.Fatal("new account did not get a separate baseline under the existing policy")
	}
	start = reads.Load()
	if replay := applySetup(t, app, change); replay.Revision != applied.Revision || reads.Load() != start {
		t.Fatal("replaying an applied change checked the account again")
	}
	if plan, err := st.GetSaveIntent(ctx, plans[0].ID); err != nil || plan.EndReason != "favorite_account_changed" || plan.State != registry.SaveIntentCanceled {
		t.Fatal("old follow plan remained active", err)
	}
	if manual, err := st.ListSaveIntents(ctx, 51, true); err != nil || len(manual) != 1 || manual[0].State != registry.SaveIntentActive {
		t.Fatal("manual plan changed with library account", err)
	}
	read := func(ctx context.Context) (registry.FavoriteSnapshot, error) {
		return readAccount(ctx, &setup.Plan{Sources: document(), Vault: config.Credentials{DataDir: app.dir}})
	}
	t.Run("changed deployment address", func(t *testing.T) {
		t.Setenv(fntv.BaseEnv, tv.URL+"/different-library")
		before := reads.Load()
		if _, err := read(ctx); !errors.Is(err, store.ErrFavoriteIdentity) || reads.Load() != before {
			t.Fatal("a different endpoint received a request with the saved login", err)
		}
	})
	if result, err := st.ReconcileFavorites(ctx, read); err != nil || result.Created != 0 || adminStatus(t, app).Favorites.Ignored != 2 {
		t.Fatal("new account automatically took over existing favorites", err)
	}
	applySetup(t, app, changeSetup(t, app, "adopt-new", setup.Draft{Takeover: adminStatus(t, app).Favorites.Takeover}))
	if _, err := st.ReconcileFavorites(ctx, read); err != nil {
		t.Fatal(err)
	}
	if grant, err := st.CheckJobSaveGrant(ctx, job, "bt"); err != nil || grant.AllowsKind("bt") || grant.Reason != "intent_stale" {
		t.Fatal("new authorization carried over to the old job", err, grant.Reason)
	}
}
