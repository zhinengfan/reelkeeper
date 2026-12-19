package play

// position-fallback safety: the same coordinate guard at every call site —
// stable entry /hls?tmdb=&type=&season=&ep= and write-time L1
// Server.VerifyEpisodePlaylist (what `rk auto` checks before writing). The
// production samples reproduced here are from the 2026-11-23 report (§2.5/§2.6):
// a 综艺 line named 20250105 / 20230827期 with positional_fallback on used to
// answer 200 with `X-Rk-Selected-Episode: position:1` — it played the newest
// episode instead of S01E01. Every case below asserts the request/verification
// *fails* instead, and that no playlist was fetched for the episode that would
// have been wrong.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

// positionScenario is one CMS line shape and the answer it must give for one
// requested episode.
type positionScenario struct {
	name     string
	lineName string
	names    []string
	ep       int
	// play reports whether the requested entry can be proven.
	play bool
	// class is the failure class expected when play is false.
	class string
}

func positionScenarios() []positionScenario {
	return []positionScenario{
		// Date-named 综艺 line, newest first — the shape that played the wrong
		// episode (我家的熊孩子 / Running Man / 认识的哥哥).
		{name: "date descending", lineName: "主线", names: []string{"20250105", "20241229", "20241222"}, ep: 1, class: failClassDateUnmapped},
		// The 期 suffix spelling from the report.
		{name: "date with 期 suffix", lineName: "主线", names: []string{"20230827期", "20230820期"}, ep: 2, class: failClassDateUnmapped},
		// 第20250105期 used to be read as "episode 2025" by the 第N pattern.
		{name: "date inside 第N期", lineName: "主线", names: []string{"第20250105期", "第20241229期"}, ep: 1, class: failClassDateUnmapped},
		// Mixed labels: two readable numbers and one unexplained name; ep=3 may be
		// the unexplained entry, which nothing proves.
		{name: "mixed labels", lineName: "主线", names: []string{"第01集", "第02集", "特别篇"}, ep: 3, class: failClassMixedLabels},
		// One entry whose name says nothing: not positional material.
		{name: "single unknown name", lineName: "主线", names: []string{"特别节目"}, ep: 1, class: failClassUnprovenPosition},
		// Equal counts prove coverage, not direction: the label
		// declares 01-03 but nothing says the three entries are listed 1,2,3.
		{name: "multi-entry span is not an order", lineName: "主线 第01-03集", names: []string{"上", "中", "下"}, ep: 2, class: failClassUnprovenPosition},
		// The one direction-free shape: a single entry under a single-episode span.
		{name: "single entry single-episode span", lineName: "主线 第02-02集", names: []string{"正片"}, ep: 2, play: true},
		// Explicit labels: the number in the name is the coordinate.
		{name: "explicit labels", lineName: "主线", names: []string{"第01集", "第02集"}, ep: 2, play: true},
	}
}

// positionFixture builds one site whose single vod carries the scenario's line.
func positionFixture(t *testing.T, rules config.PlaybackRules, scenario positionScenario) (*stableFixture, *fakeSite, int64) {
	t.Helper()
	const vodID = 400
	episodes := make([]fakeEpisode, 0, len(scenario.names))
	for i, name := range scenario.names {
		episodes = append(episodes, fakeEpisode{
			name: name,
			path: "/cdn/site/" + strconv.FormatInt(vodID, 10) + "/" + strconv.Itoa(i+1) + "/e.m3u8",
		})
	}
	site := &fakeSite{
		key: "site",
		items: []fakeItem{{
			vodID: vodID, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{scenario.lineName},
			lines:     map[string][]fakeEpisode{scenario.lineName: episodes},
		}},
	}
	fixture := newStableFixture(t, rules, map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()
	return fixture, site, vodID
}

// TestEpisodePositionGuardAcrossEntrypoints is the regression: for every line
// shape, the stable entry, the legacy entry and the write-time check must agree,
// and a refused coordinate must not fetch any playlist (nothing to "accidentally
// write" later).
func TestEpisodePositionGuardAcrossEntrypoints(t *testing.T) {
	rules := defaultPlaybackRules()
	for _, scenario := range positionScenarios() {
		t.Run(scenario.name, func(t *testing.T) {
			// --- stable entry (/hls?tmdb=...) --------------------------------
			fixture, site, _ := positionFixture(t, rules, scenario)
			checkStableAnswer(t, scenario, fixture.get(t, "tmdb=100&type=tv&season=1&ep="+strconv.Itoa(scenario.ep)), site)

			// --- write-time L1 check -----------------------------------------
			fixture, site, vodID := positionFixture(t, rules, scenario)
			_, err := fixture.server.VerifyEpisodePlaylist(context.Background(),
				fixture.sites.cmsConfig("site"), vodID, 1, scenario.ep, "")
			if scenario.play {
				if err != nil {
					t.Fatalf("write-time check refused a provable episode: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("write-time check accepted a coordinate it cannot prove (the strm would be written)")
			}
			if !strings.Contains(err.Error(), scenario.class) {
				t.Errorf("write-time error = %q, want class %s", err.Error(), scenario.class)
			}
			if hits := site.playlists.Load(); hits != 0 {
				t.Errorf("write-time check fetched %d playlist(s) for an unproven coordinate", hits)
			}
		})
	}
}

func checkStableAnswer(t *testing.T, scenario positionScenario, rec *httptest.ResponseRecorder, site *fakeSite) {
	t.Helper()
	if scenario.play {
		if rec.Code != http.StatusOK {
			t.Fatalf("stable entry status = %d, want 200: %s", rec.Code, rec.Body.String())
		}
		return
	}
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("stable entry status = %d, want 502 for %s: %s", rec.Code, scenario.class, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), scenario.class) {
		t.Errorf("stable entry body = %q, want class %s", rec.Body.String(), scenario.class)
	}
	if hits := site.playlists.Load(); hits != 0 {
		t.Errorf("stable entry fetched %d playlist(s) for an unproven coordinate", hits)
	}
	if hits := site.segments.Load(); hits != 0 {
		t.Errorf("stable entry sampled %d segment(s) for an unproven coordinate", hits)
	}
}

// TestPositionalFallbackOffRefusesEveryEntrypoint pins the configuration itself:
// with playback.positional_fallback: false, even a line that declares its order
// is refused at all three call sites (the operator asked for no position at all).
func TestPositionalFallbackOffRefusesEveryEntrypoint(t *testing.T) {
	disabled := false
	rules := defaultPlaybackRules()
	rules.PositionalFallback = &disabled

	scenario := positionScenario{name: "declared span", lineName: "主线 第01-03集", names: []string{"上", "中", "下"}, ep: 2}

	fixture, site, vodID := positionFixture(t, rules, scenario)
	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=2")
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), failClassUnlabeledMixed) {
		t.Fatalf("stable entry = %d %q, want 502 with %s", rec.Code, rec.Body.String(), failClassUnlabeledMixed)
	}
	if hits := site.playlists.Load(); hits != 0 {
		t.Errorf("stable entry fetched %d playlist(s) with positional fallback off", hits)
	}

	fixture, _, vodID = positionFixture(t, rules, scenario)
	if _, err := fixture.server.VerifyEpisodePlaylist(context.Background(),
		fixture.sites.cmsConfig("site"), vodID, 1, 2, ""); err == nil ||
		!strings.Contains(err.Error(), failClassUnlabeledMixed) {
		t.Fatalf("write-time check = %v, want %s", err, failClassUnlabeledMixed)
	}
}

