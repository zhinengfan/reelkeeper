package play

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

var startupTestEndpointSequence atomic.Uint64

type startupTestEndpoint struct {
	endpoint     cms.Endpoint
	searches     atomic.Int64
	details      atomic.Int64
	detailDone   atomic.Int64
	manifests    [4]atomic.Int64
	samples      [4]atomic.Int64
	later        atomic.Int64
	badList      atomic.Bool
	badSample    atomic.Bool
	badLater     atomic.Bool
	badSearch    atomic.Bool
	renewedURL   atomic.Bool
	encryptFirst atomic.Bool
	unknownFirst atomic.Bool
	tsSignature  atomic.Bool
}

type startupReply struct {
	id               int
	name             string
	year             string
	season           int
	episodes         []int
	omitYear         bool
	omitSeason       bool
	slowLine         bool
	sampleAfterFirst <-chan struct{}
	renewedStatus    int
}

func newStartupTestEndpoint(t *testing.T, label string, reply startupReply, searchGate, detailGate, sampleGate <-chan struct{}) *startupTestEndpoint {
	t.Helper()
	f := &startupTestEndpoint{}
	referer := "https://" + label + ".example.test/"
	renewedSignature := label + "-renewed"
	// httptest can recycle a port across runs while CMS still has cooldown or revocation state.
	apiPath := fmt.Sprintf("/api/%d/", startupTestEndpointSequence.Add(1))
	if reply.name == "" {
		reply.name = "谷雨"
	}
	if reply.year == "" {
		reply.year = "2017"
	}
	if reply.season == 0 {
		reply.season = 1
	}
	if reply.episodes == nil {
		reply.episodes = []int{2, 3}
	}
	wait := func(r *http.Request, gate <-chan struct{}) bool {
		if gate == nil {
			return true
		}
		select {
		case <-gate:
			return true
		case <-r.Context().Done():
			return false
		}
	}
	ts := makeTS(10)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Referer") != referer {
			t.Errorf("%s Referer = %q, want %q", label, r.Header.Get("Referer"), referer)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		query := r.URL.Query()
		if r.URL.Path == apiPath {
			if query.Get("credential") != label || query.Get("ac") != "detail" {
				t.Errorf("%s API query = %q", label, r.URL.RawQuery)
			}
			if id := query.Get("ids"); id != "" {
				f.details.Add(1)
				defer f.detailDone.Add(1)
				if (id != "4242" && id != "4243") || query.Get("wd") != "" {
					t.Errorf("%s detail query = %q", label, r.URL.RawQuery)
				}
				if !wait(r, detailGate) {
					return
				}
			} else {
				f.searches.Add(1)
				if f.badSearch.Load() {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				if query.Get("wd") == "" {
					t.Errorf("%s missing search keyword", label)
				}
				if !wait(r, searchGate) {
					return
				}
			}
			signature := label
			if f.renewedURL.Load() {
				signature = renewedSignature
			}
			var entries []string
			for _, ep := range reply.episodes {
				entries = append(entries, fmt.Sprintf("S%02dE%02d$http://%s/%d/index.m3u8?signature=%s",
					reply.season, ep, r.Host, ep, signature))
			}
			item := map[string]any{
				"vod_name": reply.name, "vod_year": reply.year, "vod_class": "韩剧",
				"vod_area": "韩国", "vod_play_from": "线路", "vod_play_url": strings.Join(entries, "#"),
			}
			if reply.omitSeason {
				item["vod_play_url"] = strings.NewReplacer(fmt.Sprintf("S%02dE", reply.season), "第", "$", "集$").Replace(strings.Join(entries, "#"))
			}
			if reply.omitYear {
				delete(item, "vod_year")
			}
			if reply.slowLine {
				item["vod_play_from"] = "线路$$$慢线路"
				item["vod_play_url"] = strings.Join(entries, "#") + "$$$" +
					strings.ReplaceAll(strings.Join(entries, "#"), "index.m3u8", "slow.m3u8")
			}
			if reply.id > 0 {
				item["vod_id"] = reply.id
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 1, "list": []any{item}})
			return
		}

		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if len(parts) != 2 {
			http.NotFound(w, r)
			return
		}
		episode, err := strconv.Atoi(parts[0])
		signature := query.Get("signature")
		if err != nil || episode < 1 || episode >= len(f.samples) ||
			(signature != label && (signature != renewedSignature || !f.renewedURL.Load())) {
			t.Errorf("%s media URL = %q", label, r.URL.RequestURI())
			http.NotFound(w, r)
			return
		}
		switch parts[1] {
		case "index.m3u8":
			f.manifests[episode].Add(1)
			if f.badList.Load() {
				http.Error(w, "manifest unavailable", http.StatusBadGateway)
				return
			}
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n")
			if f.encryptFirst.Load() {
				fmt.Fprintf(w, "#EXT-X-KEY:METHOD=AES-128,URI=\"missing.key?signature=%s\"\n", signature)
			}
			fmt.Fprintf(w, "#EXTINF:2,\nfirst.ts?signature=%s\n#EXTINF:2,\nlater.ts?signature=%s\n#EXT-X-ENDLIST\n", signature, signature)
		case "first.ts":
			if f.samples[episode].Add(1) > 1 && !wait(r, reply.sampleAfterFirst) {
				return
			}
			if !wait(r, sampleGate) {
				return
			}
			if signature == renewedSignature && reply.renewedStatus != 0 {
				http.Error(w, "segment unavailable", reply.renewedStatus)
				return
			}
			if f.badSample.Load() {
				http.Error(w, "segment unavailable", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", mimeTS)
			if (f.encryptFirst.Load() || f.unknownFirst.Load()) && !f.tsSignature.Load() {
				_, _ = w.Write(bytes.Repeat([]byte{0xa4}, len(ts)))
				return
			}
			_, _ = w.Write(ts)
		case "later.ts":
			f.later.Add(1)
			if f.badLater.Load() {
				http.Error(w, "segment unavailable", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", mimeTS)
			_, _ = w.Write(ts)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	f.endpoint = cms.Endpoint{API: upstream.URL + apiPath + "?credential=" + label, Referer: referer, SharedID: true}
	return f
}

func startupTestServer(t *testing.T, endpoints ...cms.Endpoint) (*Server, http.Handler, *recordingSink, *bytes.Buffer) {
	t.Helper()
	server := NewServer(func(site string) (cms.Config, bool) {
		return cms.Config{Key: site, Endpoints: endpoints}, site == t.Name()
	})
	server.Sites = []cms.Config{{Key: t.Name(), Endpoints: endpoints}}
	server.LookupTitle = func(_ context.Context, id int64) (*WorkRef, error) {
		return &WorkRef{TMDBID: id, MediaType: "tv", NameZH: "谷雨", Year: 2017, Origin: "KR"}, nil
	}
	sink, logs := &recordingSink{}, &bytes.Buffer{}
	server.Events = sink
	server.Logger = rklog.New(logs, rklog.LevelInfo)
	server.Playback = defaultPlaybackRules()
	return server, server.Handler(), sink, logs
}

func startupGet(handler http.Handler, ctx context.Context, id int64, season, episode int) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/hls?tmdb=%d&season=%d&ep=%d", id, season, episode), nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func waitStartup(t *testing.T, ready func() bool) {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for !ready() {
		select {
		case <-timer.C:
			t.Fatal("timed out waiting for playback requests to overlap")
		case <-ticker.C:
		}
	}
}

func flightWaiters[K comparable, V any](group *flightGroup[K, V]) int {
	group.mu.Lock()
	defer group.mu.Unlock()
	var n int
	for _, call := range group.active {
		n += call.waiters
	}
	return n
}

func TestStartupSharesSearchAndProbesOnlyForTheSameEpisode(t *testing.T) {
	searchGate, sampleGate := make(chan struct{}), make(chan struct{})
	endpoint := newStartupTestEndpoint(t, "shared", startupReply{id: 4242}, searchGate, nil, sampleGate)
	server, handler, _, logs := startupTestServer(t, endpoint.endpoint)

	request := func(ctx context.Context, ep int) <-chan *httptest.ResponseRecorder {
		result := make(chan *httptest.ResponseRecorder, 1)
		go func() { result <- startupGet(handler, ctx, 100, 1, ep) }()
		return result
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	canceled := request(canceledCtx, 2)
	waitStartup(t, func() bool { return endpoint.searches.Load() == 1 })
	second, third := request(context.Background(), 2), request(context.Background(), 3)
	waitStartup(t, func() bool { return flightWaiters(&server.startup.search) == 3 })
	close(searchGate)
	waitStartup(t, func() bool {
		return endpoint.samples[2].Load() == 1 && endpoint.samples[3].Load() == 1 && flightWaiters(&server.startup.probe) == 3
	})
	cancel()
	if rec := <-canceled; rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), failClassCanceled) {
		t.Fatalf("canceled request = %d: %s", rec.Code, rec.Body.String())
	}
	close(sampleGate)
	for ep, rec := range map[int]*httptest.ResponseRecorder{2: <-second, 3: <-third} {
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), fmt.Sprintf("%%2F%d%%2Ffirst.ts", ep)) {
			t.Fatalf("episode %d = %d: %s\n%s", ep, rec.Code, rec.Body.String(), logs.String())
		}
		if endpoint.manifests[ep].Load() != 1 || endpoint.samples[ep].Load() != 1 {
			t.Errorf("episode %d manifests=%d samples=%d, want one of each", ep,
				endpoint.manifests[ep].Load(), endpoint.samples[ep].Load())
		}
	}
	if got := endpoint.searches.Load(); got != 2 {
		t.Errorf("keyword detail requests = %d, want one per episode", got)
	}
}

