package play

// aggregate the enabled CMS sites at playback time. A strm written by `rk auto`
// / `rk episode backfill` no longer names one site and one vod_id; it names the
// work (TMDB id + media type) and the episode coordinate. This file turns that
// coordinate into candidate play lines: search every enabled site → which entry
// is the work? → which entry is the episode? → candidate play lines. Each step
// is deliberately narrow and each rejection is reported. There is no "first
// result wins" path: the work decision goes through internal/select (the same
// rules `rk auto` uses), and the episode decision is made from the numbers the
// CMS episode names declare (internal/source/cms.ParseEpisodeName), never from
// an array position shared with another site.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	selector "github.com/zhinengfan/reelkeeper/internal/select"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

// WorkRef is the stable work identity a /hls?tmdb= request names. It is
// resolved from the registry at request time, because the registry is where
// "which show is TMDB 1234" is decided (matching, corrections, aliases).
type WorkRef struct {
	TMDBID    int64
	MediaType string // "tv" or "movie"
	NameZH    string
	NameEN    string
	Year      int
	Origin    string // country code, e.g. KR
}

// Names returns the search keywords in preference order: the Chinese title
// first (CMS sites are Chinese), then the English/original one. Duplicates and
// blanks are dropped.
func (w *WorkRef) Names() []string {
	names := make([]string, 0, 2)
	seen := make(map[string]struct{}, 2)
	for _, candidate := range []string{w.NameZH, w.NameEN} {
		name := strings.TrimSpace(candidate)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		names = append(names, name)
	}
	return names
}

// EpisodeAirDateLookup resolves the broadcast date the registry persisted for
// one episode. *store.Store.EpisodeAirDate is the production
// implementation; it returns "" for "unknown" (no row, NULL column, refresh not
// reached yet) and an error only when the registry cannot be read.
type EpisodeAirDateLookup func(ctx context.Context, tmdbID int64, season, episode int) (string, error)

// TitleLookup resolves a stable work identity from the registry. The
// implementation maps "no such row" onto ErrTitleNotFound (404) and any other
// failure onto ErrRegistryUnavailable (503), which is the difference between
// "clicked a title the library does not have" and "this process cannot read the
// registry at all".
type TitleLookup func(ctx context.Context, tmdbID int64) (*WorkRef, error)

// SelectionSink is an optional extension of EventSink (a manual to-do list for
// playback failures).
//
// The stable entry reports every successful selection to a sink that
// implements it, so operator-facing state can converge: a pending playback item
// for the same title or site is closed by evidence that playback works again.
// The call sits on the request path, so an implementation must only hand the
// record to its own bounded worker. A sink that does not implement it (tests, the
// log-only default) keeps the pre-behaviour, and success still writes no event.
type SelectionSink interface {
	PlaybackSucceeded(record SelectionRecord)
}

// SelectionRecord is the minimal identity **plus the evidence** of a successful
// playback: enough to name the scopes a pending item may use, and nothing that
// needs redaction (no URL, no upstream token, no signed query).
//
// Evidence is part of the contract: a playlist that parsed and was
// proxied proves only that the site answered 200. Converging an operator to-do
// needs the bytes to be media, so Sampled/Verified say whether the first segment
// was fetched and whether it was a recognized media container. A caller that only
// knows "the playlist parsed" leaves both false and nothing is converged.
type SelectionRecord struct {
	Entry     string
	RequestID string
	// TMDBID names the work; the only producer (the stable entry) always sets it.
	TMDBID    int64
	MediaType string
	Season    int
	Episode   int
	Site      string
	VodID     int64
	Line      string
	// Endpoint is the credential-free id of the CMS endpoint that served the line
	// (cms.EndpointToken). It is the mirror/line identity a site item is scoped by.
	Endpoint string
	// LineAmbiguous is true when this vod's current detail carries more than one
	// line with this name (the same folding rule as the recovery key). Such a name
	// is not an identity, so the site item must stay pending even when the served
	// line sampled cleanly — the healthy duplicate may be the one that played
	//.
	LineAmbiguous bool
	// Sampled / Verified describe a first segment fetched **by this request**.
	//
	// A cache hit re-fetches the playlist but reuses the measurements of the
	// request that filled the cache, so its sample may predate the operator item it
	// would close. The cache-hit path therefore reports both as false; only a fresh
	// sample is recovery evidence.
	Sampled  bool
	Verified bool
}

// Recovers reports whether this record is evidence strong enough to close an
// operator to-do: the first segment arrived *and* its bytes are media.
//
// A measured-but-unverified sample is a ciphertext body or an unrecognized
// container: the network worked, the content is still unproven, so it must not
// close a "this site serves junk" item.
func (r SelectionRecord) Recovers() bool { return r.Sampled && r.Verified }

// EventSink records one structured playback failure in the event stream. It is
// the narrow shape store.Store already has (AppendEvent), so `rk serve` passes
// the lazily opened registry handle (cmd/rk/playback.go) and tests use a slice.
//
// A nil sink is valid: the handler then writes the same structured record to
// its log only, and says so.
type EventSink interface {
	AppendEvent(ctx context.Context, topic string, payload any) error
}

