package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// openTestStore creates a migrated registry in a temporary directory.
func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "registry.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// pendingOf lists the still-pending rows of one kind.
func pendingOf(t *testing.T, st *store.Store, kind string) []registry.DecisionQueue {
	t.Helper()
	rows, err := st.PullDecisions(context.Background(), kind, 0)
	if err != nil {
		t.Fatalf("PullDecisions(%s): %v", kind, err)
	}
	return rows
}

// createTitle inserts one title in the given lifecycle state.
func createTitle(t *testing.T, st *store.Store, tmdbID int64, state registry.State) {
	t.Helper()
	name := "测试剧"
	title := &registry.Title{
		TMDBID:    tmdbID,
		MediaType: "tv",
		NameZH:    &name,
		State:     state,
	}
	if err := st.CreateTitle(context.Background(), title); err != nil {
		t.Fatalf("create title %d: %v", tmdbID, err)
	}
}

// pushDecision enqueues one decision and returns its id.
func pushDecision(t *testing.T, st *store.Store, kind string, payload any) int64 {
	t.Helper()
	id, err := st.PushDecision(context.Background(), kind, payload)
	if err != nil {
		t.Fatalf("push %s decision: %v", kind, err)
	}
	return id
}

// getDecision loads a decision regardless of resolution state.
func getDecision(t *testing.T, st *store.Store, id int64) *registry.DecisionQueue {
	t.Helper()
	decision, err := st.GetDecision(context.Background(), id)
	if err != nil {
		t.Fatalf("get decision %d: %v", id, err)
	}
	return decision
}

// decodeResolution parses the stored resolution JSON.
func decodeResolution(t *testing.T, decision *registry.DecisionQueue) map[string]any {
	t.Helper()
	if decision.Resolution == nil {
		t.Fatal("decision has no resolution")
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(*decision.Resolution), &decoded); err != nil {
		t.Fatalf("decode resolution %q: %v", *decision.Resolution, err)
	}
	return decoded
}

// TestPendingFiltersByKindAndLimit.
func TestPendingFiltersByKindAndLimit(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	noSource1 := pushDecision(t, st, KindNoSource, map[string]any{"tmdb_id": 1})
	scanFailed := pushDecision(t, st, KindScanFailed, map[string]any{"path": "/tv/a.strm"})
	noSource2 := pushDecision(t, st, KindNoSource, map[string]any{"tmdb_id": 2})
	downloadStuck := pushDecision(t, st, KindDownloadStuck, map[string]any{"tmdb_id": 3})
	_ = downloadStuck

	all, err := Pending(ctx, st, "", 0)
	if err != nil {
		t.Fatalf("pending all: %v", err)
	}
	if len(all) != 4 {
		t.Fatalf("pending all = %d items, want 4", len(all))
	}
	if all[0].ID != noSource1 || all[1].ID != scanFailed || all[2].ID != noSource2 {
		t.Errorf("pending order = [%d %d %d], want ascending ids", all[0].ID, all[1].ID, all[2].ID)
	}
	if all[0].CreatedAt <= 0 {
		t.Errorf("created_at = %d, want a positive epoch", all[0].CreatedAt)
	}
	if got := string(all[0].Payload); !strings.Contains(got, `"tmdb_id":1`) {
		t.Errorf("payload = %s, want the stored JSON object", got)
	}

	filtered, err := Pending(ctx, st, KindNoSource, 0)
	if err != nil {
		t.Fatalf("pending no_source: %v", err)
	}
	if len(filtered) != 2 || filtered[0].ID != noSource1 || filtered[1].ID != noSource2 {
		t.Fatalf("pending no_source = %+v, want ids %d,%d", filtered, noSource1, noSource2)
	}

	limited, err := Pending(ctx, st, KindNoSource, 1)
	if err != nil {
		t.Fatalf("pending no_source limit 1: %v", err)
	}
	if len(limited) != 1 || limited[0].ID != noSource1 {
		t.Fatalf("pending limit 1 = %+v, want id %d", limited, noSource1)
	}

	// Resolved rows never appear in pending.
	createTitle(t, st, 1, registry.StateMatched)
	if _, err := Resolve(ctx, st, ResolveOptions{ID: noSource1, Action: ActionIgnore, By: rules.AddedByAI}); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	after, err := Pending(ctx, st, KindNoSource, 0)
	if err != nil {
		t.Fatalf("pending after resolve: %v", err)
	}
	if len(after) != 1 || after[0].ID != noSource2 {
		t.Fatalf("pending after resolve = %+v, want only id %d", after, noSource2)
	}
}

