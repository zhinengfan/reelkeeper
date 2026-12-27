package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
)

// TestJSONFlagMarksReportStream pins the --json wiring in the root's
// PersistentPreRunE: with --json the CLI marks stdout as the machine-readable
// report stream, so a log write-failure note stays on stderr only (internal/log
// covers the note path itself); without --json the stdout fallback stays
// available. Mutating root.go's SetReportStdout(opts.json) to a constant makes
// this test fail.
func TestJSONFlagMarksReportStream(t *testing.T) {
	rklog.SetReportStdout(false)
	t.Cleanup(func() { rklog.SetReportStdout(false) })

	dir := t.TempDir()
	if _, _, err := runRoot(t, "queue", "pending", "--config", dir, "--json"); err != nil {
		t.Fatalf("rk queue pending --json: %v", err)
	}
	if !rklog.ReportStdout() {
		t.Error("--json did not mark stdout as the report stream")
	}

	rklog.SetReportStdout(false)
	if _, _, err := runRoot(t, "queue", "pending", "--config", dir); err != nil {
		t.Fatalf("rk queue pending: %v", err)
	}
	if rklog.ReportStdout() {
		t.Error("stdout marked as the report stream without --json")
	}
}

// TestRemoteTargetIsUnknownFlag pins that rk carries no --server flag: a remote
// target is refused by the CLI's own unknown-flag handling (no dedicated error
// path), and no local database is created for it.
func TestRemoteTargetIsUnknownFlag(t *testing.T) {
	dir := t.TempDir()
	_, _, err := runRoot(t, "queue", "pending", "--server", "http://127.0.0.1:1", "--config", dir)
	if err == nil || !strings.Contains(err.Error(), "unknown flag") || !strings.Contains(err.Error(), "--server") {
		t.Errorf("remote target error = %v, want unknown flag --server", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "registry.db")); !os.IsNotExist(err) {
		t.Fatalf("local database stat = %v, want no database", err)
	}
}

func TestRootHelpCommands(t *testing.T) {
	out, _, err := runRoot(t, "--help")
	if err != nil {
		t.Fatal(err)
	}
	_, commands, _ := strings.Cut(out, "Available Commands:\n")
	commands, _, _ = strings.Cut(commands, "\n\n")
	listed := map[string]bool{}
	for _, line := range strings.Split(commands, "\n") {
		if fields := strings.Fields(line); len(fields) > 0 {
			listed[fields[0]] = true
		}
	}
	for _, name := range []string{
		"agent", "panel", "artifact", "auto", "completion", "db", "discover", "doctor", "download",
		"episode", "events", "help", "library", "match", "queue", "rules", "scan",
		"serve", "source", "status", "version",
	} {
		if !listed[name] {
			t.Errorf("rk --help missing command %q", name)
		}
	}
}

// TestHelpDoesNotListServerFlag pins that `rk --help` no longer advertises
// --server: a flag that can never work does not belong in the help output.
func TestHelpDoesNotListServerFlag(t *testing.T) {
	stdout, _, err := runRoot(t, "--help")
	if err != nil {
		t.Fatalf("rk --help: %v", err)
	}
	if strings.Contains(stdout, "--server") {
		t.Errorf("rk --help still lists --server:\n%s", stdout)
	}
}

func newRootCmd() *cobra.Command {
	return buildRootCmd(new(bool))
}

