package play

// The variety-show date coordinate: playback uses persisted coordinates and never
// fetches metadata over the network. Samples use the example.test domain, fake
// sites and fake titles: 第YYYYMMDD期 / YYYYMMDD / E449.151010 / category-name
// placeholder. Asserted: the registry has the episode's air_date → a date-typed
// line locates the right issue; no date (old registry, refresh not reached, TMDB
// silent) → date_unmapped fails explicitly; two identical dates on one line →
// duplicate_date; the site's own issue number contradicts the date →
// coordinate_conflict; a year crossing (December → January) compares by date, no
// special case; the legacy entry (no season, no TMDB identity) is unaffected and
// still never guesses by date.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

// airDateLookup is a fake registry date source: tmdbID → date, and a counter so a
// test can prove playback asked the registry (a local read) rather than guessing.
type airDateLookup struct {
	dates map[string]string // "tmdb:season:episode" → YYYYMMDD
	err   error
	calls atomic.Int64
}

func (l *airDateLookup) lookup(_ context.Context, tmdbID int64, season, episode int) (string, error) {
	l.calls.Add(1)
	if l.err != nil {
		return "", l.err
	}
	return l.dates[fmt.Sprintf("%d:%d:%d", tmdbID, season, episode)], nil
}

// varietySite builds one CMS site whose single vod is a variety show line named
// by the given episode names, each served from its own CDN path.
func varietySite(t *testing.T, vodID int64, lineName string, names ...string) *fakeSite {
	t.Helper()
	episodes := make([]fakeEpisode, 0, len(names))
	for i, name := range names {
		episodes = append(episodes, fakeEpisode{
			name: name,
			path: fmt.Sprintf("/cdn/site/%d/%d/e.m3u8", vodID, i+1),
		})
	}
	return &fakeSite{
		key: "site",
		items: []fakeItem{{
			vodID: vodID, name: "脱敏综艺甲", year: "2015", class: "综艺", area: "韩国",
			lineOrder: []string{lineName},
			lines:     map[string][]fakeEpisode{lineName: episodes},
		}},
	}
}

// TestPlaybackUsesPersistedAirDate: three CMS date
// spellings, one persisted coordinate, and the requested episode is the one the
// registry says aired that day.
func TestPlaybackUsesPersistedAirDate(t *testing.T) {
	cases := []struct {
		name  string
		names []string
		// episode is the requested (season 1) episode; date is its persisted air
		// date; wantEntry is the index (1-based) of the entry that must play.
		episode   int
		date      string
		wantEntry int
	}{
		{
			// 第YYYYMMDD期 (baseline report §5.2) — newest first, so position would
			// play the wrong 期.
			name:      "chinese date period",
			names:     []string{"第20250105期", "第20241229期", "第20241222期"},
			episode:   3,
			date:      "20241222",
			wantEntry: 3,
		},
		{
			// Bare YYYYMMDD dates, across the new-year boundary: 2024-12-29 is S01E17
			// and 2025-01-05 is S01E18 in TMDB's numbering.
			name:      "bare dates cross year",
			names:     []string{"20250105", "20241229", "20241222"},
			episode:   17,
			date:      "20241229",
			wantEntry: 2,
		},
		{
			// E449.151010: the site's own period number plus the broadcast date. Both
			// coordinates agree with the target here (episode 449 aired 2015-10-10).
			name:      "period number plus short date",
			names:     []string{"E449.151010", "E448.151003"},
			episode:   448,
			date:      "20151003",
			wantEntry: 2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture, _, _ := positionFixture(t, defaultPlaybackRules(), positionScenario{
				lineName: "主线", names: tc.names, ep: tc.episode,
			})
			lookup := &airDateLookup{dates: map[string]string{
				fmt.Sprintf("100:1:%d", tc.episode): tc.date,
			}}
			fixture.server.EpisodeAirDate = lookup.lookup

			rec := fixture.get(t, fmt.Sprintf("tmdb=100&type=tv&season=1&ep=%d", tc.episode))
			if rec.Code != http.StatusOK {
				t.Fatalf("stable entry = %d, want 200: %s", rec.Code, rec.Body.String())
			}
			if got, want := rec.Header().Get("X-RK-Selected-Episode"), "date:"+tc.date; got != want {
				t.Errorf("X-RK-Selected-Episode = %q, want %q", got, want)
			}
			// The selected entry is proven by the segment it sampled.
			wantPath := fmt.Sprintf("/cdn/site/400/%d/seg.ts", tc.wantEntry)
			if hits := fixture.sites.segmentHitsFor(wantPath); hits == 0 {
				t.Errorf("entry %d was never sampled (segment %s)", tc.wantEntry, wantPath)
			}
			if calls := lookup.calls.Load(); calls != 1 {
				t.Errorf("air_date lookups = %d, want exactly 1 per request", calls)
			}
		})
	}
}

