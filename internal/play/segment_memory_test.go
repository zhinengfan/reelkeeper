package play

// A fetched 200 is not a successful segment. The proxy used to record success the moment
// the body arrived — before key lookup, decryption and content judgement: a refused JPEG
// had already cleared the line's failure record (a failing line looked healthy), and a key
// failure or garbage decryption either failed unattributed or was served as success,
// wiping the recent-failure memory. Success is now recorded only after the segment reaching
// the player is known to be a recognized media container. Key/decryption failures belonging
// to the upstream line get stable, redacted classes (key_failed / decrypt_failed); a bad
// client parameter is a 400 and never touches the health memory; unrecognizable bytes are
// still served for compatibility but prove nothing — they never clear a reliable failure
// record. Every case runs through the real /seg.ts endpoints with endpoint-issued URLs.

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// segPath builds the /seg.ts query a player sends for one upstream segment of a
// configured line: u=<upstream>, site=<site>, ln=<site|vod|line|episode>.
func segPath(t *testing.T, fixture *stableFixture, site string, vodID int64, episode string, extra ...string) string {
	t.Helper()
	vod := strconv.FormatInt(vodID, 10)
	upstream := fixture.sites.server.URL + "/cdn/" + site + "/" + vod + "/" + url.PathEscape(episode) + "/seg.ts"
	query := "u=" + url.QueryEscape(upstream) + "&site=" + url.QueryEscape(site) +
		"&ln=" + url.QueryEscape(lineIdentityOf(site, vodID, episode)) +
		"&e=" + url.QueryEscape(endpointTokenForSite(t, fixture, site))
	for _, part := range extra {
		query += "&" + part
	}
	return "/seg.ts?" + query
}

// seedFailures gives one line a recent failure record, as real playback would:
// the record is scoped to the CMS endpoint that produced it.
func seedFailures(t *testing.T, fixture *stableFixture, lineIdentity string, count int) {
	t.Helper()
	memoryKey := memoryKeyFor(t, fixture, lineIdentity)
	for i := 0; i < count; i++ {
		fixture.server.cache.noteFailure(memoryKey, failClassSampleFailed)
	}
}

// memoryKeyFor is the endpoint-scoped failure-memory key the proxy uses for this
// fake site's line identity.
func memoryKeyFor(t *testing.T, fixture *stableFixture, lineIdentity string) string {
	t.Helper()
	site := strings.SplitN(lineIdentity, "|", 2)[0]
	return scopedLineKey(lineIdentity, endpointTokenForSite(t, fixture, site))
}

// lineIdentityOf is the line key the endpoint expects in ln=.
func lineIdentityOf(site string, vodID int64, episode string) string {
	return site + "|" + strconv.FormatInt(vodID, 10) + "|主线|" + episode
}

// segmentFixture is one site that can serve a real TS segment, plus the handler.
func segmentFixture(t *testing.T) (*stableFixture, *fakeSite) {
	t.Helper()
	site := playbackSite("site", 70)
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()
	return fixture, site
}

