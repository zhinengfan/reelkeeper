package play

// TMDB-coordinate playback resolves the work, probes eligible lines and publishes the selected media playlist.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/events"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	selector "github.com/zhinengfan/reelkeeper/internal/select"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

// playAttempt is the identity of one playback request. It is what ties the
// response, the log line and the event row together.
type playAttempt struct {
	requestID string
	started   time.Time
	tmdbID    int64
	mediaType string
	season    int
	episode   int
}

// playFailurePayload is the `play.failed` event body. It deliberately carries no URL: site, vod id, line
// names and episode numbers are enough to act on, and the URLs are signed.
type playFailurePayload struct {
	RequestID   string               `json:"request_id"`
	At          int64                `json:"at"`
	Entry       string               `json:"entry,omitempty"`
	TMDBID      int64                `json:"tmdb_id"`
	MediaType   string               `json:"media_type"`
	Season      int                  `json:"season,omitempty"`
	Episode     int                  `json:"episode,omitempty"`
	Stage       string               `json:"stage"`
	Class       string               `json:"class"`
	Detail      string               `json:"detail,omitempty"`
	Sites       []siteFailure        `json:"sites,omitempty"`
	Candidates  int                  `json:"candidates,omitempty"`
	ElapsedMS   int64                `json:"elapsed_ms"`
	Diagnostics selectionDiagnostics `json:"diagnostics,omitempty"`
}

// playSuccessRecord is the structured log line of a successful selection. The
// playlist itself cannot carry these facts, so the log is where "which line
// played, and why" is answerable afterwards.
type playSuccessRecord struct {
	RequestID string `json:"request_id"`
	// Endpoint identifies the CMS endpoint that served the line.
	Entry      string   `json:"entry"`
	Endpoint   string   `json:"endpoint,omitempty"`
	TMDBID     int64    `json:"tmdb_id"`
	MediaType  string   `json:"media_type"`
	Season     int      `json:"season,omitempty"`
	Episode    int      `json:"episode,omitempty"`
	Site       string   `json:"site"`
	VodID      int64    `json:"vod_id"`
	Line       string   `json:"line"`
	EpisodeRef string   `json:"episode_entry,omitempty"`
	Evidence   string   `json:"evidence"`
	Score      float64  `json:"score"`
	Reasons    []string `json:"reasons,omitempty"`
	Measured   bool     `json:"measured"`
	// Verified says whether the sample proved the *content* (a recognized media
	// container) and not only the network (an encrypted first segment).
	Verified   bool `json:"verified"`
	CacheHit   bool `json:"cache_hit"`
	Candidates int  `json:"candidates"`
	Attempted  int  `json:"attempted"`
	// SiteFailures is the concise diagnostic of sites that contributed nothing
	// while another site played: one line per site, redacted.
	SiteFailures []siteFailure        `json:"site_failures,omitempty"`
	ElapsedMS    int64                `json:"elapsed_ms"`
	Diagnostics  selectionDiagnostics `json:"diagnostics"`
}

