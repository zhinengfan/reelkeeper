package play

// Acceptance tests: the selection cache remembers material and
// judges it again on every click, so a line whose playlist still answers 200 but
// whose segments fail is replaced by a retained alternative instead of being
// replayed for a whole cache_ttl.
//
// Everything is hermetic: two fake CMS sites and one fake CDN, all httptest, and
// the requests follow the real path — /hls?tmdb= serves a playlist, and the
// segment URLs taken out of that playlist are requested through /seg.ts exactly as
// a player would. No test touches a real site or the registry.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

// playbackSite is one CMS site carrying 黑暗荣耀 with the usual 第NN集 names and
// one play line, so a test only has to set the CDN behaviour it cares about.
func playbackSite(key string, vodID int64) *fakeSite {
	return &fakeSite{key: key, items: []fakeItem{{
		vodID: vodID, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
		lineOrder: []string{"主线"},
		lines:     map[string][]fakeEpisode{"主线": episodeLine(16)},
	}}}
}

// twoSites returns a fixture whose fast site wins the first selection (the backup
// site is deliberately slower on segments) plus both sites.
func twoSites(t *testing.T, rules config.PlaybackRules) (*stableFixture, *fakeSite, *fakeSite) {
	t.Helper()
	fast := playbackSite("fast", 10)
	backup := playbackSite("backup", 11)
	backup.segmentDelay = 150 * time.Millisecond
	fixture := newStableFixture(t, rules, map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, fast)
	fixture.sites.addSite(t, backup)
	fixture.server.Sites = fixture.sites.siteList()
	return fixture, fast, backup
}

// servedSegment returns the first segment URL of a playlist the endpoint served.
func servedSegment(t *testing.T, body string) string {
	t.Helper()
	lines := segmentLines(body)
	if len(lines) == 0 {
		t.Fatalf("served playlist has no segment line:\n%s", body)
	}
	return lines[0]
}

// segmentUpstreams returns the upstream URL every served segment line proxies.
// The rewritten lines hold it percent-encoded in u=, so a raw substring check on
// the playlist body would miss it.
func segmentUpstreams(t *testing.T, body string) []string {
	t.Helper()
	var out []string
	for _, line := range segmentLines(body) {
		out = append(out, queryOf(t, line).Get("u"))
	}
	return out
}

// hitSegment requests one of our own /seg.ts URLs as a player would, and returns
// the response together with the line identity the URL carries.
func hitSegment(t *testing.T, fixture *stableFixture, segmentURL string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	parsed, err := url.Parse(segmentURL)
	if err != nil {
		t.Fatalf("parse segment URL %q: %v", segmentURL, err)
	}
	req := httptest.NewRequest(http.MethodGet, "/seg.ts?"+parsed.RawQuery, nil)
	rec := httptest.NewRecorder()
	fixture.handler.ServeHTTP(rec, req)
	return rec, parsed.Query().Get("ln")
}

// endpointTokenForSite returns the credential-free endpoint id of a fake site's
// single configured endpoint — the value its rewritten URLs carry as e= and the
// suffix of its failure-memory key.
func endpointTokenForSite(t *testing.T, fixture *stableFixture, site string) string {
	t.Helper()
	endpoints := fixture.sites.cmsConfig(site).EndpointList()
	if len(endpoints) == 0 {
		t.Fatalf("site %q has no configured endpoint", site)
	}
	token := cms.EndpointToken(endpoints[0])
	if token == "" {
		t.Fatalf("site %q endpoint token is empty", site)
	}
	return token
}

// memoryKeyOf returns the endpoint-scoped failure-memory key carried by one of our
// own /seg.ts URLs (ln= plus e=).
func memoryKeyOf(t *testing.T, segmentURL string) string {
	t.Helper()
	parsed, err := url.Parse(segmentURL)
	if err != nil {
		t.Fatalf("parse segment URL %q: %v", segmentURL, err)
	}
	query := parsed.Query()
	return scopedLineKey(query.Get("ln"), query.Get("e"))
}

