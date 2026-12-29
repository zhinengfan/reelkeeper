// Package pack identifies and allocates episodes without contacting a downloader.
package pack

import (
	"errors"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/zhinengfan/reelkeeper/internal/source/bt"
)

type File = bt.ManifestFile

// Identify assumes the release already matched the trusted work and season.
// Only a basename may identify episodes. A parent may establish the season.
func Identify(season int, files []File) (byEpisode map[int]File, rejected map[int]string, err error) {
	if season <= 0 {
		return nil, nil, errors.New("pack: missing season")
	}
	if _, err := bt.ValidateManifest(files); err != nil {
		return nil, nil, err
	}
	byEpisode, rejected = map[int]File{}, map[int]string{}
	reject := func(ep int, why string) {
		if ep > 0 && (rejected[ep] == "" || why < rejected[ep]) {
			rejected[ep] = why
		}
	}
	candidates := map[int][]File{}

	type numbered struct {
		episode int
		file    File
	}
	groups := map[string][]numbered{}
	for _, f := range files {
		if !bt.IsVideoPath(f.Name) {
			continue
		}
		dir, name := path.Split(f.Name)
		base := strings.TrimSuffix(name, path.Ext(name))
		first, last, reason := episodes(base)
		if first <= 0 {
			continue
		}
		s, ok := bt.PackSeason(f.Name)
		switch {
		case bt.IsSamplePath(f.Name) || extra.MatchString(f.Name):
			reason = "sample_or_extra"
		case !ok || s != 0 && s != season:
			reason = "season_mismatch"
		case s == 0 && reason == "":
			reason = "missing_season"
		}
		if reason != "" {
			for n := first; n <= last; n++ {
				reject(n, reason)
			}
			continue
		}
		if own, _ := bt.PackSeason(base); own != 0 {
			candidates[first] = append(candidates[first], f)
		} else {
			groups[dir] = append(groups[dir], numbered{first, f})
		}
	}

	// A later season's 13..24 might be absolute numbering. Without a season
	// on each file, require an uninterrupted 1..N run within that directory.
	for _, group := range groups {
		seen := map[int]bool{}
		highest := 0
		for _, item := range group {
			seen[item.episode] = true
			highest = max(highest, item.episode)
		}
		for _, item := range group {
			if len(seen) != len(group) || season > 1 && highest != len(group) {
				reject(item.episode, "ambiguous_numbering")
			} else {
				candidates[item.episode] = append(candidates[item.episode], item.file)
			}
		}
	}
	for ep, versions := range candidates {
		if len(versions) != 1 {
			rejected[ep] = "duplicate_episode"
			continue
		}
		byEpisode[ep] = versions[0]
		delete(rejected, ep)
	}
	return byEpisode, rejected, nil
}

const (
	episodeTag    = `(?:s\d{1,2}[ ._-]*ep?|ep?|\d{1,2}x)[ ._-]?`
	episodeNumber = `(\d{1,3})(?:v\d+)?(?:\s*集)?`
	episodeJoin   = `(?:[ ._\p{Pd}−~至到和与及+&、,]+|[ ._]+(?:to|and)[ ._]+|ep?[ ._-]?)`
	endpoint      = `(?:` + episodeTag + `|第\s*)?` + episodeNumber
	bitDepth      = `(?:8|10|12)[ ._\p{Pd}]?bits?`
	resolution    = `(?:360|480|540|576|720|900|1080|1440|2160|4320)[ip]|[248]k`
	frameRate     = `(?:[1-9]\d{0,2}|23\.976|29\.97|59\.94)[ ._-]?(?:fps|hz)`
)

var (
	qualityTag = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:` + bitDepth + `|` + resolution + `|` + frameRate + `)(?:[^a-z0-9]|$)`)
	hanEpisode = regexp.MustCompile(`[零〇一二两三四五六七八九十百]+\s*集`)

	extra  = regexp.MustCompile(`(?i)样片|特典|幕后|(?:^|[^a-z0-9])(?:extra|bonus|teaser|preview|nced)(?:[^a-z0-9]|$)`)
	joined = regexp.MustCompile(`(?i)(?:(?:^|[^a-z0-9])` + episodeTag + `|第\s*|^)` + episodeNumber + `(?:` + episodeJoin + endpoint + `)+(?:[^0-9]|$)`)
	named  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])` + episodeTag + `(\d{1,3})(?:v\d+)?|第\s*(\d{1,3})\s*集`)
	bare   = regexp.MustCompile(`^(\d{1,3})(?:$|[ ._（(-])`)
	alnum  = regexp.MustCompile(`^[\p{Latin}\p{Nd}]`)
	split  = regexp.MustCompile(`(?i)(?:^|[^a-z])(?:part|pt|cd|disc|disk)[ ._-]*(?:\d+|[ab])(?:[^a-z0-9]|$)|(?:^|[^\p{Han}]|集)[上中下](?:篇|部|半|段|集)?(?:[^\p{Han}]|$)|[\d ._-][ab]$`)
)

func episodes(base string) (first, last int, reason string) {
	base = bt.ExpandEpisodeNumbers(base)
	// Fold fullwidth ASCII and spaces only when checking for multiple episodes.
	label := strings.Map(func(r rune) rune {
		if '！' <= r && r <= '～' {
			return r - '！' + '!'
		}
		if unicode.IsSpace(r) {
			return ' '
		}
		return r
	}, base)
	label = qualityTag.ReplaceAllString(label, " quality ")
	if pair := joined.FindStringSubmatch(label); pair != nil {
		a, _ := strconv.Atoi(pair[1])
		b, _ := strconv.Atoi(pair[2])
		return min(a, b), max(a, b), "multi_episode_file"
	}
	if number := bare.FindStringSubmatch(base); number != nil {
		n, _ := strconv.Atoi(number[1])
		if base == number[1] {
			return n, n, ""
		}
		if split.MatchString(base) {
			return n, n, "split_episode"
		}
	}
	for _, m := range named.FindAllStringSubmatchIndex(base, -1) {
		i := 2
		if m[i] < 0 {
			i = 4
		}
		n, _ := strconv.Atoi(base[m[i]:m[i+1]])
		if first != 0 {
			return min(first, n), max(first, n), "multi_episode_file"
		}
		first, last = n, n
		if alnum.MatchString(base[m[1]:]) || hanEpisode.MatchString(label) {
			reason = "ambiguous_numbering"
		}
	}
	if bt.HasEpisodeRange(label) || bt.ReleaseEpisodeCount(label) > 1 {
		reason = "multi_episode_file"
	} else if split.MatchString(base) {
		reason = "split_episode"
	}
	return
}

// DeliveryMatches allows a client manifest to supply a missing number, never
// to override a conflicting episode, split file, extra or range.
func DeliveryMatches(name string, season, episode int, explicit bool) bool {
	if !bt.IsVideoPath(name) || bt.IsSamplePath(name) || extra.MatchString(name) || season <= 0 || episode <= 0 {
		return false
	}
	s, ok := bt.PackSeason(name)
	if !ok || s != 0 && s != season {
		return false
	}
	base := strings.TrimSuffix(path.Base(name), path.Ext(name))
	first, last, reason := episodes(base)
	if reason != "" || first != last || first != 0 && first != episode {
		return false
	}
	if explicit {
		return true
	}
	own, ok := bt.PackSeason(base)
	return ok && own == season && first == episode
}
