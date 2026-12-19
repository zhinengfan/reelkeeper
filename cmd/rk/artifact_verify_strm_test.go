package main

// Acceptance tests: old/new strm re-verification and bounded spot checks.
//
// The two strm shapes must both be recognised, verification depth must be
// reported (manifest vs a really sampled first segment), a bounded spot check must
// carry its own coverage evidence (order, candidates, observation window, budget,
// cancellation), and none of it may touch a title state, a file or a cleanup
// decision. Everything here is an httptest server plus a throwaway data directory:
// no real CMS, no NAS, no registry from a deployment.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/play"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// stableStrm is the stable address shape: work identity + episode coordinate,
// no site and no vod id.
func stableStrm(tmdbID int64, season, ep int) string {
	return fmt.Sprintf("http://rk.test:7570/hls?tmdb=%d&type=tv&season=%d&ep=%d", tmdbID, season, ep)
}

func probeStrm(tmdbID int64, key int) string {
	return stableStrm(tmdbID, 1, 1) + fmt.Sprintf("&probe=%d", key)
}

// strmServer serves the two shapes by query parameter so one stub covers both
// entries, and records what was asked. Segment behaviour is switchable:
//
//	segment=ok     a plausible MPEG-TS body (0x47 packets)
//	segment=jpeg   `Content-Type: video/mp2t` with JPEG bytes (field counterexample)
//	segment=short  a body shorter than the playback sample floor
//	segment=404    the segment is gone
//
// A `fail=` query marker makes the playlist itself fail (500), which is how the
// transient-failure test flips one row between runs.
type strmServer struct {
	mu       sync.Mutex
	requests []string
	failNext atomic.Bool
	// delay slows every response, which is how the budget test makes a pass
	// outlive its deadline.
	delay time.Duration
	// blocked lets a test hold a request open (cancellation / budget).
	blocked chan struct{}
	entered chan string
}

func (s *strmServer) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.requests = append(s.requests, r.URL.RawQuery)
		s.mu.Unlock()
		if s.entered != nil {
			select {
			case s.entered <- r.URL.RawQuery:
			default:
			}
		}
		if s.blocked != nil {
			select {
			case <-s.blocked:
			case <-r.Context().Done():
				return
			}
		}
		if s.delay > 0 {
			select {
			case <-time.After(s.delay):
			case <-r.Context().Done():
				return
			}
		}
		if s.failNext.Load() {
			http.Error(w, "upstream exploded", http.StatusInternalServerError)
			return
		}
		switch r.URL.Path {
		case "/seg.ts":
			s.serveSegment(w, r)
			return
		case "/hls":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			// The playlist points at our own /seg.ts, exactly like the rewritten
			// playlist the real endpoint serves.
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:2.0,\n/seg.ts?"+
				r.URL.RawQuery+"\n#EXT-X-ENDLIST\n")
			return
		default:
			http.NotFound(w, r)
		}
	}
}

func (s *strmServer) serveSegment(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Query().Get("segment") {
	case "jpeg":
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(jpegBytes())
	case "short":
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = io.WriteString(w, "tiny")
	case "404":
		http.Error(w, "gone", http.StatusNotFound)
	default:
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(tsSegmentBytes())
	}
}

// sawQuery reports whether any request carried the given query fragment.
func (s *strmServer) sawQuery(fragment string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, query := range s.requests {
		if strings.Contains(query, fragment) {
			return true
		}
	}
	return false
}

func (s *strmServer) requestCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

// tsSegmentBytes is a minimal MPEG-TS-looking body: 0x47 sync bytes at the packet
// stride the byte-level judgement checks, longer than the playback sample floor
// (config.MinPlaybackSampleBytes) so the body is judged on its bytes, not on its
// length.
func tsSegmentBytes() []byte {
	body := make([]byte, 188*8)
	for i := 0; i < len(body); i += 188 {
		body[i] = 0x47
	}
	return body
}