// siteFailure is one site's reason for contributing nothing. Stage names the
// step that failed so an agent can tell "this site has no such show" apart from
// "this site timed out" without reading prose.
type siteFailure struct {
	Site  string `json:"site"`
	Stage string `json:"stage"` // search | match | locate | probe | sample | select
	Class string `json:"class"` // see the failure class constants
	// Endpoint identifies the CMS endpoint when known, including the endpoint
	// that supplied a media line. Kind is a CMS API error kind or a media HTTP
	// attribution such as media_forbidden; Status is set for media HTTP failures.
	Endpoint string `json:"endpoint,omitempty"`
	Kind     string `json:"kind,omitempty"`
	Status   int    `json:"status,omitempty"`
	// VodID and Line name the *line* this failure was pinned to, when it came from
	// measuring one candidate. The stable entry leaves the top-level site/vod empty
	// and reports per-line facts here, so a consumer that wants to re-check that
	// line (playback to-do) reads these instead of parsing Detail.
	VodID int64  `json:"vod_id,omitempty"`
	Line  string `json:"line,omitempty"`
	// LineAmbiguous marks a failure whose line name is not unique inside the vod's
	// detail, so the site/line identity cannot be reproduced later. A consumer must
	// not turn it into an operator item.
	LineAmbiguous bool   `json:"line_ambiguous,omitempty"`
	Detail        string `json:"detail,omitempty"` // already redacted
}

// candidateLine is one resolvable play line for the requested episode.
type candidateLine struct {
	Site        string
	VodID       int64
	VodName     string
	CMSCacheHit bool
	// The search evidence used to match the source, checked again on a sibling.
	VodYear     int
	VodArea     string
	SearchTitle string
	LineName    string
	EpisodeName string
	// Episode is the resolved numeric coordinate. It keeps explicit-m3u8
	// pairing independent of how different CMS lines spell the same episode.
	Episode int
	URL     string
	// Evidence says why this entry is the requested episode: "name:第09集",
	// "sxxexx:S01E09", "position:9", "movie:正片", or "movie:single".
	Evidence string
	// Score and Reasons come from the work selection, so the log can explain
	// why this site's entry was accepted.
	Score   int
	Reasons string
	// Endpoint is the CMS endpoint that produced this line. The line is fetched
	// (playlist, segments, keys) with that endpoint's Referer and query
	// parameters, because a mirror usually requires its own domain and may not
	// accept the primary's.
	Endpoint cms.Endpoint
	// MirrorOf identifies the endpoint whose locator authorized this line.
	MirrorOf cms.Endpoint
	// LineAmbiguous is true when this vod's detail carries more than one line with
	// this name (compared the same way the recovery key folds names). Such a line
	// cannot be identified from the outside: "线路 主线" may mean the healthy one or
	// the broken one, so an operator item must not be created for it and a re-check
	// must not pick either.
	LineAmbiguous bool
}

// Failures stages and classes. They are the machine-readable half of the
// play.failed event and of the structured log line.
const (
	failStageLookup = "lookup"
	failStageDetail = "detail"
	failStageSearch = "search"
	failStageMatch  = "match"
	failStageLocate = "locate"
	failStageProbe  = "probe"
	failStageSample = "sample"
	failStageSelect = "select"

	failClassRegistryUnavailable = "registry_unavailable"
	failClassTitleNotFound       = "title_not_found"
	failClassMediaTypeMismatch   = "media_type_mismatch"
	failClassNoSites             = "no_sites"
	failClassNoCandidates        = "no_candidates"
	failClassAllFiltered         = "all_filtered"
	failClassAmbiguous           = "ambiguous"
	failClassSearchError         = "search_error"
	failClassTimeout             = "timeout"
	failClassCanceled            = "canceled"
	// failClassEndpointCooling means the CMS adapter refused before any request:
	// every eligible endpoint is still cooling down, or the only recovering one
	// is already probed by another request. It is a fast, attributable failure,
	// not a search error by the site.
	failClassEndpointCooling = "endpoint_cooling"
	// failClassIDSpaceUnconfirmed means the site has no endpoint declared to
	// share its vod_id space, so a locator/ID operation is impossible. It is a
	// configuration fact (no play.failed event, like the other config classes).
	failClassIDSpaceUnconfirmed = "id_space_unconfirmed"
	failClassNoEpisode          = "no_episode"
	// failClassSeasonConflict means one line mixes entries that declare different
	// seasons. A single line must not silently serve another season's entry just
	// because one unlabeled name happens to match the requested number.
	failClassSeasonConflict   = "season_conflict"
	failClassRangeEpisode     = "range_episode"
	failClassUnlabeledMixed   = "unlabeled_mixed"
	failClassDuplicateEpisode = "duplicate_episode"
	// failClassDateUnmapped means the line answers in air dates (20250105 /
	// 第20250105期) and the target episode's own air date is unknown. Playing a
	// date line by array position is how the newest episode played for S01E01.
	failClassDateUnmapped = "date_unmapped"
	// failClassMixedLabels means one line mixes entries whose coordinate can be
	// read with entries whose name declares none ("特别篇", one unexplained
	// name). The target may be the unlabeled entry, but that cannot be proven.
	failClassMixedLabels = "mixed_labels"
	// failClassUnprovenPosition means the line carries no coordinate at all *and*
	// declares no ordering, so its array position is a guess rather than an
	// episode number.
	failClassUnprovenPosition = "unproven_position"
	// failClassCoordinateConflict means an entry's own number and date point at
	// different episodes (E449.151010 where the target is E452/2015-10-10, or a
	// number match whose declared date is another broadcast). refuses instead
	// of letting one coordinate silently override the other.
	failClassCoordinateConflict = "coordinate_conflict"
	// failClassDuplicateDate means two entries of one line declare the target's
	// air date, so which URL is that broadcast cannot be proven.
	failClassDuplicateDate  = "duplicate_date"
	failClassAmbiguousMovie = "ambiguous_movie_entry"
	failClassBadManifest    = "bad_manifest"
	failClassHTMLResponse   = "html_response"
	failClassHTTPError      = "http_error"
	failClassSampleFailed   = "sample_failed"
	// failClassNotMedia means the body arrived but is unmistakably something else
	// (an image, a document, markup). The CDN's Content-Type is not evidence; the
	// bytes are (internal/play/media.go, field case 9ef09dc: a playlist whose
	// segments announced video/mp2t and were JPEG).
	failClassNotMedia = "not_media"
	// failClassMediaUnverified means the first segment arrived but matched no known
	// media container, so it is not reported as measured. It is not a failure: the
	// line stays playable and the segment proxy judges the body it actually serves.
	failClassMediaUnverified = "media_unverified"
	// failClassKeyFailed means the AES-128 key of the selected line could not be
	// fetched or was not a usable key. The key host is an upstream dependency of the
	// line, so this is the line's failure, recorded with a stable class and without
	// the key URL or the key bytes.
	failClassKeyFailed = "key_failed"
	// failClassDecryptFailed means the key answered but the ciphertext did not
	// decrypt: a stale or mismatched segment (old strm, wrong key). Also recorded
	// against the line, with a stable class.
	failClassDecryptFailed  = "decrypt_failed"
	failClassNoPlayableLine = "no_playable_line"
	// failClassNotSelected marks a candidate that was usable but lost the ranking.
	// It is diagnostic only (a successful request records it in the log), never a
	// reason a request failed.
	failClassNotSelected = "not_selected"
	// failClassSelectionRulesInvalid means selection.cms.yaml could not be loaded.
	// `rk serve` keeps running (/seg.ts survives a rules-file typo) and only the
	// stable /hls?tmdb= entry is unavailable, with this class.
	failClassSelectionRulesInvalid = "selection_rules_invalid"
)