// handleHLS resolves a work and publishes the selected media playlist.
func (s *Server) handleHLS(w http.ResponseWriter, r *http.Request) {
	if !allowGetHead(w, r) {
		return
	}
	query := r.URL.Query()
	attempt := &playAttempt{
		requestID: newPlayRequestID(),
		started:   time.Now(),
		mediaType: "tv",
		season:    1,
	}
	w.Header().Set("X-RK-Request-Id", attempt.requestID)

	if query.Has("u") || query.Has("site") || query.Has("vod") {
		writeError(w, r, http.StatusBadRequest, "playback requires TMDB coordinates; u, site and vod are unsupported")
		return
	}
	rules := s.playbackRules()
	tmdbText := strings.TrimSpace(query.Get("tmdb"))
	tmdbID, err := strconv.ParseInt(tmdbText, 10, 64)
	if err != nil || tmdbID <= 0 {
		writeError(w, r, http.StatusBadRequest, "invalid tmdb parameter: want a positive TMDB id")
		return
	}
	attempt.tmdbID = tmdbID

	if mediaType := strings.ToLower(strings.TrimSpace(query.Get("type"))); mediaType != "" {
		switch mediaType {
		case "tv", "movie":
			attempt.mediaType = mediaType
		default:
			writeError(w, r, http.StatusBadRequest, `invalid type parameter: want "tv" or "movie"`)
			return
		}
	}

	if text := strings.TrimSpace(query.Get("season")); text != "" {
		value, err := strconv.Atoi(text)
		if err != nil || value < 1 {
			writeError(w, r, http.StatusBadRequest, "invalid season parameter: want a positive 1-based season")
			return
		}
		attempt.season = value
	}
	if text := strings.TrimSpace(query.Get("ep")); text != "" {
		value, err := strconv.Atoi(text)
		if err != nil || value < 1 {
			writeError(w, r, http.StatusBadRequest, "invalid ep parameter: want a positive 1-based episode")
			return
		}
		attempt.episode = value
	}

	if attempt.mediaType == "tv" {
		if attempt.episode == 0 {
			writeError(w, r, http.StatusBadRequest, "missing ep parameter (required for type=tv)")
			return
		}
	} else {
		// A movie has one main feature. Asking for "episode 3 of a movie" is a
		// caller bug, and silently playing the feature would hide it.
		if attempt.episode > 1 || attempt.season > 1 {
			writeError(w, r, http.StatusBadRequest,
				"type=movie takes no season/ep (or season=1, ep=1): a movie has one main feature")
			return
		}
		attempt.season, attempt.episode = 1, 1
	}

	if s.SelectionError != nil {
		s.failPlayback(w, r, attempt, http.StatusServiceUnavailable, failStageSelect, failClassSelectionRulesInvalid,
			"selection.cms.yaml could not be loaded, so the aggregate entry cannot judge works: "+s.SelectionError.Error(),
			nil, 0)
		return
	}

	if s.LookupTitle == nil {
		s.failPlayback(w, r, attempt, http.StatusServiceUnavailable, failStageLookup, failClassRegistryUnavailable,
			"this rk serve has no registry access to resolve the work", nil, 0)
		return
	}

	budgetCtx, cancel := context.WithTimeout(r.Context(), rules.Budget)
	defer cancel()

	lookupCtx, cancelLookup := bounded(budgetCtx, rules.SearchTimeout)
	lookup, err := s.LookupTitle(lookupCtx, tmdbID)
	cancelLookup()
	if err != nil {
		class, status := failClassRegistryUnavailable, http.StatusServiceUnavailable
		if errors.Is(err, ErrTitleNotFound) {
			class, status = failClassTitleNotFound, http.StatusNotFound
		}
		s.failPlayback(w, r, attempt, status, failStageLookup, class, err.Error(), nil, 0)
		return
	}
	if lookup.MediaType != "" && lookup.MediaType != attempt.mediaType {
		s.failPlayback(w, r, attempt, http.StatusBadRequest, failStageLookup, failClassMediaTypeMismatch,
			fmt.Sprintf("TMDB %d is a %s, not a %s", tmdbID, lookup.MediaType, attempt.mediaType), nil, 0)
		return
	}
	work := *lookup
	work.TMDBID = tmdbID
	work.MediaType = attempt.mediaType

	target := startupTarget{
		work: work, episode: s.resolveEpisodeTarget(budgetCtx, &work, attempt.season, attempt.episode),
		config: s.startupConfig(), flights: s.startup,
	}
	cacheKey := stableCacheKey(attempt, target.config)
	selectionDiag := selectionDiagnostics{}
	var cacheFailures []*siteFailure
	if entry, ok := s.cache.get(cacheKey); ok && entry.Work == work && entry.AirDate == target.episode.AirDate {
		selectionDiag.StopReason = stopReasonCache
		// A hit is a choice among the remembered lines, not a replay of one: the
		// same availability judgement as a fresh ranking runs here (site enabled,
		// no recent real failure, playlist still parses). See choice.go.
		for len(entry.Lines) > 0 {
			pick := s.pickCachedLine(budgetCtx, entry, rules, target)
			target.failedProbes = append(target.failedProbes, pick.FailedProbes...)
			cacheFailures = append(cacheFailures, pick.Failures...)
			if pick.Playlist == nil {
				break
			}
			ranked := s.scoreLine(cachedMetrics(pick.Line), s.lineState(pick.Line.Line), rules)
			ranked.Reasons = append([]string{"cache hit within playback.cache_ttl"}, pick.Notes...)
			// A cache hit carries no recovery evidence. Its ranking still
			// includes the remembered sample.
			if s.serveSelected(w, r, attempt, pick.Line.Line, pick.Playlist, ranked, true, false, 1, 0, nil, selectionDiag) {
				return
			}
			entry.Lines = entry.Lines[pick.Next:]
		}
		// Nothing remembered is still available (a site was disabled, every line
		// failed for real, or the playlists expired): forget the entry and select
		// from scratch. The failure memory never suppresses a line permanently —
		// it expires with failure_ttl — and a fresh ranking may pick another one.
		if budgetCtx.Err() == nil {
			s.cache.drop(cacheKey, entry.At)
		}
	}

	result := s.selectCandidates(budgetCtx, target, rules, true)
	failures := append(result.failures, result.mirrorFailures...)
	if !result.found {
		if selectionDiag.StopReason == "" {
			selectionDiag.StopReason = stopReasonAllAttempted
		}
		details := appendCachedFailures(failures, cacheFailures, nil)
		s.failPlayback(w, r, attempt, http.StatusBadGateway, dominantStage(failures), dominantClass(failures), summarizeFailures(details), details, 0, selectionDiag)
		return
	}
	accepted, rejected := result.accepted, result.rejected
	selectionDiag = result.diagnostics
	for len(accepted) > 0 {
		best := accepted[0]
		line := best.Metrics.Line
		siteDiag := append(append([]siteFailure(nil), failures...), rejectedFailures(rejected)...)
		siteDiag = append(siteDiag, runnerUpFailures(accepted)...)
		if s.serveSelected(w, r, attempt, line, best.Metrics.Playlist, best, false, !best.Metrics.SharedSample, result.considered, result.attempted, siteDiag, selectionDiag) {
			entry := rememberSelection(accepted)
			entry.Work, entry.AirDate = work, target.episode.AirDate
			s.cache.put(cacheKey, entry)
			return
		}
		failures = append(failures, siteFailure{Site: line.Site, VodID: line.VodID, Endpoint: cms.EndpointToken(line.Endpoint),
			Stage: failStageSelect, Class: failClassIDSpaceUnconfirmed, Detail: "endpoint became ineligible before manifest delivery"})
		accepted = accepted[1:]
	}

	class := failClassNoPlayableLine
	if fromRejected := rejectedClass(rejected); fromRejected != "" {
		class = fromRejected
	}
	if budgetCtx.Err() != nil {
		class = classifyContext(budgetCtx)
	}
	details := append(append([]siteFailure(nil), failures...), rejectedFailures(rejected)...)
	details = appendCachedFailures(details, cacheFailures, rejected)
	s.failPlayback(w, r, attempt, http.StatusBadGateway, failStageSelect, class,
		summarizeRejected(rejected)+"; "+summarizeFailures(failures), details, result.considered, selectionDiag)
}