// TestNoSourceRetryMovesTitleToMatched covers no_source + retry for both the
// normal (already Matched) and the Failed-to-Matched path.
func TestNoSourceRetryMovesTitleToMatched(t *testing.T) {
	for _, tc := range []struct {
		name     string
		from     registry.State
		wantMove string
	}{
		{name: "already matched", from: registry.StateMatched, wantMove: "Matched -> Matched"},
		{name: "failed retries", from: registry.StateFailed, wantMove: "Failed -> Matched"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openTestStore(t)
			ctx := context.Background()
			createTitle(t, st, 100, tc.from)
			id := pushDecision(t, st, KindNoSource, map[string]any{"tmdb_id": 100, "name": "测试剧"})

			result, err := Resolve(ctx, st, ResolveOptions{
				ID: id, Action: ActionRetry, Note: "重新找源", By: rules.AddedByAI,
			})
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			if result.TMDBID != 100 || result.FromState != tc.from.String() || result.ToState != "Matched" {
				t.Errorf("result = %+v, want tmdb 100 and %s", result, tc.wantMove)
			}

			title, err := st.GetTitle(ctx, 100)
			if err != nil {
				t.Fatalf("get title: %v", err)
			}
			if title.State != registry.StateMatched {
				t.Errorf("title state = %s, want Matched", title.State)
			}

			decision := getDecision(t, st, id)
			if decision.ResolvedAt == nil {
				t.Fatal("decision still pending")
			}
			resolution := decodeResolution(t, decision)
			if resolution["action"] != ActionRetry || resolution["by"] != rules.AddedByAI {
				t.Errorf("resolution = %v, want action=retry by=ai", resolution)
			}
			if resolution["note"] != "重新找源" || resolution["kind"] != KindNoSource {
				t.Errorf("resolution = %v, want note and kind recorded", resolution)
			}
			if resolution["tmdb_id"] != float64(100) {
				t.Errorf("resolution tmdb_id = %v, want 100", resolution["tmdb_id"])
			}
			if resolution["from_state"] != tc.from.String() || resolution["to_state"] != "Matched" {
				t.Errorf("persisted transition = %v, want %s", resolution, tc.wantMove)
			}
			wantEvents := 0
			if tc.from != registry.StateMatched {
				wantEvents = 1
			}
			if count, err := st.CountEventsByTopic(ctx, "title.matched"); err != nil || count != wantEvents {
				t.Errorf("title.matched events = %d, error = %v, want %d", count, err, wantEvents)
			}
		})
	}
}

