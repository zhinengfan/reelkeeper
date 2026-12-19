package selector

import (
	"fmt"
	"sort"
	"strconv"
)

// Year evidence.
//
// Two facts are involved and they are not the same:
//
//   - Query.Year — the work's **premiere** year (TMDB), which is what the registry
//     stores and what a human knows about the show.
//   - Query.TargetYears — the calendar years the **requested season/episodes**
//     actually air, taken from metadata that already exists at the call site
//     (auto: TMDB's per-episode air dates; playback: the registry's
//     `episode.air_date`). It is empty when nothing states it (movies, manual
//     `--year` requests, an old library whose dates were never backfilled).
//
// The gate compares a candidate's year against TargetYears when they are known and
// against the premiere year otherwise. That direction matters:
//
//   - **Earlier** than every known year (minus tolerance) cannot be one of this
//     work's seasons: always a conflict.
//   - **Later** than every known year (plus tolerance) is normally a different
//     work — a remake, a spin-off, or an adaptation that merely reuses the name.
//     It is *not* a conflict only when the later year is itself a target year,
//     because then the caller proved the requested episodes air that year (a
//     long-running show's current season, e.g. premiered 2015, airing 2024).
//     Without that proof the answer is an explicit refusal, never a guess.
//
// An earlier version of this rule accepted "exact title + same region" as proof of
// a continuation. Review rejected it with a counter-example that this file's tests
// now cover: a same-name same-region remake (电影 or 剧) also has an exact title and
// an agreeing region, so that rule silently played the remake when it was the only
// candidate. Title + region prove *identity of the name*, not *identity of the
// period*; only the broadcast date proves the period.
//
// A missing candidate year is missing evidence, never a conflict: many CMS sites
// leave vod_year empty.
type yearEvidence int

const (
	// yearEvidenceNone: at least one side has no year, or the operator disabled
	// the year filter (YearTolerance <= 0). No evidence.
	yearEvidenceNone yearEvidence = iota
	// yearEvidenceExact: within Filters.YearTolerance of *one* known year.
	yearEvidenceExact
	// yearEvidenceEarlier: before every known year (minus tolerance).
	yearEvidenceEarlier
	// yearEvidenceLater: after every known year (plus tolerance).
	yearEvidenceLater
	// yearEvidenceGap: between two known years but within tolerance of neither.
	// An interval spanning the anchors would accept it, which is how a 2019
	// same-name entry slipped in between a 2015 premiere and a 2024 airing year.
	yearEvidenceGap
)

// yearAnchor is the year set a candidate is judged against, plus whether it came
// from broadcast dates (authoritative for the requested period) or from the
// premiere year alone (a fallback that cannot prove a later period).
type yearAnchor struct {
	years []int
	// fromTarget is true when at least one year came from Query.TargetYears.
	fromTarget bool
}

// anchorYears resolves what the candidate's year is compared against.
//
// The anchor is the union of the requested period's years and the premiere year.
// Both spellings are real: some sites put the *season* year in vod_year
// (「极限挑战」's 2024 yearly entry → 2024) and others put the *series premiere* year there
// for every season (→ 2015). Accepting only one of them either rejects correct
// entries or accepts a remake, so both are accepted, and neither invents a third
// year: a remake's year is normally neither.
func anchorYears(q Query) yearAnchor {
	years := make([]int, 0, len(q.TargetYears)+1)
	seen := make(map[int]struct{}, len(q.TargetYears)+1)
	add := func(year int) {
		if year <= 0 {
			return
		}
		if _, duplicate := seen[year]; duplicate {
			return
		}
		seen[year] = struct{}{}
		years = append(years, year)
	}
	for _, year := range q.TargetYears {
		add(year)
	}
	fromTarget := len(years) > 0
	add(q.Year)
	sort.Ints(years)
	return yearAnchor{years: years, fromTarget: fromTarget}
}

// classifyYear returns the evidence class of one candidate against the years the
// caller can prove for the requested period.
func classifyYear(q Query, candidateYear, tolerance int) yearEvidence {
	// YearTolerance <= 0 is the documented "do not filter by year at all"
	// (configs/selection.*.example.yaml, Filters.YearTolerance). It must not turn
	// into an exact match, and pan's default rules rely on it.
	if tolerance <= 0 || candidateYear <= 0 {
		return yearEvidenceNone
	}
	anchor := anchorYears(q)
	if len(anchor.years) == 0 {
		return yearEvidenceNone
	}
	// Tolerance is applied to each anchor separately. Bridging the anchors with an
	// interval would accept every year between them, although no anchor provides
	// evidence for those years.
	for _, year := range anchor.years {
		if absInt(candidateYear-year) <= tolerance {
			return yearEvidenceExact
		}
	}
	earliest, latest := anchor.years[0], anchor.years[len(anchor.years)-1]
	switch {
	case candidateYear < earliest-tolerance:
		return yearEvidenceEarlier
	case candidateYear > latest+tolerance:
		return yearEvidenceLater
	default:
		return yearEvidenceGap
	}
}