func refreshPlaylistStatus(status int) bool {
	switch status {
	case http.StatusForbidden, http.StatusNotFound, http.StatusGone:
		return true
	default:
		return false
	}
}

func (s *Server) forgetExpiredPlaylists(rejected []rankedLine) bool {
	refresh := false
	for _, item := range rejected {
		metrics := item.Metrics
		line := metrics.Line
		if !line.CMSCacheHit || metrics.FailureStage != failStageProbe ||
			!refreshPlaylistStatus(metrics.FailureStatus) {
			continue
		}
		if s.forgetPlaylist(line) {
			refresh = true
		}
	}
	return refresh
}

func (s *Server) forgetPlaylist(line candidateLine) bool {
	site, ok := s.siteConfig(line.Site)
	if !ok {
		return false
	}
	s.cmsClient(site).ForgetPlaylist(line.VodID, line.URL)
	if line.MirrorOf.API != "" {
		s.cmsClient(site.ForEndpoint(line.Endpoint)).ForgetPlaylist(line.VodID, line.URL)
	}
	return true
}

type candidateSelection struct {
	found                    bool
	accepted, rejected       []rankedLine
	failures, mirrorFailures []siteFailure
	diagnostics              selectionDiagnostics
	considered, attempted    int
}

func (s *Server) selectCandidates(ctx context.Context, target startupTarget, rules config.PlaybackRules, refresh bool) candidateSelection {
	var result candidateSelection
	for {
		lines, failures := s.aggregate(ctx, target)
		result.failures = append(result.failures, failures...)
		if len(lines) == 0 {
			return result
		}
		result.found = true
		result.mirrorFailures = nil
		var metrics []lineMetrics
		var diag selectionDiagnostics
		considered := 0
		for _, batch := range s.candidateBatches(lines, rules.MaxCandidates) {
			more, failures, d := s.measureAllWithDiagnostics(ctx, target, batch.lines, rules)
			metrics = append(metrics, more...)
			result.mirrorFailures = append(result.mirrorFailures, failures...)
			considered += batch.considered + max(0, len(more)-len(batch.lines))
			d.NotAttempted = append(diag.NotAttempted, d.NotAttempted...)
			d.CanceledProbes = append(diag.CanceledProbes, d.CanceledProbes...)
			for _, line := range batch.omitted {
				d.NotAttempted = append(d.NotAttempted, candidateLabel(line))
			}
			diag = d
			result.accepted, result.rejected = s.rankLines(metrics)
			if len(result.accepted) > 0 || ctx.Err() != nil {
				break
			}
		}
		result.diagnostics, result.considered, result.attempted = diag, considered, len(metrics)
		if !refresh || len(result.accepted) > 0 || ctx.Err() != nil || !s.forgetExpiredPlaylists(result.rejected) {
			return result
		}
		refresh = false
	}
}