// jpegBytes is unmistakably not a media segment: a JPEG header padded past the
// sample floor, so it is rejected by the byte-level sniff (the field
// counterexample: `Content-Type: video/mp2t` over a JPEG).
func jpegBytes() []byte {
	body := make([]byte, 2048)
	copy(body, []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0xFF, 0xD9})
	return body
}

// TestArtifactVerifyDepthFirstSegmentSamplesTheFirstSegment is the depth half:
// manifest depth says the playlist parsed, first_segment depth
// says a real segment came back and its bytes are media. The two verdicts are
// distinguishable in the report, and a body that is not media fails at
// first_segment while the manifest itself was fine.
func TestArtifactVerifyDepthFirstSegmentSamplesTheFirstSegment(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	probe := &strmServer{}
	fixture.startProbeServer(t, probe.handler())

	good := fixture.writeArtifact(t, 300, "有片", "strm", probeStrm(300, 21)+"&segment=ok", nil)

	image := fixture.writeArtifact(t, 301, "假片", "strm", probeStrm(301, 22)+"&segment=jpeg", nil)

	short := fixture.writeArtifact(t, 302, "过短", "strm", probeStrm(302, 23)+"&segment=short", nil)

	out, err := runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify", "--depth", "first-segment")
	if err != nil {
		t.Fatalf("rk artifact verify --depth first-segment: %v\n%s", err, out)
	}
	report := decodeArtifactVerifyReport(t, out)
	if report.Depth != string(play.VerifyFirstSegment) {
		t.Errorf("depth = %q, want first_segment", report.Depth)
	}
	if report.Verified != 1 || report.Failed != 2 {
		t.Fatalf("verified/failed = %d/%d, want 1/2 (items=%+v)", report.Verified, report.Failed, report.Items)
	}
	byPath := map[string]artifactVerifyItem{}
	for _, item := range report.Items {
		byPath[item.Path] = item
	}
	if item := byPath[good]; !item.Verified || item.Depth != string(play.VerifyFirstSegment) ||
		item.SampledBytes <= 0 || item.Media != "mpeg-ts" || item.Segments != 1 {
		t.Errorf("good item = %+v, want verified at first_segment with a sampled TS body", item)
	}
	if item := byPath[image]; item.Failure != artifactVerifyNotMedia {
		t.Errorf("jpeg body failure = %q (%s), want %q", item.Failure, item.Detail, artifactVerifyNotMedia)
	}
	if item := byPath[short]; item.Failure != artifactVerifyNotMedia {
		t.Errorf("short body failure = %q (%s), want %q (the playback sample floor)", item.Failure, item.Detail, artifactVerifyNotMedia)
	}
	if report.Failures.NotMedia != 2 {
		t.Errorf("not_media count = %d, want 2", report.Failures.NotMedia)
	}

	// The same three rows at manifest depth only prove the playlist parsed.
	out, err = runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify")
	if err != nil {
		t.Fatalf("rk artifact verify (manifest): %v\n%s", err, out)
	}
	manifest := decodeArtifactVerifyReport(t, out)
	if manifest.Verified != 3 {
		t.Errorf("manifest depth verified = %d, want 3 (manifest depth does not judge the segment)", manifest.Verified)
	}
	for _, item := range manifest.Items {
		if item.Depth != string(play.VerifyManifest) || item.SampledBytes != 0 || item.Media != "" {
			t.Errorf("manifest item = %+v, want depth=manifest and no sample", item)
		}
	}
}

// TestArtifactVerifySegmentTransportFailureIsItsOwnClass keeps "the playlist is
// fine but the segment is gone" separate from "the playlist is bad": the fix is
// different (media CDN vs CMS entry).
func TestArtifactVerifySegmentTransportFailureIsItsOwnClass(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	probe := &strmServer{}
	fixture.startProbeServer(t, probe.handler())

	path := fixture.writeArtifact(t, 310, "缺片", "strm", probeStrm(310, 31)+"&segment=404", nil)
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
	if item.Failure != artifactVerifySampleFailed {
		t.Fatalf("failure = %q (%s), want %q", item.Failure, item.Detail, artifactVerifySampleFailed)
	}
	if item.Depth != string(play.VerifyFirstSegment) || item.Segments != 1 {
		t.Errorf("item = %+v, want the manifest part recorded (depth, segments)", item)
	}
}

