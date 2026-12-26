package decision

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zhinengfan/reelkeeper/internal/rules"
)

// Free text is for display only. Drop the entire field for suspicious input:
// removing just a query string, host or credential prefix can expose the rest.
var (
	sensitive  = regexp.MustCompile(`(?i)magnet|btih|bearer|cookie|pass(?:word|wd|key)|token|secret|signature|session|credential|(?:api|auth|access|private)[ _-]?key|external[ _-]?id|[a-z0-9]{24,}|[a-f0-9]{8}-[a-f0-9]{4}-`)
	credential = regexp.MustCompile(`(?i)\b(?:authorization|basic|pwd|key|auth|passwd|sid)\b|密钥|凭据|令牌|密码`)
	display    = regexp.MustCompile(`^[\p{L}\p{N}\p{M} ._+&(),'·【】（）\[\]，。！、–—-]*$`)
	host       = regexp.MustCompile(`(?i)(?:\bwww\.|\b(?:[0-9]{1,3}\.){3}[0-9]{1,3}\b|\.(?:com|net|org|io|cn|tv|me|cc|info|xyz|local|lan|internal|test|invalid|example)\b)`)
	code       = regexp.MustCompile(`^[a-z][a-z0-9]*(?:_[a-z0-9]+)*$`)
	localID    = regexp.MustCompile(`^[a-zA-Z][0-9]{0,4}$`)
)

func (d *Details) label(s string, limit int) string {
	tooLong := len(s) > 4096 || utf8.RuneCountInString(s) > limit
	d.Truncated = d.Truncated || tooLong
	if len(s) > 4096 || !display.MatchString(s) || sensitive.MatchString(s) || credential.MatchString(s) || host.MatchString(s) {
		d.Redacted = true
		return ""
	}
	if tooLong {
		s = string([]rune(s)[:limit])
	}
	return strings.TrimSpace(s)
}

func (d *Details) code(s string) string {
	if s != "" && (len(s) > 64 || !code.MatchString(s) || sensitive.MatchString(s)) {
		d.Redacted = true
		d.Truncated = d.Truncated || len(s) > 64
		return "unknown"
	}
	return s
}

func (d *Details) quality(s string) string {
	if s == "" || s == "unknown" {
		return s
	}
	if len(s) > 64 {
		d.Redacted, d.Truncated = true, true
		return "unknown"
	}
	if _, ok := rules.QualityRank(s); !ok {
		d.Redacted = true
		return "unknown"
	}
	return strings.ToLower(strings.TrimSpace(s))
}