// cdnHits counts every playlist and segment fetch the fake CDN answered.
func cdnHits(sites ...*fakeSite) int64 {
	var total int64
	for _, site := range sites {
		total += site.playlists.Load() + site.segments.Load()
	}
	return total
}

// TestCacheHitSwitchesLineWhenThePlaylistStillAnswersButSegmentsFail is the
// headline rule: a playlist that is still 200 must not keep the line alive.
//
//	click 1  → the faster site plays
//	/seg.ts  → its CDN answers 500 for the segment (playlist untouched)
//	click 2  → the retained alternative is served, still without a new search
//	click 3  → stays on the alternative, and still no search
func TestCacheHitSwitchesLineWhenThePlaylistStillAnswersButSegmentsFail(t *testing.T) {
	fixture, fast, backup := twoSites(t, defaultPlaybackRules())

	first := fixture.get(t, "tmdb=100&type=tv&season=1&ep=3")
	if first.Code != http.StatusOK {
		t.Fatalf("first request = %d, want 200: %s", first.Code, first.Body.String())
	}
	if got := first.Header().Get("X-RK-Selected"); !strings.HasPrefix(got, "fast|") {
		t.Fatalf("first selection = %q, want the faster site", got)
	}
	segmentURL := servedSegment(t, first.Body.String())
	if got := strings.Join(segmentUpstreams(t, first.Body.String()), " "); !strings.Contains(got, "/cdn/fast/10/") {
		t.Fatalf("first segment upstreams %q do not belong to the fast site", got)
	}
	searches := fast.searchCalls() + backup.searchCalls()
	cdn := cdnHits(fast, backup)

	// The CDN starts refusing segments; the playlist keeps answering 200, which is
	// exactly the case a playlist-only cache check cannot see.
	fast.segmentStatus = http.StatusInternalServerError
	segRec, lineIdentity := hitSegment(t, fixture, segmentURL)
	if segRec.Code != http.StatusBadGateway {
		t.Fatalf("segment status = %d, want 502: %s", segRec.Code, segRec.Body.String())
	}
	if lineIdentity == "" {
		t.Fatal("segment URL carries no line identity (ln=)")
	}
	if got := fixture.server.cache.failures(memoryKeyOf(t, segmentURL)); got == 0 {
		t.Fatalf("real segment failure for %q was not recorded", lineIdentity)
	}

	second := fixture.get(t, "tmdb=100&type=tv&season=1&ep=3")
	if second.Code != http.StatusOK {
		t.Fatalf("second request = %d, want 200: %s", second.Code, second.Body.String())
	}
	if got := second.Header().Get("X-RK-Selected"); !strings.HasPrefix(got, "backup|") {
		t.Errorf("second selection = %q, want the retained alternative after the real segment failure", got)
	}
	if got := second.Header().Get("X-RK-Cache"); got != "hit" {
		t.Errorf("second request cache = %q, want hit (the alternative was retained, not re-searched)", got)
	}
	if got := fast.searchCalls() + backup.searchCalls(); got != searches {
		t.Errorf("searches = %d, want %d: switching to the retained line must not re-search every site", got, searches)
	}
	if got := cdnHits(fast, backup); got <= cdn {
		t.Errorf("CDN fetches = %d, want a cache hit to re-verify a playlist (was %d)", got, cdn)
	}
	if got := strings.Join(segmentUpstreams(t, second.Body.String()), " "); !strings.Contains(got, "/cdn/backup/11/") {
		t.Errorf("served playlist is not the alternative's (upstreams %q):\n%s", got, second.Body.String())
	}
	if log := fixture.logs.String(); !strings.Contains(log, "recent playback failures") {
		t.Errorf("selection log does not say why the cached line was skipped:\n%s", log)
	}

	third := fixture.get(t, "tmdb=100&type=tv&season=1&ep=3")
	if third.Code != http.StatusOK {
		t.Fatalf("third request = %d, want 200: %s", third.Code, third.Body.String())
	}
	if got := third.Header().Get("X-RK-Selected"); !strings.HasPrefix(got, "backup|") {
		t.Errorf("third selection = %q, want the backup to stay while the fast line is known bad", got)
	}
	if got := third.Header().Get("X-RK-Cache"); got != "hit" {
		t.Errorf("third request cache = %q, want hit", got)
	}
	if got := fast.searchCalls() + backup.searchCalls(); got != searches {
		t.Errorf("searches after three clicks = %d, want %d", got, searches)
	}
}

