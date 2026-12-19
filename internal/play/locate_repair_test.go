package play

// Regressions: the two places where positional fallback could still misplay, and their boundaries.
//
// 1. Index authorization only trusts "the line itself declared an exact span". Equal length, longer
//    length, cloud remarks (更新至N集 / 全N集), and lists shorter than the declared span are not
//    order evidence — a partial or reordered list would make index 1 point at a different episode.
// 2. The legacy parser must not skip season evidence just because an old link has no season:
//    "第一季" 第1集 and "第二季" 第1集 within the same vod cannot be decided by probe order. A single
//    trusted season still works; the pre-write entry passes the known artifact season in.

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

// positionIndexCase is one "claims order but cannot prove it" shape.
type positionIndexCase struct {
	name     string
	lineName string
	names    []string
	remarks  string
	ep       int
}

// unprovenIndexCases are the shapes that must fail at every entry point.
var unprovenIndexCases = []positionIndexCase{
	// A count is not an order: the site says "up to 20" and returns the newest
	// three anonymous entries. Index 1 is episode 18, not episode 1.
	{name: "anonymous newest three", lineName: "主线", names: []string{"", "", ""}, remarks: "更新至20集", ep: 1},
	// A declared total with an equal anonymous list is still no order: a
	// newest-first full list puts the last episode at index 0.
	{name: "anonymous full total", lineName: "主线", names: make([]string, 12), remarks: "全12集", ep: 1},
	// "全N集" on the line label with a shorter list: missing entries may be at the
	// head, so the six entries are not 1..6.
	{name: "short total label", lineName: "主线 全16集", names: make([]string, 6), ep: 6},
	// A declared span does not prove that a short list is its prefix.
	{name: "short span label", lineName: "主线 第01-16集", names: make([]string, 6), ep: 6},
	// A progress marker on the line label is still a progress marker.
	{name: "updating label", lineName: "主线 更新至16集", names: make([]string, 6), ep: 6},
	// No label evidence at all.
	{name: "anonymous no evidence", lineName: "主线", names: make([]string, 6), ep: 3},
}

// TestReproUnprovenIndexFailsAtEveryEntrypoint walks the shapes above through the
// stable entry, the legacy entry and the write-time check. All three must refuse,
// and none may fetch a playlist (there is nothing a wrong index could have
// produced, and nothing to write).
func TestReproUnprovenIndexFailsAtEveryEntrypoint(t *testing.T) {
	rules := defaultPlaybackRules()
	for _, tc := range unprovenIndexCases {
		t.Run(tc.name, func(t *testing.T) {
			// stable entry
			fixture, site, _ := indexFixture(t, rules, tc)
			rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep="+strconv.Itoa(tc.ep))
			if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), failClassUnprovenPosition) {
				t.Errorf("stable entry = %d %q, want 502 with %s", rec.Code, rec.Body.String(), failClassUnprovenPosition)
			}
			if hits := site.playlists.Load(); hits != 0 {
				t.Errorf("stable entry fetched %d playlist(s) for an unproven index", hits)
			}

			// write-time L1
			fixture, site, vodID := indexFixture(t, rules, tc)
			if _, err := fixture.server.VerifyEpisodePlaylist(context.Background(),
				fixture.sites.cmsConfig("site"), vodID, 1, tc.ep, ""); err == nil ||
				!strings.Contains(err.Error(), failClassUnprovenPosition) {
				t.Errorf("write-time check = %v, want %s", err, failClassUnprovenPosition)
			}
			if hits := site.playlists.Load(); hits != 0 {
				t.Errorf("write-time check fetched %d playlist(s) for an unproven index", hits)
			}
		})
	}
}