func appendCachedFailures(details []siteFailure, cached []*siteFailure, rejected []rankedLine) []siteFailure {
	for _, failure := range cached {
		// Ranking can replace a reused media failure with an eligibility failure.
		// Keep the cached diagnostic unless ranking reported that probe's failure.
		if !slices.ContainsFunc(rejected, func(item rankedLine) bool {
			metrics := item.Metrics
			return metrics.reusedCacheFailure == failure && metrics.FailureStage == failure.Stage && metrics.FailureClass == failure.Class
		}) {
			details = append(details, *failure)
		}
	}
	return details
}

// SelectedLine is the outcome of one stable selection without an HTTP
// response. It is what the write-time L1 check consumes: the same search,
// verification, sampling and ranking the player's request would run, at the
// address the strm file will contain.
type SelectedLine struct {
	Line candidateLine
	// PlaylistURL is the verified playlist the proxy would serve.
	PlaylistURL string
	Score       float64
	Reasons     []string
	Measured    bool
	// Verified is true when the sampled first segment was a recognized media
	// container. It is the playback-strength half of "this works": a measured but
	// unverified sample (ciphertext, unknown container) is not recovery evidence
	// for an operator to-do.
	Verified    bool
	Considered  int
	Attempted   int
	Failures    []siteFailure
	Diagnostics selectionDiagnostics
}

// SelectStable runs one whole stable selection for work and returns the line it
// would serve. It touches no cache and writes no event: a selection performed
// for verification must not change what the next player request prefers.
func (s *Server) SelectStable(ctx context.Context, work *WorkRef, season, ep int) (*SelectedLine, error) {
	if work == nil {
		return nil, fmt.Errorf("%w: nil work", ErrTitleNotFound)
	}
	if s.SelectionError != nil {
		return nil, fmt.Errorf("%w: selection.cms.yaml could not be loaded: %v", ErrUpstream, s.SelectionError)
	}
	rules := s.playbackRules()
	budgetCtx, cancel := context.WithTimeout(ctx, rules.Budget)
	defer cancel()

	target := startupTarget{work: *work, episode: s.resolveEpisodeTarget(budgetCtx, work, season, ep)}
	result := s.selectCandidates(budgetCtx, target, rules, false)
	failures := append(result.failures, result.mirrorFailures...)
	if !result.found {
		return nil, fmt.Errorf("%w: %s: %s", ErrUpstream, dominantClass(failures), summarizeFailures(failures))
	}
	accepted, rejected := result.accepted, result.rejected
	if len(accepted) == 0 {
		detail := summarizeRejected(rejected)
		if len(result.mirrorFailures) > 0 {
			detail += "; " + summarizeFailures(result.mirrorFailures)
		}
		if err := budgetCtx.Err(); err != nil {
			detail += " (" + classifyContext(budgetCtx) + ")"
		}
		return nil, fmt.Errorf("%w: %s", ErrUpstream, detail)
	}
	best := accepted[0]
	return &SelectedLine{
		Line:        best.Metrics.Line,
		PlaylistURL: best.Metrics.PlaylistURL,
		Score:       best.Score,
		Reasons:     best.Reasons,
		Measured:    best.Metrics.Sampled,
		Verified:    best.Metrics.Verified,
		Considered:  result.considered,
		Attempted:   result.attempted,
		Failures:    append(failures, rejectedFailures(rejected)...),
		Diagnostics: result.diagnostics,
	}, nil
}