// aggregate searches every enabled site for work and returns the play lines
// that can serve (season, episode).
//
// One request is bounded by s.Playback.Budget for the whole attempt; this
// function only bounds its own work by ctx and Playback.CMSConcurrency. A site
// that fails, times out or is ambiguous never hides the other sites' lines: its
// reason is returned in failures instead.
func (s *Server) aggregate(ctx context.Context, startup startupTarget) ([]candidateLine, []siteFailure) {
	sites := append([]cms.Config(nil), s.Sites...)
	if len(sites) == 0 {
		return nil, []siteFailure{{Site: "*", Stage: failStageSearch, Class: failClassNoSites,
			Detail: "no live CMS sites in sources.yaml"}}
	}
	sortSites(sites)

	type result struct {
		site     string
		lines    []candidateLine
		failures []siteFailure
	}

	concurrency := s.playbackRules().CMSConcurrency
	if concurrency <= 0 {
		concurrency = 1
	}
	if concurrency > len(sites) {
		concurrency = len(sites)
	}

	results := make(chan result, len(sites))
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for _, cfg := range sites {
		wg.Add(1)
		go func(cfg cms.Config) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results <- result{site: cfg.Key, failures: []siteFailure{{Site: cfg.Key,
					Stage: failStageSearch, Class: failClassCanceled, Detail: "playback request canceled"}}}
				return
			}
			lines, failures := s.aggregateSite(ctx, cfg, startup)
			results <- result{site: cfg.Key, lines: lines, failures: failures}
		}(cfg)
	}
	go func() {
		wg.Wait()
		close(results)
	}()

	var lines []candidateLine
	var failures []siteFailure
	for {
		select {
		case <-ctx.Done():
			// The request is over (budget or client gone). Keep what finished;
			// report the abandonment instead of pretending these sites passed.
			failures = append(failures, siteFailure{Site: "*", Stage: failStageSearch,
				Class: classifyContext(ctx), Detail: "aggregation stopped: request budget or client cancellation"})
			return dedupeLines(lines), failures
		case res, ok := <-results:
			if !ok {
				return dedupeLines(lines), failures
			}
			lines = append(lines, res.lines...)
			failures = append(failures, res.failures...)
		}
	}
}

// dedupeLines drops duplicate URLs (two lines of one site often point at the
// same playlist) while keeping the first, already sorted, candidate.
func dedupeLines(lines []candidateLine) []candidateLine {
	out := make([]candidateLine, 0, len(lines))
	seen := make(map[string]struct{}, len(lines))
	for _, line := range lines {
		if _, dup := seen[line.URL]; dup {
			continue
		}
		seen[line.URL] = struct{}{}
		out = append(out, line)
	}
	return out
}

