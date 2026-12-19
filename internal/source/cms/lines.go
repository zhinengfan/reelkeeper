package cms

import (
	"fmt"
	"strings"
)

// Separators defined by the AppleCMS format:
//
//	$   separates an episode name from its address
//	#   separates episodes inside one line
//	$$$ separates lines
const (
	lineSep    = "$$$"
	episodeSep = "#"
	nameURLSep = "$"
)

// Episode is one playable entry inside a line.
type Episode struct {
	Name string // e.g. "第01集"; empty when the CMS omitted it.
	URL  string // Direct m3u8, a parse page, or a magnet link.
}

// Line is one play line ("线路") and its episodes, in CMS order.
type Line struct {
	Name     string
	Episodes []Episode
}

// This fallback is part of persisted playback recovery keys.
const fallbackLineName = "线路%d"

// ParseLines turns vod_play_from / vod_play_url into structured lines.
//
// It never panics on malformed input: missing line names fall back to
// "线路N", empty lines and empty episodes are skipped. It is intentionally
// lenient about delimiters: vod_play_from is split on "$$$"; when no "$$$"
// exists and a comma does, it falls back to commas.
func ParseLines(playFrom, playURL string) []Line {
	groups := strings.Split(playURL, lineSep)
	names := splitLineNames(playFrom)

	lines := make([]Line, 0, len(groups))
	for i, group := range groups {
		episodes := parseEpisodes(group)
		if len(episodes) == 0 {
			continue
		}
		name := ""
		if i < len(names) {
			name = strings.TrimSpace(names[i])
		}
		if name == "" {
			name = fmt.Sprintf(fallbackLineName, i+1)
		}
		lines = append(lines, Line{Name: name, Episodes: episodes})
	}
	return lines
}

// splitLineNames keeps empty entries so that name[i] still belongs to line i
// when playFrom has holes (e.g. "$$$m3u8").
func splitLineNames(playFrom string) []string {
	if strings.TrimSpace(playFrom) == "" {
		return nil
	}
	sep := lineSep
	if !strings.Contains(playFrom, lineSep) && strings.Contains(playFrom, ",") {
		sep = ","
	}
	return strings.Split(playFrom, sep)
}

// parseEpisodes parses one line body such as
// "第01集$https://a/1.m3u8#第02集$https://a/2.m3u8".
func parseEpisodes(group string) []Episode {
	segments := strings.Split(group, episodeSep)
	episodes := make([]Episode, 0, len(segments))
	for _, segment := range segments {
		segment = strings.TrimSpace(segment)
		if segment == "" {
			continue
		}

		var name, address string
		if idx := strings.Index(segment, nameURLSep); idx >= 0 {
			name = strings.TrimSpace(segment[:idx])
			address = strings.TrimSpace(segment[idx+1:])
		} else {
			// No "$": the whole segment is the address, and the name is empty.
			address = segment
		}
		if address == "" {
			continue // "第01集$" with no address is not playable.
		}
		episodes = append(episodes, Episode{Name: name, URL: address})
	}
	return episodes
}

// MaxEpisodes returns the largest episode count among lines. Lines that start
// at a later episode (a common CMS quirk) still contribute their length; the
// caller treats it as "the show has at least this many episodes".
func MaxEpisodes(lines []Line) int {
	max := 0
	for _, line := range lines {
		if len(line.Episodes) > max {
			max = len(line.Episodes)
		}
	}
	return max
}

// EpisodeCandidates returns every raw address that can serve episode ep
// (1-based), in CMS line order. A line with fewer episodes is skipped, so a
// caller can probe until one line yields a live address.
//
// This is what makes a strm that stores only vod+ep resilient: no single line
// is baked in, and playback falls through to the next line when one is dead.
func EpisodeCandidates(lines []Line, ep int) []Episode {
	if ep <= 0 {
		return nil
	}
	candidates := make([]Episode, 0, len(lines))
	seen := make(map[string]struct{}, len(lines))
	for _, line := range lines {
		if ep > len(line.Episodes) {
			continue
		}
		episode := line.Episodes[ep-1]
		if episode.URL == "" {
			continue
		}
		if _, dup := seen[episode.URL]; dup {
			continue
		}
		seen[episode.URL] = struct{}{}
		candidates = append(candidates, episode)
	}
	return candidates
}
