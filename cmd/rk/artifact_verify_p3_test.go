package main

// Further regressions: cursor/order consistency and the write-time content re-read.
//  1. The due order is (never-verified, verified_at, id) while a cursor can only be
//     an id: a high-id never-verified row used to starve every lower id. Due is now
//     a single-round priority view with no cursor; the resumable spot check is
//     `--order id`, advancing only over the contiguous processed prefix (so a budget
//     cut or out-of-order completions cannot jump the cursor over unexamined rows).
//  2. `--apply` once wrote verified_at for an address that no longer existed (the
//     file could be rewritten between probe and write). The write now re-reads the
//     strm and compares the exact target line (host/path/query, unredacted).
// httptest + t.TempDir() only.

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// flippableServer answers /hls and /seg.ts, and lets a test hold the first request
// open (swap the media file meanwhile) or delay selected rows.
type flippableServer struct {
	mu      sync.Mutex
	seen    []string
	holdOn  string        // query key (vod/tmdb) whose request blocks
	reached chan struct{} // closed/sent when holdOn's request arrives
	release chan struct{} // closed by the test to let it finish
	delay   map[string]time.Duration
}

func (s *flippableServer) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Query().Get("probe")
		if key == "" {
			key = r.URL.Query().Get("tmdb")
		}
		s.mu.Lock()
		s.seen = append(s.seen, r.URL.RawQuery)
		delay := s.delay[key]
		hold := s.holdOn != "" && s.holdOn == key
		s.mu.Unlock()

		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		if hold {
			select {
			case s.reached <- struct{}{}:
			default:
			}
			select {
			case <-s.release:
			case <-r.Context().Done():
				return
			}
		}
		if r.URL.Path == "/seg.ts" {
			body := make([]byte, 188*8)
			for i := 0; i < len(body); i += 188 {
				body[i] = 0x47
			}
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(body)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:2.0,\n/seg.ts?%s\n#EXT-X-ENDLIST\n",
			r.URL.RawQuery)
	}
}