func TestStartupFlightExpiryAndAbandonment(t *testing.T) {
	var group flightGroup[string, string]
	ctx, cancel := context.WithCancel(context.Background())
	started, stopped := make(chan struct{}), make(chan struct{})
	result := make(chan error, 1)
	go func() {
		_, _, err := group.run(ctx, "key", time.Second, func(work context.Context) (string, error) {
			close(started)
			<-work.Done()
			close(stopped)
			return "canceled URL", work.Err()
		})
		result <- err
	}()
	<-started
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled result: %v", err)
	}
	<-stopped
	for _, expected := range []string{"signed result A", "signed result B"} {
		value, shared, err := group.run(context.Background(), "key", time.Second, func(context.Context) (string, error) {
			return expected, nil
		})
		if value != expected || shared || err != nil {
			t.Fatalf("flight = %q shared=%t err=%v, want new %q", value, shared, err, expected)
		}
	}
	if got := flightWaiters(&group); got != 0 {
		t.Fatalf("%d completed waiters retained", got)
	}
}

func TestStartupSearchFlightIsScopedToWorkSeasonAndConfig(t *testing.T) {
	gate := make(chan struct{})
	endpoint := newStartupTestEndpoint(t, "scopes", startupReply{id: 4242}, gate, nil, nil)
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	server, _, _, _ := startupTestServer(t, endpoint.endpoint)
	cfg := server.Sites[0]
	target := startupTarget{
		work:    WorkRef{TMDBID: 100, MediaType: "tv", NameZH: "谷雨"},
		episode: cms.EpisodeTarget{Season: 1, Episode: 2},
		config:  server.startupConfig(), flights: server.startup,
	}
	otherWork, otherSeason, otherConfig := target, target, target
	otherWork.work.TMDBID++
	otherSeason.episode.Season++
	// The site key and keyword are unchanged but the configuration changed.
	server.Sites[0].Timeout = time.Second
	otherConfig.config = server.startupConfig()
	results := make(chan error, 4)
	for _, scope := range []startupTarget{target, otherWork, otherSeason, otherConfig} {
		go func() {
			_, err := server.searchStartup(context.Background(), cfg, scope, "谷雨")
			results <- err
		}()
	}
	// All four keys need independent flights, even while physical admission
	// limits this endpoint to two concurrent API requests.
	waitStartup(t, func() bool {
		return flightWaiters(&target.flights.search) == 4 && endpoint.searches.Load() == 2
	})
	release()
	for range 4 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if got := endpoint.searches.Load(); got != 4 {
		t.Fatalf("upstream searches = %d, want one per flight key", got)
	}
}