// TestSegmentSuccessIsRecordedOnlyAfterValidation covers the four outcomes of one
// segment request against the failure memory: verified media clears it, proven
// non-media increments it, unrecognized bytes leave it alone, and a canceled or
// client-broken request never touches it.
func TestSegmentSuccessIsRecordedOnlyAfterValidation(t *testing.T) {
	const episode = "第03集"
	const vodID = 70
	lineIdentity := lineIdentityOf("site", vodID, episode)

	t.Run("verified media clears the record", func(t *testing.T) {
		fixture, _ := segmentFixture(t)
		seedFailures(t, fixture, lineIdentity, 2)
		rec, ln := hitSegment(t, fixture, segPath(t, fixture, "site", vodID, episode))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
		}
		if ln != lineIdentity {
			t.Fatalf("line identity = %q, want %q", ln, lineIdentity)
		}
		if state := fixture.server.cache.state(memoryKeyFor(t, fixture, lineIdentity)); state.Failures != 0 {
			t.Errorf("failures = %d, want 0: a verified media segment clears the record", state.Failures)
		}
	})

	t.Run("proven non-media increments instead of resetting", func(t *testing.T) {
		fixture, site := segmentFixture(t)
		seedFailures(t, fixture, lineIdentity, 2)
		site.segmentJPEG = true
		rec, _ := hitSegment(t, fixture, segPath(t, fixture, "site", vodID, episode))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502 for a JPEG body: %s", rec.Code, rec.Body.String())
		}
		if state := fixture.server.cache.state(memoryKeyFor(t, fixture, lineIdentity)); state.Failures != 3 {
			t.Errorf("failures = %d, want 3: a JPEG body must not wipe the record before it is refused",
				state.Failures)
		}
		if log := fixture.logs.String(); !strings.Contains(log, failClassNotMedia) {
			t.Errorf("log does not record the %s class:\n%s", failClassNotMedia, log)
		}
	})

	t.Run("unrecognized bytes are served but prove nothing", func(t *testing.T) {
		fixture, site := segmentFixture(t)
		seedFailures(t, fixture, lineIdentity, 2)
		site.unknownSegment = make([]byte, 8192) // stale ciphertext or an unknown format
		for i := range site.unknownSegment {
			site.unknownSegment[i] = byte(0xA5 ^ (i * 7))
		}
		rec, _ := hitSegment(t, fixture, segPath(t, fixture, "site", vodID, episode))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (compatibility: unknown bodies are passed through): %s",
				rec.Code, rec.Body.String())
		}
		if state := fixture.server.cache.state(memoryKeyFor(t, fixture, lineIdentity)); state.Failures != 2 {
			t.Errorf("failures = %d, want 2: an unrecognized body must not clear a reliable record",
				state.Failures)
		}
	})

	t.Run("bad client parameters never touch health", func(t *testing.T) {
		fixture, _ := segmentFixture(t)
		seedFailures(t, fixture, lineIdentity, 1)

		rec, _ := hitSegment(t, fixture, segPath(t, fixture, "site", vodID, episode,
			"k="+url.QueryEscape("/relative/key")))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("relative key URL = %d, want 400: %s", rec.Code, rec.Body.String())
		}
		rec, _ = hitSegment(t, fixture, segPath(t, fixture, "site", vodID, episode,
			"k="+url.QueryEscape(fixture.sites.server.URL+"/cdn/keys/k.key"), "iv=zz"))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad IV = %d, want 400: %s", rec.Code, rec.Body.String())
		}
		if state := fixture.server.cache.state(memoryKeyFor(t, fixture, lineIdentity)); state.Failures != 1 {
			t.Errorf("failures = %d, want 1: client mistakes must not change the line's health",
				state.Failures)
		}
	})
}

