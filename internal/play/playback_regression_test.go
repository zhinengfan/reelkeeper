package play

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

type rotationStation struct {
	api      cms.Config
	searches atomic.Int32
	segments atomic.Int32
	revision atomic.Int32
	expired  atomic.Int32
}

func newRotationStation(t *testing.T, site string, status int, latency time.Duration) *rotationStation {
	t.Helper()
	station := &rotationStation{}
	body := fakeTSBody(8192)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		revision := station.revision.Load()
		switch {
		case r.URL.Path == "/api":
			station.searches.Add(1)
			item := map[string]any{"vod_id": 7, "vod_name": "黑暗荣耀", "vod_year": "2022", "vod_class": "韩剧", "vod_area": "韩国",
				"vod_play_from": "HLS", "vod_play_url": fmt.Sprintf("第01集$http://%s/%d.m3u8", r.Host, revision)}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 1, "list": []any{item}})
		case r.URL.Path == fmt.Sprintf("/%d.m3u8", revision):
			fmt.Fprint(w, "#EXTM3U\n#EXTINF:2,\nseg.ts\n#EXTINF:2,\nlater.ts\n#EXT-X-ENDLIST\n")
		case strings.HasSuffix(r.URL.Path, ".m3u8") && station.expired.Load() != 0:
			w.WriteHeader(int(station.expired.Load()))
		case r.URL.Path == "/seg.ts":
			station.segments.Add(1)
			time.Sleep(latency)
			w.Header().Set("Content-Type", "video/mp2t")
			if status == 206 {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(body)-1, len(body)))
				w.Header().Set("Content-Length", fmt.Sprint(len(body)))
			}
			w.WriteHeader(status)
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	station.api = cms.Config{Key: site, API: upstream.URL + "/api"}
	return station
}

func newRotationServer(t *testing.T, stations ...*rotationStation) *Server {
	t.Helper()
	conf := make(map[string]cms.Config)
	s := NewServer(func(site string) (cms.Config, bool) { c, ok := conf[site]; return c, ok })
	for _, station := range stations {
		conf[station.api.Key] = station.api
		s.Sites = append(s.Sites, station.api)
	}
	s.LookupTitle = func(_ context.Context, id int64) (*WorkRef, error) { w := work(id); return &w, nil }
	s.Logger = rklog.New(io.Discard, rklog.LevelInfo)
	s.Playback = defaultPlaybackRules()
	return s
}

func TestPlaybackFull206Delivery(t *testing.T) {
	fast := newRotationStation(t, "fast", 206, 0)
	slow := newRotationStation(t, "slow", 200, 130*time.Millisecond)
	h := newRotationServer(t, fast, slow).Handler()
	rec := startupGet(h, context.Background(), 100, 1, 1)
	if rec.Code != 200 {
		t.Fatalf("hls=%d", rec.Code)
	}
	var seg string
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if strings.Contains(line, "/seg.ts?") {
			seg = line
			break
		}
	}
	if seg == "" {
		t.Fatal("missing proxy segment")
	}
	reqURL, err := url.Parse(seg)
	if err != nil {
		t.Fatal(err)
	}
	got := httptest.NewRecorder()
	h.ServeHTTP(got, httptest.NewRequest("GET", reqURL.RequestURI(), nil))
	t.Logf("hls=%d selected=%s sample=%s player_segment=%d", rec.Code, rec.Header().Get("X-RK-Selected"), rec.Header().Get("X-RK-Sample"), got.Code)
	if got.Code != 200 || got.Body.Len() != len(fakeTSBody(8192)) {
		t.Fatal("player did not receive complete TS despite available full-200 backup")
	}
}

func TestPlaybackRefreshKnownDeadURL(t *testing.T) {
	st := newRotationStation(t, "only", 200, 0)
	h := newRotationServer(t, st).Handler()
	click := func() int {
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequest("GET", "/hls?tmdb=100&season=1&ep=1", nil))
		return r.Code
	}
	first := click()
	st.revision.Store(1)
	second := click()
	t.Logf("initial=%d after_CMS_rotated_URL=%d CMS_calls=%d", first, second, st.searches.Load())
	if first != 200 || second != 200 {
		t.Fatal("CMS already advertises healthy replacement for the 404 playlist")
	}
}

