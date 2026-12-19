package play

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

func TestQuorumSettleCancelsExclusiveMirrorProbeAndReportsIt(t *testing.T) {
	var origin string
	fastEntered := make(chan struct{}, 2)
	mirrorEntered := make(chan struct{}, 1)
	fastRelease := make(chan struct{})
	mirrorRelease := make(chan struct{})
	var fastOnce, mirrorOnce sync.Once
	closeFast := func() { fastOnce.Do(func() { close(fastRelease) }) }
	closeMirror := func() { mirrorOnce.Do(func() { close(mirrorRelease) }) }
	defer closeFast()
	defer closeMirror()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/mirror":
			_, _ = fmt.Fprintf(w, `{"code":1,"list":[{"vod_id":1,"vod_name":"Show","vod_year":"2024","vod_area":"中国大陆","vod_class":"tv","vod_play_from":"mirror-line","vod_play_url":"第01集$%s/mirror.m3u8"}]}`, origin)
		case "/a.m3u8":
			_, _ = fmt.Fprint(w, "#EXTM3U\n#EXTINF:2,\n/a-seg.ts\n#EXT-X-ENDLIST\n")
		case "/a-seg.ts":
			w.WriteHeader(http.StatusForbidden)
		case "/mirror.m3u8":
			_, _ = fmt.Fprint(w, "#EXTM3U\n#EXTINF:2,\n/mirror-seg.ts\n#EXT-X-ENDLIST\n")
		case "/mirror-seg.ts":
			mirrorEntered <- struct{}{}
			select {
			case <-mirrorRelease:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", mimeTS)
			_, _ = w.Write(fakeTSBody(2048))
		case "/b.m3u8":
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXTINF:2,\n%s/b-seg.ts\n#EXT-X-ENDLIST\n", origin)
		case "/c.m3u8":
			_, port, _ := strings.Cut(strings.TrimPrefix(origin, "http://"), ":")
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXTINF:2,\nhttp://localhost:%s/c-seg.ts\n#EXT-X-ENDLIST\n", port)
		case "/b-seg.ts", "/c-seg.ts":
			fastEntered <- struct{}{}
			select {
			case <-fastRelease:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", mimeTS)
			_, _ = w.Write(fakeTSBody(2048))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	origin = upstream.URL
	primary := cms.Endpoint{API: origin + "/api/primary", Referer: origin, SharedID: true}
	mirror := cms.Endpoint{API: origin + "/api/mirror", Referer: origin, SharedID: true}
	bEndpoint := cms.Endpoint{API: origin + "/api/b", Referer: origin, SharedID: true}
	cEndpoint := cms.Endpoint{API: origin + "/api/c", Referer: origin, SharedID: true}
	server := &Server{Sites: []cms.Config{
		{Key: "a", Endpoints: []cms.Endpoint{primary, mirror}},
		{Key: "b", Endpoints: []cms.Endpoint{bEndpoint}},
		{Key: "c", Endpoints: []cms.Endpoint{cEndpoint}},
	}, Client: upstream.Client(), Playback: schedulePlaybackRules()}
	server.Playback.MediaConcurrency = 3
	server.cache = newPlayCache(time.Minute, time.Minute)
	target := startupTarget{
		work:    WorkRef{TMDBID: 100, MediaType: "tv", NameZH: "Show", Year: 2024, Origin: "CN"},
		episode: cms.EpisodeTarget{Season: 1, Episode: 1}, flights: &startupFlights{},
	}
	lines := []candidateLine{
		{Site: "a", VodID: 1, VodName: "Show", VodYear: 2024, VodArea: "中国大陆", SearchTitle: "Show",
			LineName: "primary-line", EpisodeName: "第01集", Episode: 1, URL: origin + "/a.m3u8", Endpoint: primary},
		{Site: "b", VodID: 1, LineName: "b-line", EpisodeName: "第01集", Episode: 1, URL: origin + "/b.m3u8", Endpoint: bEndpoint},
		{Site: "c", VodID: 1, LineName: "c-line", EpisodeName: "第01集", Episode: 1, URL: origin + "/c.m3u8", Endpoint: cEndpoint},
	}
	type outcome struct {
		metrics     []lineMetrics
		failures    []siteFailure
		diagnostics selectionDiagnostics
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan outcome, 1)
	go func() {
		metrics, failures, diagnostics := server.measureAllWithDiagnostics(ctx, target, lines, server.playbackRules())
		done <- outcome{metrics, failures, diagnostics}
	}()
	waitSchedule(t, func() bool {
		select {
		case <-mirrorEntered:
			return true
		default:
			return false
		}
	})
	for range 2 {
		select {
		case <-fastEntered:
		case <-ctx.Done():
			t.Fatal("fast candidates did not enter")
		}
	}
	closeFast()
	var completed outcome
	select {
	case completed = <-done:
	case <-ctx.Done():
		t.Fatal("selection did not stop after quorum")
	}
	if completed.diagnostics.StopReason != stopReasonQuorum || completed.diagnostics.VerifiedQuorum != 2 {
		t.Fatalf("quorum diagnostics=%+v failures=%+v", completed.diagnostics, completed.failures)
	}
	mirrorCancels := 0
	for _, label := range completed.diagnostics.CanceledProbes {
		if strings.Contains(label, "a/") && strings.Contains(label, "/mirror") {
			mirrorCancels++
		}
	}
	if mirrorCancels != 1 {
		t.Fatalf("exclusive mirror cancellation count=%d, want 1: %+v", mirrorCancels, completed.diagnostics)
	}
}

func TestCancellationReportsMirrorWaitingForMediaSlotAsNotAttempted(t *testing.T) {
	testMirrorAdmission(t, "cancel")
}
func TestMirrorDetailDoesNotConsumeMediaConcurrency(t *testing.T) { testMirrorAdmission(t, "release") }
func TestQueuedMirrorRechecksSourceBeforeProbe(t *testing.T)      { testMirrorAdmission(t, "revoke") }

func TestReadyMirrorPrecedesAnotherTurnForBusySite(t *testing.T) {
	testMirrorAdmission(t, "fair")
}

func testMirrorAdmission(t *testing.T, action string) {
	var origin string
	bEntered := make(chan struct{}, 1)
	mirrorDetailEntered := make(chan struct{}, 1)
	bRelease := make(chan struct{})
	mirrorDetailRelease := make(chan struct{})
	var bOnce, mirrorDetailOnce sync.Once
	closeB := func() { bOnce.Do(func() { close(bRelease) }) }
	closeMirrorDetail := func() { mirrorDetailOnce.Do(func() { close(mirrorDetailRelease) }) }
	defer closeB()
	defer closeMirrorDetail()
	var mirrorSamples, repeatedBeforeMirror atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/primary":
			fmt.Fprint(w, `{"code":1,"list":[{"vod_id":1,"vod_name":"Show"}]}`)
		case "/api/mirror":
			mirrorDetailEntered <- struct{}{}
			select {
			case <-mirrorDetailRelease:
			case <-r.Context().Done():
				return
			}
			_, _ = fmt.Fprintf(w, `{"code":1,"list":[{"vod_id":1,"vod_name":"Show","vod_year":"2024","vod_area":"中国大陆","vod_class":"tv","vod_play_from":"mirror-line$$$second","vod_play_url":"第01集$%s/mirror.m3u8$$$第01集$%s/second.m3u8"}]}`, origin, origin)
		case "/a.m3u8":
			_, _ = fmt.Fprint(w, "#EXTM3U\n#EXTINF:2,\n/a-seg.ts\n#EXT-X-ENDLIST\n")
		case "/a-seg.ts":
			w.WriteHeader(http.StatusForbidden)
		case "/b.m3u8":
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXTINF:2,\n%s/b-seg.ts\n#EXT-X-ENDLIST\n", origin)
		case "/b-seg.ts":
			bEntered <- struct{}{}
			select {
			case <-bRelease:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", mimeTS)
			_, _ = w.Write(fakeTSBody(2048))
		case "/b2.m3u8":
			if mirrorSamples.Load() == 0 {
				repeatedBeforeMirror.Add(1)
			}
			http.NotFound(w, r)
		case "/mirror.m3u8", "/second.m3u8":
			mirrorSamples.Add(1)
			fmt.Fprint(w, "#EXTM3U\n#EXTINF:2,\n/mirror.ts\n")
		case "/mirror.ts":
			w.Write(fakeTSBody(4096))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	origin = upstream.URL
	primary := cms.Endpoint{API: origin + "/api/primary", Referer: origin, SharedID: true}
	mirror := cms.Endpoint{API: origin + "/api/mirror", Referer: origin, SharedID: true}
	bEndpoint := cms.Endpoint{API: origin + "/api/b", Referer: origin, SharedID: true}
	server := &Server{Sites: []cms.Config{
		{Key: "a", Endpoints: []cms.Endpoint{primary, mirror}},
		{Key: "b", Endpoints: []cms.Endpoint{bEndpoint}},
	}, Client: upstream.Client(), Playback: schedulePlaybackRules()}
	server.Playback.MediaConcurrency = 1
	server.cache = newPlayCache(time.Minute, time.Minute)
	target := startupTarget{
		work:    WorkRef{TMDBID: 100, MediaType: "tv", NameZH: "Show", Year: 2024, Origin: "CN"},
		episode: cms.EpisodeTarget{Season: 1, Episode: 1}, flights: &startupFlights{},
	}
	lines := []candidateLine{
		{Site: "a", VodID: 1, VodName: "Show", VodYear: 2024, VodArea: "中国大陆", SearchTitle: "Show",
			LineName: "primary-line", EpisodeName: "第01集", Episode: 1, URL: origin + "/a.m3u8", Endpoint: primary},
		{Site: "b", VodID: 1, LineName: "b-line", EpisodeName: "第01集", Episode: 1, URL: origin + "/b.m3u8", Endpoint: bEndpoint},
	}
	if action == "fair" {
		lines = append(lines, candidateLine{Site: "b", VodID: 1, LineName: "b2", URL: origin + "/b2.m3u8", Endpoint: bEndpoint})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	type outcome struct {
		verified, revoked bool
		diagnostics       selectionDiagnostics
	}
	done := make(chan outcome, 1)
	go func() {
		metrics, failures, diagnostics := server.measureAllWithDiagnostics(ctx, target, lines, server.playbackRules())
		var verified, revoked bool
		for _, failure := range failures {
			if failure.Class == failClassIDSpaceUnconfirmed {
				revoked = true
			}
		}
		for _, m := range metrics {
			if m.Line.Endpoint == mirror && m.FailureClass == failClassIDSpaceUnconfirmed {
				revoked = true
			}
			if m.Line.Endpoint == mirror && m.Verified {
				verified = true
			}
		}
		done <- outcome{verified, revoked, diagnostics}
	}()
	for name, entered := range map[string]<-chan struct{}{"b": bEntered, "mirror detail": mirrorDetailEntered} {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatalf("%s did not start: %v", name, ctx.Err())
		}
	}
	closeMirrorDetail()
	time.Sleep(50 * time.Millisecond)
	if mirrorSamples.Load() != 0 {
		t.Fatal("mirror sampled while the media slot was occupied")
	}
	if action == "revoke" {
		revokeStartupSource(t, server, primary)
	}
	if action == "cancel" {
		cancel()
	} else {
		closeB()
	}
	var completed outcome
	select {
	case completed = <-done:
	case <-time.After(time.Second):
		t.Fatal("selection did not stop after cancellation")
	}
	if action == "revoke" {
		if !completed.revoked || mirrorSamples.Load() != 0 {
			t.Fatalf("revoked mirror reached media: %+v requests=%d", completed, mirrorSamples.Load())
		}
		return
	}
	if repeatedBeforeMirror.Load() != 0 {
		t.Fatal("site B got a second turn before the ready A mirror")
	}
	if action == "release" || action == "fair" {
		if !completed.verified || mirrorSamples.Load() != 1 {
			t.Fatalf("mirror failed after media slot released: %+v", completed)
		}
		return
	}
	d := completed.diagnostics
	if d.StopReason != stopReasonBudget || len(d.NotAttempted) != 2 || !strings.HasSuffix(d.NotAttempted[0], "/mirror-line/mirror") || !strings.HasSuffix(d.NotAttempted[1], "/second/mirror") || mirrorSamples.Load() != 0 {
		t.Fatalf("mirror media-slot wait diagnostics=%+v samples=%d", d, mirrorSamples.Load())
	}
}