func TestStartupMirrorServesVerifiedEndpointAndKeepsSegmentRetryPinned(t *testing.T) {
	for _, mode := range []string{"playlist", "first segment", "cached first segment"} {
		t.Run(mode, func(t *testing.T) {
			primary := newStartupTestEndpoint(t, "primary", startupReply{id: 4242}, nil, nil, nil)
			mirror := newStartupTestEndpoint(t, "mirror", startupReply{id: 4242}, nil, nil, nil)
			server, handler, sink, logs := startupTestServer(t, primary.endpoint, mirror.endpoint)
			if mode == "cached first segment" {
				first := startupGet(handler, context.Background(), 100, 1, 2)
				if first.Code != http.StatusOK || mirror.details.Load() != 0 {
					t.Fatalf("initial play = %d mirror details=%d: %s", first.Code, mirror.details.Load(), first.Body)
				}
			}
			primary.badList.Store(mode == "playlist")
			primary.badSample.Store(mode != "playlist")
			rec := startupGet(handler, context.Background(), 100, 1, 2)
			if rec.Code != http.StatusOK || rec.Header().Get("X-RK-Sample") != "measured" || !strings.Contains(logs.String(), `"verified":true`) {
				t.Fatalf("expected verified startup on mirror, status=%d: %s\n%s", rec.Code, rec.Body, logs)
			}
			manifest, err := Parse(rec.Body.String(), nil)
			if err != nil || len(manifest.Segments) != 2 {
				t.Fatalf("rewritten manifest = %v: %s", err, rec.Body)
			}
			first := queryOf(t, manifest.Segments[0].URI)
			if first.Get("e") != cms.EndpointToken(mirror.endpoint) || !strings.Contains(first.Get("u"), "signature=mirror") ||
				mirror.details.Load() != 1 || mirror.samples[2].Load() != 1 || mirror.manifests[2].Load() != 1 {
				t.Fatalf("unexpected mirror evidence: %v details=%d manifests=%d samples=%d",
					first, mirror.details.Load(), mirror.manifests[2].Load(), mirror.samples[2].Load())
			}
			if mode == "cached first segment" && primary.samples[2].Load() != 2 {
				t.Fatalf("primary samples=%d, want one per click at the same signed URL", primary.samples[2].Load())
			}
			if len(sink.payloads(t)) != 0 {
				t.Fatal("successful switch emitted play.failed")
			}

			mirror.badLater.Store(true)
			mirrorURL, err := url.Parse(mirror.endpoint.API)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := queryOf(t, manifest.Segments[1].URI).Get("u"),
				mirrorURL.Scheme+"://"+mirrorURL.Host+"/2/later.ts?signature=mirror"; got != want {
				t.Fatalf("segment target = %q, want %q", got, want)
			}
			req := httptest.NewRequest(http.MethodGet, manifest.Segments[1].URI, nil)
			segment := httptest.NewRecorder()
			handler.ServeHTTP(segment, req)
			if segment.Code != http.StatusBadGateway || mirror.later.Load() != int64(server.Playback.SegmentAttempts) ||
				primary.later.Load() != 0 || mirror.details.Load() != 1 {
				t.Fatalf("segment status=%d, mirror requests=%d, primary requests=%d, mirror details=%d",
					segment.Code, mirror.later.Load(), primary.later.Load(), mirror.details.Load())
			}
		})
	}
}

func TestStartupMirrorRequiresSameIDWorkAndCoordinate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply startupReply
		kind  cms.ErrorKind
		class string
	}{
		{"wrong id", startupReply{id: 999}, cms.KindIDMismatch, failClassSearchError},
		{"missing id", startupReply{}, cms.KindIDMismatch, failClassSearchError},
		{"wrong work", startupReply{id: 4242, name: "另一部剧"}, "", failClassAllFiltered},
		{"wrong year", startupReply{id: 4242, year: "2018"}, "", failClassAllFiltered},
		{"wrong season", startupReply{id: 4242, season: 2}, "", failClassSeasonConflict},
		{"wrong episode", startupReply{id: 4242, episodes: []int{3}}, "", failClassNoEpisode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary := newStartupTestEndpoint(t, "primary", startupReply{id: 4242}, nil, nil, nil)
			primary.badSample.Store(true)
			mirror := newStartupTestEndpoint(t, "mirror", tc.reply, nil, nil, nil)
			server, handler, sink, _ := startupTestServer(t, primary.endpoint, mirror.endpoint)

			rec := startupGet(handler, context.Background(), 100, 1, 2)
			if rec.Code != http.StatusBadGateway || mirror.details.Load() != 1 ||
				mirror.manifests[2].Load()+mirror.manifests[3].Load() != 0 {
				t.Fatalf("status=%d mirror details=%d manifest hits=%d: %s", rec.Code, mirror.details.Load(),
					mirror.manifests[2].Load()+mirror.manifests[3].Load(), rec.Body)
			}
			payloads := sink.payloads(t)
			if len(payloads) != 1 || len(payloads[0].Sites) != 2 || payloads[0].Class != failClassNoPlayableLine {
				t.Fatalf("unexpected failure events: %+v", payloads)
			}
			attempts := make(map[string]siteFailure)
			for _, attempt := range payloads[0].Sites {
				attempts[attempt.Endpoint] = attempt
			}
			if got := attempts[cms.EndpointToken(primary.endpoint)]; got.Class != failClassSampleFailed && got.Class != failClassHTTPError {
				t.Errorf("primary attempt = %+v", got)
			}
			if got := attempts[cms.EndpointToken(mirror.endpoint)]; got.Class != tc.class || got.Kind != string(tc.kind) {
				t.Errorf("mirror attempt = %+v, want %s/%s", got, tc.class, tc.kind)
			}
			if tc.kind == cms.KindIDMismatch && cms.New(server.Sites[0]).CanReplayID(mirror.endpoint) {
				t.Error("mirror with a mismatched ID was not revoked")
			}
		})
	}
}

func TestStartupAllMediaMirrorsFailWithEndpointDiagnostics(t *testing.T) {
	primary := newStartupTestEndpoint(t, "primary", startupReply{id: 4242}, nil, nil, nil)
	mirror := newStartupTestEndpoint(t, "mirror", startupReply{id: 4242}, nil, nil, nil)
	primary.badList.Store(true)
	mirror.badSample.Store(true)
	_, handler, sink, _ := startupTestServer(t, primary.endpoint, mirror.endpoint)
	rec := startupGet(handler, context.Background(), 100, 1, 2)
	payloads := sink.payloads(t)
	if rec.Code != http.StatusBadGateway || len(payloads) != 1 || payloads[0].Class != failClassNoPlayableLine {
		t.Fatalf("status=%d events=%+v: %s", rec.Code, payloads, rec.Body)
	}
	attempts := make(map[string]siteFailure)
	for _, attempt := range payloads[0].Sites {
		attempts[attempt.Endpoint] = attempt
	}
	if attempts[cms.EndpointToken(primary.endpoint)].Stage != failStageProbe ||
		attempts[cms.EndpointToken(mirror.endpoint)].Class != failClassHTTPError {
		t.Errorf("missing endpoint/stage diagnostics: %+v", attempts)
	}
	if strings.Contains(rec.Body.String(), "signature=mirror") {
		t.Error("signed URL leaked into error body")
	}
}

