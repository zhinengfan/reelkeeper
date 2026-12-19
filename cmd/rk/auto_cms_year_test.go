package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/tmdb"
)

// These tests pin the auto entry of the CMS identity evidence (CMS year vs
// same-name-different-work): rk auto must reach the same verdict as the manual fetch and
// playback for the same candidates, because all three call internal/select with
// the same Query{Title, Year, Area}. Nothing here talks to a real site — the CMS
// stub is httptest and TMDB is disabled (the documented single-S01E01 fallback).

// newYearlyCMSStub answers two keywords:
//
//   - wd=极限挑战: a long-running show's *this year's* entry (2024) while the work
//     premiered in 2015 — the yearly-entry case;
//   - wd=黑暗荣耀: only the 2024 mainland short drama (the correct 2022 entry is
//     missing), i.e. the same-title different-region trap.
func newYearlyCMSStub(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := "http://" + r.Host
		if r.URL.Path != "/api.php/provide/vod/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("wd") {
		case "极限挑战":
			_, _ = io.WriteString(w, `{"code":1,"list":[
				{"vod_id":9931,"vod_name":"极限挑战","vod_year":"2024","vod_area":"中国大陆","vod_class":"综艺","vod_remarks":"更新至2024-12-31期","vod_play_from":"主线","vod_play_url":"第01集$`+base+`/9931/e1.m3u8"}
			]}`)
		case "黑暗荣耀":
			_, _ = io.WriteString(w, `{"code":1,"list":[
				{"vod_id":145126,"vod_name":"黑暗荣耀","vod_year":"2024","vod_area":"中国大陆","vod_class":"现代都市","vod_remarks":"第41-66集完结","vod_play_from":"主线","vod_play_url":"第01集$`+base+`/145126/e1.m3u8"}
			]}`)
		default:
			_, _ = io.WriteString(w, `{"code":1,"list":[]}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// yearlySourceFinder wires the auto finder against one stub site.
func yearlySourceFinder(t *testing.T, srv *httptest.Server) *autoSourceFinder {
	t.Helper()
	t.Setenv("TMDB_API_KEY", "") // documented fallback: one S01E01, no network
	finder, err := newAutoSourceFinder([]config.CMSSource{{
		Key:     "stub",
		Name:    "测试站",
		API:     srv.URL + "/api.php/provide/vod/",
		Referer: srv.URL + "/",
		Alive:   true,
	}}, nil, nil, nil, 5*time.Second, func(string, ...any) {})
	if err != nil {
		t.Fatalf("newAutoSourceFinder: %v", err)
	}
	return finder
}

// airDateEpisodes is an episodeLister stub: the season's episodes with the
// broadcast dates TMDB returns. It is the evidence the year rule needs — the
// work's premiere year is 2015, the requested season airs in 2024.
type airDateEpisodes struct {
	episodes []tmdb.Episode
}

func (l airDateEpisodes) EpisodesOfSeason(_ context.Context, _ int64, _ int) ([]tmdb.Episode, error) {
	return l.episodes, nil
}

// TestAutoFinderLongRunningYearlyEntry: the work premiered in 2015, the site
// carries the 2024 season, and TMDB says the requested episodes air in 2024. That
// date is the evidence that admits the entry; without it the same request must be
// refused rather than guessed.
func TestAutoFinderLongRunningYearlyEntry(t *testing.T) {
	name, year, origin := "极限挑战", 2015, "CN"
	request := lifecycle.SourceRequest{
		Title: &registry.Title{TMDBID: 4002, MediaType: "tv", NameZH: &name, Year: &year, Origin: &origin},
		Year:  year,
	}

	finder := yearlySourceFinder(t, newYearlyCMSStub(t))
	finder.episodeList = airDateEpisodes{episodes: []tmdb.Episode{
		{Number: 1, Name: "第1期", AirDate: "2024-12-07"},
		{Number: 2, Name: "第2期", AirDate: "2024-12-14"},
	}}
	result, err := finder.FindSources(context.Background(), request)
	if err != nil {
		t.Fatalf("FindSources with air dates: %v", err)
	}
	if len(result.Sources) != 1 {
		t.Fatalf("sources = %+v, want exactly one candidate", result.Sources)
	}
	if got := result.Sources[0].Locator; got != "stub|9931" {
		t.Fatalf("locator = %q, want stub|9931 (this year's entry of the same show)", got)
	}
	if !strings.Contains(result.Detail, "matches target air year 2024") {
		t.Errorf("detail = %q, want the target-year evidence", result.Detail)
	}

	// No air dates: only the premiere year is known, so a later entry is refused
	// with a reason that names the missing evidence.
	plain := yearlySourceFinder(t, newYearlyCMSStub(t))
	plainResult, err := plain.FindSources(context.Background(), request)
	if err == nil {
		t.Fatalf("FindSources without air dates: nil error, sources=%+v", plainResult.Sources)
	}
	if !strings.Contains(err.Error(), "Missing target air year evidence") {
		t.Errorf("error = %v, want the missing-period-evidence reason", err)
	}
}

// TestAutoFinderWrongRegionOnlyRefuses: the correct 2022 entry is missing and the
// only hit is the 2024 mainland short drama. The matched origin is KR, so the
// region conflict removes it and the round reports a selection table — it must
// never hand the wrong show to the materialize step.
func TestAutoFinderWrongRegionOnlyRefuses(t *testing.T) {
	name, year, origin := "黑暗荣耀", 2022, "KR"
	result, err := yearlySourceFinder(t, newYearlyCMSStub(t)).FindSources(context.Background(),
		lifecycle.SourceRequest{
			Title: &registry.Title{NameZH: &name, Year: &year, Origin: &origin},
			Year:  year,
		})
	if err == nil {
		t.Fatalf("FindSources: nil error, sources=%+v", result.Sources)
	}
	for _, want := range []string{"145126", "region conflict"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error is missing %q:\n%s", want, err)
		}
	}
	if len(result.Sources) != 0 {
		t.Fatalf("sources = %+v, want none", result.Sources)
	}
}

// newYearGapCMSStub answers wd=极限挑战 with two same-name same-region entries: the
// 2019 one (neither the 2015 premiere nor the 2024 airing year) listed first, and
// the 2024 one. It is the auto entry's version of the anchor-gap counter-example.
func newYearGapCMSStub(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := "http://" + r.Host
		if r.URL.Path != "/api.php/provide/vod/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("wd") != "极限挑战" {
			_, _ = io.WriteString(w, `{"code":1,"list":[]}`)
			return
		}
		_, _ = io.WriteString(w, `{"code":1,"list":[
			{"vod_id":2019,"vod_name":"极限挑战","vod_year":"2019","vod_area":"中国大陆","vod_class":"综艺","vod_remarks":"全12期","vod_play_from":"主线","vod_play_url":"第01集$`+base+`/2019/e1.m3u8"},
			{"vod_id":9931,"vod_name":"极限挑战","vod_year":"2024","vod_area":"中国大陆","vod_class":"综艺","vod_remarks":"更新至2024-12-31期","vod_play_from":"主线","vod_play_url":"第01集$`+base+`/9931/e1.m3u8"}
		]}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestAutoFinderYearGapPicksTheAiringEntry proves the per-anchor rule at the auto
// entry: with anchors {2015 premiere, 2024 airing}, the 2019 same-name entry is in
// the gap and must be eliminated, and the 2024 entry wins.
func TestAutoFinderYearGapPicksTheAiringEntry(t *testing.T) {
	name, year, origin := "极限挑战", 2015, "CN"
	finder := yearlySourceFinder(t, newYearGapCMSStub(t))
	finder.episodeList = airDateEpisodes{episodes: []tmdb.Episode{
		{Number: 1, Name: "第1期", AirDate: "2024-12-07"},
	}}
	result, err := finder.FindSources(context.Background(), lifecycle.SourceRequest{
		Title: &registry.Title{TMDBID: 4003, MediaType: "tv", NameZH: &name, Year: &year, Origin: &origin},
		Year:  year,
	})
	if err != nil {
		t.Fatalf("FindSources: %v", err)
	}
	if len(result.Sources) != 1 || result.Sources[0].Locator != "stub|9931" {
		t.Fatalf("sources = %+v, want only stub|9931 (the 2024 airing entry)", result.Sources)
	}
	if strings.Contains(result.Sources[0].Locator, "2019") {
		t.Fatalf("the 2019 gap entry was selected: %+v", result.Sources[0])
	}
}
