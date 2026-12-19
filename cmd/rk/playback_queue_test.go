package main

// Playback failure todo queue: scope classification, evidence-aligned
// convergence, bounded queries. The counterexamples become assertions:
//  1. a manifest 200 without confirmed media is not "playback recovered"; an
//     adjacent episode's success must not close another episode's item; a
//     health-mirror or other-work success must not close a broken line's site item;
//     success without attribution does not prove egress recovery; public items never close.
//  2. the stable entry's real play.failed shape carries only sites[] (top-level
//     site/vod empty) — site items must be attributed from sites[], and an item is
//     created only for a locatable, re-checkable line; otherwise only the event stays.
//  3. the success path uses bounded queries by dedupe key/prefix, not a kind-wide scan.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/play"
	"github.com/zhinengfan/reelkeeper/internal/queue"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// newQueueTestRegistry opens a registry in a temp dir and returns the lazy handle
// the playback queue expects (same shape as rk serve).
func newQueueTestRegistry(t *testing.T) (*store.Store, *playbackQueue, *playbackRegistry) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "registry.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	handle := newPlaybackRegistry(dbPath)
	logger := log.New(os.Stderr, "", 0)
	return st, newPlaybackQueue(handle, logger), handle
}

func pendingPlayback(t *testing.T, st *store.Store) []registry.DecisionQueue {
	t.Helper()
	rows, err := st.PullDecisions(context.Background(), registry.KindPlaybackUnhealthy, 0)
	if err != nil {
		t.Fatalf("PullDecisions: %v", err)
	}
	return rows
}

func queuedScopes(t *testing.T, st *store.Store) []queue.PlaybackScope {
	t.Helper()
	var scopes []queue.PlaybackScope
	for _, row := range pendingPlayback(t, st) {
		if row.Payload == nil {
			continue
		}
		var scope queue.PlaybackScope
		if err := json.Unmarshal([]byte(*row.Payload), &scope); err != nil {
			t.Fatalf("payload is not a playback scope: %v (%s)", err, *row.Payload)
		}
		scopes = append(scopes, scope)
	}
	return scopes
}

// stableFailure is the *real* shape of a stable-entry failure: the top-level
// site/vod are empty and the per-line facts live in sites[]. internal/play's
// `TestStableFailureAttributesTheLineInSites` captures that payload from an actual
// /hls?tmdb= request (a site serving JPEG "segments") and asserts exactly these
// fields, so this fixture and production cannot drift apart unnoticed.
func stableFailure(class string, tmdbID int64, episode int, sites ...[4]string) map[string]any {
	payload := map[string]any{
		"request_id": "rk-stable",
		"entry":      "stable",
		"tmdb_id":    tmdbID,
		"media_type": "tv",
		"season":     1,
		"episode":    episode,
		"stage":      "select",
		"class":      class,
	}
	list := make([]map[string]any, 0, len(sites))
	for _, entry := range sites {
		// entry = {site, class, endpoint, line}
		item := map[string]any{"site": entry[0], "stage": "sample", "class": entry[1]}
		if entry[2] != "" {
			item["endpoint"] = entry[2]
		}
		if entry[3] != "" {
			item["line"] = entry[3]
			item["vod_id"] = 7788
		}
		list = append(list, item)
	}
	if len(list) > 0 {
		payload["sites"] = list
	}
	return payload
}

// legacyFailure is the legacy/direct shape: a top-level site + vod, no sites[].
func legacyFailure(class string, tmdbID int64, site string, vodID int64) map[string]any {
	payload := map[string]any{
		"request_id": "rk-legacy",
		"entry":      "legacy",
		"media_type": "tv",
		"episode":    3,
		"stage":      "probe",
		"class":      class,
		"site":       site,
		"vod_id":     vodID,
	}
	if tmdbID > 0 {
		payload["tmdb_id"] = tmdbID
	}
	return payload
}

func recordFailure(t *testing.T, q *playbackQueue, payload map[string]any) queue.PlaybackScope {
	t.Helper()
	failure, ok := decodePlaybackFailure(payload)
	if !ok {
		t.Fatalf("payload did not decode")
	}
	scope, _ := playbackScopeFor(failure)
	q.recordFailure(context.Background(), payload)
	return scope
}

func verifiedSelection(tmdbID int64, season, episode int, site, endpoint string, vodID int64, line string) play.SelectionRecord {
	return play.SelectionRecord{
		Entry: "stable", RequestID: "rk-ok", TMDBID: tmdbID, MediaType: "tv",
		Season: season, Episode: episode, Site: site, Endpoint: endpoint,
		VodID: vodID, Line: line, Sampled: true, Verified: true,
	}
}

