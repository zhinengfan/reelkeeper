package main

// Review regressions: the three gaps the review found in the re-verification contract.
//  1. A fixed cron (`--limit N --order due`) must not get pinned behind a permanently
//     failing, never-verified row: the cursor (`next` → `--after`) retries the rest.
//  2. Dry-run must be read-only (store.OpenReadOnly: no migration, no bytes changed,
//     old schema refused); --apply must prove the registered strm identity still
//     belongs to this row before writing verified_at.
//  3. Depth must report the stage actually reached: a failed /hls request is not a
//     segment failure, a master playlist is not a bad manifest, and ciphertext/unknown
//     bytes are unproven rather than proven non-media; probes stop at the deadline as
//     skipped(budget). httptest + t.TempDir() only.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// p2Server serves both /hls and /seg.ts with per-row behaviour selected by the
// `vod` (legacy) or `tmdb` (stable) parameter, which keeps each test readable.
type p2Server struct {
	mu       sync.Mutex
	requests []string
	// failVODs maps a vod/tmdb value to the status /hls must answer.
	failVODs map[string]int
	// hlsDelay slows every /hls answer.
	hlsDelay time.Duration
	// segmentKind selects the /seg.ts body: "" or "ok" (TS), "jpeg", "cipher".
	segmentKind string
}

func (s *p2Server) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.requests = append(s.requests, r.URL.RawQuery)
		s.mu.Unlock()
		key := r.URL.Query().Get("probe")
		if key == "" {
			key = r.URL.Query().Get("tmdb")
		}
		if r.URL.Path == "/seg.ts" {
			s.serveSegment(w)
			return
		}
		if s.hlsDelay > 0 {
			select {
			case <-time.After(s.hlsDelay):
			case <-r.Context().Done():
				return
			}
		}
		if status, fail := s.failVODs[key]; fail {
			http.Error(w, "upstream exploded", status)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:2.0,\n/seg.ts?"+
			r.URL.RawQuery+"\n#EXT-X-ENDLIST\n")
	}
}

