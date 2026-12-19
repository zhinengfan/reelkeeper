package play

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

type scheduleSite struct {
	label      string
	entered    chan struct{}
	release    chan struct{}
	hits       atomic.Int32
	segmentURI string
	canceled   atomic.Int32
}

func scheduleHTTPServer(t *testing.T, sites ...*scheduleSite) *httptest.Server {
	t.Helper()
	byLabel := make(map[string]*scheduleSite)
	for _, site := range sites {
		byLabel[site.label] = site
	}
	var origin string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		site := byLabel[parts[0]]
		if site == nil {
			http.NotFound(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			w.Header().Set("Content-Type", mimePlaylist)
			segmentURI := site.segmentURI
			if segmentURI == "" {
				segmentURI = origin + "/" + site.label + "/seg.ts"
			}
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXTINF:2,\n%s\n#EXT-X-ENDLIST\n", segmentURI)
			return
		}
		if strings.HasSuffix(r.URL.Path, ".ts") {
			site.hits.Add(1)
			site.entered <- struct{}{}
			select {
			case <-site.release:
			case <-r.Context().Done():
				site.canceled.Add(1)
				return
			}
			w.Header().Set("Content-Type", mimeTS)
			_, _ = w.Write(fakeTSBody(256 << 10))
			return
		}
		http.NotFound(w, r)
	}))
	origin = srv.URL
	t.Cleanup(srv.Close)
	return srv
}

func newScheduleSite(label string) *scheduleSite {
	return &scheduleSite{label: label, entered: make(chan struct{}, 16), release: make(chan struct{})}
}

// schedulePlaybackRules keeps these tests about scheduling rather than the
// machine's current load. Slow probes stay blocked until their test releases
// them or the caller's shorter budget expires.
func schedulePlaybackRules() config.PlaybackRules {
	rules := defaultPlaybackRules().WithDefaults()
	rules.RequestTimeout = 3 * time.Second
	rules.TargetTTFB = 2 * time.Second
	rules.TargetThroughputKBps = 1
	return rules
}

func scheduleMetrics(label, raw string) lineMetrics {
	parsed, _ := url.Parse(raw)
	return lineMetrics{Line: candidateLine{Site: label, URL: raw}, PlaylistOK: true, Sampled: true, Verified: true,
		TTFB: 10 * time.Millisecond, ThroughputKBps: 10000,
		Playlist: &Playlist{Segments: []Segment{{URI: parsed.Scheme + "://" + parsed.Host + "/seg.ts"}}}}
}

func TestFairScheduleAndQuorumRules(t *testing.T) {
	lines := []candidateLine{
		{Site: "a", LineName: "a1", URL: "https://a.test/1.m3u8"},
		{Site: "a", LineName: "a2", URL: "https://a.test/2.m3u8"},
		{Site: "b", LineName: "b1", URL: "https://b.test/1.m3u8"},
		{Site: "b", LineName: "b2", URL: "https://b.test/2.m3u8"},
		{Site: "c", LineName: "c1", URL: "https://c.test/1.m3u8"},
	}
	ordered := fairSchedule(lines)
	for i, want := range []string{"a1", "b1", "c1", "a2", "b2"} {
		if ordered[i].LineName != want {
			t.Fatalf("fair order[%d]=%s, want %s", i, ordered[i].LineName, want)
		}
	}
	rules := defaultPlaybackRules().WithDefaults()
	metrics := []lineMetrics{scheduleMetrics("a", "https://a.test/1.m3u8"), scheduleMetrics("b", "https://b.test/1.m3u8")}
	states := make(map[string]lineState)
	for i := range metrics {
		metrics[i].Line.Endpoint.API = fmt.Sprintf("https://api-%d.test", i)
		metrics[i].Playlist.Segments[0].URI = fmt.Sprintf("https://media-%d.test/seg.ts", i)
		states[lineMemoryKey(metrics[i].Line)] = lineState{}
	}
	if got := verifiedQuorumCount(metrics, states, rules, false); got != 2 {
		t.Fatalf("cross-site quorum=%d, want 2", got)
	}
	metrics[1].Line.Site = "a"
	metrics[1].Line.Endpoint.API = "https://api-other.test"
	states[lineMemoryKey(metrics[1].Line)] = lineState{}
	if got := verifiedQuorumCount(metrics, states, rules, true); got != 2 {
		t.Fatalf("single-site distinct endpoint+URL quorum=%d, want 2", got)
	}
	if got := verifiedQuorumCount(metrics, states, rules, false); got != 0 {
		t.Fatalf("same-site quorum in a multi-site pool=%d, want 0", got)
	}
	metrics[1].Line.Endpoint = metrics[0].Line.Endpoint
	if got := verifiedQuorumCount(metrics, states, rules, true); got != 2 {
		t.Fatalf("same endpoint with distinct URL quorum=%d, want 2", got)
	}
	metrics[1].Line.URL = metrics[0].Line.URL
	if got := verifiedQuorumCount(metrics, states, rules, true); got != 0 {
		t.Fatalf("same endpoint+origin quorum=%d, want 0", got)
	}
	metrics[1].Playlist.Segments[0].URI = "https://same-origin.test/seg.ts"
	metrics[0].Playlist.Segments[0].URI = "https://same-origin.test/seg.ts"
	metrics[1].Line.Site = "b"
	metrics[1].Line.URL = "https://b.test/1.m3u8"
	metrics[1].Line.Endpoint.API = "https://api-b.test"
	states[lineMemoryKey(metrics[1].Line)] = lineState{}
	if got := verifiedQuorumCount(metrics, states, rules, false); got != 0 {
		t.Fatalf("same first-segment origin quorum=%d, want 0", got)
	}
	metrics[0].Verified = false
	if got := verifiedQuorumCount(metrics, states, rules, false); got != 0 {
		t.Fatalf("unverified quorum=%d, want 0", got)
	}
}