func TestStartupSharesSiblingDetailOnlyForSameEpisodeAndRechecksAfterTTL(t *testing.T) {
	detailGate := make(chan struct{})
	primary := newStartupTestEndpoint(t, "primary", startupReply{id: 4242}, nil, nil, nil)
	mirror := newStartupTestEndpoint(t, "mirror", startupReply{id: 4242}, nil, detailGate, nil)
	primary.badList.Store(true)
	server, handler, _, _ := startupTestServer(t, primary.endpoint, mirror.endpoint)
	results := make(chan *httptest.ResponseRecorder, 3)
	for _, episode := range []int{2, 2, 3} {
		go func() { results <- startupGet(handler, context.Background(), 100, 1, episode) }()
	}
	waitStartup(t, func() bool { return flightWaiters(&server.startup.detail) == 3 })
	close(detailGate)
	for range 3 {
		if rec := <-results; rec.Code != http.StatusOK {
			t.Fatalf("status=%d: %s", rec.Code, rec.Body)
		}
	}
	if mirror.details.Load() != 2 || mirror.samples[2].Load() == 0 || mirror.samples[3].Load() != 1 {
		t.Fatalf("mirror details=%d E02 samples=%d E03 samples=%d",
			mirror.details.Load(), mirror.samples[2].Load(), mirror.samples[3].Load())
	}

	server.cache.mu.Lock()
	now := time.Now().Add(2 * server.Playback.EffectiveCacheTTL())
	server.cache.now = func() time.Time { return now }
	server.cache.mu.Unlock()
	previousSamples := mirror.samples[2].Load()
	// U3's CMS cache has its own clock; expire it as well as the selection cache.
	server.cms.ExpireResults(2 * server.Playback.EffectiveCacheTTL())
	rec := startupGet(handler, context.Background(), 100, 1, 2)
	if rec.Code != http.StatusOK || rec.Header().Get("X-RK-Cache") != "miss" ||
		mirror.details.Load() != 3 || mirror.samples[2].Load() != previousSamples+1 {
		t.Fatalf("expired cache status=%d cache=%s details=%d samples=%d", rec.Code, rec.Header().Get("X-RK-Cache"),
			mirror.details.Load(), mirror.samples[2].Load())
	}
}

func TestStartupSegmentVerificationDoesNotJoinPlayerProbe(t *testing.T) {
	sampleGate := make(chan struct{})
	primary := newStartupTestEndpoint(t, "primary", startupReply{id: 4242}, nil, nil, nil)
	mirror := newStartupTestEndpoint(t, "mirror", startupReply{id: 4242}, nil, nil, sampleGate)
	primary.badList.Store(true)
	server, handler, _, _ := startupTestServer(t, primary.endpoint, mirror.endpoint)
	verifier := NewServer(nil)
	verifier.Sites = server.Sites
	verifier.Client = server.Client
	verifier.Playback = server.Playback
	verifier.CMSPurpose = cms.PurposeBackground
	started := make(chan *httptest.ResponseRecorder, 1)
	go func() { started <- startupGet(handler, context.Background(), 100, 1, 2) }()
	waitStartup(t, func() bool { return mirror.samples[2].Load() == 1 })

	verified := make(chan error, 1)
	go func() {
		// The production verifier is a separate background server. It must not
		// join the player's in-flight media probe or mutate the player's cache.
		evidence, err := verifier.VerifyEpisodeSegmentTarget(context.Background(), verifier.Sites[0], SegmentTarget{
			VodID: 4242, Season: 1, Episode: 2, Line: "线路", Endpoint: cms.EndpointToken(mirror.endpoint),
		})
		if err == nil && !evidence.Recovers() {
			err = fmt.Errorf("verification failed: %+v", evidence)
		}
		verified <- err
	}()
	waitStartup(t, func() bool { return mirror.samples[2].Load() == 2 && mirror.details.Load() == 2 })
	close(sampleGate)
	if err := <-verified; err != nil {
		t.Fatal(err)
	}
	if rec := <-started; rec.Code != http.StatusOK {
		t.Fatalf("player status=%d: %s", rec.Code, rec.Body)
	}
}

func TestStartupProbesKeepWorkAndCoordinatesSeparateForIdenticalURLs(t *testing.T) {
	sampleGate := make(chan struct{})
	endpoint := newStartupTestEndpoint(t, "scoped-media", startupReply{id: 4242}, nil, nil, sampleGate)
	server, _, _, _ := startupTestServer(t, endpoint.endpoint)
	cfg := server.Sites[0].ForEndpoint(endpoint.endpoint)
	origin, _, _ := strings.Cut(endpoint.endpoint.API, "/api/")
	line := candidateLine{Site: cfg.Key, Endpoint: endpoint.endpoint, VodID: 4242, URL: origin + "/2/index.m3u8?signature=scoped-media"}
	target := startupTarget{work: WorkRef{TMDBID: 100}, episode: cms.EpisodeTarget{Season: 1, Episode: 2}, flights: server.startup}
	otherSeason, otherEpisode, otherWork := target, target, target
	otherSeason.episode.Season++
	otherEpisode.episode.Episode++
	otherWork.work.TMDBID++
	results := make(chan lineMetrics, 4)
	for _, scope := range []startupTarget{target, otherSeason, otherEpisode, otherWork} {
		go func() { sample, _ := server.probeStartup(context.Background(), cfg, scope, line); results <- sample }()
	}
	waitStartup(t, func() bool { return endpoint.samples[2].Load() == 4 })
	close(sampleGate)
	for range 4 {
		if result := <-results; !result.Verified || result.SharedSample {
			t.Fatalf("expected an independent probe, result=%+v", result)
		}
	}
}

func TestStartupMirrorDoesNotWaitForSlowSite(t *testing.T) {
	primary := newStartupTestEndpoint(t, "primary", startupReply{id: 4242}, nil, nil, nil)
	mirror := newStartupTestEndpoint(t, "mirror", startupReply{id: 4242}, nil, nil, nil)
	slow := newStartupTestEndpoint(t, "slow", startupReply{id: 4242}, nil, nil, make(chan struct{}))
	primary.badList.Store(true)
	server, handler, _, _ := startupTestServer(t, primary.endpoint, mirror.endpoint)
	server.Sites = append(server.Sites, cms.Config{Key: "slow", Endpoints: []cms.Endpoint{slow.endpoint}})
	server.Playback.Budget = 600 * time.Millisecond
	rec := startupGet(handler, context.Background(), 100, 1, 2)
	if rec.Code != http.StatusOK || mirror.samples[2].Load() != 1 || slow.samples[2].Load() != 1 {
		t.Fatalf("status=%d mirror samples=%d slow site samples=%d: %s", rec.Code,
			mirror.samples[2].Load(), slow.samples[2].Load(), rec.Body)
	}
}

func TestStartupMirrorStillAppearsInDiagnosticsAtBudgetExpiry(t *testing.T) {
	primary := newStartupTestEndpoint(t, "primary", startupReply{id: 4242}, nil, nil, nil)
	mirror := newStartupTestEndpoint(t, "timeout", startupReply{id: 4242}, nil, make(chan struct{}), nil)
	primary.badList.Store(true)
	server, handler, sink, _ := startupTestServer(t, primary.endpoint, mirror.endpoint)
	server.Playback.Budget = 400 * time.Millisecond
	rec := startupGet(handler, context.Background(), 100, 1, 2)
	payloads := sink.payloads(t)
	if rec.Code != http.StatusBadGateway || len(payloads) != 1 || payloads[0].Class != failClassTimeout || mirror.details.Load() != 1 {
		t.Fatalf("status=%d mirror details=%d events=%+v: %s", rec.Code, mirror.details.Load(), payloads, rec.Body)
	}
	for _, attempt := range payloads[0].Sites {
		if attempt.Endpoint == cms.EndpointToken(mirror.endpoint) && attempt.Class == failClassTimeout {
			return
		}
	}
	t.Fatalf("timed-out mirror missing from event: %+v", payloads[0].Sites)
}