func TestStablePlaybackRefreshesForbiddenManifestWithinOneRequest(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		cache      bool
		wantStatus int
		searches   int32
	}{
		{"403 warm selection", http.StatusForbidden, true, http.StatusOK, 2},
		{"403 cached CMS only", http.StatusForbidden, false, http.StatusOK, 2},
		{"410 gone", http.StatusGone, true, http.StatusOK, 2},
		{"429 media throttle", http.StatusTooManyRequests, true, http.StatusBadGateway, 1},
		{"500 transient", http.StatusInternalServerError, false, http.StatusBadGateway, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			station := newRotationStation(t, "only", http.StatusOK, 0)
			station.expired.Store(int32(tc.status))
			server := newRotationServer(t, station)
			if !tc.cache {
				noSelectionCache := time.Duration(0)
				server.Playback.CacheTTL = &noSelectionCache
			}
			handler := server.Handler()
			first := startupGet(handler, context.Background(), 100, 1, 1)
			station.revision.Store(1)
			second := startupGet(handler, context.Background(), 100, 1, 1)
			if first.Code != http.StatusOK || second.Code != tc.wantStatus || station.searches.Load() != tc.searches {
				t.Fatalf("playback HTTP statuses = %d, %d; CMS requests = %d", first.Code, second.Code, station.searches.Load())
			}
		})
	}
}

func TestPlaybackExtensionlessManifestFallback(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api":
			item := map[string]any{"vod_id": 7, "vod_name": "黑暗荣耀", "vod_year": "2022", "vod_class": "韩剧", "vod_area": "韩国",
				"vod_play_from": "lineA$$$lineB", "vod_play_url": fmt.Sprintf("第01集$http://%s/dead.m3u8$$$第01集$http://%s/live", r.Host, r.Host)}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 1, "list": []any{item}})
		case "/live":
			hits.Add(1)
			w.Header().Set("Content-Type", mimePlaylist)
			fmt.Fprint(w, "#EXTM3U\n#EXTINF:2,\n/seg.ts\n#EXT-X-ENDLIST\n")
		case "/seg.ts":
			_, _ = w.Write(fakeTSBody(8192))
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()
	h := newRotationServer(t, &rotationStation{api: cms.Config{Key: "only", API: up.URL + "/api"}}).Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/hls?tmdb=100&season=1&ep=1", nil))
	t.Logf("hls=%d valid_playlist_hits=%d", rec.Code, hits.Load())
	if rec.Code != 200 || hits.Load() == 0 {
		t.Fatal("one candidate directly serves a valid HLS playlist")
	}
}

func TestPlaybackRecentSegmentFailureCannotVoteForQuorum(t *testing.T) {
	a := newRotationStation(t, "a", 200, 0)
	b := newRotationStation(t, "b", 200, 60*time.Millisecond)
	c := newRotationStation(t, "c", 200, 0)
	s := newRotationServer(t, a, b, c)
	s.Playback.MediaConcurrency = 1
	zero := time.Duration(0)
	s.Playback.CacheTTL = &zero
	s.Playback.TargetThroughputKBps = 1
	s.Playback.TargetTTFB = time.Second
	s.Playback.PreferSites = []string{"a"}
	var logs bytes.Buffer
	s.Logger = rklog.New(&logs, rklog.LevelInfo)
	h := s.Handler()
	first := startupGet(h, context.Background(), 100, 1, 1)
	if first.Code != 200 || !strings.HasPrefix(first.Header().Get("X-RK-Selected"), "a|") {
		t.Fatalf("first choice %d %s", first.Code, first.Header().Get("X-RK-Selected"))
	}
	lines := segmentLines(first.Body.String())
	if len(lines) != 2 {
		t.Fatal("expected two segments")
	}
	u, err := url.Parse(lines[1])
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", u.RequestURI(), nil))
	state := s.cache.state(memoryKeyOf(t, lines[1]))
	if rec.Code != 502 || state.Failures != 1 {
		t.Fatalf("expected one real segment failure; HTTP=%d failures=%d", rec.Code, state.Failures)
	}
	before := c.segments.Load()
	logs.Reset()
	second := startupGet(h, context.Background(), 100, 1, 1)
	quorum := strings.Contains(logs.String(), `"stop_reason":"quorum"`)
	t.Logf("previous_real_failures=%d replay=%d reported_quorum=%t third_station_sampled=%d", state.Failures, second.Code, quorum, c.segments.Load()-before)
	if second.Code != 200 || c.segments.Load() == before {
		t.Fatal("quorum needs two independent healthy votes; the third origin should have been sampled")
	}
}