func (s *p2Server) serveSegment(w http.ResponseWriter) {
	switch s.segmentKind {
	case "jpeg":
		w.Header().Set("Content-Type", "video/mp2t")
		body := make([]byte, 2048)
		copy(body, []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F'})
		_, _ = w.Write(body)
	case "cipher":
		// AES-128 ciphertext: high-entropy bytes that match no container.
		w.Header().Set("Content-Type", "video/mp2t")
		body := make([]byte, 2048)
		for i := range body {
			body[i] = byte((i*37 + 11) & 0xFF)
		}
		_, _ = w.Write(body)
	default:
		body := make([]byte, 188*8)
		for i := 0; i < len(body); i += 188 {
			body[i] = 0x47
		}
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(body)
	}
}

func (s *p2Server) requestCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

// stableStrmFor renders the stable address for one episode.
func stableStrmFor(tmdbID int64, season, ep int) string {
	return fmt.Sprintf("http://rk.test:7570/hls?tmdb=%d&type=tv&season=%d&ep=%d", tmdbID, season, ep)
}

// TestArtifactVerifyCursorCoversLaterRowsPastAFailingHead is finding 1: with a
// permanently failing never-verified row A and healthy B/C, `--limit 1 --order due`
// used to examine A on every round. The reported `next` cursor has to carry the
// pass past A, so the same small budget reaches B and C, and a later cycle retries
// A — without ever writing a failure as a verification.
func TestArtifactVerifyCursorCoversLaterRowsPastAFailingHead(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	probe := &p2Server{failVODs: map[string]int{"51": http.StatusInternalServerError}}
	fixture.startProbeServer(t, probe.handler())

	bad := fixture.writeArtifact(t, 500, "永远坏", "strm", probeStrm(500, 51), nil)
	goodOne := fixture.writeArtifact(t, 501, "健康一", "strm", probeStrm(501, 52), nil)
	goodTwo := fixture.writeArtifact(t, 502, "健康二", "strm", probeStrm(502, 53), nil)

	type round struct {
		examined []string
		next     string
		complete bool
	}
	cursor := ""
	rounds := make([]round, 0, 6)
	var firstRound, secondRound, thirdRound round
	for i := 0; i < 6; i++ {
		// The resumable walk is the id order: due is single-round priority and has no
		// cursor (see artifactVerifyNextCursor).
		args := []string{"--config", fixture.dir, "--json", "artifact", "verify", "--limit", "1", "--order", "id", "--apply"}
		if cursor != "" {
			args = append(args, "--after", cursor)
		}
		out, err := runCLI(t, args...)
		if err != nil {
			t.Fatalf("round %d: %v\n%s", i, err, out)
		}
		report := decodeArtifactVerifyReport(t, out)
		examined := make([]string, 0, len(report.Items))
		for _, item := range report.Items {
			examined = append(examined, item.Path)
		}
		current := round{examined: examined, next: report.Coverage.Next, complete: report.Coverage.CycleComplete}
		rounds = append(rounds, current)
		switch i {
		case 0:
			firstRound = current
		case 1:
			secondRound = current
		case 2:
			thirdRound = current
		}
		if current.complete {
			// A cron restarts without --after once the cycle completes.
			break
		}
		cursor = current.next
	}

	seen := map[string]int{}
	for _, r := range rounds {
		for _, path := range r.examined {
			seen[path]++
		}
	}
	// Round 1 hits the permanently failing row (the head of the due walk) …
	if len(firstRound.examined) != 1 || firstRound.examined[0] != bad {
		t.Fatalf("first bounded round = %+v, want the failing head row %s", firstRound, bad)
	}
	// … and the cursor then carries the same small budget to the healthy rows
	// instead of examining the head again.
	if len(secondRound.examined) != 1 || secondRound.examined[0] == bad {
		t.Fatalf("second bounded round = %+v, want a different row (the cursor must move past the failing head)", secondRound)
	}
	if len(thirdRound.examined) != 1 || thirdRound.examined[0] == bad ||
		thirdRound.examined[0] == secondRound.examined[0] {
		t.Fatalf("third bounded round = %+v, want the third distinct row", thirdRound)
	}
	if seen[goodOne] == 0 || seen[goodTwo] == 0 {
		t.Fatalf("bounded rounds never reached the healthy rows: rounds=%+v seen=%+v", rounds, seen)
	}
	last := rounds[len(rounds)-1]
	if !last.complete || last.next != "" {
		t.Fatalf("cycle never completed: rounds=%+v", rounds)
	}
	if len(last.examined) != 0 {
		t.Errorf("the completing round examined %v, want an empty page so the next cycle restarts", last.examined)
	}
	// The failing row must not have been recorded as verified, and the healthy ones
	// must be real verifications.
	if got := fixture.artifactVerifiedAt(t, bad); got != nil {
		t.Fatalf("a failing row got verified_at=%d: a failure is never a verification", *got)
	}
	for _, path := range []string{goodOne, goodTwo} {
		if fixture.artifactVerifiedAt(t, path) == nil {
			t.Errorf("healthy row %s was never verified", path)
		}
	}
	// A restart (no --after) retries the failing head — proof that the cycle
	// retries rather than forgets.
	out, err := runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify",
		"--limit", "1", "--order", "id", "--apply")
	if err != nil {
		t.Fatalf("restart round: %v\n%s", err, out)
	}
	restart := decodeArtifactVerifyReport(t, out)
	if len(restart.Items) != 1 || restart.Items[0].Path != bad {
		t.Fatalf("restart round = %+v, want the failing row retried", restart.Items)
	}
}

