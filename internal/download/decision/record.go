// Package decision records an offline explanation of BT download decisions.
// It has no dependency on the runner, search adapters or downloader.
package decision

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// Round contains one season's shared searches. Each episode supplies its own
// outcome, and candidate Reasons override Reason for specific episodes.
type Round struct {
	Sources    []Source
	TMDBID     int64
	Season     int
	Episodes   []Episode
	Queries    []Query
	Candidates []Candidate
	Partial    bool
}

type Episode struct {
	AirDate         string `json:"air_date,omitempty"`
	DateReason      string `json:"date_reason,omitempty"`
	Episode         int    `json:"-"` // key in the episode map
	JobID           int64  `json:"job_id,omitempty"`
	IntentID        *int64 `json:"intent_id,omitempty"`
	IntentRevision  *int64 `json:"intent_revision,omitempty"`
	UpgradeAllowed  bool   `json:"upgrade_allowed"`
	MinQuality      string `json:"min_quality,omitempty"`
	MaxEpisodeBytes int64  `json:"max_episode_bytes,omitempty"`
	MaxPackBytes    int64  `json:"max_pack_bytes,omitempty"`
	MinSeeders      int    `json:"min_seeders,omitempty"`
	Authorization   string `json:"authorization,omitempty"`
	TargetQuality   string `json:"target_quality,omitempty"`
	LocalQuality    string `json:"local_quality,omitempty"`
	QualityUpgrade  string `json:"quality_upgrade,omitempty"`
	Outcome         string `json:"outcome"`
	Reason          string `json:"reason,omitempty"`
}

type Query struct {
	Source, Text, Status string
	Returned             int
}

type Candidate struct {
	ID            string         `json:"id"`
	Title         string         `json:"title"`
	Indexer       string         `json:"indexer,omitempty"`
	Quality       string         `json:"quality,omitempty"`
	Size          int64          `json:"size"`
	Seeders       int            `json:"seeders"`
	Confirmed     []int          `json:"confirmed"` // null = manifest unknown
	Selected      []int          `json:"selected"`
	Reason        string         `json:"reason,omitempty"`
	Reasons       map[int]string `json:"reasons,omitempty"`
	FileQualities map[int]string `json:"file_qualities,omitempty"` // empty label awaits a probe
}

// Queries that failed have no known result count, even if the input integer
// is zero. Use a nullable value both in the event and in the CLI.
type QueryResult struct {
	Source   string `json:"source"`
	Text     string `json:"text"`
	Status   string `json:"status"`
	Returned *int   `json:"returned"`
}

type Source struct {
	Instance  string `json:"instance"`
	IndexerID int    `json:"indexer_id,omitempty"`
	Stage     string `json:"stage"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
	Returned  int    `json:"returned"`
	RetryAt   int64  `json:"retry_at,omitempty"`
	Aggregate bool   `json:"aggregate,omitempty"`
}

type Details struct {
	Sources           []Source      `json:"sources,omitempty"`
	DetailExpired     bool          `json:"detail_expired,omitempty"`
	Queries           []QueryResult `json:"queries"`
	Candidates        []Candidate   `json:"candidates"`
	Partial           bool          `json:"partial"`
	Truncated         bool          `json:"truncated"`
	Redacted          bool          `json:"redacted"`
	QueriesOmitted    int           `json:"queries_omitted,omitempty"`
	CandidatesOmitted int           `json:"candidates_omitted,omitempty"`
	EpisodesOmitted   int           `json:"episodes_omitted,omitempty"`
	CoverageOmitted   int           `json:"coverage_omitted,omitempty"`
}

type event struct {
	HasDetail bool            `json:"has_detail,omitempty"`
	TMDBID    int64           `json:"tmdb_id"`
	Season    int             `json:"season"`
	Episodes  map[int]Episode `json:"episodes"`
	Details
}

const (
	// MaxEpisodes is the largest planning batch that fits in one event.
	MaxEpisodes   = 128
	maxQueries    = 24
	maxCandidates = 48
)

func topic(tmdbID int64, season int) string {
	return fmt.Sprintf("download.decision.%d.%d", tmdbID, season)
}

type Appender interface {
	AppendDownloadSearch(context.Context, string, any, any) error
	AppendDownloadPlan(context.Context, string, any) error
}

// Record writes one event, never a copy of the candidate list per episode.
// Copy before cleaning so the runner's ranking and submission inputs stay intact.
func Record(ctx context.Context, s Appender, round Round) error {
	if round.TMDBID <= 0 || round.Season <= 0 || len(round.Episodes) == 0 {
		return errors.New("download decision: missing episode coordinates")
	}
	e := event{TMDBID: round.TMDBID, Season: round.Season, Episodes: make(map[int]Episode)}
	e.Partial = round.Partial
	e.Sources = slices.Clone(round.Sources)
	e.EpisodesOmitted = max(0, len(round.Episodes)-MaxEpisodes)
	for _, ep := range round.Episodes[:min(len(round.Episodes), MaxEpisodes)] {
		if _, exists := e.Episodes[ep.Episode]; exists || ep.Episode <= 0 {
			return errors.New("download decision: invalid or duplicate episode")
		}
		e.Episodes[ep.Episode] = ep
	}
	e.QueriesOmitted = max(0, len(round.Queries)-maxQueries)
	for _, q := range round.Queries[:min(len(round.Queries), maxQueries)] {
		e.Queries = append(e.Queries, QueryResult{q.Source, q.Text, q.Status, &q.Returned})
	}
	e.CandidatesOmitted = max(0, len(round.Candidates)-maxCandidates)
	if e.CandidatesOmitted == 0 {
		e.Candidates = slices.Clone(round.Candidates)
	} else {
		for _, selected := range []bool{true, false} {
			for _, c := range round.Candidates {
				if len(e.Candidates) == maxCandidates {
					break
				}
				if (len(c.Selected) > 0) == selected {
					e.Candidates = append(e.Candidates, c)
				}
			}
		}
	}
	e.clean()
	name := topic(e.TMDBID, e.Season)
	if len(e.Queries) == 0 && len(e.Candidates) == 0 && !e.Partial {
		return s.AppendDownloadPlan(ctx, name, e)
	}
	details := e.Details
	e.HasDetail = true
	e.QueriesOmitted += len(e.Queries)
	e.CandidatesOmitted += len(e.Candidates)
	e.Queries, e.Candidates, e.Sources = nil, nil, nil
	return s.AppendDownloadSearch(ctx, name, e, details)
}