// TestArtifactVerifyTransientFailureRecoversWithoutStateChange is the isolation
// requirement: a 5xx this pass leaves the row unverified (its verified_at
// untouched), a healthy next pass verifies it, and the title state / media files
// are identical throughout — a spot check is evidence, not a lifecycle decision.
func TestArtifactVerifyTransientFailureRecoversWithoutStateChange(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	probe := &strmServer{}
	fixture.startProbeServer(t, probe.handler())

	path := fixture.writeArtifact(t, 400, "抖动", "strm", probeStrm(400, 41), nil)

	if err := fixture.seedTitleState(t, 400, registry.StateAvailable); err != nil {
		t.Fatalf("seed title: %v", err)
	}
	original := readFileString(t, path)

	probe.failNext.Store(true)
	out, err := runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify", "--apply")
	if err != nil {
		t.Fatalf("first run: %v\n%s", err, out)
	}
	first := decodeArtifactVerifyReport(t, out)
	if first.Verified != 0 || first.Failures.HTTP5xx != 1 {
		t.Fatalf("first run verified/http_5xx = %d/%d, want 0/1", first.Verified, first.Failures.HTTP5xx)
	}
	if got := fixture.artifactVerifiedAt(t, path); got != nil {
		t.Fatalf("failed pass wrote verified_at=%d; a transient failure must not record success", *got)
	}
	if state := fixture.titleState(t, 400); state != registry.StateAvailable {
		t.Fatalf("title state = %s after a failed spot check, want Available (verify never drives lifecycle)", state)
	}

	probe.failNext.Store(false)
	out, err = runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify", "--apply")
	if err != nil {
		t.Fatalf("second run: %v\n%s", err, out)
	}
	second := decodeArtifactVerifyReport(t, out)
	if second.Verified != 1 {
		t.Fatalf("second run verified = %d, want 1 (recovery)", second.Verified)
	}
	if got := fixture.artifactVerifiedAt(t, path); got == nil {
		t.Fatal("recovered pass did not write verified_at")
	}
	if state := fixture.titleState(t, 400); state != registry.StateAvailable {
		t.Fatalf("title state = %s after recovery, want Available", state)
	}
	if got := readFileString(t, path); got != original {
		t.Fatalf("strm content changed by verification: %q", got)
	}
}

// TestArtifactVerifyBudgetSkipsInsteadOfFailing is the bounded-pass requirement:
// a budget that elapses mid-run marks the remaining rows skipped(budget) — not
// failed — and the coverage block says so, so a truncated pass cannot be read as
// a broken library.
func TestArtifactVerifyBudgetSkipsInsteadOfFailing(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	// Every probe takes 120ms while the pass has 150ms: the first row finishes
	// inside the budget, the second starts inside it, the third starts after it.
	probe := &strmServer{delay: 120 * time.Millisecond}
	fixture.startProbeServer(t, probe.handler())

	fixture.writeArtifact(t, 500, "慢一", "strm", probeStrm(500, 51), nil)

	fixture.writeArtifact(t, 501, "慢二", "strm", probeStrm(501, 52), nil)

	fixture.writeArtifact(t, 502, "慢三", "strm", probeStrm(502, 53), nil)

	out, err := runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify",
		"--budget", "150ms", "--timeout", "5s", "--concurrency", "1")
	if err != nil {
		t.Fatalf("rk artifact verify --budget: %v\n%s", err, out)
	}
	report := decodeArtifactVerifyReport(t, out)
	if !report.Coverage.BudgetHit {
		t.Errorf("coverage.budget_hit = false, want true (items=%+v)", report.Items)
	}
	if report.Skips.Budget == 0 {
		t.Errorf("skips.budget = 0, want at least one row skipped by the budget")
	}
	if report.Total != 3 {
		t.Errorf("total = %d, want 3", report.Total)
	}
	// A budget skip is not a failure and must not be counted in the denominator.
	attempted := 0
	for _, item := range report.Items {
		if item.Skipped {
			if item.SkipReason != artifactSkipBudget {
				t.Errorf("skipped item %s reason = %q, want budget", item.Path, item.SkipReason)
			}
			continue
		}
		attempted++
	}
	if report.Coverage.Examined != attempted {
		t.Errorf("coverage.examined = %d, want %d attempted rows", report.Coverage.Examined, attempted)
	}
	if report.Failed != 0 {
		t.Errorf("failed = %d, want 0: an unattempted row is not broken", report.Failed)
	}
	if report.Coverage.Candidates != 3 {
		t.Errorf("coverage.candidates = %d, want 3", report.Coverage.Candidates)
	}
	if report.Coverage.Examined == 0 {
		t.Errorf("coverage.examined = 0, want the rows that were probed inside the budget")
	}
}

