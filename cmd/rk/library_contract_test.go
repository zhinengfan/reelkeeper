package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

type cliBinary string

func (bin cliBinary) run(t *testing.T, dir string, exit int, args ...string) (string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, string(bin), append([]string{"--config", dir}, args...)...)
	cmd.Dir = dir
	var out, diag bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &diag
	err := cmd.Run()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != exit {
		t.Fatalf("rk %v: %v, want exit %d\nstdout: %s\nstderr: %s", args, err, exit, &out, &diag)
	}
	return out.String(), diag.String()
}

type contractResponse struct {
	Contract, Command, Mode, Status string
	Summary                         map[string]int
	Errors                          []struct {
		Code      string
		Retryable bool
	}
	Results []struct {
		ID      int64 `json:"tmdb_id"`
		Outcome string
		Reason  string `json:"reason_code"`
		Changed bool
		Items   []struct {
			ID      string `json:"item_id"`
			Action  string
			Path    string
			Outcome string
		}
	}
}

func (bin cliBinary) result(t *testing.T, dir string, exit int, status string, command string, args ...string) contractResponse {
	t.Helper()
	out, diag := bin.run(t, dir, exit, append([]string{"library", command}, args...)...)
	var r contractResponse
	if err := json.Unmarshal([]byte(out), &r); err != nil || r.Contract != "rk.library.v1" ||
		r.Command != command || r.Status != status || r.Summary == nil || r.Results == nil || r.Errors == nil {
		t.Fatalf("invalid %s response, want %s: %v\nstdout: %s\nstderr: %s", command, status, err, out, diag)
	}
	if r.Mode != "" && r.Mode != "list" {
		counts := map[string]int{"unchanged": 0, "failed": 0, "not_run": 0}
		if r.Mode == "apply" {
			counts["succeeded"] = 0
		} else {
			counts["planned"] = 0
		}
		for _, target := range r.Results {
			if _, ok := counts[target.Outcome]; !ok || target.Items == nil {
				t.Fatalf("bad target in %s", out)
			}
			counts[target.Outcome]++
		}
		counts["requested"] = len(r.Results)
		for field, want := range counts {
			if got, ok := r.Summary[field]; !ok || got != want {
				t.Fatalf("want %s=%d in %s", field, want, out)
			}
		}
	}
	return r
}

