package selector

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// AttrRule is one condition on a source-specific attribute.
//
// CMS could get away with fixed fields because every site exports the same
// vod_name / vod_year / vod_area / vod_class columns. BT and pan cannot: a
// torrent's resolution, source, codec, release group, size and seeder count
// live in its title and in Prowlarr's metadata; a PanSou hit's plugin name and
// note text have no CMS equivalent. Candidate therefore carries an Attrs map,
// and this one rule type covers both ends of the decision:
//
//	scoring:
//	  attrs:
//	    - { field: "attrs.resolution", match: "^2160p$", score: 100, note: "2160p/4K" }
//	filters:
//	  attrs:
//	    - { field: "attrs.size_bytes", max: 32212254720, reason: "体积超过 30GB 上限" }
//
// The syntax is identical; the meaning depends on where it is written. Under
// scoring a rule *adds* Score when every condition holds. Under filters it is a
// *requirement*: a candidate that fails it is eliminated before scoring, and the
// Reason is printed in the error table. One syntax, one evaluator, one table.
type AttrRule struct {
	// Field is "attrs.<key>" or one of the engine's own fields by name
	// (title / site / year / area / class / actor / remarks / id). A bare
	// attribute name is accepted too: "attrs.resolution" and "resolution" are
	// the same key. Source adapters document the keys they set.
	Field string `yaml:"field"`
	// Match is a case-insensitive Go regexp that must find a match.
	Match string `yaml:"match,omitempty"`
	// NotMatch is a case-insensitive Go regexp that must not match.
	NotMatch string `yaml:"not_match,omitempty"`
	// In / NotIn are case-insensitive exact-value lists (whitelist/blacklist).
	In    []string `yaml:"in,omitempty"`
	NotIn []string `yaml:"not_in,omitempty"`
	// Gte / Lte / Max are numeric bounds. Max is the spelling used for size
	// caps and means the same as Lte; when both are set the stricter wins.
	Gte *float64 `yaml:"gte,omitempty"`
	Lte *float64 `yaml:"lte,omitempty"`
	Max *float64 `yaml:"max,omitempty"`
	// Score is the points added when the rule holds (scoring.attrs only).
	Score int `yaml:"score,omitempty"`
	// Note is the human label printed in the score table ("2160p/4K").
	Note string `yaml:"note,omitempty"`
	// Reason is the elimination text printed when a filter rule fails.
	Reason string `yaml:"reason,omitempty"`

	// Compiled regexps, filled by Validate. Evaluation never writes them (a
	// *Rules is shared between goroutines in `rk serve`); rules built in code
	// without Validate are compiled per evaluation instead.
	re    *regexp.Regexp
	notRe *regexp.Regexp
}

// attrPath normalizes a rule field. "attrs.resolution" and "resolution" are the
// same attribute, so operator files can use either spelling.
func attrPath(field string) string {
	field = strings.TrimSpace(field)
	return strings.TrimSpace(strings.TrimPrefix(field, "attrs."))
}

// hasCondition reports whether the rule can ever fail. A rule with no condition
// is a configuration mistake (it would always pass), so Validate rejects it.
func (r *AttrRule) hasCondition() bool {
	return strings.TrimSpace(r.Match) != "" || strings.TrimSpace(r.NotMatch) != "" ||
		len(r.In) > 0 || len(r.NotIn) > 0 ||
		r.Gte != nil || r.Lte != nil || r.Max != nil
}

// compileRegexp builds a case-insensitive regexp. Operators write "bluray"
// expecting it to match "BluRay"; the normalizer in engine.go is equally
// forgiving, so matching here should be too.
func compileRegexp(pattern string) (*regexp.Regexp, error) {
	return regexp.Compile("(?i)" + pattern)
}

// pattern returns the compiled Match regexp, or nil when the pattern is invalid
// (Validate has already reported that for anything loaded from YAML).
func (r *AttrRule) pattern() *regexp.Regexp {
	if r.re != nil {
		return r.re
	}
	re, err := compileRegexp(r.Match)
	if err != nil {
		return nil
	}
	return re
}