func TestRootBinary(t *testing.T) {
	dir := t.TempDir()
	bin := cliBinary(filepath.Join(dir, "rk"))
	if log, err := exec.Command("go", "build", "-mod=readonly", "-buildvcs=false", "-ldflags", "-X main.buildVersion=v1.2.3 -X main.buildCommit=abc123", "-o", string(bin), ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, log)
	}
	platform := runtime.GOOS + "/" + runtime.GOARCH
	for _, args := range [][]string{{"download", "--help"}, {"download", "cancel", "--help"}} {
		out, diag := bin.run(t, dir, 0, args...)
		if diag != "" || !strings.Contains(out, "keeps the torrent and files") || !strings.Contains(out, "updates the file selection on the shared torrent") {
			t.Fatalf("%v: %q %q", args, out, diag)
		}
	}
	for _, arg := range []string{"version", "--version"} {
		out, diag := bin.run(t, dir, 0, arg)
		if out != "rk v1.2.3 commit=abc123 dirty=unknown platform="+platform+"\n" || diag != "" {
			t.Fatalf("%s: %q %q", arg, out, diag)
		}
		out, diag = bin.run(t, dir, 0, arg, "--json")
		var fields map[string]any
		if json.Unmarshal([]byte(out), &fields) != nil || fields["version"] != "v1.2.3" || fields["commit"] != "abc123" || fields["platform"] != platform || fields["dirty"] != nil || len(fields) != 4 || diag != "" {
			t.Fatalf("%s --json: %q %q", arg, out, diag)
		}
	}
	for _, args := range [][]string{
		{"-v"}, {"unknown"}, {"library", "unknown"}, {"version", "extra"}, {"--log-level=bad", "version"},
		{"library", "list", "--withdrawn", "--exclude-withdrawn"},
		{"library", "list", "--limit", "0"},
		{"library", "show", "--title", "1", "--episodes", "--range", "5-2"},
		{"library", "cleanup", "--apply"},
		{"artifact", "verify", "--depth", "unknown"},
		{"episode", "backfill", "--limit", "-1"},
		{"episode", "fetch", "--source", "unknown"},
		{"rules", "apply"},
		{"source", "check", "--all"},
		{"queue", "resolve", "bad"},
		{"download", "why"}, {"download", "cancel"}, {"download", "run"}, {"download", "show"}, {"download", "list", "--limit", "-1"}, {"download", "retry"},
		{"library", "save", "enable", "--tmdb", "-1"}, {"library", "save", "status"}, {"library", "save", "pause"}, {"library", "save", "cancel"},
	} {
		out, diag := bin.run(t, dir, 2, args...)
		if out != "" || !strings.HasPrefix(diag, "error: ") || strings.Count(diag, "error: ") != 1 {
			t.Fatalf("%v: %q %q", args, out, diag)
		}
	}

	if _, err := os.Stat(filepath.Join(dir, "registry.db")); !os.IsNotExist(err) {
		t.Fatalf("invalid arguments touched registry: %v", err)
	}
	for _, tc := range []struct {
		root string
		code int
	}{{"relative", 2}, {filepath.Join(dir, "missing"), 1}} {
		out, diag := bin.run(t, dir, tc.code, "library", "check-write", "--media-root", tc.root, "--json")
		var report checkWriteReport
		if json.Unmarshal([]byte(out), &report) != nil || report.Error == "" || diag != "" {
			t.Fatalf("check-write: %q %q", out, diag)
		}
	}
	t.Run("verbose", bin.checkVerbose)
	t.Run("shared permissions", func(t *testing.T) {
		f := newArtifactVerifyFixture(t)
		shared := map[string]os.FileMode{filepath.Join(f.dir, "sources.yaml"): 0777, f.dbPath: 0700}
		for path, mode := range shared {
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
		}
		out, diag := bin.run(t, f.dir, 0, "status", "--json")
		if !json.Valid([]byte(out)) || strings.Contains(out, "storage.permissions") {
			t.Fatal("permission warning contaminated the JSON report")
		}
		if strings.Count(diag, "storage.permissions") != 2 || strings.Contains(diag, f.dir) ||
			!strings.Contains(diag, `"area":"configuration"`) || !strings.Contains(diag, `"area":"registry"`) {
			t.Fatal("expected one redacted warning per shared file type on stderr")
		}
		for path, mode := range shared {
			if info, err := os.Stat(path); err != nil || info.Mode().Perm() != mode {
				t.Fatal("status changed file permissions")
			}
		}
	})
	t.Run("partial discovery", func(t *testing.T) {
		blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) }))
		defer blocked.Close()
		t.Setenv("TMDB_API_KEY", "cli-test-key")
		args := []string{"discover", "pull", "--source", "all", "--douban-base", blocked.URL, "--tmdb-base", discoverCLITMDBStub(t).URL, "--bangumi-base", discoverCLIBangumiStub(t).URL, "--mikan-base", discoverCLIMikanStub(t).URL, "--limit", "1", "--log-level", "error"}
		out, diag := bin.run(t, t.TempDir(), 1, args...)
		if !strings.Contains(out, "Available through episode 4") || !strings.Contains(out, "pulled=3") || !strings.Contains(diag, "403") || strings.Contains(diag, "partial failure") {
			t.Fatalf("partial discovery: %q %q", out, diag)
		}
		out, diag = bin.run(t, t.TempDir(), 0, append(args, "--json")...)
		if !json.Valid([]byte(out)) || !strings.Contains(out, "Available through episode 4") || !strings.Contains(out, "403") || !strings.Contains(diag, "warn:") {
			t.Fatalf("partial JSON: %q %q", out, diag)
		}
	})
	library := inventoryDir(t)
	out, diag := bin.run(t, library, 2, "library", "show", "--title", "同名")
	if out != "" || !strings.Contains(diag, `"同名" matches multiple titles (10, 20)`) || strings.Count(diag, "error: ") != 1 {
		t.Fatalf("ambiguous title: %q %q", out, diag)
	}
	out, diag = bin.run(t, library, 0, "library", "list", "--search", "同名", "--json")
	var report inventoryReport
	if json.Unmarshal([]byte(out), &report) != nil || len(report.Rows) != 2 || strings.Count(out, "同名") != 2 || diag != "" {
		t.Fatalf("library list: %q %q", out, diag)
	}
}

func TestConfigEnvironmentAndOverride(t *testing.T) {
	env, explicit := t.TempDir(), t.TempDir()
	t.Setenv("RK_CONFIG", filepath.Join(env, "custom.yml"))
	for _, tc := range []struct {
		dir   string
		flags []string
	}{{env, nil}, {explicit, []string{"--config", explicit}}} {
		for _, args := range [][]string{{"status"}, {"artifact", "verify"}, {"library", "list"}, {"library", "state"}, {"db", "check"}} {
			_, _, err := runRoot(t, append(args, tc.flags...)...)
			path := filepath.Join(tc.dir, "registry.db")
			if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "RK_CONFIG") || !strings.Contains(err.Error(), "mount") {
				t.Errorf("%v: %v", args, err)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("%s created", path)
			}
		}
	}
}

func TestAbsentConfigDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "absent")
	t.Setenv("RK_CONFIG", dir)
	for _, args := range [][]string{{"library", "list"}, {"library", "state"}, {"library", "withdraw", "--list"}, {"library", "restore", "--list"}, {"db", "snapshot"}, {"db", "check"}, {"status"}} {
		out, stderr, err := runRoot(t, args...)
		if err == nil {
			t.Fatalf("%v succeeded", args)
		}
		diagnostic := out + stderr + err.Error()
		if !strings.Contains(diagnostic, filepath.Join(dir, "registry.db")) || !strings.Contains(diagnostic, "RK_CONFIG") {
			t.Errorf("%v: %s", args, diagnostic)
		}
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("created config directory")
	}
}
