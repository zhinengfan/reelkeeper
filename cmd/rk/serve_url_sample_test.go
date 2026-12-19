package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestServeURLSampleBoundaries(t *testing.T) {
	t.Setenv("RK_SERVE_URL", "")
	var hits atomic.Int32
	mock := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer mock.Close()
	origin := strings.Replace(mock.URL, "127.0.0.1", "127.1", 1)
	f := newArtifactVerifyFixture(t)
	const target = "https://NAS.test:8443/hls?tmdb=1&type=tv&season=1&ep=1&sig=secret"
	f.writeArtifact(t, 1, "first", "strm", target, nil)
	path := f.writeArtifact(t, 2, "second", "strm", strings.Replace(target, "tmdb=1", "tmdb=2", 1), nil)
	for _, args := range [][]string{
		{"library", "reconcile", "--rebuild"},
		{"episode", "backfill"},
		{"library", "reconcile"},
		{"rules", "validate"},
		{"status"},
		{"episode", "backfill", "--apply"},
		{"library", "reconcile", "--rebuild", "--apply"},
	} {
		for _, flag := range []string{"--json", "--json=false"} {
			out, stderr, err := runRoot(t, append(args, flag, "--config", f.dir)...)
			text := out + stderr
			apply := args[len(args)-1] == "--apply"
			if (err != nil) != apply {
				t.Fatalf("%v: %v %s", args, err, text)
			}
			if err != nil {
				text += err.Error()
			}
			want := apply || args[0] == "episode" || args[len(args)-1] == "--rebuild"
			if strings.Contains(text, "Reference only") != want || want && !strings.Contains(text, "https://nas.test:8443") || strings.Contains(text, "secret") {
				t.Fatalf("%v: %s", args, text)
			}
		}
	}
	setting := writeSetting{Source: "unset"}
	for _, bad := range []string{
		strings.Replace(target, "NAS.test", "other.test", 1),
		strings.Repeat(" ", 4096) + target,
		"bad", target + "\nother", target + "&ep=2", target + "&invalid=%XX",
		origin + "/hls?tmdb=2&type=tv&season=1&ep=1",
		"https://user:secret@NAS.test:8443/hls?tmdb=2&type=tv&season=1&ep=1",
	} {
		bad = strings.Replace(bad, "tmdb=1", "tmdb=2", 1)
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		hint := setting.sampleHint(context.Background(), f.st, f.mediaRoot, "")
		if hint != "" {
			t.Fatalf("unexpected hint %q", hint)
		}
	}
	if hits.Load() != 0 {
		t.Fatal("sample probed server")
	}
}

func TestServeURLSampleIdentityAndLimit(t *testing.T) {
	f := newArtifactVerifyFixture(t)
	setting := writeSetting{Source: "unset"}
	const line = "https://[2001:db8::1]:8443/hls?tmdb=%d&type=tv&season=1&ep=1"
	for i := 1; i <= 3; i++ {
		f.writeArtifact(t, int64(i), fmt.Sprint(i), "strm", fmt.Sprintf(line, i), nil)
	}
	f.writeArtifact(t, 4, "ignored", "strm", "bad", nil)
	hint := func() string { return setting.sampleHint(context.Background(), f.st, f.mediaRoot, "") }
	if !strings.Contains(hint(), "https://[2001:db8::1]:8443") {
		t.Fatal(hint())
	}
	path := *f.artifacts(t)[0].Path
	if err := os.WriteFile(path, []byte(fmt.Sprintf(line, 99)), 0600); err != nil {
		t.Fatal(err)
	}
	if hint() != "" {
		t.Fatal("identity mismatch")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if hint() != "" {
		t.Fatal("missing file")
	}
	other := filepath.Join(f.dir, "other.strm")
	if err := os.WriteFile(other, []byte(fmt.Sprintf(line, 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, path); err != nil {
		t.Fatal(err)
	}
	if hint() != "" {
		t.Fatal("link")
	}
}

func TestServeURLApplyHintFallback(t *testing.T) {
	t.Setenv("RK_SERVE_URL", "")
	f := newArtifactVerifyFixture(t)
	path := f.writeArtifact(t, 1, "show", "strm", "https://nas.test/hls?tmdb=1&type=tv&season=1&ep=1", nil)
	for _, cmd := range [][]string{{"episode", "backfill"}, {"library", "reconcile", "--rebuild"}} {
		for _, extra := range [][]string{{"--serve-url", "https://user:secret@bad.test"}, {"--media-root", filepath.Join(f.dir, "absent")}} {
			args := append([]string{"--config", f.dir, "--apply"}, extra...)
			out, stderr, err := runRoot(t, append(cmd, args...)...)
			if err == nil || !strings.Contains(err.Error(), "serve_url") || strings.Contains(out+stderr+err.Error(), "secret") || strings.Contains(err.Error(), "Reference only") {
				t.Fatalf("%v: %s %s %v", cmd, out, stderr, err)
			}
		}
	}
	if err := os.WriteFile(path, []byte("http://user:secret@nas.test/hls?tmdb=1&type=tv&season=1&ep=1"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range [][]string{{"episode", "backfill"}, {"library", "reconcile", "--rebuild"}} {
		out, stderr, err := runRoot(t, append(cmd, "--config", f.dir, "--apply")...)
		if err == nil || !strings.Contains(err.Error(), "serve_url is empty") || strings.Contains(out+stderr+err.Error(), "secret") || strings.Contains(err.Error(), "Reference only") {
			t.Fatal(out, stderr, err)
		}
	}
}

func TestServeURLApplyRejectsWithoutUsableRegistry(t *testing.T) {
	t.Setenv("RK_SERVE_URL", "")
	dir := writeCLIConfigDir(t)
	root := t.TempDir()
	db := filepath.Join(dir, "registry.db")
	for _, broken := range []bool{false, true} {
		if broken {
			if err := os.WriteFile(db, []byte("not sqlite"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		before, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, cmd := range [][]string{{"episode", "backfill"}, {"library", "reconcile", "--rebuild"}} {
			_, _, err := runRoot(t, append(cmd, "--config", dir, "--media-root", root, "--apply")...)
			want := "serve_url is empty"
			if !broken && cmd[0] == "library" {
				want = "registry"
			}
			if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "Reference only") {
				t.Fatalf("%v: %v", cmd, err)
			}
		}
		after, err := os.ReadDir(dir)
		if err != nil || len(after) != len(before) {
			t.Fatalf("unexpected files: %v %v", after, err)
		}
		if broken {
			if data, err := os.ReadFile(db); err != nil || string(data) != "not sqlite" {
				t.Fatal("registry changed", err)
			}
		}
	}
}
