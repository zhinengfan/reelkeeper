package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/discover"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/pipeline"
	"github.com/zhinengfan/reelkeeper/internal/play"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestAutoRoundSharesStrictCMSGateAcrossFinderVerifierAndDiscovery(t *testing.T) {
	var active, peak, apiCalls atomic.Int32
	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api") {
			n := active.Add(1)
			for {
				old := peak.Load()
				if n <= old || peak.CompareAndSwap(old, n) {
					break
				}
			}
			apiCalls.Add(1)
			entered <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				active.Add(-1)
				return
			}
			active.Add(-1)
			_, _ = fmt.Fprintf(w, `{"code":1,"list":[{"vod_id":1,"vod_name":"Show","vod_year":"2024","vod_area":"中国大陆","vod_class":"tv","vod_play_from":"line","vod_play_url":"第01集$http://%s/1.m3u8"}]}`, r.Host)
			return
		}
		switch r.URL.Path {
		case "/1.m3u8":
			_, _ = fmt.Fprint(w, "#EXTM3U\n#EXTINF:2,\nseg.ts\n#EXT-X-ENDLIST\n")
		case "/seg.ts":
			writeFakeTSSegment(w)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	site := config.CMSSource{Key: "strict", Name: "Strict", API: upstream.URL + "/api", Alive: true,
		APIPolicy: config.CMSAPIPolicy{Background: config.CMSAPIRate{Burst: 1, RefillInterval: 10 * time.Millisecond, MaxInFlight: 1}}}
	finder, err := newAutoSourceFinder([]config.CMSSource{site}, nil, nil, nil, time.Second, func(string, ...any) {})
	if err != nil {
		t.Fatal(err)
	}
	verifier := newPlayEpisodeVerifier([]config.CMSSource{site}, nil, config.PlaybackRules{}, nil, cms.PurposeBackground)
	discoverySource, err := newConfiguredDiscoverSource(config.DiscoverSource{Source: discoverSourceCMS, Site: site.Key, Class: "tv"},
		[]config.CMSSource{site}, &discoverPullOptions{mediaType: discover.MediaTV})
	if err != nil {
		t.Fatal(err)
	}
	stack := &autoStack{
		finder:       finder,
		materializer: &autoMaterializer{verifier: verifier},
		discover: DiscoverBuilder{plan: &discoverPlan{entries: []discoverPlanEntry{{
			source: discoverySource, options: discover.Options{Class: "tv"},
		}}}},
	}
	gates := cms.NewSiteGateRegistry()
	defer gates.Close()
	stack.bindRoundState(cms.NewResultCache(cms.DefaultResultCacheCapacity), gates)
	sources, err := stack.discover.sources()
	if err != nil || len(sources) != 1 {
		t.Fatalf("discovery sources = %v/%v", sources, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	verifyDone := make(chan error, 1)
	go func() {
		_, err := verifier.Verify(ctx, 1, site.Key, 1, 1, 1)
		verifyDone <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("verifier did not reach the CMS")
	}
	findDone := make(chan error, 1)
	go func() {
		name := "Show"
		result, err := finder.FindSources(ctx, lifecycle.SourceRequest{
			Title: &registry.Title{TMDBID: 1, NameZH: &name, MediaType: "tv"}, Unrestricted: true,
		})
		if err == nil && len(result.Sources) == 0 {
			err = fmt.Errorf("finder returned no sources: %+v", result)
		}
		findDone <- err
	}()
	discoverDone := make(chan error, 1)
	go func() {
		items, err := sources[0].Pull(ctx, discover.Options{Class: "tv"})
		if err == nil && len(items) == 0 {
			err = fmt.Errorf("discovery returned no candidates")
		}
		discoverDone <- err
	}()
	time.Sleep(30 * time.Millisecond)
	if got := apiCalls.Load(); got != 1 {
		t.Fatalf("finder/verifier/discovery bypassed shared gate: API calls=%d", got)
	}
	close(release)
	for name, done := range map[string]<-chan error{"verifier": verifyDone, "finder": findDone, "discovery": discoverDone} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		case <-ctx.Done():
			t.Fatalf("%s did not finish: %v", name, ctx.Err())
		}
	}
	if peak.Load() != 1 {
		t.Fatalf("strict CMS peak=%d, want 1 across the whole auto round", peak.Load())
	}
}