func TestLibraryCLIContract(t *testing.T) {
	bin := cliBinary(filepath.Join(t.TempDir(), "rk"))
	if log, err := exec.Command("go", "build", "-mod=readonly", "-o", string(bin), ".").CombinedOutput(); err != nil {
		t.Fatalf("build rk: %v\n%s", err, log)
	}
	for _, command := range []string{"withdraw", "restore"} {
		t.Run(command, func(t *testing.T) {
			f := newWithdrawFixture(t)
			file := f.seedStable(t, 1, 1)
			for _, args := range [][]string{
				{"--json", "--badflag", "library", command},
				{"library", "--badflag", command, "--json"},
				{"--log-level=invalid", "library", command, "--json"},
			} {
				out, diag := bin.run(t, f.dir, 2, args...)
				var r contractResponse
				if json.Unmarshal([]byte(out), &r) != nil || r.Contract != "rk.library.v1" || r.Command != command ||
					r.Status != "rejected" || len(r.Errors) != 1 || r.Errors[0].Code != "invalid_argument" || diag != "" {
					t.Fatalf("global options %v: %s %s", args, out, diag)
				}
			}
			for _, args := range [][]string{
				{"--badflag", "--json"}, {"--json", "--badflag"}, {"--yes", "--json"},
				{"--log-level", "invalid", "--json"}, {"--list", "--apply", "--json"},
				{"--tmdb-ids=72896,0,,abc", "--apply", "--json"},
				{"--tmdb-ids=72896", "--title=72896", "--apply", "--json"},
				{"--title=72896", "--title=72896", "--apply", "--json"},
				{"--title=72896", "--season=0", "--episode=0", "--apply", "--json"},
				{"--title=72896", "--apply", "stray", "--json"},
			} {
				got := bin.result(t, f.dir, 2, "rejected", command, args...)
				if len(got.Errors) == 0 || got.Errors[0].Code == "" || got.Errors[0].Retryable {
					t.Fatalf("usage error for %v: %+v", args, got)
				}
			}
			args := []string{"--tmdb-ids", "72896,33,072896,44", "--json", "--apply"}
			if command == "withdraw" {
				args = append(args, "--media-root", filepath.Join(f.dir, "missing"))
			}
			bad := bin.result(t, f.dir, 2, "rejected", command, args...)
			if len(bad.Results) != 3 || len(bad.Errors) != 0 || bad.Summary["not_run"] != 3 {
				t.Fatalf("batch rejection: %+v", bad)
			}
			for i, id := range []int64{72896, 33, 44} {
				want := "title_not_found"
				if i == 0 {
					want = "batch_rejected"
				}
				if row := bad.Results[i]; row.ID != id || row.Reason != want || row.Changed || len(row.Items) > 0 {
					t.Fatalf("rejected target %d: %+v", id, row)
				}
			}
			f.checkUntouched(t, file)
			list := bin.result(t, f.dir, 0, "success", command, "--list", "--json")
			if _, hasDeletes := list.Summary["deleted"]; hasDeletes || list.Mode != "list" || len(list.Results) != 0 {
				t.Fatalf("empty list: %+v", list)
			}
			bin.checkGolden(t, f.dir, command, "help", "--help")
			preview := []string{"--title=72896"}
			if command == "withdraw" {
				preview = append(preview, "--media-root", f.mediaRoot)
			}
			bin.checkGolden(t, f.dir, command, "preview", preview...)
			preview = append(preview, "--apply=false", "--json")
			r := bin.result(t, f.dir, 0, "preview", command, preview...)
			if r.Mode != "preview" || len(r.Results) != 1 || r.Results[0].Changed {
				t.Fatalf("preview: %+v", r)
			}
			f.checkUntouched(t, file)
		})
	}
	t.Run("saved-plan", bin.checkSavedPlan)
	t.Run("plan-export", bin.checkPlanExport)
	t.Run("replaced-media-root", func(t *testing.T) {
		f := newWithdrawFixture(t)
		file := f.seedStable(t, 1, 1)
		plan := filepath.Join(f.dir, "p.json")
		bin.result(t, f.dir, 0, "preview", "withdraw", "--title=72896", "--media-root", f.mediaRoot, "--plan-out", plan, "--json")
		old := filepath.Join(f.dir, "detached")
		if err := os.Rename(f.mediaRoot, old); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(f.mediaRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"--plan", plan, "--json"}, {"--plan", plan, "--json", "--apply"}} {
			r := bin.result(t, f.dir, 2, "rejected", "withdraw", args...)
			if len(r.Errors) != 1 || r.Errors[0].Code != "root_changed" || r.Errors[0].Retryable ||
				len(r.Results) != 1 || r.Results[0].Reason != "batch_rejected" {
				t.Fatalf("expected one batch error: %+v", r)
			}
		}
		if _, err := os.Stat(old + strings.TrimPrefix(file, f.mediaRoot)); err != nil || len(f.markers(t)) != 0 {
			t.Fatalf("stale plan changed library: %v", err)
		}
	})
	t.Run("decimal-episodes", func(t *testing.T) {
		f := newWithdrawFixture(t)
		eight := f.seedStable(t, 1, 8)
		ten := f.seedStable(t, 1, 10)
		args := []string{"--title=72896", "--season=01", "--episode=010", "--apply", "--json"}
		bin.result(t, f.dir, 0, "success", "withdraw", append(args, "--media-root", f.mediaRoot)...)
		if _, err := os.Stat(eight); err != nil {
			t.Fatalf("episode 8: %v", err)
		}
		if _, err := os.Stat(ten); !os.IsNotExist(err) {
			t.Fatalf("episode 10 retained: %v", err)
		}
		bin.result(t, f.dir, 0, "success", "restore", "--title=72896", "--season=1", "--episode=10", "--apply", "--json")
		if len(f.markers(t)) != 0 {
			t.Fatal("episode 10 still marked")
		}
	})
	t.Run("read-only", bin.checkReadOnly)
	t.Run("warning-on-stderr", func(t *testing.T) {
		f := newWithdrawFixture(t)
		parent := filepath.Dir(f.expectedPath(t, 1, 1))
		if err := os.MkdirAll(filepath.Dir(parent), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(parent, []byte("not a directory"), 0o600); err != nil {
			t.Fatal(err)
		}
		out, diag := bin.run(t, f.dir, 0, "library", "withdraw", "--title=72896", "--media-root", f.mediaRoot, "--json")
		if !json.Valid([]byte(out)) || !strings.Contains(diag, parent) {
			t.Fatalf("warning: stdout=%q stderr=%q", out, diag)
		}
	})
	t.Run("local-failure", bin.checkLocalFailure)
	t.Run("signal-during-output", bin.checkSignalDuringOutput)
	t.Run("other-commands", bin.checkOtherCommands)
}

