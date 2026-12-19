package play

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

func TestFirstSegmentAcceptsOnlyValidZeroBased206(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		rangeValue string
		length     string
		want       string
	}{
		{name: "full 200", status: 200, want: ""},
		{name: "valid covering 206", status: 206, rangeValue: "bytes 0-2067/8192", want: ""},
		{name: "valid unknown total", status: 206, rangeValue: "bytes 0-2067/*", want: ""},
		{name: "nonzero start", status: 206, rangeValue: "bytes 1-2048/8192", length: "2048", want: failClassSampleFailed},
		{name: "missing range", status: 206, length: "2048", want: failClassSampleFailed},
		{name: "malformed range", status: 206, rangeValue: "bytes zero-2047/8192", length: "2048", want: failClassSampleFailed},
		{name: "short declared range", status: 206, rangeValue: "bytes 0-511/8192", want: failClassSampleFailed},
		{name: "partial 416", status: 416, rangeValue: "bytes */8192", length: "0", want: "http_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fakeTSBody(2048)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, ".m3u8") {
					_, _ = fmt.Fprint(w, "#EXTM3U\n#EXTINF:2,\nseg.ts\n#EXT-X-ENDLIST\n")
					return
				}
				if tc.status != 200 {
					w.Header().Set("Content-Range", tc.rangeValue)
					if tc.length != "" {
						w.Header().Set("Content-Length", tc.length)
					}
					w.WriteHeader(tc.status)
					if strings.HasPrefix(tc.name, "short declared") {
						_, _ = w.Write(body[:512])
					} else {
						_, _ = w.Write(body)
					}
					return
				}
				_, _ = w.Write(body)
			}))
			defer srv.Close()
			server := &Server{Playback: defaultPlaybackRules(), Client: srv.Client()}
			line := candidateLine{Site: "s", URL: srv.URL + "/p.m3u8"}
			metrics := server.probeLine(context.Background(), cms.Config{Key: "s"}, line)
			if metrics.FailureClass != tc.want {
				t.Fatalf("status=%d range=%q: class=%q detail=%s, want %q", tc.status, tc.rangeValue, metrics.FailureClass, metrics.FailureDetail, tc.want)
			}
			if tc.want == "" && (!metrics.Sampled || !metrics.Verified) {
				t.Fatalf("valid first segment was not verified: %+v", metrics)
			}
		})
	}
}

func TestTruncated206IsRetryableEvenWithDeclaredLength(t *testing.T) {
	for _, withLength := range []bool{false, true} {
		t.Run(fmt.Sprintf("content_length=%t", withLength), func(t *testing.T) {
			body := fakeTSBody(1024)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, ".m3u8") {
					_, _ = fmt.Fprint(w, "#EXTM3U\n#EXTINF:2,\nseg.ts\n#EXT-X-ENDLIST\n")
					return
				}
				w.Header().Set("Content-Range", "bytes 0-4095/8192")
				if withLength {
					w.Header().Set("Content-Length", "4096")
				}
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(body)
			}))
			defer srv.Close()
			server := &Server{Playback: defaultPlaybackRules(), Client: srv.Client()}
			metrics := server.probeLine(context.Background(), cms.Config{Key: "s"}, candidateLine{Site: "s", URL: srv.URL + "/p.m3u8"})
			if metrics.FailureClass != failClassSampleFailed || metrics.Sampled || metrics.Verified {
				t.Fatalf("truncated 206 = class %q sampled=%t verified=%t detail=%s", metrics.FailureClass,
					metrics.Sampled, metrics.Verified, metrics.FailureDetail)
			}
		})
	}
}

func TestTruncatedMediaSampleIsRetryableButHTMLAndJPEGAreNotMedia(t *testing.T) {
	const playlist = "#EXTM3U\n#EXTINF:2,\nseg.ts\n#EXT-X-ENDLIST\n"
	for _, tc := range []struct {
		name, contentType string
		body              []byte
		want              string
	}{
		{name: "truncated TS", contentType: "video/mp2t", body: fakeTSBody(376), want: failClassSampleFailed},
		{name: "truncated fMP4", contentType: "video/mp4", body: []byte{0, 0, 0, 8, 'f', 't', 'y', 'p'}, want: failClassSampleFailed},
		{name: "unrecognized short body", contentType: "video/mp2t", body: []byte("abcd"), want: failClassNotMedia},
		{name: "short HTML", contentType: "video/mp2t", body: []byte("<html>error</html>"), want: failClassNotMedia},
		{name: "JPEG extension lies", contentType: "video/mp2t", body: append([]byte{0xff, 0xd8, 0xff}, make([]byte, 2048)...), want: failClassNotMedia},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, ".m3u8") {
					_, _ = fmt.Fprint(w, playlist)
					return
				}
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = w.Write(tc.body)
			}))
			defer srv.Close()
			server := &Server{Playback: defaultPlaybackRules(), Client: srv.Client()}
			metrics := server.probeLine(context.Background(), cms.Config{Key: "s"}, candidateLine{Site: "s", URL: srv.URL + "/p.m3u8"})
			if metrics.FailureClass != tc.want || metrics.Sampled || metrics.Verified {
				t.Fatalf("class=%q sampled=%t verified=%t detail=%s, want %q", metrics.FailureClass, metrics.Sampled, metrics.Verified, metrics.FailureDetail, tc.want)
			}
		})
	}
}