// TestPlaybackFailureScopeAndKeyShape pins the scope classes *and* the keys: a
// title item is per episode, a site item is per line, a shared item is per class.
func TestPlaybackFailureScopeAndKeyShape(t *testing.T) {
	cases := []struct {
		name    string
		payload map[string]any
		wantKey string
	}{
		{"date conflict is per episode",
			stableFailure("coordinate_conflict", 4321, 4),
			"title=4321|type=tv|s=1|e=4"},
		{"junk media attributes the episode of the line from sites[]",
			stableFailure("not_media", 4321, 3, [4]string{"slowcms", "not_media", "e1x", "主线"}),
			"site=slowcms|endpoint=e1x|vod=7788|line=主线|s=1|e=3|class=not_media"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			failure, ok := decodePlaybackFailure(tc.payload)
			if !ok {
				t.Fatalf("payload did not decode")
			}
			scope, actionable := playbackScopeFor(failure)
			if !actionable {
				t.Fatalf("failure produced no item, want key %q", tc.wantKey)
			}
			if scope.ScopeKey != tc.wantKey {
				t.Fatalf("scope key = %q, want %q", scope.ScopeKey, tc.wantKey)
			}
		})
	}
}

// TestPlaybackFailureWithoutAttributableLineStaysObserveOnly is counterexample 2:
// a site-class failure that names no line (the stable entry's search/match stage,
// or a direct address) must not become a to-do promising a retry nobody can run.
func TestPlaybackFailureWithoutAttributableLineStaysObserveOnly(t *testing.T) {
	// sites[] entry with a site + class but no line/vod.
	noLine := stableFailure("no_playable_line", 4321, 3, [4]string{"slowcms", "no_playable_line", "e1x", ""})
	// A direct failure: an address, no site at all.
	direct := map[string]any{
		"request_id": "rk-direct", "entry": "direct", "media_type": "tv",
		"episode": 1, "stage": "probe", "class": "bad_manifest",
	}
	for name, payload := range map[string]map[string]any{"no line": noLine, "direct": direct} {
		t.Run(name, func(t *testing.T) {
			st, q, _ := newQueueTestRegistry(t)
			recordFailure(t, q, payload)
			if rows := pendingPlayback(t, st); len(rows) != 0 {
				t.Fatalf("pending items = %d, want 0 (no attributable line)", len(rows))
			}
		})
	}
}

// TestPlaybackSharedOutageNeedsTwoPositiveSites is counterexample 2's public half:
// an empty sites[] is not evidence of a shared outage, and one network site is not
// either.
func TestPlaybackSharedOutageNeedsTwoPositiveSites(t *testing.T) {
	cases := []struct {
		name    string
		payload map[string]any
		want    bool
	}{
		{"empty sites is not a shared outage", stableFailure("timeout", 4321, 1), false},
		{"one network site is not shared", stableFailure("timeout", 4321, 1, [4]string{"a", "timeout", "", ""}), false},
		{"two network sites are shared", stableFailure("timeout", 4321, 1, [4]string{"a", "timeout", "", ""}, [4]string{"b", "search_error", "", ""}), true},
		{"a junk site makes it not shared", stableFailure("timeout", 4321, 1, [4]string{"a", "timeout", "", ""}, [4]string{"b", "not_media", "e1", "主线"}), false},
		{"legacy timeout without sites is not shared", legacyFailure("timeout", 0, "demomirror", 171577), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			failure, ok := decodePlaybackFailure(tc.payload)
			if !ok {
				t.Fatalf("payload did not decode")
			}
			scope, actionable := playbackScopeFor(failure)
			if actionable != tc.want {
				t.Fatalf("actionable = %t, want %t (scope %+v)", actionable, tc.want, scope)
			}
			if tc.want && scope.Scope != "public" {
				t.Fatalf("scope = %q, want public", scope.Scope)
			}
			if tc.want && strings.Contains(scope.ScopeKey, "4321") {
				t.Fatalf("shared key names a work: %q", scope.ScopeKey)
			}
		})
	}
}