// aggregateSite runs search → work match → episode locate against one site.
func (s *Server) aggregateSite(ctx context.Context, cfg cms.Config, startup startupTarget) ([]candidateLine, []siteFailure) {
	work, target := &startup.work, startup.episode
	queries := searchQueries(work, target)
	var notFound []siteFailure

	for _, query := range queries {
		if err := ctx.Err(); err != nil {
			return nil, []siteFailure{{Site: cfg.Key, Stage: failStageSearch, Class: classifyContext(ctx),
				Detail: "request canceled before the site answered"}}
		}
		// SearchTitles, not Search: the stable entry only needs a per-request
		// line, never a persisted locator, so a mirror without a confirmed
		// vod_id space may still answer. See cms.SearchTitles' isolation
		// contract.
		items, err := s.searchStartup(ctx, cfg, startup, query.Title)
		if err != nil {
			endpoint, kind := cmsFailureFacts(err)
			return nil, []siteFailure{{Site: cfg.Key, Stage: failStageSearch, Class: classifySearchError(err, ctx),
				Endpoint: endpoint, Kind: kind, Detail: rklog.Redact(err.Error())}}
		}
		pool, poolItems, rejected := buildPool(cfg.Key, work, items)
		if len(pool) == 0 {
			class := failClassNoCandidates
			detail := fmt.Sprintf("no candidates for %q", query.Title)
			if len(rejected) > 0 {
				class = failClassAllFiltered
				detail = fmt.Sprintf("all candidates for %q rejected (%d): %s", query.Title, len(rejected), strings.Join(rejected, "; "))
			}
			notFound = append(notFound, siteFailure{Site: cfg.Key, Stage: failStageMatch, Class: class, Detail: detail})
			continue
		}

		decision, selErr := selector.Pick(pool, query, s.selectionRules())
		if selErr != nil {
			// A per-site Pick is intentional: two same-title entries inside one
			// site are two different works, and the operator must disambiguate
			// (year / site_bonus) rather than have playback guess. Cross-site
			// duplicates never meet here, so mirrors do not look ambiguous.
			notFound = append(notFound, siteFailure{Site: cfg.Key, Stage: failStageMatch,
				Class: classifySelectionError(selErr), Detail: rklog.Redact(selErr.Error())})
			continue
		}

		// decision.Index is an index into the *filtered* pool, not into items:
		// buildPool drops media-type mismatches. Indexing items directly is how a
		// filtered-out movie entry could be played for a tv request. poolItems
		// carries the mapping explicitly.
		item := items[poolItems[decision.Index]]
		lines, failures := locateEpisode(cfg.Key, &item, work, target, s.playbackRules().PositionalOrDefault())
		for i := range lines {
			lines[i].Score = decision.Score
			lines[i].Reasons = decision.ReasonText()
			lines[i].VodYear = parseCMSYear(item.VodYear)
			lines[i].VodArea = item.VodArea
			lines[i].SearchTitle = query.Title
		}
		if len(lines) == 0 {
			// The work matched but this entry does not carry the episode. Another
			// keyword (the English/original name) may match a different entry of
			// the same site, so keep looking instead of abandoning the site.
			notFound = append(notFound, failures...)
			continue
		}
		return lines, append(notFound, failures...)
	}
	return nil, notFound
}

// searchQueries builds the keyword/query pairs tried against one site.
//
// Season 1 (and movies) search the work's own names. Season N>1 searches
// season-specific spellings only: a bare name would resolve to the season-less
// entry, and playing that as season N is exactly the cross-season mix-up
// this search exists to prevent. When no season-specific entry exists the request fails loudly instead.
//
// The year evidence comes from the request's own target:
// when the registry has this episode's broadcast date, its year is what the CMS
// entry's vod_year must match — a long-running show premiered in 2015 whose
// current season airs in 2024 is accepted on that fact, and a same-name remake is
// refused. Without a persisted date only the premiere year is known, and the
// engine then treats a later year as a conflict rather than guessing.
func searchQueries(work *WorkRef, target cms.EpisodeTarget) []selector.Query {
	area := selector.AreaForOrigin(work.Origin)
	season := target.Season
	targetYears := targetYearsOfAirDate(target.AirDate)
	base := selector.Query{Year: work.Year, Area: area, TargetYears: targetYears}
	queries := make([]selector.Query, 0, 4)
	names := work.Names()
	if len(names) == 0 {
		return queries
	}
	if work.MediaType == "movie" || season <= 1 {
		for _, name := range names {
			query := base
			query.Title = name
			queries = append(queries, query)
		}
		return queries
	}
	numerals := []string{strconv.Itoa(season), chineseSeason(season)}
	for _, name := range names {
		seen := make(map[string]struct{}, 4)
		for _, numeral := range numerals {
			for _, suffix := range []string{" 第" + numeral + "季", " Season " + strconv.Itoa(season), " S" + pad2(season)} {
				title := name + suffix
				if _, dup := seen[title]; dup {
					continue
				}
				seen[title] = struct{}{}
				query := base
				query.Title = title
				queries = append(queries, query)
			}
		}
	}
	return queries
}

// SeasonSearchTitles gives the source finder the same season-specific
// spellings that stable playback will try for a series.
func SeasonSearchTitles(name string, season int) []string {
	queries := searchQueries(&WorkRef{NameZH: name, MediaType: "tv"}, cms.EpisodeTarget{Season: season})
	titles := make([]string, len(queries))
	for i, q := range queries {
		titles[i] = q.Title
	}
	return titles
}

// targetYearsOfAirDate turns the request's broadcast date into the one year that
// is evidence for this request. It normalizes through cms.NormalizeAirDate — the
// same parser the date-coordinate locator uses — so a malformed date is rejected
// instead of contributing a bogus year from its first four characters. Unknown or
// invalid yields nil: no period evidence, and the engine falls back to the
// premiere year instead of inventing one.
func targetYearsOfAirDate(airDate string) []int {
	normalized, ok := cms.NormalizeAirDate(airDate)
	if !ok || len(normalized) < 4 {
		return nil
	}
	year, err := strconv.Atoi(normalized[:4])
	if err != nil || year < 1900 || year > 2200 {
		return nil
	}
	return []int{year}
}

// chineseSeason renders 1..20 as a Chinese numeral, which many CMS titles use
// ("黑暗荣耀 第二季"). Beyond that the Arabic form is the only sane spelling.
func chineseSeason(season int) string {
	digits := []rune("零一二三四五六七八九")
	switch {
	case season <= 0:
		return ""
	case season < 10:
		return string(digits[season])
	case season == 10:
		return "十"
	case season < 20:
		return "十" + string(digits[season-10])
	case season == 20:
		return "二十"
	default:
		return strconv.Itoa(season)
	}
}

func pad2(value int) string {
	if value < 10 {
		return "0" + strconv.Itoa(value)
	}
	return strconv.Itoa(value)
}