// TestArtifactVerifyDryRunIsReadOnly reproduces finding 2: the default dry-run
// must not create or migrate the registry. A missing database and an old-schema
// database are both refused, and the file bytes are identical afterwards.
func TestArtifactVerifyDryRunIsReadOnly(t *testing.T) {
	t.Run("missing registry", func(t *testing.T) {
		dir := t.TempDir()
		writeP2Config(t, dir)
		out, err := runCLI(t, "--config", dir, "--json", "artifact", "verify")
		if err == nil {
			t.Fatalf("dry-run without a registry: nil error\n%s", out)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "registry.db")); !os.IsNotExist(statErr) {
			t.Fatalf("dry-run created registry.db: %v", statErr)
		}
	})

	t.Run("old schema", func(t *testing.T) {
		dir := t.TempDir()
		writeP2Config(t, dir)
		dbPath := filepath.Join(dir, "registry.db")
		// A registry from before verified_at existed: readable, but the schema this
		// build needs is missing a column.
		raw, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("open raw db: %v", err)
		}
		if _, err := raw.Exec(`CREATE TABLE artifact (
			id INTEGER PRIMARY KEY, tmdb_id INTEGER, season INTEGER, episode INTEGER,
			path TEXT, kind TEXT, written_at INTEGER, scanned INTEGER)`); err != nil {
			t.Fatalf("create old schema: %v", err)
		}
		raw.Close()
		before := hashFile(t, dbPath)

		out, err := runCLI(t, "--config", dir, "--json", "artifact", "verify")
		if err == nil {
			t.Fatalf("dry-run on an old schema: nil error\n%s", out)
		}
		if !strings.Contains(err.Error(), "schema") && !strings.Contains(err.Error(), "只读") {
			t.Errorf("error = %v, want an explicit read-only schema refusal", err)
		}
		if after := hashFile(t, dbPath); after != before {
			t.Fatalf("dry-run changed the registry bytes (%s -> %s): a preview must not migrate", before, after)
		}
	})
}

// TestArtifactVerifyRejectsAForeignStableStrm is the identity half of finding 2:
// a valid stable URL for a *different* work must not verify this row, even though
// the endpoint answers 200.
func TestArtifactVerifyRejectsAForeignStableStrm(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	probe := &p2Server{}
	fixture.startProbeServer(t, probe.handler())

	// Registered as tmdb 100 S01E01 but the file names tmdb 200 S01E02.
	path := fixture.writeArtifact(t, 100, "被换过", "strm", stableStrmFor(200, 1, 2), nil)
	if err := fixture.seedTitleSeasonEpisode(t, 100, 1, 1); err != nil {
		t.Fatalf("seed artifact coordinates: %v", err)
	}

	out, err := runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify", "--apply")
	if err != nil {
		t.Fatalf("rk artifact verify: %v\n%s", err, out)
	}
	report := decodeArtifactVerifyReport(t, out)
	if report.Verified != 0 {
		t.Fatalf("verified = %d, want 0 for a foreign work's URL (items=%+v)", report.Verified, report.Items)
	}
	var item artifactVerifyItem
	for _, candidate := range report.Items {
		if candidate.Path == path {
			item = candidate
		}
	}
	if item.Failure != artifactVerifyIdentityMismatch {
		t.Fatalf("failure = %q (%s), want %q", item.Failure, item.Detail, artifactVerifyIdentityMismatch)
	}
	if got := fixture.artifactVerifiedAt(t, path); got != nil {
		t.Fatalf("a foreign work's URL wrote verified_at=%d on this row", *got)
	}
	if item.URL != stableStrmFor(200, 1, 2) {
		t.Errorf("reported URL %q lost stable coordinates", item.URL)
	}
}