// TestArtifactVerifyDueHasNoCursorAndIDOrderCoversEveryRow is finding 1's core:
// with a high id never verified and a low id already verified, `--order due`
// examines the high id first — and must not hand out a cursor (its ORDER BY is not
// an id order, so resuming would starve the low id). `--order id` is the resumable
// walk and reaches both rows across rounds.
func TestArtifactVerifyDueHasNoCursorAndIDOrderCoversEveryRow(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	probe := &flippableServer{}
	fixture.startProbeServer(t, probe.handler())

	// Each row is created and then given the coordinates plus the source locator
	// that make its legacy address provable (see identityGate: a legacy address
	// without a matching locator is diagnostics only).
	low := fixture.writeArtifact(t, 800, "低号已验证", "strm", probeStrm(800, 81), nil)
	if err := fixture.seedTitleSeasonEpisode(t, 800, 1, 1); err != nil {
		t.Fatalf("seed coordinates: %v", err)
	}

	high := fixture.writeArtifact(t, 801, "高号未验证", "strm", probeStrm(801, 82), nil)
	if err := fixture.seedTitleSeasonEpisode(t, 801, 1, 1); err != nil {
		t.Fatalf("seed coordinates: %v", err)
	}

	recent := time.Now().Unix()
	fixture.setVerifiedAtForPath(t, low, recent)

	// Due: the never-verified high id comes first, and no cursor is offered.
	out, err := runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify", "--order", "due", "--limit", "1")
	if err != nil {
		t.Fatalf("due pass: %v\n%s", err, out)
	}
	due := decodeArtifactVerifyReport(t, out)
	if len(due.Items) != 1 || due.Items[0].Path != high {
		t.Fatalf("due pass examined %+v, want the never-verified high id", due.Items)
	}
	if due.Coverage.CursorMode != "none" || due.Coverage.Next != "" || due.Coverage.CycleComplete {
		t.Fatalf("due coverage = %+v, want cursor_mode=none with no cursor and no cycle claim", due.Coverage)
	}
	if len(due.Warnings) == 0 || !strings.Contains(strings.Join(due.Warnings, "\n"), "--order id") {
		t.Errorf("due pass with --limit gave no warning pointing at --order id: %v", due.Warnings)
	}
	// A cursor cannot be combined with due: that combination is the starve bug.
	out, err = runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify",
		"--order", "due", "--limit", "1", "--after", due.Items[0].Path)
	_ = out
	if err == nil || !strings.Contains(err.Error(), "--after") || !strings.Contains(err.Error(), "--order id") {
		t.Fatalf("--after with --order due: err = %v, want a refusal naming --order id", err)
	}

	// ID order is the resumable walk: low id first, then the high id next round.
	first, err := runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify", "--order", "id", "--limit", "1", "--apply")
	if err != nil {
		t.Fatalf("id pass 1: %v\n%s", err, first)
	}
	report := decodeArtifactVerifyReport(t, first)
	if len(report.Items) != 1 || report.Items[0].Path != low {
		t.Fatalf("id pass 1 examined %+v, want the low id", report.Items)
	}
	if report.Coverage.CursorMode != "id" || report.Coverage.Next == "" || report.Coverage.CycleComplete {
		t.Fatalf("id pass 1 coverage = %+v, want a resumable cursor", report.Coverage)
	}

	second, err := runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify",
		"--order", "id", "--limit", "1", "--after", report.Coverage.Next, "--apply")
	if err != nil {
		t.Fatalf("id pass 2: %v\n%s", err, second)
	}
	report = decodeArtifactVerifyReport(t, second)
	if len(report.Items) != 1 || report.Items[0].Path != high {
		t.Fatalf("id pass 2 examined %+v, want the high id", report.Items)
	}
	// The high row was the last row of a *full* page (limit 1), so the walk is not
	// known to be over yet: one more round returns the empty page that completes it.
	if report.Coverage.CycleComplete || report.Coverage.Next == "" {
		t.Fatalf("id pass 2 coverage = %+v, want a cursor until the empty page", report.Coverage)
	}
	third, err := runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify",
		"--order", "id", "--limit", "1", "--after", report.Coverage.Next)
	if err != nil {
		t.Fatalf("id pass 3: %v\n%s", err, third)
	}
	report = decodeArtifactVerifyReport(t, third)
	if !report.Coverage.CycleComplete || report.Coverage.Next != "" {
		t.Fatalf("id pass 3 coverage = %+v, want cycle_complete with no cursor after the empty page", report.Coverage)
	}
	// Both rows really were verified and the low one was not starved.
	for _, path := range []string{low, high} {
		if fixture.artifactVerifiedAt(t, path) == nil {
			t.Errorf("row %s was never verified", path)
		}
	}
}