// serveSelected writes the rewritten playlist of the chosen line and records
// the structured success line.
func (s *Server) serveSelected(
	w http.ResponseWriter,
	r *http.Request,
	attempt *playAttempt,
	line candidateLine,
	playlist *Playlist,
	best rankedLine,
	cacheHit bool,
	freshSample bool,
	considered int,
	attempted int,
	failures []siteFailure,
	diagnostics selectionDiagnostics,
) bool {
	rewritten := playlist.RewriteSegments(selfBase(r), line.Site, lineKey(line), s.endpointIDFor(line.Site, line.Endpoint))
	record := playSuccessRecord{
		RequestID:    attempt.requestID,
		Entry:        "stable",
		Endpoint:     cms.EndpointToken(line.Endpoint),
		TMDBID:       attempt.tmdbID,
		MediaType:    attempt.mediaType,
		Season:       attempt.season,
		Episode:      attempt.episode,
		Site:         line.Site,
		VodID:        line.VodID,
		Line:         line.LineName,
		EpisodeRef:   line.EpisodeName,
		Evidence:     line.Evidence,
		Score:        best.Score,
		Reasons:      best.Reasons,
		Measured:     best.Metrics.Sampled,
		Verified:     best.Metrics.Verified,
		CacheHit:     cacheHit,
		Candidates:   considered,
		Attempted:    attempted,
		SiteFailures: redactSiteFailures(failures),
		ElapsedMS:    time.Since(attempt.started).Milliseconds(),
		Diagnostics:  diagnostics,
	}

	if _, eligible := s.lineConfig(line); !eligible {
		return false
	}
	w.Header().Set("X-RK-Selected", fmt.Sprintf("%s|%d|%s", line.Site, line.VodID, line.LineName))
	w.Header().Set("X-RK-Selected-Episode", line.Evidence)
	if cacheHit {
		w.Header().Set("X-RK-Cache", "hit")
	} else {
		w.Header().Set("X-RK-Cache", "miss")
	}
	if best.Metrics.Sampled {
		w.Header().Set("X-RK-Sample", "measured")
	} else {
		w.Header().Set("X-RK-Sample", "unmeasured")
	}
	w.Header().Set("X-RK-Stop-Reason", diagnostics.StopReason)
	w.Header().Set("X-RK-Verified-Quorum", strconv.Itoa(diagnostics.VerifiedQuorum))
	w.Header().Set("X-RK-Settle-MS", strconv.FormatInt(diagnostics.SettleMS, 10))
	writePlaylistBody(w, r, rewritten)
	s.logJSON("playback.selected", record)
	// Only a sampled *and* verified first segment is playback recovery
	// evidence. A playlist that parsed and was proxied proves the site answered,
	// not that it served media (X-RK-Sample: unmeasured is exactly the unproven
	// case), so an unverified selection identifies the line but closes nothing.
	//
	//  adds two rules to the same evidence:
	//   - a cache hit re-fetches the playlist but reuses old measurements, so it
	//     never carries a fresh sample (`freshSample`): its sample may predate the
	//     item it would close;
	//   - a line whose name is not unique in the current detail is not an identity
	//     (`line.LineAmbiguous`): the healthy duplicate may be the one that played,
	//     so a site item must stay pending.
	sampled, verified := false, false
	if freshSample {
		sampled, verified = best.Metrics.Sampled, best.Metrics.Verified
	}
	s.reportSelection(attempt, line.LineName, line.Site, line.VodID,
		cms.EndpointToken(line.Endpoint), line.LineAmbiguous, sampled, verified)
	return true
}

// failPlayback reports one failed attempt three ways: a redacted error to the
// player, one structured log line, and one play.failed event (when a sink is
// configured). A failing event write is itself reported — never swallowed.
func (s *Server) failPlayback(
	w http.ResponseWriter,
	r *http.Request,
	attempt *playAttempt,
	status int,
	stage, class, detail string,
	sites []siteFailure,
	considered int,
	diagnostics ...selectionDiagnostics,
) {
	detail = rklog.Redact(detail)
	payload := playFailurePayload{
		RequestID:   attempt.requestID,
		At:          attempt.started.Unix(),
		Entry:       "stable",
		TMDBID:      attempt.tmdbID,
		MediaType:   attempt.mediaType,
		Season:      attempt.season,
		Episode:     attempt.episode,
		Stage:       stage,
		Class:       class,
		Detail:      detail,
		Sites:       redactSiteFailures(sites),
		Candidates:  considered,
		ElapsedMS:   time.Since(attempt.started).Milliseconds(),
		Diagnostics: firstSelectionDiagnostics(diagnostics),
	}
	if attempt.mediaType == "movie" {
		// A movie request has no episode coordinate; keeping season/ep 1 in the
		// record would read as "S01E01", which it is not.
		payload.Season, payload.Episode = 0, 0
	}

	// A canceled request is recorded like any other outcome (class=canceled) so
	// it stays distinguishable from a timeout and traceable through webhooks;
	// what it must not do is count against line/endpoint health (the failure
	// memory refuses that class and a canceled CMS call never cools an endpoint).
	s.logJSON("playback.failed", payload)

	if isConfigFailureClass(class) {
		// A disabled entry or an unloadable rules file is an operator state, not a
		// playback fact: writing one event per click would pollute the stream and
		// every `*` webhook subscriber. The log line above is the
		// record.
		s.logger().Warn("playback.event_skipped", map[string]any{
			"request_id": attempt.requestID,
			"class":      class,
			"reason":     "config failure class; play.failed event not written",
		})
		writeError(w, r, status, fmt.Sprintf("playback failed (request %s): %s: %s", attempt.requestID, class, detail))
		return
	}

	if s.Events == nil {
		s.logger().Warn("playback.event_unavailable", map[string]any{
			"request_id": attempt.requestID,
			"reason":     "event storage not wired; the structured log line is the only record of this failure",
		})
	} else {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Second)
		err := s.Events.AppendEvent(ctx, events.TopicPlayFailed, payload)
		cancel()
		if err != nil {
			s.logger().Error("playback.event_write_failed", map[string]any{
				"request_id": attempt.requestID,
				"topic":      events.TopicPlayFailed,
				"error":      rklog.Redact(err.Error()),
				"reason":     "the failure fact exists only in this log line",
			})
		}
	}

	writeError(w, r, status, fmt.Sprintf("playback failed (request %s): %s: %s", attempt.requestID, class, detail))
}

