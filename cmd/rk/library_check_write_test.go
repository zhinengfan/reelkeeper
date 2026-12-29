package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestLibraryCheckWrite(t *testing.T) {
	dir, root := t.TempDir(), t.TempDir()
	cfg := filepath.Join(dir, "sources.yaml")
	if err := os.WriteFile(cfg, []byte("fntv:\n  media_root: "+root+"\n  strm_zero_mode_root: "+root+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"", filepath.Join(root, "missing")} {
		out, stderr, err := runRoot(t, "library", "check-write", "--config", dir, "--media-root", target, "--json")
		var report checkWriteReport
		if json.Unmarshal([]byte(out), &report) != nil || report.Reader == "" || (err != nil) != (target != "") {
			t.Fatal(out, stderr, err)
		}
		if target == "" && (report.Initial == "" || report.Final != report.Initial || report.Cleanup != "cleaned" || report.Stage != "done") {
			t.Fatal(report)
		}
		if target != "" && report.Error == "" {
			t.Fatal(report)
		}
	}
	for path, want := range map[string]int{root: 0, dir: 1} {
		entries, err := os.ReadDir(path)
		if err != nil || len(entries) != want {
			t.Fatal(entries, err)
		}
	}
}

func TestCheckWriteDirectorySelection(t *testing.T) {
	root, config := t.TempDir(), t.TempDir()
	probe := func(success bool, flags ...string) checkWriteReport {
		t.Helper()
		out, stderr, err := runRoot(t, append([]string{"library", "check-write", "--json", "--config", config, "--media-root", root}, flags...)...)
		var r checkWriteReport
		if (err == nil) != success || json.Unmarshal([]byte(out), &r) != nil || r.RootFallback && len(flags) > 0 {
			t.Fatal(err, out, stderr)
		}
		return r
	}
	if r := probe(true); !r.RootFallback || r.Path != root {
		t.Fatal(r)
	}
	tv := filepath.Join(root, "tv")
	if err := os.MkdirAll(filepath.Join(tv, "show"), 0755); err != nil {
		t.Fatal(err)
	}
	if r := probe(true); r.Path != tv || r.RootFallback || r.DirectoryMode != "0755" {
		t.Fatal(r)
	}
	if r := probe(true, "--subdir", "tv/show"); r.Path != filepath.Join(tv, "show") {
		t.Fatal(r)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(tv, "outside")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", "tv/missing", "../outside", "tv/../tv", ".", tv, "tv/outside"} {
		probe(false, "--subdir", name)
	}
	if entries, err := os.ReadDir(tv); err != nil || len(entries) != 2 {
		t.Fatal(entries, err)
	}
	if err := os.Chmod(tv, 0700); err != nil {
		t.Fatal(err)
	}
	if r := probe(false); r.RootFallback || r.DirectoryMode != "0700" || r.Initial != "" {
		t.Fatal(r)
	}
}

func TestCheckWritePublish(t *testing.T) {
	data, config := t.TempDir(), t.TempDir()
	media, staging := filepath.Join(data, "media"), filepath.Join(data, ".rk-staging")
	if err := os.Mkdir(media, 0755); err != nil {
		t.Fatal(err)
	}
	probe := func(ok bool) {
		t.Helper()
		out, _, err := runRoot(t, "library", "check-write", "--publish", "--json", "--config", config, "--media-root", media)
		var report checkWriteReport
		if (err == nil) != ok || json.Unmarshal([]byte(out), &report) != nil || !ok && report.Stage != "link from download staging" {
			t.Fatalf("publish check: %v %s", err, out)
		}
	}
	probe(true)
	if _, err := os.Lstat(staging); !os.IsNotExist(err) {
		t.Fatal("probe left an empty staging directory")
	}
	if err := os.Symlink(t.TempDir(), staging); err != nil {
		t.Fatal(err)
	}
	probe(false)
	if _, _, err := runRoot(t, "library", "check-write", "--config", config, "--media-root", media); err != nil {
		t.Fatal("playback-only check should not need download storage", err)
	}
}