func (bin cliBinary) checkReadOnly(t *testing.T) {
	f := newWithdrawFixture(t)
	f.seedStable(t, 1, 1)
	if err := f.env.st.Close(); err != nil {
		t.Fatal(err)
	}
	plan := filepath.Join(t.TempDir(), "p.json")
	withdraw := []string{"--title=72896", "--json", "--media-root", f.mediaRoot}
	bin.result(t, f.dir, 0, "preview", "withdraw", append(withdraw, "--plan-out", plan)...)
	if err := os.Chmod(f.dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.dir, 0o755) })
	if err := os.Chmod(filepath.Join(f.dir, "registry.db"), 0o444); err != nil {
		t.Fatal(err)
	}
	empty := t.TempDir()
	before := registrySnapshot(t, f.dir)
	for _, command := range []string{"withdraw", "restore"} {
		bin.result(t, empty, 1, "failed", command, "--list", "--json")
		bin.result(t, f.dir, 0, "success", command, "--list", "--json")
	}
	bin.result(t, f.dir, 0, "preview", "withdraw", withdraw...)
	bin.result(t, f.dir, 0, "preview", "withdraw", "--plan", plan, "--json")
	bin.result(t, f.dir, 0, "preview", "restore", "--title=72896", "--json")
	if files, err := os.ReadDir(empty); err != nil || len(files) != 0 {
		t.Fatalf("missing registry: %v, %v", files, err)
	}
	if after := registrySnapshot(t, f.dir); !maps.Equal(before, after) {
		t.Fatalf("read-only commands changed files: before=%v after=%v", before, after)
	}
}

func (bin cliBinary) checkGolden(t *testing.T, dir, command, name string, args ...string) {
	t.Helper()
	out, _ := bin.run(t, dir, 0, append([]string{"library", command}, args...)...)
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		out = strings.ReplaceAll(out, resolved, "<config>")
	}
	got := strings.ReplaceAll(out, dir, "<config>")
	got = regexp.MustCompile(`elapsed=[0-9.µsmh]+`).ReplaceAllString(got, "elapsed=<duration>")
	path := filepath.Join("testdata", command+"-"+name+".golden")
	want, err := os.ReadFile(path)
	if err != nil || string(want) != got {
		t.Errorf("%s: %v, got:\n%s", path, err, got)
	}
}

func (bin cliBinary) checkPlanExport(t *testing.T) {
	f := newWithdrawFixture(t)
	file := f.seedStable(t, 1, 1)
	dir := t.TempDir()
	path := filepath.Join(dir, "p.json")
	args := []string{"library", "withdraw", "--title=72896", "--media-root", f.mediaRoot, "--json", "--plan-out"}
	for _, tc := range []struct {
		name, path, status, code string
		exit                     int
	}{
		{"directory", dir, "rejected", "plan_exists", 2},
		{"missing-parent", filepath.Join(dir, "missing", "p.json"), "partial", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := bin.result(t, f.dir, tc.exit, tc.status, "withdraw", append(args[2:], tc.path)...)
			if len(r.Errors) != 1 || r.Errors[0].Code == "" || (tc.code != "" && r.Errors[0].Code != tc.code) {
				t.Fatalf("export failure: %+v", r)
			}
		})
	}
	args = append(args, path)
	var cmds [2]*exec.Cmd
	var out [2]bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for i := range cmds {
		cmds[i] = exec.CommandContext(ctx, string(bin), append([]string{"--config", f.dir}, args...)...)
		cmds[i].Dir, cmds[i].Stdout = f.dir, &out[i]
		if err := cmds[i].Start(); err != nil {
			t.Fatal(err)
		}
	}
	exits := map[int]string{}
	for i, cmd := range cmds {
		_ = cmd.Wait()
		exits[cmd.ProcessState.ExitCode()] = out[i].String()
	}
	var bad contractResponse
	if !json.Valid([]byte(exits[0])) || json.Unmarshal([]byte(exits[2]), &bad) != nil ||
		bad.Status != "rejected" || len(bad.Errors) != 1 || bad.Errors[0].Code != "plan_exists" {
		t.Fatalf("concurrent export: %v", exits)
	}
	bin.result(t, f.dir, 0, "preview", "withdraw", "--plan", path, "--json")
	f.checkUntouched(t, file)
}

