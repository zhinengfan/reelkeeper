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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/fntv"
	"github.com/zhinengfan/reelkeeper/internal/panel"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func fixtureSetup(t *testing.T) *setupApplication {
	t.Helper()
	for _, name := range []string{fntv.TokenEnv, fntv.AuthXAPIKeyEnv, fntv.AuthXSaltEnv, "FNTV_BASE", "TMDB_API_KEY"} {
		t.Setenv(name, "")
	}
	c := newSaveController(&globalOptions{config: t.TempDir()}, &serveOptions{autoInterval: defaultAutoInterval})
	a, err := newSetupApplication(c)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func adminStatus(t *testing.T, a *setupApplication) setupStatus {
	t.Helper()
	raw, err := a.AdminStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return raw.(setupStatus)
}

func changeSetup(t *testing.T, a *setupApplication, id string, d setup.Draft) panel.Change[setup.Draft] {
	t.Helper()
	return panel.Change[setup.Draft]{RequestID: id, BaseRevision: adminStatus(t, a).Revision, Draft: &d}
}

func applySetup(t *testing.T, a *setupApplication, c panel.Change[setup.Draft]) setupReport {
	t.Helper()
	raw, err := a.AdminApply(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	report := raw.(setupReport)
	if !report.Applied {
		t.Fatalf("apply: %+v", report)
	}
	return report
}

func TestAdminSetupDoesNotWriteOnPreviewOrReturnSecrets(t *testing.T) {
	ctx := context.Background()
	a := fixtureSetup(t)
	c := changeSetup(t, a, "initial", setup.Draft{MediaRoot: t.TempDir(), Metadata: &setup.Key{APIKey: "metadata-test-only"}, Schedule: &setup.Schedule{Enabled: true, TimeZone: "UTC"}})
	preview, err := a.AdminPreview(ctx, c)
	if err != nil || preview.(setupReport).Reason != "" {
		t.Fatalf("preview=%+v err=%v", preview, err)
	}
	if files, _ := os.ReadDir(a.dir); len(files) != 0 {
		t.Fatal("preview wrote files")
	}
	first := applySetup(t, a, c)
	second := applySetup(t, a, c)
	if !reflect.DeepEqual(first, second) || first.Revision == c.BaseRevision {
		t.Fatal("replay or revision mismatch")
	}
	modified := c
	modified.Draft = &setup.Draft{MediaRoot: t.TempDir()}
	if _, err = a.AdminApply(ctx, modified); !errors.Is(err, panel.ErrConflict) {
		t.Fatalf("reused id: %v", err)
	}
	modified.RequestID = "stale"
	if _, err = a.AdminApply(ctx, modified); !errors.Is(err, panel.ErrConflict) {
		t.Fatalf("stale revision: %v", err)
	}
	status := adminStatus(t, a)
	raw, _ := json.Marshal([]any{status, preview, first})
	if strings.Contains(string(raw), "metadata-test-only") || len(status.Configured) != 1 {
		t.Fatal("private setup fields exposed or status missing")
	}
	if doc, err := config.LoadSources(filepath.Join(a.dir, rules.SourcesFile)); err != nil || tmdbKey(a.dir, doc, "") != "metadata-test-only" {
		t.Fatal("private value was not preserved")
	}
	applySetup(t, a, changeSetup(t, a, "revoke", setup.Draft{Metadata: &setup.Key{Revoke: true}}))
	if files, _ := os.ReadDir(filepath.Join(a.dir, "credentials")); len(files) > 0 {
		t.Fatal("retired credential left behind")
	}
}

func TestAdminSetupSerializesConcurrentChanges(t *testing.T) {
	a := fixtureSetup(t)
	base := adminStatus(t, a).Revision
	var wg sync.WaitGroup
	var applied, conflicts atomic.Int32
	for _, id := range []string{"first", "second"} {
		c := panel.Change[setup.Draft]{RequestID: id, BaseRevision: base, Draft: &setup.Draft{MediaRoot: t.TempDir()}}
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := a.AdminApply(context.Background(), c)
			if errors.Is(err, panel.ErrConflict) {
				conflicts.Add(1)
			} else if err == nil && v.(setupReport).Applied {
				applied.Add(1)
			}
		}()
	}
	wg.Wait()
	if applied.Load() != 1 || conflicts.Load() != 1 {
		t.Fatalf("applied %d conflicts %d", applied.Load(), conflicts.Load())
	}
}

func TestAdminFavoriteBaselineTakeoverAndRevocation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	var changed atomic.Bool
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("authorization") != "viewer-session" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v/api/v1/favorite/list":
			reads.Add(1)
			if changed.Load() {
				io.WriteString(w, `{"code":0,"data":{"server_id":"screen","subject_id":"viewer","total":2,"list":[{"guid":"a","trim_id":"tt123","type":"TV"},{"guid":"b","trim_id":"tt124","type":"TV"}]}}`)
			} else {
				io.WriteString(w, `{"code":0,"data":{"server_id":"screen","subject_id":"viewer","total":1,"list":[{"guid":"a","trim_id":"tt123","type":"TV"}]}}`)
			}
		case "/v/api/v1/mediadb/sum":
			io.WriteString(w, `{"code":0,"data":{"favorite":1}}`)
		case "/v/api/v1/play/list":
			io.WriteString(w, `{"code":0,"data":[]}`)
		default:
			t.Error("unexpected endpoint")
		}
	}))
	defer server.Close()
	a := fixtureSetup(t)
	st, err := store.Open(filepath.Join(a.dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err = st.CreateTitle(ctx, &registry.Title{TMDBID: 123, MediaType: "tv", State: registry.StateWatching}); err != nil {
		t.Fatal(err)
	}
	if err = st.UpsertEpisode(ctx, &registry.Episode{TMDBID: 123, Season: 1, Episode: 1, State: episodeRowStatePtr(store.EpisodeStateDiscovered)}); err != nil {
		t.Fatal(err)
	}
	c := changeSetup(t, a, "follow", setup.Draft{
		Library:  &setup.Library{Base: server.URL, Sync: true, Token: "viewer-session", Salt: "test-salt", Key: setup.Key{APIKey: "test-key"}},
		Saving:   &setup.Saving{Follow: true, Preferred: "2160p", Minimum: "1080p", Seasons: []int{1}, Kinds: []string{"bt"}},
		Schedule: &setup.Schedule{Enabled: true, SyncSeconds: 3600},
	})
	if _, err = a.AdminPreview(ctx, c); err != nil || reads.Load() != 0 {
		t.Fatal("preview performed external work")
	}
	applySetup(t, a, c)
	if reads.Load() != 1 {
		t.Fatal("did not verify account")
	}
	done := a.saves.start(ctx)
	defer func() { cancel(); <-done }()
	ready := func() setupStatus {
		t.Helper()
		for ctx.Err() == nil {
			v := adminStatus(t, a)
			if v.Favorites != nil && v.Favorites.Reason == "" && v.Favorites.Takeover != "" {
				return v
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("no baseline %+v", a.saves.snapshot())
		return setupStatus{}
	}
	v := ready()
	if v.Favorites.Ignored != 1 || len(v.Favorites.Plans) != 1 || len(v.Draft.Saving.Seasons) != 1 {
		t.Fatalf("baseline %+v", v.Favorites)
	}
	if plans, err := st.ListSaveIntents(ctx, 123, true); err != nil || len(plans) != 0 {
		t.Fatal("old favorite should be ignored")
	}
	before := reads.Load()
	changed.Store(true)
	raw, err := a.AdminApply(ctx, changeSetup(t, a, "changed", setup.Draft{Takeover: v.Favorites.Takeover}))
	if err != nil || raw.(setupReport).Applied || reads.Load() <= before {
		t.Fatalf("takeover did not reject a changed set: %+v %v", raw, err)
	}
	v = ready()
	applySetup(t, a, changeSetup(t, a, "accepted", setup.Draft{Takeover: v.Favorites.Takeover}))
	if plans, err := st.ListSaveIntents(ctx, 123, true); err != nil || len(plans) != 1 || plans[0].Mode != registry.SaveModeFollowFavorite {
		t.Fatalf("plans %+v %v", plans, err)
	}
	applySetup(t, a, changeSetup(t, a, "off", setup.Draft{Saving: &setup.Saving{}}))
	if state, err := st.FavoriteStatus(ctx); err != nil || state.Generation != 0 {
		t.Fatal("follow still enabled")
	}
	if plans, err := st.ListSaveIntents(ctx, 123, true); err != nil || len(plans) != 1 || plans[0].State != "canceled" {
		t.Fatal("follow history must contain a cancelled plan")
	}
}

func TestAdminScanLibraryWithDeploymentBaseOnly(t *testing.T) {
	a := fixtureSetup(t)
	t.Setenv(fntv.BaseEnv, "https://server.invalid/")
	ctx := context.Background()
	view := adminStatus(t, a)
	if view.Draft.Library == nil || view.Draft.Library.Base != fntv.BaseFromEnv() {
		t.Fatal("deployed address missing")
	}
	lib := *view.Draft.Library
	id := "tv-series"
	lib.ScanLibrary = &id
	c := changeSetup(t, a, "scan-injected", setup.Draft{Library: &lib})
	r, err := a.AdminPreview(ctx, c)
	if err != nil || r.(setupReport).Reason != "" {
		t.Fatalf("preview failed: %v %v", r, err)
	}
	applySetup(t, a, c)
	got, err := config.LoadSources(filepath.Join(a.dir, rules.SourcesFile))
	if err != nil || got.FNTv.Base != "" || !got.FNTv.ScanOnIngest || got.FNTv.TVLibraryGUID != id {
		t.Fatalf("expected scan target only: %v", err)
	}
}

func TestAdminPreviewUsesDraftScheduleAndGrants(t *testing.T) {
	for _, tc := range []struct {
		name         string
		saving       *setup.Saving
		explicitZero bool
		want         string
	}{
		{"manual", &setup.Saving{Manual: true, Kinds: []string{"bt"}, Preferred: "2160p", Minimum: "1080p"}, false, "download_auto_disabled"},
		{"manual_retained", nil, false, "download_auto_disabled"},
		{"enable_intent", &setup.Saving{Intent: true, Kinds: []string{"bt"}, Preferred: "2160p", Minimum: "1080p"}, false, ""},
		{"pan_only_without_drive", &setup.Saving{Intent: true, Kinds: []string{"pan"}, Preferred: "2160p", Minimum: "1080p"}, false, "downloader_required"},
		{"mixed_with_bt", &setup.Saving{Intent: true, Kinds: []string{"bt", "pan"}, Preferred: "2160p", Minimum: "1080p"}, false, ""},
		{"explicit_zero", nil, true, "download_interval_zero"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := agentFixture(t)
			if tc.name == "manual_retained" || tc.name == "enable_intent" {
				applySetup(t, a, changeSetup(t, a, "prior", setup.Draft{Saving: &setup.Saving{Manual: true, Kinds: []string{"bt"}, Preferred: "2160p", Minimum: "1080p"}}))
			}
			a.saves.opts.downloadExplicit = tc.explicitZero
			change := changeSetup(t, a, tc.name, setup.Draft{Saving: tc.saving, Schedule: &setup.Schedule{Enabled: true, TimeZone: "UTC", PlanSeconds: 10, DownloadSeconds: 30}})
			raw, err := a.AdminPreview(context.Background(), change)
			if err != nil || raw.(setupReport).Reason != "" {
				t.Fatal("invalid preview", err, raw)
			}
			preview := raw.(setupReport).Stages
			applySetup(t, a, change)
			cycle := a.saves.build(context.Background())
			defer cycle.stack.Close()
			actual := cycle.status
			if actual.Plan.Reason != tc.want || actual.Plan != preview.Plan || actual.Download != preview.Download || (tc.want == "" && preview.Plan.Seconds != 10) {
				t.Fatalf("plan %q, preview %+v, actual %+v", tc.want, preview, actual)
			}
		})
	}
}

func TestSetupImmediateCheck(t *testing.T) {
	ctx := context.Background()
	a := fixtureSetup(t)
	disabled := changeSetup(t, a, "no-schedule", setup.Draft{CheckNow: true})
	raw, err := a.AdminApply(ctx, disabled)
	if err != nil || raw.(setupReport).Applied || raw.(setupReport).Reason != "schedule_disabled" {
		t.Fatal("unexpected response for a disabled schedule", err)
	}
	ask := agentChange(t, a, "no-schedule", panel.AgentDraft{Action: panel.ActionCheck})
	reply, err := a.AgentApply(ctx, ask)
	if err != nil || reply.State != "" || reply.Reason != "schedule_disabled" || len(a.saves.check) != 0 {
		t.Fatalf("disabled stage woke via agent: state=%q reason=%q err=%v", reply.State, reply.Reason, err)
	}
	mixed := changeSetup(t, a, "mixed", setup.Draft{CheckNow: true, DefaultDownloaderID: "other"})
	if _, err := a.AdminApply(ctx, mixed); !errors.Is(err, panel.ErrInvalid) {
		t.Fatal("accepted configuration with check request", err)
	}
	a.saves.status.Download.every(time.Hour, 0)
	check := changeSetup(t, a, "wake", setup.Draft{CheckNow: true})
	before, err := a.AdminPreview(ctx, check)
	if err != nil || before.(setupReport).Applied || before.(setupReport).Reason != "" || len(a.saves.check) != 0 {
		t.Fatal("preview woke the scheduler", err)
	}
	done := applySetup(t, a, check)
	if done.Revision != check.BaseRevision || len(a.saves.check) != 1 {
		t.Fatal("check did not wake scheduler or changed configuration")
	}
	<-a.saves.check
	applySetup(t, a, check)
	if len(a.saves.check) != 0 {
		t.Fatal("replayed an acknowledged request")
	}
	check.RequestID = "outdated"
	a.saves.revision = "stale"
	if _, err := a.AdminApply(ctx, check); !errors.Is(err, panel.ErrConflict) || len(a.saves.check) != 0 {
		t.Fatal("scheduled against an outdated configuration", err)
	}
}

func TestAdminPreviewRequiresActiveDestination(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name         string
		intent       bool
		disableDrive bool
	}{
		{name: "manual"},
		{name: "scheduled", intent: true},
		{name: "disabled_drive", intent: true, disableDrive: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := fixtureSetup(t)
			draft := setup.Draft{
				MediaRoot: t.TempDir(),
				Saving:    &setup.Saving{Manual: true, Intent: tc.intent, Kinds: []string{"pan"}, Preferred: "2160p", Minimum: "1080p"},
				Schedule:  &setup.Schedule{Enabled: true, TimeZone: "UTC"},
			}
			if tc.disableDrive {
				draft.Drives = []setup.Drive{{ID: "disk", Provider: "aliyun", Root: t.TempDir(), Disabled: true}}
			}
			change := changeSetup(t, a, "preview", draft)
			raw, err := a.AdminPreview(ctx, change)
			if err != nil || raw.(setupReport).Reason != "" {
				t.Fatal("preview failed", err, raw)
			}
			preview := raw.(setupReport).Stages
			if files, err := os.ReadDir(a.dir); err != nil || len(files) != 0 {
				t.Fatal("preview touched the config directory", err)
			}
			applySetup(t, a, change)
			cycle := a.saves.build(ctx)
			defer cycle.stack.Close()
			actual := cycle.status
			wantPlan := "downloader_required"
			if !tc.intent {
				wantPlan = "download_auto_disabled"
			}
			if preview.Plan != actual.Plan || preview.Download != actual.Download ||
				preview.Download.Reason != "downloader_required" || preview.Plan.Reason != wantPlan ||
				preview.Download.Seconds != 0 || preview.Plan.Seconds != 0 {
				t.Errorf("preview=%+v actual=%+v", preview, actual)
			}
		})
	}
}

