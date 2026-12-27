//go:build panload && (linux || darwin)

package pan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/play"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
	"github.com/zhinengfan/reelkeeper/internal/source/pan/panwire"
)

var offlineChild = flag.String("pan-fixture", "", "path to the offline search test executable")

var installedChild = flag.String("pan-installed", "", "path to the bundled search executable")

func TestInstalledPanSearchCatalog(t *testing.T) {
	if *installedChild == "" {
		t.Skip("run scripts/check-pansearch-linux.sh")
	}
	ctx, cancel := context.WithTimeout(context.Background(), panwire.RoundTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, *installedChild, "--check")
	cmd.Env = []string{}
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("bundled registry check: %v", err)
	}
	var got struct {
		Commit, Protocol  string
		Plugins, Channels int
	}
	if json.Unmarshal(raw, &got) != nil {
		t.Fatal("invalid bundled registry response")
	}
	commit, rows := panwire.Catalog()
	plugins, channels := 0, 0
	for _, row := range rows {
		if !row.Selectable() {
			continue
		}
		if strings.HasPrefix(row.ID, "plugin:") {
			plugins++
		} else {
			channels++
		}
	}
	if commit == "" || got.Commit != commit || got.Protocol != panwire.Protocol() ||
		got.Plugins != plugins || got.Channels != channels {
		t.Fatal("installed search child and rk disagree on the upstream revision, protocol or selected registry")
	}
	t.Logf("commit=%s protocol=%s plugins=%d channels=%d", commit, got.Protocol, plugins, channels)
}

func TestPlaybackDuringPanSearch(t *testing.T) {
	if *offlineChild == "" {
		t.Skip("run scripts/check-pansearch-load.sh")
	}
	cmd := exec.Command(*offlineChild, "--offline-fixture")
	cmd.Env = []string{}
	if result, err := cmd.Output(); err != nil || string(result) != "offline\n" {
		t.Fatal("expected the offline fixture, no search attempted")
	}
	ids := channelIDs(t, 20)
	server, segment, reads := playbackFixture(t)
	client := server.Client()
	client.Timeout = 5 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	fetch := func(uri string) ([]byte, time.Duration) {
		start := time.Now()
		resp, err := client.Get(uri)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != 200 {
			t.Fatal("playback request failed")
		}
		return body, time.Since(start)
	}
	pair := func() (time.Duration, time.Duration) {
		b, d1 := fetch(server.URL + "/hls?tmdb=1&type=tv&season=1&ep=1")
		base, _ := url.Parse(server.URL)
		pl, err := play.Parse(string(b), base)
		if err != nil || len(pl.Segments) != 1 || !strings.HasPrefix(pl.Segments[0].URI, server.URL+"/seg.ts?") {
			t.Fatal("playlist missing its local segment")
		}
		b, d2 := fetch(pl.Segments[0].URI)
		if !bytes.Equal(b, segment) {
			t.Fatal("segment content mismatch")
		}
		return d1, d2
	}
	for range 10 {
		pair()
	}
	var p95, requests [2][]time.Duration
	for trial := 1; trial <= 5; trial++ {
		for _, load := range []int{0, 1} {
			start := time.Now()
			before := reads.Load()
			done := make(chan error, 1)
			if load == 1 {
				go func() { done <- searchStress(ids) }()
			}
			var playlists, segments []time.Duration
			for time.Since(start) < 6*time.Second {
				p, s := pair()
				playlists = append(playlists, p)
				segments = append(segments, s)
			}
			if load == 1 {
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				default:
					t.Fatal("search did not finish within playback window")
				}
			}
			if n := reads.Load() - before; n < int64(len(segments)) {
				t.Fatal("origin did not serve segments")
			}
			requests[load] = append(requests[load], playlists...)
			requests[load] = append(requests[load], segments...)
			p := percentile(append(slices.Clone(playlists), segments...), 95)
			p95[load] = append(p95[load], p)
			t.Logf("trial=%d search=%d seconds=%.3f pairs=%d p95_us=%d playlist_us=%d segment_us=%d playback_errors=0",
				trial, load, time.Since(start).Seconds(), len(segments), p.Microseconds(), percentile(playlists, 95).Microseconds(), percentile(segments, 95).Microseconds())
		}
	}
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_CHILDREN, &usage); err != nil {
		t.Fatal(err)
	}
	rss := usage.Maxrss
	if runtime.GOOS == "linux" {
		rss *= 1024
	}
	base, stress := percentile(requests[0], 95), percentile(requests[1], 95)
	t.Logf("baseline_count=%d stressed_count=%d baseline_us=%d stressed_us=%d change_pct=%.2f", len(requests[0]), len(requests[1]), base.Microseconds(), stress.Microseconds(), 100*(float64(stress)/float64(base)-1))
	t.Logf("trial_medians_us=%d,%d child_peak_bytes=%d child_cpu_ms=%d", percentile(p95[0], 50).Microseconds(), percentile(p95[1], 50).Microseconds(), rss, (usage.Utime.Nano()+usage.Stime.Nano())/1e6)
	if stress*10 > base*11 || rss <= 0 || rss > 256<<20 {
		t.Error("synthetic budget not met or RSS unavailable")
	}
}