func firstSelectionDiagnostics(values []selectionDiagnostics) selectionDiagnostics {
	if len(values) == 0 {
		return selectionDiagnostics{}
	}
	return values[0]
}

// isConfigFailureClass reports failures caused by the deployment's configuration
// rather than by a playable attempt.
func isConfigFailureClass(class string) bool {
	switch class {
	case failClassSelectionRulesInvalid, failClassIDSpaceUnconfirmed:
		return true
	default:
		return false
	}
}

// verifyCachedLine re-fetches a cached selection's playlist. Cache hits skip
// the search but never skip verification: CMS addresses expire.
func (s *Server) verifyCachedLine(ctx context.Context, cfg cms.Config, line candidateLine, rules config.PlaybackRules) *Playlist {
	result, err := s.resolvePlaylist(ctx, cfg, line.URL, rules.RequestTimeout, playlistResponse, masterFollowFirst)
	if err != nil {
		if refreshPlaylistStatus(result.status) {
			s.forgetPlaylist(line)
		}
		return nil
	}
	return result.Playlist
}

func (s *Server) siteConfig(key string) (cms.Config, bool) {
	for _, cfg := range s.Sites {
		if cfg.Key == key {
			return cfg, true
		}
	}
	return cms.Config{}, false
}

// endpointIDFor returns the credential-free id of endpoint in the site's
// configured endpoint list (empty when the table cannot name it).
func (s *Server) endpointIDFor(siteKey string, endpoint cms.Endpoint) string {
	cfg, ok := s.siteConfig(siteKey)
	if !ok {
		return ""
	}
	id, _ := cfg.EndpointID(endpoint)
	return id
}

// lineConfig returns the config to talk to one candidate line's upstream: the
// site's config pinned to the endpoint that produced the line. A line without a
// recorded endpoint (a cache row written before endpoint mirrors, or a test
// fixture) keeps the site-level config, which is the pre-mirror behaviour.
func (s *Server) lineConfig(line candidateLine) (cms.Config, bool) {
	cfg, ok := s.siteConfig(line.Site)
	if !ok {
		return cms.Config{}, false
	}
	if line.Endpoint.API == "" {
		return cfg, true
	}
	endpoint, ok := cfg.EndpointByID(cms.EndpointToken(line.Endpoint))
	if !ok || endpoint != line.Endpoint {
		return cms.Config{}, false
	}
	if endpoint.SharedID || line.MirrorOf.API != "" {
		client := s.cmsClient(cfg)
		if !client.CanReplayID(endpoint) || line.MirrorOf.API != "" && !client.CanReplayID(line.MirrorOf) {
			return cms.Config{}, false
		}
	}
	return cfg.ForEndpoint(endpoint), true
}

// cacheKey is the season/episode identity plus a fingerprint of the enabled
// playback configuration, including an endpoint's query and Referer.
func stableCacheKey(attempt *playAttempt, config [32]byte) string {
	return playKey(attempt.tmdbID, attempt.mediaType, attempt.season, attempt.episode) + "|" + hex.EncodeToString(config[:])
}