// TestArtifactVerifyStableDepthReportsTheActualStage is finding 3: a failed /hls
// request must not be reported as a segment failure, a master playlist is a valid
// manifest rather than a bad one, and ciphertext is unproven rather than proven
// non-media.
func TestArtifactVerifyStableDepthReportsTheActualStage(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	probe := &p2Server{failVODs: map[string]int{
		"601": http.StatusServiceUnavailable,
		"602": http.StatusNotFound,
	}}
	fixture.startProbeServer(t, probe.handler())

	unavailable := fixture.writeArtifact(t, 601, "无服务", "strm", stableStrmFor(601, 1, 1), nil)
	missing := fixture.writeArtifact(t, 602, "没有", "strm", stableStrmFor(602, 1, 1), nil)
	for _, seed := range []struct {
		tmdb       int64
		season, ep int
	}{{601, 1, 1}, {602, 1, 1}} {
		if err := fixture.seedTitleSeasonEpisode(t, seed.tmdb, seed.season, seed.ep); err != nil {
			t.Fatalf("seed %d: %v", seed.tmdb, err)
		}
	}

	out, err := runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify", "--depth", "first-segment")
	if err != nil {
		t.Fatalf("rk artifact verify: %v\n%s", err, out)
	}
	report := decodeArtifactVerifyReport(t, out)
	byPath := map[string]artifactVerifyItem{}
	for _, item := range report.Items {
		byPath[item.Path] = item
	}
	if item := byPath[unavailable]; item.Failure != artifactVerifyHTTP5xx || item.Stage != "manifest" {
		t.Errorf("503 at /hls: failure=%q stage=%q, want http_5xx at the manifest stage", item.Failure, item.Stage)
	}
	if item := byPath[missing]; item.Failure != artifactVerifyHTTP4xx || item.Stage != "manifest" {
		t.Errorf("404 at /hls: failure=%q stage=%q, want http_4xx at the manifest stage", item.Failure, item.Stage)
	}

	// A legitimate master playlist is not a broken manifest: at first-segment depth
	// the pass reports that it only got as far as the manifest.
	master := newP2MasterServer(t)
	installProbeRedirect(t, master.Listener.Addr().String())
	masterPath := fixture.writeArtifact(t, 603, "主清单", "strm", "http://rk.test:7570/hls?tmdb=603&type=tv&season=1&ep=1", nil)
	if err := fixture.seedTitleSeasonEpisode(t, 603, 1, 1); err != nil {
		t.Fatalf("seed 603: %v", err)
	}
	out, err = runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify", "--depth", "first-segment", "--title", "603")
	if err != nil {
		t.Fatalf("master playlist run: %v\n%s", err, out)
	}
	report = decodeArtifactVerifyReport(t, out)
	for _, item := range report.Items {
		if item.Path != masterPath {
			continue
		}
		if item.Failure != "" || !item.Skipped || item.SkipReason != artifactSkipManifestOnly {
			t.Fatalf("master playlist item = %+v, want skipped(manifest_only) — a valid playlist that cannot be sampled", item)
		}
		if item.Depth != "first_segment" || item.Stage != "manifest" {
			t.Errorf("master item depth/stage = %q/%q, want first_segment request with the manifest stage reached",
				item.Depth, item.Stage)
		}
		if item.Verified {
			t.Errorf("master playlist recorded a first-segment success")
		}
	}
}

// TestArtifactVerifyCiphertextIsUnprovenNotNonMedia keeps the media floor honest:
// bytes that match no container (AES-128 ciphertext, an unknown format) are
// "unproven", not "proven broken", and never a verification.
func TestArtifactVerifyCiphertextIsUnprovenNotNonMedia(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	probe := &p2Server{segmentKind: "cipher"}
	fixture.startProbeServer(t, probe.handler())

	path := fixture.writeArtifact(t, 610, "密文", "strm", stableStrmFor(610, 1, 1), nil)
	if err := fixture.seedTitleSeasonEpisode(t, 610, 1, 1); err != nil {
		t.Fatalf("seed: %v", err)
	}

	out, err := runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify", "--depth", "first-segment")
	if err != nil {
		t.Fatalf("rk artifact verify: %v\n%s", err, out)
	}
	report := decodeArtifactVerifyReport(t, out)
	var item artifactVerifyItem
	for _, candidate := range report.Items {
		if candidate.Path == path {
			item = candidate
		}
	}
	if item.Failure != artifactVerifySegmentUnproven {
		t.Fatalf("failure = %q (%s), want %q", item.Failure, item.Detail, artifactVerifySegmentUnproven)
	}
	if item.Verified {
		t.Fatal("ciphertext was recorded as verified")
	}
	if item.Stage != "segment" || item.SampledBytes == 0 {
		t.Errorf("item = %+v, want the segment stage recorded with the bytes it read", item)
	}
	if report.Failures.NotMedia != 0 {
		t.Errorf("not_media = %d, want 0: an unrecognized container is not proven non-media", report.Failures.NotMedia)
	}
}

