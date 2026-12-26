package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/queue"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// openQueueCLIStore opens the registry inside a CLI test data directory.
func openQueueCLIStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open registry: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// seedQueueTitle inserts one title for resolve tests.
func seedQueueTitle(t *testing.T, st *store.Store, tmdbID int64, state registry.State) {
	t.Helper()
	name := "CLI 测试剧"
	if err := st.CreateTitle(context.Background(), &registry.Title{
		TMDBID: tmdbID, MediaType: "tv", NameZH: &name, State: state,
	}); err != nil {
		t.Fatalf("create title %d: %v", tmdbID, err)
	}
}

// seedQueueDecision pushes one decision into the CLI test database.
func seedQueueDecision(t *testing.T, st *store.Store, kind string, payload any) int64 {
	t.Helper()
	id, err := st.PushDecision(context.Background(), kind, payload)
	if err != nil {
		t.Fatalf("push %s decision: %v", kind, err)
	}
	return id
}

// queueDecision returns a stored decision.
func queueDecision(t *testing.T, st *store.Store, id int64) *registry.DecisionQueue {
	t.Helper()
	decision, err := st.GetDecision(context.Background(), id)
	if err != nil {
		t.Fatalf("get decision %d: %v", id, err)
	}
	return decision
}

// TestQueuePendingCLIJSONShape: --json keeps the backlog summary and the
// detail page in separate keys, and --limit only pages the detail list.
func TestQueuePendingCLIJSONShape(t *testing.T) {
	dir := writeCLIConfigDir(t)
	st := openQueueCLIStore(t, dir)

	first := seedQueueDecision(t, st, queue.KindNoSource, map[string]any{"tmdb_id": 11, "name": "甲"})
	seedQueueDecision(t, st, queue.KindScanFailed, map[string]any{"path": "/tv/a.strm"})
	second := seedQueueDecision(t, st, queue.KindNoSource, map[string]any{"tmdb_id": 12, "name": "乙"})

	stdout, stderr, err := runRoot(t, "queue", "pending", "--kind", "no_source", "--limit", "1", "--json", "--config", dir)
	if err != nil {
		t.Fatalf("queue pending: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	t.Logf("rk queue pending --kind no_source --limit 1 --json:\n%s", stdout)

	var page struct {
		Kind      string                       `json:"kind"`
		Limit     int                          `json:"limit"`
		Total     int64                        `json:"total"`
		Truncated bool                         `json:"truncated"`
		Kinds     []queue.KindSummary          `json:"kinds"`
		Items     []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal([]byte(stdout), &page); err != nil {
		t.Fatalf("decode %q: %v", stdout, err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("items = %d, want 1 after --limit 1", len(page.Items))
	}
	// Summary counts the whole scope (2 no_source rows), not just the page.
	if page.Kind != queue.KindNoSource || page.Limit != 1 || page.Total != 2 || !page.Truncated {
		t.Errorf("document = %+v, want kind=no_source limit=1 total=2 truncated=true", page)
	}
	if len(page.Kinds) != 1 || page.Kinds[0].Kind != queue.KindNoSource || page.Kinds[0].Pending != 2 {
		t.Fatalf("kinds = %+v, want one no_source summary with 2 pending", page.Kinds)
	}
	if page.Kinds[0].OldestAt <= 0 || page.Kinds[0].NewestAt < page.Kinds[0].OldestAt {
		t.Errorf("kinds[0] time span = %+v, want oldest/newest epoch seconds", page.Kinds[0])
	}

	// The detail item keeps the  key set.
	for _, key := range []string{"id", "kind", "payload", "created_at"} {
		if _, ok := page.Items[0][key]; !ok {
			t.Errorf("JSON item missing %q: %s", key, stdout)
		}
	}
	var gotID int64
	if err := json.Unmarshal(page.Items[0]["id"], &gotID); err != nil || gotID != first {
		t.Errorf("id = %s (err=%v), want %d", page.Items[0]["id"], err, first)
	}
	if got := string(page.Items[0]["payload"]); !strings.Contains(got, "tmdb_id") {
		t.Errorf("payload = %s, want the stored JSON object", got)
	}
	var payload map[string]any
	if err := json.Unmarshal(page.Items[0]["payload"], &payload); err != nil {
		t.Fatalf("decode payload %s: %v", page.Items[0]["payload"], err)
	}
	if payload["tmdb_id"] != float64(11) {
		t.Errorf("payload tmdb_id = %v, want 11", payload["tmdb_id"])
	}

	// Unfiltered with --limit 0 = all pending rows, ascending.
	stdout, stderr, err = runRoot(t, "queue", "pending", "--limit", "0", "--json", "--config", dir)
	if err != nil {
		t.Fatalf("queue pending all: %v\nstderr=%s", err, stderr)
	}
	var all struct {
		Total     int64               `json:"total"`
		Limit     int                 `json:"limit"`
		Truncated bool                `json:"truncated"`
		Items     []queue.Item        `json:"items"`
		Kinds     []queue.KindSummary `json:"kinds"`
	}
	if err := json.Unmarshal([]byte(stdout), &all); err != nil {
		t.Fatalf("decode all %q: %v", stdout, err)
	}
	if len(all.Items) != 3 || all.Total != 3 || all.Truncated || all.Limit != 0 {
		t.Fatalf("limit 0 = %d items total=%d truncated=%v, want all 3 and no truncation",
			len(all.Items), all.Total, all.Truncated)
	}
	if len(all.Kinds) != 2 {
		t.Errorf("kinds = %+v, want no_source + scan_failed summaries", all.Kinds)
	}
	if all.Items[0].ID != first || all.Items[2].ID != second {
		t.Errorf("ids = %d..%d, want ascending with first=%d second=%d",
			all.Items[0].ID, all.Items[2].ID, first, second)
	}

	// An unknown --kind is a validation error, not an empty list.
	_, _, err = runRoot(t, "queue", "pending", "--kind", "mystery", "--json", "--config", dir)
	if !errors.Is(err, queue.ErrUnknownKind) {
		t.Fatalf("unknown kind error = %v, want ErrUnknownKind", err)
	}
}

// TestQueuePendingCLIHumanSummaryAndPageLimit:
// the default human output starts with a per-kind summary and a time span, and
// a 25-row backlog is paged at the default limit instead of dumped.
func TestQueuePendingCLIHumanSummaryAndPageLimit(t *testing.T) {
	dir := writeCLIConfigDir(t)
	st := openQueueCLIStore(t, dir)

	for i := 0; i < 25; i++ {
		seedQueueDecision(t, st, queue.KindNoMatch, map[string]any{
			"normalized": fmt.Sprintf("找不到的剧-%02d", i), "media_type": "tv",
		})
	}

	stdout, stderr, err := runRoot(t, "queue", "pending", "--config", dir)
	if err != nil {
		t.Fatalf("queue pending: %v\nstderr=%s", err, stderr)
	}
	t.Logf("rk queue pending:\n%s", stdout)

	for _, want := range []string{"By kind", "no_match", "Pending: 25", "oldest", "newest"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("pending output missing %q:\n%s", want, stdout)
		}
	}
	if !strings.Contains(stderr, "hint: 5 more items") {
		t.Errorf("missing pagination hint: %s", stderr)
	}
	if got := strings.Count(stdout, "\n    payload: "); got != 20 {
		t.Errorf("detail rows = %d, want the default page of 20 out of 25", got)
	}
	if strings.Contains(stdout, "找不到的剧-24") {
		t.Error("default output leaked the 25th row; the page limit did not apply")
	}

	_, oneLeft, err := runRoot(t, "queue", "pending", "--limit", "24", "--config", dir)
	if err != nil || !strings.Contains(oneLeft, "hint: 1 more item. Use --limit 0") {
		t.Fatalf("one remaining: %v %q", err, oneLeft)
	}

	// --limit 0 is the explicit "show everything" escape hatch.
	allRows, allStderr, err := runRoot(t, "queue", "pending", "--limit", "0", "--config", dir)
	if err != nil {
		t.Fatalf("queue pending --limit 0: %v\nstderr=%s", err, allStderr)
	}
	if strings.Contains(allStderr, "more item") {
		t.Errorf("unexpected pagination hint with --limit 0: %s", allStderr)
	}
	if got := strings.Count(allRows, "\n    payload: "); got != 25 {
		t.Errorf("detail rows with --limit 0 = %d, want 25", got)
	}
}

// TestQueueResolveCLIJSONRecordsAIProvenance: --json output carries the resolver provenance.
func TestQueueResolveCLIJSONRecordsAIProvenance(t *testing.T) {
	dir := writeCLIConfigDir(t)
	st := openQueueCLIStore(t, dir)
	seedQueueTitle(t, st, 100, registry.StateMatched)
	id := seedQueueDecision(t, st, queue.KindNoSource, map[string]any{"tmdb_id": 100, "name": "CLI 测试剧"})

	stdout, stderr, err := runRoot(t, "queue", "resolve", strconv.FormatInt(id, 10),
		"--action", "retry", "--note", "AI 批量重试", "--by", "ai", "--json", "--config", dir)
	if err != nil {
		t.Fatalf("queue resolve: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}

	t.Logf("rk queue resolve %d --action retry --by ai --json:\n%s", id, stdout)
	var result queue.ResolveResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("decode %q: %v", stdout, err)
	}
	if result.ID != id || result.Kind != queue.KindNoSource || result.Action != queue.ActionRetry {
		t.Errorf("result = %+v, want id/kind/action", result)
	}
	if result.By != rules.AddedByAI {
		t.Errorf("by = %q, want ai", result.By)
	}
	if result.FromState != "Matched" || result.ToState != "Matched" || result.TMDBID != 100 {
		t.Errorf("result = %+v, want Matched -> Matched for tmdb 100", result)
	}

	// The provenance lives in the database, not only in stdout.
	stored := queueDecision(t, st, id)
	if stored.ResolvedAt == nil || stored.Resolution == nil {
		t.Fatal("decision is not resolved")
	}
	for _, want := range []string{`"by":"ai"`, `"action":"retry"`, `"kind":"no_source"`, "AI 批量重试"} {
		if !strings.Contains(*stored.Resolution, want) {
			t.Errorf("resolution %q missing %q", *stored.Resolution, want)
		}
	}
	title, err := st.GetTitle(context.Background(), 100)
	if err != nil {
		t.Fatalf("get title: %v", err)
	}
	if title.State != registry.StateMatched {
		t.Errorf("title state = %s, want Matched", title.State)
	}

	// It disappears from pending and a second resolve is refused.
	stdout, _, err = runRoot(t, "queue", "pending", "--json", "--config", dir)
	if err != nil {
		t.Fatalf("pending after resolve: %v", err)
	}
	var report queue.PendingReport
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("decode pending %q: %v", stdout, err)
	}
	if len(report.Items) != 0 || report.Total != 0 {
		t.Errorf("pending = %d items (total %d), want empty", len(report.Items), report.Total)
	}
	_, _, err = runRoot(t, "queue", "resolve", strconv.FormatInt(id, 10),
		"--action", "ignore", "--by", "human", "--config", dir)
	if !errors.Is(err, queue.ErrAlreadyResolved) {
		t.Fatalf("second resolve error = %v, want ErrAlreadyResolved", err)
	}
}

// TestQueueResolveCLIMatchAmbiguousRejected covers through
// the real command tree.
func TestQueueResolveCLIMatchAmbiguousRejected(t *testing.T) {
	dir := writeCLIConfigDir(t)
	st := openQueueCLIStore(t, dir)
	id := seedQueueDecision(t, st, queue.KindMatchAmbiguous, map[string]any{
		"raw_title": "信号", "candidates": []any{map[string]any{"id": 1}},
	})

	_, _, err := runRoot(t, "queue", "resolve", strconv.FormatInt(id, 10),
		"--action", "retry", "--by", "ai", "--config", dir)
	if !errors.Is(err, queue.ErrMatchAmbiguous) {
		t.Fatalf("error = %v, want ErrMatchAmbiguous", err)
	}
	for _, want := range []string{"rk match confirm", strconv.FormatInt(id, 10)} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q must mention %q", err, want)
		}
	}
	if queueDecision(t, st, id).ResolvedAt != nil {
		t.Error("match_ambiguous must stay pending")
	}
}

// TestQueueResolveCLIScanFailedSeam verifies the injected scan trigger is the
// only network call and that a failure leaves the item pending.
func TestQueueResolveCLIScanFailedSeam(t *testing.T) {
	dir := writeCLIConfigDir(t)
	st := openQueueCLIStore(t, dir)

	original := queueScanTrigger
	t.Cleanup(func() { queueScanTrigger = original })

	var libraries []string
	queueScanTrigger = func(_ context.Context, _ *globalOptions, library string) (int, error) {
		libraries = append(libraries, library)
		return 1, nil
	}

	id := seedQueueDecision(t, st, queue.KindScanFailed, map[string]any{"library": "tv-lib"})
	stdout, stderr, err := runRoot(t, "queue", "resolve", strconv.FormatInt(id, 10),
		"--action", "retry", "--by", "ai", "--json", "--config", dir)
	if err != nil {
		t.Fatalf("scan_failed retry: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	if len(libraries) != 1 || libraries[0] != "tv-lib" {
		t.Errorf("scan trigger saw %v, want [tv-lib]", libraries)
	}
	t.Logf("rk queue resolve %d --action retry --by ai --json:\n%s", id, stdout)
	var result queue.ResolveResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("decode %q: %v", stdout, err)
	}
	if !result.ScanTriggered || result.Libraries != 1 {
		t.Errorf("result = %+v, want scan_triggered with 1 library", result)
	}

	// On scan failure the item must stay pending (whatever error the seam
	// reports). The default seam is wired now, so this test no longer asserts
	// the exact error text (that varies with whether FNTV_TOKEN is configured);
	// "is it wired" is TestQueueScanTriggerIsWired's job.
	queueScanTrigger = func(context.Context, *globalOptions, string) (int, error) {
		return 0, errors.New("scan failed for test")
	}
	failed := seedQueueDecision(t, st, queue.KindScanFailed, map[string]any{"library": "tv-lib"})
	_, _, err = runRoot(t, "queue", "resolve", strconv.FormatInt(failed, 10),
		"--action", "retry", "--by", "ai", "--config", dir)
	if err == nil || !strings.Contains(err.Error(), "scan failed for test") {
		t.Fatalf("failing scan trigger error = %v, want it surfaced", err)
	}
	if queueDecision(t, st, failed).ResolvedAt != nil {
		t.Error("failed scan trigger must leave the item pending")
	}
	_ = original
}

// TestQueueResolveCLIUnknownActionListsValues: an unknown action fails with the valid list.
func TestQueueResolveCLIUnknownActionListsValues(t *testing.T) {
	dir := writeCLIConfigDir(t)
	st := openQueueCLIStore(t, dir)
	seedQueueTitle(t, st, 200, registry.StateSourced)
	id := seedQueueDecision(t, st, queue.KindDownloadStuck, map[string]any{"tmdb_id": 200})

	_, _, err := runRoot(t, "queue", "resolve", strconv.FormatInt(id, 10),
		"--action", "ignore", "--by", "ai", "--config", dir)
	if !errors.Is(err, queue.ErrUnknownAction) {
		t.Fatalf("error = %v, want ErrUnknownAction", err)
	}
	for _, want := range []string{"retry", "abandon"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q must list %q", err, want)
		}
	}

	// A row with an unknown kind (hand-written or from an older release) is
	// rejected with the closed kind list.
	mystery := seedQueueDecision(t, st, "mystery", map[string]any{"tmdb_id": 200})
	_, _, err = runRoot(t, "queue", "resolve", strconv.FormatInt(mystery, 10),
		"--action", "retry", "--by", "ai", "--config", dir)
	if !errors.Is(err, queue.ErrUnknownKind) {
		t.Fatalf("unknown kind error = %v, want ErrUnknownKind", err)
	}
	for _, kind := range queue.Kinds() {
		if !strings.Contains(err.Error(), kind) {
			t.Errorf("error %q must list kind %q", err, kind)
		}
	}
}