// TestNoSourceIgnoreLeavesStateAlone covers no_source + ignore.
func TestNoSourceIgnoreLeavesStateAlone(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	createTitle(t, st, 101, registry.StateMatched)
	id := pushDecision(t, st, KindNoSource, map[string]any{"tmdb_id": 101})

	result, err := Resolve(ctx, st, ResolveOptions{
		ID: id, Action: ActionIgnore, Note: "三部都没有，放弃", By: rules.AddedByHuman,
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if result.TMDBID != 0 || result.FromState != "" || result.ToState != "" {
		t.Errorf("ignore result = %+v, want no title movement", result)
	}

	title, err := st.GetTitle(ctx, 101)
	if err != nil {
		t.Fatalf("get title: %v", err)
	}
	if title.State != registry.StateMatched {
		t.Errorf("state = %s, ignore must not move it", title.State)
	}

	decision := getDecision(t, st, id)
	resolution := decodeResolution(t, decision)
	if resolution["action"] != ActionIgnore || resolution["by"] != rules.AddedByHuman {
		t.Errorf("resolution = %v, want action=ignore by=human", resolution)
	}
	if note, _ := resolution["note"].(string); !strings.Contains(note, "放弃") {
		t.Errorf("resolution note = %q, want the supplied reason", note)
	}
	if decision.ResolvedAt == nil {
		t.Error("decision still pending")
	}
}

// TestMatchAmbiguousRejected.
func TestMatchAmbiguousRejected(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	id := pushDecision(t, st, KindMatchAmbiguous, map[string]any{
		"raw_title": "信号", "candidates": []any{},
	})

	_, err := Resolve(ctx, st, ResolveOptions{ID: id, Action: ActionRetry, By: rules.AddedByAI})
	if !errors.Is(err, ErrMatchAmbiguous) {
		t.Fatalf("error = %v, want ErrMatchAmbiguous", err)
	}
	if !strings.Contains(err.Error(), "rk match confirm") {
		t.Errorf("error %q must point at rk match confirm", err)
	}

	decision := getDecision(t, st, id)
	if decision.ResolvedAt != nil || decision.Resolution != nil {
		t.Error("match_ambiguous must stay unresolved")
	}
}

func TestResolveKeepsFirstCommittedAction(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	id := pushDecision(t, st, KindScanFailed, nil)
	scan := func(context.Context, string) (int, error) {
		_, err := Resolve(ctx, st, ResolveOptions{ID: id, Action: ActionIgnore})
		return 1, err
	}
	_, err := Resolve(ctx, st, ResolveOptions{ID: id, Action: ActionRetry, Scan: scan})
	if !errors.Is(err, ErrAlreadyResolved) {
		t.Fatalf("late retry = %v, want ErrAlreadyResolved", err)
	}
	if got := decodeResolution(t, getDecision(t, st, id))["action"]; got != ActionIgnore {
		t.Fatalf("persisted action = %v, want ignore", got)
	}
}

func TestResolveTwiceFails(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	createTitle(t, st, 102, registry.StateMatched)
	id := pushDecision(t, st, KindNoSource, map[string]any{"tmdb_id": 102})

	if _, err := Resolve(ctx, st, ResolveOptions{ID: id, Action: ActionRetry, By: rules.AddedByAI}); err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	first := getDecision(t, st, id)
	firstResolution := ""
	if first.Resolution != nil {
		firstResolution = *first.Resolution
	}

	_, err := Resolve(ctx, st, ResolveOptions{ID: id, Action: ActionIgnore, By: rules.AddedByHuman})
	if !errors.Is(err, ErrAlreadyResolved) {
		t.Fatalf("second resolve error = %v, want ErrAlreadyResolved", err)
	}
	if !strings.Contains(err.Error(), "already resolved") {
		t.Errorf("error %q must say it is already resolved", err)
	}

	second := getDecision(t, st, id)
	if second.Resolution == nil || *second.Resolution != firstResolution {
		t.Error("second resolve must not overwrite the first resolution")
	}
}

// TestUnknownKindAndActionErrors.
func TestUnknownKindAndActionErrors(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	if _, err := Pending(ctx, st, "mystery", 0); !errors.Is(err, ErrUnknownKind) {
		t.Fatalf("pending unknown kind error = %v, want ErrUnknownKind", err)
	} else {
		for _, kind := range Kinds() {
			if !strings.Contains(err.Error(), kind) {
				t.Errorf("pending error %q must list kind %q", err, kind)
			}
		}
	}

	unknownKindID := pushDecision(t, st, "mystery", map[string]any{"tmdb_id": 1})
	if _, err := Resolve(ctx, st, ResolveOptions{ID: unknownKindID, Action: ActionRetry, By: rules.AddedByAI}); !errors.Is(err, ErrUnknownKind) {
		t.Fatalf("resolve unknown kind error = %v, want ErrUnknownKind", err)
	} else {
		for _, kind := range Kinds() {
			if !strings.Contains(err.Error(), kind) {
				t.Errorf("resolve error %q must list kind %q", err, kind)
			}
		}
	}

	createTitle(t, st, 103, registry.StateMatched)
	noSourceID := pushDecision(t, st, KindNoSource, map[string]any{"tmdb_id": 103})
	_, err := Resolve(ctx, st, ResolveOptions{ID: noSourceID, Action: "explode", By: rules.AddedByAI})
	if !errors.Is(err, ErrUnknownAction) {
		t.Fatalf("unknown action error = %v, want ErrUnknownAction", err)
	}
	for _, want := range []string{ActionRetry, ActionIgnore} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q must list action %q", err, want)
		}
	}
	if strings.Contains(err.Error(), ActionAbandon) {
		t.Errorf("error %q must not list abandon for no_source", err)
	}

	_, err = Resolve(ctx, st, ResolveOptions{ID: noSourceID, By: rules.AddedByAI})
	if err == nil || !strings.Contains(err.Error(), ActionRetry) {
		t.Fatalf("missing action error = %v, want the valid actions", err)
	}

	_, err = Resolve(ctx, st, ResolveOptions{ID: noSourceID, Action: ActionRetry, By: "robot"})
	if err == nil || !strings.Contains(err.Error(), rules.AddedByAI) || !strings.Contains(err.Error(), rules.AddedByHuman) {
		t.Fatalf("invalid --by error = %v, want ai and human listed", err)
	}

	if decision := getDecision(t, st, noSourceID); decision.ResolvedAt != nil {
		t.Error("failed validations must not resolve the item")
	}
}