func TestMeasureFairTwoFastOneSlowStopsAndCancelsExclusiveProbe(t *testing.T) {
	fastA, fastB, slow := newScheduleSite("a"), newScheduleSite("b"), newScheduleSite("c")
	srv := scheduleHTTPServer(t, fastA, fastB, slow)
	// Use distinct loopback hostnames for the final-origin rule while serving
	// both through one test server.
	fastA.segmentURI = "http://127.0.0.1:" + strings.Split(strings.TrimPrefix(srv.URL, "http://"), ":")[1] + "/a/seg.ts"
	fastB.segmentURI = "http://localhost:" + strings.Split(strings.TrimPrefix(srv.URL, "http://"), ":")[1] + "/b/seg.ts"
	close(fastA.release)
	close(fastB.release)
	server := &Server{Sites: []cms.Config{{Key: "a"}, {Key: "b"}, {Key: "c"}}, Client: srv.Client(), Playback: schedulePlaybackRules()}
	server.cache = newPlayCache(time.Minute, time.Minute)
	lines := []candidateLine{{Site: "a", URL: srv.URL + "/a/1.m3u8"}, {Site: "b", URL: srv.URL + "/b/1.m3u8"}, {Site: "c", URL: srv.URL + "/c/1.m3u8"}}
	started := time.Now()
	_, _, diagnostics := server.measureAllWithDiagnostics(context.Background(), startupTarget{}, lines, server.playbackRules())
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("quorum did not stop promptly: %s", elapsed)
	}
	if diagnostics.StopReason != stopReasonQuorum || diagnostics.VerifiedQuorum != 2 || len(diagnostics.CanceledProbes) == 0 ||
		diagnostics.SettleMS <= 0 {
		t.Fatalf("diagnostics=%+v", diagnostics)
	}
}

