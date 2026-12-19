package main

// decision_queue items for playback failures. Narrow on purpose: an item must
// name an operator action, scoped by the evidence the failure actually carries,
// so a later success closes only what it proves. title items: work+season+
// episode scope (date/coordinate/label conflicts). site items: site+endpoint+
// vod+line+class from `sites[]`; a failure with no attributable line gets NO
// item (stays in the event stream). public items: class-only, need ≥2 replying
// sites (empty `sites[]` is not evidence; `retry` refused). Recovery counts only
// a sampled AND verified first segment from this request (cache hits and
// `X-RK-Sample: unmeasured` prove nothing), closing exactly the scope proved.
// Caller/config classes never enter the queue; action-less classes stay observe-only.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/play"
	"github.com/zhinengfan/reelkeeper/internal/queue"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// Playback failure classes that become a title-scope item: the work's own
// coordinates cannot prove the episode. The action is metadata/line work.
var playbackTitleClasses = map[string]struct{}{
	"date_unmapped":       {},
	"coordinate_conflict": {},
	"mixed_labels":        {},
	"unproven_position":   {},
	"season_conflict":     {},
	"season_ambiguous":    {},
	"range_episode":       {},
}

// Playback failure classes that become a site (line) scope item: the line answered
// with something unusable (junk media, dead playlist, bad key).
var playbackSiteClasses = map[string]struct{}{
	"not_media":        {},
	"bad_manifest":     {},
	"http_error":       {},
	"sample_failed":    {},
	"no_playable_line": {},
	"key_failed":       {},
	"decrypt_failed":   {},
}

// Playback failure classes that describe the network/API path. They become a
// shared item only when every replying site reported one (see sharedOutage).
var playbackPublicClasses = map[string]struct{}{
	"timeout":          {},
	"search_error":     {},
	"endpoint_cooling": {},
	"upstream_error":   {},
}

