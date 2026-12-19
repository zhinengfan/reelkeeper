package cms

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// healthClock replaces the endpoint-health clock so cooldown expiry is testable
// without sleeping. Every test that touches cooldown calls freezeHealthClock,
// which also drops observations left by earlier tests.
type healthClock struct {
	mu      sync.Mutex
	current time.Time
}

func (c *healthClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

func (c *healthClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.current = c.current.Add(d)
}

func freezeHealthClock(t *testing.T) *healthClock {
	t.Helper()
	clock := &healthClock{current: time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)}

	resetHealth := func(now func() time.Time) {
		endpointHealth.mu.Lock()
		defer endpointHealth.mu.Unlock()
		endpointHealth.now = now
		endpointHealth.sites = make(map[string]map[string]*endpointState)
		endpointHealth.egress = make(map[string]*egressState)
		endpointHealth.revokedIDs = make(map[idSpaceKey]struct{})
	}
	resetHealth(clock.now)
	t.Cleanup(func() { resetHealth(time.Now) })
	return clock
}

// closeServer starts an httptest server, closes it immediately, and returns its
// URL. Requests to it fail with connection refused: the stand-in for a blocked
// endpoint whose host resolves but cannot be reached.
func closeServer(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	return url
}

// endpointTestServer is one fake CMS endpoint that records headers and can
// change its answer mid-test.
type endpointTestServer struct {
	*httptest.Server
	hits atomic.Int64

	mu       sync.Mutex
	status   int
	body     string
	delay    time.Duration
	answer   func(*http.Request) (int, string)
	referers []string
	queries  []string
	// wantReferer, when set, is asserted inside the handler.
	wantReferer string
	t           *testing.T
}

func newEndpointTestServer(t *testing.T, status int, body string) *endpointTestServer {
	t.Helper()
	fake := &endpointTestServer{status: status, body: body, t: t}
	fake.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.hits.Add(1)
		fake.mu.Lock()
		fake.referers = append(fake.referers, r.Header.Get("Referer"))
		fake.queries = append(fake.queries, r.URL.RawQuery)
		want := fake.wantReferer
		status, body, delay := fake.status, fake.body, fake.delay
		answer := fake.answer
		fake.mu.Unlock()
		if answer != nil {
			status, body = answer(r)
		}
		if delay > 0 {
			time.Sleep(delay)
		}
		if want != "" && r.Header.Get("Referer") != want {
			fake.t.Errorf("%s: Referer = %q, want %q", r.URL.Path, r.Header.Get("Referer"), want)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(fake.Server.Close)
	return fake
}

func (s *endpointTestServer) setAnswer(status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status, s.body = status, body
}

// setAnswerFunc installs a dynamic answer (nil restores the static status/body).
func (s *endpointTestServer) setAnswerFunc(answer func(*http.Request) (int, string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answer = answer
}

func (s *endpointTestServer) setDelay(delay time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delay = delay
}

func (s *endpointTestServer) setWantReferer(referer string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wantReferer = referer
}

func (s *endpointTestServer) recordedReferers() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.referers...)
}

func (s *endpointTestServer) recordedQueries() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.queries...)
}

const searchBody = `{"code":1,"msg":"ok","list":[{
	"vod_id": 171577,
	"vod_name": "谷雨",
	"vod_year": "2017",
	"vod_area": "韩国",
	"vod_class": "韩剧",
	"vod_remarks": "全16集",
	"vod_play_from": "mirrorhls",
	"vod_play_url": "第01集$https://cdn.example.test/1.m3u8"
}]}`

func endpoint(base, referer string, shared bool) Endpoint {
	return Endpoint{API: base + "/api.php/provide/vod/", Referer: referer, SharedID: shared}
}

// TestSingleLegacyAPIBehavesLikeOneSharedEndpoint pins backward compatibility:
// a pre-mirror sources.yaml (only api/referer) must produce exactly one endpoint
// that carries the configured Referer, shares its own ID space, and treats an
// empty search as a healthy answer rather than a failure.
func TestSingleLegacyAPIBehavesLikeOneSharedEndpoint(t *testing.T) {
	freezeHealthClock(t)

	empty := newEndpointTestServer(t, http.StatusOK, `{"code":1,"list":[]}`)
	empty.setWantReferer(testReferer)

	client := New(Config{
		Key:     "legacy",
		API:     empty.URL + "/api.php/provide/vod/",
		Referer: testReferer,
		Timeout: 5 * time.Second,
	})

	items, err := client.Search(context.Background(), "谷雨")
	if err != nil {
		t.Fatalf("Search on an empty answer: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("items = %d, want 0", len(items))
	}

	health := client.Health()
	if len(health) != 1 {
		t.Fatalf("health = %+v, want one endpoint", health)
	}
	observation := health[0]
	if !observation.SharedID {
		t.Error("the legacy api must count as sharing the site's vod_id space")
	}
	if !observation.OK || observation.Cooling || observation.Failures != 0 {
		t.Errorf("an empty search cooled the endpoint: %+v", observation)
	}
	if observation.Stage != StageSearch || observation.LastSuccessAt.IsZero() {
		t.Errorf("observation = %+v, want a recorded successful search", observation)
	}
	if got := empty.recordedReferers(); len(got) != 1 || got[0] != testReferer {
		t.Errorf("referers = %q, want the configured site domain", got)
	}
}

// TestEndpointFailoverKeepsEachEndpointsReferer covers the primary-failure path:
// endpoints are tried in order, each with its own Referer (a mirror must not be
// asked with the primary's), the item remembers the endpoint that answered, and
// both an upstream 5xx and a protocol failure cool their endpoint down with a
// machine-readable kind.
func TestEndpointFailoverKeepsEachEndpointsReferer(t *testing.T) {
	freezeHealthClock(t)

	primary := newEndpointTestServer(t, http.StatusForbidden, "<html>Just a moment...</html>")
	primary.setWantReferer("https://blocked.example.test/")
	broken := newEndpointTestServer(t, http.StatusOK, `not json`)
	broken.setWantReferer("https://broken.example.test/")
	mirror := newEndpointTestServer(t, http.StatusOK, searchBody)
	mirror.setWantReferer("https://mirror.example.test/")

	client := New(Config{
		Key: "demomirror",
		Endpoints: []Endpoint{
			endpoint(primary.URL, "https://blocked.example.test/", true),
			endpoint(broken.URL, "https://broken.example.test/", true),
			// The base carries a query parameter: it must survive failover.
			{API: mirror.URL + "/api.php/provide/vod/?apikey=abc", Referer: "https://mirror.example.test/", SharedID: true},
		},
		Timeout: 5 * time.Second,
	})

	items, err := client.Search(context.Background(), "谷雨")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1 from the mirror", len(items))
	}
	if got := items[0].Endpoint.Referer; got != "https://mirror.example.test/" {
		t.Errorf("item endpoint referer = %q, want the mirror's", got)
	}
	if queries := mirror.recordedQueries(); len(queries) == 0 || !strings.Contains(queries[len(queries)-1], "apikey=abc") {
		t.Errorf("mirror queries = %q, want the API query parameter preserved", queries)
	}

	health := client.Health()
	if got := findObservation(t, health, primary.URL); got.Kind != KindAccessDenied || !got.Cooling {
		t.Errorf("primary observation = %+v, want access_denied + cooling", got)
	}
	if got := findObservation(t, health, broken.URL); got.Kind != KindProtocol || !got.Cooling {
		t.Errorf("broken observation = %+v, want protocol + cooling", got)
	}
	if got := findObservation(t, health, mirror.URL); !got.OK || got.Cooling {
		t.Errorf("mirror observation = %+v, want healthy", got)
	}

	// Both failing endpoints are skipped inside their cooldowns.
	beforePrimary := primary.hits.Load()
	beforeBroken := broken.hits.Load()
	if _, err := client.Search(context.Background(), "谷雨"); err != nil {
		t.Fatalf("second Search: %v", err)
	}
	if primary.hits.Load() != beforePrimary {
		t.Errorf("cooling primary was called again (%d -> %d)", beforePrimary, primary.hits.Load())
	}
	if broken.hits.Load() != beforeBroken {
		t.Errorf("cooling protocol endpoint was called again (%d -> %d)", beforeBroken, broken.hits.Load())
	}
}