// TestSegmentSuccessRestoresAKnownBadLine covers a real rule — a success
// corrects failure memory: a segment that succeeds clears the failure
// memory, and the next click — still a cache hit — goes back to the faster line
// without waiting for failure_ttl.
func TestSegmentSuccessRestoresAKnownBadLine(t *testing.T) {
	fixture, fast, _ := twoSites(t, defaultPlaybackRules())

	first := fixture.get(t, "tmdb=100&type=tv&season=1&ep=3")
	if first.Code != http.StatusOK {
		t.Fatalf("first request = %d, want 200: %s", first.Code, first.Body.String())
	}
	segmentURL := servedSegment(t, first.Body.String())

	fast.segmentStatus = http.StatusInternalServerError
	segRec, lineIdentity := hitSegment(t, fixture, segmentURL)
	if segRec.Code != http.StatusBadGateway {
		t.Fatalf("failing segment status = %d, want 502", segRec.Code)
	}
	if got := fixture.server.cache.failures(memoryKeyOf(t, segmentURL)); got == 0 {
		t.Fatalf("segment failure for %q was not recorded", lineIdentity)
	}

	second := fixture.get(t, "tmdb=100&type=tv&season=1&ep=3")
	if got := second.Header().Get("X-RK-Selected"); !strings.HasPrefix(got, "backup|") {
		t.Fatalf("second selection = %q, want the backup while the fast line is known bad", got)
	}

	// The CDN recovers and a real playback segment really arrives.
	fast.segmentStatus = http.StatusOK
	okRec, _ := hitSegment(t, fixture, segmentURL)
	if okRec.Code != http.StatusOK {
		t.Fatalf("recovered segment status = %d, want 200: %s", okRec.Code, okRec.Body.String())
	}
	if state := fixture.server.cache.state(memoryKeyOf(t, segmentURL)); state.Failures != 0 {
		t.Fatalf("failure memory after a real success = %+v, want cleared", state)
	}

	third := fixture.get(t, "tmdb=100&type=tv&season=1&ep=3")
	if got := third.Header().Get("X-RK-Selected"); !strings.HasPrefix(got, "fast|") {
		t.Errorf("third selection = %q, want the faster line after the success corrected the memory", got)
	}
	if got := third.Header().Get("X-RK-Cache"); got != "hit" {
		t.Errorf("third request cache = %q, want hit", got)
	}
}

