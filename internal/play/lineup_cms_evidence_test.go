package play

// CMS year vs same-name-different-work at the playback entry.
//
// Playback is the third consumer of internal/select (with rk episode fetch and
// rk auto) and must reach the same verdict for the same candidate table: it
// passes Query{Title, Year from the work, Area from the work's origin} and lets
// the engine decide. These tests pin the two shapes the field report described and
// the long-running yearly entry the row asks about; everything is httptest and
// no test touches a real site or the registry.

import (
	"net/http"
	"strings"
	"testing"
)

// TestPlaybackSameNameDifferentRegionPicksByRegion: one site carries both exact
// title entries — the 2024 mainland short drama and the 2022 Korean drama. The
// work is the 2022 Korean drama (origin KR), so the region evidence must choose
// it, and the wrong entry must not be played or sampled.
func TestPlaybackSameNameDifferentRegionPicksByRegion(t *testing.T) {
	site := &fakeSite{
		key: "both",
		items: []fakeItem{
			{vodID: 145126, name: "黑暗荣耀", year: "2024", class: "现代都市", area: "中国大陆",
				lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(3)}},
			{vodID: 7747, name: "黑暗荣耀", year: "2022", class: "韩剧", area: "韩国",
				lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(16)}},
		},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); got != "both|7747|主线" {
		t.Fatalf("selected %q, want the 2022 Korean entry (both|7747|主线)", got)
	}
	if hits := fixture.sites.segmentHitsFor("/cdn/both/145126/第01集/seg.ts"); hits != 0 {
		t.Errorf("the 2024 mainland entry was sampled (%d hits); it is a different work", hits)
	}
}

// TestPlaybackLongRunningYearlyEntry: the work premiered in 2015 and the site
// carries this year's (2024) entry. The registry's persisted broadcast date for
// the requested episode is the evidence that admits it — the premiere year alone
// would (correctly) refuse a later year.
func TestPlaybackLongRunningYearlyEntry(t *testing.T) {
	name, year, origin := "极限挑战", 2015, "CN"
	longRunning := WorkRef{TMDBID: 200, MediaType: "tv", NameZH: name, Year: year, Origin: origin}
	site := &fakeSite{
		key: "stub",
		items: []fakeItem{
			{vodID: 9931, name: "极限挑战", year: "2024", class: "综艺", area: "中国大陆",
				remarks: "更新至2024-12-31期", lineOrder: []string{"主线"},
				lines: map[string][]fakeEpisode{"主线": episodeLine(12)}},
		},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{200: longRunning})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()
	// The registry persisted the broadcast date of the requested episode; this is
	// a local read, the same fact the date-coordinate locator uses.
	fixture.server.EpisodeAirDate = (&airDateLookup{
		dates: map[string]string{"200:1:1": "20241231"},
	}).lookup

	rec := fixture.get(t, "tmdb=200&type=tv&season=1&ep=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (yearly entry proven by its air date): %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); got != "stub|9931|主线" {
		t.Fatalf("selected %q, want stub|9931|主线", got)
	}

	// Without the persisted date the same request must refuse: a later year with no
	// period evidence cannot be told apart from a remake.
	plain := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{200: longRunning})
	plain.sites.addSite(t, site)
	plain.server.Sites = plain.sites.siteList()
	if rec := plain.get(t, "tmdb=200&type=tv&season=1&ep=1"); rec.Code != http.StatusBadGateway ||
		!strings.Contains(rec.Body.String(), "Missing target air year evidence") {
		t.Fatalf("without air_date: status = %d body = %q, want 502 naming the missing evidence",
			rec.Code, rec.Body.String())
	}
}

// TestPlaybackWrongRegionOnlyFailsLoudly: the 2022 Korean entry is missing and the
// site only has the 2024 mainland short drama. Playback must fail (502 + the
// selection detail) rather than play the wrong show.
func TestPlaybackWrongRegionOnlyFailsLoudly(t *testing.T) {
	site := &fakeSite{
		key: "wrong",
		items: []fakeItem{
			{vodID: 145126, name: "黑暗荣耀", year: "2024", class: "现代都市", area: "中国大陆",
				lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(3)}},
		},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=1")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "region conflict") {
		t.Errorf("body = %q, want the region-conflict detail", rec.Body.String())
	}
	if hits := fixture.sites.segmentHitsFor("/cdn/wrong/145126/第01集/seg.ts"); hits != 0 {
		t.Errorf("the wrong entry was sampled (%d hits)", hits)
	}
	if got := rec.Header().Get("X-RK-Selected"); got != "" {
		t.Errorf("X-RK-Selected = %q, want no selection", got)
	}
}