// findObservation returns the observation for one endpoint URL.
func findObservation(t *testing.T, observations []EndpointObservation, api string) EndpointObservation {
	t.Helper()
	for _, observation := range observations {
		if strings.HasPrefix(observation.API, api) {
			return observation
		}
	}
	t.Fatalf("no observation for %q in %+v", api, observations)
	return EndpointObservation{}
}

// TestCoolingDownReturnsFastAndRecoversThroughOneProbe proves the cooldown is a
// cooldown: while an endpoint is cooling down and not yet due, a request returns
// without any network call; at the due instant exactly one bounded recovery probe
// goes out even under concurrent requests (single flight); a successful probe
// clears the health and later requests are normal.
func TestCoolingDownReturnsFastAndRecoversThroughOneProbe(t *testing.T) {
	clock := freezeHealthClock(t)

	// A delay longer than the client timeout is a network-class failure
	// (KindTimeout, which cools) on an endpoint that can later recover, because
	// its URL never changes.
	endpointServer := newEndpointTestServer(t, http.StatusOK, searchBody)
	endpointServer.setDelay(200 * time.Millisecond)

	failing := New(Config{
		Key:     "recoverable",
		API:     endpointServer.URL + "/api.php/provide/vod/",
		Referer: testReferer,
		Timeout: 60 * time.Millisecond,
	})
	if _, err := failing.Search(context.Background(), "谷雨"); err == nil {
		t.Fatal("Search succeeded with a timed-out endpoint")
	}
	observation := failing.Health()[0]
	if !observation.Cooling || observation.Kind != KindTimeout {
		t.Fatalf("observation = %+v, want timeout + cooling", observation)
	}

	endpointServer.setDelay(0)
	hitsBefore := endpointServer.hits.Load()

	// Not due yet: no network call at all.
	started := time.Now()
	_, err := failing.Search(context.Background(), "谷雨")
	if !errors.Is(err, ErrEndpointsCoolingDown) {
		t.Fatalf("error = %v, want ErrEndpointsCoolingDown", err)
	}
	if elapsed := time.Since(started); elapsed > 100*time.Millisecond {
		t.Errorf("cooling-down return took %s, want a fast return", elapsed)
	}
	if endpointServer.hits.Load() != hitsBefore {
		t.Errorf("hits = %d -> %d, want no probe while cooling",
			hitsBefore, endpointServer.hits.Load())
	}

	// At the due instant, make the probe slow enough to observe concurrency, then
	// let exactly one request hold it while others are refused.
	clock.advance(endpointCooldownBase + time.Second)
	endpointServer.setDelay(150 * time.Millisecond)
	healthy := New(Config{
		Key:     "recoverable",
		API:     endpointServer.URL + "/api.php/provide/vod/",
		Referer: testReferer,
		Timeout: 2 * time.Second,
	})

	probeDone := make(chan error, 1)
	go func() {
		_, probeErr := healthy.Search(context.Background(), "谷雨")
		probeDone <- probeErr
	}()

	// Wait until the probe has reached the server, so the other requests see the
	// claimed slot instead of racing the claim itself.
	waitForHits(t, endpointServer, hitsBefore+1)

	const concurrent = 6
	errs := make(chan error, concurrent)
	var wg sync.WaitGroup
	for i := 0; i < concurrent; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, searchErr := healthy.Search(context.Background(), "谷雨")
			errs <- searchErr
		}()
	}
	wg.Wait()
	close(errs)

	if probeErr := <-probeDone; probeErr != nil {
		t.Fatalf("recovery probe: %v", probeErr)
	}
	if hits := endpointServer.hits.Load(); hits != hitsBefore+1 {
		t.Errorf("hits = %d, want exactly one recovery probe (was %d)", hits, hitsBefore)
	}
	inFlight := 0
	for searchErr := range errs {
		if errors.Is(searchErr, ErrRecoveryProbeInFlight) {
			inFlight++
		}
	}
	if inFlight == 0 {
		t.Error("no concurrent request was refused with ErrRecoveryProbeInFlight")
	}

	// The successful probe cleared the endpoint: a normal request works and is no
	// longer gated.
	endpointServer.setDelay(0)
	items, err := healthy.Search(context.Background(), "谷雨")
	if err != nil {
		t.Fatalf("Search after recovery: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	if observation := healthy.Health()[0]; !observation.OK || observation.Cooling || observation.Failures != 0 {
		t.Errorf("observation after recovery = %+v, want healthy and cleared", observation)
	}
}

// waitForHits blocks until the endpoint has been hit want times.
func waitForHits(t *testing.T, endpoint *endpointTestServer, want int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if endpoint.hits.Load() >= want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("endpoint hits = %d, want >= %d", endpoint.hits.Load(), want)
}

