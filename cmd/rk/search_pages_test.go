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
	return searchPagePeer(t, bin, count, func(int) (string, []panwire.Hit) { return panwire.OK, hits })
}

func searchPagePeer(t *testing.T, bin string, count int, page func(int) (string, []panwire.Hit)) string {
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
		status, hits := page(start)
		group := ids[start:min(count, start+panwire.MaxSources)]
		raw, _ := json.Marshal(group)
		res := panwire.Response{Protocol: panwire.Protocol(), Commit: commit}
		for _, id := range group {
			res.Sources = append(res.Sources, panwire.Outcome{ID: id, Status: status, Hits: hits})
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

func failedPanPage(t *testing.T, bin, dir string, args []string, jsonMode bool) []byte {
	t.Helper()
	flags := []string{"--config", dir}
	if jsonMode {
		flags = append(flags, "--json")
	}
	cmd := exec.Command(bin, append(flags, args...)...)
	data, err := cmd.Output()
	exit, ok := err.(*exec.ExitError)
	if !ok || exit.ExitCode() != 1 {
		t.Fatalf("expected failed page, got %v", err)
	}
	for _, out := range []string{string(data), string(exit.Stderr)} {
		if containsSecret(out) || strings.Contains(out, "private-") || strings.Contains(out, "drive.example") {
			t.Fatal("private share in failure report")
		}
	}
	return data
}

func TestPanFetchRelativeConfigCLI(t *testing.T) {
	bin := buildAgentCLI(t)
	for _, mode := range []string{"directory", "yaml", "environment"} {
		t.Run(mode, func(t *testing.T) {
			env := newPanEpisodeEnv(t, panFixtureBody)
			dir := "./" + filepath.Base(env.dir)
			args := []string{"episode", "fetch", "--source", "pan", "--title", env.opts().title, "--json"}
			switch mode {
			case "directory":
				args = append(args, "--config", dir)
			case "yaml":
				args = append(args, "--config", dir+"/sources.yaml")
			}
			db := filepath.Join(env.dir, "registry.db")
			for _, dry := range []bool{true, false, false} {
				cmd := exec.Command(bin, args...)
				cmd.Dir = filepath.Dir(env.dir)
				cmd.Env = []string{"HOME=" + env.dir}
				if mode == "environment" {
					cmd.Env = append(cmd.Env, "RK_CONFIG="+dir)
				}
				if dry {
					cmd.Args = append(cmd.Args, "--dry-run")
				}
				out, err := cmd.Output()
				var result panFetchResult
				if err != nil || json.Unmarshal(out, &result) != nil || result.Total != 4 || result.DryRun != dry {
					t.Fatalf("unexpected search result for dry-run=%t: %v", dry, err)
				}
				if dry {
					if _, err := os.Stat(db); !os.IsNotExist(err) {
						t.Fatal("preview created a registry")
					}
					continue
				}
				if total, unique := countPanSources(t, db); total != 3 || unique != 3 {
					t.Fatalf("recorded %d rows for %d unique shares", total, unique)
				}
			}
		})
	}
}

func TestPanFetchFailedPageCLI(t *testing.T) {
	bin := buildAgentCLI(t)
	for _, failure := range []string{"timeout", "filtered"} {
		for _, dry := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/dry=%t", failure, dry), func(t *testing.T) {
				dir := t.TempDir()
				sources := searchPagePeer(t, bin, 6, func(start int) (string, []panwire.Hit) {
					if start == 0 {
						if failure == "timeout" {
							return panwire.Timeout, nil
						}
						return panwire.OK, []panwire.Hit{{Type: "quark", URL: "https://drive.example/s/private-rejected", Note: "Harbor Lights 竖屏短剧", Password: "private-code"}}
					}
					return panwire.OK, []panwire.Hit{{Type: "aliyun", URL: "https://drive.example/s/private-result", Note: "Harbor Lights 1080p", Password: "private-code"}}
				})
				writeCLIFile(t, filepath.Join(dir, "sources.yaml"), sources)
				args := []string{"episode", "fetch", "--source", "pan", "--title", "Harbor Lights"}
				if dry {
					args = append(args, "--dry-run")
				}
				var first panFetchResult
				if err := json.Unmarshal(failedPanPage(t, bin, dir, args, true), &first); err != nil {
					t.Fatal("missing failure progress", err)
				}
				cursor := first.Search.NextCursor
				if cursor == "" || !first.Search.Partial || first.Search.Remaining != 2 || first.Recorded != 0 || len(first.Links) != 0 || len(first.Search.Sources) != 4 {
					t.Fatal("first page lost progress or reported a write")
				}
				if !strings.Contains(string(failedPanPage(t, bin, dir, args, false)), "next_cursor="+cursor) {
					t.Fatal("terminal output lost continuation")
				}
				if _, err := os.Stat(filepath.Join(dir, "registry.db")); !os.IsNotExist(err) {
					t.Fatal("failed search created a registry")
				}
				var last panFetchResult
				searchCLI(t, bin, dir, &last, append(args, "--cursor", cursor)...)
				if last.Search.NextCursor != "" || last.Search.Remaining != 0 || last.Search.Partial != (failure == "timeout") || len(last.Search.Sources) != 2 || len(last.Links) != 1 || last.Links[0].Provider != "aliyun" {
					t.Fatal("did not resume at the two healthy sources")
				}
				if dry {
					if last.Recorded != 0 || last.Links[0].SourceID != 0 || last.NextStep != "" {
						t.Fatal("preview suggested a stored share")
					}
					if _, err := os.Stat(filepath.Join(dir, "registry.db")); !os.IsNotExist(err) {
						t.Fatal("preview created a registry")
					}
				} else if last.Recorded != 1 || last.Links[0].SourceID <= 0 || strings.Contains(last.NextStep, "--share-id") || !strings.Contains(last.NextStep, "--file") {
					t.Fatal("expected one recorded share with directory handoff instructions")
				} else if n, unique := countPanSources(t, filepath.Join(dir, "registry.db")); n != 1 || unique != 1 {
					t.Fatal("continuation did not register exactly one unique source")
				}
			})
		}
	}
}

