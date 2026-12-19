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

func TestCMSRedirectTargetSharesEgressCooldown(t *testing.T) {
	clock := freezeHealthClock(t)
	var hits atomic.Int64
	var deny atomic.Bool
	deny.Store(true)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if deny.Load() {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, searchBody)
	}))
	t.Cleanup(target.Close)
	alias := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"?"+r.URL.RawQuery, http.StatusFound)
	}))
	t.Cleanup(alias.Close)
	bg := purposeClient(alias.URL, PurposeBackground)
	play := purposeClient(target.URL, PurposePlayback)
	if _, err := bg.Search(context.Background(), "谷雨"); err == nil {
		t.Fatal("redirected 429 succeeded")
	}
	if aliasHealth, targetHealth := bg.Health()[0], play.Health()[0]; aliasHealth.Egress != targetHealth.Egress || !targetHealth.Cooling {
		t.Fatalf("alias health = %+v, direct health = %+v, want the same cooling egress", aliasHealth, targetHealth)
	}
	checkCooling(t, play, "谷雨", clock.now().Add(endpointCooldownBase))
	checkCooling(t, bg, "谷雨", clock.now().Add(endpointCooldownBase+egressPlaybackWindow))
	if got := hits.Load(); got != 1 {
		t.Fatalf("target received %d requests during shared cooldown, want 1", got)
	}
	clock.advance(endpointCooldownBase)
	deny.Store(false)
	if _, err := play.Search(context.Background(), "谷雨"); err != nil {
		t.Fatalf("direct playback recovery = %v", err)
	}
	if _, err := bg.Search(context.Background(), "谷雨"); err != nil {
		t.Fatalf("alias after direct recovery = %v", err)
	}
}

func TestCMSRedirectTargetSharesPhysicalQuota(t *testing.T) {
	freezeHealthClock(t)
	started := make(chan string, 4)
	release := make(chan struct{})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- r.URL.Query().Get("wd")
		select {
		case <-release:
			fmt.Fprint(w, searchBody)
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(target.Close)
	alias := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"?"+r.URL.RawQuery, http.StatusFound)
	}))
	t.Cleanup(alias.Close)
	direct := purposeClient(target.URL, PurposePlayback)
	_, first := startBlockedSearch(t, direct, "direct", started)
	_, second := startBlockedSearch(t, purposeClient(alias.URL, PurposePlayback), "alias", started)
	third := New(Config{Key: "other", API: alias.URL, Purpose: PurposePlayback, Timeout: 100 * time.Millisecond})
	if _, err := third.Search(context.Background(), "third"); !errors.Is(err, ErrEndpointQuota) {
		t.Errorf("third request error = %v, want quota refusal", err)
	}
	close(release)
	waitSearchError(t, first, nil)
	waitSearchError(t, second, nil)
	select {
	case query := <-started:
		t.Fatalf("request %q reached an already saturated physical target", query)
	default:
	}
	if _, err := direct.Search(context.Background(), "after release"); err != nil {
		t.Fatalf("target admission after releasing the two slots = %v", err)
	}
}

func TestCMSRedirectRechecksSameTargetAfterConcurrentDenial(t *testing.T) {
	freezeHealthClock(t)
	started := make(chan string, 1)
	release := make(chan struct{})
	var redirected atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Has("hop"):
			redirected.Add(1)
			fmt.Fprint(w, searchBody)
		case r.URL.Query().Get("wd") == "deny":
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			started <- "redirect"
			select {
			case <-release:
				http.Redirect(w, r, "/?hop=2", http.StatusFound)
			case <-r.Context().Done():
			}
		}
	}))
	t.Cleanup(server.Close)
	play := purposeClient(server.URL, PurposePlayback)
	_, result := startBlockedSearch(t, play, "redirect", started)
	if _, err := play.Search(context.Background(), "deny"); err == nil {
		t.Fatal("429 succeeded")
	}
	close(release)
	waitSearchError(t, result, ErrEndpointsCoolingDown)
	if got := redirected.Load(); got != 0 {
		t.Fatalf("same physical target received %d redirected requests during cooldown", got)
	}
}