// excludePattern returns the compiled NotMatch regexp, or nil.
func (r *AttrRule) excludePattern() *regexp.Regexp {
	if r.notRe != nil {
		return r.notRe
	}
	re, err := compileRegexp(r.NotMatch)
	if err != nil {
		return nil
	}
	return re
}

// label is the "why this score" text for one satisfied rule.
func (r *AttrRule) label(value string) string {
	if note := strings.TrimSpace(r.Note); note != "" {
		return note
	}
	return fmt.Sprintf("%s=%s", attrPath(r.Field), dash(value))
}

// failureReason is the elimination text for a failed requirement.
func (r *AttrRule) failureReason(detail string) string {
	if reason := strings.TrimSpace(r.Reason); reason != "" {
		return reason
	}
	return detail
}

// holds evaluates every condition. All of them must hold. The second return
// value explains the first failure in operator language ("attrs.size_bytes=
// 85899345920 > 32212254720"), which is what the error table shows.
func (r *AttrRule) holds(value string) (bool, string) {
	field := attrPath(r.Field)
	if pattern := strings.TrimSpace(r.Match); pattern != "" {
		if re := r.pattern(); re == nil {
			return false, fmt.Sprintf("field %s has invalid match regex %q", field, pattern)
		} else if !re.MatchString(value) {
			return false, fmt.Sprintf("%s=%s does not match /%s/", field, dash(value), pattern)
		}
	}
	if pattern := strings.TrimSpace(r.NotMatch); pattern != "" {
		if re := r.excludePattern(); re == nil {
			return false, fmt.Sprintf("field %s has invalid not_match regex %q", field, pattern)
		} else if re.MatchString(value) {
			return false, fmt.Sprintf("%s=%s matches exclusion /%s/", field, dash(value), pattern)
		}
	}
	if len(r.In) > 0 && !containsFold(r.In, value) {
		return false, fmt.Sprintf("%s=%s outside allowlist %s", field, dash(value), strings.Join(r.In, "/"))
	}
	if len(r.NotIn) > 0 && containsFold(r.NotIn, value) {
		return false, fmt.Sprintf("%s=%s matches blocklist %s", field, dash(value), strings.Join(r.NotIn, "/"))
	}
	if r.Gte == nil && r.Lte == nil && r.Max == nil {
		return true, ""
	}
	number, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil || math.IsNaN(number) || math.IsInf(number, 0) {
		return false, fmt.Sprintf("%s=%s is not a number", field, dash(value))
	}
	if r.Gte != nil && number < *r.Gte {
		return false, fmt.Sprintf("%s=%s < %s", field, formatNumber(number), formatNumber(*r.Gte))
	}
	if r.Lte != nil && number > *r.Lte {
		return false, fmt.Sprintf("%s=%s > %s", field, formatNumber(number), formatNumber(*r.Lte))
	}
	if r.Max != nil && number > *r.Max {
		return false, fmt.Sprintf("%s=%s > %s", field, formatNumber(number), formatNumber(*r.Max))
	}
	return true, ""
}