// TestDetailReplaysOnlyOnConfirmedIDSpace covers the ID boundary: an old strm
// detail request may fail over to a mirror only when shared_id was declared, and
// a declared-shared mirror that answers with another vod_id is revoked instead
// of being trusted.
func TestDetailReplaysOnlyOnConfirmedIDSpace(t *testing.T) {
	freezeHealthClock(t)

	dead := closeServer(t)
	// detailBody answers ids=171577 with a different vod_id (999): the mirror is
	// in another ID space despite its declaration.
	mismatchBody := `{"code":1,"list":[{"vod_id":999,"vod_name":"另一部作品","vod_play_from":"m3u8","vod_play_url":"第01集$https://cdn.example.test/1.m3u8"}]}`
	detailBody := `{"code":1,"list":[{"vod_id":171577,"vod_name":"谷雨","vod_play_from":"m3u8","vod_play_url":"第01集$https://cdn.example.test/1.m3u8"}]}`

	mirror := newEndpointTestServer(t, http.StatusOK, detailBody)
	mirror.setWantReferer("https://mirror.example.test/")

	// (a) Mirror is NOT declared shared: detail must not reach it.
	unconfirmed := New(Config{
		Key: "id-boundary",
		Endpoints: []Endpoint{
			endpoint(dead, "https://blocked.example.test/", true),
			endpoint(mirror.URL, "https://mirror.example.test/", false),
		},
		Timeout: 2 * time.Second,
	})
	if _, err := unconfirmed.DetailByID(context.Background(), 171577); err == nil {
		t.Fatal("DetailByID used an endpoint whose ID space is not confirmed")
	}
	if mirror.hits.Load() != 0 {
		t.Errorf("unconfirmed mirror hits = %d, want 0 (no detail replay)", mirror.hits.Load())
	}
	if obs := findObservation(t, unconfirmed.Health(), mirror.URL); obs.Stage != "" || obs.Cooling {
		t.Errorf("unconfirmed mirror observation = %+v, want untouched", obs)
	}

	// (b) A declared-shared mirror receives the replay, with its own Referer and
	// the preserved ids= parameter.
	shared := New(Config{
		Key: "id-shared",
		Endpoints: []Endpoint{
			endpoint(dead, "https://blocked.example.test/", true),
			{API: mirror.URL + "/api.php/provide/vod/?apikey=abc", Referer: "https://mirror.example.test/", SharedID: true},
		},
		Timeout: 2 * time.Second,
	})
	item, err := shared.DetailByID(context.Background(), 171577)
	if err != nil {
		t.Fatalf("DetailByID via a shared mirror: %v", err)
	}
	if item.VodID != 171577 {
		t.Errorf("item = %+v, want the requested vod_id", item)
	}
	if item.Endpoint.API == "" || item.Endpoint.Referer != "https://mirror.example.test/" {
		t.Errorf("item endpoint = %+v, want the mirror's identity", item.Endpoint)
	}
	if queries := mirror.recordedQueries(); len(queries) == 0 || !strings.Contains(queries[len(queries)-1], "ids=171577") ||
		!strings.Contains(queries[len(queries)-1], "apikey=abc") {
		t.Errorf("mirror query = %q, want ids=171577 and apikey preserved", queries)
	}
	if obs := findObservation(t, shared.Health(), mirror.URL); !obs.OK || obs.Cooling {
		t.Errorf("shared mirror observation = %+v, want healthy", obs)
	}

	// (c) A shared_id endpoint that answers with another vod_id is evidence that
	// the declared ID space does not hold: the call fails and that endpoint is
	// revoked for detail replay.
	wrong := newEndpointTestServer(t, http.StatusOK, mismatchBody)
	revoke := New(Config{
		Key: "id-mismatch",
		Endpoints: []Endpoint{
			endpoint(dead, "https://blocked.example.test/", true),
			endpoint(wrong.URL, "https://wrong.example.test/", true),
		},
		Timeout: 2 * time.Second,
	})
	_, err = revoke.DetailByID(context.Background(), 171577)
	if err == nil {
		t.Fatal("DetailByID accepted a mismatched vod_id")
	}
	if !strings.Contains(err.Error(), "site returned vod_id=999") {
		t.Errorf("error = %v, want the vod_id mismatch to be named", err)
	}
	if obs := findObservation(t, revoke.Health(), wrong.URL); !obs.IDSpaceRevoked || obs.Kind != KindIDMismatch {
		t.Errorf("mismatched mirror observation = %+v, want id_mismatch + revoked", obs)
	}
	hits := wrong.hits.Load()
	_, _ = revoke.DetailByID(context.Background(), 171577)
	if wrong.hits.Load() != hits {
		t.Errorf("revoked endpoint was used again for detail (%d -> %d)", hits, wrong.hits.Load())
	}
}

func TestIDSpaceRevocationSurvivesHealthRecordEviction(t *testing.T) {
	clock := freezeHealthClock(t)

	wrong := newEndpointTestServer(t, http.StatusOK,
		`{"code":1,"list":[{"vod_id":999,"vod_name":"另一部作品"}]}`)
	validBody := `{"code":1,"list":[{"vod_id":171577,"vod_name":"谷雨"}]}`
	servers := make([]*endpointTestServer, maxEndpointStatesPerSite)
	endpoints := []Endpoint{endpoint(wrong.URL, testReferer, true)}
	for i := range servers {
		servers[i] = newEndpointTestServer(t, http.StatusOK, validBody)
		endpoints = append(endpoints, endpoint(servers[i].URL, testReferer, true))
	}
	client := New(Config{Key: "id-revocation-eviction", Endpoints: endpoints, Timeout: 2 * time.Second})

	// The first reply disproves its declared ID space; the next configured
	// endpoint confirms the requested ID so the first call can still succeed.
	item, err := client.DetailByID(context.Background(), 171577)
	if err != nil || item == nil || item.VodID != 171577 {
		t.Fatalf("initial detail = %+v, %v; want a valid sibling result", item, err)
	}
	if !findObservation(t, client.Health(), endpoints[0].API).IDSpaceRevoked {
		t.Fatal("wrong-ID endpoint was not revoked")
	}

	// Title search is still allowed after the background soft cooldown.
	// Its success clears that cooldown and makes the observation evictable.
	clock.advance(endpointCooldownBase)
	background := New(client.cfg.ForEndpoint(endpoints[0]))
	if _, err := background.SearchTitles(context.Background(), "谷雨"); err != nil {
		t.Fatalf("background title search after soft cooldown: %v", err)
	}

	playbackConfig := client.cfg
	playbackConfig.Purpose = PurposePlayback
	playback := New(playbackConfig)
	for _, peer := range endpoints[1:] {
		clock.advance(time.Second)
		pinned := New(playback.cfg.ForEndpoint(peer))
		if _, err := pinned.SearchTitles(context.Background(), "谷雨"); err != nil {
			t.Fatalf("playback title search for %s: %v", peer.API, err)
		}
	}

	endpointHealth.mu.Lock()
	retained := endpointHealth.sites[client.site()][endpoints[0].API] != nil
	endpointHealth.mu.Unlock()
	if retained {
		t.Fatal("fixture did not evict the revoked endpoint's health record")
	}
	if playback.CanReplayID(endpoints[0]) {
		t.Fatal("health record eviction restored the endpoint's ID-space trust")
	}
	if !findObservation(t, playback.Health(), endpoints[0].API).IDSpaceRevoked {
		t.Fatal("health view lost the endpoint's revocation after its health record was evicted")
	}
	if !findObservation(t, HealthSnapshot(), endpoints[0].API).IDSpaceRevoked {
		t.Fatal("health snapshot lost the endpoint's revocation after its health record was evicted")
	}

	before := wrong.hits.Load()
	item, err = playback.DetailByID(context.Background(), 171577)
	if err != nil || item == nil || item.VodID != 171577 {
		t.Fatalf("playback detail after health eviction = %+v, %v; want a valid sibling result", item, err)
	}
	if got := wrong.hits.Load(); got != before {
		t.Fatalf("revoked endpoint received another ID request after health eviction (%d -> %d)", before, got)
	}
}