// TestPlaybackUnmeasuredSelectionClosesNothing is counterexample 1's core: a
// playlist that answered 200 but was never sampled (X-RK-Sample: unmeasured) is not
// recovery evidence.
func TestPlaybackUnmeasuredSelectionClosesNothing(t *testing.T) {
	st, q, _ := newQueueTestRegistry(t)
	recordFailure(t, q, stableFailure("coordinate_conflict", 5001, 3))
	recordFailure(t, q, stableFailure("not_media", 5001, 3, [4]string{"slowcms", "not_media", "e1", "主线"}))
	if rows := pendingPlayback(t, st); len(rows) != 2 {
		t.Fatalf("setup: pending = %d, want 2", len(rows))
	}

	// Playlist parsed and was proxied, but the sample was never taken.
	unmeasured := verifiedSelection(5001, 1, 3, "slowcms", "e1", 7788, "主线")
	unmeasured.Sampled, unmeasured.Verified = false, false
	q.recordSelection(context.Background(), unmeasured)

	// Measured but unrecognised/ciphertext bytes: the network worked, the content
	// is unproven.
	ciphertext := verifiedSelection(5001, 1, 3, "slowcms", "e1", 7788, "主线")
	ciphertext.Sampled, ciphertext.Verified = true, false
	q.recordSelection(context.Background(), ciphertext)

	if rows := pendingPlayback(t, st); len(rows) != 2 {
		t.Fatalf("pending = %d after unproven selections, want both items still open", len(rows))
	}
}

// TestPlaybackEpisodeScopedTitleRecovery: an adjacent episode's verified success
// must not close another episode's coordinate item.
func TestPlaybackEpisodeScopedTitleRecovery(t *testing.T) {
	st, q, _ := newQueueTestRegistry(t)
	recordFailure(t, q, stableFailure("date_unmapped", 5002, 4))
	recordFailure(t, q, stableFailure("date_unmapped", 5002, 5))
	if rows := pendingPlayback(t, st); len(rows) != 2 {
		t.Fatalf("setup: pending = %d, want two episode items", len(rows))
	}

	q.recordSelection(context.Background(), verifiedSelection(5002, 1, 4, "slowcms", "e1", 7788, "主线"))
	scopes := queuedScopes(t, st)
	if len(scopes) != 1 {
		t.Fatalf("pending = %d after E04 recovered, want E05 only", len(scopes))
	}
	if scopes[0].Episode != 5 {
		t.Fatalf("remaining item is episode %d, want 5", scopes[0].Episode)
	}
}

// TestPlaybackSiteRecoveryNeedsTheSameLine is counterexample 1's site half: a
// healthy mirror/line or another work's success keeps the broken line's item.
func TestPlaybackSiteRecoveryNeedsTheSameLine(t *testing.T) {
	st, q, _ := newQueueTestRegistry(t)
	recordFailure(t, q, stableFailure("not_media", 5003, 3, [4]string{"slowcms", "not_media", "e1", "主线"}))

	// Another endpoint (a healthy mirror), another line, another work: none of
	// these proves the broken line serves media.
	for name, selection := range map[string]play.SelectionRecord{
		"other endpoint": verifiedSelection(5003, 1, 3, "slowcms", "e2", 7788, "主线"),
		"other line":     verifiedSelection(5003, 1, 3, "slowcms", "e1", 7788, "备用"),
		"other work":     verifiedSelection(5004, 1, 3, "slowcms", "e1", 9999, "主线"),
		"other site":     verifiedSelection(5003, 1, 3, "demomirror", "e1", 7788, "主线"),
	} {
		q.recordSelection(context.Background(), selection)
		if rows := pendingPlayback(t, st); len(rows) != 1 {
			t.Fatalf("%s: pending = %d, want the broken line's item to stay", name, len(rows))
		}
	}

	// The same site + endpoint + vod + line, now verified: it closes.
	q.recordSelection(context.Background(), verifiedSelection(5003, 1, 3, "slowcms", "e1", 7788, "主线"))
	if rows := pendingPlayback(t, st); len(rows) != 0 {
		t.Fatalf("pending = %d after the same line recovered, want 0", len(rows))
	}
}

// TestPlaybackPublicItemsAreOperatorOnly: no success (not even a verified one, and
// not a direct selection without site attribution) closes a shared-outage item.
func TestPlaybackPublicItemsAreOperatorOnly(t *testing.T) {
	st, q, _ := newQueueTestRegistry(t)
	recordFailure(t, q, stableFailure("timeout", 5005, 1, [4]string{"a", "timeout", "", ""}, [4]string{"b", "timeout", "", ""}))
	recordFailure(t, q, stableFailure("not_media", 5005, 1, [4]string{"slowcms", "not_media", "e1", "主线"}))
	if rows := pendingPlayback(t, st); len(rows) != 2 {
		t.Fatalf("setup: pending = %d, want 2", len(rows))
	}

	// A verified selection closes the line item but leaves the outage untouched.
	q.recordSelection(context.Background(), verifiedSelection(5005, 1, 1, "slowcms", "e1", 7788, "主线"))
	scopes := queuedScopes(t, st)
	if len(scopes) != 1 || scopes[0].Scope != "public" {
		t.Fatalf("pending after recovery = %+v, want only the shared outage item", scopes)
	}

	// A direct selection has no site attribution and no sample: it closes nothing.
	direct := play.SelectionRecord{Entry: "direct", RequestID: "rk-d", MediaType: "tv", Season: 1, Episode: 1}
	q.recordSelection(context.Background(), direct)
	if rows := pendingPlayback(t, st); len(rows) != 1 {
		t.Fatalf("a direct success closed the shared item: %d pending", len(rows))
	}
}

