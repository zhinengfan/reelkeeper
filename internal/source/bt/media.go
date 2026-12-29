package bt

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// episodeInfo is what a name says about its coordinates. A bool pair keeps
// "season 1, episode unknown" distinct from "season 1 episode 0".
type episodeInfo struct {
	Season     int
	Episode    int
	HasSeason  bool
	HasEpisode bool
}

const (
	episodeMarker   = `(?:s[0-9]{1,2}[ ._-]*ep?|ep?|[0-9]{1,2}x)`
	episodeVersion  = `(?:v[0-9]+)?`
	episodeRangeEnd = `[ ._]*(?:-[ ._]*(` + episodeMarker + `)?|ep?)[ ._-]*([0-9]{1,3})` + episodeVersion
)

var (
	// S01E01, S01.E01, s1e1, S01E01E02, S01E01-E02.
	reSeasonEpisode = regexp.MustCompile(`(?i)(^|[^a-z0-9])s([0-9]{1,2})[ ._-]*ep?[ ._-]?([0-9]{1,3})`)
	// Episode ranges may repeat the E marker or omit it after a dash.
	reEpisodeRange = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(` + episodeMarker + `)[ ._-]*([0-9]{1,3})` + episodeVersion + `(?:` + episodeRangeEnd + `)+(?:[^a-z0-9]|$)`)
	// 01x01, a format common on Western trackers.
	reCrossEpisode = regexp.MustCompile(`(?i)(^|[^a-z0-9])([0-9]{1,2})x([0-9]{1,3})([^0-9]|$)`)
	// EP01, E01, EP.01.
	reEPEpisode = regexp.MustCompile(`(?i)(^|[^a-z0-9])e(p)?[ ._-]?([0-9]{1,3})([^0-9]|$)`)
	// 第01集 / 第 1 集.
	reChineseEpisode = regexp.MustCompile(`第\s*([0-9]{1,3})\s*集`)
	// 第01-16集 and 01-16集.
	reChineseEpisodeRange = regexp.MustCompile(`(?i)第?\s*([0-9]{1,3})` + episodeVersion + `(?:\s*[-~至到]\s*([0-9]{1,3})` + episodeVersion + `)+\s*集`)
	// 全16集 / 16集全.
	reChineseComplete = regexp.MustCompile(`(全\s*([0-9]{1,3})\s*集)|(([0-9]{1,3})\s*集全)`)
	// 第二季 is not handled: Chinese numerals are ambiguous without a parser,
	// and guessing there would silently rename episodes. Digits only.
	reChineseSeason = regexp.MustCompile(`第\s*([0-9]{1,2})\s*季`)
	// Season 1, Season.01.
	reSeasonWord = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])season[ ._-]*([0-9]{1,2})([^0-9]|$)`)
	// S01 with no episode, e.g. a season pack.
	reSeasonShort = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])s([0-9]{1,2})([^0-9]|$)`)
	// A bare numeric file name: 05.mkv, 012.mp4.
	reBareEpisode     = regexp.MustCompile(`^[0-9]{1,3}$`)
	reNumberedEpisode = regexp.MustCompile(`(?i)([ \t]+-[ \t]+|\[|【)([0-9]{2,3})` + episodeVersion + `(?:[ \t]*[-–~至][ \t]*([0-9]{2,3})` + episodeVersion + `)?(\]|】)?`)
	reNumberSuffix    = regexp.MustCompile(`(?i)^(?:$|[ \t\[【(（]|\.(?:[a-z]|$))`)
)

// ExpandEpisodeNumbers turns " - 01" and "[01]" into E01 for the existing
// title and file parsers. It supplies no season and never changes a stored path.
func ExpandEpisodeNumbers(name string) string {
	var out strings.Builder
	end := 0
	for _, m := range reNumberedEpisode.FindAllStringSubmatchIndex(name, -1) {
		if !reNumberSuffix.MatchString(name[m[1]:]) {
			continue
		}
		open := name[m[2]:m[3]]
		if open == "[" || open == "【" {
			if m[8] < 0 || (open == "[") != (name[m[8]:m[9]] == "]") {
				continue
			}
		} else if m[8] >= 0 {
			continue
		}
		first := name[m[4]:m[5]]
		switch first {
		case "00", "000", "360", "480", "540", "576", "720", "900":
			continue
		}
		out.WriteString(name[end:m[0]])
		out.WriteString(" E")
		out.WriteString(first)
		if m[6] >= 0 {
			out.WriteString("-E")
			out.WriteString(name[m[6]:m[7]])
		}
		out.WriteByte(' ')
		end = m[1]
	}
	if end == 0 {
		return name
	}
	out.WriteString(name[end:])
	return out.String()
}

// parseEpisode extracts season/episode coordinates from a release or file
// name. Callers pass a base name (no extension) or a full title; directory
// components are not special.
func parseEpisode(text string) episodeInfo {
	text = strings.TrimSpace(ExpandEpisodeNumbers(text))
	if text == "" {
		return episodeInfo{}
	}

	if groups := reSeasonEpisode.FindStringSubmatch(text); groups != nil {
		season, _ := strconv.Atoi(groups[2])
		episode, _ := strconv.Atoi(groups[3])
		return episodeInfo{Season: season, Episode: episode, HasSeason: true, HasEpisode: true}
	}
	if groups := reCrossEpisode.FindStringSubmatch(text); groups != nil {
		season, _ := strconv.Atoi(groups[2])
		episode, _ := strconv.Atoi(groups[3])
		return episodeInfo{Season: season, Episode: episode, HasSeason: true, HasEpisode: true}
	}
	var info episodeInfo
	if groups := reEPEpisode.FindStringSubmatch(text); groups != nil {
		info.Episode, _ = strconv.Atoi(groups[3])
		info.HasEpisode = true
	} else if groups := reChineseEpisode.FindStringSubmatch(text); groups != nil {
		info.Episode, _ = strconv.Atoi(groups[1])
		info.HasEpisode = true
	}
	for _, re := range []*regexp.Regexp{reChineseSeason, reSeasonWord, reSeasonShort} {
		if groups := re.FindStringSubmatch(text); groups != nil {
			info.Season, _ = strconv.Atoi(groups[1])
			info.HasSeason = true
			break
		}
	}
	return info
}

// parseEpisodeFileName is parseEpisode plus the "bare number" rule that only
// makes sense for a file inside a torrent folder: 05.mkv in a season pack is
// episode 5. It is deliberately not applied to release names, where "05" could
// be a year fragment or a resolution.
func parseEpisodeFileName(baseName string) episodeInfo {
	info := parseEpisode(baseName)
	if info.HasEpisode {
		return info
	}
	if reBareEpisode.MatchString(strings.TrimSpace(baseName)) {
		episode, _ := strconv.Atoi(strings.TrimSpace(baseName))
		if episode > 0 {
			return episodeInfo{Episode: episode, HasEpisode: true}
		}
	}
	return info
}

// inferEpisodeCount estimates how many episodes a release title covers. It
// feeds Select's "minimum size per episode" guard: a claimed 16-episode pack
// that is only 500 MB is a fake or truncated release. An unknown count is 1,
// which is the safe (strictest) minimum.
func inferEpisodeCount(title string) int {
	if count, found := explicitEpisodeRange(title); found && count > 0 {
		return count
	}
	if groups := reChineseComplete.FindStringSubmatch(title); groups != nil {
		raw := groups[2]
		if raw == "" {
			raw = groups[4]
		}
		if count, err := strconv.Atoi(raw); err == nil && count > 0 {
			return clampEpisodeCount(count)
		}
	}
	return 1
}

// HasEpisodeRange reports explicit episode endpoints, including equal or descending ones.
// A complete-season label alone has no explicit endpoints.
func HasEpisodeRange(title string) bool {
	_, found := explicitEpisodeRange(title)
	return found
}

func explicitEpisodeRange(title string) (count int, found bool) {
	title = ExpandEpisodeNumbers(title)
	if groups := reEpisodeRange.FindStringSubmatch(title); groups != nil {
		first, _ := strconv.Atoi(groups[2])
		last, _ := strconv.Atoi(groups[4])
		if groups[3] != "" {
			start := parseEpisode(groups[1] + groups[2])
			end := parseEpisode(groups[3] + groups[4])
			if start.HasSeason && end.HasSeason && start.Season != end.Season {
				// The first season contributes at least one episode.
				return clampEpisodeCount(max(2, 1+last)), true
			}
		}
		if count := last - first + 1; count > 0 {
			return clampEpisodeCount(count), true
		}
		found = true
	}
	if groups := reChineseEpisodeRange.FindStringSubmatch(title); groups != nil {
		first, _ := strconv.Atoi(groups[1])
		last, _ := strconv.Atoi(groups[2])
		return clampEpisodeCount(max(0, last-first+1)), true
	}
	return 0, found
}

// clampEpisodeCount keeps a hostile title such as "第1-99999集" from making
// the minimum-size guard absurd.
func clampEpisodeCount(count int) int {
	const maxEpisodes = 200
	if count > maxEpisodes {
		return maxEpisodes
	}
	return count
}

func qualitySuffix(text string) string {
	switch resolution := resolutionForTitle(text); resolution {
	case "":
		return ""
	case "2160p":
		return ".4K"
	default:
		return "." + resolution
	}
}

// sampleMarkers are path components or name fragments that are never the main
// feature. Keeping them out of the library avoids 飞牛 showing "sample" as an
// extra episode.
var sampleMarkers = []string{
	"sample", "trailer", "trailers", "featurette", "featurettes", "extras",
	"behindthescenes", "behind.the.scenes", "ncop", "menu",
	"预告", "花絮", "片花",
}

func isSampleFile(name string) bool {
	lower := strings.ToLower(filepath.ToSlash(name))
	for _, segment := range strings.Split(lower, "/") {
		for _, marker := range sampleMarkers {
			if strings.Contains(segment, marker) {
				return true
			}
		}
	}
	return false
}