// TestDetailNotFoundIsContentNotNetworkFailure pins that a site saying "no such
// id" is a normal answer: ErrNotFound is wrapped, the endpoint is not cooled
// down, and no other endpoint is blamed.
func TestDetailNotFoundIsContentNotNetworkFailure(t *testing.T) {
	freezeHealthClock(t)

	srv := newEndpointTestServer(t, http.StatusOK, `{"code":0,"msg":"not found","list":[]}`)
	client := New(Config{
		Key:     "not-found",
		API:     srv.URL + "/api.php/provide/vod/",
		Referer: testReferer,
		Timeout: 5 * time.Second,
	})

	_, err := client.DetailByID(context.Background(), 1)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("error = %v, want ErrNotFound", err)
	}
	observation := client.Health()[0]
	if !observation.OK || observation.Cooling || observation.Failures != 0 {
		t.Errorf("observation = %+v, want a healthy endpoint after not-found", observation)
	}
}

// TestMediaFailureDoesNotCoolTheAPIEndpoint covers the independent API/CDN
// split: the API works, the media address does not, and the endpoint stays
// healthy (media health belongs to the playback layer).
func TestMediaFailureDoesNotCoolTheAPIEndpoint(t *testing.T) {
	freezeHealthClock(t)

	deadMedia := closeServer(t)
	body := fmt.Sprintf(`{"code":1,"list":[{"vod_id":1,"vod_name":"谷雨",
		"vod_play_from":"m3u8",
		"vod_play_url":"第01集$%s/1.m3u8"}]}`, deadMedia)
	api := newEndpointTestServer(t, http.StatusOK, body)

	client := New(Config{
		Key:          "api-ok-media-dead",
		API:          api.URL + "/api.php/provide/vod/",
		Referer:      testReferer,
		Timeout:      5 * time.Second,
		ProbeTimeout: 300 * time.Millisecond,
	})

	items, err := client.Search(context.Background(), "谷雨")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if _, err := client.FetchItem(context.Background(), items[0]); !errors.Is(err, ErrNoPlayableLine) {
		t.Fatalf("FetchItem error = %v, want ErrNoPlayableLine (a media failure)", err)
	}

	observation := client.Health()[0]
	if !observation.OK || observation.Cooling || observation.Failures != 0 || observation.Kind != "" {
		t.Errorf("media failure cooled the API endpoint: %+v", observation)
	}
}

// TestCanceledCallIsNotTheEndpointsFault pins that a caller cancellation stops
// the call without cooling the endpoint or trying the remaining mirrors.
func TestCanceledCallIsNotTheEndpointsFault(t *testing.T) {
	freezeHealthClock(t)

	slow := newEndpointTestServer(t, http.StatusOK, searchBody)
	mirror := newEndpointTestServer(t, http.StatusOK, searchBody)
	client := New(Config{
		Key: "canceled",
		Endpoints: []Endpoint{
			endpoint(slow.URL, "https://one.example.test/", true),
			endpoint(mirror.URL, "https://two.example.test/", true),
		},
		Timeout: 5 * time.Second,
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.Search(ctx, "谷雨"); err == nil {
		t.Fatal("Search with a canceled context succeeded")
	}
	if mirror.hits.Load() != 0 {
		t.Errorf("mirror hits = %d, want 0 after caller cancellation", mirror.hits.Load())
	}
	for _, observation := range client.Health() {
		if observation.Cooling || observation.Failures != 0 {
			t.Errorf("cancellation cooled %s: %+v", observation.API, observation)
		}
	}
}

// TestProbeFromUsesTheEndpointsReferer pins that media probing follows the
// endpoint identity instead of the primary's Referer.
func TestProbeFromUsesTheEndpointsReferer(t *testing.T) {
	const playlist = "#EXTM3U\n#EXTINF:2.0,\nseg.ts\n#EXT-X-ENDLIST\n"

	var got []string
	var mu sync.Mutex
	media := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Header.Get("Referer"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = w.Write([]byte(playlist))
	}))
	t.Cleanup(media.Close)

	client := New(Config{
		Key: "probe",
		Endpoints: []Endpoint{
			{API: "https://primary.example.test/api.php/provide/vod/", Referer: "https://primary.example.test/", SharedID: true},
			{API: "https://mirror.example.test/api.php/provide/vod/", Referer: "https://mirror.example.test/"},
		},
		ProbeTimeout: 2 * time.Second,
	})

	real, ok := client.ProbeFrom(context.Background(), media.URL+"/index.m3u8",
		Endpoint{API: "https://mirror.example.test/api.php/provide/vod/", Referer: "https://mirror.example.test/"})
	if !ok || real == "" {
		t.Fatal("ProbeFrom did not accept a valid playlist")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) == 0 || got[0] != "https://mirror.example.test/" {
		t.Errorf("probe referers = %q, want the mirror's domain", got)
	}
}

