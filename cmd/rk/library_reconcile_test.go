package main

// CLI acceptance: `rk library reconcile` must give a reviewable
// preview by default and an explicit apply, reusing the doctor/library-check
// audits (no second disk or registry implementation).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// seedReconcileRegistry creates one title whose E01 file is gone and whose
// episode row still claims materialized.
func seedReconcileRegistry(t *testing.T) (dir, mediaRoot, missingPath string) {
	t.Helper()
	env := newCheckEnv(t)
	mediaRoot = t.TempDir()
	env.addTitle(t, 1, "对账剧")
	state := registry.State(store.EpisodeStateMaterialized)
	if err := env.st.UpsertEpisode(context.Background(), &registry.Episode{
		TMDBID: 1, Season: 1, Episode: 1, State: &state,
	}); err != nil {
		t.Fatalf("UpsertEpisode: %v", err)
	}
	title, err := env.st.GetTitle(context.Background(), 1)
	if err != nil {
		t.Fatalf("GetTitle: %v", err)
	}
	missingPath, err = libraryfile.ExpectedStrmPath(mediaRoot, title, 1, 1)
	if err != nil {
		t.Fatalf("ExpectedStrmPath: %v", err)
	}
	env.addArtifact(t, 1, 1, 1, missingPath)
	return env.dir, mediaRoot, missingPath
}

// TestLibraryReconcileCLIPreviewThenApply is the command-level core: dry run
// writes nothing and prints the plan; --apply corrects exactly that episode.
func TestLibraryReconcileCLIPreviewThenApply(t *testing.T) {
	dir, mediaRoot, missingPath := seedReconcileRegistry(t)

	out, _, err := runRoot(t, "library", "reconcile", "--config", dir, "--media-root", mediaRoot)
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	if !strings.Contains(out, "mode=dry-run") || !strings.Contains(out, "drop-missing-registration") ||
		!strings.Contains(out, "reset-episode") {
		t.Fatalf("preview does not show the plan:\n%s", out)
	}
	if !strings.Contains(out, missingPath) {
		t.Fatalf("preview does not name the missing path:\n%s", out)
	}

	// Nothing was written by the preview.
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	artifacts, err := st.ListArtifacts(context.Background(), 0)
	if err != nil || len(artifacts) != 1 {
		t.Fatalf("preview changed the artifact table: %d (err=%v)", len(artifacts), err)
	}
	episodes, err := st.ListEpisodes(context.Background(), 1, 1, 0)
	if err != nil || len(episodes) != 1 || episodes[0].State == nil || string(*episodes[0].State) != "materialized" {
		t.Fatalf("preview changed the episode row: %+v (err=%v)", episodes, err)
	}
	_ = st.Close()

	applied, _, err := runRoot(t, "library", "reconcile", "--config", dir, "--media-root", mediaRoot, "--apply", "--force")
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, applied)
	}
	if !strings.Contains(applied, "mode=apply") || !strings.Contains(applied, "dropped=1") ||
		!strings.Contains(applied, "episodes_reset=1") {
		t.Fatalf("apply summary is wrong:\n%s", applied)
	}

	st, err = store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	artifacts, err = st.ListArtifacts(context.Background(), 0)
	if err != nil || len(artifacts) != 0 {
		t.Fatalf("artifact row survived the apply: %d (err=%v)", len(artifacts), err)
	}
	episodes, err = st.ListEpisodes(context.Background(), 1, 1, 0)
	if err != nil || len(episodes) != 1 || episodes[0].State == nil || string(*episodes[0].State) != "missing" {
		t.Fatalf("episode state was not corrected: %+v (err=%v)", episodes, err)
	}
	// The file was not created (no --rebuild) and nothing else was touched.
	if _, statErr := os.Stat(missingPath); !os.IsNotExist(statErr) {
		t.Fatalf("repair created the file without --rebuild: %v", statErr)
	}
}

// TestLibraryReconcileCLIJSONShape pins the machine-readable contract enough to
// catch accidental renames of the action vocabulary.
func TestLibraryReconcileCLIJSONShape(t *testing.T) {
	dir, mediaRoot, missingPath := seedReconcileRegistry(t)

	out, _, err := runRoot(t, "library", "reconcile", "--config", dir, "--media-root", mediaRoot, "--json")
	if err != nil {
		t.Fatalf("json preview: %v\n%s", err, out)
	}
	var report lifecycle.LibraryRepairReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode report: %v\n%s", err, out)
	}
	if !report.DryRun || report.Missing != 1 || report.MediaRoot != mediaRoot {
		t.Fatalf("report header = %+v", report)
	}
	actions := map[string]bool{}
	for _, action := range report.Actions {
		actions[action.Action] = true
		if action.Action == lifecycle.LibraryActionDropMissing && action.Path != missingPath {
			t.Fatalf("drop action path = %q, want %q", action.Path, missingPath)
		}
	}
	if !actions[lifecycle.LibraryActionDropMissing] || !actions[lifecycle.LibraryActionResetEpisode] {
		t.Fatalf("actions = %v, want drop + reset", actions)
	}
}