// TestKnownBadLineRecoversAfterFailureTTL covers expiry and recovery: the memory is not a
// permanent ban. Once failure_ttl (and cache_ttl) pass, the faster line is chosen
// again by a fresh selection.
func TestKnownBadLineRecoversAfterFailureTTL(t *testing.T) {
	fixture, fast, _ := twoSites(t, defaultPlaybackRules())

	first := fixture.get(t, "tmdb=100&type=tv&season=1&ep=4")
	if first.Code != http.StatusOK {
		t.Fatalf("first request = %d, want 200: %s", first.Code, first.Body.String())
	}
	segmentURL := servedSegment(t, first.Body.String())

	fast.segmentStatus = http.StatusInternalServerError
	if segRec, _ := hitSegment(t, fixture, segmentURL); segRec.Code != http.StatusBadGateway {
		t.Fatalf("failing segment status = %d, want 502", segRec.Code)
	}
	if second := fixture.get(t, "tmdb=100&type=tv&season=1&ep=4"); !strings.HasPrefix(second.Header().Get("X-RK-Selected"), "backup|") {
		t.Fatalf("second selection = %q, want the backup", second.Header().Get("X-RK-Selected"))
	}

	// Both memories expire: the injected clock jumps past failure_ttl and
	// cache_ttl, and the fast line's segments work again.
	fixture.server.cache.mu.Lock()
	fixture.server.cache.now = func() time.Time { return time.Now().Add(10 * time.Minute) }
	fixture.server.cache.mu.Unlock()
	fast.segmentStatus = http.StatusOK

	third := fixture.get(t, "tmdb=100&type=tv&season=1&ep=4")
	if third.Code != http.StatusOK {
		t.Fatalf("third request = %d, want 200: %s", third.Code, third.Body.String())
	}
	if got := third.Header().Get("X-RK-Selected"); !strings.HasPrefix(got, "fast|") {
		t.Errorf("third selection = %q, want the faster line once both TTLs expired", got)
	}
	if got := third.Header().Get("X-RK-Cache"); got != "miss" {
		t.Errorf("third request cache = %q, want miss after cache_ttl", got)
	}
}

// TestCanceledSegmentFetchIsNotRecordedAsALineFailure covers "unsampled and
// user-cancel are distinguishable" on the segment path: a player that hangs up is
// not a line fault, while the same kind of request failing upstream is.
//
// The two halves use separate fixtures with their CDN behaviour fixed at
// construction time: a canceled request leaves an in-flight handler behind, and
// mutating the fake CDN while that handler is still running would be a data race in
// the test itself.
func TestCanceledSegmentFetchIsNotRecordedAsALineFailure(t *testing.T) {
	// Half 1: the CDN is slow (but healthy) and the player hangs up.
	slowResponse := playbackSite("slow", 20)
	slowResponse.segmentDelay = 400 * time.Millisecond
	canceled := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	canceled.sites.addSite(t, slowResponse)
	canceled.server.Sites = canceled.sites.siteList()

	first := canceled.get(t, "tmdb=100&type=tv&season=1&ep=2")
	if first.Code != http.StatusOK {
		t.Fatalf("first request = %d, want 200: %s", first.Code, first.Body.String())
	}
	segmentURL := servedSegment(t, first.Body.String())
	parsed, err := url.Parse(segmentURL)
	if err != nil {
		t.Fatalf("parse segment URL %q: %v", segmentURL, err)
	}
	lineIdentity := parsed.Query().Get("ln")
	if lineIdentity == "" {
		t.Fatal("segment URL carries no line identity (ln=)")
	}

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/seg.ts?"+parsed.RawQuery, nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	canceled.handler.ServeHTTP(rec, req)
	cancel()
	if rec.Code == http.StatusOK {
		t.Fatalf("canceled segment request answered 200, want a failure status")
	}
	if state := canceled.server.cache.state(memoryKeyOf(t, segmentURL)); state.Failures != 0 {
		t.Errorf("canceled segment fetch recorded %d failures, want 0", state.Failures)
	}
	if log := canceled.logs.String(); !strings.Contains(log, "playback.segment_canceled") {
		t.Errorf("log does not report the canceled segment fetch:\n%s", log)
	}

	// Half 2: the same request shape against a CDN that really fails is remembered.
	broken := playbackSite("broken", 21)
	broken.segmentStatus = http.StatusInternalServerError
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, broken)
	fixture.server.Sites = fixture.sites.siteList()

	first = fixture.get(t, "tmdb=100&type=tv&season=1&ep=2")
	if first.Code != http.StatusOK {
		t.Fatalf("broken-site request = %d, want 200 (a failed sample does not disqualify the playlist): %s",
			first.Code, first.Body.String())
	}
	brokenSegment := servedSegment(t, first.Body.String())
	segRec, brokenIdentity := hitSegment(t, fixture, brokenSegment)
	if segRec.Code != http.StatusBadGateway {
		t.Fatalf("failing segment status = %d, want 502", segRec.Code)
	}
	if state := fixture.server.cache.state(memoryKeyOf(t, brokenSegment)); state.Failures == 0 {
		t.Errorf("real segment failure for %q was not recorded", brokenIdentity)
	}
}