func TestCMSRedirectUnreservedEscapeSharesPhysicalQuota(t *testing.T) {
	freezeHealthClock(t)
	started := make(chan string, 4)
	release := make(chan struct{})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- r.URL.Query().Get("wd")
		select {
		case <-release:
			fmt.Fprint(w, searchBody)
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(target.Close)
	alias := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/act%75al?"+r.URL.RawQuery, http.StatusFound)
	}))
	t.Cleanup(alias.Close)
	direct := purposeClient(target.URL+"/actual", PurposePlayback)
	_, first := startBlockedSearch(t, direct, "direct", started)
	_, second := startBlockedSearch(t, purposeClient(alias.URL, PurposePlayback), "alias", started)
	third := New(Config{Key: "other", API: target.URL + "/actual", Purpose: PurposePlayback, Timeout: 100 * time.Millisecond})
	if _, err := third.Search(context.Background(), "third"); !errors.Is(err, ErrEndpointQuota) {
		t.Errorf("third request error = %v, want shared physical quota refusal", err)
	}
	close(release)
	waitSearchError(t, first, nil)
	waitSearchError(t, second, nil)
	select {
	case path := <-started:
		t.Fatalf("request at %q reached target beyond the shared two-request limit", path)
	default:
	}
}

func TestCMSRedirectUnreservedEscape429CoolsDirectPath(t *testing.T) {
	clock := freezeHealthClock(t)
	var hits atomic.Int64
	var observation EndpointObservation
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(target.Close)
	alias := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/act%75al?"+r.URL.RawQuery, http.StatusFound)
	}))
	t.Cleanup(alias.Close)
	background := purposeClient(alias.URL, PurposeBackground)
	playback := purposeClient(target.URL+"/actual", PurposePlayback)
	previous := SetHealthObserver(func(obs EndpointObservation) { observation = obs })
	defer SetHealthObserver(previous)
	if _, err := background.Search(context.Background(), "alias rate limit"); err == nil {
		t.Fatal("redirected 429 succeeded")
	}
	if observation.Egress == observation.EntryEgress || observation.EgressProbeAt.IsZero() || !observation.EntryEgressProbeAt.IsZero() {
		t.Fatalf("target 429 observation = %+v, want independent target-cooling and entry-open snapshots", observation)
	}
	checkCooling(t, playback, "direct after alias rate limit", clock.now().Add(endpointCooldownBase))
	if got := hits.Load(); got != 1 {
		t.Fatalf("same physical handler received %d calls, want no direct request after 429", got)
	}
}

func TestCMSPlaybackHealthIncludesConfiguredEntryEgressAfterRedirect(t *testing.T) {
	freezeHealthClock(t)
	var directAlias atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, searchBody)
	}))
	t.Cleanup(target.Close)
	alias := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if directAlias.Load() {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		http.Redirect(w, r, target.URL+"/actual?"+r.URL.RawQuery, http.StatusFound)
	}))
	t.Cleanup(alias.Close)
	playback := purposeClient(alias.URL, PurposePlayback)
	background := purposeClient(alias.URL, PurposeBackground)
	if _, err := playback.Search(context.Background(), "redirected playback"); err != nil {
		t.Fatalf("initial redirected playback = %v", err)
	}
	directAlias.Store(true)
	if _, err := background.Search(context.Background(), "entry 429"); err == nil {
		t.Fatal("entry 429 succeeded")
	}
	if got := playback.Health()[0]; !got.Cooling || got.EntryEgressProbeAt.IsZero() {
		t.Fatalf("playback health = %+v, want show entry egress cooldown that rejects playback", got)
	}
}

func TestPhysicalEndpointKeyNormalizesOnlyUnreservedEscapes(t *testing.T) {
	base := "https://cms.example/api/"
	if physicalEndpointKey(base+"act%75al") != physicalEndpointKey(base+"actual") {
		t.Fatal("unreserved %75 escape did not normalize to literal u")
	}
	if physicalEndpointKey(base+"a%2fb") != physicalEndpointKey(base+"a%2Fb") {
		t.Fatal("reserved escape hex case should canonicalize")
	}
	if physicalEndpointKey(base+"a%2Fb") == physicalEndpointKey(base+"a/b") {
		t.Fatal("reserved slash escape was decoded, changing path semantics")
	}
}
