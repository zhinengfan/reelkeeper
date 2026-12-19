package main

// `rk doctor` must be able to answer "how many artifacts have no
// verification inside the TTL?" — read-only, with the TTL from rules.yaml
// (default 7 days). Nothing here re-verifies anything.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// seedVerifiedDoctorArtifact writes one real strm file under the fixture media
// root and its artifact row, with explicit verified_at (nil = never verified).
func seedVerifiedDoctorArtifact(t *testing.T, fixture *doctorFixture, tmdbID int64, name string, verifiedAt *int64, writtenAt int64) {
	t.Helper()
	path := filepath.Join(fixture.mediaRoot, "tv", fmt.Sprintf("%s (2026)", name), name+" S01E01.strm")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir media dir: %v", err)
	}
	if err := os.WriteFile(path, []byte("http://rk.test:7570/hls?tmdb=1&type=tv&season=1&ep=1\n"), 0o644); err != nil {
		t.Fatalf("write strm: %v", err)
	}
	st, err := store.Open(fixture.dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	now := time.Now().Unix()
	from := "test"
	if err := st.CreateTitle(context.Background(), &registry.Title{
		TMDBID: tmdbID, MediaType: "tv", NameZH: &name, State: registry.StateAvailable,
		DiscoveredFrom: &from, DiscoveredAt: &now, UpdatedAt: &now,
	}); err != nil {
		t.Fatalf("CreateTitle(%d): %v", tmdbID, err)
	}
	if err := st.WriteArtifact(context.Background(), &registry.Artifact{
		TMDBID:     &tmdbID,
		Path:       &path,
		Kind:       stringPointer("strm"),
		WrittenAt:  &writtenAt,
		VerifiedAt: verifiedAt,
	}); err != nil {
		t.Fatalf("WriteArtifact(%d): %v", tmdbID, err)
	}
}

// TestDoctorReportsUnverifiedArtifactCount: the TTL criterion
// reaches the operator, both as the JSON field and as one greppable line.
func TestDoctorReportsUnverifiedArtifactCount(t *testing.T) {
	t.Setenv("FNTV_TOKEN", "")
	fixture := newDoctorFixture(t, false)

	now := time.Now().Unix()
	day := int64(86400)
	fresh := now - 1*day
	old := now - 10*day
	seedVerifiedDoctorArtifact(t, fixture, 7101, "新验证", &fresh, fresh)
	seedVerifiedDoctorArtifact(t, fixture, 7102, "旧验证", &old, old)
	seedVerifiedDoctorArtifact(t, fixture, 7103, "从未验证", nil, old)

	out, err := runCLI(t, "--config", fixture.dir, "--json", "doctor")
	if err != nil {
		t.Fatalf("rk doctor --json: %v\n%s", err, out)
	}
	report := decodeDoctorReport(t, out)
	if report.Verify.TTLDays != 7 {
		t.Errorf("verify.ttl_days = %d, want the default 7", report.Verify.TTLDays)
	}
	if report.Verify.Total != 3 {
		t.Errorf("verify.total = %d, want 3", report.Verify.Total)
	}
	if report.Verify.VerifiedFresh != 1 {
		t.Errorf("verify.verified_fresh = %d, want 1", report.Verify.VerifiedFresh)
	}
	if report.Verify.NeverVerified != 1 {
		t.Errorf("verify.never_verified = %d, want 1", report.Verify.NeverVerified)
	}
	if report.Verify.Stale != 2 {
		t.Errorf("verify.stale = %d, want 2 (one verification expired, one never happened and written_at is 10 days old)",
			report.Verify.Stale)
	}

	// The human report has one machine-greppable line (like `scan:` and `prune:`).
	text, err := runCLI(t, "--config", fixture.dir, "doctor")
	if err != nil {
		t.Fatalf("rk doctor: %v\n%s", err, text)
	}
	want := "verify: ttl_days=7 total=3 verified_fresh=1 stale=2 never_verified=1"
	if !strings.Contains(text, want) {
		t.Errorf("doctor output has no %q line:\n%s", want, text)
	}
}

