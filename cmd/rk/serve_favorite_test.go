//go:build darwin || linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/panel"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestServeFavoriteFollowAfterPanelClose(t *testing.T) {
	v3Tools(t)
	testServeFavoriteFollow(t, v3MockVideo("quark", 2, "2160p"), v3MockVideo("quark", 3, "1080p"))
}

func testServeFavoriteFollow(t *testing.T, episode2, episode3 []byte) {
	t.Helper()
	clearFNTvEnv(t)
	for _, key := range []string{
		"FNTV_TOKEN", "FLYNIU_TOKEN", "FNTV_AUTHX_SALT", "FNTV_AUTHX_API_KEY", "TMDB_API_KEY", "RK_SERVE_URL",
		"RK_PANEL_ORIGIN", "RK_PANEL_CERT", "RK_PANEL_KEY", "RK_PANEL_TRUSTED_PROXY", "RK_PANEL_HOST_GATEWAY",
	} {
		t.Setenv(key, "")
	}
	parent, err := os.MkdirTemp("/tmp", "rk-favorite-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(parent) })
	f := &v3Run{
		ctx: context.Background(), dir: filepath.Join(parent, "config"), media: filepath.Join(parent, "media"),
		drives: map[string]string{"quark": filepath.Join(parent, "drive")},
	}
	f.feed(v3OldFavorite)
	tv := serveFavoriteLibrary(t, f)
	ctrl := panel.Control{DataDir: f.dir}
	start := func() func() {
		t.Helper()
		ctx, cancel := context.WithCancel(f.ctx)
		done := make(chan error, 1)
		opts := &serveOptions{addr: freeLoopbackAddr(t), autoInterval: defaultAutoInterval, panel: panelFlags{addr: "127.0.0.1:0"}}
		go func() { done <- runServe(ctx, &globalOptions{config: f.dir}, opts) }()
		stop := sync.OnceFunc(func() { stopServe(t, cancel, done) })
		t.Cleanup(stop)
		waitForHealth(t, opts.addr, 6*time.Second)
		if status, err := ctrl.Status(ctx); err != nil || status.Open {
			t.Fatal("expected a closed panel on startup", err)
		}
		return stop
	}
	stop := start()

	// Keep the disk reserve smaller than a CI volume. The panel sets all automation rules.
	f.rules(t, "download:\n  capacity: {headroom_gb: 0.001, minimum_reserve_gb: 0.001}\n")
	st, err := store.Open(filepath.Join(f.dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	f.stack = &autoStack{store: st}
	seedDiscoverCLITitle(t, f.dir, 96001, "Old Harbor", 2024, registry.StateWatching)
	seedDiscoverCLITitle(t, f.dir, v3Title, "Harbor Lights", 2024, registry.StateWatching)
	if err := st.UpsertEpisode(f.ctx, &registry.Episode{TMDBID: 96001, Season: 2, Episode: 1, AirDate: strPtr("20240101")}); err != nil {
		t.Fatal(err)
	}
	for _, ep := range []int{1, 2, 3} {
		f.episode(t, ep, strPtr("20240101"))
	}
	f.episode(t, 4, strPtr("29990101"))
	want := f.seedLibrary(t)
	want["Harbor Lights S02E02.4K.mp4"] = f.deliverBytes(t, "quark", 2, "2160p", episode2)
	want["Harbor Lights S02E03.1080p.mp4"] = f.deliverBytes(t, "quark", 3, "2160p", episode3)

	setupFavoritePanel(t, ctrl, setup.Draft{
		MediaRoot: f.media,
		Library:   &setup.Library{Base: tv, Sync: true, Token: v3Token, Salt: "fixture-salt", Key: setup.Key{APIKey: "fixture-key"}},
		Drives:    []setup.Drive{{ID: "quark", Provider: "quark", Root: f.drives["quark"]}},
		Saving:    &setup.Saving{Follow: true, Kinds: []string{"pan"}, Seasons: []int{2}, Preferred: "2160p", Minimum: "1080p"},
		Schedule:  &setup.Schedule{Enabled: true, SyncSeconds: 1, PlanSeconds: 1, DownloadSeconds: 1},
	})
	if intents, err := st.ListSaveIntents(f.ctx, 0, true); err != nil || len(intents) != 0 || len(f.jobs(t)) != 0 {
		t.Fatal("baseline favorite created a save plan or job", err)
	}

	f.feed(v3OldFavorite, v3Favorite)
	var done map[int]registry.DownloadJob
	waitForRoundSync(t, "automatic delivery of S02E02 and S02E03", 45*time.Second, func() bool {
		done = f.jobs(t)
		for ep, j := range done {
			if j.State == registry.JobFailed {
				t.Fatalf("S02E%02d failed: %s", ep, derefString(j.ErrorClass))
			}
		}
		return done[2].State == registry.JobCompleted && done[3].State == registry.JobCompleted
	})
	checkSaved := func() {
		t.Helper()
		intents, err := st.ListSaveIntents(f.ctx, 0, true)
		if err != nil || len(intents) != 1 || intents[0].TMDBID != v3Title ||
			intents[0].Mode != registry.SaveModeFollowFavorite || intents[0].State != registry.SaveIntentActive {
			t.Fatalf("expected one active favorite plan, got %d plans: %v", len(intents), err)
		}
		jobs := f.jobs(t)
		if len(jobs) != 2 {
			t.Fatalf("got %d jobs, want only S02E02 and S02E03", len(jobs))
		}
		for _, ep := range []int{2, 3} {
			j := jobs[ep]
			if j.State != registry.JobCompleted || j.ID != done[ep].ID || j.IntentID == nil || *j.IntentID != intents[0].ID {
				t.Fatalf("E%d job=%d state=%s lost its original plan", ep, j.ID, j.State)
			}
			a, ledger := f.attempt(t, j)
			receipt, err := st.DeliveryStep(f.ctx, a.ID, registry.DeliveryFetch)
			if err != nil || receipt.State != registry.SubmissionConfirmed || a.SubmitCount != 1 ||
				a.DownloaderInstanceID != "quark" || ledger.ArtifactID == nil {
				t.Fatalf("E%d submissions=%d drive=%s fetch=%s registered=%t: %v", ep,
					a.SubmitCount, a.DownloaderInstanceID, receipt.State, ledger.ArtifactID != nil, err)
			}
		}
		f.library(t, want, len(want))
	}
	checkSaved()
	for range 2 {
		stop()
		before, err := st.FavoriteStatus(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		stop = start()
		// Let the startup round and a subsequent timer tick see the same favorites.
		waitForRoundSync(t, "fresh favorite snapshots after restart", 10*time.Second, func() bool {
			after, err := st.FavoriteStatus(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			return after.Generation == before.Generation && after.Completed >= before.Revision+2
		})
		checkSaved()
	}
	stop()
}

func serveFavoriteLibrary(t *testing.T, f *v3Run) string {
	t.Helper()
	tv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != v3Token || r.Header.Get("Authx") == "" {
			t.Error("missing library authentication")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v/api/v1/mediadb/sum":
			io.WriteString(w, `{"code":0,"data":{"tv":2,"total":2}}`)
		case "/v/api/v1/favorite/list":
			io.WriteString(w, f.favorites.Load().(string))
		case "/v/api/v1/play/list":
			io.WriteString(w, `{"code":0,"data":[]}`)
		default:
			t.Error("unexpected library request")
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(tv.Close)
	return tv.URL
}

func setupFavoritePanel(t *testing.T, ctrl panel.Control, draft setup.Draft) {
	t.Helper()
	opening, err := ctrl.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	web := &http.Client{Jar: jar, Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	var session struct{ CSRF string }
	request := func(path string, in, out any) {
		t.Helper()
		method := http.MethodGet
		var body bytes.Buffer
		if in != nil {
			method = http.MethodPost
			if err := json.NewEncoder(&body).Encode(in); err != nil {
				t.Fatal(err)
			}
		}
		req, err := http.NewRequest(method, opening.URL+"/api/"+path, &body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", opening.URL)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", session.CSRF)
		res, err := web.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("panel %s returned %d", path, res.StatusCode)
		}
		if err := json.NewDecoder(res.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
	request("pair", map[string]string{"code": opening.Code}, &session)
	var initial setupStatus
	request("status", nil, &initial)
	if initial.Draft.Saving == nil || initial.Draft.Saving.Follow {
		t.Fatal("expected favorite following to be off before setup")
	}
	change := panel.Change[setup.Draft]{RequestID: "follow-favorites", BaseRevision: initial.Revision, Draft: &draft}
	var preview, applied setupReport
	request("preview", change, &preview)
	if preview.Reason != "" || preview.Applied || len(preview.Changes) == 0 {
		t.Fatalf("unexpected preview, reason=%s", preview.Reason)
	}
	request("apply", change, &applied)
	if !applied.Applied || applied.Reason != "" || applied.RestartRequired || applied.Revision == initial.Revision {
		t.Fatalf("failed to enable favorites, reason=%s", applied.Reason)
	}
	waitForRoundSync(t, "baseline and first scheduled round", 10*time.Second, func() bool {
		var status setupStatus
		request("status", nil, &status)
		v := status.Favorites
		if status.RunningRevision != applied.Revision || v == nil || v.Reason != "" ||
			status.Stages.Plan.Last == 0 || status.Stages.Download.Last == 0 {
			return false
		}
		if v.Count != 1 || v.Ignored != 1 || v.Takeover == "" || v.Estimate == nil || v.Estimate.Episodes != 1 {
			t.Fatalf("expected one eligible old favorite left for takeover, got %d favorites and %d ignored", v.Count, v.Ignored)
		}
		return true
	})
	request("close", struct{}{}, &panel.Status{})
	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(opening.URL, "http://"), time.Second)
	if err == nil {
		conn.Close()
		t.Fatal("panel still accepts connections")
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("expected the management port to refuse connections: %v", err)
	}
}