// buildPool converts one site's search result into selection candidates,
// dropping entries whose category proves a different media type.
//
// The media-type check only rejects a *confident* mismatch (a 电影 (movie)
// category for a tv request, a 剧 (drama) category for a movie request). An
// unknown category is not evidence, so it stays in the pool: guessing from "no
// signal" is how the wrong show used to win.
func buildPool(site string, work *WorkRef, items []cms.Item) ([]selector.Candidate, []int, []string) {
	pool := make([]selector.Candidate, 0, len(items))
	poolItems := make([]int, 0, len(items))
	var rejected []string
	for i, item := range items {
		if reason := mediaTypeConflict(work.MediaType, item.VodClass); reason != "" {
			rejected = append(rejected, fmt.Sprintf("vod=%d %s: %s", item.VodID, item.VodName, reason))
			continue
		}
		poolItems = append(poolItems, i)
		pool = append(pool, selector.Candidate{
			Site:    site,
			ID:      item.VodID,
			Title:   item.VodName,
			Year:    parseCMSYear(item.VodYear),
			Area:    item.VodArea,
			Class:   item.VodClass,
			Actor:   item.VodActor,
			Remarks: item.VodRemarks,
		})
	}
	return pool, poolItems, rejected
}

// mediaTypeConflict reports a category that proves the entry is another media
// type. Empty means "no evidence either way".
func mediaTypeConflict(mediaType, class string) string {
	normalized := selector.Normalize(class)
	if normalized == "" {
		return ""
	}
	switch mediaType {
	case "movie":
		// Only a category that cannot be a movie counts. 动漫 (animation) is left
		// alone on purpose: an animated film is both, and rejecting it would be guessing.
		for _, marker := range []string{"剧", "综艺"} {
			if strings.Contains(normalized, marker) {
				return "category " + mediaTypeLabel(class) + ", expected movie"
			}
		}
	case "tv":
		for _, marker := range []string{"电影", "影片"} {
			if strings.Contains(normalized, marker) {
				return "category " + mediaTypeLabel(class) + ", expected series"
			}
		}
	}
	return ""
}

func mediaTypeLabel(class string) string {
	class = strings.TrimSpace(class)
	if class == "" {
		return "unknown"
	}
	return class
}

// parseCMSYear reads the four-digit year out of the CMS field, which is
// sometimes "2022", sometimes "2022-01-01", sometimes empty.
func parseCMSYear(raw string) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	digits := make([]rune, 0, 4)
	for _, r := range raw {
		if r >= '0' && r <= '9' {
			digits = append(digits, r)
			if len(digits) == 4 {
				break
			}
			continue
		}
		if len(digits) > 0 {
			break
		}
	}
	if len(digits) != 4 {
		return 0
	}
	year, err := strconv.Atoi(string(digits))
	if err != nil || year < 1900 {
		return 0
	}
	return year
}

// episodeTarget is the coordinate without an air date.
func episodeTarget(season, ep int) cms.EpisodeTarget {
	return cms.EpisodeTarget{Season: season, Episode: ep}
}

// resolveEpisodeTarget completes the coordinate with the episode's persisted
// broadcast date.
//
// The date comes from the registry only: `episode.air_date` is written by the
// metadata refresh (`rk episode dates`, and `rk auto`'s own refresh step), so a
// playback request never calls TMDB and never turns a slow network into a slow
// playback. A missing date is not an error — it is the "unknown" state the locator
// reports as date_unmapped — and a read failure is logged once and treated the
// same way, because guessing is exactly what this project refuses to do.
//
// Movies do not use episode coordinates.
func (s *Server) resolveEpisodeTarget(ctx context.Context, work *WorkRef, season, ep int) cms.EpisodeTarget {
	target := episodeTarget(season, ep)
	if s.EpisodeAirDate == nil || work == nil || work.TMDBID <= 0 || !strings.EqualFold(work.MediaType, "tv") {
		return target
	}
	airDate, err := s.EpisodeAirDate(ctx, work.TMDBID, season, ep)
	if err != nil {
		s.logger().Warn("playback.air_date_lookup_failed", map[string]any{
			"tmdb_id": work.TMDBID,
			"season":  season,
			"episode": ep,
			"error":   rklog.Redact(err.Error()),
			"detail":  "treating the target as undated; date lines will fail explicitly",
		})
		return target
	}
	target.AirDate = strings.TrimSpace(airDate)
	if target.AirDate != "" {
		if normalized, ok := cms.NormalizeAirDate(target.AirDate); ok {
			target.AirDate = normalized
		} else {
			s.logger().Warn("playback.air_date_invalid", map[string]any{
				"tmdb_id":  work.TMDBID,
				"season":   season,
				"episode":  ep,
				"air_date": target.AirDate,
				"detail":   "treating the target as undated",
			})
			target.AirDate = ""
		}
	}
	return target
}