func (bin cliBinary) checkSavedPlan(t *testing.T) {
	f := newWithdrawFixture(t)
	file := f.seedStable(t, 1, 1)
	plan := filepath.Join(f.dir, "p.json")
	save := []string{"--title=72896", "--media-root", f.mediaRoot, "--plan-out", plan, "--json"}
	first := bin.result(t, f.dir, 0, "preview", "withdraw", save...)
	if first.Mode != "preview" || len(first.Results) != 1 || len(first.Results[0].Items) == 0 {
		t.Fatalf("preview: %+v", first)
	}
	again := bin.result(t, f.dir, 2, "rejected", "withdraw", save...)
	if len(again.Errors) != 1 || again.Errors[0].Code != "plan_exists" {
		t.Fatalf("exclusive create: %+v", again)
	}
	link := filepath.Join(f.dir, "dangling")
	if err := os.Symlink("absent", link); err != nil {
		t.Fatal(err)
	}
	collision := bin.result(t, f.dir, 2, "rejected", "withdraw", "--title=72896", "--media-root", f.mediaRoot, "--plan-out", link, "--json")
	if target, err := os.Readlink(link); err != nil || target != "absent" || len(collision.Errors) != 1 || collision.Errors[0].Code != "plan_exists" {
		t.Fatalf("dangling link: %q, %v, %+v", target, err, collision)
	}
	check := bin.result(t, f.dir, 0, "preview", "withdraw", "--plan", plan, "--json")
	if check.Mode != "plan" {
		t.Fatalf("plan inspection: %+v", check)
	}
	f.checkUntouched(t, file)
	apply := []string{"--plan", plan, "--apply", "--json"}
	done := bin.result(t, f.dir, 0, "success", "withdraw", apply...)
	items := first.Results[0].Items
	for _, r := range []contractResponse{check, done} {
		if r.Summary["planned_items"] != 1 || len(r.Results) != 1 || len(r.Results[0].Items) != len(items) {
			t.Fatalf("plan coverage: %+v", r)
		}
		seen := make(map[string]bool)
		for i, item := range r.Results[0].Items {
			want := items[i]
			if item.ID == "" || seen[item.ID] || item.ID != want.ID || item.Action != want.Action || item.Path != want.Path {
				t.Fatalf("plan item %d: got %+v, want %+v", i, item, want)
			}
			seen[item.ID] = true
		}
	}
	if done.Summary["deleted"] != 1 || done.Summary["bytes"] <= 0 {
		t.Fatalf("deletion: %+v", done)
	}
	replay := bin.result(t, f.dir, 0, "unchanged", "withdraw", apply...)
	if len(replay.Results) != 1 || replay.Results[0].Reason != "already_withdrawn" ||
		replay.Summary["planned_bytes"] != first.Summary["planned_bytes"] || replay.Summary["bytes"] != 0 || replay.Summary["deleted"] != 0 {
		t.Fatalf("replay: %+v", replay)
	}
	restore := []string{"--title=72896", "--apply", "--json"}
	bin.result(t, f.dir, 0, "success", "restore", restore...)
	repeat := bin.result(t, f.dir, 0, "unchanged", "restore", restore...)
	if len(repeat.Results) != 1 || repeat.Results[0].Reason != "marker_missing" {
		t.Fatalf("repeat restore: %+v", repeat)
	}
	f.seedStable(t, 1, 1)
	old := bin.result(t, f.dir, 2, "rejected", "withdraw", apply...)
	if len(old.Results) != 1 || old.Results[0].Reason != "intent_restored" || len(old.Errors) != 0 {
		t.Fatalf("stale: %+v", old)
	}
	f.checkUntouched(t, file)
}

