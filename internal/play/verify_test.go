package play_test

// L1 tests: VerifyEpisodePlaylist must judge one episode exactly the way
// the /hls endpoint does — resolve the current CMS address, fetch it, and parse it
// with the same parser (first tag #EXTM3U).
//
// Everything is httptest + local strings; no real CMS, TMDB, NAS or Docker.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/play"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

// fakeEpisodeCMS serves one vod with the given episode bodies. bodyFor maps an
// episode number to the exact response body of its m3u8 URL; a missing entry is a
// 404 (that is "the CMS advertises a line nobody can fetch").
type fakeEpisodeCMS struct {
	server   *httptest.Server
	requests atomic.Int32
	items    int // episodes advertised in vod_play_url
	bodyFor  map[int]string
}

func newFakeEpisodeCMS(t *testing.T, episodes int, bodyFor map[int]string) *fakeEpisodeCMS {
	t.Helper()
	fake := &fakeEpisodeCMS{items: episodes, bodyFor: bodyFor}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			fake.requests.Add(1)
			var episode int
			if _, err := fmt.Sscanf(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/e"), ".m3u8"), "%d", &episode); err != nil {
				http.NotFound(w, r)
				return
			}
			body, ok := fake.bodyFor[episode]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(body))
			return
		}
		if r.URL.Query().Get("ids") == "" {
			_, _ = w.Write([]byte(`{"code":1,"list":[]}`))
			return
		}
		parts := make([]string, 0, episodes)
		for number := 1; number <= episodes; number++ {
			parts = append(parts, fmt.Sprintf("第%02d集$%s/e%d.m3u8", number, fake.server.URL, number))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(fmt.Sprintf(
			`{"code":1,"list":[{"vod_id":7788,"vod_name":"黑暗荣耀","vod_play_from":"主线","vod_play_url":%q}]}`,
			strings.Join(parts, "#"))))
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

// config is the CMS site the verifier resolves against.
func (f *fakeEpisodeCMS) config() cms.Config {
	return cms.Config{Key: "stub", Name: "测试站", API: f.server.URL + "/api.php/provide/vod/"}
}

func newVerifier() *play.Server { return play.NewServer(nil) }

// TestVerifyEpisodePlaylistPassesOnValidPlaylist: a #EXTM3U playlist that parses
// is a pass, and the check reports how long it took (the successful cost).
func TestVerifyEpisodePlaylistPassesOnValidPlaylist(t *testing.T) {
	fake := newFakeEpisodeCMS(t, 2, map[int]string{
		1: "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:2.0,\nseg.ts\n#EXT-X-ENDLIST\n",
	})
	duration, err := newVerifier().VerifyEpisodePlaylist(context.Background(), fake.config(), 7788, 1, 1, "")
	if err != nil {
		t.Fatalf("VerifyEpisodePlaylist(valid) = %v, want nil", err)
	}
	if got := fake.requests.Load(); got != 1 {
		t.Fatalf("playlist GETs = %d, want 1", got)
	}
	if duration < 0 {
		t.Errorf("duration = %s, want a non-negative measurement", duration)
	}
}

// TestVerifyEpisodePlaylistRejectsNonPlaylist: the CMS advertises the episode but
// the URL serves an HTML error page. The first seven bytes are not #EXTM3U, so the
// check must fail — this is the 22 production episodes whose CDN had rotted.
func TestVerifyEpisodePlaylistRejectsNonPlaylist(t *testing.T) {
	fake := newFakeEpisodeCMS(t, 1, map[int]string{
		1: "<html><body>404 not found</body></html>",
	})
	_, err := newVerifier().VerifyEpisodePlaylist(context.Background(), fake.config(), 7788, 1, 1, "")
	if err == nil {
		t.Fatal("VerifyEpisodePlaylist(html) succeeded, want a failure")
	}
	if !strings.Contains(err.Error(), "no line played") {
		t.Errorf("error = %q, want the resolver's \"no line played\" reason", err)
	}
}