// locateEpisode maps one target coordinate onto the entries of every line.
//
// Rules, in order (each is testable and reported as Evidence or a failure):
//  1. episode names that declare SxxExx / 第N集 / EPn / bare N are authoritative;
//     a declared season that differs from the request skips the line;
//  2. two entries declaring the same number in one line is a conflict: the line
//     is skipped rather than picking one;
//  3. a declared range (第01-16集, 全16集) is never treated as episode N;
//  4. a date is a coordinate of its own: it maps to (season, episode) only when
//     the target's air date is known, never to a position;
//  5. array position is used only when the line declares an ordering contract
//     (cms.OrderContract: a label span or a declared total next to unnamed
//     entries) and playback.positional_fallback is on (default on).
func locateEpisode(site string, item *cms.Item, work *WorkRef, target cms.EpisodeTarget, positional bool) ([]candidateLine, []siteFailure) {
	if work.MediaType == "movie" {
		return locateMovie(site, item)
	}
	lines := cms.ParseLines(item.PlayFrom, item.PlayURL)
	if len(lines) == 0 {
		return nil, []siteFailure{{Site: site, Stage: failStageLocate, Class: failClassNoEpisode,
			Detail: fmt.Sprintf("vod=%d has no parseable playback lines", item.VodID)}}
	}

	// Two lines may carry the same name. The name is the only identity a failure
	// payload can carry, so a duplicated name is not an identity at all: every
	// candidate of such a name is marked ambiguous.
	lineNameCounts := make(map[string]int, len(lines))
	for _, line := range lines {
		lineNameCounts[foldLineName(line.Name)]++
	}
	var out []candidateLine
	var failures []siteFailure
	for _, line := range lines {
		entry, evidence, failure := locateInLine(line, target, positional)
		if failure != "" {
			failures = append(failures, siteFailure{Site: site, Stage: failStageLocate, Class: failure,
				Detail: fmt.Sprintf("vod=%d %s", item.VodID, line.Name)})
			continue
		}
		out = append(out, candidateLine{
			Site:          site,
			VodID:         item.VodID,
			VodName:       item.VodName,
			CMSCacheHit:   item.FromCache,
			LineName:      line.Name,
			EpisodeName:   entry.Name,
			Episode:       target.Episode,
			URL:           entry.URL,
			Evidence:      evidence,
			Endpoint:      item.Endpoint,
			LineAmbiguous: lineNameCounts[foldLineName(line.Name)] > 1,
		})
	}
	if len(out) == 0 && len(failures) == 0 {
		failures = append(failures, siteFailure{Site: site, Stage: failStageLocate, Class: failClassNoEpisode,
			Detail: fmt.Sprintf("vod=%d has no line with episode %d", item.VodID, target.Episode)})
	}
	return out, failures
}

