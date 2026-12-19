package pan

import (
	"strings"

	selector "github.com/zhinengfan/reelkeeper/internal/select"
)

// PanSou hits are mapped to selector.Candidate rows so the same
// scoring engine that ranks CMS entries and torrents also decides which share
// links are worth recording (selection.pan.yaml). Pan keeps *every* acceptable
// link (selector.Rank) instead of picking one: a PanSou search returns whole-show
// shares, and the operator wants the 4K copy first, not only the 4K copy.
//
// These keys are the contract with configs/selection.pan.example.yaml.
const (
	AttrSource     = "source"     // plugin:other / tg:sample (PanSou's own label)
	AttrShareURL   = "share_url"  // the share link itself (diagnostics)
	AttrResolution = "resolution" // from the note: 2160p / 1080p / 720p / 480p
	AttrPassword   = "password"   // extraction code, when the plugin reports one
	AttrDateTime   = "datetime"   // PanSou's post timestamp (diagnostics)
)

// Candidates maps every search hit to a selector candidate.
func Candidates(siteKey string, results []Result) []selector.Candidate {
	candidates := make([]selector.Candidate, 0, len(results))
	for _, result := range results {
		candidates = append(candidates, CandidateFor(siteKey, result))
	}
	return candidates
}

// CandidateFor maps one share link. Title is the note: that is the only text a
// PanSou hit has, so the pan rules filter on it (短剧 / 竖屏 noise) and the
// engine's normalizer scores it against the requested show name.
//
// ID stays 0 and Year stays 0: a share link has neither, and "unknown" must not
// look like a real value (the year filter only fires when both sides are known).
func CandidateFor(siteKey string, result Result) selector.Candidate {
	note := strings.TrimSpace(result.Note)
	return selector.Candidate{
		Site:  strings.TrimSpace(siteKey),
		Title: note,
		Attrs: map[string]string{
			AttrSource:     strings.TrimSpace(result.Source),
			AttrShareURL:   strings.TrimSpace(result.URL),
			AttrResolution: QualityForNote(note),
			AttrPassword:   strings.TrimSpace(result.Password),
			AttrDateTime:   strings.TrimSpace(result.DateTime),
		},
	}
}