// UseCMSRoundState gives an auto-round verifier the same instance-owned CMS
// cache and station gates as the finder/discovery clients. Call it before the
// round starts; passing nil for both releases the round scope so later calls
// lazily create the playback server's own long-lived state.
func (s *Server) UseCMSRoundState(cache *cms.ResultCache, gates *cms.SiteGateRegistry) {
	s.cmsMu.Lock()
	defer s.cmsMu.Unlock()
	if cache == nil && gates == nil {
		s.cms = nil
		return
	}
	owner := cms.New(cms.Config{})
	owner.ShareRoundState(cache, gates)
	s.cms = owner
}

// cmsClient builds the CMS client for playback and playback verification.
// NewClient is the test seam / timeout override for playback clients.
func (s *Server) cmsClient(cfg cms.Config) *cms.Client {
	cfg.Purpose = s.CMSPurpose
	if cfg.Purpose == "" {
		cfg.Purpose = cms.PurposePlayback
	}
	var client *cms.Client
	if s.NewClient != nil {
		client = s.NewClient(cfg)
	} else {
		client = cms.New(cfg)
	}
	s.cmsMu.Lock()
	if s.cms != nil {
		client.ShareState(s.cms)
	} else {
		s.cms = client
	}
	s.cmsMu.Unlock()
	return client
}

// playbackRules returns the effective policy.
func (s *Server) playbackRules() config.PlaybackRules {
	return s.Playback.WithDefaults()
}

// selectionRules returns the CMS selection rules (the same document `rk auto`
// uses).
func (s *Server) selectionRules() *selector.Rules {
	if s.Selection != nil {
		return s.Selection
	}
	return selector.DefaultRulesFor(selector.KindCMS)
}

// logger returns the logger used for structured playback lines.
func (s *Server) logger() *rklog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return rklog.Default()
}

// logJSON writes one machine-readable line: the payload's fields flattened
// onto the line itself, so an agent can grep and jq it; the event stream is the
// durable copy of the same facts. A payload that is not a JSON object
// (array/scalar) keeps its fact as a raw "payload" string instead of
// degrading the whole line to encode_failed; the raw string passes through
// Redact like every other detail, so a signed URL inside it cannot travel in
// plain text and the line stays bounded. Only a value that cannot be encoded
// at all reports the encoder failure.
func (s *Server) logJSON(prefix string, value any) {
	fields, err := rklog.Payload(value)
	if err != nil {
		if raw, rawErr := json.Marshal(value); rawErr == nil {
			s.logger().Info(prefix, map[string]any{"payload": rklog.Redact(string(raw))})
			return
		}
		s.logger().Error("log.encode_failed", map[string]any{
			"event": prefix,
			"error": rklog.Redact(err.Error()),
		})
		return
	}
	s.logger().Info(prefix, fields)
}

// newPlayRequestID returns a short random request id. Randomness is not a
// security property here (the id carries no authority); it only has to be
// unique enough to correlate a log line with an event row.
func newPlayRequestID() string { return rklog.NewID("rk") }

// redactSiteFailures returns a copy with every detail redacted.
func redactSiteFailures(sites []siteFailure) []siteFailure {
	if len(sites) == 0 {
		return nil
	}
	out := make([]siteFailure, len(sites))
	for i, site := range sites {
		site.Detail = rklog.Redact(site.Detail)
		out[i] = site
	}
	return out
}

// dominantStage picks the stage an all-sites-failed response reports.
func dominantStage(failures []siteFailure) string {
	for _, want := range []string{failStageLookup, failStageSearch, failStageMatch, failStageLocate} {
		for _, failure := range failures {
			if failure.Stage == want {
				return want
			}
		}
	}
	return failStageSelect
}

// dominantClass picks the one class a failed request reports. Order matters:
// a timeout or a search error explains more than "no candidates" from a
// different site.
func dominantClass(failures []siteFailure) string {
	priority := []string{
		failClassTimeout, failClassCanceled, failClassEndpointCooling, failClassSearchError,
		failClassAmbiguous, failClassAllFiltered, failClassNoEpisode,
		failClassSeasonConflict, failClassRangeEpisode,
		// The position classes explain more than "this site has no such
		// episode": the site has the show, it just cannot prove the coordinate
		// (date-named line, mixed labels, no ordering contract).
		failClassDateUnmapped, failClassMixedLabels, failClassUnprovenPosition,
		failClassDuplicateEpisode,
		failClassAmbiguousMovie,
		failClassNoCandidates,
	}
	for _, want := range priority {
		for _, failure := range failures {
			if failure.Class == want {
				return want
			}
		}
	}
	if len(failures) == 0 {
		return failClassNoPlayableLine
	}
	return failures[0].Class
}