func TestMeasureFairTwoSlowDoNotStopEarly(t *testing.T) {
	a, b := newScheduleSite("a"), newScheduleSite("b")
	srv := scheduleHTTPServer(t, a, b)
	port := strings.Split(strings.TrimPrefix(srv.URL, "http://"), ":")[1]
	a.segmentURI = "http://127.0.0.1:" + port + "/a/seg.ts"
	b.segmentURI = "http://localhost:" + port + "/b/seg.ts"
	server := &Server{Sites: []cms.Config{{Key: "a"}, {Key: "b"}}, Client: srv.Client(), Playback: schedulePlaybackRules()}
	server.Playback.SampleBytes = 256 << 10
	server.Playback.TargetThroughputKBps = 1
	server.Playback.TargetTTFB = 2 * time.Second
	server.cache = newPlayCache(time.Minute, time.Minute)
	lines := []candidateLine{{Site: "a", URL: srv.URL + "/a/1.m3u8"}, {Site: "b", URL: srv.URL + "/b/1.m3u8"}}
	type outcome struct {
		metrics []lineMetrics
		diag    selectionDiagnostics
	}
	result := make(chan outcome, 1)
	go func() {
		metrics, _, diagnostics := server.measureAllWithDiagnostics(context.Background(), startupTarget{}, lines, server.playbackRules())
		result <- outcome{metrics, diagnostics}
	}()
	waitSchedule(t, func() bool { return a.hits.Load() == 1 && b.hits.Load() == 1 })
	select {
	case outcome := <-result:
		t.Fatalf("stopped before both candidates verified: %+v", outcome.diag)
	case <-time.After(2 * DefaultSettleWindow):
	}
	close(a.release)
	close(b.release)
	completed := <-result
	if completed.diag.StopReason != stopReasonQuorum || completed.diag.VerifiedQuorum != 2 {
		t.Fatalf("slow candidates never formed quorum: %+v", completed.diag)
	}
}

func TestMeasureFairSharedProbeIsNotCanceledBySettle(t *testing.T) {
	a, b, slow := newScheduleSite("a"), newScheduleSite("b"), newScheduleSite("slow")
	srv := scheduleHTTPServer(t, a, b, slow)
	port := strings.Split(strings.TrimPrefix(srv.URL, "http://"), ":")[1]
	a.segmentURI = "http://127.0.0.1:" + port + "/a/seg.ts"
	b.segmentURI = "http://localhost:" + port + "/b/seg.ts"
	close(a.release)
	close(b.release)
	server := &Server{Sites: []cms.Config{{Key: "a"}, {Key: "b"}, {Key: "slow"}}, Client: srv.Client(), Playback: schedulePlaybackRules()}
	server.cache = newPlayCache(time.Minute, time.Minute)
	server.startup = &startupFlights{}
	target := startupTarget{work: WorkRef{TMDBID: 100, MediaType: "tv", NameZH: "Show"}, episode: cms.EpisodeTarget{Season: 1, Episode: 1}, flights: server.startup}
	slowLine := candidateLine{Site: "slow", URL: srv.URL + "/slow/1.m3u8"}

	// Another player owns the slow upstream probe first.
	type outcome struct {
		metrics []lineMetrics
		diag    selectionDiagnostics
	}
	other := make(chan outcome, 1)
	go func() {
		metrics, _, diagnostics := server.measureAllWithDiagnostics(context.Background(), target, []candidateLine{slowLine}, server.playbackRules())
		other <- outcome{metrics, diagnostics}
	}()
	waitSchedule(t, func() bool { return slow.hits.Load() == 1 })

	mainResult := make(chan outcome, 1)
	go func() {
		metrics, _, diagnostics := server.measureAllWithDiagnostics(context.Background(), target, []candidateLine{
			{Site: "a", URL: srv.URL + "/a/1.m3u8"}, {Site: "b", URL: srv.URL + "/b/1.m3u8"}, slowLine,
		}, server.playbackRules())
		mainResult <- outcome{metrics, diagnostics}
	}()
	key := probeFlightKey{target.config, target.work, target.episode, "slow", slowLine.Endpoint, slowLine.VodID, slowLine.URL}
	waitSchedule(t, func() bool {
		server.startup.probe.mu.Lock()
		defer server.startup.probe.mu.Unlock()
		call := server.startup.probe.active[key]
		return call != nil && call.waiters == 2
	})
	completed := <-mainResult
	if completed.diag.StopReason != stopReasonQuorum || completed.diag.VerifiedQuorum != 2 {
		t.Fatalf("main selection did not reach quorum: %+v", completed.diag)
	}
	if slow.canceled.Load() != 0 {
		t.Fatalf("settle canceled a probe with another waiter: %d", slow.canceled.Load())
	}
	for _, label := range completed.diag.CanceledProbes {
		if strings.Contains(label, "slow/") {
			t.Fatalf("shared probe reported canceled: %+v", completed.diag)
		}
	}
	select {
	case result := <-other:
		t.Fatalf("other waiter returned before shared probe completed: %+v", result)
	default:
	}
	close(slow.release)
	otherResult := <-other
	if len(otherResult.metrics) != 1 || !otherResult.metrics[0].Verified || slow.hits.Load() != 1 {
		t.Fatalf("shared probe did not survive for its other waiter: %+v hits=%d", otherResult, slow.hits.Load())
	}
}

