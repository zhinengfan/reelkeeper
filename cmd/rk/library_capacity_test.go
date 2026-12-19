package main

// CLI acceptance: capacity is read-only and cleanup is dry-run by default,
// with an explicit --apply. All fixtures are isolated temp dirs; no real media
// library is touched.

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func seedCleanupCLI(t *testing.T) (dir, mediaRoot, prunedPath, prunedStrm, keptPath, unowned string) {
	t.Helper()
	env := newCheckEnv(t)
	mediaRoot = t.TempDir()
	now := int64(1)
	prunedName, keptName := "清理剧", "保留剧"
	if err := env.st.CreateTitle(context.Background(), &registry.Title{
		TMDBID: 1, MediaType: "tv", NameZH: &prunedName, Year: intPtrCLI(2020),
		State: registry.StatePruned, DiscoveredAt: &now, UpdatedAt: &now,
	}); err != nil {
		t.Fatalf("CreateTitle(pruned): %v", err)
	}
	env.addEpisode(t, 1, 1, 1, "materialized")
	prunedPath = filepath.Join(mediaRoot, "tv", "清理剧 (2020)", "清理剧 S01E01.mp4")
	writeCLIFile(t, prunedPath, strings.Repeat("p", 1000))
	env.addArtifactKind(t, 1, 1, 1, prunedPath, "mp4")
	env.addEpisode(t, 1, 1, 2, "materialized")
	prunedStrm = filepath.Join(mediaRoot, "tv", "清理剧 (2020)", "清理剧 S01E02.strm")
	writeCLIFile(t, prunedStrm, "http://nas:7570/hls?tmdb=1&type=tv&season=1&ep=2\n")
	env.addArtifactKind(t, 1, 1, 2, prunedStrm, "strm")

	if err := env.st.CreateTitle(context.Background(), &registry.Title{
		TMDBID: 2, MediaType: "tv", NameZH: &keptName, Year: intPtrCLI(2020),
		State: registry.StateAvailable, DiscoveredAt: &now, UpdatedAt: &now,
	}); err != nil {
		t.Fatalf("CreateTitle(kept): %v", err)
	}
	env.addEpisode(t, 2, 1, 1, "materialized")
	keptPath = filepath.Join(mediaRoot, "tv", "保留剧 (2020)", "保留剧 S01E01.mp4")
	writeCLIFile(t, keptPath, strings.Repeat("k", 2000))
	env.addArtifactKind(t, 2, 1, 1, keptPath, "mp4")

	unowned = filepath.Join(mediaRoot, "movies", "external.mp4")
	writeCLIFile(t, unowned, strings.Repeat("u", 500))
	return env.dir, mediaRoot, prunedPath, prunedStrm, keptPath, unowned
}

func intPtrCLI(value int) *int { return &value }

func writeCLIFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (e *checkEnv) addArtifactKind(t *testing.T, tmdbID int64, season, episode int, path, kind string) {
	t.Helper()
	tmdb, s, ep, written := tmdbID, season, episode, int64(1)
	if err := e.st.WriteArtifact(context.Background(), &registry.Artifact{
		TMDBID: &tmdb, Season: &s, Episode: &ep, Path: &path, Kind: &kind, WrittenAt: &written,
	}); err != nil {
		t.Fatalf("WriteArtifact(%s): %v", path, err)
	}
}

func TestLibraryCapacityCLIJSON(t *testing.T) {
	dir, mediaRoot, _, _, _, _ := seedCleanupCLI(t)
	out, _, err := runRoot(t, "library", "capacity", "--config", dir, "--media-root", mediaRoot, "--json")
	if err != nil {
		t.Fatalf("library capacity: %v\n%s", err, out)
	}
	var report lifecycle.LibraryCapacityReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode capacity: %v\n%s", err, out)
	}
	if report.RegistryRows != 3 || report.Present.Files != 3 {
		t.Fatalf("report = %+v, want 3 rows / 3 present", report)
	}
	if report.ReclaimablePruned.Files != 1 || report.ReclaimablePruned.Bytes == 0 {
		t.Fatalf("reclaimable_pruned = %+v, want the evidence-backed strm", report.ReclaimablePruned)
	}
	if report.ProtectedPruned.Files != 1 || report.ProtectedPruned.Bytes != 1000 {
		t.Fatalf("protected_pruned = %+v, want the mp4 without write proof", report.ProtectedPruned)
	}
	if report.Unowned.Files != 1 || report.Unowned.Bytes != 500 {
		t.Fatalf("unowned = %+v, want 1 file / 500 B", report.Unowned)
	}
	if runtime.GOOS != "linux" {
		if !strings.Contains(report.FileSystem.Err, "unsupported on this platform") {
			t.Fatalf("filesystem = %+v, want unsupported filesystem capacity", report.FileSystem)
		}
	} else if report.FileSystem.Err != "" || report.FileSystem.TotalBytes <= 0 {
		t.Fatalf("filesystem = %+v", report.FileSystem)
	}
}

