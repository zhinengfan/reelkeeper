package play

// : a site re-check must reproduce the *failing line*, not any line of
// the vod. These cases pin that a healthy sibling line or a healthy sibling mirror
// can never make a broken line look recovered, and that a vanished target is an
// answer (IdentityMatched=false) rather than a pass.

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

// twoLineVod builds one vod with two lines: "主线" (whose playlist path is listed
// in deadLines when bad) and "备用" (always healthy).
func twoLineVod(t *testing.T, vodID int64, deadLines ...string) (*stableFixture, *fakeSite, cms.Config) {
	t.Helper()
	site := &fakeSite{
		key: "site",
		items: []fakeItem{{
			vodID: vodID, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线", "备用"},
			lines: map[string][]fakeEpisode{
				"主线": {{name: "第01集", path: fmt.Sprintf("/cdn/site/%d/bad/e.m3u8", vodID)}},
				"备用": {{name: "第01集", path: fmt.Sprintf("/cdn/site/%d/good/e.m3u8", vodID)}},
			},
		}},
	}
	if len(deadLines) > 0 {
		site.deadPlaylistPaths = make(map[string]struct{}, len(deadLines))
		for _, line := range deadLines {
			dir := "bad"
			if line == "备用" {
				dir = "good"
			}
			site.deadPlaylistPaths[fmt.Sprintf("/cdn/site/%d/%s/e.m3u8", vodID, dir)] = struct{}{}
		}
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()
	return fixture, site, fixture.sites.cmsConfig(site.key)
}

// targetFor builds the exact target of one line of the fake site.
func targetFor(t *testing.T, cfg cms.Config, vodID int64, line string) SegmentTarget {
	t.Helper()
	// The fake site declares one API, so its endpoint token is stable.
	token := cms.EndpointToken(cms.Endpoint{API: cfg.API})
	if token == "" {
		t.Fatalf("no endpoint token for %q", cfg.API)
	}
	return SegmentTarget{VodID: vodID, Season: 1, Episode: 1, Endpoint: token, Line: line}
}

func TestVerifyEpisodeSegmentTargetRefusesTheHealthySiblingLine(t *testing.T) {
	fixture, _, cfg := twoLineVod(t, 9201, "主线")

	evidence, err := fixture.server.VerifyEpisodeSegmentTarget(context.Background(), cfg, targetFor(t, cfg, 9201, "主线"))
	if err != nil {
		t.Fatalf("VerifyEpisodeSegmentTarget: %v", err)
	}
	if !evidence.IdentityMatched {
		t.Fatalf("identity did not match although the line exists: %+v", evidence)
	}
	if evidence.Verified {
		t.Fatalf("the dead line was reported verified (the healthy sibling leaked): %+v", evidence)
	}
	if evidence.Line != "主线" {
		t.Errorf("evidence line = %q, want 主线", evidence.Line)
	}
	if evidence.Sampled || evidence.Detail == "" {
		t.Errorf("evidence = %+v, want an unsampled line with a reason", evidence)
	}
}

// TestVerifyEpisodeSegmentTargetRefusesAnotherMirror: the detail is answered by a
// different endpoint than the one whose line failed (the CMS client may fail over
// inside a shared ID space), so a healthy mirror must not count.
func TestVerifyEpisodeSegmentTargetRefusesAnotherMirror(t *testing.T) {
	fixture, _, cfg := twoLineVod(t, 9202)
	target := targetFor(t, cfg, 9202, "主线")
	target.Endpoint = "deadbeef" // not the endpoint that answers

	evidence, err := fixture.server.VerifyEpisodeSegmentTarget(context.Background(), cfg, target)
	if err != nil {
		t.Fatalf("VerifyEpisodeSegmentTarget: %v", err)
	}
	if evidence.IdentityMatched || evidence.Verified {
		t.Fatalf("another mirror matched the target: %+v", evidence)
	}
	if evidence.Reason == "" {
		t.Errorf("no reason for the mirror mismatch: %+v", evidence)
	}
}

func TestVerifyEpisodeSegmentTargetQueriesTheRecordedMirror(t *testing.T) {
	const vod = 9260
	fixture, _, mirror := twoLineVod(t, vod)
	primary := &fakeSite{
		key: "primary",
		items: []fakeItem{{
			vodID: vod, name: "黑暗荣耀",
			lines: map[string][]fakeEpisode{"备用": {{name: "第01集", path: "/unused.m3u8"}}},
		}},
	}
	fixture.sites.addSite(t, primary)
	cfg := fixture.sites.cmsConfig(primary.key)
	cfg.Key = "recorded-mirror"
	cfg.Endpoints = []cms.Endpoint{{API: cfg.API, SharedID: true}, {API: mirror.API, SharedID: true}}
	target := targetFor(t, mirror, vod, "主线")
	evidence, err := fixture.server.VerifyEpisodeSegmentTarget(context.Background(), cfg, target)
	if err != nil || !evidence.IdentityMatched || !evidence.Recovers() {
		t.Fatalf("retry for healthy recorded mirror = %+v, %v", evidence, err)
	}
}

// TestVerifyEpisodeSegmentTargetRefusesAVanishedLine: the line is gone from the
// detail, so the item cannot claim a fix.
func TestVerifyEpisodeSegmentTargetRefusesAVanishedLine(t *testing.T) {
	fixture, _, cfg := twoLineVod(t, 9203)
	target := targetFor(t, cfg, 9203, "已下线线路")
	evidence, err := fixture.server.VerifyEpisodeSegmentTarget(context.Background(), cfg, target)
	if err != nil {
		t.Fatalf("VerifyEpisodeSegmentTarget: %v", err)
	}
	if evidence.IdentityMatched || evidence.Verified {
		t.Fatalf("a vanished line matched: %+v", evidence)
	}
	if evidence.Reason == "" {
		t.Errorf("no reason for the vanished line: %+v", evidence)
	}
}

// TestVerifyEpisodeSegmentTargetRefusesAnIncompleteTarget: a legacy/direct failure
// names no endpoint or line, so nothing can be reproduced.
func TestVerifyEpisodeSegmentTargetRefusesAnIncompleteTarget(t *testing.T) {
	fixture, _, cfg := twoLineVod(t, 9204)
	for name, target := range map[string]SegmentTarget{
		"no endpoint": {VodID: 9204, Season: 1, Episode: 1, Line: "主线"},
		"no line":     {VodID: 9204, Season: 1, Episode: 1, Endpoint: "abc12345"},
	} {
		t.Run(name, func(t *testing.T) {
			evidence, err := fixture.server.VerifyEpisodeSegmentTarget(context.Background(), cfg, target)
			if err != nil {
				t.Fatalf("VerifyEpisodeSegmentTarget: %v", err)
			}
			if evidence.IdentityMatched || evidence.Verified || evidence.Reason == "" {
				t.Fatalf("an incomplete target reported evidence: %+v", evidence)
			}
		})
	}
}

// TestVerifyEpisodeSegmentTargetAcceptsTheExactLine pins the positive half: the
// same line, now healthy, matches identity *and* verifies media.
func TestVerifyEpisodeSegmentTargetAcceptsTheExactLine(t *testing.T) {
	fixture, site, cfg := twoLineVod(t, 9205)
	target := targetFor(t, cfg, 9205, "主线")

	// Make the failing line healthy again.
	site.deadPlaylistPaths = nil
	evidence, err := fixture.server.VerifyEpisodeSegmentTarget(context.Background(), cfg, target)
	if err != nil {
		t.Fatalf("VerifyEpisodeSegmentTarget: %v", err)
	}
	if !evidence.IdentityMatched || !evidence.Verified || !evidence.Sampled {
		t.Fatalf("the recovered exact line was not accepted: %+v", evidence)
	}
	if evidence.Line != "主线" {
		t.Errorf("evidence line = %q, want 主线", evidence.Line)
	}
}

// TestVerifyEpisodeSegmentTargetIsEpisodeScoped pins §2 at the re-check level: the
// same line with only a *different* episode healthy must not verify this episode,
// because the episode is located inside that line.
func TestVerifyEpisodeSegmentTargetIsEpisodeScoped(t *testing.T) {
	const vodID = 9206
	site := &fakeSite{
		key: "site",
		items: []fakeItem{{
			vodID: vodID, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线"},
			lines: map[string][]fakeEpisode{"主线": {
				{name: "第01集", path: fmt.Sprintf("/cdn/site/%d/e1/e.m3u8", vodID)},
				{name: "第02集", path: fmt.Sprintf("/cdn/site/%d/e2/e.m3u8", vodID)},
			}},
		}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()
	cfg := fixture.sites.cmsConfig(site.key)

	// Only E02 is broken: E01 stays healthy.
	site.jpegSegmentPaths = map[string]struct{}{fmt.Sprintf("/cdn/site/%d/e2/seg.ts", vodID): {}}

	good := SegmentTarget{VodID: vodID, Season: 1, Episode: 1, Endpoint: cms.EndpointToken(cms.Endpoint{API: cfg.API}), Line: "主线"}
	evidence, err := fixture.server.VerifyEpisodeSegmentTarget(context.Background(), cfg, good)
	if err != nil {
		t.Fatalf("VerifyEpisodeSegmentTarget(E01): %v", err)
	}
	if !evidence.IdentityMatched || !evidence.Verified {
		t.Fatalf("E01 is healthy and must verify: %+v", evidence)
	}

	bad := good
	bad.Episode = 2
	evidence, err = fixture.server.VerifyEpisodeSegmentTarget(context.Background(), cfg, bad)
	if err != nil {
		t.Fatalf("VerifyEpisodeSegmentTarget(E02): %v", err)
	}
	if !evidence.IdentityMatched {
		t.Fatalf("E02's line was not matched: %+v", evidence)
	}
	if evidence.Verified {
		t.Fatalf("E02's JPEG segment was reported verified: %+v", evidence)
	}
}

// duplicateNameVod builds one vod whose detail carries two lines with the *same*
// name: position 0 is healthy, position 1 is the broken one (its playlist path is
// listed in dead). This is the shape `cms.ParseLines` keeps and the one a name
// alone cannot identify.
func duplicateNameVod(t *testing.T, vodID int64, name string, healthyFirst bool) (*stableFixture, *fakeSite, cms.Config) {
	t.Helper()
	healthy := []fakeEpisode{{name: "第01集", path: fmt.Sprintf("/cdn/site/%d/healthy/e.m3u8", vodID)}}
	broken := []fakeEpisode{{name: "第01集", path: fmt.Sprintf("/cdn/site/%d/broken/e.m3u8", vodID)}}
	first, second := healthy, broken
	if !healthyFirst {
		first, second = broken, healthy
	}
	site := &fakeSite{
		key: "site",
		items: []fakeItem{{
			vodID: vodID, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder:    []string{name, name},
			lines:        map[string][]fakeEpisode{name: first},
			lineVariants: map[int][]fakeEpisode{1: second},
		}},
	}
	site.deadPlaylistPaths = map[string]struct{}{
		fmt.Sprintf("/cdn/site/%d/broken/e.m3u8", vodID): {},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()
	return fixture, site, fixture.sites.cmsConfig(site.key)
}

// TestVerifyEpisodeSegmentTargetRefusesDuplicateLineNames is the §3 counterexample:
// a vod with a healthy "主线" first and a broken "主线" second. Picking the first
// same-named line would close the item on the healthy one, so the re-check must
// refuse the name entirely.
func TestVerifyEpisodeSegmentTargetRefusesDuplicateLineNames(t *testing.T) {
	for name, healthyFirst := range map[string]bool{"healthy first": true, "broken first": false} {
		t.Run(name, func(t *testing.T) {
			fixture, _, cfg := duplicateNameVod(t, 9301, "主线", healthyFirst)
			target := SegmentTarget{
				VodID: 9301, Season: 1, Episode: 1,
				Endpoint: cms.EndpointToken(cms.Endpoint{API: cfg.API}), Line: "主线",
			}
			evidence, err := fixture.server.VerifyEpisodeSegmentTarget(context.Background(), cfg, target)
			if err != nil {
				t.Fatalf("VerifyEpisodeSegmentTarget: %v", err)
			}
			if evidence.IdentityMatched || evidence.Verified {
				t.Fatalf("a duplicated line name was treated as an identity: %+v", evidence)
			}
			if !strings.Contains(evidence.Reason, "lines named") {
				t.Errorf("reason = %q, want it to name the duplicate", evidence.Reason)
			}
		})
	}
}

// TestVerifyEpisodeSegmentTargetFoldsCaseLikeTheKey pins the consistency rule: the
// recovery key folds case, so "A" and "a" are the *same* name and must not be used
// as an identity either. One of them being healthy must not verify the other.
func TestVerifyEpisodeSegmentTargetFoldsCaseLikeTheKey(t *testing.T) {
	const vodID = 9302
	site := &fakeSite{
		key: "site",
		items: []fakeItem{{
			vodID: vodID, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"Quantum", "quantum"},
			lines: map[string][]fakeEpisode{
				"Quantum": {{name: "第01集", path: fmt.Sprintf("/cdn/site/%d/healthy/e.m3u8", vodID)}},
			},
			lineVariants: map[int][]fakeEpisode{
				1: {{name: "第01集", path: fmt.Sprintf("/cdn/site/%d/broken/e.m3u8", vodID)}},
			},
		}},
	}
	site.deadPlaylistPaths = map[string]struct{}{
		fmt.Sprintf("/cdn/site/%d/broken/e.m3u8", vodID): {},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()
	cfg := fixture.sites.cmsConfig(site.key)

	for _, line := range []string{"Quantum", "quantum", "QUANTUM"} {
		target := SegmentTarget{
			VodID: vodID, Season: 1, Episode: 1,
			Endpoint: cms.EndpointToken(cms.Endpoint{API: cfg.API}), Line: line,
		}
		evidence, err := fixture.server.VerifyEpisodeSegmentTarget(context.Background(), cfg, target)
		if err != nil {
			t.Fatalf("%s: VerifyEpisodeSegmentTarget: %v", line, err)
		}
		if evidence.IdentityMatched || evidence.Verified {
			t.Fatalf("%s: a case-folded duplicate name was treated as an identity: %+v", line, evidence)
		}
	}
}

// TestLocateEpisodeMarksAmbiguousLineNames: the flag travels with the candidate, so
// the failure payload can carry it to the queue.
func TestLocateEpisodeMarksAmbiguousLineNames(t *testing.T) {
	fixture, site, _ := duplicateNameVod(t, 9303, "主线", true)
	_ = fixture
	// Ask the site's detail directly through the same parser the locator uses.
	item := site.items[0]
	lines := cms.ParseLines(strings.Join(item.lineOrder, "$$$"),
		"第01集$http://x/healthy/e.m3u8$$$第01集$http://x/broken/e.m3u8")
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want the two duplicate entries", len(lines))
	}
	if foldLineName(lines[0].Name) != foldLineName(lines[1].Name) {
		t.Fatalf("names do not fold equal: %q %q", lines[0].Name, lines[1].Name)
	}
	// The locator marks both candidates ambiguous (one per line).
	entries, failures := locateEpisode(site.key, &cms.Item{
		VodID: item.vodID, VodName: item.name, PlayFrom: strings.Join(item.lineOrder, "$$$"),
		PlayURL: "第01集$http://x/healthy/e.m3u8$$$第01集$http://x/broken/e.m3u8",
	}, &WorkRef{MediaType: "tv"}, cms.EpisodeTarget{Season: 1, Episode: 1}, true)
	if len(failures) != 0 {
		t.Fatalf("locate failures = %+v, want both lines located", failures)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	for _, entry := range entries {
		if !entry.LineAmbiguous {
			t.Errorf("entry %+v was not marked ambiguous", entry)
		}
	}
}

// TestSelectionReportsNoEvidenceOnCacheHit is the evidence rule: a cache hit
// re-fetches the playlist but reuses the measurements of the request that filled the
// cache, so its sample may predate the operator item it would close. The record must
// carry no sample/verified flags; a fresh selection of the same episode does.
func TestSelectionReportsNoEvidenceOnCacheHit(t *testing.T) {
	fixture, _, _ := positionFixture(t, defaultPlaybackRules(), positionScenario{
		lineName: "主线", names: []string{"第01集", "第02集"}, ep: 2,
	})
	// The line name is unique in this detail, so ambiguity is not what blocks the
	// evidence here.
	sink := &recordingSelectionSink{}
	fixture.server.Events = sink

	first := fixture.get(t, "tmdb=100&type=tv&season=1&ep=2")
	if first.Code != http.StatusOK {
		t.Fatalf("first request = %d, want 200: %s", first.Code, first.Body.String())
	}
	if len(sink.records) != 1 {
		t.Fatalf("first request reported %d selections, want 1", len(sink.records))
	}
	fresh := sink.records[0]
	if !fresh.Sampled || !fresh.Verified || !fresh.Recovers() {
		t.Fatalf("a fresh selection must carry its own evidence: %+v", fresh)
	}
	if fresh.LineAmbiguous {
		t.Fatalf("the fixture's line name is unique but the record says ambiguous")
	}

	second := fixture.get(t, "tmdb=100&type=tv&season=1&ep=2")
	if second.Code != http.StatusOK {
		t.Fatalf("second request = %d, want 200: %s", second.Code, second.Body.String())
	}
	if got := second.Header().Get("X-RK-Cache"); got != "hit" {
		t.Fatalf("second request cache = %q, want hit (fixture precondition)", got)
	}
	if len(sink.records) != 2 {
		t.Fatalf("second request reported %d selections, want 2 total", len(sink.records))
	}
	cached := sink.records[1]
	if cached.Sampled || cached.Verified || cached.Recovers() {
		t.Fatalf("a cache hit must not report a fresh sample: %+v", cached)
	}
	// The identity is still reported (it is how a *different* evidence source could
	// match), only the evidence is withheld.
	if cached.Site == "" || cached.Line == "" || cached.Endpoint == "" {
		t.Errorf("cache hit lost the line identity: %+v", cached)
	}
}

// TestSelectionReportsLineAmbiguity is its other half: the served line's
// uniqueness travels with the record, so the site item of a line that used to be
// unique is not closed by a duplicate's healthy playback.
func TestSelectionReportsLineAmbiguity(t *testing.T) {
	fixture, _, _ := duplicateNameVod(t, 9401, "主线", true) // healthy 主线 first, broken second
	sink := &recordingSelectionSink{}
	fixture.server.Events = sink

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("request = %d, want 200 from the healthy duplicate: %s", rec.Code, rec.Body.String())
	}
	if len(sink.records) != 1 {
		t.Fatalf("reported %d selections, want 1", len(sink.records))
	}
	if !sink.records[0].LineAmbiguous {
		t.Fatalf("the served line name is duplicated but the record does not say so: %+v", sink.records[0])
	}
	if !sink.records[0].Recovers() {
		// The sample itself is fine; only the identity is unusable. Keeping both facts
		// separate is what lets the consumer close a title item and keep a site item.
		t.Fatalf("the healthy duplicate sampled cleanly but the record lost the sample: %+v", sink.records[0])
	}
}

func TestSegmentTargetFollowsOnlyFirstVariantOfRecordedLine(t *testing.T) {
	fixture, site, cfg := twoLineVod(t, 9208)
	site.master = true
	site.items[0].lines["主线"][0].path = "/cdn/site/9208/master.m3u8"
	evidence, err := fixture.server.VerifyEpisodeSegmentTarget(context.Background(), cfg, targetFor(t, cfg, 9208, "主线"))
	if err != nil || !evidence.IdentityMatched || !evidence.Recovers() || fixture.sites.segmentHitsFor("/cdn/site/9208/v1/seg.ts") != 1 || site.segments.Load() != 1 {
		t.Fatalf("evidence=%+v err=%v segments=%d", evidence, err, site.segments.Load())
	}
}
