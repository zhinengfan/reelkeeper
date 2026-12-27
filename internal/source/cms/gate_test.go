package cms

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSiteGateSharesEndpointsAndIsolatesPurposeAndSite(t *testing.T) {
	var mu sync.Mutex
	active, peak := 0, 0
	entered := make(chan string, 8)
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	defer closeRelease()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		active++
		if active > peak {
			peak = active
		}
		mu.Unlock()
		entered <- r.URL.Path
		select {
		case <-release:
		case <-r.Context().Done():
		}
		mu.Lock()
		active--
		mu.Unlock()
		_, _ = w.Write([]byte(`{"code":1,"list":[]}`))
	}))
	defer server.Close()

	policy := APIPolicy{
		Playback:   APIRate{Burst: 8, RefillInterval: time.Millisecond, MaxInFlight: 1},
		Background: APIRate{Burst: 8, RefillInterval: time.Millisecond, MaxInFlight: 1},
	}
	cfg := Config{Key: "strict", Purpose: PurposePlayback, APIPolicy: policy,
		Endpoints: []Endpoint{{API: server.URL + "/a", SharedID: true}, {API: server.URL + "/b", SharedID: true}}}
	client := New(cfg)
	peer := New(cfg.ForEndpoint(cfg.Endpoints[1]))
	peer.ShareState(client)
	otherSite := New(Config{Key: "other", Purpose: PurposePlayback, APIPolicy: policy, API: server.URL + "/other"})
	otherSite.ShareState(client)
	background := New(Config{Key: "strict", Purpose: PurposeBackground, APIPolicy: policy, API: server.URL + "/bg"})
	background.ShareState(client)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var peers sync.WaitGroup
	peers.Add(2)
	go func() {
		defer peers.Done()
		_, _ = client.SearchTitles(ctx, "shared-a")
	}()
	go func() {
		defer peers.Done()
		_, _ = peer.SearchTitles(ctx, "shared-b")
	}()
	firstPath := waitGatePath(t, ctx, entered)
	siblingPath := "/a"
	if firstPath == "/a" {
		siblingPath = "/b"
	}
	select {
	case path := <-entered:
		t.Fatalf("same-site sibling endpoint %q bypassed max_in_flight (first=%s)", path, firstPath)
	case <-time.After(30 * time.Millisecond):
	}

	// Different sites and purposes must remain parallel even while the strict
	// playback request holds that site's only in-flight slot.
	peers.Add(2)
	go func() {
		defer peers.Done()
		_, _ = otherSite.SearchTitles(ctx, "other-site")
	}()
	go func() {
		defer peers.Done()
		_, _ = background.Search(ctx, "background")
	}()
	seen := map[string]bool{}
	for len(seen) < 2 {
		path := waitGatePath(t, ctx, entered)
		if path == siblingPath {
			t.Fatalf("same-site sibling %q entered before the first request completed", path)
		}
		seen[path] = true
	}
	if !seen["/other"] || !seen["/bg"] {
		t.Fatalf("cross-site/purpose requests did not enter concurrently: %v", seen)
	}
	mu.Lock()
	gotPeak := peak
	mu.Unlock()
	if gotPeak < 3 {
		t.Fatalf("cross-site/purpose peak = %d, want at least 3", gotPeak)
	}
	closeRelease()
	peers.Wait()
}