func TestStartupMirrorSkipsUnsharedEndpointAndTriesNextSharedEndpoint(t *testing.T) {
	primary := newStartupTestEndpoint(t, "primary", startupReply{id: 4242}, nil, nil, nil)
	unshared := newStartupTestEndpoint(t, "unshared", startupReply{id: 4242}, nil, nil, nil)
	broken := newStartupTestEndpoint(t, "broken", startupReply{id: 4242}, nil, nil, nil)
	healthy := newStartupTestEndpoint(t, "healthy", startupReply{id: 4242}, nil, nil, nil)
	primary.badList.Store(true)
	unshared.endpoint.SharedID = false
	broken.badSample.Store(true)
	_, handler, _, _ := startupTestServer(t, primary.endpoint, unshared.endpoint, broken.endpoint, healthy.endpoint)
	rec := startupGet(handler, context.Background(), 100, 1, 2)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "e="+cms.EndpointToken(healthy.endpoint)) ||
		unshared.details.Load() != 0 || broken.samples[2].Load() != 1 || healthy.samples[2].Load() != 1 {
		t.Fatalf("status=%d unshared details=%d broken samples=%d healthy samples=%d: %s",
			rec.Code, unshared.details.Load(), broken.samples[2].Load(), healthy.samples[2].Load(), rec.Body)
	}
}

func TestStartupRejectsMediaFromUnknownEndpoint(t *testing.T) {
	configured := newStartupTestEndpoint(t, "configured", startupReply{id: 4242}, nil, nil, nil)
	foreign := newStartupTestEndpoint(t, "foreign", startupReply{id: 4242}, nil, nil, nil)
	server, handler, sink, _ := startupTestServer(t, configured.endpoint)
	server.NewClient = func(cfg cms.Config) *cms.Client {
		return cms.New(cfg.ForEndpoint(foreign.endpoint))
	}
	rec := startupGet(handler, context.Background(), 100, 1, 2)
	payloads := sink.payloads(t)
	if rec.Code != http.StatusBadGateway || foreign.searches.Load() != 1 || foreign.manifests[2].Load() != 0 ||
		len(payloads) != 1 || len(payloads[0].Sites) != 1 || payloads[0].Sites[0].Endpoint != cms.EndpointToken(foreign.endpoint) {
		t.Fatalf("status=%d foreign searches=%d manifests=%d events=%+v: %s", rec.Code, foreign.searches.Load(),
			foreign.manifests[2].Load(), payloads, rec.Body)
	}
}

func revokeStartupSource(t *testing.T, server *Server, endpoint cms.Endpoint) {
	t.Helper()
	client := cms.New(server.Sites[0].ForEndpoint(endpoint))
	_, err := client.DetailByID(context.Background(), 4243)
	if err == nil || client.CanReplayID(endpoint) {
		t.Fatalf("fixture failed to revoke endpoint on mismatched detail: %v", err)
	}
}

func TestStartupCachedLineRejectsSourceRevokedDuringProbe(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		derived, sampleFails bool
	}{
		{name: "primary"},
		{name: "mirror", derived: true},
		{name: "mirror_with_sample_failure", derived: true, sampleFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			secondSample := make(chan struct{})
			sourceReply, mirrorReply := startupReply{id: 4242}, startupReply{id: 4242}
			if tc.derived {
				mirrorReply.sampleAfterFirst = secondSample
			} else {
				sourceReply.sampleAfterFirst = secondSample
			}
			primary := newStartupTestEndpoint(t, "primary", sourceReply, nil, nil, nil)
			mirror := newStartupTestEndpoint(t, "mirror", mirrorReply, nil, nil, nil)
			primary.badList.Store(tc.derived)
			selected := primary
			if tc.derived {
				selected = mirror
			}
			server, handler, sink, _ := startupTestServer(t, primary.endpoint, mirror.endpoint)
			first := startupGet(handler, context.Background(), 100, 1, 2)
			if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), "e="+cms.EndpointToken(selected.endpoint)) {
				t.Fatalf("failed to prime cache: %d %s", first.Code, first.Body)
			}
			// Isolate the cached response from an independent keyword search and
			// force the post-revocation re-search past U3's positive cache.
			server.cms.ExpireResults(2 * server.Playback.EffectiveCacheTTL())
			mirror.badSearch.Store(true)
			primary.badSearch.Store(tc.sampleFails)
			selected.badSample.Store(tc.sampleFails)
			response := make(chan *httptest.ResponseRecorder, 1)
			go func() { response <- startupGet(handler, context.Background(), 100, 1, 2) }()
			waitStartup(t, func() bool { return selected.samples[2].Load() == 2 })
			revokeStartupSource(t, server, primary.endpoint)
			close(secondSample)
			if rec := <-response; rec.Code != http.StatusBadGateway {
				t.Fatalf("cached line returned %d after its source was revoked: %s", rec.Code, rec.Body)
			}
			if tc.sampleFails {
				payloads := sink.payloads(t)
				if len(payloads) != 1 {
					t.Fatalf("failure events = %d, want one", len(payloads))
				}
				var samples, revocations, searchFailures int
				for _, failure := range payloads[0].Sites {
					switch {
					case cachedStartupSampleFailure(failure, t.Name(), cms.EndpointToken(mirror.endpoint)) && strings.Contains(failure.Detail, "HTTP 403") && (failure.Class == failClassSampleFailed || failure.Class == failClassHTTPError):
						samples++
					case failure.Site == t.Name() && failure.Endpoint == cms.EndpointToken(primary.endpoint) &&
						failure.VodID == 4242 && failure.Stage == failStageMatch && failure.Class == failClassIDSpaceUnconfirmed:
						revocations++
					case failure.Stage == failStageSearch && failure.Kind == string(cms.KindAccessDenied):
						searchFailures++
					}
				}
				if samples != 1 || revocations != 1 || searchFailures == 0 {
					t.Errorf("want one mirror HTTP 403 sample_failed, one source ID revocation, and CMS search failure: %+v", payloads[0].Sites)
				}
			}
		})
	}
}

func TestStartupRevokedSourceDoesNotSendIDToNextSibling(t *testing.T) {
	sampleGate := make(chan struct{})
	primary := newStartupTestEndpoint(t, "primary", startupReply{id: 4242}, nil, nil, nil)
	broken := newStartupTestEndpoint(t, "broken", startupReply{id: 4242}, nil, nil, sampleGate)
	next := newStartupTestEndpoint(t, "next", startupReply{id: 4242}, nil, nil, nil)
	primary.badList.Store(true)
	broken.badSample.Store(true)
	server, handler, _, _ := startupTestServer(t, primary.endpoint, broken.endpoint, next.endpoint)
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() { response <- startupGet(handler, context.Background(), 100, 1, 2) }()
	waitStartup(t, func() bool { return broken.samples[2].Load() == 1 })
	revokeStartupSource(t, server, primary.endpoint)
	close(sampleGate)
	if rec := <-response; rec.Code != http.StatusBadGateway || next.details.Load() != 0 {
		t.Fatalf("status=%d next sibling got %d detail request(s): %s", rec.Code, next.details.Load(), rec.Body)
	}
}