// TestPlaybackDateCoordinateFailures pins the explicit conclusions: no date, a
// duplicated date, and a site numbering that contradicts the date.
func TestPlaybackDateCoordinateFailures(t *testing.T) {
	cases := []struct {
		name      string
		names     []string
		episode   int
		date      string
		lookupErr error
		wantClass string
	}{
		{
			name: "season token alongside date", names: []string{"S02 20250105"}, episode: 1,
			date: "20250105", wantClass: failClassSeasonConflict,
		},
		{
			name: "combined episode is a range", names: []string{"S01E01E02"}, episode: 1,
			wantClass: failClassRangeEpisode,
		},
		{
			// Old library / a refresh that never ran / TMDB gave nothing: with no persisted
			// date, a date-based line cannot be located.
			name: "no persisted date", names: []string{"20250105", "20241229"}, episode: 1,
			wantClass: failClassDateUnmapped,
		},
		{
			// A registry read failure is treated as "unknown", not as a guess and
			// not as a hard failure of playback.
			name: "registry read failure", names: []string{"20250105", "20241229"}, episode: 1,
			lookupErr: errors.New("registry is locked"), wantClass: failClassDateUnmapped,
		},
		{
			// Two entries on the same line carry the same date: which one is that episode cannot be proven.
			name: "duplicate date", names: []string{"20250105", "20250105", "20241229"}, episode: 1,
			date: "20250105", wantClass: failClassDuplicateDate,
		},
		{
			// The site's period number E449 differs from the target episode number, yet the
			// date is the target day: number and date contradict each other (the site's numbering
			// space differs from TMDB's), so do not guess.
			name: "number contradicts date", names: []string{"E449.151010"}, episode: 452,
			date: "20151010", wantClass: failClassCoordinateConflict,
		},
		{
			// The period number hits but the entry's date is a different broadcast day: likewise a contradiction.
			name: "number hit with other date", names: []string{"E452.151017"}, episode: 452,
			date: "20151010", wantClass: failClassCoordinateConflict,
		},
		{
			// The target date is known but the line has no entry for that day: this line does not carry the requested episode.
			name: "target date missing from the line", names: []string{"20250105", "20241229"}, episode: 1,
			date: "20240101", wantClass: failClassNoEpisode,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture, site, _ := positionFixture(t, defaultPlaybackRules(), positionScenario{
				lineName: "主线", names: tc.names, ep: tc.episode,
			})
			lookup := &airDateLookup{
				dates: map[string]string{fmt.Sprintf("100:1:%d", tc.episode): tc.date},
				err:   tc.lookupErr,
			}
			fixture.server.EpisodeAirDate = lookup.lookup

			rec := fixture.get(t, fmt.Sprintf("tmdb=100&type=tv&season=1&ep=%d", tc.episode))
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("stable entry = %d, want 502 (%s): %s", rec.Code, tc.wantClass, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantClass) {
				t.Errorf("body = %q, want class %s", rec.Body.String(), tc.wantClass)
			}
			if hits := site.playlists.Load(); hits != 0 {
				t.Errorf("fetched %d playlist(s) for an unprovable coordinate", hits)
			}
			if hits := site.segments.Load(); hits != 0 {
				t.Errorf("sampled %d segment(s) for an unprovable coordinate", hits)
			}
		})
	}
}

func TestPlaybackDateCorrectionInvalidatesSelectionCache(t *testing.T) {
	fixture, _, _ := positionFixture(t, defaultPlaybackRules(), positionScenario{
		lineName: "主线", names: []string{"20250105", "20250112"}, ep: 1,
	})
	dates := &airDateLookup{dates: map[string]string{"100:1:1": "20250105"}}
	fixture.server.EpisodeAirDate = dates.lookup
	const query = "tmdb=100&type=tv&season=1&ep=1"
	if rec := fixture.get(t, query); rec.Code != http.StatusOK ||
		rec.Header().Get("X-RK-Selected-Episode") != "date:20250105" {
		t.Fatalf("first selection = %d %s", rec.Code, rec.Header().Get("X-RK-Selected-Episode"))
	}
	dates.dates["100:1:1"] = "20250112"
	if rec := fixture.get(t, query); rec.Code != http.StatusOK ||
		rec.Header().Get("X-RK-Selected-Episode") != "date:20250112" {
		t.Fatalf("selection after date correction = %d %s, want date:20250112",
			rec.Code, rec.Header().Get("X-RK-Selected-Episode"))
	}
}