func TestMeasureFairClientDisconnectDoesNotCancelSharedProbe(t *testing.T) {
	slow := newScheduleSite("slow")
	srv := scheduleHTTPServer(t, slow)
	server := &Server{Sites: []cms.Config{{Key: "slow"}}, Client: srv.Client(), Playback: schedulePlaybackRules()}
	server.cache = newPlayCache(time.Minute, time.Minute)
	server.startup = &startupFlights{}
	target := startupTarget{flights: server.startup}
	line := candidateLine{Site: "slow", URL: srv.URL + "/slow/1.m3u8"}
	type outcome struct {
		metrics     []lineMetrics
		diagnostics selectionDiagnostics
	}
	other := make(chan outcome, 1)
	go func() {
		metrics, _, diagnostics := server.measureAllWithDiagnostics(context.Background(), target, []candidateLine{line}, server.playbackRules())
		other <- outcome{metrics, diagnostics}
	}()
	waitSchedule(t, func() bool { return slow.hits.Load() == 1 })
	ctx, cancel := context.WithCancel(context.Background())
	main := make(chan outcome, 1)
	go func() {
		metrics, _, diagnostics := server.measureAllWithDiagnostics(ctx, target, []candidateLine{line}, server.playbackRules())
		main <- outcome{metrics, diagnostics}
	}()
	key := probeFlightKey{target.config, target.work, target.episode, "slow", line.Endpoint, line.VodID, line.URL}
	waitSchedule(t, func() bool {
		server.startup.probe.mu.Lock()
		defer server.startup.probe.mu.Unlock()
		call := server.startup.probe.active[key]
		return call != nil && call.waiters == 2
	})
	cancel()
	completed := <-main
	if completed.diagnostics.StopReason != stopReasonBudget || len(completed.diagnostics.CanceledProbes) != 0 || slow.canceled.Load() != 0 {
		t.Fatalf("shared disconnect diagnostics=%+v upstream_canceled=%d", completed.diagnostics, slow.canceled.Load())
	}
	select {
	case <-other:
		t.Fatal("other waiter returned before its shared probe completed")
	default:
	}
	close(slow.release)
	otherResult := <-other
	if len(otherResult.metrics) != 1 || !otherResult.metrics[0].Verified || slow.hits.Load() != 1 {
		t.Fatalf("shared probe did not survive disconnect: %+v hits=%d", otherResult, slow.hits.Load())
	}
}

func TestMeasureFairQuorumCancelsInFlightExclusiveProbes(t *testing.T) {
	a, b, c, d := newScheduleSite("a"), newScheduleSite("b"), newScheduleSite("c"), newScheduleSite("d")
	srv := scheduleHTTPServer(t, a, b, c, d)
	port := strings.Split(strings.TrimPrefix(srv.URL, "http://"), ":")[1]
	a.segmentURI = "http://127.0.0.1:" + port + "/a/seg.ts"
	b.segmentURI = "http://localhost:" + port + "/b/seg.ts"
	close(a.release)
	close(b.release)
	server := &Server{Sites: []cms.Config{{Key: "a"}, {Key: "b"}, {Key: "c"}, {Key: "d"}}, Client: srv.Client(), Playback: schedulePlaybackRules()}
	server.Playback.MediaConcurrency = 4
	server.cache = newPlayCache(time.Minute, time.Minute)
	metrics, _, diagnostics := server.measureAllWithDiagnostics(context.Background(), startupTarget{}, []candidateLine{
		{Site: "a", URL: srv.URL + "/a/1.m3u8"}, {Site: "b", URL: srv.URL + "/b/1.m3u8"},
		{Site: "c", URL: srv.URL + "/c/1.m3u8"}, {Site: "d", URL: srv.URL + "/d/1.m3u8"},
	}, server.playbackRules())
	if diagnostics.StopReason != stopReasonQuorum || len(diagnostics.NotAttempted) != 0 || len(diagnostics.CanceledProbes) != 2 {
		t.Fatalf("quorum launch diagnostics=%+v metrics=%+v", diagnostics, metrics)
	}
}