// TestScanFailedRetryAndIgnore covers scan_failed, including the injected
// scan trigger and a failing trigger that must leave the item pending.
func TestScanFailedRetryAndIgnore(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	var calledWith []string
	trigger := func(_ context.Context, library string) (int, error) {
		calledWith = append(calledWith, library)
		return 2, nil
	}

	retryID := pushDecision(t, st, KindScanFailed, map[string]any{
		"path": "/media/tv/a.strm", "library": "tv-lib",
	})
	result, err := Resolve(ctx, st, ResolveOptions{
		ID: retryID, Action: ActionRetry, By: rules.AddedByAI, Scan: trigger,
	})
	if err != nil {
		t.Fatalf("scan_failed retry: %v", err)
	}
	if len(calledWith) != 1 || calledWith[0] != "tv-lib" {
		t.Errorf("trigger calls = %v, want one call with tv-lib", calledWith)
	}
	if !result.ScanTriggered || result.Libraries != 2 {
		t.Errorf("result = %+v, want scan_triggered with 2 libraries", result)
	}
	resolution := decodeResolution(t, getDecision(t, st, retryID))
	if resolution["scan_triggered"] != true {
		t.Errorf("resolution = %v, want scan_triggered=true", resolution)
	}

	// An empty payload must still trigger an all-library scan: the payload is
	// optional for this kind, and a producer may legitimately push no body.
	emptyID := pushDecision(t, st, KindScanFailed, nil)
	if _, err := Resolve(ctx, st, ResolveOptions{
		ID: emptyID, Action: ActionRetry, By: rules.AddedByAI, Scan: trigger,
	}); err != nil {
		t.Fatalf("scan_failed retry with empty payload: %v", err)
	}
	if len(calledWith) != 2 || calledWith[1] != "" {
		t.Errorf("empty payload trigger calls = %v, want an empty library", calledWith)
	}

	ignoreID := pushDecision(t, st, KindScanFailed, map[string]any{"path": "/media/tv/b.strm"})
	before := len(calledWith)
	if _, err := Resolve(ctx, st, ResolveOptions{
		ID: ignoreID, Action: ActionIgnore, By: rules.AddedByHuman, Scan: trigger,
	}); err != nil {
		t.Fatalf("scan_failed ignore: %v", err)
	}
	if len(calledWith) != before {
		t.Errorf("ignore triggered a scan: %v", calledWith)
	}
	if getDecision(t, st, ignoreID).ResolvedAt == nil {
		t.Error("scan_failed ignore did not resolve the item")
	}

	failID := pushDecision(t, st, KindScanFailed, map[string]any{"library": "tv-lib"})
	failing := func(context.Context, string) (int, error) { return 0, errors.New("no FNTV_TOKEN") }
	if _, err := Resolve(ctx, st, ResolveOptions{
		ID: failID, Action: ActionRetry, By: rules.AddedByAI, Scan: failing,
	}); err == nil || !strings.Contains(err.Error(), "no FNTV_TOKEN") {
		t.Fatalf("failing trigger error = %v, want the trigger error", err)
	}
	if getDecision(t, st, failID).ResolvedAt != nil {
		t.Error("a failed scan trigger must leave the item pending")
	}

	if _, err := Resolve(ctx, st, ResolveOptions{
		ID: failID, Action: ActionRetry, By: rules.AddedByAI,
	}); !errors.Is(err, ErrNoScanTrigger) {
		t.Fatalf("nil trigger error = %v, want ErrNoScanTrigger", err)
	}
}

// TestDownloadStuckRetryAndAbandon covers both download_stuck actions.
func TestDownloadStuckRetryAndAbandon(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	createTitle(t, st, 200, registry.StateFailed)
	retryID := pushDecision(t, st, KindDownloadStuck, map[string]any{"tmdb_id": 200})
	result, err := Resolve(ctx, st, ResolveOptions{
		ID: retryID, Action: ActionRetry, By: rules.AddedByAI,
	})
	if err != nil {
		t.Fatalf("download_stuck retry: %v", err)
	}
	if result.FromState != "Failed" || result.ToState != "Sourced" {
		t.Errorf("result = %+v, want Failed -> Sourced", result)
	}
	title, err := st.GetTitle(ctx, 200)
	if err != nil {
		t.Fatalf("get title: %v", err)
	}
	if title.State != registry.StateSourced {
		t.Errorf("state = %s, want Sourced", title.State)
	}

	// Already Sourced is a successful no-op (retryable without a self-edge).
	secondID := pushDecision(t, st, KindDownloadStuck, map[string]any{"tmdb_id": 200})
	if _, err := Resolve(ctx, st, ResolveOptions{
		ID: secondID, Action: ActionRetry, By: rules.AddedByAI,
	}); err != nil {
		t.Fatalf("download_stuck retry from Sourced: %v", err)
	}
	if count, err := st.CountEventsByTopic(ctx, "title.sourced"); err != nil || count != 1 {
		t.Fatalf("title.sourced events = %d, error = %v, want one actual transition", count, err)
	}

	createTitle(t, st, 201, registry.StateMaterialized)
	abandonID := pushDecision(t, st, KindDownloadStuck, map[string]any{"tmdb_id": 201})
	abandon, err := Resolve(ctx, st, ResolveOptions{
		ID: abandonID, Action: ActionAbandon, Note: "版权问题，放弃", By: rules.AddedByHuman,
	})
	if err != nil {
		t.Fatalf("download_stuck abandon: %v", err)
	}
	if abandon.TMDBID != 0 || abandon.ToState != "" {
		t.Errorf("abandon result = %+v, want no title movement", abandon)
	}
	title, err = st.GetTitle(ctx, 201)
	if err != nil {
		t.Fatalf("get title: %v", err)
	}
	if title.State != registry.StateMaterialized {
		t.Errorf("state = %s, abandon must not move it", title.State)
	}
	if resolution := decodeResolution(t, getDecision(t, st, abandonID)); resolution["action"] != ActionAbandon {
		t.Errorf("resolution = %v, want action=abandon", resolution)
	}
}

// TestIllegalTransitionLeavesItemPending proves Resolve never bypasses the
// lifecycle state machine.
func TestIllegalTransitionLeavesItemPending(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	createTitle(t, st, 300, registry.StateSourced)
	id := pushDecision(t, st, KindNoSource, map[string]any{"tmdb_id": 300})

	_, err := Resolve(ctx, st, ResolveOptions{ID: id, Action: ActionRetry, By: rules.AddedByAI})
	if err == nil || !strings.Contains(err.Error(), "cannot move") {
		t.Fatalf("error = %v, want an illegal transition error", err)
	}
	if !errors.Is(err, store.ErrInvalidTransition) {
		t.Errorf("error = %v, want store.ErrInvalidTransition", err)
	}
	if getDecision(t, st, id).ResolvedAt != nil {
		t.Error("illegal transition must leave the item pending")
	}
}