// locateInLine applies the locating rules to one line. It returns either the
// entry plus its evidence, or one failure class.
//
// It is the only place an entry is chosen for an episode coordinate. The stable
// entry and the write-time L1 check both call it, so "which entry is episode N"
// cannot differ between playing and verifying.
func locateInLine(line cms.Line, target cms.EpisodeTarget, positional bool) (cms.Episode, string, string) {
	if len(line.Episodes) == 0 {
		return cms.Episode{}, "", failClassNoEpisode
	}
	season, ep := target.Season, target.Episode
	// The line's own label is season evidence too: a line called "第二季" (or
	// "S02 1080P", "Season 2 01-16集") whose entries are unlabeled is still a
	// season-2 line. Without this, one vod carrying 第一季/第二季 lines would put
	// both seasons into the candidate pool and let the faster one win (same class of
	// leak as the positional fallback).
	//
	// The label is parsed with ParseSeasonMarker rather than the episode parser:
	// a label often also carries a range or a quality suffix, which the episode
	// parser treats as a range and would lose the season entirely.
	// "PartN" only means a season here, not in episode names.
	//
	if season > 0 {
		if lineSeason := cms.ParseSeasonMarker(line.Name); lineSeason > 0 && lineSeason != season {
			return cms.Episode{}, "", failClassSeasonConflict
		}
	}
	wantDate, _ := cms.NormalizeAirDate(target.AirDate)

	byNumber := make(map[int][]int, len(line.Episodes))
	byDate := make(map[string][]int, len(line.Episodes))
	ranges := 0
	unnamed := 0
	// otherSeason is set when the line also declares a different season. Such a
	// line is normal (a "全季合集" line lists S01E01… and S02E01…), so the other
	// season's entries are simply skipped — the line stays usable for the season
	// it does carry. What is *not* usable is answering with an unlabeled entry
	// ("第九集") when the same line already proved it holds another season: that
	// is the cross-season mix-up case, and it is refused below.
	otherSeason := false
	for i, episode := range line.Episodes {
		marker := cms.ParseEpisodeName(episode.Name)
		if season > 0 && marker.Season > 0 && marker.Season != season {
			otherSeason = true
			continue
		}
		switch marker.Kind {
		case cms.EpisodeKindRange:
			// A range entry stands for several episodes and can never prove
			// which one is playing, so it is never a candidate.
			ranges++
		case cms.EpisodeKindDate:
			// A date-only name is a coordinate of its own. The
			// season filter applies to it exactly like it applies to a number
			// ("第二季 第20250105期" must not answer a season-1 request), and an
			// entry this request already rejected cannot turn into date_unmapped.
			byDate[marker.Date] = append(byDate[marker.Date], i)
		case cms.EpisodeKindNone:
			// No episode number, but the name may still declare a season
			// ("第二季"). That is evidence: a season-2 entry inside a season-1
			// request must not become position-fallback material either.
			unnamed++
		default:
			// NUMBER/DATE CONFLICT: a name may declare both — 第09集 20250105,
			// or the 无限挑战 sample E449.151010. Both coordinates are recorded for
			// the same entry, and the arbitration below requires them to agree with
			// the target: a number that points here while the date points elsewhere
			// (or the reverse) is a coordinate_conflict, never a silent win for
			// either side. Without a persisted target date the number is the only
			// evidence and answers on its own.
			byNumber[marker.Number] = append(byNumber[marker.Number], i)
			if marker.Date != "" {
				byDate[marker.Date] = append(byDate[marker.Date], i)
			}
		}
	}

	// arbitration (the variety-show date coordinate): number, date and season are decided together,
	// once. Two coordinates can name the same entry, so neither may silently
	// override the other — and a date match must not bypass season evidence.
	//
	//   1. duplicates (two entries claim the same coordinate) are unprovable;
	//   2. the requested number and the requested date must not point at
	//      *different* entries of the line (the E12/20250105 vs E12.250106 case);
	//   3. a season declaration always wins: an entry with no season marker inside
	//      a line that demonstrably holds another season cannot answer;
	//   4. a single date match answers (its own number, if declared, must agree);
	//   5. a single number match answers (its own date, if declared, must agree);
	//   6. otherwise the fallbacks below decide, and each has its own class.
	numberMatches := byNumber[ep]
	var dateMatches []int
	if wantDate != "" {
		dateMatches = byDate[wantDate]
	}
	if len(numberMatches) > 1 {
		return cms.Episode{}, "", failClassDuplicateEpisode
	}
	if len(dateMatches) > 1 {
		// Two entries claim the same broadcast date: which URL is the episode is
		// unprovable.
		return cms.Episode{}, "", failClassDuplicateDate
	}
	if len(numberMatches) == 1 && len(dateMatches) == 1 && numberMatches[0] != dateMatches[0] {
		// The requested episode number and the requested broadcast date identify
		// two different entries of the same line. Picking either would be a guess
		// about which coordinate is wrong, so the line is refused and the other
		// lines/sites still get their chance.
		return cms.Episode{}, "", failClassCoordinateConflict
	}
	// seasonUnproven reports an entry whose season is unknown inside a line that
	// already proved it holds another season.
	seasonUnproven := func(marker cms.EpisodeName) bool {
		return season > 0 && marker.Season == 0 && otherSeason
	}

	if len(dateMatches) == 1 {
		matched := line.Episodes[dateMatches[0]]
		marker := cms.ParseEpisodeName(matched.Name)
		if marker.DeclaresNumber() && marker.Number != ep {
			// The date says this broadcast, the site's number says another
			// episode: a numbering-space mismatch (or a wrong date). Nothing tells
			// which side is wrong, so refuse.
			return cms.Episode{}, "", failClassCoordinateConflict
		}
		if seasonUnproven(marker) {
			return cms.Episode{}, "", failClassSeasonConflict
		}
		return matched, "date:" + wantDate, ""
	}

	if len(numberMatches) == 1 {
		episode := line.Episodes[numberMatches[0]]
		marker := cms.ParseEpisodeName(episode.Name)
		if wantDate != "" && marker.Date != "" && marker.Date != wantDate {
			// The number matched but this entry declares a different broadcast date,
			// and the requested date is not on this line: the two coordinates
			// contradict each other.
			return cms.Episode{}, "", failClassCoordinateConflict
		}
		if marker.Season == 0 && otherSeason {
			// The matched entry does not say which season it belongs to, while
			// the line demonstrably holds another season. Refuse instead of
			// guessing (re-: an entry that *does* name the requested
			// season stays usable, so combined-season lines still play).
			return cms.Episode{}, "", failClassSeasonConflict
		}
		evidence := "name:" + strings.TrimSpace(episode.Name)
		if marker.Kind == cms.EpisodeKindSxxExx {
			evidence = fmt.Sprintf("sxxexx:S%02dE%02d", marker.Season, marker.Number)
		}
		return episode, evidence, ""
	}

	// A line whose every entry declares another season is *not*
	// an unlabeled line. Position says nothing about which season this is, so
	// falling through to it played season 2 for a season-1 request. The entries
	// did declare episode numbers; they were simply filtered out because they
	// belong to another season.
	if otherSeason {
		return cms.Episode{}, "", failClassSeasonConflict
	}

	// Air dates: a date is never a position. A line of 20250105 / 20250112 entries
	// is the newest-first list whose position 1 is *not* S01E01.
	if len(byDate) > 0 {
		if wantDate != "" {
			// The line is date-named and the target's date is known, but no entry
			// carries it: this line does not hold the requested broadcast.
			return cms.Episode{}, "", failClassNoEpisode
		}
		// No persisted date for the target (old registry row, refresh not reached
		// it yet): the date line cannot be mapped, and position is never a
		// substitute.
		return cms.Episode{}, "", failClassDateUnmapped
	}
	if unnamed > 0 && len(byNumber) > 0 {
		// Mixed labels: some entries declare a coordinate, at least one declares
		// none ("特别篇", one unexplained name). The requested episode may be that
		// entry, and neither the number map nor position can prove it.
		return cms.Episode{}, "", failClassMixedLabels
	}
	if len(byNumber) > 0 {
		// The line numbers its episodes and none of them is the requested one.
		return cms.Episode{}, "", failClassNoEpisode
	}
	if ranges > 0 {
		// Only spans: the requested episode may be inside a pack, but playing
		// the pack would start somewhere else.
		return cms.Episode{}, "", failClassRangeEpisode
	}

	// No coordinate at all. Position is still not free: it is an episode number
	// only when the line declares an ordering (cms.OrderContract).
	if !positional {
		return cms.Episode{}, "", failClassUnlabeledMixed
	}
	// cms.OrderContract is the only authorization for an index: an exact label
	// span ("主线 第01-16集" with 16 entries). vod_remarks is not evidence ("更新至20集"
	// with three anonymous entries may be the newest three), and a short list
	// against a declared span may be missing its head.
	order, ok := cms.OrderContract(line)
	if !ok {
		return cms.Episode{}, "", failClassUnprovenPosition
	}
	index := ep - order.Start
	if index < 0 || index >= len(line.Episodes) {
		return cms.Episode{}, "", failClassNoEpisode
	}
	return line.Episodes[index], fmt.Sprintf("order:%s:%d", order.Source, order.Start), ""
}