// TestSearchOnlyIssuesIDsFromTheConfirmedSpace is the cross-space counterexample
// for locator-issuing callers. The baseline's vod 171577 is a different work
// ("另一部作品"), while a mirror without shared_id returns vod 171577 for 谷雨.
// Search must not offer the mirror's item: `rk episode fetch` / `rk auto` would
// persist site|171577, and playback would later resolve the baseline's other
// show. SearchTitles (stable playback entry only) may still use the mirror.
func TestSearchOnlyIssuesIDsFromTheConfirmedSpace(t *testing.T) {
	freezeHealthClock(t)

	baseline := newEndpointTestServer(t, http.StatusInternalServerError, "search broken")
	baseline.setWantReferer("https://baseline.example.test/")
	mirrorBody := `{"code":1,"msg":"ok","list":[{
		"vod_id": 171577, "vod_name": "谷雨", "vod_year": "2017", "vod_area": "韩国", "vod_class": "韩剧",
		"vod_play_from": "m3u8", "vod_play_url": "第01集$https://cdn.example.test/1.m3u8"}]}`
	mirror := newEndpointTestServer(t, http.StatusOK, mirrorBody)
	mirror.setWantReferer("https://mirror.example.test/")

	client := New(Config{
		Key: "cross-space",
		Endpoints: []Endpoint{
			endpoint(baseline.URL, "https://baseline.example.test/", true),
			// No shared_id: title search for the stable entry only.
			endpoint(mirror.URL, "https://mirror.example.test/", false),
		},
		Timeout: 5 * time.Second,
	})

	if items, err := client.Search(context.Background(), "谷雨"); err == nil {
		t.Fatalf("Search accepted a cross-space item: %+v", items)
	}
	if mirror.hits.Load() != 0 {
		t.Errorf("mirror hits = %d, want 0 for a locator-issuing search", mirror.hits.Load())
	}

	items, err := client.SearchTitles(context.Background(), "谷雨")
	if err != nil {
		t.Fatalf("SearchTitles: %v", err)
	}
	if len(items) != 1 || items[0].VodID != 171577 {
		t.Fatalf("items = %+v, want the mirror's 171577", items)
	}
	if items[0].Endpoint.SharedID {
		t.Error("SearchTitles item endpoint must not be treated as a shared ID space")
	}

	// The same ID on the baseline (confirmed space) is a different work. This is
	// exactly the collision a persisted site|vod would hide.
	baselineDetail := newEndpointTestServer(t, http.StatusOK,
		`{"code":1,"list":[{"vod_id":171577,"vod_name":"另一部作品","vod_play_from":"m3u8","vod_play_url":"第01集$https://cdn.example.test/x.m3u8"}]}`)
	baselineOnly := New(Config{
		Key:     "cross-space",
		API:     baselineDetail.URL + "/api.php/provide/vod/",
		Referer: "https://baseline.example.test/",
		Timeout: 5 * time.Second,
	})
	item, err := baselineOnly.DetailByID(context.Background(), 171577)
	if err != nil {
		t.Fatalf("DetailByID on the baseline: %v", err)
	}
	if item.VodName != "另一部作品" {
		t.Errorf("baseline vod 171577 = %q, want 另一部作品 (the collision a cross-space locator hides)", item.VodName)
	}
}

// TestListClassOnlyUsesTheConfirmedSpace pins the discovery path: ListClass
// results become Candidate.ExternalID, a persisted dedupe key of the shape
// site:vod, so a non-shared endpoint must not answer it either.
func TestListClassOnlyUsesTheConfirmedSpace(t *testing.T) {
	freezeHealthClock(t)

	listBody := `{"code":1,"list":[{"vod_id":171577,"vod_name":"谷雨","vod_year":"2017","vod_class":"韩剧"}]}`
	baseline := newEndpointTestServer(t, http.StatusInternalServerError, "boom")
	mirror := newEndpointTestServer(t, http.StatusOK, listBody)

	client := New(Config{
		Key: "discover-space",
		Endpoints: []Endpoint{
			endpoint(baseline.URL, "https://baseline.example.test/", true),
			endpoint(mirror.URL, "https://mirror.example.test/", false),
		},
		Timeout: 5 * time.Second,
	})
	if _, err := client.ListClass(context.Background(), "class", "韩剧"); err == nil {
		t.Fatal("ListClass accepted a non-shared endpoint")
	}
	if mirror.hits.Load() != 0 {
		t.Errorf("mirror hits = %d, want 0 for a persisted-ID listing", mirror.hits.Load())
	}

	// Declaring the space makes it eligible.
	shared := New(Config{
		Key: "discover-space",
		Endpoints: []Endpoint{
			endpoint(baseline.URL, "https://baseline.example.test/", true),
			endpoint(mirror.URL, "https://mirror.example.test/", true),
		},
		Timeout: 5 * time.Second,
	})
	items, err := shared.ListClass(context.Background(), "class", "韩剧")
	if err != nil {
		t.Fatalf("ListClass with a shared mirror: %v", err)
	}
	if len(items) != 1 || items[0].VodID != 171577 {
		t.Fatalf("items = %+v, want the mirror's listing", items)
	}
}