// TestVerifyEpisodePlaylistRejectsUnparsablePlaylist: the body starts with
// #EXTM3U but is structurally broken, so the resolver's magic check passes and the
// playback parser (the judgment this task reuses) is what rejects it.
func TestVerifyEpisodePlaylistRejectsUnparsablePlaylist(t *testing.T) {
	fake := newFakeEpisodeCMS(t, 1, map[int]string{
		1: "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"%zz\"\n#EXTINF:2.0,\nseg.ts\n",
	})
	_, err := newVerifier().VerifyEpisodePlaylist(context.Background(), fake.config(), 7788, 1, 1, "")
	if err == nil {
		t.Fatal("VerifyEpisodePlaylist(broken playlist) succeeded, want a failure")
	}
	if !errors.Is(err, play.ErrBadPlaylist) {
		t.Errorf("error = %v, want it to wrap play.ErrBadPlaylist", err)
	}
}

// TestVerifyEpisodePlaylistRejectsEpisodeOutOfRange: asking for an episode the
// CMS does not carry must fail before any write, exactly like /hls answers 400.
func TestVerifyEpisodePlaylistRejectsEpisodeOutOfRange(t *testing.T) {
	fake := newFakeEpisodeCMS(t, 2, map[int]string{
		1: "#EXTM3U\n#EXTINF:2.0,\nseg.ts\n",
		2: "#EXTM3U\n#EXTINF:2.0,\nseg.ts\n",
	})
	_, err := newVerifier().VerifyEpisodePlaylist(context.Background(), fake.config(), 7788, 1, 9, "")
	if err == nil {
		t.Fatal("VerifyEpisodePlaylist(ep=9 of 2) succeeded, want a failure")
	}
	if !errors.Is(err, play.ErrEpisodeOutOfRange) {
		t.Errorf("error = %v, want it to wrap play.ErrEpisodeOutOfRange", err)
	}
}

func TestVerifyEpisodePlaylistProbeBoundary(t *testing.T) {
	const timeout = 200 * time.Millisecond
	for _, tc := range []struct {
		name, prefix, rest string
		delay              time.Duration
		index              int32
		want               error
	}{
		{"large HTML", "<html>", strings.Repeat("x", 256), 0, 1, nil},
		{"slow playlist", "#EXTM3U", "\n#EXTINF:2,\ns.ts\n", 2 * timeout, 0, nil},
		{"late magic", "#EXT", "M3U\n#EXTINF:2,\ns.ts\n", 2 * timeout, 1, nil},
		{"truncated playlist", "#EXTM3U\n", "", 0, 0, play.ErrUpstream},
		{"large playlist", "#EXTM3U\n", strings.Repeat("x", 256), 0, 0, play.ErrTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var raw, index atomic.Int32
			h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api":
					fmt.Fprintf(w, `{"code":1,"list":[{"vod_id":7788,"vod_name":"Show","vod_play_from":"A","vod_play_url":"第01集$http://%s/page?sig=ok"}]}`, r.Host)
				case "/page":
					raw.Add(1)
					if tc.want == play.ErrUpstream {
						w.Header().Set("Content-Length", "64")
					}
					fmt.Fprint(w, tc.prefix)
					w.(http.Flusher).Flush()
					select {
					case <-r.Context().Done():
						return
					case <-time.After(tc.delay):
					}
					fmt.Fprint(w, tc.rest)
				case "/page/index.m3u8":
					index.Add(1)
					if r.URL.RawQuery != "sig=ok" {
						http.NotFound(w, r)
						return
					}
					fmt.Fprint(w, "#EXTM3U\n#EXTINF:2,\ns.ts\n")
				default:
					http.NotFound(w, r)
				}
			}))
			defer h.Close()
			s := newVerifier()
			s.MaxPlaylistBytes = 128
			cfg := cms.Config{Key: "stub", API: h.URL + "/api", ProbeTimeout: timeout}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, err := s.VerifyEpisodePlaylist(ctx, cfg, 7788, 1, 1, "")
			if !errors.Is(err, tc.want) || raw.Load() != 1 || index.Load() != tc.index {
				t.Fatalf("raw=%d index=%d err=%v, want 1, %d, %v", raw.Load(), index.Load(), err, tc.index, tc.want)
			}
		})
	}
}