// playbackFailure is the subset of the play.failed payload the queue needs.
// Unknown fields are ignored on purpose.
type playbackFailure struct {
	RequestID string `json:"request_id"`
	Entry     string `json:"entry,omitempty"`
	TMDBID    int64  `json:"tmdb_id,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	Season    int    `json:"season,omitempty"`
	Episode   int    `json:"episode,omitempty"`
	Stage     string `json:"stage,omitempty"`
	Class     string `json:"class"`
	Sites     []struct {
		Site     string `json:"site"`
		Stage    string `json:"stage,omitempty"`
		Class    string `json:"class,omitempty"`
		Endpoint string `json:"endpoint,omitempty"`
		VodID    int64  `json:"vod_id,omitempty"`
		Line     string `json:"line,omitempty"`
		// LineAmbiguous says the line name is not unique inside that vod's detail,
		// so site+line is not an identity and no operator item may be created for it.
		LineAmbiguous bool `json:"line_ambiguous,omitempty"`
	} `json:"sites,omitempty"`
}

// playbackQueue turns play.failed events into scoped decision_queue items and
// closes them again when playback recovers with matching evidence.
type playbackQueue struct {
	open   func() (*playbackRegistry, error)
	logger *log.Logger
}

// newPlaybackQueue builds the integration around the same lazy registry handle
// the event persister uses, so `--auto-interval 0` without a registry keeps the
// old behaviour (the push fails, the log line says so).
func newPlaybackQueue(registry *playbackRegistry, logger *log.Logger) *playbackQueue {
	if logger == nil {
		logger = log.Default()
	}
	return &playbackQueue{
		open: func() (*playbackRegistry, error) {
			if registry == nil {
				return nil, fmt.Errorf("no registry handle")
			}
			return registry, nil
		},
		logger: logger,
	}
}

// recordFailure pushes at most one pending item for the failure's scope. A
// failure whose class has no evidence-backed action, or whose evidence does not
// name a scope, is ignored here (it stays in the event stream).
func (p *playbackQueue) recordFailure(ctx context.Context, payload any) {
	if p == nil {
		return
	}
	failure, ok := decodePlaybackFailure(payload)
	if !ok {
		return
	}
	scope, actionable := playbackScopeFor(failure)
	if !actionable {
		return
	}
	registryHandle, err := p.open()
	if err != nil {
		return
	}
	st, err := registryHandle.open(ctx)
	if err != nil {
		return
	}
	if _, err := st.PushDecision(ctx, registry.KindPlaybackUnhealthy, scope); err != nil {
		p.logger.Printf("warn: rk serve: cannot queue playback failure (class=%s scope=%s): %v",
			failure.Class, scope.Scope, err)
	}
}

// recordSelection closes the pending items a *verified* playback proves recovered.
//
//   - the title item for the same work + season + episode (an adjacent episode's
//     success proves nothing about this one's coordinate conflict);
//   - the site items of the same site + endpoint + vod + line, whatever class
//     (another mirror, another line or another work keeps its own item);
//   - nothing else: public items are operator-only, because one line's success is
//     not evidence about every site's network path.
//
// Both closes are bounded queries by key/prefix — no full-kind scan per success.
func (p *playbackQueue) recordSelection(ctx context.Context, selection play.SelectionRecord) {
	if p == nil || !selection.Recovers() {
		// No sample, or the bytes were not media: the playlist answered, the
		// content is unproven. Nothing is closed.
		return
	}
	registryHandle, err := p.open()
	if err != nil {
		return
	}
	st, err := registryHandle.open(ctx)
	if err != nil {
		return
	}
	note := fmt.Sprintf("Recovered: %s request %s first segment verified (site=%s endpoint=%s line=%s)",
		selection.Entry, selection.RequestID, selection.Site, firstNonEmptyString(selection.Endpoint, "-"),
		firstNonEmptyString(selection.Line, "-"))
	noteJSON := resolutionJSON("recovered", note)

	if selection.TMDBID > 0 && selection.Episode > 0 {
		// The dedupe key is the one PushDecision stored, not the raw scope key: the
		// store normalises it (fold + "scope=" prefix).
		scope := queue.PlaybackScope{
			Scope:    "title",
			ScopeKey: titleScopeKey(selection.TMDBID, selection.MediaType, selection.Season, selection.Episode),
		}
		if key, ok := store.DecisionDedupeKeyFor(registry.KindPlaybackUnhealthy, scope); ok {
			if _, err := st.ResolvePendingByKey(ctx, registry.KindPlaybackUnhealthy, key, noteJSON); err != nil {
				p.logger.Printf("warn: rk serve: cannot resolve playback entry (%s): %v", key, err)
			}
		}
	}
	if prefix, ok := siteEvidencePrefix(selection); ok {
		// The stored key is "scope=" + folded key, so the prefix is normalised the
		// same way before matching.
		normalizedPrefix := normalizedScopeKeyPrefix(prefix)
		if _, err := st.ResolvePendingByKeyPrefix(ctx, registry.KindPlaybackUnhealthy, normalizedPrefix, noteJSON, 8); err != nil {
			p.logger.Printf("warn: rk serve: cannot resolve playback entries (%s…): %v", normalizedPrefix, err)
		}
	}
}

// siteEvidencePrefix is the part of a site scope key that a verified selection
// proves healthy: site + endpoint + vod + line + season + episode, without the
// failure class.
//
// The episode is included: a verified E04 on the same line says
// nothing about E03's JPEG/bad-key failure, so E03's item must survive.
//
// A line whose name is not unique in the current detail is not an identity
// — the healthy duplicate may be the one that played, so an item that
// was created while the line was alone must not be closed by a later duplicate's
// success. The failure-side rule already refuses to create such items; this is the
// matching rule for closing them.
func siteEvidencePrefix(selection play.SelectionRecord) (string, bool) {
	if strings.TrimSpace(selection.Site) == "" || selection.VodID <= 0 || selection.Episode <= 0 {
		return "", false
	}
	if strings.TrimSpace(selection.Endpoint) == "" || strings.TrimSpace(selection.Line) == "" {
		// Without the endpoint or the line the evidence cannot be matched to a
		// pending item without guessing; the event stream keeps the fact.
		return "", false
	}
	if selection.LineAmbiguous {
		return "", false
	}
	season := selection.Season
	if season <= 0 {
		season = 1
	}
	return fmt.Sprintf("site=%s|endpoint=%s|vod=%d|line=%s|s=%d|e=%d",
		scopePart(selection.Site), scopePart(selection.Endpoint), selection.VodID,
		scopePart(selection.Line), season, selection.Episode), true
}

// decodePlaybackFailure turns the sink payload back into its JSON contract. The
// payload type lives in internal/play (unexported) but its shape is documented,
// so the queue reads the same document the event row stores.
func decodePlaybackFailure(payload any) (playbackFailure, bool) {
	var failure playbackFailure
	body, err := json.Marshal(payload)
	if err != nil {
		return failure, false
	}
	if err := json.Unmarshal(body, &failure); err != nil {
		return failure, false
	}
	if strings.TrimSpace(failure.Class) == "" {
		return failure, false
	}
	return failure, true
}

// playbackScopeFor maps one failure onto its queue scope. ok=false means the class
// has no evidence-backed action, or the failure does not name a scope that can be
// re-checked later.
func playbackScopeFor(failure playbackFailure) (queue.PlaybackScope, bool) {
	class := strings.TrimSpace(failure.Class)
	scope := queue.PlaybackScope{
		Class:     class,
		Entry:     strings.TrimSpace(failure.Entry),
		TMDBID:    failure.TMDBID,
		MediaType: strings.TrimSpace(failure.MediaType),
		Season:    failure.Season,
		Episode:   failure.Episode,
	}
	if scope.MediaType == "" {
		scope.MediaType = "tv"
	}
	for _, site := range failure.Sites {
		scope.Sites = append(scope.Sites, queue.PlaybackSite{
			Site: site.Site, Stage: site.Stage, Class: site.Class,
			Endpoint: site.Endpoint, VodID: site.VodID, Line: site.Line,
		})
	}

	switch {
	case inClassSet(playbackTitleClasses, class) && failure.TMDBID > 0 && failure.Episode > 0:
		scope.Scope = "title"
		scope.ScopeKey = titleScopeKey(failure.TMDBID, scope.MediaType, failure.Season, failure.Episode)
		return scope, true
	case inClassSet(playbackSiteClasses, class):
		line, ok := attributableLine(failure)
		if !ok {
			// No line we can name and re-check later. Keeping the event and saying
			// nothing is more honest than a to-do nobody can act on: a retry could
			// only re-resolve "some line of this vod" — the second selection this
			// design forbids.
			return scope, false
		}
		scope.Scope = "site"
		scope.Site = line.Site
		scope.VodID = line.VodID
		scope.Endpoint = line.Endpoint
		scope.Line = line.Line
		scope.ScopeKey = siteScopeKey(line.Site, line.Endpoint, line.VodID, line.Line, failure.Season, failure.Episode, class)
		return scope, true
	case inClassSet(playbackPublicClasses, class) && sharedOutage(failure):
		scope.Scope = "public"
		// No title in the key: an outage is one item, not one per series.
		scope.ScopeKey = "class=" + scopePart(class)
		return scope, true
	}
	return scope, false
}

// attributableLine picks the site line this failure can be pinned to.
//
// The stable entry reports per-line facts in `sites[]` (site + endpoint + vod +
// line) and leaves the top-level site empty, so reading only the top-level fields
// misses every real line-selection failure.
//
// A line qualifies only when it is fully identifiable: site, vod, **endpoint, line
// name, and that name is unique inside the vod's detail**. The endpoint is what a
// re-check compares (a healthy sibling mirror is another endpoint), the line name
// is what it locates, and uniqueness is what makes the name an identity at all: a
// vod can carry both a healthy and a broken "主线", and the payload cannot say
// which one failed. A failure whose top-level site+vod names no line
// does not qualify either — its failures stay in the event stream, because a
// retry could only re-resolve "some line of this vod" and that is exactly the
// second selection this design forbids.
func attributableLine(failure playbackFailure) (queue.PlaybackSite, bool) {
	for _, site := range failure.Sites {
		if !inClassSet(playbackSiteClasses, strings.TrimSpace(site.Class)) {
			continue
		}
		if strings.TrimSpace(site.Site) == "" || site.VodID <= 0 {
			continue
		}
		if strings.TrimSpace(site.Endpoint) == "" || strings.TrimSpace(site.Line) == "" {
			continue
		}
		if site.LineAmbiguous {
			continue
		}
		return queue.PlaybackSite{
			Site: site.Site, Stage: site.Stage, Class: site.Class,
			Endpoint: site.Endpoint, VodID: site.VodID, Line: site.Line,
		}, true
	}
	return queue.PlaybackSite{}, false
}

// sharedOutage reports whether the failure is evidence of a *shared* network
// problem: at least two **distinct** sites replied, and every replying site
// reported a network class.
//
// Distinguishing sites matters: `sites[]` can hold several entries
// for one site (one per endpoint or per stage), so counting entries let a single
// site with two component reports pose as a "shared" outage. An empty `sites[]`
// means nobody answered with a per-site fact, which is not evidence of a shared
// outage either.
func sharedOutage(failure playbackFailure) bool {
	distinct := make(map[string]struct{}, len(failure.Sites))
	for _, site := range failure.Sites {
		name := strings.ToLower(strings.TrimSpace(site.Site))
		class := strings.TrimSpace(site.Class)
		if name == "" || class == "" {
			// An entry without a site cannot be counted as a distinct site; without a
			// class it carries no network evidence.
			continue
		}
		if !inClassSet(playbackPublicClasses, class) {
			return false
		}
		distinct[name] = struct{}{}
	}
	return len(distinct) >= 2
}

func inClassSet(set map[string]struct{}, class string) bool {
	_, ok := set[class]
	return ok
}

// titleScopeKey names one episode of one work: the metadata action (dates, lines)
// is per episode, and "S01E03 played" must not close S01E04's item.
func titleScopeKey(tmdbID int64, mediaType string, season, episode int) string {
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "" {
		mediaType = "tv"
	}
	if season <= 0 {
		season = 1
	}
	return fmt.Sprintf("title=%d|type=%s|s=%d|e=%d", tmdbID, scopePart(mediaType), season, episode)
}

// siteScopeKey names one episode of one line of one site.
//
// The episode is part of the key on purpose: a JPEG segment, a bad
// key or an unplayable container is per *episode* evidence, so another episode on
// the same line must not close it. There is no whole-line variant: nothing in the
// failure payload distinguishes "the line is broken" from "this episode's media is
// broken", and inventing that type would widen the scope.
func siteScopeKey(site, endpoint string, vodID int64, line string, season, episode int, class string) string {
	if season <= 0 {
		season = 1
	}
	return fmt.Sprintf("site=%s|endpoint=%s|vod=%d|line=%s|s=%d|e=%d|class=%s",
		scopePart(site), scopePart(endpoint), vodID, scopePart(line), season, episode, scopePart(class))
}

// scopePart normalises one key component the way the store folds a dedupe key:
// lower case, and the separators escaped so a name containing "|" or "%" cannot
// merge two scopes.
func scopePart(value string) string {
	escaped := strings.NewReplacer(`%`, `%25`, `|`, `%7C`).Replace(strings.TrimSpace(value))
	return strings.ToLower(escaped)
}

// normalizedScopeKeyPrefix applies the same normalisation the store applies to a
// dedupe key ("scope=" + foldKey(businessKey)) to a key prefix.
//
// The prefix is built from the same normalised components as siteScopeKey (the
// "|" separators stay literal) and is only folded — escaping the separators here
// would match nothing.
func normalizedScopeKeyPrefix(prefix string) string {
	return "scope=" + strings.ToLower(strings.TrimSpace(prefix))
}

// resolutionJSON is the resolution body written by the automatic convergence.
// It mirrors the shape `rk queue resolve` writes (action/kind/note) so one reader
// can parse both.
func resolutionJSON(action, note string) string {
	body, err := json.Marshal(map[string]string{
		"action": action,
		"kind":   registry.KindPlaybackUnhealthy,
		"by":     "playback",
		"note":   note,
	})
	if err != nil {
		return note
	}
	return string(body)
}