// TestDetailRequiresAConfirmedVodID is the conservative half of the ID boundary:
// an omitted vod_id cannot confirm the requested ID (the site may have ignored
// ids=), and a reply that mixes the requested ID with another one disproves a
// shared_id declaration.
func TestDetailRequiresAConfirmedVodID(t *testing.T) {
	freezeHealthClock(t)

	cases := []struct {
		name       string
		body       string
		wantErr    string
		wantKind   ErrorKind
		wantRevoke bool
	}{
		{
			name:       "omitted vod_id",
			body:       `{"code":1,"list":[{"vod_name":"没有 id"}]}`,
			wantErr:    "has no vod_id",
			wantKind:   KindIDMismatch,
			wantRevoke: true,
		},
		{
			name:       "second entry mismatched",
			body:       `{"code":1,"list":[{"vod_id":171577,"vod_name":"谷雨"},{"vod_id":999,"vod_name":"别的剧"}]}`,
			wantErr:    "site returned vod_id=999",
			wantKind:   KindIDMismatch,
			wantRevoke: true,
		},
		{
			name:       "both entries mismatch",
			body:       `{"code":1,"list":[{"vod_id":999},{"vod_id":998}]}`,
			wantErr:    "site returned vod_id=999",
			wantKind:   KindIDMismatch,
			wantRevoke: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newEndpointTestServer(t, http.StatusOK, tc.body)
			client := New(Config{
				Key:     "detail-confirm",
				API:     srv.URL + "/api.php/provide/vod/",
				Referer: testReferer,
				Timeout: 5 * time.Second,
			})
			_, err := client.DetailByID(context.Background(), 171577)
			if err == nil {
				t.Fatalf("DetailByID accepted %s", tc.body)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %v, want it to mention %q", err, tc.wantErr)
			}
			failures := FailuresOf(err)
			if len(failures) != 1 || failures[0].Kind != tc.wantKind {
				t.Errorf("FailuresOf = %+v, want one %s attempt", failures, tc.wantKind)
			}
			if revoked := client.Health()[0].IDSpaceRevoked; revoked != tc.wantRevoke {
				t.Errorf("IDSpaceRevoked = %t, want %t", revoked, tc.wantRevoke)
			}
			cfg := client.Config()
			cfg.Purpose = PurposePlayback
			play := New(cfg)
			srv.setAnswer(http.StatusOK, searchBody)
			if _, err := play.DetailByID(context.Background(), 171577); !errors.Is(err, ErrIDSpaceUnconfirmed) {
				t.Fatalf("playback detail after background rejection = %v, want ID-space refusal", err)
			}
			if _, err := play.Search(context.Background(), "谷雨"); !errors.Is(err, ErrIDSpaceUnconfirmed) {
				t.Fatalf("playback locator search after background rejection = %v, want ID-space refusal", err)
			}
			if got := srv.hits.Load(); got != 1 {
				t.Errorf("revoked endpoint received %d requests, want just the original detail", got)
			}
			if _, err := play.SearchTitles(context.Background(), "谷雨"); err != nil {
				t.Fatalf("playback title search should not need the revoked ID space: %v", err)
			}
		})
	}

	// Two entries that both carry the requested ID are a duplicate, not a
	// mismatch: the reply is still confirmed.
	dup := newEndpointTestServer(t, http.StatusOK,
		`{"code":1,"list":[{"vod_id":171577,"vod_name":"谷雨"},{"vod_id":171577,"vod_name":"谷雨"}]}`)
	client := New(Config{Key: "detail-dup", API: dup.URL + "/api.php/provide/vod/", Referer: testReferer})
	item, err := client.DetailByID(context.Background(), 171577)
	if err != nil {
		t.Fatalf("DetailByID with duplicate matching entries: %v", err)
	}
	if item.VodID != 171577 {
		t.Errorf("item = %+v, want 171577", item)
	}
}

// TestUpstreamErrorsAreSanitizedAndStructured covers the two audiences of a CMS
// error: a player/event consumer must never see the API base (which can carry an
// API key) or the upstream body, and a later diagnostic must still get endpoint/
// stage/kind even for the common single-attempt failure.
func TestUpstreamErrorsAreSanitizedAndStructured(t *testing.T) {
	freezeHealthClock(t)

	const secret = "SECRET-API-KEY"
	// The body deliberately echoes the key: it must not reach the error text.
	denied := newEndpointTestServer(t, http.StatusForbidden,
		`<html>denied for ?apikey=`+secret+` https://evil.example.test/x?token=`+secret+`</html>`)
	client := New(Config{
		Key:     "sanitize",
		API:     denied.URL + "/api.php/provide/vod/?apikey=" + secret,
		Referer: testReferer,
		Timeout: 5 * time.Second,
	})

	_, err := client.Search(context.Background(), "谷雨")
	if err == nil {
		t.Fatal("Search succeeded against a 403")
	}
	text := err.Error()
	for _, leak := range []string{secret, "apikey", "token=", "denied for"} {
		if strings.Contains(text, leak) {
			t.Errorf("error leaks %q: %s", leak, text)
		}
	}
	if !strings.Contains(text, "HTTP 403") {
		t.Errorf("error = %q, want the HTTP status", text)
	}
	failures := FailuresOf(err)
	if len(failures) != 1 {
		t.Fatalf("FailuresOf = %+v, want the single-attempt path to be structured", failures)
	}
	if failures[0].Stage != StageSearch || failures[0].Kind != KindAccessDenied {
		t.Errorf("failure = %+v, want search/access_denied", failures[0])
	}
	// Message compatibility: the single-attempt text is exactly the attempt's.
	if got, want := text, failures[0].Err.Error(); got != want {
		t.Errorf("error = %q, want the original single-attempt text %q", got, want)
	}

	// A transport timeout keeps errors.Is(context.DeadlineExceeded) and still
	// hides the query string of the API base.
	slow := newEndpointTestServer(t, http.StatusOK, searchBody)
	slow.setDelay(200 * time.Millisecond)
	timedOut := New(Config{
		Key:     "sanitize-timeout",
		API:     slow.URL + "/api.php/provide/vod/?apikey=" + secret,
		Referer: testReferer,
		Timeout: 50 * time.Millisecond,
	})
	_, err = timedOut.Search(context.Background(), "谷雨")
	if err == nil {
		t.Fatal("Search succeeded with a timed-out endpoint")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want errors.Is(context.DeadlineExceeded)", err)
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "apikey") {
		t.Errorf("timeout error leaks the API key: %s", err.Error())
	}
	failures = FailuresOf(err)
	if len(failures) != 1 || failures[0].Kind != KindTimeout {
		t.Errorf("FailuresOf = %+v, want one timeout attempt", failures)
	}

	// With several endpoints the message labels them by credential-free id.
	dead := closeServer(t)
	multi := New(Config{
		Key: "sanitize-multi",
		Endpoints: []Endpoint{
			{API: dead + "/api.php/provide/vod/?apikey=" + secret, Referer: testReferer, SharedID: true},
			{API: dead + "/api.php/provide/vod/?apikey=" + secret + "2", Referer: testReferer, SharedID: true},
		},
		Timeout: 2 * time.Second,
	})
	_, err = multi.Search(context.Background(), "谷雨")
	if err == nil {
		t.Fatal("Search succeeded against two closed endpoints")
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "apikey") {
		t.Errorf("multi-endpoint error leaks the API key: %s", err.Error())
	}
	if !strings.Contains(err.Error(), "endpoint #") {
		t.Errorf("error = %q, want credential-free endpoint labels", err.Error())
	}
	if len(FailuresOf(err)) != 2 {
		t.Errorf("FailuresOf = %+v, want both attempts", FailuresOf(err))
	}
}