// TestLibraryReconcileCLIRequiresRegistry: a missing registry is an error, not
// a newly created empty database.
func TestLibraryReconcileCLIRequiresRegistry(t *testing.T) {
	dir := t.TempDir()
	mediaRoot := t.TempDir()
	_, _, err := runRoot(t, "library", "reconcile", "--config", dir, "--media-root", mediaRoot)
	if err == nil || !strings.Contains(err.Error(), "registry") {
		t.Fatalf("err = %v, want a missing-registry error", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "registry.db")); !os.IsNotExist(statErr) {
		t.Fatalf("command created a registry: %v", statErr)
	}
}

// TestLibraryReconcileCLIPreviewDoesNotMigrateOldSchema: a preview must open the
// registry read-only. An older schema is an upgrade error, not a silent
// migration performed by the "dry-run".
func TestLibraryReconcileCLIPreviewDoesNotMigrateOldSchema(t *testing.T) {
	dir, mediaRoot, _ := seedReconcileRegistry(t)
	dbPath := filepath.Join(dir, "registry.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	if _, err := db.Exec(`ALTER TABLE artifact DROP COLUMN verified_at`); err != nil {
		db.Close()
		t.Fatalf("drop column: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	_, _, err = runRoot(t, "library", "reconcile", "--config", dir, "--media-root", mediaRoot)
	if err == nil {
		t.Fatal("preview accepted an old schema")
	}
	message := err.Error()
	for _, fragment := range []string{"verified_at"} {
		if !strings.Contains(message, fragment) {
			t.Fatalf("error %q does not mention %q", message, fragment)
		}
	}

	// The failed preview did not migrate the file.
	if _, err := store.OpenReadOnly(dbPath); !errors.Is(err, store.ErrSchemaIncompatible) {
		t.Fatalf("preview migrated the registry: OpenReadOnly error = %v", err)
	}
}

// TestLibraryReconcileCLIPreviewRebuildDoesNotAssembleWriteStack: --rebuild in
// preview mode lists targets without loading rules/sources or building the auto
// stack (there is no config file in this fixture at all).
func TestLibraryReconcileCLIPreviewRebuildDoesNotAssembleWriteStack(t *testing.T) {
	dir, mediaRoot, _ := seedReconcileRegistry(t)
	out, _, err := runRoot(t, "library", "reconcile", "--config", dir,
		"--media-root", mediaRoot, "--rebuild")
	if err != nil {
		t.Fatalf("preview --rebuild: %v\n%s", err, out)
	}
	if !strings.Contains(out, "mode=dry-run") || !strings.Contains(out, "rebuild-strm") {
		t.Fatalf("preview does not list the rebuild target:\n%s", out)
	}
	if !strings.Contains(out, "--apply refreshes sources and rebuilds only this episode") {
		t.Fatalf("preview does not explain the rebuild:\n%s", out)
	}
}

// TestLibraryReconcileCLIApplyRefusesOneRowOnEmptyRoot is the CLI half of the
// mount guard: one registration is not below a "big enough to protect" bar.
func TestLibraryReconcileCLIApplyRefusesOneRowOnEmptyRoot(t *testing.T) {
	dir, mediaRoot, _ := seedReconcileRegistry(t)
	out, _, err := runRoot(t, "library", "reconcile", "--config", dir,
		"--media-root", mediaRoot, "--apply")
	if err == nil {
		t.Fatalf("apply accepted one missing row on an empty root:\n%s", out)
	}
	if !strings.Contains(out, "empty_root") && !strings.Contains(out+err.Error(), "may be empty") {
		t.Fatalf("refusal does not explain the mount guard:\n%s\n%v", out, err)
	}
}

// TestLibraryReconcileCLIRebuildRequiresReachableServeURL: writing new strm
// files needs a player-reachable address. The loopback default (and the
// repository has no trusted serve_url config to reuse) is refused before any
// stack is assembled or file written.
func TestLibraryReconcileCLIRebuildRequiresReachableServeURL(t *testing.T) {
	t.Setenv("RK_SERVE_URL", "")
	dir, mediaRoot, _ := seedReconcileRegistry(t)

	out, _, err := runRoot(t, "library", "reconcile", "--config", dir,
		"--media-root", mediaRoot, "--apply", "--rebuild", "--force")
	if err == nil {
		t.Fatalf("apply --rebuild accepted an unset serve-url:\n%s", out)
	}
	if !strings.Contains(err.Error(), "serve-url") || !strings.Contains(err.Error(), "is empty") {
		t.Fatalf("error = %v, want an explicit serve-url refusal", err)
	}

	_, _, err = runRoot(t, "library", "reconcile", "--config", dir,
		"--media-root", mediaRoot, "--apply", "--rebuild", "--force",
		"--serve-url", "http://127.0.0.1:7570")
	if err == nil || !strings.Contains(err.Error(), "回环") && !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("error = %v, want the loopback refusal", err)
	}
}

// TestLibraryReconcileCLIApplyRebuildAcceptsReachableServeURL proves the other
// side: with a complete config and a reachable URL, the apply+rebuild stack is
// assembled and an empty registry is a clean no-op.
func TestLibraryReconcileCLIApplyRebuildAcceptsReachableServeURL(t *testing.T) {
	configDir := writeCLIConfigDir(t)
	if st, err := store.Open(filepath.Join(configDir, "registry.db")); err != nil {
		t.Fatalf("store.Open: %v", err)
	} else {
		_ = st.Close()
	}
	mediaRoot := t.TempDir()
	out, _, err := runRoot(t, "library", "reconcile", "--config", configDir,
		"--media-root", mediaRoot, "--apply", "--rebuild",
		"--serve-url", "http://legacy-host-7.example:7570")
	if err != nil {
		t.Fatalf("apply --rebuild with reachable serve-url: %v\n%s", err, out)
	}
	if !strings.Contains(out, "mode=apply") || !strings.Contains(out, "rebuild=true") {
		t.Fatalf("output does not show the applied rebuild mode:\n%s", out)
	}
}

func TestLibraryReconcileTitleScope(t *testing.T) {
	env := newCheckEnv(t)
	root := t.TempDir()
	env.addTitle(t, 1, "目标")
	env.addTitle(t, 2, "邻居")
	for _, id := range []int64{1, 2} {
		env.addEpisode(t, id, 1, 1, store.EpisodeStateMaterialized)
		env.addEpisode(t, id, 1, 2, store.EpisodeStateMaterialized)
	}
	env.addArtifact(t, 1, 1, 1, filepath.Join(root, "gone.strm"))
	env.addArtifact(t, 2, 1, 1, filepath.Join(root, "other.strm"))
	args := []string{"--config", env.dir, "--json", "library", "reconcile", "--media-root", root, "--title"}
	out, err := runCLI(t, append(args, "目标", "--apply")...)
	if err == nil || !strings.Contains(out, "empty_root_suspected") {
		t.Fatalf("未保护空挂载: %s %v", out, err)
	}
	good := filepath.Join(root, "ok.strm")
	if err := os.WriteFile(good, []byte(stableStrm(2, 1, 3)), 0644); err != nil {
		t.Fatal(err)
	}
	env.addArtifact(t, 2, 1, 3, good)
	for _, flags := range [][]string{{"目标", "--rebuild"}, {"1", "--apply"}} {
		out, err := runCLI(t, append(args, flags...)...)
		var r lifecycle.LibraryRepairReport
		if err != nil || json.Unmarshal([]byte(out), &r) != nil {
			t.Fatalf("%s %v", out, err)
		}
		if r.TMDBID != 1 || r.Checked != 1 || r.Missing != 1 || r.ArtifactAuditGaps != 0 || r.EpisodeAuditGaps != 1 || r.EmptyRootSuspected || r.RemainingMissing != 0 || r.RemainingGaps != 0 {
			t.Fatalf("%+v", r)
		}
		for _, a := range r.Actions {
			if a.TMDBID != 1 {
				t.Fatalf("%+v", a)
			}
		}
		if r.DryRun && r.RebuildTargets != 2 || !r.DryRun && (r.Dropped != 1 || r.EpisodesReset != 2) {
			t.Fatalf("%+v", r)
		}
	}
	rows, err := env.st.ListArtifacts(context.Background(), 0)
	if err != nil || len(rows) != 2 || *rows[0].TMDBID != 2 || *rows[1].TMDBID != 2 {
		t.Fatalf("%+v %v", rows, err)
	}
	eps, err := env.st.ListEpisodes(context.Background(), 2, 1, 0)
	if err != nil || len(eps) != 2 {
		t.Fatalf("%+v %v", eps, err)
	}
	for _, ep := range eps {
		if string(*ep.State) != store.EpisodeStateMaterialized {
			t.Fatalf("%+v", ep)
		}
	}
}

func TestTitleSelectionRejectsAmbiguousOrEmpty(t *testing.T) {
	f := newArtifactVerifyFixture(t)
	env := checkEnv{dir: f.dir, st: f.st}
	for _, id := range []int64{11, 22, 33} {
		env.addTitle(t, id, "同名")
	}
	for _, command := range [][]string{{"library", "reconcile", "--media-root", t.TempDir()}, {"artifact", "verify"}} {
		args := append([]string{"--config", env.dir}, command...)
		for _, value := range []string{"同名", "", " ", "不存在", "-1", "00", "9223372036854775808"} {
			_, err := runCLI(t, append(args, "--title", value, "--apply")...)
			if err == nil || value == "同名" && !strings.Contains(err.Error(), "11, 22, 33") {
				t.Fatalf("%v %q: %v", command, value, err)
			}
		}
	}
}
