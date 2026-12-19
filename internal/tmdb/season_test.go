package tmdb

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// TestTVLoadsShowCounts pins the show-level endpoint: the client
// must read number_of_seasons / number_of_episodes and the per-season summary,
// because that summary is the only fallback for a season whose episodes[] is
// empty.
func TestTVLoadsShowCounts(t *testing.T) {
	stub := newSearchStub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tv/136283" {
			t.Errorf("path = %q, want /tv/136283", r.URL.Path)
		}
		if r.URL.Query().Get("api_key") != "test-key" || r.URL.Query().Get("language") != "zh-CN" {
			t.Errorf("query = %v, want api_key + language", r.URL.Query())
		}
		_, _ = w.Write([]byte(`{"id":136283,"name":"黑暗荣耀","number_of_seasons":2,"number_of_episodes":24,
		  "seasons":[{"season_number":1,"name":"第1季","episode_count":16,"air_date":"2022-12-30"},
		             {"season_number":2,"name":"第2季","episode_count":8,"air_date":"2023-03-10"}]}`))
	})

	show, err := stub.client().TV(context.Background(), 136283)
	if err != nil {
		t.Fatalf("TV: %v", err)
	}
	if show.ID != 136283 || show.Name != "黑暗荣耀" {
		t.Errorf("show = %+v", show)
	}
	if show.NumberOfSeasons != 2 || show.NumberOfEpisodes != 24 {
		t.Errorf("counts = %d/%d, want 2/24", show.NumberOfSeasons, show.NumberOfEpisodes)
	}
	if len(show.Seasons) != 2 || show.Seasons[0].EpisodeCount != 16 || show.Seasons[1].Number != 2 {
		t.Errorf("seasons = %+v", show.Seasons)
	}
	if stub.calls != 1 {
		t.Errorf("calls = %d, want 1", stub.calls)
	}
}

// TestSeasonParsesAndSortsEpisodes is the season endpoint against a payload
// shaped exactly like the real /tv/136283/season/1 response:
// episode_number / name / air_date plus many unrelated fields.
func TestSeasonParsesAndSortsEpisodes(t *testing.T) {
	stub := newSearchStub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tv/136283/season/1" {
			t.Errorf("path = %q, want /tv/136283/season/1", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"_id":"6166afe23a99370062a83a12","air_date":"2022-12-30",
		  "season_number":1,"name":"第1季","overview":"文东恩的复仇",
		  "episodes":[
		    {"air_date":"2022-12-30","episode_number":1,"episode_type":"standard","id":3280167,
		     "name":"霸凌","overview":"文东恩受到高中同学的折磨","runtime":47,"season_number":1,
		     "show_id":136283,"vote_average":8.6,"crew":[],"guest_stars":[]},
		    {"air_date":"2023-01-06","episode_number":2,"name":"复仇","runtime":63},
		    {"air_date":"","episode_number":16,"name":"","runtime":0}
		  ]}`))
	})

	season, err := stub.client().Season(context.Background(), 136283, 1)
	if err != nil {
		t.Fatalf("Season: %v", err)
	}
	if season.Number != 1 || season.Name != "第1季" {
		t.Errorf("season = %+v", season)
	}
	if len(season.Episodes) != 3 {
		t.Fatalf("episodes = %d, want 3", len(season.Episodes))
	}
	first := season.Episodes[0]
	if first.Number != 1 || first.Name != "霸凌" || first.AirDate != "2022-12-30" {
		t.Errorf("first episode = %+v (the real JSON fragment from task 040 §5)", first)
	}
	// A missing name/air_date must degrade to empty strings, not an error.
	if last := season.Episodes[2]; last.Number != 16 || last.Name != "" || last.AirDate != "" {
		t.Errorf("episode 16 = %+v, want an empty name/air_date", last)
	}
}

// TestSeasonSkipsEpisodesWithoutNumber: an entry without episode_number cannot
// name a strm, so it is dropped instead of becoming S01E00.
func TestSeasonSkipsEpisodesWithoutNumber(t *testing.T) {
	stub := newSearchStub(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"season_number":1,"episodes":[
		  {"episode_number":0,"name":"special"},
		  {"episode_number":1,"name":"第一集"},
		  {"name":"no number"}
		]}`))
	})
	season, err := stub.client().Season(context.Background(), 7, 1)
	if err != nil {
		t.Fatalf("Season: %v", err)
	}
	if len(season.Episodes) != 1 || season.Episodes[0].Number != 1 {
		t.Fatalf("episodes = %+v, want only the numbered one", season.Episodes)
	}
}