// TestStatusAttributionDecidesCooldown pins which non-200 statuses cool. On the
// production NAS the multi-site block is a Cloudflare 403, so 401/403, 429 and 5xx
// must cool; a 400/404 describes the request or missing content and must not.
func TestStatusAttributionDecidesCooldown(t *testing.T) {
	cases := []struct {
		status      int
		wantKind    ErrorKind
		wantCooling bool
	}{
		{http.StatusForbidden, KindAccessDenied, true},
		{http.StatusUnauthorized, KindAccessDenied, true},
		{http.StatusTooManyRequests, KindRateLimited, true},
		{http.StatusInternalServerError, KindUpstreamFailed, false},
		{http.StatusBadGateway, KindUpstreamFailed, false},
		{http.StatusServiceUnavailable, KindUpstreamFailed, false},
		{http.StatusBadRequest, KindHTTPStatus, false},
		{http.StatusNotFound, KindHTTPStatus, false},
		{http.StatusGone, KindHTTPStatus, false},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%d", tc.status), func(t *testing.T) {
			freezeHealthClock(t)
			srv := newEndpointTestServer(t, tc.status, "<html>upstream says no</html>")
			client := New(Config{
				Key:     "status",
				API:     srv.URL + "/api.php/provide/vod/",
				Referer: testReferer,
				Timeout: 2 * time.Second,
			})
			if _, err := client.Search(context.Background(), "谷雨"); err == nil {
				t.Fatalf("Search succeeded on HTTP %d", tc.status)
			}
			observation := client.Health()[0]
			if observation.Kind != tc.wantKind {
				t.Errorf("kind = %q, want %q", observation.Kind, tc.wantKind)
			}
			if observation.Cooling != tc.wantCooling {
				t.Errorf("cooling = %t, want %t (observation %+v)",
					observation.Cooling, tc.wantCooling, observation)
			}
		})
	}
}

// TestUpstream5xxCoolsOnlyTheFailingQuery pins the attribution of a 5xx: a CMS
// can answer 500 for one quirky keyword while serving every other query, so the
// cooldown is scoped to that exact request. Repeated requests for it fail fast
// (no hammering), other queries keep working, and the cooldown expires.
func TestUpstream5xxCoolsOnlyTheFailingQuery(t *testing.T) {
	clock := freezeHealthClock(t)

	srv := newEndpointTestServer(t, http.StatusOK, searchBody)
	srv.setAnswerFunc(func(r *http.Request) (int, string) {
		if r.URL.Query().Get("wd") == "谷雨" {
			return http.StatusInternalServerError, "<html>bad query</html>"
		}
		return http.StatusOK, searchBody
	})
	client := New(Config{
		Key:     "query-scope",
		API:     srv.URL + "/api.php/provide/vod/",
		Referer: testReferer,
		Timeout: 2 * time.Second,
	})

	if _, err := client.Search(context.Background(), "谷雨"); err == nil {
		t.Fatal("Search(谷雨) succeeded on a 500")
	}
	if hits := srv.hits.Load(); hits != 1 {
		t.Fatalf("hits = %d, want 1", hits)
	}
	if observation := client.Health()[0]; observation.Cooling || observation.Kind != KindUpstreamFailed {
		t.Fatalf("observation = %+v, want upstream_failed without an endpoint-wide cooldown", observation)
	}

	// The same query is refused without another request.
	started := time.Now()
	_, err := client.Search(context.Background(), "谷雨")
	if !errors.Is(err, ErrEndpointsCoolingDown) {
		t.Fatalf("second Search(谷雨) error = %v, want ErrEndpointsCoolingDown", err)
	}
	if elapsed := time.Since(started); elapsed > 100*time.Millisecond {
		t.Errorf("query-cooldown return took %s, want a fast return", elapsed)
	}
	if hits := srv.hits.Load(); hits != 1 {
		t.Errorf("hits = %d, want no request while the query is cooling", hits)
	}

	// A different query is not blocked by the first one's failure.
	if items, err := client.Search(context.Background(), "另一部"); err != nil || len(items) != 1 {
		t.Fatalf("Search(另一部) = %v / %d items, want it unaffected", err, len(items))
	}
	if hits := srv.hits.Load(); hits != 2 {
		t.Errorf("hits = %d, want the other query to reach the endpoint", hits)
	}

	// Once the query cooldown expires, the same query is probed again.
	srv.setAnswerFunc(nil)
	clock.advance(endpointCooldownBase + time.Second)
	if items, err := client.Search(context.Background(), "谷雨"); err != nil || len(items) != 1 {
		t.Fatalf("Search(谷雨) after cooldown = %v / %d items, want recovery", err, len(items))
	}
}

// TestCloudflareForbiddenPrimaryCoolsAndRecovers is the production counterexample:
// the primary is a Cloudflare 403 (the NAS egress block), a healthy shared mirror
// answers, the next request inside the cooldown must not touch the primary, and
// once the cooldown expires a recovered primary is used again.
func TestCloudflareForbiddenPrimaryCoolsAndRecovers(t *testing.T) {
	clock := freezeHealthClock(t)

	primary := newEndpointTestServer(t, http.StatusForbidden, "Just a moment...")
	primary.setWantReferer("https://blocked.example.test/")
	mirror := newEndpointTestServer(t, http.StatusOK, searchBody)
	mirror.setWantReferer("https://mirror.example.test/")

	client := New(Config{
		Key: "cf",
		Endpoints: []Endpoint{
			endpoint(primary.URL, "https://blocked.example.test/", true),
			endpoint(mirror.URL, "https://mirror.example.test/", true),
		},
		Timeout: 2 * time.Second,
	})

	items, err := client.Search(context.Background(), "谷雨")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(items) != 1 || !strings.HasPrefix(items[0].Endpoint.API, mirror.URL) {
		t.Fatalf("items = %+v, want the mirror's answer", items)
	}
	primaryHits := primary.hits.Load()
	if primaryHits != 1 {
		t.Fatalf("primary hits = %d, want 1", primaryHits)
	}
	observation := findObservation(t, client.Health(), primary.URL)
	if observation.Kind != KindAccessDenied || !observation.Cooling {
		t.Fatalf("primary observation = %+v, want access_denied + cooling", observation)
	}

	// Second request inside the cooldown: the blocked primary is not touched.
	if _, err := client.Search(context.Background(), "谷雨"); err != nil {
		t.Fatalf("second Search: %v", err)
	}
	if primary.hits.Load() != primaryHits {
		t.Errorf("primary hits = %d -> %d, want no request while cooling",
			primaryHits, primary.hits.Load())
	}

	// After the cooldown the recovered primary is preferred again.
	primary.setAnswer(http.StatusOK, searchBody)
	clock.advance(endpointCooldownBase + time.Second)
	// U3: a positive CMS answer is cached for 30s; a different keyword reaches
	// the recovered primary without weakening the cache-hit assertion above.
	items, err = client.Search(context.Background(), "谷雨 recovery")
	if err != nil {
		t.Fatalf("Search after cooldown: %v", err)
	}
	if len(items) != 1 || !strings.HasPrefix(items[0].Endpoint.API, primary.URL) {
		t.Fatalf("items = %+v, want the recovered primary", items)
	}
	if primary.hits.Load() != primaryHits+1 {
		t.Errorf("primary hits = %d, want one recovery probe", primary.hits.Load())
	}
	if recovered := findObservation(t, client.Health(), primary.URL); !recovered.OK || recovered.Cooling || recovered.Failures != 0 {
		t.Errorf("primary observation after recovery = %+v, want healthy", recovered)
	}
}

