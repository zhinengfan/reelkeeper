package cms

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func purposeClient(api string, purpose Purpose) *Client {
	return New(Config{Key: "purposes", API: api, Purpose: purpose, Timeout: 3 * time.Second})
}

func checkCooling(t *testing.T, c *Client, query string, want time.Time) {
	t.Helper()
	_, err := c.Search(context.Background(), query)
	var upstream *UpstreamError
	if !errors.Is(err, ErrEndpointsCoolingDown) || !errors.As(err, &upstream) || !upstream.NextProbeAt.Equal(want) {
		t.Fatalf("%s Search(%q) = %v, want cooldown until %s", c.cfg.Purpose, query, err, want)
	}
	if len(FailuresOf(err)) != 0 {
		t.Fatalf("cooldown was reported as a real request: %+v", FailuresOf(err))
	}
}

func TestCMSSoftBackoffIsIndependentByPurpose(t *testing.T) {
	clock := freezeHealthClock(t)
	srv := newEndpointTestServer(t, http.StatusOK, "invalid JSON")
	bg, play := purposeClient(srv.URL, PurposeBackground), purposeClient(srv.URL, PurposePlayback)
	for i, delay := range []time.Duration{30, 60, 120, 240, 300, 300} {
		playAt := clock.now().Add(delay * time.Second)
		if _, err := play.Search(context.Background(), "same query"); err == nil {
			t.Fatal("playback search accepted invalid JSON")
		}
		clock.advance(time.Second)
		bgAt := clock.now().Add(delay * time.Second)
		if _, err := bg.Search(context.Background(), "same query"); err == nil {
			t.Fatal("background search accepted invalid JSON")
		}
		checkCooling(t, play, "other query", playAt)
		checkCooling(t, bg, "other query", bgAt)
		if hits := srv.hits.Load(); hits != int64(2*(i+1)) {
			t.Fatalf("round %d hit upstream %d times with cooldown skips", i, hits)
		}
		clock.advance(delay*time.Second - time.Second)
	}
	srv.setAnswer(http.StatusOK, searchBody)
	if _, err := play.SearchTitles(context.Background(), "same query"); err != nil {
		t.Fatalf("playback recovery = %v", err)
	}
	checkCooling(t, bg, "same query", clock.now().Add(time.Second))
	clock.advance(time.Second)
	if _, err := bg.Search(context.Background(), "same query"); err != nil {
		t.Fatalf("background recovery = %v", err)
	}
	for _, c := range []*Client{play, bg} {
		if h := c.Health()[0]; !h.OK || h.Failures != 0 || !h.NextProbeAt.IsZero() {
			t.Errorf("%s recovery = %+v", c.cfg.Purpose, h)
		}
	}
}

func TestCMSBothPurposesOwnRecoverySlotsWithinPhysicalQuota(t *testing.T) {
	clock := freezeHealthClock(t)
	started := make(chan string, 8)
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		q := r.URL.Query().Get("wd")
		switch q {
		case "break":
			fmt.Fprint(w, "invalid JSON")
		case "bg probe", "play probe":
			started <- q
			<-r.Context().Done()
		default:
			fmt.Fprint(w, searchBody)
		}
	}))
	t.Cleanup(srv.Close)
	bg, play := purposeClient(srv.URL, PurposeBackground), purposeClient(srv.URL, PurposePlayback)
	// Another site key and credentials still share the physical budget.
	aliasBG := New(Config{Key: "alias", API: srv.URL + "?key=other", Purpose: PurposeBackground, Timeout: 20 * time.Millisecond})
	aliasPlay := New(Config{Key: "alias", API: srv.URL + "?key=other", Purpose: PurposePlayback, Timeout: 20 * time.Millisecond})
	for _, c := range []*Client{bg, play} {
		if _, err := c.Search(context.Background(), "break"); err == nil {
			t.Fatal("search accepted invalid JSON")
		}
	}
	clock.advance(endpointCooldownBase)

	bgCancel, bgResult := startBlockedSearch(t, bg, "bg probe", started)
	checkSearchError(t, aliasBG, "other", ErrEndpointQuota)
	playCancel, playResult := startBlockedSearch(t, play, "play probe", started)
	checkSearchError(t, bg, "other", ErrRecoveryProbeInFlight)
	checkSearchError(t, play, "other", ErrRecoveryProbeInFlight)
	checkSearchError(t, aliasPlay, "other", ErrEndpointQuota)
	if got := hits.Load(); got != 4 {
		t.Fatalf("upstream hits = %d, want exactly two failures and two recovery probes", got)
	}

	bgCancel()
	waitSearchError(t, bgResult, context.Canceled)
	checkSearchError(t, play, "other", ErrRecoveryProbeInFlight)
	if h := bg.Health()[0]; h.Failures != 1 || !h.NextProbeAt.Equal(clock.now()) {
		t.Fatalf("canceled recovery altered backoff: %+v", h)
	}
	if _, err := bg.Search(context.Background(), "recovered"); err != nil {
		t.Fatalf("background slot stayed taken after cancellation: %v", err)
	}
	checkSearchError(t, play, "other", ErrRecoveryProbeInFlight)
	playCancel()
	waitSearchError(t, playResult, context.Canceled)
	if _, err := play.Search(context.Background(), "recovered"); err != nil {
		t.Fatalf("playback slot stayed taken after cancellation: %v", err)
	}
}