// TestMissingTargetsErrors covers a missing tmdb_id and a missing title.
func TestMissingTargetsErrors(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	noID := pushDecision(t, st, KindNoSource, map[string]any{"name": "没有 ID"})
	if _, err := Resolve(ctx, st, ResolveOptions{ID: noID, Action: ActionRetry, By: rules.AddedByAI}); !errors.Is(err, ErrMissingTMDBID) {
		t.Fatalf("missing tmdb_id error = %v, want ErrMissingTMDBID", err)
	}

	missing := pushDecision(t, st, KindDownloadStuck, map[string]any{"tmdb_id": 999})
	if _, err := Resolve(ctx, st, ResolveOptions{ID: missing, Action: ActionRetry, By: rules.AddedByAI}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing title error = %v, want store.ErrNotFound", err)
	}
}

// TestResolveDefaultsByToHuman documents the provenance default.
func TestResolveDefaultsByToHuman(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	id := pushDecision(t, st, KindDownloadStuck, map[string]any{"tmdb_id": 400})

	result, err := Resolve(ctx, st, ResolveOptions{ID: id, Action: ActionAbandon})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if result.By != rules.AddedByHuman {
		t.Errorf("by = %q, want human default", result.By)
	}
	if resolution := decodeResolution(t, getDecision(t, st, id)); resolution["by"] != rules.AddedByHuman {
		t.Errorf("resolution = %v, want by=human", resolution)
	}
	if result.Note == "" {
		t.Error("abandon without --note should record a default reason")
	}
}

// TestResolveUnknownID covers GetDecision's not-found mapping.
func TestResolveUnknownID(t *testing.T) {
	st := openTestStore(t)
	if _, err := Resolve(context.Background(), st, ResolveOptions{
		ID: 12345, Action: ActionRetry, By: rules.AddedByAI,
	}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("error = %v, want store.ErrNotFound", err)
	}
}

// TestActionTableCoverage keeps every kind/action pair exercised in one place
// so a new kind without an action table fails loudly.
func TestActionTableCoverage(t *testing.T) {
	for _, kind := range []string{KindNoSource, KindScanFailed, KindDownloadStuck} {
		actions, ok := Actions(kind)
		if !ok || len(actions) == 0 {
			t.Fatalf("kind %q has no actions", kind)
		}
	}
	if actions, ok := Actions(KindMatchAmbiguous); !ok || len(actions) != 0 {
		t.Errorf("match_ambiguous actions = %v ok=%v, want none", actions, ok)
	}
}

// TestKindsCoverNoMatchAndStaySingleSourced at the package level:
// no_match is a first-class kind, and the kind
// vocabulary comes from exactly one place (internal/registry).
func TestKindsCoverNoMatchAndStaySingleSourced(t *testing.T) {
	kinds := Kinds()
	if !contains(kinds, KindNoMatch) {
		t.Fatalf("Kinds() = %v, want no_match included", kinds)
	}
	if len(kinds) != len(registry.DecisionKinds) {
		t.Fatalf("Kinds() = %v, registry.DecisionKinds = %v", kinds, registry.DecisionKinds)
	}
	for i, kind := range registry.DecisionKinds {
		if kinds[i] != kind {
			t.Fatalf("Kinds()[%d] = %q, registry.DecisionKinds[%d] = %q (single source drifted)",
				i, kinds[i], i, kind)
		}
	}
}

