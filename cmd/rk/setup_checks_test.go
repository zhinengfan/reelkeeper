//go:build linux || darwin

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/panel"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/setup"
)

func requireSetupCheck(t *testing.T, checks []setupCheck, kind, state string) {
	t.Helper()
	for _, c := range checks {
		if c.Kind == kind && c.State == state {
			return
		}
	}
	t.Fatalf("missing %s/%s in %+v", kind, state, checks)
}

func TestSetupStorageChecks(t *testing.T) {
	dir, media, sync := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("RK_SERVE_URL", "")
	opts := &serveOptions{autoMediaRoot: media}
	cfg := &config.Sources{Services: config.Services{Drives: []config.Drive{{ID: "feed", Root: sync}}}}
	for _, write := range []bool{false, true} {
		checks := storageChecks(context.Background(), dir, opts, cfg, setup.TestScope{Save: true, WritePaths: write})
		for _, name := range []string{"space", "media", "delivery"} {
			requireSetupCheck(t, checks, name, "ok")
		}
		state := "pending"
		if write {
			state = "ok"
		}
		for _, name := range []string{"snapshot", "publish"} {
			requireSetupCheck(t, checks, name, state)
		}
		for _, root := range []string{dir, media, sync} {
			files, err := os.ReadDir(root)
			if err != nil || len(files) > 0 {
				t.Fatalf("test left files: %v %v", files, err)
			}
		}
	}
	cfg.Drives[0].Root = dir
	cfg.CMS = []config.CMSSource{{Key: "stream", Alive: true}}
	cfg.Playback.ServeURL = "http://localhost:7570"
	checks := storageChecks(context.Background(), dir, opts, cfg, setup.TestScope{Playback: true, Save: true})
	requireSetupCheck(t, checks, "delivery", "blocked")
	requireSetupCheck(t, checks, "playback", "blocked")
	requireSetupCheck(t, checks, "media", "ok")
	if err := os.Symlink(sync, filepath.Join(dir, "db-snapshots")); err != nil {
		t.Fatal(err)
	}
	checks = storageChecks(context.Background(), dir, opts, cfg, setup.TestScope{Save: true, WritePaths: true})
	requireSetupCheck(t, checks, "snapshot", "blocked")
	requireSetupCheck(t, checks, "publish", "ok")
	if err := os.Symlink(sync, filepath.Join(filepath.Dir(media), ".rk-staging")); err != nil {
		t.Fatal(err)
	}
	checks = storageChecks(context.Background(), dir, opts, cfg, setup.TestScope{Save: true, WritePaths: true})
	requireSetupCheck(t, checks, "publish", "blocked")
}

