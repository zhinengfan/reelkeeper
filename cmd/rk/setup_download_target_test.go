//go:build linux || darwin

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/panel"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/setup"
)

func TestDownloadTargetOverrides(t *testing.T) {
	a, st, _ := agentFixture(t)
	ctx := context.Background()
	configured, actual := t.TempDir(), t.TempDir()
	file := "example.mp4"
	if err := os.WriteFile(filepath.Join(configured, file), []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	var moved atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "trial", Path: "/"})
			fmt.Fprint(w, "Ok.")
		case "/api/v2/app/webapiVersion":
			fmt.Fprint(w, "2.11.0")
		case "/api/v2/torrents/info":
			dir, category := configured, "series"
			if moved.Load() {
				dir, category = actual, "future"
			}
			fmt.Fprintf(w, `[{"hash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","save_path":%q,"category":%q,"progress":1}]`, dir, category)
		case "/api/v2/torrents/files":
			fmt.Fprintf(w, `[{"index":0,"name":%q,"progress":1,"size":4,"priority":1}]`, file)
		default:
			t.Error("unexpected request")
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	dev := setup.Downloader{ID: "device", Driver: "qbittorrent", Name: "Alternate", URL: server.URL, Username: "trial", Password: "sample", Category: "series", SavePath: configured}
	applySetup(t, a, changeSetup(t, a, "device", setup.Draft{DefaultDownloaderID: dev.ID, Downloaders: []setup.Downloader{dev}}))
	if !slices.Contains(adminStatus(t, a).Verified, dev.ID) {
		t.Fatal("expected the saved mount to be verified")
	}
	opts := a.saves.opts
	opts.downloadSavePath = actual + "/."
	opts.downloadCategory = " future "
	v := adminStatus(t, a)
	ar, err := a.AgentStatus(ctx)
	if err != nil || slices.Contains(v.Verified, dev.ID) || slices.Contains(ar.Downloaders, dev.ID) {
		t.Error("startup overrides inherited old verification", err)
	}
	if !slices.Contains(v.Managed, "downloaders.save_path") || !slices.Contains(v.Managed, "downloaders.category") {
		t.Error("missing managed fields")
	}
	for _, row := range v.Draft.Downloaders {
		if row.SavePath != actual || row.Category != "future" {
			t.Error("device does not display effective path and category")
		}
	}
	if _, err = a.AgentPreview(ctx, agentChange(t, a, "invalid", panel.AgentDraft{DefaultDownloaderID: dev.ID})); err == nil {
		t.Error("agent could select an unverified destination")
	}
	bad, err := a.AdminPreview(ctx, changeSetup(t, a, "replace", setup.Draft{Downloaders: []setup.Downloader{dev}}))
	if err != nil || bad.(setupReport).Reason != "deployment_managed" {
		t.Error("accepted conflicting overrides", err)
	}
	dev.Name, dev.SavePath, dev.Category, dev.Username, dev.Password = "Renamed", "", "", "", ""
	edit := setup.Draft{Downloaders: []setup.Downloader{dev}}
	test := edit
	test.Test = &setup.TestScope{Save: true}
	raw, err := a.AdminTest(ctx, changeSetup(t, a, "test", test))
	if err != nil {
		t.Fatal(err)
	}
	check := func(report setupReport, want string) {
		t.Helper()
		for _, c := range report.Checks {
			if c.ID == dev.ID && c.Kind == "mount" && c.State == want {
				return
			}
		}
		t.Fatalf("mount check should be %s, issue=%s", want, report.Reason)
	}
	check(raw.(setupReport), "pending")
	check(applySetup(t, a, changeSetup(t, a, "pending", edit)), "pending")
	if slices.Contains(adminStatus(t, a).Verified, dev.ID) {
		t.Fatal("a different directory or category satisfied the mount check")
	}
	moved.Store(true)
	check(applySetup(t, a, changeSetup(t, a, "rename", edit)), "blocked")
	if slices.Contains(adminStatus(t, a).Verified, dev.ID) {
		t.Fatal("failed mount left verified")
	}
	doc, err := config.LoadSources(filepath.Join(a.dir, rules.SourcesFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range doc.Downloaders {
		if d.ID == dev.ID && (d.Category != "series" || d.SavePath != configured || d.Name != "Renamed") {
			t.Fatal("deployment settings overwrote the stored values")
		}
	}
	if err := os.WriteFile(filepath.Join(actual, file), []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	check(applySetup(t, a, changeSetup(t, a, "ready", edit)), "ok")
	if !slices.Contains(adminStatus(t, a).Verified, dev.ID) {
		t.Fatal("effective target was not verified")
	}
	request := agentChange(t, a, "job", panel.AgentDraft{Action: panel.ActionSubmit, TMDBID: 51, Season: 2, Episode: 2})
	job, err := a.AgentApply(ctx, request)
	if err != nil || job.JobID == 0 {
		t.Fatal("cannot inspect target of authorized job", err, job.Reason)
	}
	bound, err := st.GetJob(ctx, job.JobID)
	var route struct {
		SavePath string `json:"save_path"`
		Category string `json:"category"`
		Instance string `json:"instance"`
	}
	if err != nil || json.Unmarshal([]byte(bound.Route), &route) != nil || route.Instance != dev.ID || route.SavePath != actual || route.Category != "future" {
		t.Fatal("job target differs from the reported deployment", err)
	}
	opts.downloadCategory = "series"
	if slices.Contains(adminStatus(t, a).Verified, dev.ID) {
		t.Fatal("verification survived a category change")
	}
	opts.downloadCategory = "future"
	opts.downloadSavePath = configured
	if slices.Contains(adminStatus(t, a).Verified, dev.ID) {
		t.Fatal("verification survived a folder change")
	}
}