// TestArtifactVerifyCancellationSkipsAndWritesNothing makes cancellation a skip
// rather than a verdict: a canceled pass records neither verified_at nor a
// verify_failed event, because nothing was observed.
func TestArtifactVerifyCancellationSkipsAndWritesNothing(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The stub cancels the pass while the first probe is in flight, which is the
	// shape of a scheduled run that was stopped (Ctrl-C, timer shutdown).
	stub := &strmServer{}
	canceling := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		stub.handler()(w, r)
	}))
	t.Cleanup(canceling.Close)
	installProbeRedirect(t, canceling.Listener.Addr().String())

	path := fixture.writeArtifact(t, 600, "取消", "strm", probeStrm(600, 61), nil)

	out, err := runCLIWithContext(t, ctx, "--config", fixture.dir, "--json", "artifact", "verify", "--apply")
	if err != nil {
		t.Fatalf("rk artifact verify (canceled): %v\n%s", err, out)
	}
	report := decodeArtifactVerifyReport(t, out)
	if !report.Coverage.Canceled {
		t.Errorf("coverage.canceled = false, want true (items=%+v)", report.Items)
	}
	if report.Skips.Canceled != 1 {
		t.Errorf("skips.canceled = %d, want 1", report.Skips.Canceled)
	}
	if report.Failed != 0 {
		t.Errorf("failed = %d, want 0: a canceled pass observed nothing to fail", report.Failed)
	}
	if got := fixture.artifactVerifiedAt(t, path); got != nil {
		t.Errorf("canceled pass wrote verified_at=%d", *got)
	}
	if payloads := fixture.eventPayloads(t, "artifact.verify_failed"); len(payloads) != 0 {
		t.Errorf("canceled pass wrote %d verify_failed events: %+v", len(payloads), payloads)
	}
}