// TestPlaybackRecoveryIsBoundedQueries is counterexample 3: the success path must
// not scan the whole kind. A large unrelated backlog stays pending, and the
// matching prefix is closed through the indexed key query.
func TestPlaybackRecoveryIsBoundedQueries(t *testing.T) {
	st, q, _ := newQueueTestRegistry(t)
	// One item that should close, and a backlog that must not be touched. Each
	// backlog item needs its own line identity, otherwise the scope dedupe folds
	// them into one — which is itself the contract, so the sites are distinct.
	recordFailure(t, q, stableFailure("not_media", 5101, 2, [4]string{"slowcms", "not_media", "e1", "主线"}))
	for i := 0; i < 50; i++ {
		recordFailure(t, q, stableFailure("not_media", int64(6000+i), 1,
			[4]string{"slowcms", "not_media", "e9", "线路" + strconv.Itoa(i)}))
	}
	before := len(pendingPlayback(t, st))
	if before != 51 {
		t.Fatalf("setup: pending = %d, want 51", before)
	}

	q.recordSelection(context.Background(), verifiedSelection(5101, 1, 2, "slowcms", "e1", 7788, "主线"))
	after := len(pendingPlayback(t, st))
	if after != before-1 {
		t.Fatalf("pending = %d after one recovery, want %d (exactly the matching item)", after, before-1)
	}
	for _, scope := range queuedScopes(t, st) {
		if strings.HasPrefix(scope.ScopeKey, "site=slowcms|endpoint=e1|vod=7788|line=主线") {
			t.Fatalf("the recovered line is still pending: %+v", scope)
		}
	}
}

// TestPlaybackPersisterPushesScopedItem drives the real sink chain: a play.failed
// payload becomes an event row *and* one scoped queue item.
func TestPlaybackPersisterPushesScopedItem(t *testing.T) {
	st, q, handle := newQueueTestRegistry(t)
	persister := &playbackPersisterImpl{
		registry: handle,
		logger:   log.New(os.Stderr, "", 0),
		queue:    q,
	}
	payload := stableFailure("coordinate_conflict", 7301, 2)
	if err := persister.AppendEvent(context.Background(), "play.failed", payload); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}

	events, err := st.EventsSince(context.Background(), 0, 0)
	if err != nil || len(events) != 1 {
		t.Fatalf("events = %d (err=%v), want the play.failed row", len(events), err)
	}
	scopes := queuedScopes(t, st)
	if len(scopes) != 1 {
		t.Fatalf("pending playback items = %d, want 1", len(scopes))
	}
	if scopes[0].Scope != "title" || scopes[0].TMDBID != 7301 || scopes[0].Episode != 2 || scopes[0].Class != "coordinate_conflict" {
		t.Fatalf("scope = %+v, want the coordinate_conflict title scope for E02", scopes[0])
	}
}

// TestPlaybackEventsSuccessResolvesThroughTheWorker: the SelectionSink path hands
// the recovery to the bounded worker, which resolves the pending item
// asynchronously.
func TestPlaybackEventsSuccessResolvesThroughTheWorker(t *testing.T) {
	st, q, handle := newQueueTestRegistry(t)
	recordFailure(t, q, stableFailure("not_media", 7401, 2, [4]string{"slowcms", "not_media", "e1", "主线"}))
	if rows := pendingPlayback(t, st); len(rows) != 1 {
		t.Fatalf("setup: pending items = %d, want 1", len(rows))
	}

	persister := &playbackPersisterImpl{registry: handle, logger: log.New(os.Stderr, "", 0), queue: q}
	sink := newPlaybackEventsWithPersister(persister, log.New(os.Stderr, "", 0))
	defer sink.Close()

	sink.PlaybackSucceeded(verifiedSelection(7401, 1, 2, "slowcms", "e1", 7788, "主线"))
	sink.Close() // drains the bounded worker
	if rows := pendingPlayback(t, st); len(rows) != 0 {
		t.Fatalf("pending items = %d after recovery, want 0", len(rows))
	}
}