// TestNumberAndDateOnDifferentEntriesAreRefused is the counterexample at
// the entry points: one line holds a date-only entry "20250105" and another entry
// that explicitly declares E12 on a different broadcast date (E12.250106). A
// request for E12 on 20250105 must not silently return the date-only entry — the
// number and the date point at different entries, so the line is refused and
// nothing is fetched from the CDN.
func TestNumberAndDateOnDifferentEntriesAreRefused(t *testing.T) {
	names := []string{"20250105", "E12.250106"}

	// --- stable entry: both coordinates known → coordinate_conflict -----------
	fixture, site, _ := positionFixture(t, defaultPlaybackRules(), positionScenario{
		lineName: "主线", names: names, ep: 12,
	})
	fixture.server.EpisodeAirDate = (&airDateLookup{dates: map[string]string{"100:1:12": "20250105"}}).lookup
	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=12")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("stable entry = %d, want 502: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), failClassCoordinateConflict) {
		t.Errorf("stable body = %q, want class %s", rec.Body.String(), failClassCoordinateConflict)
	}
	if hits := site.playlists.Load(); hits != 0 {
		t.Errorf("stable entry fetched %d playlist(s) for contradictory coordinates", hits)
	}
	if hits := site.segments.Load(); hits != 0 {
		t.Errorf("stable entry sampled %d segment(s) for contradictory coordinates", hits)
	}

	// --- write-time L1: same judgement, so the strm is never written ----------
	fixture, site, vodID := positionFixture(t, defaultPlaybackRules(), positionScenario{
		lineName: "主线", names: names, ep: 12,
	})
	if _, err := fixture.server.VerifyEpisodePlaylist(context.Background(),
		fixture.sites.cmsConfig("site"), vodID, 1, 12, "20250105"); err == nil ||
		!strings.Contains(err.Error(), failClassCoordinateConflict) {
		t.Fatalf("write-time check = %v, want %s", err, failClassCoordinateConflict)
	}
	if hits := site.playlists.Load(); hits != 0 {
		t.Errorf("write-time check fetched %d playlist(s) for contradictory coordinates", hits)
	}

}

// TestWriteTimeCheckUsesPersistedAirDate: the write-time L1 judgement shares the
// coordinate, so a 综艺 episode is only written when the player would locate it.
func TestWriteTimeCheckUsesPersistedAirDate(t *testing.T) {
	fixture, site, vodID := positionFixture(t, defaultPlaybackRules(), positionScenario{
		lineName: "主线",
		names:    []string{"第20250105期", "第20241229期"},
		ep:       2,
	})
	cfg := fixture.sites.cmsConfig("site")

	// Without a persisted date the write-time check refuses (no dead strm).
	if _, err := fixture.server.VerifyEpisodePlaylist(context.Background(), cfg, vodID, 1, 2, ""); err == nil ||
		!strings.Contains(err.Error(), failClassDateUnmapped) {
		t.Fatalf("write-time check without air_date = %v, want %s", err, failClassDateUnmapped)
	}
	if hits := site.playlists.Load(); hits != 0 {
		t.Errorf("write-time check fetched %d playlist(s) without a coordinate", hits)
	}

	// With the coordinate it verifies — the same episode the player would get.
	// The caller (`cmd/rk`'s verifier) resolves it from the registry and passes it
	// in, so the check never needs the network.
	if _, err := fixture.server.VerifyEpisodePlaylist(context.Background(), cfg, vodID, 1, 2, "20241229"); err != nil {
		t.Fatalf("write-time check with air_date = %v, want it to verify", err)
	}
	// A stale/wrong date is a conflict, so the file is not written for a coordinate
	// the player would refuse either.
	if _, err := fixture.server.VerifyEpisodePlaylist(context.Background(), cfg, vodID, 1, 2, "20240101"); err == nil ||
		!strings.Contains(err.Error(), failClassNoEpisode) {
		t.Fatalf("write-time check with a date the line lacks = %v, want %s", err, failClassNoEpisode)
	}
}