// matchesTargetYear reports whether the candidate's year is one of the requested
// period's own years (within tolerance), i.e. whether the caller *proved* this
// entry belongs to the requested period rather than inferring it.
func matchesTargetYear(q Query, candidateYear, tolerance int) (int, bool) {
	if tolerance <= 0 || candidateYear <= 0 || len(q.TargetYears) == 0 {
		return 0, false
	}
	bestYear, bestDelta := 0, tolerance
	for _, year := range q.TargetYears {
		if year <= 0 {
			continue
		}
		delta := absInt(candidateYear - year)
		if delta < bestDelta || (delta == bestDelta && (bestYear == 0 || year < bestYear)) {
			bestYear, bestDelta = year, delta
		}
	}
	return bestYear, bestYear > 0
}

// yearConflict is the hard-filter half of the year evidence. It returns true and
// the operator-facing reason only when the year is a conflict.
func (f Filters) yearConflict(row Row, q Query) (bool, string) {
	anchor := targetYearsText(q)
	switch classifyYear(q, row.Candidate.Year, f.YearTolerance) {
	case yearEvidenceEarlier:
		return true, fmt.Sprintf("year %d earlier than target %s with tolerance ±%d",
			row.Candidate.Year, anchor, f.YearTolerance)
	case yearEvidenceLater:
		return true, fmt.Sprintf("year %d later than target %s with tolerance ±%d%s",
			row.Candidate.Year, anchor, f.YearTolerance, lateYearEvidenceText(q))
	case yearEvidenceGap:
		return true, fmt.Sprintf("year %d between target years %s but outside each ±%d window",
			row.Candidate.Year, anchor, f.YearTolerance)
	default:
		return false, ""
	}
}

// lateYearEvidenceText explains why a later year was refused: either it is later
// than the period the caller proved, or the caller has no period evidence at all
// and a later year therefore cannot be told apart from a remake.
func lateYearEvidenceText(q Query) string {
	if len(q.TargetYears) > 0 {
		return ", outside the target episode air years"
	}
	return ". Missing target air year evidence (air_date or TMDB episodes), cannot rule out a remake or unrelated title"
}

// targetYearsText renders the anchor for an elimination reason.
func targetYearsText(q Query) string {
	anchor := anchorYears(q)
	if len(anchor.years) == 0 {
		return "(unknown)"
	}
	text := strconv.Itoa(anchor.years[0])
	for _, year := range anchor.years[1:] {
		text += "/" + strconv.Itoa(year)
	}
	switch {
	case anchor.fromTarget && q.Year > 0:
		return fmt.Sprintf("%s (target air years and premiere year %d)", text, q.Year)
	case anchor.fromTarget:
		return text + " (target air years)"
	case q.Year > 0:
		return text + " (premiere year)"
	default:
		return text
	}
}

// yearNote explains a candidate whose year came from the requested period rather
// than the premiere year (a long-running show's current season). It carries no
// points — the title and region evidence already scored — but the table must say
// which fact admitted a year outside the premiere window.
func (f Filters) yearNote(row Row, q Query) string {
	if row.Candidate.Year <= 0 || len(q.TargetYears) == 0 {
		return ""
	}
	if q.Year > 0 && absInt(row.Candidate.Year-q.Year) <= f.YearTolerance {
		// Inside the premiere window: the ordinary case, no explanation needed.
		return ""
	}
	year, ok := matchesTargetYear(q, row.Candidate.Year, f.YearTolerance)
	if !ok {
		return ""
	}
	note := fmt.Sprintf("year %d matches target air year %d", row.Candidate.Year, year)
	if row.Candidate.Year != year {
		note = fmt.Sprintf("year %d within target air year %d ±%d", row.Candidate.Year, year, f.YearTolerance)
	}
	if q.Year > 0 {
		note += fmt.Sprintf(" (premiere %d)", q.Year)
	}
	return note
}

func absInt(value int) int {
	if value < 0 {
		return -value
	}
	return value
}