func (bin cliBinary) checkLocalFailure(t *testing.T) {
	f := newWithdrawFixture(t)
	var ids []string
	var files []string
	for id := 101; id <= 127; id++ {
		ids = append(ids, strconv.Itoa(id))
		files = append(files, f.addWork(t, int64(id)))
	}
	db, err := sql.Open("sqlite", filepath.Join(f.dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, tc := range []struct {
		command, trigger, reason string
		changed                  bool
	}{
		{"withdraw", "DELETE ON artifact", "delete_failed", true},
		{"restore", "UPDATE OF restored_at ON withdrawal", "marker_not_removed", false},
	} {
		sqlText := fmt.Sprintf("CREATE TRIGGER fault BEFORE %s WHEN OLD.tmdb_id=112 BEGIN SELECT RAISE(ABORT,'test'); END", tc.trigger)
		if _, err := db.Exec(sqlText); err != nil {
			t.Fatal(err)
		}
		args := []string{"--tmdb-ids", strings.Join(ids, ","), "--json", "--apply"}
		if tc.command == "withdraw" {
			args = append(args, "--media-root", f.mediaRoot)
		}
		got := bin.result(t, f.dir, 1, "partial", tc.command, args...)
		if len(got.Errors) != 0 || got.Summary["succeeded"] != 26 || got.Summary["failed"] != 1 || got.Summary["not_run"] != 0 ||
			len(got.Results) != 27 || got.Results[11].ID != 112 || got.Results[11].Reason != tc.reason || got.Results[11].Changed != tc.changed {
			t.Fatalf("%s failure: %+v", tc.command, got)
		}
		single := append([]string(nil), args...)
		single[1] = "112"
		if tc.command == "withdraw" {
			if got.Summary["deleted"] != 27 || got.Summary["rows_removed"] != 26 || got.Summary["failed_items"] != 1 {
				t.Fatalf("partial counts: %+v", got.Summary)
			}
			for _, file := range files {
				if _, err := os.Stat(file); !os.IsNotExist(err) {
					t.Fatalf("file %q: %v", file, err)
				}
			}
			rows, err := f.env.st.ListArtifactsByPath(context.Background(), files[11])
			if err != nil || len(rows) != 1 {
				t.Fatalf("residual row: %v, %v", rows, err)
			}
			singleFailure := bin.result(t, f.dir, 1, "failed", tc.command, single...)
			if singleFailure.Summary["deleted"] != 0 || singleFailure.Results[0].Changed {
				t.Fatalf("retry counted an earlier deletion: %+v", singleFailure)
			}
		} else {
			bin.result(t, f.dir, 1, "failed", "restore", single...)
			active, err := f.env.st.ListWithdrawals(context.Background(), 0)
			if err != nil || len(active) != 1 || active[0].TMDBID != 112 {
				t.Fatalf("remaining markers: %v, %v", active, err)
			}
		}
		if _, err := db.Exec("DROP TRIGGER fault"); err != nil {
			t.Fatal(err)
		}
		fixed := bin.result(t, f.dir, 0, "success", tc.command, single...)
		if tc.command == "withdraw" && (fixed.Summary["rows_removed"] != 1 || fixed.Summary["deleted"] != 0) {
			t.Fatalf("resumed: %+v", fixed)
		}
		bin.result(t, f.dir, 0, "unchanged", tc.command, args...)
	}
}

func (bin cliBinary) checkSignalDuringOutput(t *testing.T) {
	f := newWithdrawFixture(t)
	var ids []string
	for id := 101; id <= 127; id++ {
		f.addWork(t, int64(id))
		ids = append(ids, strconv.Itoa(id))
	}
	// Make the report larger than a pipe so the child cannot finish writing
	// before the parent receives its first byte and sends the signal.
	bin.result(t, f.dir, 0, "success", "withdraw", "--tmdb-ids", strings.Join(ids, ","), "--media-root", f.mediaRoot,
		"--note", strings.Repeat("x", 1<<16), "--apply", "--json")
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, string(bin), "--config", f.dir, "library", "withdraw", "--list", "--json")
			cmd.Dir = f.dir
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			var first [1]byte
			_, readErr := io.ReadFull(stdout, first[:])
			signalErr := cmd.Process.Signal(sig)
			rest, err := io.ReadAll(stdout)
			waitErr := cmd.Wait()
			if err := errors.Join(readErr, signalErr, err, waitErr); err != nil {
				t.Fatal(err)
			}
			var r contractResponse
			if err := json.Unmarshal(append(first[:], rest...), &r); err != nil || r.Status != "success" || len(r.Results) != len(ids) {
				t.Fatalf("incomplete list after %v: %v, %d markers", sig, err, len(r.Results))
			}
		})
	}
}