// clean is applied before append and again on read. A forged event must not
// bypass either the field allowlist or the size limits.
func (e *event) clean() {
	if len(e.Sources) > 96 {
		e.Sources = e.Sources[:96]
		e.Truncated = true
	}
	for i := range e.Sources {
		source := &e.Sources[i]
		source.Instance = e.label(source.Instance, 64)
		source.Stage = e.code(source.Stage)
		source.Status = e.code(source.Status)
		source.Reason = e.code(source.Reason)
	}
	e.QueriesOmitted = max(e.QueriesOmitted, len(e.Queries)-maxQueries, 0)
	e.CandidatesOmitted = max(e.CandidatesOmitted, len(e.Candidates)-maxCandidates, 0)
	e.Truncated = e.Truncated || e.QueriesOmitted > 0 || e.CandidatesOmitted > 0 || e.EpisodesOmitted > 0
	e.Queries = e.Queries[:min(len(e.Queries), maxQueries)]
	e.Candidates = e.Candidates[:min(len(e.Candidates), maxCandidates)]
	if e.Queries == nil {
		e.Queries = []QueryResult{}
	}
	if e.Candidates == nil {
		e.Candidates = []Candidate{}
	}
	empty := len(e.Queries) > 0 && len(e.Candidates) == 0 && !e.Partial && e.QueriesOmitted == 0 && e.CandidatesOmitted == 0
	for i := range e.Queries {
		q := &e.Queries[i]
		q.Source, q.Text, q.Status = e.label(q.Source, 48), e.label(q.Text, 120), e.code(q.Status)
		if (q.Status != "ok" && q.Status != "success") || q.Returned == nil || *q.Returned < 0 {
			q.Returned = nil
			e.Partial = true
		}
		empty = empty && q.Returned != nil && *q.Returned == 0
	}
	for id, ep := range e.Episodes {
		ep.Episode = id
		ep.DateReason = e.code(ep.DateReason)
		if ep.AirDate != "" {
			if _, err := time.Parse("2006-01-02", ep.AirDate); err != nil {
				ep.AirDate = ""
				e.Redacted = true
			}
		}
		ep.Authorization, ep.QualityUpgrade = e.code(ep.Authorization), e.code(ep.QualityUpgrade)
		ep.MinQuality = e.quality(ep.MinQuality)
		ep.TargetQuality, ep.LocalQuality = e.quality(ep.TargetQuality), e.quality(ep.LocalQuality)
		ep.Reason, ep.Outcome = e.code(ep.Reason), e.code(ep.Outcome)
		if ep.Outcome == "" || ep.Outcome == "unknown" || (ep.Outcome == "no_results" && !empty) {
			ep.Outcome = "incomplete"
		}
		e.Episodes[id] = ep
	}
	used := make(map[string]bool)
	for i := range e.Candidates {
		c := &e.Candidates[i]
		if !localID.MatchString(c.ID) || used[c.ID] {
			e.Redacted = e.Redacted || c.ID != ""
			for n := i + 1; ; n++ {
				c.ID = fmt.Sprintf("C%d", n)
				if !used[c.ID] {
					break
				}
			}
		}
		used[c.ID] = true
		c.Title, c.Indexer, c.Quality = e.label(c.Title, 120), e.label(c.Indexer, 48), e.quality(c.Quality)
		c.Reason = e.code(c.Reason)
		if len(c.FileQualities) > 0 {
			labels := make(map[int]string)
			for ep := range e.Episodes {
				if label, ok := c.FileQualities[ep]; ok {
					labels[ep] = e.quality(label)
				}
			}
			c.FileQualities = labels
		}
		c.Confirmed = e.limitCoverageKeepingRequested(c.Confirmed)
		c.Selected = e.limitCoverageKeepingRequested(c.Selected)
		if c.Selected == nil {
			c.Selected = []int{}
		}
		reasons := make(map[int]string)
		for id := range e.Episodes {
			if reason, ok := c.Reasons[id]; ok && reason != c.Reason {
				reasons[id] = e.code(reason)
			}
		}
		if len(c.Selected) == 0 && len(reasons) == len(e.Episodes) {
			if reason := commonReason(reasons); reason != "" {
				c.Reason, reasons = reason, nil
			}
		}
		c.Reasons = reasons
	}
}

func commonReason(reasons map[int]string) string {
	var same string
	for _, reason := range reasons {
		if reason == "" || (same != "" && same != reason) {
			return ""
		}
		same = reason
	}
	return same
}

func (e *event) limitCoverageKeepingRequested(numbers []int) []int {
	if len(numbers) <= MaxEpisodes {
		return slices.Clone(numbers)
	}
	kept := make([]int, 0, MaxEpisodes)
	for _, targeted := range []bool{true, false} {
		for _, number := range numbers {
			if len(kept) == MaxEpisodes {
				break
			}
			if _, ok := e.Episodes[number]; ok == targeted && !slices.Contains(kept, number) {
				kept = append(kept, number)
			}
		}
	}
	slices.Sort(kept)
	e.CoverageOmitted += len(numbers) - len(kept)
	e.Truncated = true
	return kept
}

func DisplayName(s string) string {
	var d Details
	return d.label(s, 120)
}
