package main

// Guard regressions for the other normal write/repair entry points:
//   - doctor: a missing file explained by a marker is "withdrawn", not missing,
//     and never moves the title to Stale;
//   - reconcile: an ordinary (unmarked) deletion is still repaired, and a
//     withdrawn coordinate is neither re-registered nor rebuilt;
//   - manual BT fetch: covered in episode_bt_manual_test.go through the shared Runner.

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// TestDoctorTreatsWithdrawnFileAsIntentional covers the "do not mix withdrawal
// into missing/Stale" contract.
func TestDoctorTreatsWithdrawnFileAsIntentional(t *testing.T) {
	fixture := newWithdrawFixture(t)
	path := fixture.expectedPath(t, 1, 1)
	// Register a file that was already deleted (the interrupted-apply shape).
	fixture.env.addArtifact(t, 72896, 1, 1, path)
	now := int64(1)
	if _, _, err := fixture.env.st.AddWithdrawal(context.Background(), registry.Withdrawal{
		TMDBID: 72896, Scope: registry.WithdrawalScopeTitle, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("AddWithdrawal: %v", err)
	}

	out, err := runCLIWithContext(t, context.Background(),
		"--config", fixture.dir, "doctor", "--media-root", fixture.mediaRoot, "--apply")
	if err != nil {
		t.Fatalf("doctor --apply: %v\n%s", err, out)
	}
	if !strings.Contains(out, "withdrawn") {
		t.Fatalf("doctor did not report the withdrawn verdict:\n%s", out)
	}
	if strings.Contains(out, "would-move") || strings.Contains(out, "moved ") {
		t.Fatalf("doctor planned/applied a title transition for a withdrawn file:\n%s", out)
	}
	if !strings.Contains(out, "missing=0") {
		t.Fatalf("doctor counted a withdrawn file as missing:\n%s", out)
	}
	got, err := fixture.env.st.GetTitle(context.Background(), 72896)
	if err != nil {
		t.Fatalf("GetTitle: %v", err)
	}
	if got.State != registry.StateAvailable {
		t.Fatalf("title state = %s, want Available (withdrawal must not create Stale)", got.State)
	}
}

// TestReconcileStillRepairsOrdinaryDeletion guards the reconcile semantics: withdrawal
// did not take over missing detection. Without a marker, a deleted file is
// dropped and the episode mark reset; a trustworthy file at the expected path is
// re-registered on the next pass.
func TestReconcileStillRepairsOrdinaryDeletion(t *testing.T) {
	fixture := newWithdrawFixture(t)
	path := fixture.expectedPath(t, 1, 1)
	fixture.env.addArtifact(t, 72896, 1, 1, path) // file never existed
	out, err := runCLIWithContext(t, context.Background(),
		"--config", fixture.dir, "library", "reconcile", "--media-root", fixture.mediaRoot, "--apply", "--force")
	if err != nil {
		t.Fatalf("reconcile apply (missing): %v\n%s", err, out)
	}
	if rows, _ := fixture.env.st.ListArtifactsByPath(context.Background(), path); len(rows) != 0 {
		t.Fatalf("ordinary missing registration was not dropped: %d rows", len(rows))
	}
	if !strings.Contains(out, "drop-missing-registration") || !strings.Contains(out, "reset-episode") {
		t.Fatalf("reconcile no longer repairs an ordinary deletion:\n%s", out)
	}

	// A trustworthy strm appears at the canonical path (e.g. the operator restored
	// the file): reconcile must register it again.
	content := "http://rk.test:7570/hls?tmdb=72896&type=tv&season=1&ep=1\n"
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write strm: %v", err)
	}
	out, err = runCLIWithContext(t, context.Background(),
		"--config", fixture.dir, "library", "reconcile", "--media-root", fixture.mediaRoot, "--apply", "--force")
	if err != nil {
		t.Fatalf("reconcile apply (register): %v\n%s", err, out)
	}
	rows, err := fixture.env.st.ListArtifactsByPath(context.Background(), path)
	if err != nil || len(rows) != 1 {
		t.Fatalf("reconcile did not re-register the trusted file: %d rows, err=%v", len(rows), err)
	}
}

// TestReconcileLeavesWithdrawnLeftoverRegistration pins the "do not repair a
// withdrawal" half: a leftover row for a missing file is not dropped/reset while
// the marker exists; the withdraw plan is the only path that removes it.
func TestReconcileLeavesWithdrawnLeftoverRegistration(t *testing.T) {
	fixture := newWithdrawFixture(t)
	path := fixture.expectedPath(t, 1, 1)
	fixture.env.addArtifact(t, 72896, 1, 1, path) // file never existed
	// Drop the unused S01E02 row so the only audit gap is the withdrawn one.
	db, dbErr := sql.Open("sqlite", filepath.Join(fixture.dir, "registry.db"))
	if dbErr != nil {
		t.Fatalf("open raw db: %v", dbErr)
	}
	if _, execErr := db.Exec(`DELETE FROM episode WHERE tmdb_id=72896 AND season=1 AND episode=2`); execErr != nil {
		db.Close()
		t.Fatalf("delete fixture episode: %v", execErr)
	}
	db.Close()
	if _, _, err := fixture.env.st.AddWithdrawal(context.Background(), registry.Withdrawal{
		TMDBID: 72896, Scope: registry.WithdrawalScopeEpisode,
		Season: registryIntPtr(1), Episode: registryIntPtr(1), CreatedAt: 1, UpdatedAt: 1,
	}); err != nil {
		t.Fatalf("AddWithdrawal: %v", err)
	}
	out, err := runCLIWithContext(t, context.Background(),
		"--config", fixture.dir, "library", "reconcile", "--media-root", fixture.mediaRoot, "--apply", "--force")
	if err != nil {
		t.Fatalf("reconcile apply: %v\n%s", err, out)
	}
	if rows, _ := fixture.env.st.ListArtifactsByPath(context.Background(), path); len(rows) != 1 {
		t.Fatalf("reconcile removed a withdrawn coordinate's leftover registration: %d rows", len(rows))
	}
	if strings.Contains(out, "drop-missing-registration") || strings.Contains(out, "reset-episode") {
		t.Fatalf("reconcile planned a missing repair for a withdrawn coordinate:\n%s", out)
	}
	if !strings.Contains(out, "withdrawn") {
		t.Fatalf("reconcile did not explain the withdrawn skip:\n%s", out)
	}
}

func registryIntPtr(value int) *int { return &value }

// TestBTFetchManagedLibraryRefusesUnknownIdentity mirrors the CMS guard: BT has
// no export mode and always lands in the managed library, so an unresolvable
// identity with markers present (or unreadable markers) must refuse before the
// indexer/qBittorrent.

func registryInt64Ptr(value int64) *int64 { return &value }
