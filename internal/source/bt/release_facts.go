package bt

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	selector "github.com/zhinengfan/reelkeeper/internal/select"
)

var releaseMetadata = regexp.MustCompile(`(?i)(?:^|[\s._()[\]【】（）-])(?:(?:19|20)\d{2}年?|第\s*\d{1,2}\s*季|season[ ._-]*\d{1,2}|[24]k|uhd|(?:2160|1080|720|576|480)[pi]|web[ ._-]?(?:dl|rip)|blu-?ray|bdrip|brrip|hdtv|remux|x26[45]|h[ .]?26[45]|hevc|avc|av1|aac|ddp(?:[ .]?[257]\.[01])?|atmos|hdr10\+?|hdr|10bit|repack|proper)$`)

// MatchesEpisodeReleaseTitle compares the complete work name before the first
// episode marker. Technical labels can follow the name, including before the
// coordinate. Unrecognized words in that position stay part of the name.
func MatchesEpisodeReleaseTitle(release string, trusted []string) bool {
	release = strings.TrimSpace(release)
	// Preserve bracketed work titles while also accepting leading tracker tags.
	for release != "" {
		if prefix := episodeReleasePrefix(release); prefix != "" {
			for prefix != "" {
				identity := selector.Normalize(prefix)
				for _, name := range trusted {
					if identity != "" && identity == selector.Normalize(name) {
						return true
					}
				}
				marker := releaseMetadata.FindStringIndex(prefix)
				if marker == nil {
					break
				}
				prefix = trimReleaseSeparators(prefix[:marker[0]])
			}
		}
		group := reSquareAside.FindStringIndex(release)
		if group == nil || group[0] != 0 {
			break
		}
		release = strings.TrimLeft(release[group[1]:], " \t._-")
	}
	return false
}

var episodeBoundary = regexp.MustCompile(`(?i)^` + episodeVersion + `(?:[^\pL\pN]|$)`)

func episodeReleasePrefix(release string) string {
	first := len(release)
	if span := reEpisodeRange.FindStringSubmatchIndex(release); span != nil {
		first = span[2] // Start of the first episode marker in a chain.
	}
	for _, marker := range []*regexp.Regexp{reSeasonEpisode, reCrossEpisode, reEPEpisode} {
		for _, coordinate := range marker.FindAllStringSubmatchIndex(release, -1) {
			if episodeBoundary.MatchString(release[coordinate[7]:]) {
				first = min(first, coordinate[3]) // Byte after the leading boundary.
				break
			}
		}
	}
	if coordinate := reChineseEpisode.FindStringIndex(release); coordinate != nil {
		first = min(first, coordinate[0])
	}
	if first == len(release) {
		return ""
	}
	return trimReleaseSeparators(release[:first])
}

func trimReleaseSeparators(value string) string {
	return strings.TrimFunc(value, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("._-:·()（）[]【】", r)
	})
}

// ReleaseEpisodeCount reports the number of episodes a release name claims.
// Unknown names count as one; ranges and complete-season markers are packs.
func ReleaseEpisodeCount(title string) int { return inferEpisodeCount(title) }

// ReleaseCoordinates returns the season and episode stated in a release title.
// The boolean is true when both are known.
func ReleaseCoordinates(title string) (season, episode int, ok bool) {
	info := parseEpisode(title)
	if !info.HasEpisode {
		return 0, 0, false
	}
	if !info.HasSeason {
		return 0, info.Episode, false
	}
	return info.Season, info.Episode, true
}

// ReleaseResolution returns the advertised resolution label, or "".
func ReleaseResolution(title string) string { return resolutionForTitle(title) }

// ReleaseQualitySuffix returns the library display suffix for an advertised
// resolution, or "".
func ReleaseQualitySuffix(title string) string { return qualitySuffix(title) }

// IsSamplePath reports whether a torrent-relative path is a sample, trailer,
// featurette or other extra that must never enter the library.
func IsSamplePath(name string) bool { return isSampleFile(name) }

// IsVideoPath reports whether the path has a supported video extension.
func IsVideoPath(name string) bool { return libraryfile.IsVideoExt(name, libraryfile.MediaExtBT) }