func TestCMSStaleAttemptCannotReleaseNewProbe(t *testing.T) {
	for _, finishOld := range []string{"success", "cancel"} {
		t.Run(finishOld, func(t *testing.T) {
			clock := freezeHealthClock(t)
			started := make(chan string, 4)
			releaseOld := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch q := r.URL.Query().Get("wd"); q {
				case "stale":
					started <- q
					select {
					case <-r.Context().Done():
						return
					case <-releaseOld:
					}
				case "probe":
					started <- q
					<-r.Context().Done()
					return
				case "break":
					fmt.Fprint(w, "invalid JSON")
					return
				}
				fmt.Fprint(w, searchBody)
			}))
			t.Cleanup(srv.Close)
			play := purposeClient(srv.URL, PurposePlayback)
			oldCancel, oldResult := startBlockedSearch(t, play, "stale", started)
			if _, err := play.Search(context.Background(), "break"); err == nil {
				t.Fatal("search accepted invalid JSON")
			}
			clock.advance(endpointCooldownBase)
			probeCancel, probeResult := startBlockedSearch(t, play, "probe", started)
			if finishOld == "cancel" {
				oldCancel()
				waitSearchError(t, oldResult, context.Canceled)
			} else {
				close(releaseOld)
				waitSearchError(t, oldResult, nil)
			}
			checkSearchError(t, play, "other", ErrRecoveryProbeInFlight)
			if h := play.Health()[0]; h.Failures != 1 {
				t.Fatalf("stale completion cleared new cooldown: %+v", h)
			}
			probeCancel()
			waitSearchError(t, probeResult, context.Canceled)
			if _, err := play.Search(context.Background(), "recovered"); err != nil {
				t.Fatalf("playback slot stayed taken after canceling its owner: %v", err)
			}
		})
	}
}

func TestCMSEgressDenialsShareCooldownAndPrioritizePlayback(t *testing.T) {
	for _, status := range []int{401, 403, 429} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			clock := freezeHealthClock(t)
			var hits atomic.Int64
			started := make(chan string, 4)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				switch q := r.URL.Query().Get("wd"); q {
				case "denied":
					w.WriteHeader(status)
				case "probe":
					started <- q
					<-r.Context().Done()
				default:
					fmt.Fprint(w, searchBody)
				}
			}))
			t.Cleanup(srv.Close)
			bg := purposeClient(srv.URL+"?key=bg", PurposeBackground)
			play := purposeClient(srv.URL+"?key=play", PurposePlayback)
			if _, err := bg.Search(context.Background(), "denied"); err == nil {
				t.Fatalf("search accepted %d", status)
			}
			playAt := clock.now().Add(endpointCooldownBase)
			checkCooling(t, play, "denied", playAt)
			clock.advance(endpointCooldownBase)
			checkCooling(t, bg, "denied", playAt.Add(egressPlaybackWindow))
			if got := hits.Load(); got != 1 {
				t.Fatalf("initial shared cooldown allowed %d hits, want 1", got)
			}

			cancel, result := startBlockedSearch(t, play, "probe", started)
			clock.advance(egressPlaybackWindow)
			checkSearchError(t, bg, "try probe", ErrRecoveryProbeInFlight)
			checkSearchError(t, play, "try probe", ErrRecoveryProbeInFlight)
			cancel()
			waitSearchError(t, result, context.Canceled)
			if _, err := play.Search(context.Background(), "recovered"); err != nil {
				t.Fatalf("playback recovery = %v", err)
			}
			if _, err := bg.Search(context.Background(), "recovered"); err != nil {
				t.Fatalf("background stayed blocked after shared recovery: %v", err)
			}
		})
	}
}