// TestRemarksAreNeverOrderEvidence pins the narrowed order source:
// vod_remarks is work-level metadata and never authorizes an index, no matter
// whether its count equals, exceeds or falls short of the entry count.
func TestRemarksAreNeverOrderEvidence(t *testing.T) {
	anonymous := func(count int) cms.Line {
		episodes := make([]cms.Episode, 0, count)
		for i := 0; i < count; i++ {
			episodes = append(episodes, cms.Episode{URL: "https://cdn.example.test/a" + strconv.Itoa(i) + ".m3u8"})
		}
		return cms.Line{Name: "主线", Episodes: episodes}
	}
	for _, count := range []int{3, 16} {
		for _, remarks := range []string{"更新至16集", "全16集", "共16集", "更新至20集"} {
			line := anonymous(count)
			if _, _, failure := locateInLine(line, cms.EpisodeTarget{Season: 1, Episode: 1}, true); failure != failClassUnprovenPosition {
				t.Errorf("%d anonymous entries + remarks %q: failure = %q, want %q",
					count, remarks, failure, failClassUnprovenPosition)
			}
		}
	}
	// A label span over several anonymous entries is still not an order (the
	// count matches, the direction does not exist): refused, not guessed.
	line := anonymous(3)
	line.Name = "主线 第01-03集"
	if _, _, failure := locateInLine(line, cms.EpisodeTarget{Season: 1, Episode: 2}, true); failure != failClassUnprovenPosition {
		t.Errorf("three-entry label span: failure = %q, want %q", failure, failClassUnprovenPosition)
	}
	// A single entry under a single-episode span is the one provable position.
	single := anonymous(1)
	single.Name = "主线 第05-05集"
	entry, evidence, failure := locateInLine(single, cms.EpisodeTarget{Season: 1, Episode: 5}, true)
	if failure != "" {
		t.Fatalf("single entry under 第05-05集: failure = %q, want it to play", failure)
	}
	if entry.URL == "" || evidence != "order:label_span:5" {
		t.Errorf("entry = %+v evidence = %q, want the only entry with order:label_span:5", entry, evidence)
	}
}

// TestDateCoordinatesAreReadyForP1 pins the shared entry point the variety-show
// date coordinate will use: EpisodeTarget.AirDate is the only input that turns a date line into
// a coordinate, and no caller sets it (see episodeTarget).
func TestDateCoordinatesAreReadyForP1(t *testing.T) {
	line := cms.Line{Name: "主线", Episodes: []cms.Episode{
		{Name: "20250105", URL: "https://cdn.example.test/0105.m3u8"},
		{Name: "20241229", URL: "https://cdn.example.test/1229.m3u8"},
	}}
	if got := episodeTarget(1, 2); got.AirDate != "" {
		t.Fatalf("episodeTarget carries an air date (%q): P0 has no persisted air_date yet", got.AirDate)
	}
	target := cms.EpisodeTarget{Season: 1, Episode: 2, AirDate: "2024-12-29"}
	entry, evidence, failure := locateInLine(line, target, true)
	if failure != "" {
		t.Fatalf("date line with a known air date: failure = %q, want it to locate", failure)
	}
	if entry.URL != "https://cdn.example.test/1229.m3u8" || evidence != "date:20241229" {
		t.Errorf("entry = %+v evidence = %q, want the 20241229 entry with date evidence", entry, evidence)
	}
}