// TestArtifactVerifyIDModeBudgetTailKeepsCursor is finding 1's second half: a page
// shorter than --limit whose tail was cut by the budget must not be reported as a
// completed cycle — the unexamined tail would be dropped forever.
func TestArtifactVerifyIDModeBudgetTailKeepsCursor(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	probe := &flippableServer{delay: map[string]time.Duration{
		"92": 2 * time.Second,
		"93": 2 * time.Second,
	}}
	fixture.startProbeServer(t, probe.handler())

	paths := make([]string, 0, 3)
	for i, vod := range []int{91, 92, 93} {
		paths = append(paths, fixture.writeArtifact(t, int64(900+i), fmt.Sprintf("行%d", i), "strm", probeStrm(int64(900+i), vod), nil))
	}

	// --limit 5 over three rows: a short page. The first probe responds immediately.
	// The tail waits past this pass’s budget.
	out, err := runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify",
		"--order", "id", "--limit", "5", "--budget", "600ms", "--timeout", "5s", "--concurrency", "1", "--apply")
	if err != nil {
		t.Fatalf("budget pass: %v\n%s", err, out)
	}
	report := decodeArtifactVerifyReport(t, out)
	if !report.Coverage.BudgetHit {
		t.Fatalf("coverage.budget_hit = false, want true (items=%+v)", report.Items)
	}
	if report.Coverage.CycleComplete {
		t.Fatalf("a budget cut tail was reported as a completed cycle: coverage=%+v", report.Coverage)
	}
	if report.Coverage.Next == "" {
		t.Fatalf("no cursor after a budget-cut short page: coverage=%+v items=%+v", report.Coverage, report.Items)
	}
	// The cursor stops at the last row that actually got a verdict.
	if got, want := report.Coverage.Next, fmt.Sprintf("%d", artifactIDOf(t, fixture, paths[0])); got != want {
		t.Fatalf("coverage.next = %q, want %q (the first row only)", got, want)
	}

	// The next round resumes there and reaches the tail.
	out, err = runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify",
		"--order", "id", "--limit", "5", "--after", report.Coverage.Next, "--apply")
	if err != nil {
		t.Fatalf("resumed pass: %v\n%s", err, out)
	}
	resumed := decodeArtifactVerifyReport(t, out)
	if resumed.Total != 2 {
		t.Fatalf("resumed pass examined %d rows, want the 2 remaining", resumed.Total)
	}
	for _, path := range paths[1:] {
		if fixture.artifactVerifiedAt(t, path) == nil {
			t.Errorf("tail row %s was never verified after resuming", path)
		}
	}
}

// TestArtifactVerifyIDModeConcurrentOrderDoesNotSkipRows is finding 1's third
// half: with concurrency the completions are out of order. The cursor must follow
// the contiguous processed prefix, never the highest finished id — otherwise the
// slow rows in front of it are skipped on the next round.
func TestArtifactVerifyIDModeConcurrentOrderDoesNotSkipRows(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	// Row 1 is slow, rows 2 and 3 are fast: the fast ones finish first.
	probe := &flippableServer{delay: map[string]time.Duration{"101": 3 * time.Second}}
	fixture.startProbeServer(t, probe.handler())

	paths := make([]string, 0, 3)
	for i, vod := range []int{101, 102, 103} {
		paths = append(paths, fixture.writeArtifact(t, int64(950+i), fmt.Sprintf("并发%d", i), "strm", probeStrm(int64(950+i), vod), nil))
		if err := fixture.seedTitleSeasonEpisode(t, int64(950+i), 1, 1); err != nil {
			t.Fatalf("seed coordinates: %v", err)
		}
	}

	out, err := runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify",
		"--order", "id", "--limit", "3", "--budget", "600ms", "--timeout", "5s", "--concurrency", "3", "--apply")
	if err != nil {
		t.Fatalf("concurrent pass: %v\n%s", err, out)
	}
	report := decodeArtifactVerifyReport(t, out)
	if !report.Coverage.BudgetHit {
		t.Fatalf("coverage.budget_hit = false, want true (items=%+v)", report.Items)
	}
	// Rows 2 and 3 finished, row 1 did not: the prefix is empty, so there is no
	// cursor to hand out — the slow head must be examined again next round.
	if report.Coverage.Next != "" {
		t.Fatalf("coverage.next = %q, want none: the cursor must not jump over the unfinished row 1", report.Coverage.Next)
	}
	if report.Coverage.CycleComplete {
		t.Fatalf("an out-of-order page was reported as a completed cycle")
	}

	// A full re-run (no budget) reaches row 1 as well.
	out, err = runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify", "--order", "id", "--apply")
	if err != nil {
		t.Fatalf("full pass: %v\n%s", err, out)
	}
	for _, path := range paths {
		if fixture.artifactVerifiedAt(t, path) == nil {
			t.Errorf("row %s was never verified", path)
		}
	}
}