// summarizeFailures renders one line of per-site reasons for the error body and
// the event detail.
func summarizeFailures(failures []siteFailure) string {
	if len(failures) == 0 {
		return "no site returned candidates"
	}
	parts := make([]string, 0, len(failures))
	for _, failure := range failures {
		detail := rklog.Redact(failure.Detail)
		if detail == "" {
			parts = append(parts, fmt.Sprintf("%s[%s/%s]", failure.Site, failure.Stage, failure.Class))
			continue
		}
		parts = append(parts, fmt.Sprintf("%s[%s/%s] %s", failure.Site, failure.Stage, failure.Class, detail))
	}
	return strings.Join(parts, "; ")
}

// runnerUpFailures describes the usable candidates that lost the ranking. A line
// whose sample failed keeps its sample class (that is why it lost); a line that
// was simply slower says so.
func runnerUpFailures(accepted []rankedLine) []siteFailure {
	if len(accepted) <= 1 {
		return nil
	}
	out := make([]siteFailure, 0, len(accepted)-1)
	for _, item := range accepted[1:] {
		class := item.Metrics.FailureClass
		stage := item.Metrics.FailureStage
		if class == "" {
			class = failClassNotSelected
		}
		if stage == "" {
			stage = failStageSelect
		}
		out = append(out, siteFailure{
			Site:     item.Metrics.Line.Site,
			Stage:    stage,
			Class:    class,
			Endpoint: cms.EndpointToken(item.Metrics.Line.Endpoint),
			Kind:     item.Metrics.FailureKind,
			Status:   item.Metrics.FailureStatus,
			Detail: fmt.Sprintf("vod=%d %s: score=%.3f (%s)",
				item.Metrics.Line.VodID, item.Metrics.Line.LineName, item.Score,
				strings.Join(item.Reasons, "; ")),
		})
	}
	return out
}

// rejectedFailures turns ranked rejected lines into siteFailure rows, so the
// event says which lines were tried and why they lost.
func rejectedFailures(rejected []rankedLine) []siteFailure {
	out := make([]siteFailure, 0, len(rejected))
	for _, item := range rejected {
		class := item.Metrics.FailureClass
		if class == "" {
			class = failClassNoPlayableLine
		}
		stage := item.Metrics.FailureStage
		if stage == "" {
			stage = failStageSelect
		}
		out = append(out, siteFailure{
			Site:          item.Metrics.Line.Site,
			Stage:         stage,
			Class:         class,
			Endpoint:      cms.EndpointToken(item.Metrics.Line.Endpoint),
			Kind:          item.Metrics.FailureKind,
			Status:        item.Metrics.FailureStatus,
			VodID:         item.Metrics.Line.VodID,
			Line:          item.Metrics.Line.LineName,
			LineAmbiguous: item.Metrics.Line.LineAmbiguous,
			Detail:        fmt.Sprintf("vod=%d %s: %s", item.Metrics.Line.VodID, item.Metrics.Line.LineName, strings.Join(item.Reasons, "; ")),
		})
	}
	return out
}

// summarizeRejected renders why every measured line was refused.
func summarizeRejected(rejected []rankedLine) string {
	if len(rejected) == 0 {
		return "no lines to test"
	}
	parts := make([]string, 0, len(rejected))
	for _, item := range rejected {
		parts = append(parts, fmt.Sprintf("%s/vod=%d/%s: %s",
			item.Metrics.Line.Site, item.Metrics.Line.VodID, item.Metrics.Line.LineName,
			strings.Join(item.Reasons, "; ")))
	}
	return strings.Join(parts, "; ")
}

func (s *Server) reportSelection(attempt *playAttempt, line, site string, vodID int64, endpoint string, lineAmbiguous, sampled, verified bool) {
	if s == nil || s.Events == nil || attempt == nil {
		return
	}
	sink, ok := s.Events.(SelectionSink)
	if !ok {
		return
	}
	selection := SelectionRecord{
		Entry:         "stable",
		RequestID:     attempt.requestID,
		TMDBID:        attempt.tmdbID,
		MediaType:     attempt.mediaType,
		Season:        attempt.season,
		Episode:       attempt.episode,
		Site:          site,
		VodID:         vodID,
		Line:          line,
		Endpoint:      endpoint,
		LineAmbiguous: lineAmbiguous,
		Sampled:       sampled,
		Verified:      verified,
	}
	if selection.Season <= 0 {
		selection.Season = 1
	}
	if selection.MediaType == "" {
		selection.MediaType = "tv"
	}
	sink.PlaybackSucceeded(selection)
}