func TestStartupMirrorRequiresMatchingYearEvidence(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply startupReply
		want  int
	}{
		{"title year conflict", startupReply{id: 4242, name: "谷雨（２０２５）", omitYear: true}, http.StatusBadGateway},
		{"title and field conflict", startupReply{id: 4242, name: "谷雨 [2025]"}, http.StatusBadGateway},
		{"missing year", startupReply{id: 4242, omitYear: true}, http.StatusBadGateway},
		{"matching title year", startupReply{id: 4242, name: "谷雨 (2017)", omitYear: true}, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary := newStartupTestEndpoint(t, "primary", startupReply{id: 4242}, nil, nil, nil)
			mirror := newStartupTestEndpoint(t, "mirror", tc.reply, nil, nil, nil)
			primary.badList.Store(true)
			_, handler, _, _ := startupTestServer(t, primary.endpoint, mirror.endpoint)
			rec := startupGet(handler, context.Background(), 100, 1, 2)
			if rec.Code != tc.want || tc.want == http.StatusBadGateway && mirror.manifests[2].Load() != 0 {
				t.Fatalf("status=%d want=%d mirror manifests=%d: %s", rec.Code, tc.want, mirror.manifests[2].Load(), rec.Body)
			}
		})
	}
}

type startupRoundTripFunc func(*http.Request) (*http.Response, error)