func TestPanFetchMixedDeliveryCLI(t *testing.T) {
	bin := buildAgentCLI(t)
	dir := t.TempDir()
	writeCLIFile(t, filepath.Join(dir, "sources.yaml"), searchPeer(t, bin, 1, []panwire.Hit{
		{Type: "quark", URL: "https://drive.example/s/private-q", Note: "Harbor Lights 1080p"},
		{Type: "baidu", URL: "https://drive.example/s/private-b", Note: "Harbor Lights 1080p"},
		{Type: "aliyun", URL: "https://drive.example/s/private-a", Note: "Harbor Lights 1080p"},
	}))
	cmd := exec.Command(bin, "--config", dir, "episode", "fetch", "--source", "pan", "--title", "Harbor Lights")
	data, err := cmd.Output()
	text := string(data)
	if err != nil || containsSecret(text) || strings.Contains(text, "private-") || strings.Contains(text, "drive.example") {
		t.Fatal("expected a mixed search receipt without links", err)
	}
	for _, want := range []string{"provider=baidu", "provider=quark", "provider=aliyun", "--file", "--share-id", "registered=3"} {
		if strings.Count(text, want) != 1 {
			t.Errorf("expected one %s in search receipt", want)
		}
	}
}

func TestPanFetchRequiresCompletedPage(t *testing.T) {
	bin := buildAgentCLI(t)
	sources := searchPeer(t, bin, 6, []panwire.Hit{{
		Type: "quark", URL: "https://drive.example/s/private-result", Note: "Harbor Lights 1080p",
	}})
	args := []string{"episode", "fetch", "--source", "pan", "--title", "Harbor Lights"}
	for _, obstacle := range []string{"selection.pan.yaml", "downloads"} {
		t.Run(obstacle, func(t *testing.T) {
			dir := t.TempDir()
			writeCLIFile(t, filepath.Join(dir, "sources.yaml"), sources)
			createEmptyRegistry(t, dir)
			path := filepath.Join(dir, obstacle)
			writeCLIFile(t, path, "[")
			for _, asJSON := range []bool{false, true} {
				if data := failedPanPage(t, bin, dir, args, asJSON); len(data) != 0 {
					t.Errorf("unfinished page advertised continuation (json=%t)", asJSON)
				}
			}
			if n, _ := countPanSources(t, filepath.Join(dir, "registry.db")); n != 0 {
				t.Fatal("unfinished page saved a share")
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			var first panFetchResult
			searchCLI(t, bin, dir, &first, args...)
			if first.Recorded != 1 || first.Search.NextCursor == "" || first.Search.Remaining != 2 {
				t.Fatal("could not complete the original page after repair")
			}
		})
	}
}