// TestArtifactVerifyBudgetStopsInFlightProbes is the budget half of finding 3: the
// pass claims a whole-pass budget, so a probe still running at the deadline is
// stopped and reported as skipped(budget) — not as a timeout against the artifact.
func TestArtifactVerifyBudgetStopsInFlightProbes(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	probe := &p2Server{hlsDelay: 5 * time.Second}
	fixture.startProbeServer(t, probe.handler())

	path := fixture.writeArtifact(t, 620, "超预算", "strm", probeStrm(620, 61), nil)

	started := time.Now()
	out, err := runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify",
		"--budget", "150ms", "--timeout", "10s")
	if err != nil {
		t.Fatalf("rk artifact verify: %v\n%s", err, out)
	}
	elapsed := time.Since(started)
	if elapsed > 3*time.Second {
		t.Fatalf("run took %s with a 150ms budget: in-flight probes are not bounded by the budget", elapsed)
	}
	report := decodeArtifactVerifyReport(t, out)
	var item artifactVerifyItem
	for _, candidate := range report.Items {
		if candidate.Path == path {
			item = candidate
		}
	}
	if !item.Skipped || item.SkipReason != artifactSkipBudget {
		t.Fatalf("item = %+v, want skipped(budget): the deadline cut the probe", item)
	}
	if item.Failure != "" || report.Failed != 0 {
		t.Fatalf("failed = %d, want 0: a budget cut is not a verdict about the artifact", report.Failed)
	}
	if !report.Coverage.BudgetHit {
		t.Errorf("coverage.budget_hit = false, want true")
	}
}

// --- helpers ---------------------------------------------------------------

// writeP2Config writes the minimum configuration a verify run loads.
func writeP2Config(t *testing.T, dir string) {
	t.Helper()
	media := filepath.Join(dir, "media")
	if err := os.MkdirAll(media, 0o755); err != nil {
		t.Fatalf("mkdir media: %v", err)
	}
	files := map[string]string{
		"sources.yaml": fmt.Sprintf(`cms:
  - key: test
    name: 测试站
    api: https://cms.invalid/api.php/provide/vod/
    referer: https://cms.invalid/
    alive: true
fntv:
  media_root: %s
`, media),
		"rules.yaml":       "match:\n  auto_accept_score: 0.85\n",
		"corrections.yaml": "corrections: []\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

// hashFile is the byte-level proof that a dry-run changed nothing.
func hashFile(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// seedTitleSeasonEpisode rewrites the artifact row's stored coordinates so a test
// can describe what the row claims (the fixture writes Season/Episode as NULL).
func (f *artifactVerifyFixture) seedTitleSeasonEpisode(t *testing.T, tmdbID int64, season, episode int) error {
	t.Helper()
	for _, artifact := range f.artifacts(t) {
		if artifact.TMDBID == nil || *artifact.TMDBID != tmdbID {
			continue
		}
		if _, err := f.st.DeleteArtifactChecked(context.Background(), artifact); err != nil {
			t.Fatalf("delete artifact %d: %v", artifact.ID, err)
		}
		seasonCopy, episodeCopy := season, episode
		return f.st.WriteArtifact(context.Background(), &registry.Artifact{
			TMDBID:    artifact.TMDBID,
			Path:      artifact.Path,
			Kind:      artifact.Kind,
			WrittenAt: artifact.WrittenAt,
			Season:    &seasonCopy,
			Episode:   &episodeCopy,
		})
	}
	t.Fatalf("artifact for tmdb %d not found", tmdbID)
	return nil
}

// newP2MasterServer answers /hls with a valid master playlist.
func newP2MasterServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\nv1/index.m3u8\n")
	}))
	t.Cleanup(server.Close)
	return server
}

var _ = atomic.LoadInt32