func TestMeasureFairQuorumEarlyDrainReportsNotAttempted(t *testing.T) {
	a, b, c, d := newScheduleSite("a"), newScheduleSite("b"), newScheduleSite("c"), newScheduleSite("d")
	srv := scheduleHTTPServer(t, a, b, c, d)
	port := strings.Split(strings.TrimPrefix(srv.URL, "http://"), ":")[1]
	a.segmentURI = "http://127.0.0.1:" + port + "/a/seg.ts"
	b.segmentURI = "http://localhost:" + port + "/b/seg.ts"
	// Any two of the three released sites must be able to form the quorum.
	c.segmentURI = scheduleHTTPServer(t, c).URL + "/c/seg.ts"
	close(a.release)
	close(b.release)
	close(c.release)
	server := &Server{Sites: []cms.Config{{Key: "a"}, {Key: "b"}, {Key: "c"}, {Key: "d"}}, Client: srv.Client(), Playback: schedulePlaybackRules()}
	server.Playback.MediaConcurrency = 2
	server.cache = newPlayCache(time.Minute, time.Minute)
	_, _, diagnostics := server.measureAllWithDiagnostics(context.Background(), startupTarget{}, []candidateLine{
		{Site: "a", URL: srv.URL + "/a/1.m3u8"}, {Site: "b", URL: srv.URL + "/b/1.m3u8"},
		{Site: "c", URL: srv.URL + "/c/1.m3u8"}, {Site: "d", URL: srv.URL + "/d/1.m3u8"},
	}, server.playbackRules())
	if diagnostics.StopReason != stopReasonQuorum || diagnostics.VerifiedQuorum != 2 ||
		len(diagnostics.NotAttempted) != 1 || !strings.Contains(diagnostics.NotAttempted[0], "d/") || d.hits.Load() != 0 {
		t.Fatalf("early-drain quorum diagnostics=%+v d_hits=%d", diagnostics, d.hits.Load())
	}
}

func TestMeasureFairInvalidCandidatesReportAllAttempted(t *testing.T) {
	server := &Server{Playback: schedulePlaybackRules()}
	server.cache = newPlayCache(time.Minute, time.Minute)
	metrics, failures, diagnostics := server.measureAllWithDiagnostics(context.Background(), startupTarget{}, []candidateLine{
		{Site: "missing-a", URL: "https://a.test/1.m3u8"}, {Site: "missing-b", URL: "https://b.test/1.m3u8"},
	}, server.playbackRules())
	if len(metrics) != 0 || len(failures) != 2 || diagnostics.StopReason != stopReasonAllAttempted || len(diagnostics.NotAttempted) != 2 {
		t.Fatalf("invalid candidates metrics=%+v failures=%+v diagnostics=%+v", metrics, failures, diagnostics)
	}
}

func TestPrepareCandidatesPrefersHealthyThenExplicitBeforeCap(t *testing.T) {
	server := &Server{}
	server.cache = newPlayCache(time.Minute, time.Minute)
	lines := []candidateLine{
		{Site: "s", VodID: 1, Episode: 1, LineName: "failed-explicit", URL: "https://cdn.test/failed.m3u8"},
		{Site: "s", VodID: 1, Episode: 1, LineName: "healthy-parser", URL: "https://cdn.test/parse"},
		{Site: "s", VodID: 1, Episode: 1, LineName: "healthy-explicit", URL: "https://cdn.test/healthy.m3u8"},
	}
	server.cache.noteFailure(lineMemoryKey(lines[0]), failClassHTTPError)
	selected, considered, omitted, _ := server.prepareCandidatePool(lines, 2)
	if considered != 2 {
		t.Fatalf("considered=%d, want 2 after explicit-m3u8 parser filtering", considered)
	}
	if len(selected) != 2 || selected[0].LineName != "healthy-explicit" || selected[1].LineName != "failed-explicit" || len(omitted) != 0 {
		t.Fatalf("selected=%+v omitted=%+v", selected, omitted)
	}
}