func TestCMSQueryCooldownIsolatedByPurposeAndSingleFlight(t *testing.T) {
	clock := freezeHealthClock(t)
	probeAt := clock.now().Add(endpointCooldownBase)
	started := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("wd")
		if q == "谷雨" && r.Referer() == "https://background.test/" {
			if !clock.now().Before(probeAt) {
				started <- q
				<-r.Context().Done()
				return
			}
			w.WriteHeader(520)
			return
		}
		fmt.Fprint(w, searchBody)
	}))
	t.Cleanup(srv.Close)
	bg := New(Config{Key: "purposes", API: srv.URL, Referer: "https://background.test/", Purpose: PurposeBackground})
	play := purposeClient(srv.URL, PurposePlayback)
	_, err := bg.Search(context.Background(), "谷雨")
	if failures := FailuresOf(err); len(failures) != 1 || failures[0].Kind != KindUpstreamFailed {
		t.Fatalf("520 failure = %+v, want upstream_failed", failures)
	}
	if _, err := play.Search(context.Background(), "谷雨"); err != nil {
		t.Fatalf("playback same query = %v", err)
	}
	if _, err := bg.Search(context.Background(), "别的作品"); err != nil {
		t.Fatalf("background other query = %v", err)
	}
	checkCooling(t, bg, "谷雨", probeAt)

	clock.advance(endpointCooldownBase)
	cancel, result := startBlockedSearch(t, bg, "谷雨", started)
	checkSearchError(t, bg, "谷雨", ErrRecoveryProbeInFlight)
	if _, err := play.Search(context.Background(), "谷雨"); err != nil {
		t.Fatalf("playback same query during background probe = %v", err)
	}
	cancel()
	waitSearchError(t, result, context.Canceled)
}

func TestCMSListDenialDoesNotStartSharedEgressCooldown(t *testing.T) {
	freezeHealthClock(t)
	for _, status := range []int{403, 429, 520} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			srv := newEndpointTestServer(t, http.StatusOK, searchBody)
			srv.setAnswerFunc(func(r *http.Request) (int, string) {
				if r.URL.Query().Has("t") {
					return status, "listing failure"
				}
				return http.StatusOK, searchBody
			})
			bg := New(Config{Key: "list-denial", API: srv.URL, Referer: testReferer, Purpose: PurposeBackground})
			play := purposeClient(srv.URL, PurposePlayback)
			if _, err := bg.ListClass(context.Background(), "t", "3"); err == nil {
				t.Fatal("category probe accepted failed listing")
			}
			if _, err := bg.ListClass(context.Background(), "class", "3"); err != nil {
				t.Fatalf("category fallback = %v", err)
			}
			if _, err := bg.Search(context.Background(), "谷雨"); err != nil {
				t.Fatalf("background search after listing denial = %v", err)
			}
			if _, err := play.SearchTitles(context.Background(), "谷雨"); err != nil {
				t.Fatalf("playback search after listing denial = %v", err)
			}
		})
	}
}

func startBlockedSearch(t *testing.T, c *Client, query string, started <-chan string) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	result := make(chan error, 1)
	go func() {
		_, err := c.Search(ctx, query)
		result <- err
	}()
	select {
	case got := <-started:
		if got != query {
			t.Fatalf("started %q, want %q", got, query)
		}
	case err := <-result:
		t.Fatalf("search %q ended before it reached upstream: %v", query, err)
	case <-time.After(3 * time.Second):
		t.Fatalf("search %q never reached upstream", query)
	}
	return cancel, result
}

func waitSearchError(t *testing.T, result <-chan error, want error) {
	t.Helper()
	select {
	case err := <-result:
		if !errors.Is(err, want) {
			t.Fatalf("search error = %v, want %v", err, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("search did not finish")
	}
}

func checkSearchError(t *testing.T, c *Client, query string, want error) {
	t.Helper()
	if _, err := c.Search(context.Background(), query); !errors.Is(err, want) {
		t.Fatalf("%s Search(%q) = %v, want %v", c.cfg.Purpose, query, err, want)
	}
}