func TestSetupDeviceReadsCompletedFile(t *testing.T) {
	folder := t.TempDir()
	var additions, logins atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			logins.Add(1)
			if r.FormValue("username") != "trial" || r.FormValue("password") != "trial-pass" {
				w.WriteHeader(403)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "test", Path: "/"})
			fmt.Fprint(w, "Ok.")
		case "/api/v2/app/webapiVersion":
			fmt.Fprint(w, "2.11.0")
		case "/api/v2/torrents/info":
			fmt.Fprintf(w, `[{"hash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","save_path":%q,"category":"series","progress":1}]`, folder)
		case "/api/v2/torrents/files":
			fmt.Fprint(w, `[{"index":0,"name":"episode.mp4","progress":1,"size":4,"priority":1}]`)
		default:
			if r.Method != "GET" {
				additions.Add(1)
			}
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	base, err := rules.ReadSnapshot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	draft := setup.Draft{Downloaders: []setup.Downloader{{Driver: "qbittorrent", URL: srv.URL, ID: "device", Username: "trial", Password: "trial-pass", SavePath: folder, Category: "series"}}, DefaultDownloaderID: "device"}
	p, err := (setup.DownloadOverrides{}).Prepare(base, draft)
	if err != nil {
		t.Fatal(err)
	}
	requireSetupCheck(t, connectionChecks(context.Background(), p, setup.TestScope{Save: true}), "mount", "blocked")
	if err = os.WriteFile(filepath.Join(folder, "episode.mp4"), []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	checks := connectionChecks(context.Background(), p, setup.TestScope{Save: true})
	requireSetupCheck(t, checks, "mount", "ok")
	raw, _ := json.Marshal(checks)
	if strings.Contains(string(raw), "trial") || strings.Contains(string(raw), folder) || additions.Load() != 0 {
		t.Fatal("probe leaked private details or mutated a task")
	}
	if _, err := os.Stat(filepath.Join(base.Dir, "credentials")); !os.IsNotExist(err) {
		t.Fatal("probe persisted trial credentials")
	}

	a := fixtureSetup(t)
	home := newV3QB(t, nil)
	office := draft.Downloaders[0]
	draft.Downloaders = append(draft.Downloaders, setup.Downloader{ID: "home", Driver: "qbittorrent", URL: home.url, SavePath: home.root,
		Username: wiringQBUser, Password: wiringQBPass, Category: "series"})
	draft.DefaultDownloaderID = "home"
	applySetup(t, a, changeSetup(t, a, "both", draft))
	if err := os.Remove(filepath.Join(folder, "episode.mp4")); err != nil {
		t.Fatal(err)
	}
	change := agentChange(t, a, "switch", panel.AgentDraft{DefaultDownloaderID: office.ID})
	before := logins.Load()
	ctx := context.Background()
	if _, err := a.AgentPreview(ctx, change); err != nil || logins.Load() != before {
		t.Fatalf("preview contacted a downloader or failed: %v", err)
	}
	if _, err := a.AgentApply(ctx, change); !errors.Is(err, panel.ErrDenied) || logins.Load() == before {
		t.Errorf("agent switch did not recheck the changed mount: %v", err)
	}
	if adminStatus(t, a).Draft.DefaultDownloaderID != "home" || additions.Load() != 0 {
		t.Error("failed switch changed the target or added a download")
	}
	office.Name, office.Username, office.Password = "Office", "", ""
	saved := applySetup(t, a, changeSetup(t, a, "check-again", setup.Draft{Downloaders: []setup.Downloader{office}}))
	requireSetupCheck(t, saved.Checks, "mount", "blocked")
	if slices.Contains(adminStatus(t, a).Verified, office.ID) {
		t.Fatal("failed probe kept the previous verification")
	}
}

func TestSetupDisplaysAndTestsEffectiveDeployment(t *testing.T) {
	t.Setenv("RK_SERVE_URL", "")
	a := fixtureSetup(t)
	saved := setup.Draft{MediaRoot: t.TempDir(), ServeURL: "https://saved.invalid"}
	applySetup(t, a, changeSetup(t, a, "save", saved))
	t.Setenv("RK_SERVE_URL", "https://environment.invalid")
	override := t.TempDir()
	a.saves.opts.autoMediaRoot = override
	if view := adminStatus(t, a); view.Draft.ServeURL != "https://environment.invalid" || view.Draft.MediaRoot != override || strings.Join(view.Managed, ",") != "media_root,serve_url" {
		t.Fatalf("deployment overrides are hidden: %v", view.Managed)
	}
	a.saves.opts.autoServeURL = "https://explicit.invalid/"
	view := adminStatus(t, a)
	if view.Draft.ServeURL != "https://explicit.invalid" {
		t.Fatal("missing explicit override")
	}
	d := setup.Draft{ServeURL: view.Draft.ServeURL, MediaRoot: view.Draft.MediaRoot}
	ctx := context.Background()
	for _, bad := range []setup.Draft{{MediaRoot: saved.MediaRoot}, {ServeURL: saved.ServeURL}} {
		r, err := a.AdminPreview(ctx, changeSetup(t, a, "protected", bad))
		if err != nil || r.(setupReport).Reason != "deployment_managed" {
			t.Fatalf("override was writable: %+v, %v", r, err)
		}
	}
	if err := os.Remove(saved.MediaRoot); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RK_SERVE_URL", "http://localhost:7570")
	probe := &config.Sources{CMS: []config.CMSSource{{Key: "stream", Alive: true}}}
	probe.FNTv.MediaRoot = saved.MediaRoot
	checks := storageChecks(ctx, a.dir, a.saves.opts, probe, setup.TestScope{Playback: true})
	requireSetupCheck(t, checks, "media", "ok")
	requireSetupCheck(t, checks, "playback", "ok")
	d.Schedule = &setup.Schedule{TimeZone: "UTC"}
	applySetup(t, a, changeSetup(t, a, "update", d))
	a.saves.opts.autoServeURL = "https://example.invalid/?private-value"
	view = adminStatus(t, a)
	data, err := json.Marshal(view)
	if err != nil || view.Draft.ServeURL != "" || strings.Contains(string(data), "private-value") {
		t.Fatal("unsafe override visible")
	}
	a.saves.opts.autoMediaRoot = ""
	a.saves.opts.autoServeURL = ""
	t.Setenv("RK_SERVE_URL", "")
	view = adminStatus(t, a)
	if view.Draft.MediaRoot != saved.MediaRoot || view.Draft.ServeURL != saved.ServeURL {
		t.Fatal("saved paths were overwritten by deployment")
	}
}

