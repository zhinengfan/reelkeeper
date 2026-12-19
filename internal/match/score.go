package match

import (
	"context"
	"math"
	"sort"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/tmdb"
)

// Candidate is one scored TMDB result.
type Candidate struct {
	Result tmdb.Result
	Score  float64
	Reason string
}

// Match scores candidates with the weights from rules.yaml and reports whether
// the best one clears match.auto_accept_score. It is pure: no network, no
// database, no clock.
//
// The score is a weighted sum divided by the weights of the signals that are
// *applicable* to this query:
//
//	name_exact   always
//	year_exact   when the caller supplied a year
//	origin_exact when the caller supplied an expected origin
//	keyword_hit  always
//
// Dividing by applicable weight is what makes the shipped threshold 0.85 mean
// "name and year agree". Dividing by every weight (3.4) could never reach 0.85.
func Match(ctx context.Context, title string, year int, candidates []tmdb.Result, engine *rules.Engine) (*Candidate, bool) {
	return MatchWithOrigin(ctx, title, year, "", candidates, engine)
}

// MatchWithOrigin is Match plus an expected country code (KR / CN / US …).
// The base Match signature has no origin, but scoring defines an
// origin_exact weight; this variant exposes it to callers that know the
// expected origin (e.g. the discovery layer linking a 豆瓣 entry).
func MatchWithOrigin(
	ctx context.Context,
	title string,
	year int,
	origin string,
	candidates []tmdb.Result,
	engine *rules.Engine,
) (*Candidate, bool) {
	scored, autoAccept := ScoreAll(ctx, title, year, origin, candidates, engine)
	if len(scored) == 0 {
		return nil, false
	}
	best := scored[0]
	return &best, best.Score > autoAccept
}

// ScoreAll scores every candidate, best first. It also returns the effective
// auto-accept threshold so callers can explain the decision.
func ScoreAll(
	ctx context.Context,
	title string,
	year int,
	origin string,
	candidates []tmdb.Result,
	engine *rules.Engine,
) ([]Candidate, float64) {
	weights := rules.DefaultWeights()
	autoAccept := rules.DefaultAutoAcceptScore
	if engine != nil {
		weights = engine.Weights()
		autoAccept = engine.AutoAcceptScore()
	}
	if err := ctx.Err(); err != nil || len(candidates) == 0 {
		return nil, autoAccept
	}

	query := Normalize(title)
	if query == "" {
		return nil, autoAccept
	}
	origin = strings.TrimSpace(origin)

	applicable := weights.NameExact + weights.KeywordHit
	if year > 0 {
		applicable += weights.YearExact
	}
	if origin != "" {
		applicable += weights.OriginExact
	}
	if applicable <= 0 {
		return nil, autoAccept
	}

	scored := make([]Candidate, 0, len(candidates))
	for _, result := range candidates {
		if result.ID <= 0 {
			continue
		}
		score := 0.0
		var reasons []string

		if nameMatches(query, result) {
			score += weights.NameExact
			reasons = append(reasons, "name_exact")
		}
		if year > 0 && result.Year == year {
			score += weights.YearExact
			reasons = append(reasons, "year_exact")
		}
		if origin != "" && containsFold(result.Origin, origin) {
			score += weights.OriginExact
			reasons = append(reasons, "origin_exact")
		}
		if keywordHits(query, result) {
			score += weights.KeywordHit
			reasons = append(reasons, "keyword_hit")
		}

		scored = append(scored, Candidate{
			Result: result,
			Score:  math.Round(score/applicable*1e6) / 1e6,
			Reason: strings.Join(reasons, "+"),
		})
	}

	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].Score != scored[j].Score {
			return scored[i].Score > scored[j].Score
		}
		return scored[i].Result.Popularity > scored[j].Result.Popularity
	})
	return scored, autoAccept
}

// nameMatches compares normalized names (localized and original).
func nameMatches(query string, result tmdb.Result) bool {
	return Normalize(result.Name) == query || Normalize(result.OriginalName) == query
}

// keywordHits reports whether the normalized query appears in the candidate's
// names or overview.
func keywordHits(query string, result tmdb.Result) bool {
	for _, text := range []string{result.Name, result.OriginalName, result.Overview} {
		if strings.Contains(Normalize(text), query) {
			return true
		}
	}
	return false
}

// containsFold is a case-insensitive membership test for country codes.
func containsFold(values []string, want string) bool {
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), want) {
			return true
		}
	}
	return false
}