// TestNoMatchIsClosable: 100 no_match rows can all be
// closed through a CLI path (resolve for one, prune for the rest) and the
// backlog reaches zero.
func TestNoMatchIsClosable(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	ids := make([]int64, 0, 100)
	for i := 0; i < 100; i++ {
		ids = append(ids, pushDecision(t, st, KindNoMatch, map[string]any{
			"normalized": fmt.Sprintf("找不到的剧-%03d", i),
			"media_type": "tv",
		}))
	}
	if got, err := Pending(ctx, st, KindNoMatch, 0); err != nil || len(got) != 100 {
		t.Fatalf("pending no_match = %d (err=%v), want 100", len(got), err)
	}

	// One row through `rk queue resolve --action ignore`.
	actions, ok := Actions(KindNoMatch)
	if !ok || len(actions) != 1 || actions[0] != ActionIgnore {
		t.Fatalf("Actions(no_match) = %v ok=%v, want exactly [ignore]", actions, ok)
	}
	resolved, err := Resolve(ctx, st, ResolveOptions{
		ID: ids[0], Action: ActionIgnore, By: rules.AddedByHuman, Note: "历史噪声",
	})
	if err != nil {
		t.Fatalf("resolve no_match ignore: %v", err)
	}
	if resolved.Kind != KindNoMatch || resolved.Action != ActionIgnore {
		t.Fatalf("result = %+v, want kind=no_match action=ignore", resolved)
	}

	// retry must be refused: no_match is produced only after the deterministic
	// search+scoring pass, so retrying reproduces the same row.
	if _, err := Resolve(ctx, st, ResolveOptions{
		ID: ids[1], Action: ActionRetry, By: rules.AddedByAI,
	}); !errors.Is(err, ErrUnknownAction) {
		t.Fatalf("no_match retry error = %v, want ErrUnknownAction", err)
	} else if !strings.Contains(err.Error(), ActionIgnore) {
		t.Errorf("error %q must offer ignore", err)
	}

	// The rest through the bulk prune path.
	pruned, err := Prune(ctx, st, PruneOptions{Kind: KindNoMatch, Apply: true, By: rules.AddedByHuman})
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if pruned.Matched != 99 || pruned.Closed != 99 || pruned.Remaining != 0 || pruned.PendingTotal != 0 {
		t.Fatalf("prune = %+v, want 99 closed and an empty queue", pruned)
	}
	left, err := Pending(ctx, st, KindNoMatch, 0)
	if err != nil {
		t.Fatalf("pending after prune: %v", err)
	}
	if len(left) != 0 {
		t.Fatalf("no_match still pending: %d", len(left))
	}

	// The prune stamped a parseable audit trail on the closed rows.
	var prunedRow *registry.DecisionQueue
	for _, id := range ids[1:] {
		decision := getDecision(t, st, id)
		if decision.ResolvedAt == nil {
			t.Fatalf("queue item %d was not closed by prune", id)
		}
		prunedRow = decision
	}
	resolution := decodeResolution(t, prunedRow)
	if resolution["action"] != ActionPrune || resolution["by"] != rules.AddedByHuman || resolution["kind"] != KindNoMatch {
		t.Fatalf("prune resolution = %v, want action=prune by=human kind=no_match", resolution)
	}
}

// TestMatchAmbiguousActionsStayNil: the deliberate
// "no actions here, rk match confirm owns this kind" design is unchanged by
// the no_match work.
func TestMatchAmbiguousActionsStayNil(t *testing.T) {
	actions, ok := Actions(KindMatchAmbiguous)
	if !ok {
		t.Fatal("Actions(match_ambiguous) ok = false, want the kind to stay known")
	}
	if len(actions) != 0 {
		t.Fatalf("Actions(match_ambiguous) = %v, want nil (rk match confirm owns it)", actions)
	}
	if _, exists := actionsByKind[KindMatchAmbiguous]; !exists {
		t.Fatal("match_ambiguous disappeared from actionsByKind")
	}
}

// TestPendingReportSummarizesBacklog at the package level:
// summary and detail are separate, and the detail list is a page.
func TestPendingReportSummarizesBacklog(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		pushDecision(t, st, KindNoMatch, map[string]any{
			"normalized": fmt.Sprintf("找不到的剧-%d", i), "media_type": "tv",
		})
	}
	for i := 0; i < 2; i++ {
		pushDecision(t, st, KindMatchAmbiguous, map[string]any{
			"normalized": fmt.Sprintf("模糊的剧-%d", i), "media_type": "tv",
		})
	}

	report, err := Report(ctx, st, "", 2)
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if report.Total != 5 {
		t.Fatalf("total = %d, want 5", report.Total)
	}
	if len(report.Items) != 2 || !report.Truncated {
		t.Fatalf("items = %d truncated = %v, want a page of 2 marked truncated", len(report.Items), report.Truncated)
	}
	if len(report.Kinds) != 2 {
		t.Fatalf("kinds = %+v, want one summary line per kind", report.Kinds)
	}
	byKind := map[string]KindSummary{}
	for _, summary := range report.Kinds {
		byKind[summary.Kind] = summary
		if summary.OldestAt <= 0 || summary.NewestAt < summary.OldestAt {
			t.Errorf("summary %+v has a broken time span", summary)
		}
	}
	if byKind[KindNoMatch].Pending != 3 || byKind[KindMatchAmbiguous].Pending != 2 {
		t.Fatalf("by kind = %+v, want no_match=3 match_ambiguous=2", byKind)
	}
	// Biggest backlog first, so the worst kind is readable without scrolling.
	if report.Kinds[0].Kind != KindNoMatch {
		t.Errorf("kinds[0] = %q, want no_match first", report.Kinds[0].Kind)
	}

	// --limit 0 is an explicit "everything".
	all, err := Report(ctx, st, "", 0)
	if err != nil {
		t.Fatalf("report all: %v", err)
	}
	if len(all.Items) != 5 || all.Truncated {
		t.Fatalf("limit 0 = %d items truncated=%v, want all 5 and no truncation",
			len(all.Items), all.Truncated)
	}

	// --kind scopes both halves of the document.
	scoped, err := Report(ctx, st, KindMatchAmbiguous, 0)
	if err != nil {
		t.Fatalf("report scoped: %v", err)
	}
	if scoped.Total != 2 || scoped.Kind != KindMatchAmbiguous || len(scoped.Kinds) != 1 {
		t.Fatalf("scoped report = %+v, want only match_ambiguous", scoped)
	}
}