func (f startupRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestStartupStopsMirrorAfterFirstAcceptedLine(t *testing.T) {
	primary := newStartupTestEndpoint(t, "primary", startupReply{id: 4242}, nil, nil, nil)
	mirror := newStartupTestEndpoint(t, "mirror", startupReply{id: 4242, slowLine: true}, nil, nil, nil)
	primary.badList.Store(true)
	server, _, _, _ := startupTestServer(t, primary.endpoint, mirror.endpoint)
	slowEntered, releaseSlow := make(chan struct{}), make(chan struct{})
	defer close(releaseSlow)
	server.Client.Transport = startupRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/slow.m3u8") {
			close(slowEntered)
			<-releaseSlow
			return nil, r.Context().Err()
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	server.Playback.Budget = 500 * time.Millisecond
	work, _ := server.LookupTitle(context.Background(), 100)
	selected, err := server.SelectStable(context.Background(), work, 1, 2)
	if err != nil || selected == nil || !selected.Verified || selected.Line.Endpoint != mirror.endpoint {
		t.Fatalf("verified mirror lost before selection: %+v, %v", selected, err)
	}
	select {
	case <-slowEntered:
		t.Fatal("later mirror line reached transport after acceptance")
	default:
	}
}

func TestMeasureAllLatePrimaryProducerCannotBlockAfterCollectorExits(t *testing.T) {
	var configs []cms.Config
	var lines []candidateLine
	var mirrors []*startupTestEndpoint
	for i := 0; i < 3; i++ {
		primary := newStartupTestEndpoint(t, fmt.Sprintf("queued-primary-%d", i), startupReply{id: 4242}, nil, nil, nil)
		primary.badList.Store(true)
		mirror := newStartupTestEndpoint(t, fmt.Sprintf("queued-mirror-%d", i), startupReply{id: 4243}, nil, make(chan struct{}), nil)
		mirrors = append(mirrors, mirror)
		key := fmt.Sprintf("queued-site-%d", i)
		cfg := cms.Config{Key: key, Endpoints: []cms.Endpoint{primary.endpoint, mirror.endpoint}}
		configs = append(configs, cfg)
		lines = append(lines, candidateLine{Site: key, VodID: 4242, VodName: "谷雨", VodYear: 2017,
			SearchTitle: "谷雨", LineName: "线路", EpisodeName: "第02集", Endpoint: primary.endpoint,
			URL: startupPlaylistURL(primary.endpoint, fmt.Sprintf("queued-primary-%d", i))})
	}

	delayed := newStartupTestEndpoint(t, "queued-late-primary", startupReply{id: 4242}, nil, nil, nil)
	delayedURL, err := url.Parse(startupPlaylistURL(delayed.endpoint, "queued-late-primary"))
	if err != nil {
		t.Fatal(err)
	}
	enteredLate, releaseLate := make(chan struct{}), make(chan struct{})
	var releaseLateOnce sync.Once
	defer releaseLateOnce.Do(func() { close(releaseLate) })
	transport := startupRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == delayedURL.Host && r.URL.Path == delayedURL.Path {
			close(enteredLate)
			<-releaseLate
			return nil, fmt.Errorf("released late probe")
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	lateKey := "queued-late-site"
	configs = append(configs, cms.Config{Key: lateKey, Endpoints: []cms.Endpoint{delayed.endpoint}})
	lines = append(lines, candidateLine{Site: lateKey, VodID: 4242, VodName: "谷雨", VodYear: 2017,
		SearchTitle: "谷雨", LineName: "线路", EpisodeName: "第02集", Endpoint: delayed.endpoint,
		URL: startupPlaylistURL(delayed.endpoint, "queued-late-primary")})

	bySite := make(map[string]cms.Config, len(configs))
	for _, cfg := range configs {
		bySite[cfg.Key] = cfg
	}
	server := NewServer(func(site string) (cms.Config, bool) {
		cfg, ok := bySite[site]
		return cfg, ok
	})
	server.Sites = configs
	server.Client.Transport = transport
	rules := defaultPlaybackRules()
	rules.MediaConcurrency = len(lines)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	target := startupTarget{
		work:    WorkRef{TMDBID: 100, MediaType: "tv", NameZH: "谷雨", Year: 2017},
		episode: cms.EpisodeTarget{Season: 1, Episode: 2},
	}
	collected := make(chan struct{})
	var gotMetrics []lineMetrics
	var gotFailures []siteFailure
	go func() {
		gotMetrics, gotFailures, _ = server.measureAllWithDiagnostics(ctx, target, lines, rules)
		close(collected)
	}()

	waitStartup(t, func() bool {
		count := 0
		for _, mirror := range mirrors {
			count += int(mirror.details.Load())
		}
		return count == len(mirrors)
	})
	select {
	case <-enteredLate:
	case <-time.After(2 * time.Second):
		t.Fatal("late primary probe did not enter its gate")
	}
	cancel()
	select {
	case <-collected:
	case <-time.After(2 * time.Second):
		t.Fatal("collector did not leave after cancellation")
	}
	waitStartup(t, func() bool {
		for _, mirror := range mirrors {
			if mirror.detailDone.Load() == 0 {
				return false
			}
		}
		return true
	})
	time.Sleep(25 * time.Millisecond)
	releaseLateOnce.Do(func() { close(releaseLate) })

	deadline := time.Now().Add(250 * time.Millisecond)
	for time.Now().Before(deadline) {
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		stack := string(buf[:n])
		for _, goroutine := range strings.Split(stack, "\n\n") {
			if strings.Contains(goroutine, "selectionRound") && strings.Contains(goroutine, "[chan send]") {
				t.Fatalf("measureAll producer is blocked sending after collector exit; metrics=%d failures=%d\n%s",
					len(gotMetrics), len(gotFailures), goroutine)
			}
		}
		time.Sleep(time.Millisecond)
	}
}

func startupPlaylistURL(endpoint cms.Endpoint, label string) string {
	u, _ := url.Parse(endpoint.API)
	return fmt.Sprintf("http://%s/2/index.m3u8?signature=%s", u.Host, label)
}

func TestStartupExpiredFlightDoesNotAcceptAnotherWaiter(t *testing.T) {
	var group flightGroup[string, string]
	expired, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	go func() {
		_, _, _ = group.run(context.Background(), "same-key", 10*time.Millisecond, func(work context.Context) (string, error) {
			<-work.Done()
			close(expired)
			<-release
			return "", work.Err()
		})
	}()
	<-expired
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	value, shared, err := group.run(ctx, "same-key", time.Second, func(context.Context) (string, error) {
		return "fresh", nil
	})
	if value != "fresh" || shared || err != nil {
		t.Fatalf("joined expired upstream: value=%q shared=%t err=%v", value, shared, err)
	}
}

func TestStartupCacheTriesCrossSiteBackupWhenCMSIsDown(t *testing.T) {
	primary := newStartupTestEndpoint(t, "primary", startupReply{id: 4242}, nil, nil, nil)
	mirror := newStartupTestEndpoint(t, "mirror", startupReply{id: 4242}, nil, nil, nil)
	backup := newStartupTestEndpoint(t, "backup", startupReply{id: 4242}, nil, nil, nil)
	server, handler, _, _ := startupTestServer(t, primary.endpoint, mirror.endpoint)
	server.Sites = append(server.Sites, cms.Config{Key: "backup", Endpoints: []cms.Endpoint{backup.endpoint}})
	server.Playback.Weights = config.PlaybackWeights{Health: 1}
	server.Playback.PreferSites = []string{t.Name()}
	first := startupGet(handler, context.Background(), 100, 1, 2)
	if first.Code != http.StatusOK || !strings.HasPrefix(first.Header().Get("X-RK-Selected"), t.Name()+"|") {
		t.Fatalf("failed to prime preferred line: %d %q", first.Code, first.Header().Get("X-RK-Selected"))
	}
	primary.badSample.Store(true)
	primary.badSearch.Store(true)
	mirror.badSearch.Store(true)
	backup.badSearch.Store(true)
	rec := startupGet(handler, context.Background(), 100, 1, 2)
	if rec.Code != http.StatusOK || rec.Header().Get("X-RK-Cache") != "hit" ||
		!strings.Contains(rec.Body.String(), "e="+cms.EndpointToken(backup.endpoint)) ||
		primary.searches.Load() != 1 || backup.searches.Load() != 1 || backup.manifests[2].Load() != 2 {
		t.Fatalf("status=%d cache=%q backup manifests=%d: %s", rec.Code, rec.Header().Get("X-RK-Cache"), backup.manifests[2].Load(), rec.Body)
	}
}

func TestStartupCachedMirrorRequiresVerifiedFirstSegment(t *testing.T) {
	for _, tc := range []struct {
		name         string
		encrypted    bool
		tsSignature  bool
		sampleError  bool
		backup       bool
		failureClass string
	}{
		{name: "missing_key", encrypted: true, failureClass: failClassMediaUnverified},
		{name: "missing_key_with_ts_signature", encrypted: true, tsSignature: true, failureClass: failClassMediaUnverified},
		{name: "missing_key_with_backup", encrypted: true, backup: true, failureClass: failClassMediaUnverified},
		{name: "unknown_container_with_backup", backup: true, failureClass: failClassMediaUnverified},
		{name: "sample_error_with_backup", sampleError: true, backup: true, failureClass: failClassHTTPError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary := newStartupTestEndpoint(t, "primary", startupReply{id: 4242}, nil, nil, nil)
			mirror := newStartupTestEndpoint(t, "mirror", startupReply{id: 4242}, nil, nil, nil)
			primary.badList.Store(true)
			server, handler, sink, logs := startupTestServer(t, primary.endpoint, mirror.endpoint)
			var backup *startupTestEndpoint
			if tc.backup {
				backup = newStartupTestEndpoint(t, "backup", startupReply{id: 4242}, nil, nil, nil)
				server.Sites = append(server.Sites, cms.Config{Key: "backup", Endpoints: []cms.Endpoint{backup.endpoint}})
				server.Playback.Weights = config.PlaybackWeights{Health: 1}
				server.Playback.PreferSites = []string{t.Name()}
			}
			first := startupGet(handler, context.Background(), 100, 1, 2)
			if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), "e="+cms.EndpointToken(mirror.endpoint)) {
				t.Fatalf("initial mirror play = %d: %s", first.Code, first.Body)
			}

			mirror.encryptFirst.Store(tc.encrypted)
			mirror.unknownFirst.Store(!tc.encrypted)
			mirror.tsSignature.Store(tc.tsSignature)
			mirror.badSample.Store(tc.sampleError)
			replay := startupGet(handler, context.Background(), 100, 1, 2)
			if replay.Code == http.StatusOK && strings.Contains(replay.Body.String(), "e="+cms.EndpointToken(mirror.endpoint)) {
				manifest, err := Parse(replay.Body.String(), nil)
				if err != nil || len(manifest.Segments) == 0 {
					t.Fatalf("cached manifest = %s, parse error = %v", replay.Body, err)
				}
				segment := httptest.NewRecorder()
				handler.ServeHTTP(segment, httptest.NewRequest(http.MethodGet, manifest.Segments[0].URI, nil))
				t.Errorf("served unverified cached mirror: manifest HTTP %d, first segment HTTP %d, cache=%q",
					replay.Code, segment.Code, replay.Header().Get("X-RK-Cache"))
			}

			if tc.backup {
				if replay.Code != http.StatusOK || replay.Header().Get("X-RK-Cache") != "hit" ||
					!strings.Contains(replay.Body.String(), "e="+cms.EndpointToken(backup.endpoint)) {
					t.Fatalf("expected cross-site cache backup, got %d cache=%q: %s",
						replay.Code, replay.Header().Get("X-RK-Cache"), replay.Body)
				}
				if primary.searches.Load() != 1 || backup.searches.Load() != 1 || mirror.details.Load() != 1 {
					t.Error("cache backup restarted CMS discovery")
				}
				if !strings.Contains(logs.String(), tc.failureClass) {
					t.Error("selection log lost the mirror's failed probe classification")
				}
				if len(sink.payloads(t)) != 0 {
					t.Error("successful cache fallback emitted play.failed")
				}
				return
			}

			// The same episode must be rejected with an empty cache as well.
			cold := startupGet(server.Handler(), context.Background(), 100, 1, 2)
			if replay.Code != http.StatusBadGateway || cold.Code != http.StatusBadGateway {
				t.Errorf("unverified first segment: cache replay HTTP %d, cold selection HTTP %d, want both 502",
					replay.Code, cold.Code)
			}
			payloads := sink.payloads(t)
			if len(payloads) != 2 {
				t.Fatalf("failure events = %d, want replay and cold failure", len(payloads))
			}
			for _, payload := range payloads {
				found := false
				for _, failure := range payload.Sites {
					if failure.Endpoint == cms.EndpointToken(mirror.endpoint) &&
						failure.Stage == failStageSample && failure.Class == tc.failureClass {
						found = true
					}
				}
				if !found {
					t.Errorf("failure event omitted the mirror sample diagnosis: %+v", payload.Sites)
				}
			}
		})
	}
}

