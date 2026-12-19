package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestServeHasServeURLFlag(t *testing.T) {
	cmd := newServeCmd(&globalOptions{})
	f := cmd.Flags().Lookup("serve-url")
	if f == nil {
		t.Fatal("serve 缺少 --serve-url flag：auto 定时器会写死 127.0.0.1，播放器访问不到")
	}
	if !strings.Contains(f.Usage, "Player") || !strings.Contains(f.Usage, "RK_SERVE_URL") {
		t.Errorf("--serve-url 的说明应提醒「必须是播放器可达地址」，实际: %q", f.Usage)
	}
	if f.DefValue != "" {
		t.Errorf("默认值应为 %q，实际 %q", "", f.DefValue)
	}
}

func TestServeURLPriorityAndRedaction(t *testing.T) {
	playback := config.PlaybackRules{ServeURL: " https://nas.test/base/// "}
	t.Setenv("RK_SERVE_URL", "")
	if s := resolveServeURL("", playback); !s.Valid || s.Value != "https://nas.test/base" || s.Source != "playback.serve_url" {
		t.Fatal(s)
	}
	t.Setenv("RK_SERVE_URL", "http://env.test")
	if s := resolveServeURL(" ", playback); s.Value != "http://env.test" || s.Source != "RK_SERVE_URL" {
		t.Fatal(s)
	}
	for _, raw := range []string{"https://user:secret@nas.test", "http://nas.test?token=secret", "https://nas.test/#secret", "http://%secret", "http://localhost.", "http://[::]", "http://nas.test:99999"} {
		s := resolveServeURL(raw, playback)
		if s.Valid || s.Source != "--serve-url" || s.Value != "" || s.Reason == "" || strings.Contains(s.Reason, "secret") {
			t.Fatalf("%q: %+v", raw, s)
		}
	}
}

func TestServeURLWarnings(t *testing.T) {
	t.Setenv("RK_SERVE_URL", "https://user:secret@nas.test")
	dir := writeCLIConfigDir(t)
	for _, jsonFlag := range []string{"--json", "--json=false"} {
		out, stderr, err := runRoot(t, "rules", "validate", "--config", dir, jsonFlag)
		diagnostics := out
		if jsonFlag == "--json=false" {
			diagnostics = stderr
		}
		if err != nil || !strings.Contains(diagnostics, "RK_SERVE_URL") || strings.Contains(out+stderr, "secret") {
			t.Fatalf("%v %s %s", err, out, stderr)
		}
	}
	out, stderr, err := runRoot(t, "episode", "backfill", "--apply", "--config", dir)
	if err == nil || !strings.Contains(err.Error(), "rk episode backfill --serve-url") || strings.Contains(out+stderr+err.Error(), "secret") {
		t.Fatalf("%v %s %s", err, out, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "registry.db")); !os.IsNotExist(err) {
		t.Fatalf("unexpected registry: %v", err)
	}
}

func TestServeURLPreviewWarnings(t *testing.T) {
	env := newFullSeasonEnv(t, episodeNames(2)...)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至2集", episodes: 2})
	seedLandedTitle(t, env, 136283, "黑暗荣耀", 2022, registry.StateAvailable)
	sources := env.writeSources(t)
	dir, root, _ := seedReconcileRegistry(t)
	for _, args := range [][]string{
		{"episode", "backfill", "--config", env.dir, "--media-root", env.mediaRoot, "--sources", sources, "--tmdb-base", env.tmdb.server.URL},
		{"library", "reconcile", "--rebuild", "--config", dir, "--media-root", root},
	} {
		warning := "--apply will fail"
		for _, flag := range []string{"--json", "--json=false"} {
			out, stderr, err := runRoot(t, append(args, flag, "--serve-url", "http://nas.test?token=secret")...)
			if flag != "--json" {
				out += stderr
			}
			if err != nil || strings.Contains(out+stderr, "secret") || !strings.Contains(out, warning) || !strings.Contains(out, "rk "+args[0]+" "+args[1]) {
				t.Fatalf("%v %s %s", err, out, stderr)
			}
		}
	}
}