func TestSetupProbesSelectedPurposesOnly(t *testing.T) {
	a := fixtureSetup(t)
	ctx := context.Background()
	var cms, device, library atomic.Int32
	server := func(calls *atomic.Int32) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusForbidden)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	d := setup.Draft{
		MediaRoot: t.TempDir(), ServeURL: "https://player.invalid",
		CMS: []setup.CMS{{ID: "stream", URL: server(&cms).URL}},
		Downloaders: []setup.Downloader{{Driver: "qbittorrent", URL: server(&device).URL, ID: "device",
			Username: "trial", Password: "trial-pass", SavePath: t.TempDir(), Category: "series"}},
		DefaultDownloaderID: "device",
		Library:             &setup.Library{Base: server(&library).URL, Token: "viewer", Salt: "salt", Key: setup.Key{APIKey: "example"}},
	}
	probe := func(scope setup.TestScope, excluded ...string) []setupCheck {
		t.Helper()
		cms.Store(0)
		device.Store(0)
		library.Store(0)
		d.Test = &scope
		c := changeSetup(t, a, "probe", d)
		raw, err := a.AdminTest(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		r := raw.(setupReport)
		if r.Reason != "" {
			t.Fatal(r.Reason)
		}
		for _, row := range r.Checks {
			for _, kind := range excluded {
				if row.Kind == kind {
					t.Fatalf("unrelated %s probe in %+v", kind, r.Checks)
				}
			}
		}
		return r.Checks
	}
	onlyPlayback := probe(setup.TestScope{Playback: true}, "fntv", "downloader", "incoming", "publish", "ffmpeg", "ffprobe")
	requireSetupCheck(t, onlyPlayback, "playback", "ok")
	requireSetupCheck(t, onlyPlayback, "cms", "blocked")
	if cms.Load() < 1 || device.Load() != 0 || library.Load() != 0 {
		t.Fatal("playback probes must contact only the selected CMS")
	}
	onlySave := probe(setup.TestScope{Save: true}, "fntv", "cms", "playback")
	requireSetupCheck(t, onlySave, "downloader", "blocked")
	requireSetupCheck(t, onlySave, "publish", "pending")
	if device.Load() < 1 || cms.Load() != 0 || library.Load() != 0 {
		t.Fatal("save probes must contact only the selected downloader")
	}
	probe(setup.TestScope{Library: true}, "playback", "cms", "publish", "downloader")
	if library.Load() < 1 || device.Load() != 0 || cms.Load() != 0 {
		t.Fatal("library probes must contact only the selected library")
	}
	d.CMS = nil
	d.ServeURL = ""
	missing := probe(setup.TestScope{Playback: true})
	requireSetupCheck(t, missing, "playback", "blocked")
	requireSetupCheck(t, missing, "cms", "blocked")
	c := changeSetup(t, a, "wrong-op", d)
	if _, err := a.AdminPreview(ctx, c); !errors.Is(err, panel.ErrInvalid) {
		t.Fatalf("preview accepted probe-only options: %v", err)
	}
	if _, err := a.AdminApply(ctx, c); !errors.Is(err, panel.ErrInvalid) {
		t.Fatalf("apply accepted probe-only options: %v", err)
	}
}