// TestArtifactVerifyContentSwapIsNotWritten is finding 2: the probe answers for the
// address that was in the file, the file is then rewritten (another work's address),
// and the write must not record that proof. The exact target line, unredacted, is
// what gets compared — a redacted form would consider every /hls URL equal.
func TestArtifactVerifyContentSwapIsNotWritten(t *testing.T) {
	fixture := newArtifactVerifyFixture(t)
	probe := &flippableServer{holdOn: "111", reached: make(chan struct{}, 1), release: make(chan struct{})}
	fixture.startProbeServer(t, probe.handler())

	path := fixture.writeArtifact(t, 1000, "换内容", "strm", probeStrm(1000, 111), nil)
	if err := fixture.seedTitleSeasonEpisode(t, 1000, 1, 1); err != nil {
		t.Fatalf("seed coordinates: %v", err)
	}

	swapped := false
	go func() {
		<-probe.reached
		// Another work's live address, with a different host and query: it would
		// answer 200 too, which is exactly why the content has to be compared.
		if err := os.WriteFile(path, []byte("http://rk.test:7570/hls?tmdb=999&type=tv&season=1&ep=4\n"), 0o644); err != nil {
			t.Errorf("swap strm: %v", err)
		}
		swapped = true
		close(probe.release)
	}()

	out, err := runCLI(t, "--config", fixture.dir, "--json", "artifact", "verify", "--apply", "--timeout", "10s")
	if err != nil {
		t.Fatalf("rk artifact verify: %v\n%s", err, out)
	}
	if !swapped {
		t.Fatal("the probe never reached the server; the swap did not happen")
	}
	report := decodeArtifactVerifyReport(t, out)
	if report.Verified != 0 || report.Failures.ContentChanged != 1 {
		t.Fatalf("verified/content_changed = %d/%d, want 0/1 (items=%+v)",
			report.Verified, report.Failures.ContentChanged, report.Items)
	}
	var item artifactVerifyItem
	for _, candidate := range report.Items {
		if candidate.Path == path {
			item = candidate
		}
	}
	if !item.ContentChanged || item.Applied {
		t.Fatalf("item = %+v, want content_changed and not applied", item)
	}
	if got := fixture.artifactVerifiedAt(t, path); got != nil {
		t.Fatalf("verified_at was written for an address that is no longer in the file (%d)", *got)
	}
	if joined := strings.Join(report.Warnings, "\n"); !strings.Contains(joined, "changed after the probe") {
		t.Errorf("warnings = %v, want one naming the content change", report.Warnings)
	}
}

func TestArtifactVerifyCancelBeforeClassification(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	path := "/nonexistent.strm"
	v := &artifactVerifier{}
	items := v.verify(ctx, []registry.Artifact{{ID: 7, Path: &path}})
	if len(items) != 1 || items[0].SkipReason != artifactSkipCanceled || items[0].Failure != "" {
		t.Fatalf("canceled verification fabricated a verdict: %+v", items)
	}
}

// artifactIDOf resolves the artifact id of a path for cursor assertions.
func artifactIDOf(t *testing.T, fixture *artifactVerifyFixture, path string) int64 {
	t.Helper()
	for _, artifact := range fixture.artifacts(t) {
		if artifact.Path != nil && *artifact.Path == path {
			return artifact.ID
		}
	}
	t.Fatalf("artifact row for %s not found", path)
	return 0
}

// setVerifiedAtForPath stamps one row's verified_at through the store's public
// writer (fixture setup only).
func (f *artifactVerifyFixture) setVerifiedAtForPath(t *testing.T, path string, at int64) {
	t.Helper()
	rows, err := f.st.ListArtifactsByPath(context.Background(), path)
	if err != nil || len(rows) == 0 {
		t.Fatalf("ListArtifactsByPath(%s): %v (%d rows)", path, err, len(rows))
	}
	if err := f.st.MarkArtifactVerified(context.Background(), rows[0].ID, time.Unix(at, 0)); err != nil {
		t.Fatalf("MarkArtifactVerified(%s): %v", path, err)
	}
}