// TestSegmentKeyFailureIsAttributedToTheLine covers the upstream half of gap 1: a key
// that cannot be fetched, and a key that cannot decrypt, are failures of this line —
// recorded with stable classes and without wiping the older record.
func TestSegmentKeyFailureIsAttributedToTheLine(t *testing.T) {
	const episode = "第02集"
	const vodID = 70
	lineIdentity := lineIdentityOf("site", vodID, episode)

	t.Run("key fetch failure", func(t *testing.T) {
		fixture, _ := segmentFixture(t)
		seedFailures(t, fixture, lineIdentity, 1)
		// /cdn/keys/k.key does not resolve to a site CDN path, so the fake answers 404.
		rec, _ := hitSegment(t, fixture, segPath(t, fixture, "site", vodID, episode,
			"k="+url.QueryEscape(fixture.sites.server.URL+"/cdn/keys/k.key")))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502: %s", rec.Code, rec.Body.String())
		}
		state := fixture.server.cache.state(memoryKeyFor(t, fixture, lineIdentity))
		if state.Failures != 2 {
			t.Errorf("failures = %d, want 2 (the key host belongs to this line)", state.Failures)
		}
		if state.LastClass != failClassKeyFailed {
			t.Errorf("class = %q, want %q", state.LastClass, failClassKeyFailed)
		}
		if log := fixture.logs.String(); !strings.Contains(log, failClassKeyFailed) {
			t.Errorf("log does not record %s:\n%s", failClassKeyFailed, log)
		}
	})

	t.Run("decryption failure", func(t *testing.T) {
		fixture, _ := segmentFixture(t)
		seedFailures(t, fixture, lineIdentity, 1)
		keyURL := fixture.sites.server.URL + "/cdn/site/70/k.key"
		// A key source that answers with something that is not an AES-128 key. The
		// response is reached through the key cache, so decryption is what fails.
		if _, err := fixture.server.Keys.Get(context.Background(), keyURL, fixture.sites.server.URL+"/",
			func(context.Context) ([]byte, error) { return []byte("short"), nil }); err != nil {
			t.Fatalf("seed key cache: %v", err)
		}
		rec, _ := hitSegment(t, fixture, segPath(t, fixture, "site", vodID, episode,
			"k="+url.QueryEscape(keyURL)))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502: %s", rec.Code, rec.Body.String())
		}
		state := fixture.server.cache.state(memoryKeyFor(t, fixture, lineIdentity))
		if state.Failures != 2 {
			t.Errorf("failures = %d, want 2 (a wrong key belongs to this line)", state.Failures)
		}
		if state.LastClass != failClassDecryptFailed {
			t.Errorf("class = %q, want %q", state.LastClass, failClassDecryptFailed)
		}
		if log := fixture.logs.String(); !strings.Contains(log, failClassDecryptFailed) {
			t.Errorf("log does not record %s:\n%s", failClassDecryptFailed, log)
		}
	})
}

// TestCacheHitSkipsALineThatStoppedServingMedia is the cache-hit regression for gap
// 1: a line that was verified at selection time and then started answering with JPEG
// images is demoted by the proxy, and the next click takes the retained alternative.
func TestCacheHitSkipsALineThatStoppedServingMedia(t *testing.T) {
	bad := playbackSite("bad", 71)
	slow := playbackSite("slow", 72)
	slow.segmentDelay = 150 * time.Millisecond
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, bad)
	fixture.sites.addSite(t, slow)
	fixture.server.Sites = fixture.sites.siteList()

	first := fixture.get(t, "tmdb=100&type=tv&season=1&ep=5")
	if first.Code != http.StatusOK {
		t.Fatalf("first request = %d, want 200: %s", first.Code, first.Body.String())
	}
	if got := first.Header().Get("X-RK-Selected"); !strings.HasPrefix(got, "bad|") {
		t.Fatalf("first selection = %q, want the faster site", got)
	}
	if log := fixture.logs.String(); !strings.Contains(log, `"verified":true`) {
		t.Errorf("selection log does not record verified=true for the TS sample:\n%s", log)
	}
	segmentURL := servedSegment(t, first.Body.String())

	// The CDN starts answering with JPEG images for the same segment URL.
	bad.segmentJPEG = true
	segRec, lineIdentity := hitSegment(t, fixture, segmentURL)
	if segRec.Code != http.StatusBadGateway {
		t.Fatalf("segment status = %d, want 502: %s", segRec.Code, segRec.Body.String())
	}
	if state := fixture.server.cache.state(memoryKeyFor(t, fixture, lineIdentity)); state.Failures == 0 {
		t.Fatalf("proven non-media was not recorded as a failure for %q", lineIdentity)
	}

	searches := bad.searchCalls() + slow.searchCalls()
	second := fixture.get(t, "tmdb=100&type=tv&season=1&ep=5")
	if second.Code != http.StatusOK {
		t.Fatalf("second request = %d, want 200: %s", second.Code, second.Body.String())
	}
	if got := second.Header().Get("X-RK-Selected"); !strings.HasPrefix(got, "slow|") {
		t.Errorf("second selection = %q, want the retained alternative", got)
	}
	if got := second.Header().Get("X-RK-Cache"); got != "hit" {
		t.Errorf("second cache = %q, want hit", got)
	}
	if got := bad.searchCalls() + slow.searchCalls(); got != searches {
		t.Errorf("searches = %d, want %d (no re-search)", got, searches)
	}
}