// TestPlaybackRemakeIsNotAYearlyEntry is the review counter-example at the
// playback entry: the work is the 1994 film, the site only carries the 2019
// same-name same-region remake. It has an exact title and an agreeing region, and
// the previous rule accepted it as a "yearly entry" and played it. Title + region
// prove the name, not the period; a remake must fail loudly instead.
func TestPlaybackRemakeIsNotAYearlyEntry(t *testing.T) {
	work1994 := WorkRef{TMDBID: 300, MediaType: "movie", NameZH: "倚天屠龙记", Year: 1994, Origin: "CN"}
	site := &fakeSite{
		key: "stub",
		items: []fakeItem{
			{vodID: 9001, name: "倚天屠龙记", year: "2019", class: "电影", area: "中国大陆",
				lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": {{name: "正片"}}}},
		},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{300: work1994})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=300&type=movie")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 for a same-name remake: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Missing target air year evidence") {
		t.Errorf("body = %q, want the missing-period-evidence reason", rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); got != "" {
		t.Errorf("X-RK-Selected = %q, want no selection", got)
	}
}

// TestPlaybackYearGapBetweenAnchorsIsRefused is the second review counter-example
// at the normal entry: the work premiered in 2015 and the requested episode airs
// in 2024, and the only candidate is a same-name same-region 2019 entry. The
// previous code bridged 2015..2024 into one interval and accepted 2019 as an exact
// year; no anchor is within tolerance of it, so it must be refused — and nothing
// may be fetched from the CDN.
func TestPlaybackYearGapBetweenAnchorsIsRefused(t *testing.T) {
	name, year, origin := "极限挑战", 2015, "CN"
	work2015 := WorkRef{TMDBID: 201, MediaType: "tv", NameZH: name, Year: year, Origin: origin}
	site := &fakeSite{
		key: "stub",
		items: []fakeItem{
			{vodID: 2019, name: "极限挑战", year: "2019", class: "综艺", area: "中国大陆",
				lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(6)}},
		},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{201: work2015})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()
	fixture.server.EpisodeAirDate = (&airDateLookup{
		dates: map[string]string{"201:1:1": "20241231"},
	}).lookup

	rec := fixture.get(t, "tmdb=201&type=tv&season=1&ep=1")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 for a 2019 entry with anchors 2015/2024: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "outside each") {
		t.Errorf("body = %q, want the per-anchor gap reason", rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); got != "" {
		t.Errorf("X-RK-Selected = %q, want no selection", got)
	}
	// No candidate was selected, so no playlist and no segment may be requested.
	if hits := cdnHits(site); hits != 0 {
		t.Errorf("CDN hits = %d, want 0 (a refused candidate must not be sampled)", hits)
	}
}

// TestPlaybackYearAnchorsAreCompatible holds the other side of the rule: the
// premiere year and the episode's actual airing year are both acceptable entries,
// and each really plays (the season pack is served either way).
func TestPlaybackYearAnchorsAreCompatible(t *testing.T) {
	name, year, origin := "极限挑战", 2015, "CN"
	work2015 := WorkRef{TMDBID: 202, MediaType: "tv", NameZH: name, Year: year, Origin: origin}
	for _, tc := range []struct{ vodYear, want string }{
		{"2015", "premiere year"},
		{"2024", "airing year"},
	} {
		site := &fakeSite{
			key: "stub",
			items: []fakeItem{
				{vodID: 9931, name: "极限挑战", year: tc.vodYear, class: "综艺", area: "中国大陆",
					lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(6)}},
			},
		}
		fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{202: work2015})
		fixture.sites.addSite(t, site)
		fixture.server.Sites = fixture.sites.siteList()
		fixture.server.EpisodeAirDate = (&airDateLookup{
			dates: map[string]string{"202:1:1": "20241231"},
		}).lookup

		rec := fixture.get(t, "tmdb=202&type=tv&season=1&ep=1")
		if rec.Code != http.StatusOK {
			t.Fatalf("vod_year %s (%s): status = %d, want 200: %s", tc.vodYear, tc.want, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("X-RK-Selected"); got != "stub|9931|主线" {
			t.Fatalf("vod_year %s: selected %q", tc.vodYear, got)
		}
	}
}

// TestPlaybackCoProductionRegionIsNotAConflict is the region-threshold regression
// at the normal entry: the work is Korean, and the only CMS entry is labelled
// "韩国 / 中国香港" (a co-production). The hard region filter must not eliminate it —
// the label names the target region, so collapsing it to one code (the previous
// behaviour: HK) turned a correct entry into a 502.
func TestPlaybackCoProductionRegionIsNotAConflict(t *testing.T) {
	work := WorkRef{TMDBID: 400, MediaType: "tv", NameZH: "某剧", Year: 2022, Origin: "KR"}
	site := &fakeSite{
		key: "stub",
		items: []fakeItem{
			{vodID: 7001, name: "某剧", year: "2022", class: "韩剧", area: "韩国 / 中国香港",
				lineOrder: []string{"主线"}, lines: map[string][]fakeEpisode{"主线": episodeLine(8)}},
		},
	}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{400: work})
	fixture.sites.addSite(t, site)
	fixture.server.Sites = fixture.sites.siteList()

	rec := fixture.get(t, "tmdb=400&type=tv&season=1&ep=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 for a co-production label naming the target region: %s",
			rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-RK-Selected"); got != "stub|7001|主线" {
		t.Fatalf("selected %q, want stub|7001|主线", got)
	}
}