// validate checks one rule and caches its compiled regexps. where is the YAML
// path ("scoring.attrs[2]") so the error names the line an operator must fix.
func (r *AttrRule) validate(where string) error {
	field := attrPath(r.Field)
	if field == "" {
		return fmt.Errorf("%s: field is required (e.g. \"attrs.resolution\")", where)
	}
	if !r.hasCondition() {
		return fmt.Errorf("%s (%s): needs at least one of match / not_match / in / not_in / gte / lte / max",
			where, field)
	}
	if r.Score < 0 {
		return fmt.Errorf("%s (%s): score %d must be >= 0 (use filters.attrs to eliminate)",
			where, field, r.Score)
	}
	for _, bound := range []*float64{r.Gte, r.Lte, r.Max} {
		if bound != nil && (math.IsNaN(*bound) || math.IsInf(*bound, 0)) {
			return fmt.Errorf("%s (%s): numeric bounds must be finite", where, field)
		}
	}
	if r.Gte != nil && r.Lte != nil && *r.Gte > *r.Lte {
		return fmt.Errorf("%s (%s): gte %s > lte %s can never hold", where, field,
			formatNumber(*r.Gte), formatNumber(*r.Lte))
	}
	if r.Gte != nil && r.Max != nil && *r.Gte > *r.Max {
		return fmt.Errorf("%s (%s): gte %s > max %s can never hold", where, field,
			formatNumber(*r.Gte), formatNumber(*r.Max))
	}
	for _, entry := range append(append([]string{}, r.In...), r.NotIn...) {
		if strings.TrimSpace(entry) == "" {
			return fmt.Errorf("%s (%s): in / not_in contains an empty entry", where, field)
		}
	}
	if pattern := strings.TrimSpace(r.Match); pattern != "" {
		re, err := compileRegexp(pattern)
		if err != nil {
			return fmt.Errorf("%s (%s): match %q: %w", where, field, pattern, err)
		}
		r.re = re
	}
	if pattern := strings.TrimSpace(r.NotMatch); pattern != "" {
		re, err := compileRegexp(pattern)
		if err != nil {
			return fmt.Errorf("%s (%s): not_match %q: %w", where, field, pattern, err)
		}
		r.notRe = re
	}
	return nil
}

// containsFold is a case-insensitive membership test for In / NotIn.
func containsFold(list []string, value string) bool {
	value = strings.TrimSpace(value)
	for _, entry := range list {
		if strings.EqualFold(strings.TrimSpace(entry), value) {
			return true
		}
	}
	return false
}

// formatNumber keeps integers readable ("32212254720", not "3.221225472e+10")
// and leaves fractions alone ("0.3").
func formatNumber(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}

// Attr resolves one rule field against the candidate. Engine fields are
// reachable by name; everything else is a key of Attrs (with or without the
// "attrs." prefix). A false second value means "this candidate does not report
// that attribute", which a filter rule treats as a failure (an unknown size
// cannot be proven to be under the cap) and a scoring rule treats as no points.
func (c *Candidate) Attr(field string) (string, bool) {
	key := attrPath(field)
	switch key {
	case "":
		return "", false
	case "site":
		return c.Site, strings.TrimSpace(c.Site) != ""
	case "title":
		return c.Title, strings.TrimSpace(c.Title) != ""
	case "area":
		return c.Area, strings.TrimSpace(c.Area) != ""
	case "class":
		return c.Class, strings.TrimSpace(c.Class) != ""
	case "actor":
		return c.Actor, strings.TrimSpace(c.Actor) != ""
	case "remarks":
		return c.Remarks, strings.TrimSpace(c.Remarks) != ""
	case "year":
		if c.Year <= 0 {
			return "", false
		}
		return strconv.Itoa(c.Year), true
	case "id":
		if c.ID <= 0 {
			return "", false
		}
		return strconv.FormatInt(c.ID, 10), true
	}
	value := c.Attrs[key]
	return value, strings.TrimSpace(value) != ""
}

// attrSummaryKeys decides which attributes the candidate table prints, in this
// order. It is deliberately a short allow-list: the table exists to explain a
// decision, and dumping an arbitrary map would bury the score. CMS candidates
// have no Attrs, so their lines are byte-for-byte what the CMS path printed.
var attrSummaryKeys = []struct{ key, unit string }{
	{"resolution", ""},
	{"source", ""},
	{"codec", ""},
	{"group", ""},
	{"size_gb", "GB"},
	{"seeders", "seed"},
	{"episodes", "ep"},
}

// attrSummary renders " 2160p/WEB-DL/x265/NTb/3.00GB/50seed/1ep" for the table.
func attrSummary(attrs map[string]string) string {
	if len(attrs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(attrSummaryKeys))
	for _, entry := range attrSummaryKeys {
		value := strings.TrimSpace(attrs[entry.key])
		if value == "" {
			continue
		}
		parts = append(parts, value+entry.unit)
	}
	if len(parts) == 0 {
		return ""
	}
	return " " + strings.Join(parts, "/")
}