func percentile(data []time.Duration, p int) time.Duration {
	slices.Sort(data)
	return data[(len(data)*p+99)/100-1]
}

func playbackFixture(t *testing.T) (*httptest.Server, []byte, *atomic.Int64) {
	t.Helper()
	const list = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXTINF:2,\nclip.ts\n#EXT-X-ENDLIST\n"
	packet := make([]byte, 188)
	packet[0] = 0x47
	segment := bytes.Repeat(packet, 1024)
	var reads atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(3 * time.Millisecond)
		switch r.URL.Path {
		case "/sample.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			io.WriteString(w, list)
		case "/clip.ts":
			reads.Add(1)
			w.Header().Set("Content-Type", "video/mp2t")
			w.Write(segment)
		default:
			fmt.Fprintf(w, `{"code":1,"list":[{"vod_id":1,"vod_name":"纸灯塔","vod_year":"2022","type_name":"电视剧","vod_play_from":"HLS","vod_play_url":%q}]}`, "第01集$http://"+r.Host+"/sample.m3u8")
		}
	}))
	t.Cleanup(up.Close)
	cfg := cms.Config{Key: "sample", Name: "sample", API: up.URL}
	player := play.NewServer(func(key string) (cms.Config, bool) { return cfg, key == cfg.Key })
	player.Sites = []cms.Config{cfg}
	player.Logger = rklog.New(io.Discard, rklog.LevelError)
	player.LookupTitle = func(context.Context, int64) (*play.WorkRef, error) {
		return &play.WorkRef{TMDBID: 1, NameZH: "纸灯塔", Year: 2022, MediaType: "tv"}, nil
	}
	server := httptest.NewServer(player.Handler())
	t.Cleanup(server.Close)
	return server, segment, &reads
}

func searchStress(ids []string) error {
	state := &builtinSearch{path: *offlineChild}
	for i, tc := range []struct{ query, status string }{
		{"oversize", panwire.Limit}, {"memory", panwire.OK}, {"crash", panwire.Crashed}, {"slow", panwire.Timeout}, {"recover", panwire.OK},
	} {
		c := New(Config{Base: BuiltinBase, ApprovedSources: ids[i*4 : (i+1)*4]})
		c.builtin = state
		r, err := c.SearchWithStatus(context.Background(), tc.query, 0)
		if tc.status == panwire.OK {
			if err != nil || len(r.Hints) != 4 || r.Partial {
				return fmt.Errorf("fixture %s lost results", tc.query)
			}
		} else if !errors.Is(err, ErrBuiltinFailed) || !r.Partial {
			return fmt.Errorf("fixture %s did not fail safely", tc.query)
		}
		if len(r.Sources) != 4 {
			return fmt.Errorf("fixture %s lost statuses", tc.query)
		}
		for _, s := range r.Sources {
			if s.Status != tc.status {
				return fmt.Errorf("fixture %s got %s", tc.query, s.Status)
			}
		}
	}
	return nil
}