func TestLibraryCleanupCLIPreviewThenApply(t *testing.T) {
	dir, mediaRoot, prunedPath, prunedStrm, keptPath, unowned := seedCleanupCLI(t)
	planPath := filepath.Join(t.TempDir(), "cleanup-plan.json")
	preview, _, err := runRoot(t, "library", "cleanup", "--config", dir, "--media-root", mediaRoot, "--plan-out", planPath)
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, preview)
	}
	if !strings.Contains(preview, "mode=dry-run") || !strings.Contains(preview, "delete-file") ||
		!strings.Contains(preview, prunedStrm) || !strings.Contains(preview, prunedPath) {
		t.Fatalf("preview does not show the plan:\n%s", preview)
	}
	if _, statErr := os.Stat(planPath); statErr != nil {
		t.Fatalf("plan-out not written: %v", statErr)
	}
	for _, path := range []string{prunedPath, prunedStrm, keptPath, unowned} {
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("preview removed %q: %v", path, statErr)
		}
	}

	// Apply without the previewed plan is refused.
	if _, _, err := runRoot(t, "library", "cleanup", "--config", dir, "--media-root", mediaRoot, "--apply"); err == nil {
		t.Fatal("apply without --plan was accepted")
	}
	applied, _, err := runRoot(t, "library", "cleanup", "--config", dir, "--media-root", mediaRoot,
		"--apply", "--plan", planPath)
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, applied)
	}
	if !strings.Contains(applied, "mode=apply") || !strings.Contains(applied, "deleted_files=1") ||
		!strings.Contains(applied, "removed_rows=1") {
		t.Fatalf("apply summary is wrong:\n%s", applied)
	}
	if _, statErr := os.Stat(prunedStrm); !os.IsNotExist(statErr) {
		t.Fatalf("previewed strm still exists: %v", statErr)
	}
	if _, statErr := os.Stat(prunedPath); statErr != nil {
		t.Fatalf("mp4 without write proof was deleted: %v", statErr)
	}
	for _, path := range []string{prunedPath, keptPath, unowned} {
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("protected file %q was touched: %v", path, statErr)
		}
	}
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	rows, err := st.ListArtifacts(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %+v, want the protected mp4 row plus the Available title", rows)
	}
	var kept, prunedMP4 bool
	for _, row := range rows {
		if row.TMDBID == nil {
			continue
		}
		switch *row.TMDBID {
		case 1:
			if row.Kind != nil && *row.Kind == "strm" {
				t.Fatalf("strm row survived: %+v", row)
			}
			prunedMP4 = true
		case 2:
			kept = true
		}
	}
	if !kept || !prunedMP4 {
		t.Fatalf("rows = %+v, want kept title + protected mp4", rows)
	}
	// A second apply is a clean no-op.
	again, _, err := runRoot(t, "library", "cleanup", "--config", dir, "--media-root", mediaRoot,
		"--apply", "--plan", planPath)
	if err != nil {
		t.Fatalf("second apply: %v\n%s", err, again)
	}
	if !strings.Contains(again, "deleted_files=0") {
		t.Fatalf("second apply did work:\n%s", again)
	}
}

func TestLibraryCleanupCLIMissingRoot(t *testing.T) {
	dir, _, _, _, _, _ := seedCleanupCLI(t)
	missing := filepath.Join(t.TempDir(), "not-mounted")
	if _, _, err := runRoot(t, "library", "cleanup", "--config", dir, "--media-root", missing); err == nil {
		t.Fatal("cleanup accepted a missing media root")
	}
}

