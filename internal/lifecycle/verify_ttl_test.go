package lifecycle

// "playable" is a fact with a TTL, and rk doctor must be able to count the
// artifacts whose fact has expired. Nothing here re-verifies anything — these
// tests pin the read-only semantics.

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// TestReconcileVerifyVisibilityCountsStaleArtifacts is the unit half: given one
// `now`, the counts must separate "verified inside the TTL" from "never verified"
// from "last evidence older than the TTL".
func TestReconcileVerifyVisibilityCountsStaleArtifacts(t *testing.T) {
	now := int64(1_700_000_000)
	day := int64(86400)
	fresh := now - 2*day
	stale := now - 8*day

	artifacts := []registry.Artifact{
		{ID: 1, VerifiedAt: &fresh, WrittenAt: &stale}, // verified 2 days ago
		{ID: 2, VerifiedAt: &stale, WrittenAt: &stale}, // verified 8 days ago
		{ID: 3, WrittenAt: &stale},                     // never verified, written 8 days ago
		{ID: 4, WrittenAt: &fresh},                     // never verified, written 2 days ago (inside the grace window)
		{ID: 5},                                        // no timestamps at all
	}

	got := reconcileVerifyVisibility(artifacts, 7, now)
	if got.TTLDays != 7 {
		t.Errorf("TTLDays = %d, want 7", got.TTLDays)
	}
	if got.Total != 5 {
		t.Errorf("Total = %d, want 5", got.Total)
	}
	if got.VerifiedFresh != 1 {
		t.Errorf("VerifiedFresh = %d, want 1", got.VerifiedFresh)
	}
	if got.NeverVerified != 3 {
		t.Errorf("NeverVerified = %d, want 3", got.NeverVerified)
	}
	if got.Stale != 3 {
		t.Errorf("Stale = %d, want 3 (IDs 2, 3 and 5)", got.Stale)
	}

	// A zero TTL means "use the documented default", never "everything is stale".
	if fallback := reconcileVerifyVisibility(artifacts, 0, now); fallback.TTLDays != defaultVerifyTTLDays {
		t.Errorf("default TTLDays = %d, want %d", fallback.TTLDays, defaultVerifyTTLDays)
	}
}

// TestReconcileReportCarriesVerifyTTLCount is the report half: the count reaches
// `rk doctor`'s JSON/document, with the TTL the caller asked for.
func TestReconcileReportCarriesVerifyTTLCount(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	mediaRoot := t.TempDir()

	now := time.Now().Unix()
	old := now - 10*24*60*60
	fresh := now - 1*24*60*60

	env.seedTitle(t, 3101, registry.StateAvailable, "测试剧")
	writeVerifiedArtifact(t, env, 3101, filepath.Join(mediaRoot, "tv", "测试剧 (2026)", "测试剧 S01E01.strm"), &fresh, old)
	writeVerifiedArtifact(t, env, 3101, filepath.Join(mediaRoot, "tv", "测试剧 (2026)", "测试剧 S01E02.strm"), nil, old)
	// Make both files real so the disk check reports ok, not missing.
	for _, name := range []string{"测试剧 S01E01.strm", "测试剧 S01E02.strm"} {
		path := filepath.Join(mediaRoot, "tv", "测试剧 (2026)", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte("http://rk.test:7570/hls?tmdb=1&type=tv&season=1&ep=1\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	engine := env.newEngine()
	report, err := engine.ReconcileArtifacts(ctx, ReconcileOptions{MediaRoot: mediaRoot, VerifyTTLDays: 7})
	if err != nil {
		t.Fatalf("ReconcileArtifacts: %v", err)
	}
	if report.Verify.TTLDays != 7 {
		t.Fatalf("report.Verify.TTLDays = %d, want 7", report.Verify.TTLDays)
	}
	if report.Verify.Total != 2 {
		t.Fatalf("report.Verify.Total = %d, want 2", report.Verify.Total)
	}
	if report.Verify.VerifiedFresh != 1 {
		t.Errorf("VerifiedFresh = %d, want 1", report.Verify.VerifiedFresh)
	}
	if report.Verify.NeverVerified != 1 {
		t.Errorf("NeverVerified = %d, want 1", report.Verify.NeverVerified)
	}
	if report.Verify.Stale != 1 {
		// The verified-1-day-ago row is fresh; the never-verified row is aged from
		// written_at (10 days ago), so it is the one stale artifact.
		t.Errorf("Stale = %d, want 1", report.Verify.Stale)
	}
	if report.Verify.Note == "" {
		t.Error("report.Verify.Note is empty; the operator needs to know what the number means")
	}
}

// writeVerifiedArtifact seeds one artifact row with an explicit verified_at
// (nil = never verified) and written_at.
func writeVerifiedArtifact(t *testing.T, env *testEnv, tmdbID int64, path string, verifiedAt *int64, writtenAt int64) {
	t.Helper()
	if err := env.st.WriteArtifact(context.Background(), &registry.Artifact{
		TMDBID:     int64Ptr(tmdbID),
		Path:       stringPtr(path),
		Kind:       stringPtr("strm"),
		WrittenAt:  int64Ptr(writtenAt),
		VerifiedAt: verifiedAt,
	}); err != nil {
		t.Fatalf("WriteArtifact(%s): %v", path, err)
	}
}