// TestCategoryListingFailuresDoNotStarveQueries pins the discovery tolerance: a
// category listing 5xx (the t=<id> spelling is a protocol guess) is recorded but
// does not cool the endpoint, so the class=<name> fallback and the next search
// still run.
func TestCategoryListingFailuresDoNotStarveQueries(t *testing.T) {
	freezeHealthClock(t)

	// The listing answers 500 for the t= spelling the discovery source tries first,
	// and a normal envelope otherwise.
	listing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Referer"); got != testReferer {
			t.Errorf("Referer = %q, want %q", got, testReferer)
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("t") != "" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("<html>t= unsupported</html>"))
			return
		}
		_, _ = w.Write([]byte(`{"code":1,"list":[{"vod_id":1,"vod_name":"谷雨"}]}`))
	}))
	t.Cleanup(listing.Close)
	client := New(Config{
		Key:     "list",
		API:     listing.URL + "/api.php/provide/vod/",
		Referer: testReferer,
		Timeout: 2 * time.Second,
	})

	if _, err := client.ListClass(context.Background(), "t", "3"); err == nil {
		t.Fatal("ListClass succeeded on a 500")
	}
	observation := client.Health()[0]
	if observation.Kind != KindUpstreamFailed || observation.Cooling {
		t.Fatalf("listing observation = %+v, want upstream_failed recorded without cooling", observation)
	}

	// The discovery fallback (class=) and a normal search both still run.
	if items, err := client.ListClass(context.Background(), "class", "韩剧"); err != nil || len(items) != 1 {
		t.Fatalf("ListClass(class=) = %v / %d items, want the fallback to run", err, len(items))
	}
	if items, err := client.Search(context.Background(), "谷雨"); err != nil || len(items) != 1 {
		t.Fatalf("Search after a listing failure = %v / %d items, want it not to be cooled", err, len(items))
	}
	if latest := client.Health()[0]; !latest.OK || latest.Cooling {
		t.Errorf("latest observation = %+v, want a healthy endpoint", latest)
	}
}

// TestHealthObserverReportsCooldownAndRecovery pins the transition hook the
// serve wiring persists as source.endpoint events: a failure that starts a
// cooldown is reported once per attempt, an ordinary success is not noise, and
// the success that clears the cooldown is reported as a recovery.
func TestHealthObserverReportsCooldownAndRecovery(t *testing.T) {
	clock := freezeHealthClock(t)

	var mu sync.Mutex
	var seen []EndpointObservation
	previous := SetHealthObserver(func(obs EndpointObservation) {
		mu.Lock()
		seen = append(seen, obs)
		mu.Unlock()
	})
	t.Cleanup(func() { SetHealthObserver(previous) })

	srv := newEndpointTestServer(t, http.StatusForbidden, "Just a moment...")
	client := New(Config{
		Key:     "observer",
		API:     srv.URL + "/api.php/provide/vod/",
		Referer: testReferer,
		Timeout: 2 * time.Second,
	})

	if _, err := client.Search(context.Background(), "谷雨"); err == nil {
		t.Fatal("Search succeeded on a 403")
	}
	mu.Lock()
	if len(seen) != 1 {
		t.Fatalf("observations = %+v, want the cooldown transition", seen)
	}
	cooling := seen[0]
	mu.Unlock()
	if cooling.OK || !cooling.Cooling || cooling.Kind != KindAccessDenied || cooling.Stage != StageSearch {
		t.Errorf("cooldown observation = %+v, want failed/access_denied/search/cooling", cooling)
	}
	if cooling.Token == "" || strings.Contains(cooling.Token, "http") {
		t.Errorf("token = %q, want a credential-free endpoint id", cooling.Token)
	}

	// A semantic status is recorded in the live observation but is not a
	// transition worth persisting.
	notFound := newEndpointTestServer(t, http.StatusNotFound, "no such item")
	notFoundClient := New(Config{Key: "observer-404", API: notFound.URL + "/api.php/provide/vod/", Referer: testReferer})
	if _, err := notFoundClient.Search(context.Background(), "谷雨"); err == nil {
		t.Fatal("Search succeeded on a 404")
	}
	mu.Lock()
	if len(seen) != 1 {
		t.Errorf("observations after a semantic 404 = %+v, want no new row", seen)
	}
	mu.Unlock()

	// The cooldown expires and the endpoint answers again: exactly one recovery.
	srv.setAnswer(http.StatusOK, searchBody)
	clock.advance(endpointCooldownBase + time.Second)
	if _, err := client.Search(context.Background(), "谷雨"); err != nil {
		t.Fatalf("Search after cooldown: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 {
		t.Fatalf("observations = %+v, want cooldown + recovery", seen)
	}
	recovery := seen[1]
	if !recovery.OK || recovery.Cooling || recovery.Kind != "" {
		t.Errorf("recovery observation = %+v, want ok without kind", recovery)
	}
}

// TestDecodeJSONErrorKeepsChainAndRedacts pins the double wrap of one envelope
// decode failure: the rendered message is redacted like every other
// client-facing error (a URL loses its query), and the cause stays reachable
// for errors.Is / errors.As — the old %s form broke the chain.
func TestDecodeJSONErrorKeepsChainAndRedacts(t *testing.T) {
	sentinel := errors.New("sentinel cause")
	cause := fmt.Errorf("%w: upstream said %s", sentinel, "https://api.example.test/ac?apikey=SECRET")
	err := decodeJSONError("test", "search", cause)
	if err == nil {
		t.Fatal("decodeJSONError: nil error")
	}
	if !errors.Is(err, sentinel) {
		t.Errorf("errors.Is = false, want the cause reachable: %v", err)
	}
	if strings.Contains(err.Error(), "SECRET") {
		t.Errorf("error = %q, want the URL query redacted", err)
	}
	if !strings.Contains(err.Error(), "decode JSON") || !strings.Contains(err.Error(), "cms test") || !strings.Contains(err.Error(), "search") {
		t.Errorf("error = %q, want the site/stage context on it", err)
	}
}
