package pan

import (
	"regexp"
	"strings"
)

// Quality labels derived from a PanSou note and reported by the CLI/JSON
// output. They match the supported resolutions (2160p / 1080p /
// 720p); 480p is kept so old links rank last instead of being mistaken for
// unknown quality.
//
// Note: pan source rows deliberately leave source.quality NULL — the store's
// identity includes that column, and a note whose free text changes between
// searches would otherwise create a second row for the same URL. The quality
// signal lives in source.priority (see PriorityForQuality).
const (
	Quality2160p = "2160p"
	Quality1080p = "1080p"
	Quality720p  = "720p"
	Quality480p  = "480p"
)

// Priorities written to source.priority. Higher wins. Unknown sits between
// 720p and 480p: a link whose note says nothing is more promising than one
// that explicitly advertises 480p, but must never outrank a known 720p+ link.
const (
	Priority2160p   = 90
	Priority1080p   = 70
	Priority720p    = 50
	PriorityUnknown = 40
	Priority480p    = 30
)

var (
	reSxxExx   = regexp.MustCompile(`(?i)s(\d{1,2})[.\s_-]*e(\d+)`)
	reChineseE = regexp.MustCompile(`第\s*(\d+)\s*[集话話]`)
)

var noteResolutions = []struct {
	label string
	token *regexp.Regexp
}{
	{Quality2160p, regexp.MustCompile(`(?i)uhd|(^|[^0-9])(4k|2160([^0-9]|$))`)},
	{Quality1080p, regexp.MustCompile(`(^|[^0-9])1080([^0-9]|$)`)},
	{Quality720p, regexp.MustCompile(`(^|[^0-9])720([^0-9]|$)`)},
	{Quality480p, regexp.MustCompile(`(?i)(^|[^0-9])480p`)},
}

// QualityForNote extracts the highest resolution advertised in a PanSou note.
//
// PanSou notes are free text from plugins and Telegram channels, e.g.
// "黑暗荣耀(两季合集)【4K.DV.HDR】…" or "全16集 韩语中字 1080P". Matching is
// case-insensitive and deliberately keyword-based; it is a routing hint, not a
// media probe. Returns "" when no known token is present.
func QualityForNote(note string) string {
	note = reSxxExx.ReplaceAllString(note, " ")
	note = reChineseE.ReplaceAllString(note, " ")
	for _, resolution := range noteResolutions {
		if resolution.token.MatchString(note) {
			return resolution.label
		}
	}
	return ""
}

// PriorityForQuality maps a quality label to a source.priority. An empty or
// unknown label gets PriorityUnknown, never zero (zero would sort below an
// explicitly bad 480p link).
func PriorityForQuality(quality string) int {
	switch strings.ToLower(strings.TrimSpace(quality)) {
	case Quality2160p:
		return Priority2160p
	case Quality1080p:
		return Priority1080p
	case Quality720p:
		return Priority720p
	case Quality480p:
		return Priority480p
	default:
		return PriorityUnknown
	}
}