func TestStartupCachedMirrorFailureSurvivesReselection(t *testing.T) {
	for _, tc := range []struct {
		name          string
		searchFails   bool
		renewedStatus int
		want403       int
		want404       int
	}{
		{name: "search_failure", searchFails: true, want403: 1},
		{name: "reuse_same_probe", want403: 1},
		{name: "renewed_signature_same_status", renewedStatus: http.StatusForbidden, want403: 2},
		{name: "renewed_signature_different_status", renewedStatus: http.StatusNotFound, want403: 1, want404: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary := newStartupTestEndpoint(t, "primary", startupReply{id: 4242}, nil, nil, nil)
			mirror := newStartupTestEndpoint(t, "mirror", startupReply{id: 4242, renewedStatus: tc.renewedStatus}, nil, nil, nil)
			primary.badList.Store(true)
			server, handler, sink, _ := startupTestServer(t, primary.endpoint, mirror.endpoint)
			first := startupGet(handler, context.Background(), 100, 1, 2)
			token := cms.EndpointToken(mirror.endpoint)
			if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), "e="+token) {
				t.Fatalf("initial mirror play = %d: %s", first.Code, first.Body)
			}

			server.cms.ExpireResults(2 * server.Playback.EffectiveCacheTTL())
			mirror.badSample.Store(true)
			mirror.renewedURL.Store(tc.renewedStatus != 0)
			primary.badSearch.Store(tc.searchFails)
			mirror.badSearch.Store(tc.searchFails)
			replay := startupGet(handler, context.Background(), 100, 1, 2)
			wantSamples := int64(2)
			if tc.renewedStatus != 0 {
				wantSamples++
			}
			if replay.Code != http.StatusBadGateway || mirror.samples[2].Load() != wantSamples || primary.searches.Load() != 2 {
				t.Fatalf("replay=%d mirror samples=%d primary searches=%d: %s",
					replay.Code, mirror.samples[2].Load(), primary.searches.Load(), replay.Body)
			}
			payloads := sink.payloads(t)
			if len(payloads) != 1 {
				t.Fatalf("failure events = %d, want one", len(payloads))
			}
			var sample403, sample404 int
			var cmsFailure bool
			for _, failure := range payloads[0].Sites {
				if cachedStartupSampleFailure(failure, t.Name(), token) {
					switch {
					case strings.Contains(failure.Detail, "HTTP 403"):
						sample403++
					case strings.Contains(failure.Detail, "HTTP 404"):
						sample404++
					}
				}
				if failure.Stage == failStageSearch && failure.Kind == string(cms.KindAccessDenied) {
					cmsFailure = true
				}
			}
			if sample403 != tc.want403 || sample404 != tc.want404 || cmsFailure != tc.searchFails {
				t.Errorf("want %d HTTP 403 and %d HTTP 404 sample_failed rows, CMS search failure=%t: %+v",
					tc.want403, tc.want404, tc.searchFails, payloads[0].Sites)
			}
		})
	}
}

func cachedStartupSampleFailure(failure siteFailure, site, endpoint string) bool {
	return failure.Site == site && failure.Endpoint == endpoint && failure.Line == "线路" && failure.VodID == 4242 &&
		failure.Stage == failStageSample && (failure.Class == failClassSampleFailed || failure.Class == failClassHTTPError)
}

func TestMirrorSeasonTwoNeedsExplicitEvidence(t *testing.T) {
	for _, omit := range []bool{false, true} {
		t.Run(fmt.Sprintf("omit=%t", omit), func(t *testing.T) {
			primary := newStartupTestEndpoint(t, "primary", startupReply{id: 4242, name: "谷雨 第2季", season: 2}, nil, nil, nil)
			primary.badList.Store(true)
			name := "谷雨 第2季"
			if omit {
				name = "谷雨"
			}
			mirror := newStartupTestEndpoint(t, "mirror", startupReply{id: 4242, name: name, season: 2, omitSeason: omit}, nil, nil, nil)
			_, handler, _, _ := startupTestServer(t, primary.endpoint, mirror.endpoint)
			rec := startupGet(handler, context.Background(), 100, 2, 2)
			if mirror.details.Load() != 1 || omit && (rec.Code != http.StatusBadGateway || mirror.manifests[2].Load() != 0) || !omit && (rec.Code != http.StatusOK || mirror.samples[2].Load() != 1) {
				t.Fatalf("detail=%d manifest=%d status=%d: %s", mirror.details.Load(), mirror.manifests[2].Load(), rec.Code, rec.Body)
			}
		})
	}
}

func TestFreshMirrorRequiresVerifiedContainer(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		t.Run(fmt.Sprintf("encrypted=%t", encrypted), func(t *testing.T) {
			primary := newStartupTestEndpoint(t, "primary", startupReply{id: 4242}, nil, nil, nil)
			primary.badList.Store(true)
			mirror := newStartupTestEndpoint(t, "mirror", startupReply{id: 4242}, nil, nil, nil)
			mirror.encryptFirst.Store(encrypted)
			mirror.tsSignature.Store(encrypted)
			mirror.unknownFirst.Store(!encrypted)
			_, handler, sink, _ := startupTestServer(t, primary.endpoint, mirror.endpoint)
			rec := startupGet(handler, context.Background(), 100, 1, 2)
			if rec.Code != http.StatusBadGateway || mirror.samples[2].Load() != 1 {
				t.Fatalf("samples=%d status=%d", mirror.samples[2].Load(), rec.Code)
			}
			for _, event := range sink.payloads(t) {
				for _, f := range event.Sites {
					if f.Endpoint == cms.EndpointToken(mirror.endpoint) && f.Class == failClassMediaUnverified {
						return
					}
				}
			}
			t.Fatal("missing unverified mirror diagnosis")
		})
	}
}
