//go:build linux || darwin

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/health"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/pan"
	"github.com/zhinengfan/reelkeeper/internal/source/pan/panwire"
)

func searchPeer(t *testing.T, bin string, count int, hits []panwire.Hit) string {
	t.Helper()
	commit, rows := panwire.Catalog()
	var ids []string
	for _, r := range rows {
		if r.Selectable() {
			ids = append(ids, r.ID)
		}
		if len(ids) == count {
			break
		}
	}
	var tool strings.Builder
	tool.WriteString("#!/bin/sh\nIFS= read -r input || :\ncase \"$input\" in\n")
	for start := 0; start < count; start += panwire.MaxSources {
		group := ids[start:min(count, start+panwire.MaxSources)]
		raw, _ := json.Marshal(group)
		res := panwire.Response{Protocol: panwire.Protocol(), Commit: commit}
		for _, id := range group {
			res.Sources = append(res.Sources, panwire.Outcome{ID: id, Status: panwire.OK, Hits: hits})
		}
		response, _ := json.Marshal(res)
		fmt.Fprintf(&tool, "*'\"sources\":%s'*) echo '%s' ;;\n", raw, response)
	}
	tool.WriteString("*) exit 2 ;;\nesac\n")
	if err := os.WriteFile(filepath.Join(filepath.Dir(bin), "rk-pansearch"), []byte(tool.String()), 0700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(ids)
	return "builtin_search: true\nsearch_permissions: {approved: " + string(raw) + "}\n"
}

func searchCLI(t *testing.T, bin, dir string, v any, args ...string) {
	t.Helper()
	cmd := exec.Command(bin, append([]string{"--config", dir, "--json"}, args...)...)
	data, err := cmd.Output()
	if err != nil || containsSecret(string(data)) || strings.Contains(string(data), "private") || strings.Contains(string(data), "magnet:") {
		t.Fatalf("%s returned an error or private data: %v", args[0], err)
	}
	if v != nil {
		if err := json.Unmarshal(data, v); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBundledPagesCLI(t *testing.T) {
	bin := buildAgentCLI(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "sources.yaml")
	writeCLIFile(t, path, searchPeer(t, bin, 1, []panwire.Hit{
		{Type: "quark", URL: "https://drive.example/s/private-1"},
		{Type: "quark", URL: "https://drive.example/s/private-2"},
	}))
	var probe sourceCheckResult
	searchCLI(t, bin, dir, &probe, "source", "check", "--site", "builtin")
	if !probe.OK || len(probe.Checks) != 1 || probe.Checks[0].Search == nil || probe.Checks[0].Search.Partial || probe.Checks[0].Search.Results != 2 {
		t.Fatal("healthy source with multiple hits looked incomplete")
	}
	hints := []panwire.Hit{{Type: "magnet", URL: "magnet:?xt=urn:btih:" + strings.Repeat("a", 40)}, {Type: "title", Note: "private-title"}}
	writeCLIFile(t, path, searchPeer(t, bin, 6, hints))
	var first searchSummary
	searchCLI(t, bin, dir, &first, "source", "search", "--query", "Harbor Lights")
	if first.Hints != 8 || first.ManifestUnavailable != 4 || first.LoginRequired != 4 || first.NextCursor == "" || !first.Partial || first.Remaining != 2 {
		t.Fatal("missing partial search diagnostics")
	}
	var last panFetchResult
	searchCLI(t, bin, dir, &last, "episode", "fetch", "--source", "pan", "--title", "Harbor Lights", "--cursor", first.NextCursor, "--dry-run")
	if last.Search.LoginRequired != 2 || last.Search.ManifestUnavailable != 2 || last.Search.NextCursor != "" || last.Search.Partial || len(last.Links) != 0 || last.Recorded != 0 {
		t.Fatal("wrong continuation or a hint became a share")
	}
	h := &roundHealth{}
	h.cloud("builtin", pan.SearchReport{Hints: []pan.Hint{{Reason: "login_required"}, {Reason: "manifest_unavailable"}}}, nil)
	row := h.sources["pan_search/builtin"]
	if row.State != "ok" || row.LoginRequired != 1 || row.ManifestUnavailable != 1 {
		t.Fatal("health lost hint counts")
	}
	h.cloud("builtin", pan.SearchReport{Partial: true, Remaining: 4, Next: pan.SearchCursor{Offset: 4}}, nil)
	row = h.sources["pan_search/builtin"]
	stage := health.Stage{}
	stage.ObserveSample(1234, row, time.Minute)
	progress := download.JobStep{To: registry.JobWaiting, Reason: "drive_search_progress"}
	if row.State != "in_progress" || row.Remaining != 4 || stage.ConsecutiveFailures != 0 || stage.LastAttemptAt != 1234 || stage.LastCompleteAt != 0 || downloadIssue(download.RunReport{Steps: []download.JobStep{progress}}) != "" {
		t.Fatal("a normal page was mistaken for failure or completion")
	}
	h.cloud("builtin", pan.SearchReport{Partial: true, Remaining: 4, Next: pan.SearchCursor{Offset: 4, Failed: true}}, nil)
	stage.ObserveSample(1240, h.sources["pan_search/builtin"], time.Minute)
	if stage.ConsecutiveFailures != 1 {
		t.Fatal("real search failure hidden")
	}
	t.Run("cloud-to-bt", func(t *testing.T) {
		f := newV3Run(t, false, v3Torrent("1080p", 2))
		mockDriveSetup(t, "quark")
		client, err := officialDrive(config.Credentials{DataDir: f.dir}, config.Drive{ID: "cloud", Provider: "quark", Official: true, Destination: "0"}, true)
		if err != nil {
			t.Fatal(err)
		}
		account := probeAccount(f.ctx, client)
		if account.State != "authenticated" {
			t.Fatal("fixture account unavailable")
		}
		f.sources = strings.Replace(f.sources, "drives:\n", fmt.Sprintf("drives:\n  - {id: cloud, provider: quark, official: true, account: %q, destination: \"0\"}\n", account.Account), 1)
		f.sources += searchPeer(t, bin, 8, nil)
		f.rules(t, v3Rules("pan, bt", "1080p"))
		f.open(t, "a")
		f.follow(t, 2)
		id := f.plan(t, 2).Created[0].ID
		run := func() { searchCLI(t, bin, f.dir, nil, "download", "run", "--once") }
		run()
		run()
		j := f.jobs(t)[2]
		if j.State != registry.JobWaiting || j.WaitReason == nil || *j.WaitReason != "drive_search_progress" || j.PanCursor == "" || j.NextAttemptAt == nil || len(f.index.counts()) != 0 {
			t.Fatal("did not defer BT after the first four sources", j.State)
		}
		for range 6 {
			run()
			j = f.jobs(t)[2]
			if j.State == registry.JobDownloading {
				break
			}
		}
		if j.State != registry.JobDownloading || j.ID != id || j.PanCursor != "" || f.index.counts()["/api/v1/search/2"] == 0 || f.a.counts()["torrents/add"] != 1 {
			t.Fatal("healthy final page did not fall back to BT once", j.State)
		}
	})
}