func TestAutoRoundReleasesVerifierCMSGateScope(t *testing.T) {
	var apiCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api") {
			apiCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"code":1,"list":[{"vod_id":1,"vod_name":"Show","vod_year":"2024","vod_area":"中国大陆","vod_class":"tv","vod_play_from":"line","vod_play_url":"第01集$http://%s/1.m3u8"}]}`, r.Host)
			return
		}
		if r.URL.Path == "/1.m3u8" {
			_, _ = fmt.Fprint(w, "#EXTM3U\n#EXTINF:2,\nseg.ts\n#EXT-X-ENDLIST\n")
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()
	site := config.CMSSource{Key: "strict", Name: "Strict", API: upstream.URL + "/api", Alive: true,
		APIPolicy: config.CMSAPIPolicy{Background: config.CMSAPIRate{Burst: 1, RefillInterval: time.Second, MaxInFlight: 1}}}
	verifier := newPlayEpisodeVerifier([]config.CMSSource{site}, nil, config.PlaybackRules{}, nil, cms.PurposeBackground)
	st, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	stack := &autoStack{
		store:        st,
		engine:       lifecycle.New(st, nil),
		materializer: &autoMaterializer{verifier: verifier},
	}
	if _, err := stack.Run(context.Background(), pipeline.Options{DryRun: true}); err != nil {
		t.Fatalf("round: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := verifier.Verify(ctx, 1, site.Key, 1, 1, 1); err != nil {
		t.Fatalf("verification after round retained the closed gate scope: %v", err)
	}
	if got := apiCalls.Load(); got != 1 {
		t.Fatalf("post-round verification API calls=%d, want 1", got)
	}
}

func TestGuYuPlaybackAfterAutoWriteVerificationTimeout(t *testing.T) {
	for _, aggregate := range []bool{false, true} {
		t.Run(fmt.Sprintf("aggregate-L1=%t", aggregate), func(t *testing.T) {
			const budget = 2 * time.Second
			var hits atomic.Int64
			var first atomic.Bool
			first.Store(true)
			firstQuery := make(chan string, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api.php/provide/vod/":
					hits.Add(1)
					if first.CompareAndSwap(true, false) {
						firstQuery <- r.URL.RawQuery
						<-r.Context().Done()
						return
					}
					fmt.Fprintf(w, `{"code":1,"list":[{"vod_id":171577,"vod_name":"谷雨","vod_year":"2026","vod_area":"中国大陆","vod_play_from":"主线","vod_play_url":"第02集$http://%s/e2.m3u8#第03集$http://%s/e3.m3u8"}]}`, r.Host, r.Host)
				case "/e2.m3u8", "/e3.m3u8":
					fmt.Fprint(w, testM3U8Body)
				case "/seg.ts":
					writeFakeTSSegment(w)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(upstream.Close)
			t.Setenv("TMDB_API_KEY", "")
			t.Setenv("FNTV_TOKEN", "")
			t.Setenv("FLYNIU_TOKEN", "")
			dir := writeCLIConfigDir(t)
			api := upstream.URL + "/api.php/provide/vod/"
			if err := os.WriteFile(filepath.Join(dir, "sources.yaml"), []byte(fmt.Sprintf("cms:\n  - {key: demomirror, name: 示例镜像, api: %q, alive: true}\nplayback:\n  search_timeout: 100ms\n", api)), 0o600); err != nil {
				t.Fatal(err)
			}
			mediaRoot := t.TempDir()
			stack, err := newAutoStack(&globalOptions{config: dir}, autoBuildOptions{
				mediaRoot: mediaRoot, serveURL: testServeURL,
			})
			if err != nil {
				t.Fatalf("newAutoStack: %v", err)
			}
			defer stack.Close()
			name := "谷雨"
			title := &registry.Title{TMDBID: 42, NameZH: &name, MediaType: "tv"}
			jobs := []materializeJob{{ref: lifecycle.EpisodeRef{Season: 1, Episode: 2}, siteKey: "demomirror", vodID: 171577}}
			verifyBudget := 100 * time.Millisecond
			if aggregate {
				verifyBudget = budget
			}
			verifyCtx, cancel := context.WithTimeout(context.Background(), verifyBudget)
			var verifyErr error
			if aggregate {
				_, verifyErr = stack.materializer.verifier.(stableEpisodeVerifier).VerifyStable(verifyCtx, title, 1, 2)
			} else {
				_, verifyErr = stack.materializer.verifier.Verify(verifyCtx, title.TMDBID, jobs[0].siteKey, jobs[0].vodID, 1, 2)
			}
			cancel()
			if verifyErr == nil || (!strings.Contains(verifyErr.Error(), "timeout") && !strings.Contains(verifyErr.Error(), "deadline")) {
				t.Fatalf("auto L1 = %v, want a CMS timeout", verifyErr)
			}
			select {
			case q := <-firstQuery:
				if strings.Contains(q, "ids=171577") != !aggregate || strings.Contains(q, "wd=") != aggregate {
					t.Fatalf("auto L1 query = %q, stable = %t", q, aggregate)
				}
			default:
				t.Fatal("auto L1 never reached the CMS")
			}

			cfg := cms.Config{Key: "demomirror", API: api}
			srv := play.NewServer(func(key string) (cms.Config, bool) { return cfg, key == cfg.Key })
			srv.Logger = rklog.New(io.Discard, rklog.LevelInfo)
			srv.Sites = []cms.Config{cfg}
			srv.LookupTitle = func(_ context.Context, id int64) (*play.WorkRef, error) {
				return &play.WorkRef{TMDBID: id, MediaType: "tv", NameZH: name, Year: 2026, Origin: "CN"}, nil
			}
			sample := int64(1024)
			srv.Playback = config.PlaybackRules{Budget: budget, SampleBytes: sample}
			handler := srv.Handler()
			for _, path := range []string{"/hls?tmdb=42&type=tv&season=1&ep=2", "/hls?tmdb=42&type=tv&season=1&ep=3"} {
				ctx, cancel := context.WithTimeout(context.Background(), budget)
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx))
				inBudget := ctx.Err() == nil
				cancel()
				if rec.Code != http.StatusOK || !inBudget {
					t.Errorf("playback %s after L1 timeout = %d (%d API calls): %s", path, rec.Code, hits.Load(), rec.Body.String())
				}
			}
			if _, err := cms.New(cfg).Search(context.Background(), name); !errors.Is(err, cms.ErrEndpointsCoolingDown) {
				t.Errorf("background search after foreground success = %v, want the L1 cooldown", err)
			}
			if got := hits.Load(); got != 2 {
				t.Errorf("API hits = %d, want one L1 timeout plus one shared playback search", got)
			}
		})
	}
}

// Replay a site health failure: an auto CMS query times out,
// then viewers request E2 and E3 on the same API while auto polls again.
func TestGuYuPlaybackWithAndWithoutAutoSourceLookup(t *testing.T) {
	const rounds = 6
	const budget = 2 * time.Second
	for _, auto := range []bool{false, true} {
		t.Run(fmt.Sprintf("auto=%t", auto), func(t *testing.T) {
			var firstSearchTimesOut atomic.Bool
			firstSearchTimesOut.Store(auto)
			var hits, searches, details, playlists, segments, cancellations atomic.Int64
			canceled := make(chan struct{}, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api.php/provide/vod/":
					hits.Add(1)
					if r.URL.Query().Get("ids") != "" {
						details.Add(1)
					} else {
						searches.Add(1)
						if firstSearchTimesOut.CompareAndSwap(true, false) {
							<-r.Context().Done()
							cancellations.Add(1)
							canceled <- struct{}{}
							return
						}
					}
					fmt.Fprintf(w, `{"code":1,"list":[{"vod_id":171577,"vod_name":"谷雨","vod_year":"2026","vod_area":"中国大陆","vod_play_from":"主线","vod_play_url":"第02集$http://%s/e2.m3u8#第03集$http://%s/e3.m3u8"}]}`, r.Host, r.Host)
				case "/e2.m3u8", "/e3.m3u8":
					playlists.Add(1)
					fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nseg.ts\n#EXT-X-ENDLIST\n")
				case "/seg.ts":
					segments.Add(1)
					writeFakeTSSegment(w)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(upstream.Close)

			site := config.CMSSource{Key: "demomirror", API: upstream.URL + "/api.php/provide/vod/", Alive: true}
			cfg := cmsConfigFromSite(site)
			finder := &autoSourceFinder{sites: []config.CMSSource{site}, timeout: 50 * time.Millisecond}
			name := "谷雨"
			sourceRequest := lifecycle.SourceRequest{
				Title: &registry.Title{TMDBID: 42, NameZH: &name, MediaType: "tv"}, Unrestricted: true,
			}

			srv := play.NewServer(func(key string) (cms.Config, bool) { return cfg, key == cfg.Key })
			srv.Logger = rklog.New(io.Discard, rklog.LevelInfo)
			srv.Sites = []cms.Config{cfg}
			srv.LookupTitle = func(_ context.Context, id int64) (*play.WorkRef, error) {
				return &play.WorkRef{TMDBID: id, MediaType: "tv", NameZH: name, Year: 2026, Origin: "CN"}, nil
			}
			cacheOff := time.Duration(0)
			sample := int64(1024)
			srv.Playback = config.PlaybackRules{Budget: budget, CacheTTL: &cacheOff, SampleBytes: sample}
			handler := srv.Handler()

			var coolingSkips int
			restore := cms.SetHealthObserver(func(obs cms.EndpointObservation) {
				if obs.Site == site.Key && obs.Purpose == cms.PurposeBackground && obs.Action == cms.ActionCooldown {
					coolingSkips++
				}
			})
			t.Cleanup(func() { cms.SetHealthObserver(restore) })

			playRequests := []string{
				"/hls?tmdb=42&type=tv&season=1&ep=2",
				"/hls?tmdb=42&type=tv&season=1&ep=3",
			}
			passed := [2]int{}
			for i := 0; i < rounds; i++ {
				if auto {
					_, err := finder.FindSources(context.Background(), sourceRequest)
					want := "cooling down"
					if i == 0 {
						want = "deadline exceeded"
					}
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Fatalf("auto source lookup = %v, want %q", err, want)
					}
					if i == 0 {
						select {
						case <-canceled:
						case <-time.After(budget):
							t.Fatal("upstream did not see the timed-out auto client disconnect")
						}
					}
				}
				for j, path := range playRequests {
					ctx, cancel := context.WithTimeout(context.Background(), budget)
					rec := httptest.NewRecorder()
					handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx))
					inBudget := ctx.Err() == nil
					cancel()
					if rec.Code == http.StatusOK && inBudget && strings.Contains(rec.Body.String(), "/seg.ts") {
						passed[j]++
					} else {
						t.Errorf("round %d %s: status=%d in_budget=%t body=%s", i, path, rec.Code, inBudget, rec.Body.String())
					}
				}
			}
			var wantCancels int64
			wantSkips, wantSearches, wantDetails := 0, int64(1), int64(0)
			if auto {
				wantCancels = 1
				wantSkips, wantSearches = rounds-1, 2
			}
			t.Logf("E2=%d/%d E3=%d/%d, upstream API=%d (searches=%d details=%d), CDN=%d playlists/%d segments, cooling skips=%d, client cancellations=%d",
				passed[0], rounds, passed[1], rounds, hits.Load(), searches.Load(), details.Load(),
				playlists.Load(), segments.Load(), coolingSkips, cancellations.Load())
			// U3 shares successful search/detail answers across E2/E3 and repeated
			// rounds. Media playlists are still refreshed for every request. The
			// first auto lookup times out; later auto rounds still observe the
			// background endpoint cooldown even though playback can use its cache.
			if passed != [2]int{rounds, rounds} || hits.Load() != wantSearches+wantDetails ||
				searches.Load() != wantSearches || details.Load() != wantDetails || coolingSkips > wantSkips ||
				segments.Load() != 2*rounds || playlists.Load() < rounds*2 || cancellations.Load() != wantCancels {
				t.Fatal("unexpected playback success rate or upstream traffic")
			}
		})
	}
}
