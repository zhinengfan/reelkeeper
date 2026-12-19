package tmdb

// Season / episode lookups. Before this file the client could only *find* a show
// (SearchTV); it could not say how many episodes the show has, so `rk auto`
// materialized exactly one strm per title (S01E01) and the library only ever had
// the pilot. These two endpoints are the missing half: GET /tv/{id} →
// number_of_seasons / number_of_episodes / seasons[]; GET /tv/{id}/season/{n} →
// episodes[]: episode_number / name / air_date. Only the fields this project
// reads are decoded, and every one of them is optional: TMDB answers a season
// that has not aired yet with an empty (or missing) episodes array, and older
// entries sometimes omit names and air dates. A missing field must degrade to
// "unknown", never to an error.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
)

// TVShow is the subset of GET /tv/{id} this project reads. Zero values mean
// "TMDB did not say" (a show whose season list is empty, a count it omits).
type TVShow struct {
	ID               int64
	Name             string
	NumberOfSeasons  int
	NumberOfEpisodes int
	Seasons          []TVSeasonSummary
}

// TVSeasonSummary is one entry of /tv/{id}.seasons[].
type TVSeasonSummary struct {
	Number       int
	Name         string
	EpisodeCount int
	AirDate      string
}

// Season is one season as returned by GET /tv/{id}/season/{n}.
type Season struct {
	Number  int
	Name    string
	AirDate string
	// Episodes is sorted by episode number, filtered to entries that carry a positive
	// episode_number (a malformed entry is useless for naming a strm).
	Episodes []Episode
}

// Episode is one entry of a season's episodes[]. Name and AirDate are often
// empty for an unaired episode, so both stay plain strings.
type Episode struct {
	Number  int
	Name    string
	AirDate string
	// RuntimeMinutes is TMDB's episode runtime when supplied; zero means unknown.
	RuntimeMinutes int
}

// TV loads the show-level metadata: how many seasons and episodes TMDB knows
// about, plus the per-season summary.
func (c *Client) TV(ctx context.Context, tmdbID int64) (*TVShow, error) {
	if tmdbID <= 0 {
		return nil, fmt.Errorf("tmdb /tv/%d: invalid TMDB id", tmdbID)
	}
	endpoint := "/tv/" + strconv.FormatInt(tmdbID, 10)
	var payload tvResponse
	if err := c.get(ctx, endpoint, nil, &payload); err != nil {
		return nil, err
	}
	show := &TVShow{
		ID:               payload.ID,
		Name:             payload.Name,
		NumberOfSeasons:  payload.NumberOfSeasons,
		NumberOfEpisodes: payload.NumberOfEpisodes,
		Seasons:          make([]TVSeasonSummary, 0, len(payload.Seasons)),
	}
	for _, season := range payload.Seasons {
		show.Seasons = append(show.Seasons, TVSeasonSummary{
			Number:       season.SeasonNumber,
			Name:         season.Name,
			EpisodeCount: season.EpisodeCount,
			AirDate:      season.AirDate,
		})
	}
	return show, nil
}

// Season loads one season and its episode list. season is 0-based because TMDB
// uses season_number 0 for specials.
func (c *Client) Season(ctx context.Context, tmdbID int64, season int) (*Season, error) {
	if tmdbID <= 0 {
		return nil, fmt.Errorf("tmdb /tv/%d/season/%d: invalid TMDB id", tmdbID, season)
	}
	if season < 0 {
		return nil, fmt.Errorf("tmdb /tv/%d/season/%d: season must be >= 0", tmdbID, season)
	}
	endpoint := fmt.Sprintf("/tv/%d/season/%d", tmdbID, season)
	var payload seasonResponse
	if err := c.get(ctx, endpoint, nil, &payload); err != nil {
		return nil, err
	}
	result := &Season{
		Number:   payload.SeasonNumber,
		Name:     payload.Name,
		AirDate:  payload.AirDate,
		Episodes: make([]Episode, 0, len(payload.Episodes)),
	}
	for _, raw := range payload.Episodes {
		if raw.EpisodeNumber <= 0 {
			// No usable number: a strm named from it would be "S01E00".
			continue
		}
		result.Episodes = append(result.Episodes, Episode{
			Number:         raw.EpisodeNumber,
			Name:           raw.Name,
			AirDate:        raw.AirDate,
			RuntimeMinutes: raw.Runtime,
		})
	}
	sort.Slice(result.Episodes, func(i, j int) bool {
		return result.Episodes[i].Number < result.Episodes[j].Number
	})
	return result, nil
}

// EpisodesOfSeason returns numbered episodes in order. An empty season or a
// season 404 falls back to the show summary, which may give only a count.
func (c *Client) EpisodesOfSeason(ctx context.Context, tmdbID int64, season int) ([]Episode, error) {
	loaded, err := c.Season(ctx, tmdbID, season)
	if err != nil && !errors.Is(err, httpStatusError(http.StatusNotFound)) {
		return nil, err
	}
	if err == nil && len(loaded.Episodes) > 0 {
		return loaded.Episodes, nil
	}

	show, err := c.TV(ctx, tmdbID)
	if err != nil {
		return nil, err
	}
	for _, summary := range show.Seasons {
		if summary.Number != season || summary.EpisodeCount <= 0 {
			continue
		}
		episodes := make([]Episode, summary.EpisodeCount)
		for i := range episodes {
			episodes[i].Number = i + 1
		}
		return episodes, nil
	}
	return nil, nil
}

// tvResponse is the wire form of GET /tv/{id}. Every field is optional.
type tvResponse struct {
	ID               int64  `json:"id"`
	Name             string `json:"name"`
	NumberOfSeasons  int    `json:"number_of_seasons"`
	NumberOfEpisodes int    `json:"number_of_episodes"`
	Seasons          []struct {
		SeasonNumber int    `json:"season_number"`
		Name         string `json:"name"`
		EpisodeCount int    `json:"episode_count"`
		AirDate      string `json:"air_date"`
	} `json:"seasons"`
}

// seasonResponse is the wire form of GET /tv/{id}/season/{n}. episodes may be
// null (unaired season) and each entry may omit name/air_date.
type seasonResponse struct {
	SeasonNumber int    `json:"season_number"`
	Name         string `json:"name"`
	AirDate      string `json:"air_date"`
	Episodes     []struct {
		EpisodeNumber int    `json:"episode_number"`
		Name          string `json:"name"`
		AirDate       string `json:"air_date"`
		Runtime       int    `json:"runtime"`
	} `json:"episodes"`
}
