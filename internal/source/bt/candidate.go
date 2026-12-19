package bt

import (
	"regexp"
	"strconv"
	"strings"

	selector "github.com/zhinengfan/reelkeeper/internal/select"
)

// Prowlarr hits are mapped to selector.Candidate rows so the one
// scoring engine decides which torrent to download (selection.bt.yaml). Before
// this, `rk episode fetch --source bt` ranked releases inside package bt with
// bt.Rank (tag hits → seeders → size), which made BT the only source with its
// own idea of "better" and left the ranking untunable without a rebuild.
//
// These keys are the contract between this adapter and
// configs/selection.bt.example.yaml; renaming one is a rule-file break.
const (
	AttrResolution   = "resolution"     // 2160p / 1080p / 720p / 576p / 480p
	AttrSource       = "source"         // REMUX / BluRay / WEB-DL / WEBRip / HDTV / DVDRip / CAM
	AttrCodec        = "codec"          // x265 / x264 / AV1 / XviD
	AttrGroup        = "group"          // release group after the last dash (NTb, CMCT …)
	AttrSizeBytes    = "size_bytes"     // Prowlarr's size estimate, bytes
	AttrSizeGB       = "size_gb"        // same number, GB, for readable size rules
	AttrGBPerEpisode = "gb_per_episode" // size / inferred episode count
	AttrSeeders      = "seeders"        // indexer estimate — see the warning below
	AttrIndexer      = "indexer"        // Prowlarr indexer display name
	AttrEpisodes     = "episodes"       // inferred from the title (S01E01-E16, 全16集 …)
)

// Candidates maps every release to a selector candidate. siteKey is the
// sources.yaml bt[].key, so the error table names the adapter the operator
// configured; the Prowlarr indexer stays visible as attrs.indexer.
//
// trustedTitles are the names already accepted as the same work (--title, the
// registry's name_zh / name_en, operator-confirmed aliases). They only keep a
// four-digit title like "1923" out of the release-year evidence; eligibility
// itself is decided in internal/select.
func Candidates(siteKey string, releases []Release, trustedTitles []string) []selector.Candidate {
	candidates := make([]selector.Candidate, 0, len(releases))
	for _, release := range releases {
		candidates = append(candidates, CandidateFor(siteKey, release, trustedTitles))
	}
	return candidates
}

// CandidateFor maps one release. ID stays 0: a torrent has no source-local
// numeric id before it is added to qBittorrent, and inventing one would break
// the \"index into the input slice\" contract Row.Index relies on.
//
// Year / Seasons / MediaType are the identity evidence (evidence.go): the
// engine eliminates releases that explicitly conflict with the query, and an
// absent value stays "missing evidence" instead of becoming a mismatch.
func CandidateFor(siteKey string, release Release, trustedTitles []string) selector.Candidate {
	return selector.Candidate{
		Site:      strings.TrimSpace(siteKey),
		Title:     strings.TrimSpace(release.Title),
		Year:      ParseReleaseYear(release.Title, trustedTitles),
		Seasons:   SeasonsForTitle(release.Title),
		MediaType: strings.ToLower(strings.TrimSpace(release.MediaType)),
		Attrs:     Attributes(release),
	}
}

// Attributes is the attrs map for one release. A missing dimension is an empty
// string, never a guess: a scoring rule on it adds nothing and a filter rule on
// it fails loudly, which is what the operator wants to see.
func Attributes(release Release) map[string]string {
	episodes := inferEpisodeCount(release.Title)
	sizeGB := float64(release.Size) / float64(gigabyte)
	perEpisode := 0.0
	if episodes > 0 {
		perEpisode = sizeGB / float64(episodes)
	}
	return map[string]string{
		AttrResolution:   resolutionForTitle(release.Title),
		AttrSource:       sourceForTitle(release.Title),
		AttrCodec:        codecForTitle(release.Title),
		AttrGroup:        groupForTitle(release.Title),
		AttrSizeBytes:    strconv.FormatInt(release.Size, 10),
		AttrSizeGB:       formatGB(sizeGB),
		AttrGBPerEpisode: formatGB(perEpisode),
		AttrSeeders:      strconv.Itoa(release.Seeders),
		AttrIndexer:      strings.TrimSpace(release.Indexer),
		AttrEpisodes:     strconv.Itoa(episodes),
	}
}

// formatGB keeps two decimals so YAML rules can compare numbers directly
// ("max: 8" against "3.00").
func formatGB(value float64) string {
	return strconv.FormatFloat(value, 'f', 2, 64)
}

// noiseMarkers are the words Chinese release names use to announce *another*
// copy inside brackets: 附 (attached), 含 (contains), 送 (bonus), 带 (comes
// with), 另 (additionally). "1080P(附4K下载地址)" is a 1080p release that also
// advertises a 4K download; the note's 4k must not become the release's
// resolution.
const noiseMarkers = "附含送带另"

