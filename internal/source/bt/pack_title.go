package bt

import (
	"regexp"
	"strings"

	selector "github.com/zhinengfan/reelkeeper/internal/select"
)

var (
	packSeasonMarker = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])((?:s|season[ ._-]*)(\d+)(?:ep?[ ._-]?\d{1,3}` + episodeVersion + `)*|(\d{1,2})x\d{1,3})|第\s*(\d+)\s*季`)
	seasonWordRange  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])season[ ._-]*\d+[ ._]*[-~至到][ ._]*\d{1,2}(?:[^a-z0-9]|$)`)
)

// PackSeason reads all season markers, including those in parent directories.
// Zero means no evidence. A conflict or malformed marker returns ok=false.
func PackSeason(name string) (season int, ok bool) {
	if reSeasonRange.MatchString(name) || reChineseSeasonRange.MatchString(name) || seasonWordRange.MatchString(name) {
		return 0, false
	}
	for _, match := range packSeasonMarker.FindAllStringSubmatchIndex(name, -1) {
		if match[2] >= 0 && match[1] < len(name) && isASCIIAlnum(name[match[1]]) {
			return 0, false
		}
		for i := 4; i < len(match); i += 2 {
			if match[i] < 0 {
				continue
			}
			n := atoiSafe(name[match[i]:match[i+1]])
			if n <= 0 || n > maxReleaseSeason || season != 0 && n != season {
				return 0, false
			}
			season = n
		}
	}
	return season, true
}

// MatchesSeasonReleaseTitle requires a complete trusted work name before a
// season marker. Episode ranges in the title do not establish file coverage.
func MatchesSeasonReleaseTitle(release string, trusted []string, season int) bool {
	found, ok := PackSeason(release)
	if !ok || season <= 0 || found != season {
		return false
	}
	marker := packSeasonMarker.FindStringSubmatchIndex(release)
	if episode := episodeReleasePrefix(release); episode != "" && trimReleaseSeparators(episode) != trimReleaseSeparators(release[:marker[1]]) {
		return MatchesEpisodeReleaseTitle(release, trusted)
	}
	start := marker[2]
	if start < 0 {
		start = marker[0]
	}
	return matchesWorkPrefix(release[:start], trusted)
}

var batchMarker = regexp.MustCompile(`(?i)(?:^|[\s._(【\[-])(?:batch|complete|全集|合集)(?:$|[\s._)】\]-])`)

// A batch name can justify inspecting a manifest, but cannot establish its season or files.
func MatchesBatchReleaseTitle(release string, trusted []string) bool {
	if HasEpisodeRange(release) && MatchesEpisodeReleaseTitle(release, trusted) {
		return true
	}
	marker := batchMarker.FindStringIndex(release)
	return marker != nil && matchesWorkPrefix(release[:marker[0]], trusted)
}

func matchesWorkPrefix(prefix string, trusted []string) bool {
	prefix = strings.TrimSpace(prefix)
	for prefix != "" {
		for work := trimReleaseSeparators(prefix); work != ""; {
			identity := selector.Normalize(work)
			for _, name := range trusted {
				if identity != "" && identity == selector.Normalize(name) {
					return true
				}
			}
			meta := releaseMetadata.FindStringIndex(work)
			if meta == nil {
				break
			}
			work = trimReleaseSeparators(work[:meta[0]])
		}
		tag := reSquareAside.FindStringIndex(prefix)
		if tag == nil || tag[0] != 0 {
			break
		}
		prefix = strings.TrimLeft(prefix[tag[1]:], " \t._-")
	}
	return false
}