func TestAdminSyncPreviewChecksDraftLogin(t *testing.T) {
	for _, withLogin := range []bool{false, true} {
		t.Run(map[bool]string{false: "address_only", true: "with_login"}[withLogin], func(t *testing.T) {
			a := fixtureSetup(t)
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Error("schedule preview contacted the server")
			}))
			defer server.Close()
			t.Setenv("FNTV_BASE", server.URL)
			draft := setup.Draft{MediaRoot: t.TempDir(), Library: &setup.Library{Sync: true}}
			if withLogin {
				draft.Library.Token = "fixture"
				draft.Library.Salt = "test-setup-salt"
				draft.Library.APIKey = "test-setup-key"
			}
			change := changeSetup(t, a, "preview", draft)
			raw, err := a.AdminPreview(t.Context(), change)
			if err != nil || raw.(setupReport).Reason != "" {
				t.Fatal("sync preview unavailable", err)
			}
			preview := raw.(setupReport).Stages.Sync
			applySetup(t, a, change)
			cycle := a.saves.build(t.Context())
			defer cycle.stack.Close()
			if preview != cycle.status.Sync || (preview.Seconds > 0) != withLogin ||
				!withLogin && preview.Reason != "fntv_authorization_required" {
				t.Errorf("sync preview=%+v actual=%+v", preview, cycle.status.Sync)
			}
		})
	}
}