func TestSiteGateBurstRefillAndCanceledWait(t *testing.T) {
	now := time.Unix(1000, 0)
	gates := newSiteGateRegistry()
	defer gates.close()
	gates.now = func() time.Time { return now }
	policy := APIRate{Burst: 2, RefillInterval: 100 * time.Millisecond, MaxInFlight: 2}
	key := siteGateKey{site: "strict", purpose: PurposePlayback}
	first, err := gates.begin(context.Background(), key, policy)
	if err != nil || first == nil {
		t.Fatalf("first burst token = %v/%v", first, err)
	}
	second, err := gates.begin(context.Background(), key, policy)
	if err != nil || second == nil {
		t.Fatalf("second burst token = %v/%v", second, err)
	}
	first.finish()
	second.finish()

	waitCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	attempt, err := gates.begin(waitCtx, key, policy)
	if attempt != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("canceled wait = %v/%v, want nil/deadline", attempt, err)
	}
	now = now.Add(100 * time.Millisecond)
	third, err := gates.begin(context.Background(), key, policy)
	if err != nil || third == nil {
		t.Fatalf("refilled admission = %v/%v", third, err)
	}
	third.finish()
}

func TestCMSRateLimitShortCircuitsSiblingsAndUsesRetryAfter(t *testing.T) {
	var calls atomic.Int32
	retryAfter := time.Now().Add(2 * time.Minute).UTC().Format(http.TimeFormat)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", retryAfter)
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("Set-Cookie", "secret=value")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("secret upstream body"))
	}))
	defer first.Close()
	var siblingCalls atomic.Int32
	sibling := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		siblingCalls.Add(1)
		_, _ = w.Write([]byte(`{"code":1,"list":[]}`))
	}))
	defer sibling.Close()

	client := New(Config{Key: "strict", Purpose: PurposePlayback,
		APIPolicy: APIPolicy{Playback: APIRate{Burst: 2, RefillInterval: time.Second, MaxInFlight: 1}},
		Endpoints: []Endpoint{{API: first.URL + "/a", SharedID: true}, {API: sibling.URL + "/b", SharedID: true}}})
	_, err := client.SearchTitles(context.Background(), "keyword")
	if !IsSiteRateLimited(err) || calls.Load() != 1 || siblingCalls.Load() != 0 {
		t.Fatalf("429 failover = err=%v calls=%d sibling=%d", err, calls.Load(), siblingCalls.Load())
	}
	if !errors.Is(err, ErrEndpointsCoolingDown) {
		t.Errorf("429 must also preserve cooling attribution: %v", err)
	}
	failures := FailuresOf(err)
	if len(failures) != 1 || failures[0].Headers["retry-after"] != retryAfter ||
		failures[0].Headers["x-ratelimit-remaining"] != "0" {
		t.Fatalf("429 diagnostic headers = %+v", failures)
	}
	if _, leaked := failures[0].Headers["set-cookie"]; leaked || strings.Contains(err.Error(), "secret upstream body") {
		t.Fatalf("429 diagnostics leaked forbidden data: %+v / %v", failures, err)
	}
	obs := client.Health()[0]
	if obs.API != first.URL+"/a" {
		obs = client.Health()[1]
	}
	if !obs.Cooling || !obs.EgressProbeAt.After(time.Now().Add(90*time.Second)) {
		t.Errorf("Retry-After not reflected in hard cooldown: %+v", obs)
	}
	// The station gate also observes Retry-After, so the next logical call does
	// not immediately hit the healthy sibling endpoint.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err = client.SearchTitles(ctx, "again")
	if !errors.Is(err, context.DeadlineExceeded) || siblingCalls.Load() != 0 {
		t.Fatalf("station cooldown = %v sibling=%d, want deadline and no sibling request", err, siblingCalls.Load())
	}
}