// declaresEpisodeNumber reports whether any entry of the line declares the
// requested episode number for the requested season, whatever the arbitration
// concluded about it.
//
// It exists for the 400-vs-502 distinction in the stable resolver: an episode
// beyond the entry count is a caller error only when the CMS does not name that
// episode at all. A line that declares E12 while the arbitration refuses it
// (number/date conflict, season conflict) is an upstream conflict — 502 with the
// reason — not a bad request.
func declaresEpisodeNumber(line cms.Line, target cms.EpisodeTarget) bool {
	for _, episode := range line.Episodes {
		marker := cms.ParseEpisodeName(episode.Name)
		if !marker.DeclaresNumber() || marker.Number != target.Episode {
			continue
		}
		if target.Season > 0 && marker.Season > 0 && marker.Season != target.Season {
			continue
		}
		return true
	}
	return false
}

// locateMovie resolves a movie entry. A movie line normally has exactly one
// entry ("正片"); when it has several, only an explicit main-feature name or the
// single numbered entry is accepted. Position is not used: a 预告 next to a
// 正片 would otherwise become "episode 1".
//
// Each entry counts once, whatever its name: the keyword scan stops at the
// first main-feature keyword it finds, so a name carrying several of them at
// once ("高清中字" contains 高清 and 中字) is one candidate, never two. Two
// entries that each carry a main-feature name stay ambiguous — which one is the
// feature is not proven, and the line is refused (fail-closed).
func locateMovie(site string, item *cms.Item) ([]candidateLine, []siteFailure) {
	lines := cms.ParseLines(item.PlayFrom, item.PlayURL)
	if len(lines) == 0 {
		return nil, []siteFailure{{Site: site, Stage: failStageLocate, Class: failClassNoEpisode,
			Detail: fmt.Sprintf("vod=%d has no parseable playback lines", item.VodID)}}
	}
	mainNames := []string{"正片", "高清", "完整版", "hd", "国语", "中字"}
	var out []candidateLine
	var failures []siteFailure
	for _, line := range lines {
		picked := -1
		if len(line.Episodes) == 1 {
			picked = 0
		} else {
			for i, episode := range line.Episodes {
				marker := cms.ParseEpisodeName(episode.Name)
				if marker.Kind == cms.EpisodeKindRange {
					continue
				}
				if marker.DeclaresNumber() && marker.Number == 1 {
					if picked >= 0 {
						picked = -1
						break
					}
					picked = i
					continue
				}
				normalized := selector.Normalize(episode.Name)
				for _, main := range mainNames {
					if strings.Contains(normalized, selector.Normalize(main)) {
						if picked >= 0 {
							picked = -1
							break
						}
						picked = i
						break
					}
				}
			}
		}
		if picked < 0 {
			failures = append(failures, siteFailure{Site: site, Stage: failStageLocate,
				Class:  failClassAmbiguousMovie,
				Detail: fmt.Sprintf("vod=%d %s has %d entries, cannot identify the main feature", item.VodID, line.Name, len(line.Episodes))})
			continue
		}
		episode := line.Episodes[picked]
		evidence := "movie:single"
		if len(line.Episodes) > 1 {
			evidence = "movie:" + strings.TrimSpace(episode.Name)
		}
		out = append(out, candidateLine{
			Site:        site,
			VodID:       item.VodID,
			VodName:     item.VodName,
			LineName:    line.Name,
			EpisodeName: episode.Name,
			Episode:     1,
			URL:         episode.URL,
			Evidence:    evidence,
			Endpoint:    item.Endpoint,
		})
	}
	return out, failures
}

// sortSites orders the site table by key so two identical requests probe in the
// same order (a tie in the measured score is then broken deterministically).
func sortSites(sites []cms.Config) {
	for i := 1; i < len(sites); i++ {
		for j := i; j > 0 && sites[j].Key < sites[j-1].Key; j-- {
			sites[j], sites[j-1] = sites[j-1], sites[j]
		}
	}
}

// classifySearchError maps a search error onto the failure classes.
func classifySearchError(err error, parent context.Context) string {
	if parent.Err() != nil {
		return classifyContext(parent)
	}
	if errors.Is(err, cms.ErrEndpointsCoolingDown) || errors.Is(err, cms.ErrRecoveryProbeInFlight) || errors.Is(err, cms.ErrEndpointQuota) {
		return failClassEndpointCooling
	}
	if errors.Is(err, cms.ErrIDSpaceUnconfirmed) {
		return failClassIDSpaceUnconfirmed
	}
	if isTimeoutError(err) {
		return failClassTimeout
	}
	return failClassSearchError
}

// cmsFailureFacts extracts the CMS-level attribution (credential-free endpoint
// id and error kind) from a failed adapter call. It returns empty strings for
// errors that did not come from fetchAPI (playlist/probe failures).
func cmsFailureFacts(err error) (endpoint, kind string) {
	failures := cms.FailuresOf(err)
	if len(failures) == 0 {
		return "", ""
	}
	last := failures[len(failures)-1]
	return cms.EndpointToken(last.Endpoint), string(last.Kind)
}

// classifyContext names why a request context is done.
func classifyContext(ctx context.Context) string {
	if err := ctx.Err(); err != nil && isTimeoutError(err) {
		return failClassTimeout
	}
	return failClassCanceled
}

// classifySelectionError maps internal/select sentinels onto failure classes.
func classifySelectionError(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, selector.ErrAmbiguous):
		return failClassAmbiguous
	case errors.Is(err, selector.ErrNoCandidates), errors.Is(err, selector.ErrEmptyQuery):
		return failClassNoCandidates
	default:
		return failClassAllFiltered
	}
}

// bounded returns a child context bounded by d, or the parent when d <= 0.
func bounded(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
}

// foldLineName is the comparison the recovery key uses for a line name (case
// folded). Duplicate detection uses the same rule on purpose: a line is only
// "uniquely identifiable" if no other line of the same detail folds to the same
// name, because the queue key cannot tell "A" from "a" either.
func foldLineName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}