func TestPrepareCandidatePoolReportsCapOmissions(t *testing.T) {
	server := &Server{}
	server.cache = newPlayCache(time.Minute, time.Minute)
	selected, considered, omitted, _ := server.prepareCandidatePool([]candidateLine{
		{Site: "a", URL: "https://a.test/1.m3u8"}, {Site: "b", URL: "https://b.test/1.m3u8"},
		{Site: "a", URL: "https://a.test/2.m3u8"}, {Site: "b", URL: "https://b.test/2.m3u8"},
	}, 2)
	if considered != 4 || len(selected) != 2 || len(omitted) != 2 || selected[0].Site != "a" || selected[1].Site != "b" {
		t.Fatalf("selected=%+v considered=%d omitted=%+v", selected, considered, omitted)
	}
}

func TestMeasureFairSameOriginDoesNotFormCrossSiteQuorum(t *testing.T) {
	a, b, c := newScheduleSite("a"), newScheduleSite("b"), newScheduleSite("c")
	srv := scheduleHTTPServer(t, a, b, c)
	close(a.release)
	close(b.release)
	server := &Server{Sites: []cms.Config{{Key: "a"}, {Key: "b"}, {Key: "c"}}, Client: srv.Client(), Playback: schedulePlaybackRules()}
	server.cache = newPlayCache(time.Minute, time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	type outcome struct {
		metrics     []lineMetrics
		diagnostics selectionDiagnostics
	}
	result := make(chan outcome, 1)
	go func() {
		metrics, _, diagnostics := server.measureAllWithDiagnostics(ctx, startupTarget{}, []candidateLine{
			{Site: "a", URL: srv.URL + "/a/1.m3u8"}, {Site: "b", URL: srv.URL + "/b/1.m3u8"}, {Site: "c", URL: srv.URL + "/c/1.m3u8"},
		}, server.playbackRules())
		result <- outcome{metrics, diagnostics}
	}()
	waitSchedule(t, func() bool { return a.hits.Load() == 1 && b.hits.Load() == 1 && c.hits.Load() == 1 })
	completed := <-result
	if completed.diagnostics.StopReason != stopReasonBudget || completed.diagnostics.VerifiedQuorum != 0 || completed.diagnostics.SettleMS != 0 {
		t.Fatalf("same-origin candidates formed quorum: %+v metrics=%+v", completed.diagnostics, completed.metrics)
	}
}

func TestMeasureFairSingleSiteDistinctURLsCanFormQuorum(t *testing.T) {
	a := newScheduleSite("a")
	srv := scheduleHTTPServer(t, a)
	close(a.release)
	server := &Server{Sites: []cms.Config{{Key: "a"}}, Client: srv.Client(), Playback: schedulePlaybackRules()}
	server.cache = newPlayCache(time.Minute, time.Minute)
	_, _, diagnostics := server.measureAllWithDiagnostics(context.Background(), startupTarget{}, []candidateLine{
		{Site: "a", URL: srv.URL + "/a/1.m3u8"}, {Site: "a", URL: srv.URL + "/a/2.m3u8"},
	}, server.playbackRules())
	if diagnostics.StopReason != stopReasonQuorum || diagnostics.VerifiedQuorum != 2 || a.hits.Load() != 2 || diagnostics.SettleMS != 0 {
		t.Fatalf("single-site distinct URLs did not form quorum without settle: %+v hits=%d", diagnostics, a.hits.Load())
	}
}

func TestMeasureFairMultiSitePoolDoesNotFormSameSiteQuorum(t *testing.T) {
	var manifests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			manifests.Add(1)
			if strings.HasPrefix(r.URL.Path, "/a/") {
				w.Header().Set("Content-Type", mimePlaylist)
				_, _ = fmt.Fprint(w, "#EXTM3U\n#EXTINF:2,\n/a/seg.ts\n#EXT-X-ENDLIST\n")
				return
			}
			http.Error(w, "no media", http.StatusBadGateway)
			return
		}
		if r.URL.Path == "/a/seg.ts" {
			w.Header().Set("Content-Type", mimeTS)
			_, _ = w.Write(fakeTSBody(256 << 10))
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()
	server := &Server{Sites: []cms.Config{{Key: "a"}, {Key: "b"}, {Key: "c"}}, Client: upstream.Client(), Playback: schedulePlaybackRules()}
	server.Playback.MediaConcurrency = 3
	server.cache = newPlayCache(time.Minute, time.Minute)
	lines := []candidateLine{
		{Site: "a", LineName: "a1", URL: upstream.URL + "/a/1.m3u8"},
		{Site: "b", LineName: "b1", URL: upstream.URL + "/b/1.m3u8"},
		{Site: "c", LineName: "c1", URL: upstream.URL + "/c/1.m3u8"},
		{Site: "a", LineName: "a2", URL: upstream.URL + "/a/2.m3u8"},
		{Site: "b", LineName: "b2", URL: upstream.URL + "/b/2.m3u8"},
		{Site: "c", LineName: "c2", URL: upstream.URL + "/c/2.m3u8"},
	}
	metrics, _, diagnostics := server.measureAllWithDiagnostics(context.Background(), startupTarget{}, lines, server.playbackRules())
	if diagnostics.StopReason != stopReasonAllAttempted || diagnostics.VerifiedQuorum != 0 ||
		len(diagnostics.NotAttempted) != 0 || len(metrics) != len(lines) || manifests.Load() != int32(len(lines)) {
		t.Fatalf("multi-site pool stopped on same-site quorum: metrics=%d manifests=%d diagnostics=%+v", len(metrics), manifests.Load(), diagnostics)
	}
}

func TestMeasureFairAllFailedDoesNotFormQuorum(t *testing.T) {
	failed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no media", http.StatusBadGateway)
	}))
	defer failed.Close()
	server := &Server{Sites: []cms.Config{{Key: "a"}, {Key: "b"}}, Client: failed.Client(), Playback: schedulePlaybackRules()}
	server.cache = newPlayCache(time.Minute, time.Minute)
	metrics, failures, diagnostics := server.measureAllWithDiagnostics(context.Background(), startupTarget{}, []candidateLine{
		{Site: "a", URL: failed.URL + "/a.m3u8"}, {Site: "b", URL: failed.URL + "/b.m3u8"},
	}, server.playbackRules())
	if len(metrics) != 2 || len(failures) != 0 || diagnostics.StopReason != stopReasonAllAttempted || diagnostics.VerifiedQuorum != 0 || diagnostics.SettleMS != 0 {
		t.Fatalf("all-failed outcome metrics=%+v failures=%+v diagnostics=%+v", metrics, failures, diagnostics)
	}
}