// TestEpisodesOfSeasonToleratesUnairedSeason is the "TMDB is allowed to return
// nothing" contract: an empty episodes[] plus a show-level episode_count yields
// a bare 1..N list; no information at all yields (nil, nil), never an error and
// never an invented count.
func TestEpisodesOfSeasonToleratesUnairedSeason(t *testing.T) {
	t.Run("empty episodes falls back to season episode_count", func(t *testing.T) {
		var seasonCalls, showCalls int32
		stub := newSearchStub(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/tv/42/season/1":
				atomic.AddInt32(&seasonCalls, 1)
				_, _ = w.Write([]byte(`{"season_number":1,"episodes":[]}`))
			case "/tv/42":
				atomic.AddInt32(&showCalls, 1)
				_, _ = w.Write([]byte(`{"id":42,"number_of_seasons":1,"number_of_episodes":3,
				  "seasons":[{"season_number":1,"episode_count":3}]}`))
			default:
				http.NotFound(w, r)
			}
		})
		episodes, err := stub.client().EpisodesOfSeason(context.Background(), 42, 1)
		if err != nil {
			t.Fatalf("EpisodesOfSeason: %v", err)
		}
		if len(episodes) != 3 || episodes[2].Number != 3 {
			t.Fatalf("episodes = %+v, want bare numbers 1..3", episodes)
		}
		if seasonCalls != 1 || showCalls != 1 {
			t.Errorf("calls season=%d show=%d, want 1/1", seasonCalls, showCalls)
		}
	})

	t.Run("missing episodes everywhere yields nil", func(t *testing.T) {
		stub := newSearchStub(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/tv/43" {
				_, _ = w.Write([]byte(`{"id":43,"seasons":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{"season_number":1}`))
		})
		episodes, err := stub.client().EpisodesOfSeason(context.Background(), 43, 1)
		if err != nil {
			t.Fatalf("EpisodesOfSeason: %v", err)
		}
		if len(episodes) != 0 {
			t.Fatalf("episodes = %+v, want none", episodes)
		}
	})

	t.Run("season 404 falls back to the show seasons[]", func(t *testing.T) {
		stub := newSearchStub(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/tv/44/season/1" {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(`{"id":44,"seasons":[{"season_number":1,"episode_count":2}]}`))
		})
		episodes, err := stub.client().EpisodesOfSeason(context.Background(), 44, 1)
		if err != nil {
			t.Fatalf("EpisodesOfSeason: %v", err)
		}
		if len(episodes) != 2 {
			t.Fatalf("episodes = %+v, want 2 synthesized episodes", episodes)
		}
	})
}

// A 500 is retried exactly once (same policy as search) and the API key never
// reaches the error text.
func TestGetRetriesOnceAndHidesTheKey(t *testing.T) {
	var attempts int32
	stub := newSearchStub(t, func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&attempts, 1) == 1 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"season_number":1,"episodes":[{"episode_number":1}]}`))
	})
	if _, err := stub.client().Season(context.Background(), 1, 1); err != nil {
		t.Fatalf("Season after retry: %v", err)
	}
	if stub.calls != 2 {
		t.Errorf("calls = %d, want 2 (one retry)", stub.calls)
	}

	closed := newSearchStub(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusBadRequest)
	})
	client := New(Config{APIKey: "super-secret-key", BaseURL: closed.server.URL})
	_, err := client.Season(context.Background(), 1, 1)
	if err == nil || strings.Contains(err.Error(), "super-secret-key") {
		t.Fatalf("error = %v, want a failure without the API key", err)
	}
}

func TestSeasonRejectsBadArguments(t *testing.T) {
	client := New(Config{APIKey: "test-key"})
	if _, err := client.Season(context.Background(), 0, 1); err == nil {
		t.Error("Season(tmdb 0) accepted")
	}
	if _, err := client.Season(context.Background(), 1, -1); err == nil {
		t.Error("Season(season -1) accepted")
	}
	if _, err := client.TV(context.Background(), 0); err == nil {
		t.Error("TV(tmdb 0) accepted")
	}
}

func TestEpisodesOfSeasonFallback(t *testing.T) {
	for _, tc := range []struct {
		name         string
		seasonStatus int
		showStatus   int
		showBody     string
		wantShow     bool
		wantError    string
	}{
		{"season unavailable", 503, 200, `{"seasons":[{"season_number":1,"episode_count":2}]}`, false, "/tv/42/season/1: HTTP 503"},
		{"show unavailable after empty season", 200, 503, "", true, "/tv/42: HTTP 503"},
		{"show unavailable after missing season", 404, 401, "", true, "/tv/42: HTTP 401"},
		{"missing season with unknown count", 404, 200, `{"seasons":[{"season_number":1,"episode_count":0}]}`, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var showCalls atomic.Int32
			stub := newSearchStub(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/tv/42/season/1" {
					w.WriteHeader(tc.seasonStatus)
					_, _ = w.Write([]byte(`{"episodes":[]}`))
					return
				}
				showCalls.Add(1)
				w.WriteHeader(tc.showStatus)
				_, _ = w.Write([]byte(tc.showBody))
			})
			episodes, err := stub.client().EpisodesOfSeason(context.Background(), 42, 1)
			if len(episodes) != 0 || (showCalls.Load() > 0) != tc.wantShow {
				t.Errorf("episodes=%v show calls=%d", episodes, showCalls.Load())
			}
			if tc.wantError == "" {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Errorf("error=%v, want %s", err, tc.wantError)
			}
		})
	}
}