// TestPlaybackQueueCanceledNeverQueues pins the cancellation boundary: a client
// cancel is not a health fact.
func TestPlaybackQueueCanceledNeverQueues(t *testing.T) {
	st, q, _ := newQueueTestRegistry(t)
	recordFailure(t, q, legacyFailure("canceled", 0, "slowcms", 7788))
	if rows := pendingPlayback(t, st); len(rows) != 0 {
		t.Fatalf("canceled failure created %d queue items, want 0", len(rows))
	}
}

// TestPlaybackQueueNonActionableClassesStayObserveOnly lists the classes that must
// keep living in the event stream only.
func TestPlaybackQueueNonActionableClassesStayObserveOnly(t *testing.T) {
	for _, class := range []string{
		"canceled", "disabled", "selection_rules_invalid", "registry_unavailable",
		"title_not_found", "media_type_mismatch", "ambiguous", "no_candidates",
		"all_filtered", "no_sites", "not_selected",
	} {
		t.Run(class, func(t *testing.T) {
			st, q, _ := newQueueTestRegistry(t)
			// Even with an attributable line/site, an observe-only class stays out.
			recordFailure(t, q, stableFailure(class, 7501, 1, [4]string{"slowcms", class, "e1", "主线"}))
			if rows := pendingPlayback(t, st); len(rows) != 0 {
				t.Fatalf("class %q created %d items, want 0", class, len(rows))
			}
		})
	}
}

var _ = filepath.Join

// TestPlaybackSiteScopeCarriesStructuredIdentity is the storage half of the site
// scope: the
// item keeps the endpoint and line as *fields*, not only inside the rendered scope
// key, so a re-check never has to parse a string format back into identity.
func TestPlaybackSiteScopeCarriesStructuredIdentity(t *testing.T) {
	st, q, _ := newQueueTestRegistry(t)
	recordFailure(t, q, stableFailure("not_media", 8001, 3, [4]string{"slowcms", "not_media", "e1x", "主线"}))
	scopes := queuedScopes(t, st)
	if len(scopes) != 1 {
		t.Fatalf("pending = %d, want 1", len(scopes))
	}
	scope := scopes[0]
	if scope.Endpoint != "e1x" || scope.Line != "主线" || scope.VodID != 7788 {
		t.Fatalf("scope = %+v, want structured endpoint/line/vod fields", scope)
	}
	if scope.Season != 1 || scope.Episode != 3 {
		t.Fatalf("scope = %+v, want the failing episode in the payload", scope)
	}
}

// TestPlaybackSiteScopeIncludesEpisode: a JPEG/bad-key failure is
// per-episode evidence, so another episode on the same line keeps its own item.
func TestPlaybackSiteScopeIncludesEpisode(t *testing.T) {
	st, q, _ := newQueueTestRegistry(t)
	recordFailure(t, q, stableFailure("not_media", 8101, 3, [4]string{"slowcms", "not_media", "e1", "主线"}))
	recordFailure(t, q, stableFailure("not_media", 8101, 4, [4]string{"slowcms", "not_media", "e1", "主线"}))
	if rows := pendingPlayback(t, st); len(rows) != 2 {
		t.Fatalf("pending = %d, want one item per episode", len(rows))
	}

	// E04 verifies on that line: E03's item must survive.
	q.recordSelection(context.Background(), verifiedSelection(8101, 1, 4, "slowcms", "e1", 7788, "主线"))
	scopes := queuedScopes(t, st)
	if len(scopes) != 1 || scopes[0].Episode != 3 {
		t.Fatalf("pending after E04 recovered = %+v, want only E03", scopes)
	}

	// E03 itself verifies: now it closes.
	q.recordSelection(context.Background(), verifiedSelection(8101, 1, 3, "slowcms", "e1", 7788, "主线"))
	if rows := pendingPlayback(t, st); len(rows) != 0 {
		t.Fatalf("pending = %d after E03 recovered, want 0", len(rows))
	}
}

// TestPlaybackSharedOutageNeedsTwoDistinctSites: `sites[]` can carry
// several entries for one site (per endpoint or per stage), so counting entries let
// one site pose as a shared outage.
func TestPlaybackSharedOutageNeedsTwoDistinctSites(t *testing.T) {
	cases := []struct {
		name    string
		payload map[string]any
		want    bool
	}{
		{"one site reported twice", stableFailure("timeout", 8201, 1,
			[4]string{"a", "timeout", "e1", ""}, [4]string{"a", "search_error", "e2", ""}), false},
		{"one site twice, same endpoint", stableFailure("timeout", 8201, 1,
			[4]string{"a", "timeout", "e1", ""}, [4]string{"a", "timeout", "e1", ""}), false},
		{"two distinct sites", stableFailure("timeout", 8201, 1,
			[4]string{"a", "timeout", "", ""}, [4]string{"b", "endpoint_cooling", "", ""}), true},
		{"two sites, one not network", stableFailure("timeout", 8201, 1,
			[4]string{"a", "timeout", "", ""}, [4]string{"b", "not_media", "e1", "主线"}), false},
		{"entry without a site is not a site", stableFailure("timeout", 8201, 1,
			[4]string{"", "timeout", "", ""}, [4]string{"b", "timeout", "", ""}), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			failure, ok := decodePlaybackFailure(tc.payload)
			if !ok {
				t.Fatalf("decode")
			}
			scope, actionable := playbackScopeFor(failure)
			if actionable != tc.want {
				t.Fatalf("actionable = %t, want %t (%+v)", actionable, tc.want, scope)
			}
			if tc.want && (scope.Scope != "public" || strings.Contains(scope.ScopeKey, "8201")) {
				t.Fatalf("scope = %+v, want one shared item without a work id", scope)
			}
		})
	}
}