// TestPruneValidationAndDryRunDefault covers the safety valves of §2.4.
func TestPruneValidationAndDryRunDefault(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	pushDecision(t, st, KindNoMatch, map[string]any{"normalized": "垃圾", "media_type": "tv"})

	// No filter at all: refuse, even though the queue is small.
	if _, err := Prune(ctx, st, PruneOptions{Apply: true}); !errors.Is(err, ErrNoPruneFilter) {
		t.Fatalf("unfiltered prune error = %v, want ErrNoPruneFilter", err)
	}
	// Unknown kind / negative duration / bad provenance.
	if _, err := Prune(ctx, st, PruneOptions{Kind: "mystery"}); !errors.Is(err, ErrUnknownKind) {
		t.Fatalf("unknown kind error = %v, want ErrUnknownKind", err)
	}
	if _, err := Prune(ctx, st, PruneOptions{Kind: KindNoMatch, OlderThan: -time.Hour}); !errors.Is(err, ErrInvalidDuration) {
		t.Fatalf("negative duration error = %v, want ErrInvalidDuration", err)
	}
	if _, err := Prune(ctx, st, PruneOptions{Kind: KindNoMatch, By: "robot"}); !errors.Is(err, errInvalidBy) {
		t.Fatalf("bad --by error = %v, want errInvalidBy", err)
	}
	if _, err := Prune(ctx, st, PruneOptions{Kind: KindNoMatch, OlderThan: time.Hour}); err != nil {
		t.Fatalf("valid filter error = %v, want nil", err)
	}

	// Default (Apply false) reports what would close and writes nothing.
	dry, err := Prune(ctx, st, PruneOptions{Kind: KindNoMatch})
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if dry.Matched != 1 || dry.Closed != 0 || dry.Remaining != 1 || dry.Apply {
		t.Fatalf("dry-run = %+v, want matched=1 closed=0 remaining=1 apply=false", dry)
	}
	if dry.Resolution != "" {
		t.Errorf("dry-run reported a resolution: %q", dry.Resolution)
	}
	if pending, err := Pending(ctx, st, KindNoMatch, 0); err != nil || len(pending) != 1 {
		t.Fatalf("dry-run changed the queue: %d pending (err=%v)", len(pending), err)
	}

	// Age filter that matches nothing still reports the full remaining count.
	recentOnly, err := Prune(ctx, st, PruneOptions{Kind: KindNoMatch, OlderThan: 24 * time.Hour})
	if err != nil {
		t.Fatalf("age-filtered dry-run: %v", err)
	}
	if recentOnly.Matched != 0 || recentOnly.CutoffAt == nil || *recentOnly.CutoffAt <= 0 || recentOnly.PendingTotal != 1 {
		t.Fatalf("age-filtered dry-run = %+v, want matched=0 with a cutoff", recentOnly)
	}
}

// TestPlaybackUnhealthyResolve covers the kind's action table: retry runs the
// injected re-check for a title/site scope and closes the item **only** when the
// re-check produced verified media evidence; a shared outage is refused (no local
// target); ignore records the decision without re-checking.
func TestPlaybackUnhealthyResolve(t *testing.T) {
	scopes := map[string]PlaybackScope{
		"title":  {Scope: "title", ScopeKey: "title=4321|type=tv|s=1|e=3", Class: "date_unmapped", TMDBID: 4321, MediaType: "tv", Season: 1, Episode: 3},
		"site":   {Scope: "site", ScopeKey: "site=slowcms|endpoint=e1|vod=7788|line=主线|class=not_media", Class: "not_media", Site: "slowcms", VodID: 7788, Episode: 2},
		"public": {Scope: "public", ScopeKey: "class=timeout", Class: "timeout"},
	}
	for name, scope := range scopes {
		t.Run(name, func(t *testing.T) {
			st := openTestStore(t)
			id, err := st.PushDecision(context.Background(), KindPlaybackUnhealthy, scope)
			if err != nil {
				t.Fatalf("PushDecision: %v", err)
			}
			calls := 0
			check := func(_ context.Context, got PlaybackScope) (PlaybackOutcome, error) {
				calls++
				if got.Scope != scope.Scope || got.Class != scope.Class {
					t.Errorf("re-check got %+v, want %+v", got, scope)
				}
				return PlaybackOutcome{Verified: true, Detail: "首片已验证"}, nil
			}
			result, err := Resolve(context.Background(), st, ResolveOptions{
				ID: id, Action: ActionRetry, By: "human", Playback: check,
			})
			if scope.Scope == "public" {
				// No local target: the retry is refused and the item stays pending.
				if !errors.Is(err, ErrPlaybackNoLocalTarget) {
					t.Fatalf("Resolve(public retry) = %v, want ErrPlaybackNoLocalTarget", err)
				}
				if calls != 0 {
					t.Errorf("public retry ran a re-check %d time(s)", calls)
				}
				if pending := pendingOf(t, st, KindPlaybackUnhealthy); len(pending) != 1 {
					t.Fatalf("public item was closed by a refused retry: %d pending", len(pending))
				}
				// ignore is the operator's way out.
				if _, err := Resolve(context.Background(), st, ResolveOptions{
					ID: id, Action: ActionIgnore, By: "human",
				}); err != nil {
					t.Fatalf("Resolve(public ignore): %v", err)
				}
				if pending := pendingOf(t, st, KindPlaybackUnhealthy); len(pending) != 0 {
					t.Fatalf("ignore left the item pending")
				}
				return
			}
			if err != nil {
				t.Fatalf("Resolve(retry): %v", err)
			}
			if result.PlaybackScope != scope.Scope || result.PlaybackClass != scope.Class {
				t.Errorf("result = %+v, want scope/class echoed", result)
			}
			if calls != 1 {
				t.Errorf("re-check calls = %d, want 1", calls)
			}
			if !result.PlaybackRetried || !result.PlaybackVerified {
				t.Errorf("PlaybackRetried/Verified = %v/%v, want true/true", result.PlaybackRetried, result.PlaybackVerified)
			}
			if pending := pendingOf(t, st, KindPlaybackUnhealthy); len(pending) != 0 {
				t.Errorf("item is still pending after a verified retry: %v", pending)
			}
		})
	}
}