// byteSpan is a half-open byte range of title.
type byteSpan struct{ start, end int }

var (
	reParenAside  = regexp.MustCompile(`[（(]([^（）()]*)[）)]`)
	reSquareAside = regexp.MustCompile(`[\[【]([^\[\]【】]*)[\]】]`)
)

// annotationSpans returns the byte ranges of bracketed asides that advertise a
// different copy of the title. Two shapes qualify:
//
//   - a parenthesis carrying a noise marker anywhere: "(附4K下载地址)";
//   - a square bracket that *opens* with a noise marker: "[含4K修复版]".
//
// A marker in the middle of a square bracket is ordinary text, not an aside:
// "[简繁中字 含特典 1080p]" is a real 1080p release, so only the part after
// the marker would be masked anyway (the marker-to-end rule below), which is
// why the square-bracket shape is narrowed to the opening-marker case.
//
// Masking starts at the marker, not at the bracket: in "(1080P 附4K)" the
// resolution before the marker still belongs to the release.
func annotationSpans(title string) []byteSpan {
	var spans []byteSpan
	for _, loc := range reParenAside.FindAllStringSubmatchIndex(title, -1) {
		spans = appendAnnotationSpan(spans, title, loc, false)
	}
	for _, loc := range reSquareAside.FindAllStringSubmatchIndex(title, -1) {
		spans = appendAnnotationSpan(spans, title, loc, true)
	}
	return spans
}

// appendAnnotationSpan adds the marker-to-content-end span of one bracket
// match. requireOpening rejects square brackets whose text starts before the
// marker (see annotationSpans).
func appendAnnotationSpan(spans []byteSpan, title string, loc []int, requireOpening bool) []byteSpan {
	contentStart, contentEnd := loc[2], loc[3]
	marker := strings.IndexAny(title[contentStart:contentEnd], noiseMarkers)
	if marker < 0 {
		return spans
	}
	if requireOpening && strings.TrimSpace(title[contentStart:contentStart+marker]) != "" {
		return spans
	}
	return append(spans, byteSpan{start: contentStart + marker, end: contentEnd})
}

// insideAnnotation reports whether pos falls inside one of the asides.
func insideAnnotation(pos int, spans []byteSpan) bool {
	for _, s := range spans {
		if pos >= s.start && pos < s.end {
			return true
		}
	}
	return false
}

// Resolution tokens, highest rank first. The boundary groups keep "10800p"
// from being read as 1080p.
var resolutionTokens = []struct {
	re    *regexp.Regexp
	label string
	rank  int
}{
	{regexp.MustCompile(`(?i)(^|[^a-z0-9])(2160p|4k|uhd)([^a-z0-9]|$)`), "2160p", 5},
	{regexp.MustCompile(`(?i)(^|[^a-z0-9])(1080p|1080i)([^a-z0-9]|$)`), "1080p", 4},
	{regexp.MustCompile(`(?i)(^|[^a-z0-9])(720p|720i)([^a-z0-9]|$)`), "720p", 3},
	{regexp.MustCompile(`(?i)(^|[^a-z0-9])(576p|576i)([^a-z0-9]|$)`), "576p", 2},
	{regexp.MustCompile(`(?i)(^|[^a-z0-9])(480p|480i)([^a-z0-9]|$)`), "480p", 1},
}

// resolutionForTitle returns the resolution the release is named after: the
// first one mentioned, not the highest. Standard release naming states the
// resolution once, as the main label; a second mention is an aside
// ("1080P(附4K下载地址)" is a 1080p release that also advertises a 4K
// download). Taking the max turned that aside into the release and gave it the
// 2160p weight, so a 1080p torrent outscored the real 4K one.
//
// Mentions inside an aside are ignored unless the aside is the only clue the
// title gives, so a title never loses its sole resolution.
func resolutionForTitle(title string) string {
	spans := annotationSpans(title)
	best, bestPos, bestRank := "", -1, 0
	fallback, fallbackPos, fallbackRank := "", -1, 0
	for _, token := range resolutionTokens {
		for _, loc := range token.re.FindAllStringSubmatchIndex(title, -1) {
			pos := loc[4] // start of the label, not the boundary byte before it
			if fallbackPos < 0 || pos < fallbackPos || (pos == fallbackPos && token.rank > fallbackRank) {
				fallback, fallbackPos, fallbackRank = token.label, pos, token.rank
			}
			if insideAnnotation(pos, spans) {
				continue
			}
			if bestPos < 0 || pos < bestPos || (pos == bestPos && token.rank > bestRank) {
				best, bestPos, bestRank = token.label, pos, token.rank
			}
		}
	}
	if best != "" {
		return best
	}
	return fallback
}