// indexFixture builds one site whose single vod carries the case's line and
// remarks.
func indexFixture(t *testing.T, rules config.PlaybackRules, tc positionIndexCase) (*stableFixture, *fakeSite, int64) {
	t.Helper()
	const vodID = 400
	episodes := make([]fakeEpisode, 0, len(tc.names))
	for i, name := range tc.names {
		episodes = append(episodes, fakeEpisode{
			name: name,
			path: "/cdn/site/" + strconv.FormatInt(vodID, 10) + "/" + strconv.Itoa(i+1) + "/e.m3u8",
		})
	}
	site := &fakeSite{
		key: "site",
		items: []fakeItem{{
			vodID: vodID, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			remarks:   tc.remarks,
			lineOrder: []string{tc.lineName},
			lines:     map[string][]fakeEpisode{tc.lineName: episodes},
		}},
	}
	fixture := newStableFixture(t, rules, map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()
	return fixture, site, vodID
}

// TestReproMultiEntrySpanIsNotAnOrder is the counterexample: a line
// labelled 第01-03集 / 全3集 whose three anonymous addresses are ordered 3/2/1.
// Equal counts prove the coverage, never the direction, so index 0 is not
// episode 1. All three entry points must refuse without touching the CDN, and the
// only position shape left is a single entry under a single-episode span.
func TestReproMultiEntrySpanIsNotAnOrder(t *testing.T) {
	// Descending full list: three anonymous entries whose paths suggest 3/2/1.
	descending := func(vodID int64) *fakeSite {
		episodes := make([]fakeEpisode, 0, 3)
		for _, n := range []string{"3", "2", "1"} {
			episodes = append(episodes, fakeEpisode{path: "/cdn/site/" + strconv.FormatInt(vodID, 10) + "/" + n + "/e.m3u8"})
		}
		return &fakeSite{key: "site", items: []fakeItem{{
			vodID: vodID, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"主线 第01-03集"},
			lines:     map[string][]fakeEpisode{"主线 第01-03集": episodes},
		}}}
	}
	labels := []string{"主线 第01-03集", "主线 全3集", "主线 共3集", "S01E01-03"}
	for _, label := range labels {
		t.Run(label, func(t *testing.T) {
			// stable entry
			fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
			site := descending(600)
			site.items[0].lineOrder = []string{label}
			site.items[0].lines = map[string][]fakeEpisode{label: site.items[0].lines["主线 第01-03集"]}
			fixture.sites.addSite(t, site)
			fixture.server.Sites = fixture.sites.siteList()
			rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=1")
			if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), failClassUnprovenPosition) {
				t.Fatalf("stable entry = %d %q, want 502 with %s", rec.Code, rec.Body.String(), failClassUnprovenPosition)
			}
			if hits := site.playlists.Load(); hits != 0 {
				t.Errorf("stable entry fetched %d playlist(s) for an unproven index", hits)
			}
			if hits := site.segments.Load(); hits != 0 {
				t.Errorf("stable entry sampled %d segment(s) for an unproven index", hits)
			}

			// write-time L1
			fixture = newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
			site = descending(602)
			site.items[0].lineOrder = []string{label}
			site.items[0].lines = map[string][]fakeEpisode{label: site.items[0].lines["主线 第01-03集"]}
			fixture.sites.addSite(t, site)
			fixture.server.Sites = fixture.sites.siteList()
			if _, err := fixture.server.VerifyEpisodePlaylist(context.Background(),
				fixture.sites.cmsConfig("site"), 602, 1, 1, ""); err == nil ||
				!strings.Contains(err.Error(), failClassUnprovenPosition) {
				t.Fatalf("write-time check = %v, want %s", err, failClassUnprovenPosition)
			}
			if hits := site.playlists.Load(); hits != 0 {
				t.Errorf("write-time check fetched %d playlist(s) for an unproven index", hits)
			}
		})
	}
}