// TestCacheHitGivesUpWhenEveryRememberedLineFailed pins the fallback: when no
// remembered line passes the availability judgement, the entry is dropped and a
// fresh selection runs with the same judgement (the only candidate is still
// served, and the reason is reported).
func TestCacheHitGivesUpWhenEveryRememberedLineFailed(t *testing.T) {
	site := playbackSite("only", 30)
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	first := fixture.get(t, "tmdb=100&type=tv&season=1&ep=3")
	if first.Code != http.StatusOK {
		t.Fatalf("first request = %d, want 200: %s", first.Code, first.Body.String())
	}
	segmentURL := servedSegment(t, first.Body.String())

	site.segmentStatus = http.StatusInternalServerError
	if segRec, _ := hitSegment(t, fixture, segmentURL); segRec.Code != http.StatusBadGateway {
		t.Fatalf("failing segment status = %d, want 502", segRec.Code)
	}

	second := fixture.get(t, "tmdb=100&type=tv&season=1&ep=3")
	if second.Code != http.StatusOK {
		t.Fatalf("second request = %d, want 200 (the only candidate is still served): %s",
			second.Code, second.Body.String())
	}
	if got := second.Header().Get("X-RK-Cache"); got != "miss" {
		t.Errorf("second request cache = %q, want miss: every remembered line was known bad", got)
	}
	// U3 deliberately reuses the positive CMS search for 30s; the selection
	// cache miss above is the proof that re-selection still ran.
	if got := second.Header().Get("X-RK-Selected"); !strings.HasPrefix(got, "only|") {
		t.Errorf("second selection = %q, want the only line", got)
	}
}

// TestCacheKeepsTheEvidenceLevel is the cache-state half of the rework: the entry
// must remember *how strong* the evidence was, so a later hit scores the line the
// same way a fresh selection would (a recognized container outranks a speed-only
// measurement, and a container nobody recognized stays "unproven").
func TestCacheKeepsTheEvidenceLevel(t *testing.T) {
	verified := playbackSite("v", 80)
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, verified)
	fixture.server.Sites = fixture.sites.siteList()
	if rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=6"); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	key := stableCacheKey(&playAttempt{tmdbID: 100, mediaType: "tv", season: 1, episode: 6}, fixture.server.startupConfig())
	entry, ok := fixture.server.cache.get(key)
	if !ok || len(entry.Lines) == 0 {
		t.Fatalf("cache entry missing after a successful selection")
	}
	if !entry.Lines[0].Sampled || !entry.Lines[0].Verified {
		t.Errorf("cached evidence = sampled=%t verified=%t, want true/true for a TS sample",
			entry.Lines[0].Sampled, entry.Lines[0].Verified)
	}

	// An unrecognized container is remembered as sampled-but-unverified (if it was
	// measured at all) and never as verified.
	unknown := playbackSite("u", 81)
	unknown.unknownSegment = make([]byte, 8192)
	for i := range unknown.unknownSegment {
		unknown.unknownSegment[i] = byte(0x5A ^ (i * 11))
	}
	second := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	second.sites.addSite(t, unknown)
	second.server.Sites = second.sites.siteList()
	if rec := second.get(t, "tmdb=100&type=tv&season=1&ep=6"); rec.Code != http.StatusOK {
		t.Fatalf("unknown-body status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	key = stableCacheKey(&playAttempt{tmdbID: 100, mediaType: "tv", season: 1, episode: 6}, second.server.startupConfig())
	entry, ok = second.server.cache.get(key)
	if !ok || len(entry.Lines) == 0 {
		t.Fatalf("cache entry missing after serving an unrecognized body")
	}
	if entry.Lines[0].Verified {
		t.Errorf("cached evidence verified = true for an unrecognized body, want false")
	}
}