func (bin cliBinary) checkOtherCommands(t *testing.T) {
	dir := newSaveTestDir(t)
	out, diag := bin.run(t, dir, 0, "library", "check", "--json")
	var data map[string]any
	if err := json.Unmarshal([]byte(out), &data); err != nil || data["problems"] != float64(0) || data["contract"] != nil || diag != "" {
		t.Fatalf("check: %v, %s %s", err, out, diag)
	}
	out, diag = bin.run(t, dir, 2, "library", "cleanup", "--badflag", "--json")
	if out != "" || diag != "error: unknown flag: --badflag\n" {
		t.Fatalf("bad flag: %s %s", out, diag)
	}
	out, diag = bin.run(t, t.TempDir(), 1, "library", "check", "--json")
	if out != "" || !strings.HasPrefix(diag, "error: library check: registry ") {
		t.Fatalf("missing registry: %s %s", out, diag)
	}
}

func TestLibraryWithdrawStopsBatchOnRootChange(t *testing.T) {
	f := newWithdrawFixture(t)
	var ids []string
	for id := 101; id <= 127; id++ {
		ids = append(ids, strconv.Itoa(id))
		f.addWork(t, int64(id))
	}
	before := withdrawBeforeEntry
	t.Cleanup(func() { withdrawBeforeEntry = before })
	n := 0
	withdrawBeforeEntry = func() {
		n++
		if n == 12 {
			if err := os.Rename(f.mediaRoot, filepath.Join(f.dir, "detached")); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(f.mediaRoot, 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	out, err := f.withdraw(t, "--tmdb-ids", strings.Join(ids, ","), "--media-root", f.mediaRoot, "--apply", "--json")
	var r contractResponse
	if err == nil || json.Unmarshal([]byte(out), &r) != nil || r.Status != "partial" || len(r.Errors) != 1 ||
		r.Errors[0].Retryable || r.Summary["succeeded"] != 11 || r.Summary["failed"] != 1 || r.Summary["not_run"] != 15 ||
		r.Summary["deleted"] != 11 || len(r.Results) != 27 || !r.Results[11].Changed || r.Results[12].Outcome != "not_run" {
		t.Fatalf("root change: %v\n%s", err, out)
	}
	active, err := f.env.st.ListWithdrawals(context.Background(), 0)
	if err != nil || len(active) != 12 {
		t.Fatalf("active markers: %v, %v", active, err)
	}
}

func TestLibraryFailureContract(t *testing.T) {
	for _, tc := range []struct {
		name         string
		err          error
		signal       os.Signal
		code, status string
		exit         int
		retry        bool
	}{
		{"lock", fmt.Errorf("another message: %w", rules.ErrLocked), nil, "busy", "failed", 1, true},
		{"permission", fmt.Errorf("%s: %w", rules.ErrLocked, os.ErrPermission), nil, "operation_failed", "failed", 1, false},
		{"exists", fmt.Errorf("different wording: %w", libraryfile.ErrFileExists), nil, "plan_exists", "rejected", 2, false},
		{"usage", invalidArgument("busy"), nil, "invalid_argument", "rejected", 2, false},
		{"interrupt", nil, os.Interrupt, "interrupted", "partial", 130, false},
		{"terminate", nil, syscall.SIGTERM, "interrupted", "partial", 143, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newLibraryWithdrawCmd()
			var out bytes.Buffer
			cmd.SetOut(&out)
			run := withdrawRun{}
			err := run.finish(cmd, true, tc.err, tc.signal)
			var exit *withdrawExit
			r := decodeWithdrawRun(t, out.String())
			if !errors.As(err, &exit) || exit.code != tc.exit || r.Status != tc.status ||
				len(r.Errors) != 1 || r.Errors[0].Code != tc.code || r.Errors[0].Retryable != tc.retry {
				t.Fatalf("unexpected failure: %v\n%s", err, &out)
			}
		})
	}
}