func TestCMSRateLimitCoolsStationBeforeWakingWaiter(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer limited.Close()
	var siblingCalls atomic.Int32
	sibling := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		siblingCalls.Add(1)
		_, _ = w.Write([]byte(`{"code":1,"list":[]}`))
	}))
	defer sibling.Close()
	client := New(Config{Key: "strict", Purpose: PurposePlayback,
		APIPolicy: APIPolicy{Playback: APIRate{Burst: 2, RefillInterval: time.Second, MaxInFlight: 1}},
		Endpoints: []Endpoint{{API: limited.URL + "/a", SharedID: true}, {API: sibling.URL + "/b", SharedID: true}}})
	firstDone := make(chan error, 1)
	go func() {
		_, err := client.SearchTitles(context.Background(), "first")
		firstDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("first rate-limited request did not enter")
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	secondDone := make(chan error, 1)
	go func() {
		_, err := client.SearchTitles(waitCtx, "second")
		secondDone <- err
	}()
	// Let the second call reach the station gate's in-flight wait.
	time.Sleep(10 * time.Millisecond)
	close(release)
	if err := <-firstDone; !IsSiteRateLimited(err) {
		t.Fatalf("first call = %v, want site rate limit", err)
	}
	if err := <-secondDone; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiter escaped 429 cooldown: %v", err)
	}
	if siblingCalls.Load() != 0 {
		t.Fatalf("waiter hit sibling during 429 cooldown: %d", siblingCalls.Load())
	}
}

func TestRetryAfterRejectsDurationOverflow(t *testing.T) {
	now := time.Unix(1000, 0)
	if delay, ok := parseRetryAfter("9223372036854775807", now); ok {
		t.Fatalf("overflowing Retry-After accepted: %s", delay)
	}
	if _, ok := parseRetryAfter("9223372036", now); !ok {
		t.Fatal("maximum representable whole-second Retry-After rejected")
	}
}

func TestDiagnosticHeadersWhitelist(t *testing.T) {
	got := DiagnosticHeaders(map[string][]string{
		"Retry-After": {"3"}, "X-RateLimit-Remaining": {"2"}, "CF-Ray": {"abc"},
		"Content-Type": {"application/json"}, "Set-Cookie": {"secret"},
		"Authorization": {"secret"}, "X-Other": {"secret"},
	})
	if len(got) != 4 || got["retry-after"] != "3" || got["x-ratelimit-remaining"] != "2" {
		t.Fatalf("diagnostic headers = %+v", got)
	}
}

func waitGatePath(t *testing.T, ctx context.Context, entered <-chan string) string {
	t.Helper()
	select {
	case path := <-entered:
		return path
	case <-ctx.Done():
		t.Fatal("timed out waiting for gate admission")
		return ""
	}
}

func TestSearchWithClosedRoundGate(t *testing.T) {
	server := newEndpointTestServer(t, http.StatusOK, `{"code":1,"list":[]}`)
	rate := APIRate{Burst: 1, MaxInFlight: 1, RefillInterval: time.Second}
	gates := NewSiteGateRegistry()
	client := New(Config{API: server.URL, APIPolicy: APIPolicy{Background: rate}}).ShareRoundState(nil, gates)
	gates.Close()
	if _, err := client.Search(context.Background(), "test"); !errors.Is(err, context.Canceled) {
		t.Errorf("closed gate returned %v", err)
	}
}

func TestBackgroundPauseLeavesPlaybackAndOtherSitesAlone(t *testing.T) {
	gates := NewSiteGateRegistry()
	defer gates.Close()
	gates.PauseBackground("slow")
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "900")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	search := func(key string, purpose Purpose) error {
		c := New(Config{Key: key, API: server.URL, Purpose: purpose}).ShareRoundState(nil, gates)
		_, err := c.Search(context.Background(), key)
		return err
	}
	if err := search("slow", PurposeBackground); !errors.Is(err, ErrEndpointsCoolingDown) || hits.Load() != 0 {
		t.Fatalf("background request admitted: %v", err)
	}
	for _, tc := range []struct {
		key     string
		purpose Purpose
	}{{"slow", PurposePlayback}, {"healthy", PurposeBackground}} {
		start := time.Now()
		err := search(tc.key, tc.purpose)
		if until, pause := BackgroundSiteFailure(err); !pause || until.Before(start.Add(15*time.Minute)) {
			t.Fatalf("lost the service deadline: %v (%v)", until, err)
		}
	}
	if hits.Load() != 2 {
		t.Fatalf("requests = %d, want two independent probes", hits.Load())
	}
}