func TestHTMLManifestAndMediaHTTPStatusHaveIndependentClasses(t *testing.T) {
	for _, tc := range []struct {
		name      string
		path      string
		status    int
		wantStage string
		wantClass string
	}{
		{name: "HTML manifest", path: "/p.m3u8", status: 200, wantStage: failStageProbe, wantClass: failClassHTMLResponse},
		{name: "manifest 403", path: "/p.m3u8", status: 403, wantStage: failStageProbe, wantClass: "http_error"},
		{name: "segment 404", path: "/seg.ts", status: 404, wantStage: failStageSample, wantClass: "http_error"},
		{name: "segment 429", path: "/seg.ts", status: 429, wantStage: failStageSample, wantClass: "http_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/p.m3u8" {
					if tc.path == "/p.m3u8" {
						w.WriteHeader(tc.status)
						_, _ = fmt.Fprint(w, "<!doctype html><html>not a manifest</html>")
						return
					}
					_, _ = fmt.Fprint(w, "#EXTM3U\n#EXTINF:2,\n/seg.ts\n#EXT-X-ENDLIST\n")
					return
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write(fakeTSBody(2048))
			}))
			defer srv.Close()
			server := &Server{Playback: defaultPlaybackRules(), Client: srv.Client()}
			metrics := server.probeLine(context.Background(), cms.Config{Key: "s"}, candidateLine{Site: "s", URL: srv.URL + "/p.m3u8"})
			if metrics.FailureStage != tc.wantStage || metrics.FailureClass != tc.wantClass {
				t.Fatalf("stage/class=%s/%s detail=%s, want %s/%s", metrics.FailureStage, metrics.FailureClass, metrics.FailureDetail, tc.wantStage, tc.wantClass)
			}
			if (tc.path == "/seg.ts" || tc.status >= 400) && (metrics.FailureStatus != tc.status || metrics.FailureKind != mediaFailureKind(tc.status)) {
				t.Fatalf("media attribution = %d/%s, want %d/%s", metrics.FailureStatus, metrics.FailureKind, tc.status, mediaFailureKind(tc.status))
			}
			if strings.Contains(metrics.FailureDetail, "Set-Cookie") || strings.Contains(metrics.FailureDetail, "Authorization") {
				t.Fatal("media diagnostics leaked credentials")
			}
		})
	}
}

func TestMasterVariantMediaHTTPStatusHasIndependentAttribution(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/p.m3u8":
			_, _ = fmt.Fprint(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\n/variant.m3u8\n")
		case "/variant.m3u8":
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	server := &Server{Playback: defaultPlaybackRules(), Client: srv.Client()}
	metrics := server.probeLine(context.Background(), cms.Config{Key: "s"}, candidateLine{Site: "s", URL: srv.URL + "/p.m3u8"})
	if metrics.FailureStage != failStageProbe || metrics.FailureClass != failClassHTTPError ||
		metrics.FailureStatus != http.StatusTooManyRequests || metrics.FailureKind != mediaFailureKind(http.StatusTooManyRequests) {
		t.Fatalf("variant attribution = %s/%s status=%d kind=%s detail=%s", metrics.FailureStage,
			metrics.FailureClass, metrics.FailureStatus, metrics.FailureKind, metrics.FailureDetail)
	}
}

func TestMediaFailuresDoNotCoolCMSAPI(t *testing.T) {
	var apiCalls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiCalls.Add(1)
		_, _ = fmt.Fprint(w, `{"code":1,"list":[{"vod_id":1}]}`)
	}))
	defer api.Close()
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			_, _ = fmt.Fprint(w, "#EXTM3U\n#EXTINF:2,\n/seg.ts\n#EXT-X-ENDLIST\n")
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer cdn.Close()
	client := cms.New(cms.Config{Key: "media-only", API: api.URL})
	if _, err := client.SearchTitles(context.Background(), "one"); err != nil {
		t.Fatal(err)
	}
	server := &Server{Playback: defaultPlaybackRules(), Client: cdn.Client()}
	metrics := server.probeLine(context.Background(), cms.Config{Key: "media-only", API: api.URL}, candidateLine{Site: "media-only", URL: cdn.URL + "/p.m3u8"})
	if metrics.FailureClass != "http_error" {
		t.Fatalf("media class = %q", metrics.FailureClass)
	}
	for _, obs := range client.Health() {
		if obs.Cooling || obs.Kind != "" {
			t.Fatalf("media failure cooled CMS API: %+v", obs)
		}
	}
}