// TestDoctorVerifyTTLIsConfigurable: the TTL is a rules.yaml knob, not a code
// constant, and a short TTL turns a recently verified artifact stale.
func TestDoctorVerifyTTLIsConfigurable(t *testing.T) {
	t.Setenv("FNTV_TOKEN", "")
	fixture := newDoctorFixture(t, false)
	rulesBody := `match:
  auto_accept_score: 0.85
routing: []
lifecycle:
  prune:
    enabled: false
verify:
  ttl_days: 1
`
	if err := os.WriteFile(filepath.Join(fixture.dir, "rules.yaml"), []byte(rulesBody), 0o644); err != nil {
		t.Fatalf("write rules.yaml: %v", err)
	}

	now := time.Now().Unix()
	day := int64(86400)
	twoDaysAgo := now - 2*day
	seedVerifiedDoctorArtifact(t, fixture, 7201, "两条前验证", &twoDaysAgo, twoDaysAgo)

	out, err := runCLI(t, "--config", fixture.dir, "--json", "doctor")
	if err != nil {
		t.Fatalf("rk doctor --json: %v\n%s", err, out)
	}
	report := decodeDoctorReport(t, out)
	if report.Verify.TTLDays != 1 {
		t.Fatalf("verify.ttl_days = %d, want 1 (rules.yaml)", report.Verify.TTLDays)
	}
	if report.Verify.Stale != 1 || report.Verify.VerifiedFresh != 0 {
		t.Errorf("with ttl_days=1: stale=%d fresh=%d, want 1/0",
			report.Verify.Stale, report.Verify.VerifiedFresh)
	}
}

// TestDoctorTTLOnProductionShape: the estimate, measured on
// the production shape: 764 strm artifacts, none of which has
// ever been verified (the 775/775 NULL `scanned` story), all
// written 10 days ago. The TTL semantics must report every one of them as stale.
//
// It is also the "how to estimate" demonstration: stale counts an artifact whose
// last evidence (verified_at, else written_at) is older than ttl_days, so with a
// brand-new verified_at column the answer is "all of the existing rows" once they
// are older than the TTL — no backfill, no guess.
func TestDoctorTTLOnProductionShape(t *testing.T) {
	t.Setenv("FNTV_TOKEN", "")
	fixture := newDoctorFixture(t, false)
	const artifacts = 764
	now := time.Now().Unix()
	old := now - 10*24*60*60

	st, err := store.Open(fixture.dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	from := "test"
	for i := 0; i < artifacts; i++ {
		tmdbID := int64(900000 + i)
		name := fmt.Sprintf("剧%04d", i)
		if err := st.CreateTitle(ctx, &registry.Title{
			TMDBID: tmdbID, MediaType: "tv", NameZH: &name, State: registry.StateAvailable,
			DiscoveredFrom: &from, DiscoveredAt: &old, UpdatedAt: &old,
		}); err != nil {
			t.Fatalf("CreateTitle(%d): %v", tmdbID, err)
		}
		dir := filepath.Join(fixture.mediaRoot, "tv", fmt.Sprintf("%s (2026)", name))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		path := filepath.Join(dir, name+" S01E01.strm")
		if err := os.WriteFile(path, []byte("http://rk.test:7570/hls?tmdb=1&type=tv&season=1&ep=1\n"), 0o644); err != nil {
			t.Fatalf("write strm: %v", err)
		}
		season, episode := 1, 1
		if err := st.WriteArtifact(ctx, &registry.Artifact{
			TMDBID: &tmdbID, Season: &season, Episode: &episode,
			Path: &path, Kind: stringPointer("strm"), WrittenAt: &old,
		}); err != nil {
			t.Fatalf("WriteArtifact(%d): %v", i, err)
		}
	}

	out, err := runCLI(t, "--config", fixture.dir, "--json", "doctor")
	if err != nil {
		t.Fatalf("rk doctor --json: %v\n%s", err, out)
	}
	report := decodeDoctorReport(t, out)
	if report.Verify.Total != artifacts {
		t.Fatalf("verify.total = %d, want %d", report.Verify.Total, artifacts)
	}
	if report.Verify.NeverVerified != artifacts {
		t.Errorf("verify.never_verified = %d, want %d", report.Verify.NeverVerified, artifacts)
	}
	if report.Verify.VerifiedFresh != 0 {
		t.Errorf("verify.verified_fresh = %d, want 0", report.Verify.VerifiedFresh)
	}
	if report.Verify.Stale != artifacts {
		t.Errorf("verify.stale = %d, want %d (every existing strm predates the new column and the TTL)",
			report.Verify.Stale, artifacts)
	}
	t.Logf("production shape: verify=%+v", report.Verify)
}