// twoLineCMS is a self-contained CMS stub for the retry path: one vod with two
// lines, "主线" (whose playlist path is dead while deadQuantum is true) and "备用"
// (always healthy). It answers the AppleCMS detail API the production client calls.
type twoLineCMS struct {
	server      *httptest.Server
	vodID       int64
	deadQuantum bool
	// duplicateName makes the detail carry two lines both named 主线 (the second one
	// dead), which is the shape a name alone cannot identify.
	duplicateName bool
	mu            sync.Mutex
	paths         []string
}

func newTwoLineCMS(t *testing.T, vodID int64, deadQuantum bool) *twoLineCMS {
	t.Helper()
	stub := &twoLineCMS{vodID: vodID, deadQuantum: deadQuantum}
	stub.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.mu.Lock()
		stub.paths = append(stub.paths, r.URL.Path)
		stub.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/api.php/provide/vod/"):
			base := "http://" + r.Host
			from, play := "主线$$$备用",
				fmt.Sprintf("第01集$%s/cdn/bad/e.m3u8$$$第01集$%s/cdn/good/e.m3u8", base, base)
			if stub.duplicateName {
				// Healthy duplicate first, broken second — the order that makes "first
				// match wins" report a lie.
				from = "主线$$$主线"
				play = fmt.Sprintf("第01集$%s/cdn/good/e.m3u8$$$第01集$%s/cdn/bad/e.m3u8", base, base)
			}
			body := fmt.Sprintf(`{"code":1,"list":[{"vod_id":%d,"vod_name":"黑暗荣耀","vod_year":"2022","vod_play_from":%q,"vod_play_url":%q}]}`,
				stub.vodID, from, play)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		case strings.HasSuffix(r.URL.Path, "/cdn/bad/e.m3u8"):
			if stub.deadQuantum {
				_, _ = w.Write([]byte("<html>not a playlist</html>"))
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nseg.ts\n#EXT-X-ENDLIST\n"))
		case strings.HasSuffix(r.URL.Path, ".ts"):
			// A real MPEG-TS first segment: the sampler requires >=1024 bytes and a
			// recognized container (the fake CMS sites in internal/play use the same
			// shape).
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(fakeTSSegmentForQueue(8192))
		case strings.HasPrefix(r.URL.Path, "/cdn/"):
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nseg.ts\n#EXT-X-ENDLIST\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(stub.server.Close)
	return stub
}

// fakeTSSegmentForQueue builds a byte body the sampler recognizes as MPEG-TS
// (sync byte 0x47 every 188 bytes), padded to size.
func fakeTSSegmentForQueue(size int) []byte {
	body := make([]byte, size)
	for i := 0; i < size; i += 188 {
		body[i] = 0x47
	}
	return body
}

// endpointTokenOf is the credential-free id the failure payload carries for this stub.
func (c *twoLineCMS) endpointTokenOf() string {
	return cms.EndpointToken(cms.Endpoint{API: c.server.URL + "/api.php/provide/vod/"})
}

// writeTwoLineConfig writes a data directory whose sources.yaml points at the stub.
func writeTwoLineConfig(t *testing.T, stub *twoLineCMS) *globalOptions {
	t.Helper()
	dir := writeCLIConfigDir(t)
	sources := fmt.Sprintf(`cms:
  - key: stub
    name: 测试站
    api: %s/api.php/provide/vod/
    referer: %s/
    alive: true
fntv:
  media_root: %s
`, stub.server.URL, stub.server.URL, filepath.Join(dir, "media"))
	if err := os.WriteFile(filepath.Join(dir, "sources.yaml"), []byte(sources), 0o644); err != nil {
		t.Fatalf("write sources.yaml: %v", err)
	}
	return &globalOptions{config: dir}
}

// TestQueueSiteRetryReproducesTheFailingLine goes end to end through the
// real retry command path: the stored endpoint+line target is re-checked, the dead
// line stays dead even though its sibling answers, and the item stays pending.
func TestQueueSiteRetryReproducesTheFailingLine(t *testing.T) {
	stub := newTwoLineCMS(t, 9301, true)
	global := writeTwoLineConfig(t, stub)
	check := queuePlaybackCheck(global)

	scope := queue.PlaybackScope{
		Scope: "site", Class: "no_playable_line", Site: "stub", VodID: 9301,
		Endpoint: stub.endpointTokenOf(), Line: "主线", Season: 1, Episode: 1,
	}
	outcome, err := check(context.Background(), scope)
	if err != nil {
		t.Fatalf("re-check: %v", err)
	}
	if outcome.Verified {
		t.Fatalf("the dead line was reported verified (the healthy sibling leaked): %+v", outcome)
	}
	if !strings.Contains(outcome.Detail, "主线") {
		t.Errorf("detail = %q, want it to name the re-checked line", outcome.Detail)
	}
}

// TestQueueSiteRetryKeepsPendingWithoutATarget: an item without the structured
// endpoint/line (a legacy shape or an older row) cannot be reproduced and must keep
// pending with an explanation instead of re-resolving some other line.
func TestQueueSiteRetryKeepsPendingWithoutATarget(t *testing.T) {
	stub := newTwoLineCMS(t, 9302, false) // both lines healthy: a free re-check would pass
	global := writeTwoLineConfig(t, stub)
	check := queuePlaybackCheck(global)

	scope := queue.PlaybackScope{
		Scope: "site", Class: "no_playable_line", Site: "stub", VodID: 9302, Season: 1, Episode: 1,
	}
	_, err := check(context.Background(), scope)
	if !errors.Is(err, queue.ErrPlaybackNoTarget) && err == nil {
		t.Fatalf("re-check without a target returned no error")
	}
	if err != nil && !strings.Contains(err.Error(), "endpoint") {
		t.Errorf("error = %v, want it to name the missing endpoint/line", err)
	}
}

// A target whose endpoint has left the configuration keeps its item pending.
func TestQueueSiteRetryRefusesUnknownEndpoint(t *testing.T) {
	stub := newTwoLineCMS(t, 9303, false) // all healthy
	global := writeTwoLineConfig(t, stub)
	check := queuePlaybackCheck(global)

	scope := queue.PlaybackScope{
		Scope: "site", Class: "no_playable_line", Site: "stub", VodID: 9303,
		Endpoint: "deadbeef", Line: "主线", Season: 1, Episode: 1,
	}
	outcome, err := check(context.Background(), scope)
	if err != nil {
		t.Fatalf("re-check: %v", err)
	}
	if outcome.Verified {
		t.Fatalf("another mirror closed the item: %+v", outcome)
	}
	if !strings.Contains(outcome.Detail, "no longer configured for this site") {
		t.Errorf("detail = %q, want it to explain the absent endpoint", outcome.Detail)
	}
}

// TestQueueSiteRetryAcceptsTheExactLine: the same endpoint+line serves media again
// → verified evidence, so queue.Resolve closes the item.
func TestQueueSiteRetryAcceptsTheExactLine(t *testing.T) {
	stub := newTwoLineCMS(t, 9304, false)
	global := writeTwoLineConfig(t, stub)
	check := queuePlaybackCheck(global)

	scope := queue.PlaybackScope{
		Scope: "site", Class: "no_playable_line", Site: "stub", VodID: 9304,
		Endpoint: stub.endpointTokenOf(), Line: "主线", Season: 1, Episode: 1,
	}
	outcome, err := check(context.Background(), scope)
	if err != nil {
		t.Fatalf("re-check: %v", err)
	}
	if !outcome.Verified {
		t.Fatalf("the recovered exact line did not verify: %+v", outcome)
	}
}

// TestPlaybackAmbiguousLineNameCreatesNoSiteItem at the queue boundary: a
// failure whose payload says the line name is not unique inside the vod's detail
// must not become an operator item — "线路 主线" could be the healthy duplicate or
// the broken one, and a retry would have to guess.
func TestPlaybackAmbiguousLineNameCreatesNoSiteItem(t *testing.T) {
	payload := stableFailure("not_media", 8401, 1, [4]string{"slowcms", "not_media", "e1", "主线"})
	// Mark the line as ambiguous exactly as internal/play does for duplicate names.
	sites := payload["sites"].([]map[string]any)
	sites[0]["line_ambiguous"] = true

	failure, ok := decodePlaybackFailure(payload)
	if !ok {
		t.Fatalf("decode")
	}
	if !failure.Sites[0].LineAmbiguous {
		t.Fatalf("fixture did not carry line_ambiguous")
	}
	if _, actionable := playbackScopeFor(failure); actionable {
		t.Fatalf("a duplicate-name line produced an operator item")
	}

	st, q, _ := newQueueTestRegistry(t)
	recordFailure(t, q, payload)
	if rows := pendingPlayback(t, st); len(rows) != 0 {
		t.Fatalf("pending = %d, want 0 (the line name is not an identity)", len(rows))
	}
}

// TestQueueSiteRetryRefusesDuplicateLineNames drives the real retry path against a
// vod whose detail carries a healthy "主线" and a broken "主线": the re-check must
// keep the item pending instead of verifying the healthy duplicate.
func TestQueueSiteRetryRefusesDuplicateLineNames(t *testing.T) {
	stub := newTwoLineCMS(t, 9501, true) // 主线 dead, 备用 healthy
	stub.duplicateName = true
	global := writeTwoLineConfig(t, stub)
	check := queuePlaybackCheck(global)

	scope := queue.PlaybackScope{
		Scope: "site", Class: "not_media", Site: "stub", VodID: 9501,
		Endpoint: stub.endpointTokenOf(), Line: "主线", Season: 1, Episode: 1,
	}
	outcome, err := check(context.Background(), scope)
	if err != nil {
		t.Fatalf("re-check: %v", err)
	}
	if outcome.Verified {
		t.Fatalf("a duplicated line name was verified as an identity: %+v", outcome)
	}
	if !strings.Contains(outcome.Detail, "lines named") {
		t.Errorf("detail = %q, want it to explain the duplicate name", outcome.Detail)
	}
}

// ambiguousSelection is a verified selection whose line name is not unique in the
// current detail (the healthy duplicate may be the one that played).
func ambiguousSelection(tmdbID int64, episode int, site, endpoint string, vodID int64, line string) play.SelectionRecord {
	record := verifiedSelection(tmdbID, 1, episode, site, endpoint, vodID, line)
	record.LineAmbiguous = true
	return record
}

// TestAmbiguousLineSuccessKeepsTheSiteItem: an item created while the
// line was unique must not be closed when the detail later carries two lines with
// that name and the healthy duplicate plays. The *title* item for the same episode
// may still close — its evidence (this episode served media) is unaffected by which
// duplicate produced it.
func TestAmbiguousLineSuccessKeepsTheSiteItem(t *testing.T) {
	st, q, _ := newQueueTestRegistry(t)
	recordFailure(t, q, stableFailure("not_media", 8601, 2, [4]string{"slowcms", "not_media", "e1", "主线"}))
	recordFailure(t, q, stableFailure("date_unmapped", 8601, 2))
	if rows := pendingPlayback(t, st); len(rows) != 2 {
		t.Fatalf("setup: pending = %d, want a site item and a title item", len(rows))
	}

	q.recordSelection(context.Background(), ambiguousSelection(8601, 2, "slowcms", "e1", 7788, "主线"))

	scopes := queuedScopes(t, st)
	if len(scopes) != 1 {
		t.Fatalf("pending = %+v, want only the site item", scopes)
	}
	if scopes[0].Scope != "site" {
		t.Fatalf("remaining item = %+v, want the site item (the title item's evidence is unaffected)", scopes[0])
	}
}

// TestCacheHitSelectionKeepsTheSiteItem at the queue boundary: what a
// cache hit reports (no fresh sample) must not close anything, while a fresh
// verified selection of the same line does.
func TestCacheHitSelectionKeepsTheSiteItem(t *testing.T) {
	st, q, _ := newQueueTestRegistry(t)
	recordFailure(t, q, stableFailure("not_media", 8701, 2, [4]string{"slowcms", "not_media", "e1", "主线"}))
	recordFailure(t, q, stableFailure("date_unmapped", 8701, 2))

	// What a cache hit sends: the identity, no evidence.
	cached := verifiedSelection(8701, 1, 2, "slowcms", "e1", 7788, "主线")
	cached.Sampled, cached.Verified = false, false
	q.recordSelection(context.Background(), cached)
	if rows := pendingPlayback(t, st); len(rows) != 2 {
		t.Fatalf("a cache-hit selection closed %d item(s), want none", 2-len(rows))
	}

	// A fresh sample of the same episode closes both.
	q.recordSelection(context.Background(), verifiedSelection(8701, 1, 2, "slowcms", "e1", 7788, "主线"))
	if rows := pendingPlayback(t, st); len(rows) != 0 {
		t.Fatalf("pending = %d after a fresh verified selection, want 0", len(rows))
	}
}