func TestMeasureFairBudgetRetainsEveryTimedOutProbe(t *testing.T) {
	client := &http.Client{Transport: startupRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}
	server := &Server{Sites: []cms.Config{{Key: "a"}}, Client: client, Playback: schedulePlaybackRules()}
	server.cache = newPlayCache(time.Minute, time.Minute)
	lines := make([]candidateLine, 16)
	pending := make(map[string]bool, len(lines))
	for i := range lines {
		lines[i] = candidateLine{Site: "a", LineName: fmt.Sprint(i), URL: fmt.Sprintf("https://a.test/%d.m3u8", i)}
		pending[lines[i].URL] = true
	}
	server.Playback.MediaConcurrency = len(lines)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	metrics, _, diag := server.measureAllWithDiagnostics(ctx, startupTarget{flights: &startupFlights{}}, lines, server.playbackRules())
	for _, m := range metrics {
		if !pending[m.Line.URL] || m.FailureClass != failClassTimeout {
			t.Errorf("unexpected probe result: %s %q", m.Line.URL, m.FailureClass)
		}
		delete(pending, m.Line.URL)
	}
	if len(pending) != 0 {
		t.Errorf("missing timeout results for %v: %+v", pending, diag)
	}
}

func TestMeasureFairCapacityFallbackCancellationIsPromptAndDiagnosed(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	transportDone := make(chan struct{})
	client := &http.Client{Transport: startupRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		close(entered)
		<-release // Deliberately ignore context, like a stuck custom transport.
		close(transportDone)
		return nil, fmt.Errorf("released stuck transport")
	})}
	server := &Server{Sites: []cms.Config{{Key: "a"}}, Client: client, Playback: schedulePlaybackRules()}
	server.cache = newPlayCache(time.Minute, time.Minute)
	server.startup = &startupFlights{}
	server.startup.probe.mu.Lock()
	server.startup.probe.active = make(map[probeFlightKey]*flight[lineMetrics])
	for i := 0; i < maxStartupFlights; i++ {
		key := probeFlightKey{site: fmt.Sprintf("filler-%d", i)}
		server.startup.probe.active[key] = &flight[lineMetrics]{waiters: 1}
	}
	server.startup.probe.mu.Unlock()
	t.Cleanup(func() {
		server.startup.probe.mu.Lock()
		server.startup.probe.active = nil
		server.startup.probe.mu.Unlock()
	})
	target := startupTarget{flights: server.startup}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan selectionDiagnostics, 1)
	go func() {
		_, _, diagnostics := server.measureAllWithDiagnostics(ctx, target, []candidateLine{{Site: "a", URL: "https://media.test/a/1.m3u8"}}, server.playbackRules())
		result <- diagnostics
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("capacity fallback probe did not start")
	}
	cancel()
	var diagnostics selectionDiagnostics
	select {
	case diagnostics = <-result:
	case <-time.After(time.Second):
		t.Fatal("capacity fallback blocked stop diagnostics after cancellation")
	}
	if diagnostics.StopReason != stopReasonBudget || len(diagnostics.CanceledProbes) != 1 {
		t.Fatalf("capacity fallback diagnostics=%+v", diagnostics)
	}
	close(release)
	select {
	case <-transportDone:
	case <-time.After(time.Second):
		t.Fatal("stuck transport was not released")
	}
}