func TestExplicitM3U8WinsBeforeCandidateTruncation(t *testing.T) {
	var parserHits atomic.Int32
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			w.Header().Set("Content-Type", mimePlaylist)
			_, _ = fmt.Fprint(w, "#EXTM3U\n#EXTINF:2,\n/seg.ts\n#EXT-X-ENDLIST\n")
			return
		}
		if strings.HasSuffix(r.URL.Path, ".ts") {
			w.Header().Set("Content-Type", mimeTS)
			_, _ = w.Write(fakeTSBody(2048))
			return
		}
		parserHits.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = fmt.Fprint(w, "not a manifest")
	}))
	defer cdn.Close()
	body := fmt.Sprintf(`{"code":1,"list":[{"vod_id":1,"vod_name":"Show","vod_year":2024,"vod_play_from":"parser$$$hls","vod_play_url":"第01集$%s/parse#第02集$%s/parse2$$$第01集$%s/live.m3u8#第02集$%s/live2.m3u8"}]}`, cdn.URL, cdn.URL, cdn.URL, cdn.URL)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, body)
	}))
	defer api.Close()
	server := &Server{Sites: []cms.Config{{Key: "s", API: api.URL}}, Playback: config.PlaybackRules{MaxCandidates: 1, SampleBytes: 1024}}
	server.cache = newPlayCache(time.Minute, time.Minute)
	candidates, considered := prepareCandidates([]candidateLine{
		{Site: "s", VodID: 7, Episode: 2, EpisodeName: "第02集", URL: cdn.URL + "/parse"},
		{Site: "s", VodID: 7, Episode: 2, EpisodeName: "S01E02", URL: cdn.URL + "/live.m3u8"},
	}, server.playbackRules().MaxCandidates)
	metrics, _, _ := server.measureAllWithDiagnostics(context.Background(), startupTarget{}, candidates, server.playbackRules())
	if considered != 1 {
		t.Fatalf("considered = %d, want one explicit HLS candidate", considered)
	}
	if len(metrics) != 1 || !strings.HasSuffix(metrics[0].Line.URL, ".m3u8") || parserHits.Load() != 0 {
		t.Fatalf("selected before truncation = %+v parser hits=%d", metrics, parserHits.Load())
	}
}

func TestProbePreservesUpstreamTimeout(t *testing.T) {
	const playlist = "#EXTM3U\n#EXTINF:2,\nseg.ts\n"
	up := probeServer(t, playlist, mimeTS, fakeTSBody(2048))
	for _, stage := range []string{failStageProbe, failStageSample} {
		t.Run(stage, func(t *testing.T) {
			server := NewServer(nil)
			server.Client.Transport = startupRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if stage == failStageProbe || r.URL.Path == "/seg.ts" {
					return nil, context.DeadlineExceeded
				}
				return up.Client().Transport.RoundTrip(r)
			})
			got := server.probeLine(context.Background(), cms.Config{}, candidateLine{URL: up.URL + "/p.m3u8"})
			if got.FailureClass != failClassTimeout || got.FailureStage != stage {
				t.Fatalf("stage=%s class=%s, want %s/timeout", got.FailureStage, got.FailureClass, stage)
			}
		})
	}
}

func TestMasterExpansionStopsAfterOneVariant(t *testing.T) {
	const master = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/empty":
			fmt.Fprint(w, master)
		case "/nested":
			fmt.Fprint(w, master+"first\n")
		case "/first":
			fmt.Fprint(w, master+"media\n")
		case "/media":
			fmt.Fprint(w, "#EXTM3U\n#EXTINF:2,\nseg.ts\n")
		default:
			w.Write(fakeTSBody(4096))
		}
	}))
	defer srv.Close()
	s := NewServer(nil)
	for _, path := range []string{"/empty", "/nested", "/first"} {
		m := s.probeLine(context.Background(), cms.Config{}, candidateLine{URL: srv.URL + path})
		if path == "/first" && !m.Verified || path != "/first" && m.FailureClass != failClassBadManifest {
			t.Fatalf("%s: %+v", path, m)
		}
	}
}