// TestQueuePruneCLIDryRunThenApply goes through
// the real command tree: dry-run changes nothing, --apply closes the backlog,
// and other registry tables keep their contents.
func TestQueuePruneCLIDryRunThenApply(t *testing.T) {
	dir := writeCLIConfigDir(t)
	st := openQueueCLIStore(t, dir)
	ctx := context.Background()

	// 100 historical no_match rows (distinct titles, so dedup keeps all 100)
	// plus one live no_source row the filter must not touch.
	for i := 0; i < 100; i++ {
		seedQueueDecision(t, st, queue.KindNoMatch, map[string]any{
			"normalized": fmt.Sprintf("找不到的剧-%03d", i), "media_type": "tv",
		})
	}
	seedQueueDecision(t, st, queue.KindNoSource, map[string]any{"tmdb_id": 777})
	seedQueueTitle(t, st, 777, registry.StateMatched)

	pendingNoMatch := func() int {
		t.Helper()
		decisions, err := st.PullDecisions(ctx, queue.KindNoMatch, 0)
		if err != nil {
			t.Fatalf("PullDecisions: %v", err)
		}
		return len(decisions)
	}
	if got := pendingNoMatch(); got != 100 {
		t.Fatalf("seeded no_match rows = %d, want 100", got)
	}

	// Dry-run is the default: --json reports counts, writes nothing.
	stdout, stderr, err := runRoot(t, "queue", "prune", "--kind", "no_match", "--json", "--config", dir)
	if err != nil {
		t.Fatalf("queue prune dry-run: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	t.Logf("rk queue prune --kind no_match --json (dry-run):\n%s", stdout)
	var dry queue.PruneResult
	if err := json.Unmarshal([]byte(stdout), &dry); err != nil {
		t.Fatalf("decode %q: %v", stdout, err)
	}
	if dry.Apply || dry.Matched != 100 || dry.Closed != 0 || dry.Remaining != 100 || dry.PendingTotal != 101 {
		t.Fatalf("dry-run = %+v, want apply=false matched=100 closed=0 remaining=100 pending_total=101", dry)
	}
	if got := pendingNoMatch(); got != 100 {
		t.Fatalf("dry-run closed rows: %d no_match still pending, want 100", got)
	}

	// --apply closes exactly the filtered kind.
	stdout, stderr, err = runRoot(t, "queue", "prune", "--kind", "no_match",
		"--apply", "--by", "ai", "--note", "历史垃圾", "--json", "--config", dir)
	if err != nil {
		t.Fatalf("queue prune apply: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	t.Logf("rk queue prune --kind no_match --apply --json:\n%s", stdout)
	var applied queue.PruneResult
	if err := json.Unmarshal([]byte(stdout), &applied); err != nil {
		t.Fatalf("decode %q: %v", stdout, err)
	}
	if !applied.Apply || applied.Closed != 100 || applied.Remaining != 0 || applied.PendingTotal != 1 {
		t.Fatalf("apply = %+v, want closed=100 remaining=0 pending_total=1", applied)
	}
	for _, want := range []string{`"action":"prune"`, `"by":"ai"`, "历史垃圾", `"kind":"no_match"`} {
		if !strings.Contains(applied.Resolution, want) {
			t.Errorf("resolution %q missing %q", applied.Resolution, want)
		}
	}
	if got := pendingNoMatch(); got != 0 {
		t.Fatalf("no_match still pending after apply: %d", got)
	}
	noSourceLeft, err := st.PullDecisions(ctx, queue.KindNoSource, 0)
	if err != nil {
		t.Fatalf("PullDecisions no_source: %v", err)
	}
	if len(noSourceLeft) != 1 {
		t.Fatalf("no_source pending = %d, want the untouched row", len(noSourceLeft))
	}
	// Neighbouring tables are intact: the title row is untouched by prune.
	title, err := st.GetTitle(ctx, 777)
	if err != nil {
		t.Fatalf("GetTitle: %v", err)
	}
	if title.State != registry.StateMatched {
		t.Errorf("title state = %s, want Matched (prune must not touch title)", title.State)
	}

	// Human output explains the mode and the remaining backlog.
	stdout, stderr, err = runRoot(t, "queue", "prune", "--kind", "no_match", "--config", dir)
	if err != nil {
		t.Fatalf("queue prune human: %v", err)
	}
	if !strings.Contains(stderr, "hint: use --apply") {
		t.Errorf("missing apply hint: %s", stderr)
	}
	for _, want := range []string{"dry-run", "matched=0", "closed=0"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("prune output missing %q:\n%s", want, stdout)
		}
	}
}

// TestQueuePruneCLISafetyValves pins the two refusals that keep prune from
// becoming a queue-wide delete: a missing filter and contradictory flags.
// The refusal applies to a dry-run too, and --help has to say so.
func TestQueuePruneCLISafetyValves(t *testing.T) {
	dir := writeCLIConfigDir(t)
	st := openQueueCLIStore(t, dir)
	seedQueueDecision(t, st, queue.KindNoMatch, map[string]any{"normalized": "垃圾", "media_type": "tv"})

	_, _, err := runRoot(t, "queue", "prune", "--apply", "--config", dir)
	if !errors.Is(err, queue.ErrNoPruneFilter) {
		t.Fatalf("unfiltered --apply error = %v, want ErrNoPruneFilter", err)
	}

	// A dry-run without a filter is refused as well, which is what the help text
	// promises (it used to claim only --apply needed a filter).
	_, _, err = runRoot(t, "queue", "prune", "--config", dir)
	if !errors.Is(err, queue.ErrNoPruneFilter) {
		t.Fatalf("unfiltered dry-run error = %v, want ErrNoPruneFilter", err)
	}

	_, _, err = runRoot(t, "queue", "prune", "--kind", "no_match", "--apply", "--dry-run", "--config", dir)
	if !errors.Is(err, queue.ErrPruneFlagClash) {
		t.Fatalf("--apply --dry-run error = %v, want ErrPruneFlagClash", err)
	}

	_, _, err = runRoot(t, "queue", "prune", "--kind", "mystery", "--config", dir)
	if !errors.Is(err, queue.ErrUnknownKind) {
		t.Fatalf("unknown --kind error = %v, want ErrUnknownKind", err)
	}
	for _, kind := range queue.Kinds() {
		if !strings.Contains(err.Error(), kind) {
			t.Errorf("error %q must list kind %q", err, kind)
		}
	}

	// None of the refusals may have closed the row.
	decisions, err := st.PullDecisions(context.Background(), queue.KindNoMatch, 0)
	if err != nil {
		t.Fatalf("PullDecisions: %v", err)
	}
	if len(decisions) != 1 {
		t.Fatalf("pending after refused prunes = %d, want 1", len(decisions))
	}
}

// TestQueueResolveCLINoMatchIgnore covers the single-item closing path for
// no_match and the hint that `rk queue pending` prints.
func TestQueueResolveCLINoMatchIgnore(t *testing.T) {
	dir := writeCLIConfigDir(t)
	st := openQueueCLIStore(t, dir)
	id := seedQueueDecision(t, st, queue.KindNoMatch, map[string]any{
		"normalized": "找不到的剧", "media_type": "tv",
	})

	_, hints, err := runRoot(t, "queue", "pending", "--config", dir)
	if err != nil {
		t.Fatalf("queue pending: %v", err)
	}
	if !strings.Contains(hints, "rk queue resolve "+strconv.FormatInt(id, 10)+" --action ignore") {
		t.Errorf("pending output must show the no_match closing hint:\n%s", hints)
	}
	if !strings.Contains(hints, "rk match confirm "+strconv.FormatInt(id, 10)+" --tmdb <TMDB_ID>") {
		t.Errorf("pending output must point at match confirm for the real fix:\n%s", hints)
	}

	stdout, stderr, err := runRoot(t, "queue", "resolve", strconv.FormatInt(id, 10),
		"--action", "ignore", "--by", "ai", "--note", "噪声", "--json", "--config", dir)
	if err != nil {
		t.Fatalf("resolve no_match: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	var result queue.ResolveResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("decode %q: %v", stdout, err)
	}
	if result.Kind != queue.KindNoMatch || result.Action != queue.ActionIgnore {
		t.Errorf("result = %+v, want kind=no_match action=ignore", result)
	}
	stored := queueDecision(t, st, id)
	if stored.ResolvedAt == nil {
		t.Fatal("no_match row is still pending after resolve")
	}

	// retry is not a valid no_match action: it would reproduce the same row.
	_, _, err = runRoot(t, "queue", "resolve", strconv.FormatInt(id, 10),
		"--action", "retry", "--by", "ai", "--config", dir)
	if !errors.Is(err, queue.ErrAlreadyResolved) && !errors.Is(err, queue.ErrUnknownAction) {
		t.Fatalf("retry on no_match error = %v, want ErrAlreadyResolved or ErrUnknownAction", err)
	}
}

// TestQueuePruneHelpMatchesRefusal: the safety-valve sentence
// in `rk queue prune --help` must describe what the command actually does. Both
// the filtered/unfiltered refusal and the help text are checked in the same place
// so they cannot drift apart again.
func TestQueuePruneHelpMatchesRefusal(t *testing.T) {
	help, err := runCLI(t, "queue", "prune", "--help")
	if err != nil {
		t.Fatalf("rk queue prune --help: %v", err)
	}
	for _, want := range []string{"At least one filter is required", "even for a dry run", "--kind", "--older-than", "decision_queue"} {
		if !strings.Contains(help, want) {
			t.Errorf("rk queue prune --help 缺少 %q:\n%s", want, help)
		}
	}
	// The old wording claimed the filter was only needed with --apply, which is
	// exactly the mismatch this test guards against.
	if strings.Contains(help, "--apply At least one filter is required") {
		t.Errorf("rk queue prune --help still claims only --apply needs a filter:\n%s", help)
	}
}