func TestMeasureFairClientDisconnectDoesNotRememberFailure(t *testing.T) {
	a := newScheduleSite("a")
	srv := scheduleHTTPServer(t, a)
	server := &Server{Sites: []cms.Config{{Key: "a"}}, Client: srv.Client(), Playback: schedulePlaybackRules()}
	server.cache = newPlayCache(time.Minute, time.Minute)
	server.startup = &startupFlights{}
	target := startupTarget{flights: server.startup}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan selectionDiagnostics, 1)
	go func() {
		_, _, diagnostics := server.measureAllWithDiagnostics(ctx, target, []candidateLine{{Site: "a", URL: srv.URL + "/a/1.m3u8"}}, server.playbackRules())
		result <- diagnostics
	}()
	waitSchedule(t, func() bool { return a.hits.Load() == 1 })
	cancel()
	if diagnostics := <-result; diagnostics.StopReason != stopReasonBudget || len(diagnostics.CanceledProbes) != 1 {
		t.Fatalf("client disconnect diagnostics=%+v", diagnostics)
	}
	server.cache.mu.Lock()
	defer server.cache.mu.Unlock()
	if len(server.cache.health) != 0 {
		t.Fatalf("cancellation entered failure memory: %+v", server.cache.health)
	}
}

func waitSchedule(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for schedule condition")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestExclusiveBudgetReturnsWithStuckTransport(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	entered := make(chan string, 2)
	server := NewServer(nil)
	server.Sites = []cms.Config{{Key: "s"}}
	server.Client.Transport = startupRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		entered <- r.URL.Path
		<-release
		return nil, r.Context().Err()
	})
	rules := schedulePlaybackRules()
	rules.MediaConcurrency = 1
	lines := []candidateLine{{Site: "s", LineName: "running", URL: "http://media.test/1.m3u8"}, {Site: "s", LineName: "waiting", URL: "http://media.test/2.m3u8"}}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	done := make(chan selectionDiagnostics, 1)
	go func() { _, _, d := server.measureAllWithDiagnostics(ctx, startupTarget{}, lines, rules); done <- d }()
	select {
	case d := <-done:
		if d.StopReason != stopReasonBudget || len(d.CanceledProbes) != 1 || d.CanceledProbes[0] != candidateLabel(lines[0]) || len(d.NotAttempted) != 1 || d.NotAttempted[0] != candidateLabel(lines[1]) || len(entered) != 1 {
			t.Fatalf("requests=%d diagnostics=%+v", len(entered), d)
		}
	case <-time.After(time.Second):
		t.Fatal("exclusive round waited for transport")
	}
}