// TestArtifactVerifySpotCheckRotationCoversTheLibrary is the periodic spot check
// requirement: --order due walks the rows with the least verification evidence
// first, so repeated bounded passes cover the whole library instead of re-checking
// the same rows, and the coverage block reports the observation window.
func TestArtifactVerifySpotCheckRotationCoversTheLibrary(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	probe := &strmServer{}
	fixture.startProbeServer(t, probe.handler())

	paths := make([]string, 0, 4)
	for i := 0; i < 4; i++ {
		paths = append(paths, fixture.writeArtifact(t, int64(700+i), fmt.Sprintf("轮转%d", i), "strm",
			probeStrm(int64(700+i), 70+i), nil))
	}

	pass := func(extra ...string) artifactVerifyReport {
		t.Helper()
		args := append([]string{"--config", fixture.dir, "--json", "artifact", "verify"}, extra...)
		out, err := runCLI(t, args...)
		if err != nil {
			t.Fatalf("rk artifact verify %v: %v\n%s", extra, err, out)
		}
		return decodeArtifactVerifyReport(t, out)
	}
	examinedPaths := func(report artifactVerifyReport) map[string]bool {
		seen := make(map[string]bool, len(report.Items))
		for _, item := range report.Items {
			seen[item.Path] = true
		}
		return seen
	}

	// The resumable spot check walks --order id (due is single-round priority and
	// deliberately has no cursor).
	first := pass("--limit", "2", "--order", "id", "--apply")
	if first.Coverage.Order != "id" || first.Coverage.CursorMode != "id" {
		t.Errorf("coverage = %+v, want order=id with an id cursor", first.Coverage)
	}
	if first.Coverage.Candidates != 4 || first.Total != 2 {
		t.Errorf("candidates/total = %d/%d, want 4/2", first.Coverage.Candidates, first.Total)
	}
	// Every row starts without evidence, so the first bounded pass observes two of
	// them and says so.
	if first.Coverage.NeverVerified != 2 || first.Coverage.OldestVerifiedAt != nil {
		t.Errorf("first pass coverage window = %+v, want 2 never-verified rows and no timestamp",
			first.Coverage)
	}
	firstSeen := examinedPaths(first)

	second := pass("--limit", "2", "--order", "id", "--after", first.Coverage.Next, "--apply")
	secondSeen := examinedPaths(second)
	for path := range secondSeen {
		if firstSeen[path] {
			t.Errorf("second bounded pass re-checked %s; --order due must rotate to the unobserved rows", path)
		}
	}
	if len(secondSeen) != 2 {
		t.Fatalf("second pass examined %d rows, want 2", len(secondSeen))
	}

	// All four rows now carry evidence; the third pass reports the observed window
	// instead of "never verified".
	third := pass("--limit", "2", "--order", "id")
	if third.Coverage.NeverVerified != 0 {
		t.Errorf("third pass never_verified = %d, want 0", third.Coverage.NeverVerified)
	}
	if third.Coverage.OldestVerifiedAt == nil || third.Coverage.NewestVerifiedAt == nil {
		t.Fatalf("third pass coverage window = %+v, want the observed verified_at range", third.Coverage)
	}
	if *third.Coverage.OldestVerifiedAt > *third.Coverage.NewestVerifiedAt {
		t.Errorf("coverage window is inverted: %+v", third.Coverage)
	}
	// And it re-examined the oldest evidence first — the rows verified in pass 1.
	thirdSeen := examinedPaths(third)
	overlap := 0
	for path := range thirdSeen {
		if firstSeen[path] {
			overlap++
		}
	}
	if overlap == 0 {
		t.Errorf("third pass examined %v, want the least recently verified rows (pass 1: %v)", thirdSeen, firstSeen)
	}
}

// --- fixture helpers used only by these tests ------------------------------

// seedTitleState inserts a title row in one state, so the tests can prove a
// verification pass never moves it.
func (f *artifactVerifyFixture) seedTitleState(t *testing.T, tmdbID int64, state registry.State) error {
	t.Helper()
	now := time.Now().Unix()
	name := fmt.Sprintf("title-%d", tmdbID)
	return f.st.CreateTitle(context.Background(), &registry.Title{
		TMDBID:    tmdbID,
		MediaType: "tv",
		NameZH:    &name,
		State:     state,
		UpdatedAt: &now,
	})
}

func (f *artifactVerifyFixture) titleState(t *testing.T, tmdbID int64) registry.State {
	t.Helper()
	title, err := f.st.GetTitle(context.Background(), tmdbID)
	if err != nil {
		t.Fatalf("GetTitle(%d): %v", tmdbID, err)
	}
	return title.State
}

// artifactVerifiedAt reads one row's verified_at by path.
func (f *artifactVerifyFixture) artifactVerifiedAt(t *testing.T, path string) *int64 {
	t.Helper()
	for _, artifact := range f.artifacts(t) {
		if artifact.Path != nil && *artifact.Path == path {
			return artifact.VerifiedAt
		}
	}
	t.Fatalf("artifact row for %s not found", path)
	return nil
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(body)
}

// runCLIWithContext runs the command tree with a cancellable context.
func runCLIWithContext(t *testing.T, ctx context.Context, args ...string) (string, error) {
	t.Helper()
	root := newRootCmd()
	var out strings.Builder
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(args)
	root.SetContext(ctx)
	err := root.Execute()
	return out.String(), err
}