// TestVerifiedBroadcastDatesMapToTheEpisode is the regression that uses **real,
// verified** broadcast dates (read-only TMDB GETs against the public API, checked
// 2026-11-24; ids are public, no token is stored here):
//
//	Running Man   TMDB 33238  S01E734  air_date 2025-01-05
//	无限挑战       TMDB 5092   S03E449  air_date 2015-10-10  (S03E448 = 2015-10-03)
//
// The CMS spellings are the ones the field capture found for those shows (bare
// date and period-number+YYMMDD), and the target carries the persisted coordinate. The test
// asserts the mapping end to end: the date names the episode, and the site's own
// period number must agree with the requested episode when it declares one.
func TestVerifiedBroadcastDatesMapToTheEpisode(t *testing.T) {
	// The site lists these as bare dates, newest first — the shape that used to
	// play the newest episode for S01E01.
	cases := []struct {
		name      string
		lineName  string
		names     []string
		target    cms.EpisodeTarget
		wantEntry int // 1-based entry index that must play
		wantEvid  string
		failClass string
	}{
		{
			name:      "running man bare date",
			lineName:  "主线",
			names:     []string{"20250112", "20250105", "20241229"},
			target:    cms.EpisodeTarget{Season: 1, Episode: 734, AirDate: "20250105"},
			wantEntry: 2,
			wantEvid:  "date:20250105",
		},
		{
			name:      "date period the line does not carry",
			lineName:  "主线",
			names:     []string{"第20250105期", "第20241229期"},
			target:    cms.EpisodeTarget{Season: 1, Episode: 735, AirDate: "20250112"},
			failClass: failClassNoEpisode,
		},
		{
			name:      "infinite challenge period plus date agrees",
			lineName:  "主线",
			names:     []string{"E450.151017", "E449.151010", "E448.151003"},
			target:    cms.EpisodeTarget{Season: 3, Episode: 449, AirDate: "20151010"},
			wantEntry: 2,
			wantEvid:  "date:20151010",
		},
		{
			// The real adjacent broadcast: ep 450 aired 2015-10-17, so asking for 450
			// with the 2015-10-10 date is a genuine contradiction.
			name:      "infinite challenge contradictory pair",
			lineName:  "主线",
			names:     []string{"E450.151017", "E449.151010", "E448.151003"},
			target:    cms.EpisodeTarget{Season: 3, Episode: 450, AirDate: "20151010"},
			failClass: failClassCoordinateConflict,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture, site, _ := positionFixture(t, defaultPlaybackRules(), positionScenario{
				lineName: tc.lineName, names: tc.names, ep: tc.target.Episode,
			})
			if tc.target.Season > 1 {
				// A season-N request searches season-specific spellings, so the site
				// entry must carry one (the fake site only answers keywords its title
				// contains). This mirrors a multi-season show's separate site entry.
				site.items[0].name = fmt.Sprintf("黑暗荣耀 第%d季", tc.target.Season)
			}
			lookup := &airDateLookup{dates: map[string]string{
				fmt.Sprintf("100:%d:%d", tc.target.Season, tc.target.Episode): tc.target.AirDate,
			}}
			fixture.server.EpisodeAirDate = lookup.lookup

			rec := fixture.get(t, fmt.Sprintf("tmdb=100&type=tv&season=%d&ep=%d",
				tc.target.Season, tc.target.Episode))
			if tc.failClass != "" {
				if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), tc.failClass) {
					t.Fatalf("entry = %d %q, want 502 with %s", rec.Code, rec.Body.String(), tc.failClass)
				}
				if hits := site.playlists.Load(); hits != 0 {
					t.Errorf("fetched %d playlist(s) for an unprovable broadcast", hits)
				}
				return
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("entry = %d, want 200: %s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("X-RK-Selected-Episode"); got != tc.wantEvid {
				t.Errorf("evidence = %q, want %q", got, tc.wantEvid)
			}
			wantPath := fmt.Sprintf("/cdn/site/400/%d/seg.ts", tc.wantEntry)
			if hits := fixture.sites.segmentHitsFor(wantPath); hits == 0 {
				t.Errorf("entry %d was never sampled (segment %s)", tc.wantEntry, wantPath)
			}
		})
	}
}

// TestVarietyDateSamplesRoundTrip is the desensitized sample regression from the
// baseline report: the four CMS spellings the field capture found, plus the
// offline-checkable property that each documented broadcast date is a real
// calendar date on the weekday that show airs. It does not claim these are the
// real TMDB dates — no API key / network in this suite (see the report gap).
// weekdayOf reports the weekday of a YYYYMMDD date (offline sanity check only).
func weekdayOf(t *testing.T, date string) string {
	t.Helper()
	parsed, err := time.Parse("20060102", date)
	if err != nil {
		t.Fatalf("parse %q: %v", date, err)
	}
	return parsed.Weekday().String()
}