// TestPlaybackUnhealthyRetryNeedsVerifiedEvidence is the evidence boundary on retry:
// a re-check that only proves "the playlist parses" (L1) leaves the item pending,
// and so does a re-check that keeps failing.
func TestPlaybackUnhealthyRetryNeedsVerifiedEvidence(t *testing.T) {
	st := openTestStore(t)
	scope := PlaybackScope{Scope: "title", ScopeKey: "title=1|type=tv|s=1|e=1", Class: "date_unmapped", TMDBID: 1, Episode: 1}
	id, err := st.PushDecision(context.Background(), KindPlaybackUnhealthy, scope)
	if err != nil {
		t.Fatalf("PushDecision: %v", err)
	}

	l1Only := func(context.Context, PlaybackScope) (PlaybackOutcome, error) {
		return PlaybackOutcome{Verified: false, Detail: "L1 通过但未取得首片媒体证据"}, nil
	}
	_, err = Resolve(context.Background(), st, ResolveOptions{ID: id, Action: ActionRetry, By: "human", Playback: l1Only})
	if !errors.Is(err, ErrPlaybackUnproven) {
		t.Fatalf("Resolve(L1-only retry) = %v, want ErrPlaybackUnproven", err)
	}
	if !strings.Contains(err.Error(), "L1 通过") {
		t.Errorf("error = %v, want it to quote the observation", err)
	}
	if pending := pendingOf(t, st, KindPlaybackUnhealthy); len(pending) != 1 {
		t.Fatalf("an unverified retry closed the item: %d pending", len(pending))
	}

	// ignore closes it without any evidence claim.
	if _, err := Resolve(context.Background(), st, ResolveOptions{ID: id, Action: ActionIgnore, By: "human"}); err != nil {
		t.Fatalf("Resolve(ignore): %v", err)
	}
}

// TestPlaybackUnhealthyRetryFailureKeepsPending: a re-check that cannot run (or
// still fails) must leave the item open with the error, never resolve it.
func TestPlaybackUnhealthyRetryFailureKeepsPending(t *testing.T) {
	st := openTestStore(t)
	scope := PlaybackScope{Scope: "title", ScopeKey: "title=1|type=tv", Class: "date_unmapped", TMDBID: 1, Episode: 1}
	id, err := st.PushDecision(context.Background(), KindPlaybackUnhealthy, scope)
	if err != nil {
		t.Fatalf("PushDecision: %v", err)
	}

	// No re-check wired: the item stays pending and the error names the seam.
	if _, err := Resolve(context.Background(), st, ResolveOptions{ID: id, Action: ActionRetry, By: "human"}); err == nil ||
		!errors.Is(err, ErrNoPlaybackCheck) {
		t.Fatalf("Resolve without a re-check = %v, want ErrNoPlaybackCheck", err)
	}
	if pending := pendingOf(t, st, KindPlaybackUnhealthy); len(pending) != 1 {
		t.Fatalf("item was resolved although the re-check never ran: %d pending", len(pending))
	}

	// A re-check that reports a failure also keeps it pending.
	failing := func(context.Context, PlaybackScope) (PlaybackOutcome, error) {
		return PlaybackOutcome{}, errors.New("仍然播不了")
	}
	if _, err := Resolve(context.Background(), st, ResolveOptions{
		ID: id, Action: ActionRetry, By: "human", Playback: failing,
	}); err == nil {
		t.Fatal("Resolve(failing re-check) = nil, want the error")
	}
	if pending := pendingOf(t, st, KindPlaybackUnhealthy); len(pending) != 1 {
		t.Fatalf("item was resolved by a failing re-check: %d pending", len(pending))
	}

	// ignore resolves it without any re-check.
	result, err := Resolve(context.Background(), st, ResolveOptions{ID: id, Action: ActionIgnore, By: "human"})
	if err != nil {
		t.Fatalf("Resolve(ignore): %v", err)
	}
	if result.PlaybackRetried {
		t.Errorf("ignore ran a re-check")
	}
	if pending := pendingOf(t, st, KindPlaybackUnhealthy); len(pending) != 0 {
		t.Fatalf("ignore left the item pending: %v", pending)
	}
}