// Source tokens are ordered: a REMUX is also a BluRay, and the more specific
// label is the one the rules want. "TS"/"CAM" stand for theatre recordings; a
// bare "ts" is deliberately not matched because it collides with the transport
// stream extension in file names.
var sourceTokens = []struct {
	re    *regexp.Regexp
	label string
}{
	{regexp.MustCompile(`(?i)(^|[^a-z0-9])remux([^a-z0-9]|$)`), "REMUX"},
	{regexp.MustCompile(`(?i)(^|[^a-z0-9])(blu-?ray|bdrip|brrip)([^a-z0-9]|$)`), "BluRay"},
	{regexp.MustCompile(`(?i)(^|[^a-z0-9])web[ ._-]?dl([^a-z0-9]|$)`), "WEB-DL"},
	{regexp.MustCompile(`(?i)(^|[^a-z0-9])web[ ._-]?rip([^a-z0-9]|$)`), "WEBRip"},
	{regexp.MustCompile(`(?i)(^|[^a-z0-9])hdtv([^a-z0-9]|$)`), "HDTV"},
	{regexp.MustCompile(`(?i)(^|[^a-z0-9])dvd[ ._-]?rip([^a-z0-9]|$)`), "DVDRip"},
	{regexp.MustCompile(`(?i)(^|[^a-z0-9])(hdcam|cam[ ._-]?rip)([^a-z0-9]|$)`), "CAM"},
}

// sourceForTitle returns the release source label ("" when the title says
// nothing). Matching order is best-first, so "BluRay REMUX" is a REMUX. A
// source named inside an aside describes the *other* copy ("[WEB-DL][附BluRay
// 原盘]" is a WEB-DL release), so asides are skipped; if they are the only
// mention, the best-first order still answers instead of reporting "".
func sourceForTitle(title string) string {
	spans := annotationSpans(title)
	for _, token := range sourceTokens {
		for _, loc := range token.re.FindAllStringSubmatchIndex(title, -1) {
			if !insideAnnotation(loc[3], spans) {
				return token.label
			}
		}
	}
	for _, token := range sourceTokens {
		if token.re.MatchString(title) {
			return token.label
		}
	}
	return ""
}

// codecTokens are the encoder labels worth distinguishing. H.264 and H.265 are
// normalized to the x264/x265 spelling most indexers use.
var codecTokens = []struct {
	re    *regexp.Regexp
	label string
}{
	{regexp.MustCompile(`(?i)(^|[^a-z0-9])(x265|h[ .]?265|hevc)([^a-z0-9]|$)`), "x265"},
	{regexp.MustCompile(`(?i)(^|[^a-z0-9])(x264|h[ .]?264|avc)([^a-z0-9]|$)`), "x264"},
	{regexp.MustCompile(`(?i)(^|[^a-z0-9])av1([^a-z0-9]|$)`), "AV1"},
	{regexp.MustCompile(`(?i)(^|[^a-z0-9])(xvid|divx)([^a-z0-9]|$)`), "XviD"},
}

// codecForTitle returns the encoder label. As with sourceForTitle, a codec
// named inside an aside ("[x264][含x265版本]") belongs to the other copy.
func codecForTitle(title string) string {
	spans := annotationSpans(title)
	for _, token := range codecTokens {
		for _, loc := range token.re.FindAllStringSubmatchIndex(title, -1) {
			if !insideAnnotation(loc[3], spans) {
				return token.label
			}
		}
	}
	for _, token := range codecTokens {
		if token.re.MatchString(title) {
			return token.label
		}
	}
	return ""
}

// reReleaseGroup takes the last dash-separated token, e.g. "-NTb" in
// "某剧.2024.S01.2160p.WEB-DL.H265-NTb".
var reReleaseGroup = regexp.MustCompile(`-([A-Za-z][A-Za-z0-9._]{1,19})\s*(?:\[[^\]]*\])?\s*$`)

// groupStopWords are technical suffixes that look like a release group after the
// last dash: "WEB-DL" ends with "-DL", "DDP5.1" with ".1" (already rejected by
// the leading-letter rule). Treating them as a group would give arbitrary
// bonuses, so they are excluded.
var groupStopWords = map[string]bool{
	"web": true, "webdl": true, "dl": true, "webrip": true, "bluray": true,
	"bdrip": true, "brrip": true, "hdtv": true, "remux": true, "x264": true,
	"x265": true, "h264": true, "h265": true, "hevc": true, "avc": true,
	"aac": true, "ac3": true, "dd": true, "ddp": true, "dts": true,
	"truehd": true, "atmos": true, "hdr": true, "dovi": true, "dv": true,
	"proper": true, "repack": true, "complete": true, "extended": true,
	"chs": true, "cht": true, "eng": true, "multi": true, "10bit": true,
}

// groupForTitle extracts the release group, or "" when the last token is a
// technical suffix. It is a preference signal, not a fact: a wrong guess only
// shifts a score by the group weight.
func groupForTitle(title string) string {
	groups := reReleaseGroup.FindStringSubmatch(title)
	if groups == nil {
		return ""
	}
	group := groups[1]
	if groupStopWords[strings.ToLower(group)] {
		return ""
	}
	return group
}