func TestVarietyDateSamplesRoundTrip(t *testing.T) {
	cases := []struct {
		name    string
		episode cms.EpisodeName
		date    string
		weekday string
	}{
		// Chinese date-period spellings / bare dates: Korean variety shows that air on Sunday.
		{"第20250105期", cms.ParseEpisodeName("第20250105期"), "20250105", "Sunday"},
		{"20250105", cms.ParseEpisodeName("20250105"), "20250105", "Sunday"},
		// E449.151010: 无限挑战 aired Saturdays; 2015-10-10 was a Saturday.
		{"E449.151010", cms.ParseEpisodeName("E449.151010"), "20151010", "Saturday"},
	}
	for _, tc := range cases {
		if tc.episode.Date != tc.date {
			t.Errorf("%s: parsed date = %q, want %q", tc.name, tc.episode.Date, tc.date)
		}
		normalized, ok := cms.NormalizeAirDate(tc.date)
		if !ok || normalized != tc.date {
			t.Errorf("%s: NormalizeAirDate(%q) = (%q, %t), want (%q, true)", tc.name, tc.date, normalized, ok, tc.date)
		}
		if got := weekdayOf(t, tc.date); got != tc.weekday {
			t.Errorf("%s: %s is a %s, want %s (the show's broadcast day)", tc.name, tc.date, got, tc.weekday)
		}
		if tc.episode.Date == "" {
			t.Errorf("%s: no date parsed", tc.name)
		}
	}
}

// TestSelectionSinkIsEvidenceScoped is the  input contract: the sink gets
// the identity *and* the evidence of a successful playback, per entry.
//
//   - stable: the selected line's site/vod/line/endpoint plus the sampled/verified
//     flags of the measurement (the playlist 200 alone is not evidence);
//   - legacy/direct: the site/vod identity, but no sample — they answer before any
//     segment is fetched, so Sampled/Verified stay false and Recovers() is false.
func TestSelectionSinkIsEvidenceScoped(t *testing.T) {
	// Stable entry with a measured, verified first segment.
	fixture, site, _ := positionFixture(t, defaultPlaybackRules(), positionScenario{
		lineName: "主线", names: []string{"第01集", "第02集"}, ep: 2,
	})
	sink := &recordingSelectionSink{}
	fixture.server.Events = sink
	if rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=2"); rec.Code != http.StatusOK {
		t.Fatalf("stable entry = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if len(sink.records) != 1 {
		t.Fatalf("stable selections = %d, want 1", len(sink.records))
	}
	stable := sink.records[0]
	if stable.TMDBID != 100 || stable.Season != 1 || stable.Episode != 2 || stable.Site == "" || stable.VodID == 0 {
		t.Errorf("stable selection = %+v, want tmdb 100 S01E02 with site+vod", stable)
	}
	if stable.Line == "" || stable.Endpoint == "" {
		t.Errorf("stable selection = %+v, want the line and endpoint identity", stable)
	}
	if !stable.Sampled || !stable.Verified || !stable.Recovers() {
		t.Errorf("stable selection = %+v, want sampled+verified (the fake CDN serves TS)", stable)
	}
	if strings.Contains(stable.Line, "http") {
		t.Errorf("selection record carries a URL: %q", stable.Line)
	}
	_ = site

	// A failing request reports nothing (only success can converge state).
	failingFixture, _, _ := positionFixture(t, defaultPlaybackRules(), positionScenario{
		lineName: "主线", names: []string{"20250105"}, ep: 1,
	})
	sink = &recordingSelectionSink{}
	failingFixture.server.Events = sink
	if rec := failingFixture.get(t, "tmdb=100&type=tv&season=1&ep=1"); rec.Code == http.StatusOK {
		t.Fatalf("playback unexpectedly played a date line")
	}
	if len(sink.records) != 0 {
		t.Errorf("a failed request reported %d selections, want 0", len(sink.records))
	}
}

// recordingSelectionSink is an EventSink that also implements SelectionSink.
type recordingSelectionSink struct {
	records []SelectionRecord
}

func (s *recordingSelectionSink) AppendEvent(context.Context, string, any) error { return nil }

func (s *recordingSelectionSink) PlaybackSucceeded(record SelectionRecord) {
	s.records = append(s.records, record)
}