// TestLibraryCleanupCLIWhileServeRuns is the start/stop case: cleanup runs
// against the same isolated registry while `rk serve` is up, and the service
// still answers /health afterwards. The real deployment is not touched.
func TestLibraryCleanupCLIWhileServeRuns(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skipf("go toolchain unavailable: %v", err)
	}
	configDir := writeCLIConfigDir(t)
	mediaRoot := t.TempDir()
	st, err := store.Open(filepath.Join(configDir, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	now := int64(1)
	name := "启停剧"
	if err := st.CreateTitle(context.Background(), &registry.Title{
		TMDBID: 1, MediaType: "tv", NameZH: &name, Year: intPtrCLI(2020),
		State: registry.StatePruned, DiscoveredAt: &now, UpdatedAt: &now,
	}); err != nil {
		st.Close()
		t.Fatalf("CreateTitle: %v", err)
	}
	file := filepath.Join(mediaRoot, "tv", "启停剧 (2020)", "启停剧 S01E01.strm")
	writeCLIFile(t, file, "http://nas:7570/hls?tmdb=1&type=tv&season=1&ep=1\n")
	tmdb, season, episode, kind, written := int64(1), 1, 1, "strm", int64(1)
	if err := st.WriteArtifact(context.Background(), &registry.Artifact{
		TMDBID: &tmdb, Season: &season, Episode: &episode, Path: &file, Kind: &kind, WrittenAt: &written,
	}); err != nil {
		st.Close()
		t.Fatalf("WriteArtifact: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	bin := filepath.Join(t.TempDir(), "rk")
	build := exec.Command("go", "build", "-o", bin, "./cmd/rk")
	build.Dir = "../.."
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build rk: %v\n%s", err, output)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate port: %v", err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()

	serve := exec.Command(bin, "serve", "--config", configDir, "--media-root", mediaRoot,
		"--addr", addr, "--auto-interval", "0")
	if err := serve.Start(); err != nil {
		t.Fatalf("start serve: %v", err)
	}
	t.Cleanup(func() {
		if serve.Process != nil {
			_ = serve.Process.Kill()
			_, _ = serve.Process.Wait()
		}
	})
	waitHealthy := func() {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			response, err := http.Get("http://" + addr + "/health")
			if err == nil {
				_ = response.Body.Close()
				if response.StatusCode == http.StatusOK {
					return
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("serve did not become healthy at %s", addr)
	}
	waitHealthy()

	planPath := filepath.Join(t.TempDir(), "serve-cleanup-plan.json")
	preview := exec.Command(bin, "library", "cleanup", "--config", configDir,
		"--media-root", mediaRoot, "--plan-out", planPath)
	if output, err := preview.CombinedOutput(); err != nil {
		t.Fatalf("cleanup preview while serve runs: %v\n%s", err, output)
	}
	cleanup := exec.Command(bin, "library", "cleanup", "--config", configDir,
		"--media-root", mediaRoot, "--apply", "--plan", planPath)
	if output, err := cleanup.CombinedOutput(); err != nil {
		t.Fatalf("cleanup while serve runs: %v\n%s", err, output)
	}
	if _, statErr := os.Stat(file); !os.IsNotExist(statErr) {
		t.Fatalf("cleanup did not delete the pruned file: %v", statErr)
	}
	waitHealthy()

	if err := serve.Process.Signal(os.Interrupt); err != nil {
		t.Fatalf("signal serve: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- serve.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve exit: %v", err)
		}
	case <-time.After(10 * time.Second):
		_ = serve.Process.Kill()
		t.Fatal("serve did not stop after SIGINT")
	}
}

// TestLibraryCleanupPlanOutNeverOverwrites is the reported gap: a mistyped
// --plan-out pointing at the registry, an existing strm, or a symlink to one
// must fail without touching a single byte.
func TestLibraryCleanupPlanOutNeverOverwrites(t *testing.T) {
	dir, mediaRoot, prunedPath, prunedStrm, _, _ := seedCleanupCLI(t)
	dbPath := filepath.Join(dir, "registry.db")

	registryBefore, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read registry before: %v", err)
	}
	strmBefore, err := os.ReadFile(prunedStrm)
	if err != nil {
		t.Fatalf("read strm before: %v", err)
	}

	targets := []struct {
		name string
		path string
	}{
		{"registry.db", dbPath},
		{"existing strm", prunedStrm},
		{"existing mp4", prunedPath},
	}
	linkPath := filepath.Join(t.TempDir(), "plan-link.json")
	if err := os.Symlink(prunedStrm, linkPath); err != nil {
		t.Logf("symlink unsupported: %v", err)
	} else {
		targets = append(targets, struct {
			name string
			path string
		}{"symlink to strm", linkPath})
	}

	for _, target := range targets {
		target := target
		t.Run(target.name, func(t *testing.T) {
			out, _, err := runRoot(t, "library", "cleanup", "--config", dir,
				"--media-root", mediaRoot, "--plan-out", target.path)
			if err == nil {
				t.Fatalf("--plan-out overwrote %s:\n%s", target.name, out)
			}
			if !strings.Contains(err.Error(), "refusing to overwrite") && !strings.Contains(err.Error(), "already exists") {
				t.Fatalf("error does not explain the refusal: %v", err)
			}
		})
	}

	registryAfter, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("registry unreadable after refused plan-outs: %v", err)
	}
	if string(registryAfter) != string(registryBefore) {
		t.Fatal("registry bytes changed")
	}
	// The registry still opens and answers a normal query.
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open after refused plan-outs: %v", err)
	}
	rows, err := st.ListArtifacts(context.Background(), 0)
	_ = st.Close()
	if err != nil || len(rows) != 3 {
		t.Fatalf("registry rows = %d (err=%v), want 3", len(rows), err)
	}
	strmAfter, err := os.ReadFile(prunedStrm)
	if err != nil {
		t.Fatalf("strm unreadable after refused plan-outs: %v", err)
	}
	if string(strmAfter) != string(strmBefore) {
		t.Fatal("existing strm bytes changed")
	}

	// A fresh path still works, and the second attempt at the same path refuses.
	freshPlan := filepath.Join(t.TempDir(), "plan.json")
	if _, _, err := runRoot(t, "library", "cleanup", "--config", dir,
		"--media-root", mediaRoot, "--plan-out", freshPlan); err != nil {
		t.Fatalf("plan-out to a fresh path: %v", err)
	}
	if _, _, err := runRoot(t, "library", "cleanup", "--config", dir,
		"--media-root", mediaRoot, "--plan-out", freshPlan); err == nil {
		t.Fatal("second --plan-out to the same path was accepted")
	}
}