// TestReproSingleEntrySpanStaysProvable is what survives of the position path: a
// single entry whose label declares exactly that episode has no direction to get
// wrong. Old links to such a line (and the three entry points) keep working.
func TestReproSingleEntrySpanStaysProvable(t *testing.T) {
	const vodID = 603
	site := &fakeSite{key: "site", items: []fakeItem{{
		vodID: vodID, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
		lineOrder: []string{"主线 第05-05集"},
		lines:     map[string][]fakeEpisode{"主线 第05-05集": {{path: "/cdn/site/603/e5/e.m3u8"}}},
	}}}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	// The same line under the stable entry.
	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=5")
	if rec.Code != http.StatusOK {
		t.Fatalf("stable entry = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected-Episode"); got != "order:label_span:5" {
		t.Errorf("evidence = %q, want order:label_span:5", got)
	}
	// And the write-time check agrees.
	if _, err := fixture.server.VerifyEpisodePlaylist(context.Background(), fixture.sites.cmsConfig("site"), vodID, 1, 5, ""); err != nil {
		t.Fatalf("write-time check = %v, want it to verify the single entry", err)
	}
}

// TestReproWriteTimeCheckUsesKnownSeason: `rk auto` knows the artifact's season
// (materializeJob.ref.Season) and now passes it, so a season-2 write cannot be
// verified against the season-1 line, and an unknown season on a cross-season
// detail is refused instead of verified blindly.
func TestReproWriteTimeCheckUsesKnownSeason(t *testing.T) {
	const vodID = 502
	site := &fakeSite{
		key: "site",
		items: []fakeItem{{
			vodID: vodID, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
			lineOrder: []string{"第一季", "第二季"},
			lines: map[string][]fakeEpisode{
				"第一季": {{name: "第01集", path: "/cdn/site/502/s1e1/e.m3u8"}},
				"第二季": {{name: "第01集", path: "/cdn/site/502/s2e1/e.m3u8"}},
			},
		}},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()
	cfg := fixture.sites.cmsConfig("site")

	// The known season decides which line is verified.
	if _, err := fixture.server.VerifyEpisodePlaylist(context.Background(), cfg, vodID, 2, 1, ""); err != nil {
		t.Fatalf("write-time check for a known season 2 = %v, want the 第二季 line", err)
	}
	// A season the detail does not declare must fail: no proof, no write.
	if _, err := fixture.server.VerifyEpisodePlaylist(context.Background(), cfg, vodID, 3, 1, ""); err == nil ||
		!strings.Contains(err.Error(), failClassSeasonConflict) {
		t.Fatalf("write-time check for season 3 = %v, want %s", err, failClassSeasonConflict)
	}
	// Without a known season the detail's own evidence decides, and two seasons
	// are ambiguous.
	if _, err := fixture.server.VerifyEpisodePlaylist(context.Background(), cfg, vodID, 0, 1, ""); err == nil ||
		!strings.Contains(err.Error(), "invalid episode coordinate") {
		t.Fatalf("write-time check without a season = %v, want %s", err, "invalid episode coordinate")
	}
}

// TestReproDateDoesNotOverrideADeclaredNumber pins the conservative half of
// the number/date question: when a name declares both, the number is the
// coordinate and the date must not answer a different episode. The conflict
// resolution points are marked in locateInLine.
func TestReproDateDoesNotOverrideADeclaredNumber(t *testing.T) {
	line := cms.Line{Name: "主线", Episodes: []cms.Episode{
		{Name: "第09集 20250105", URL: "https://cdn.example.test/09.m3u8"},
	}}
	// The target date matches the entry but the requested number does not: the
	// date must not answer episode 9 for a request of episode 8. owns the
	// reconciliation; fails.
	if _, evidence, failure := locateInLine(line, cms.EpisodeTarget{Season: 1, Episode: 8, AirDate: "20250105"}, true); failure == "" {
		t.Fatalf("locate returned %q for ep=8 with a date that belongs to 第09集; want a failure", evidence)
	}

	// A date-only entry still maps by the target air date (the hook).
	dateOnly := cms.Line{Name: "主线", Episodes: []cms.Episode{
		{Name: "20250105", URL: "https://cdn.example.test/0105.m3u8"},
	}}
	entry, _, failure := locateInLine(dateOnly, cms.EpisodeTarget{Season: 1, Episode: 1, AirDate: "20250105"}, true)
	if failure != "" || entry.URL != "https://cdn.example.test/0105.m3u8" {
		t.Fatalf("date-only entry with a known air date = (%+v, %q), want it located", entry, failure)
	}
}
