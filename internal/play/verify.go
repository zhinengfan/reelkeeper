package play

// Playback verification shares the episode locator and HLS parser with playback.

import (
	"context"
	"errors"
	"fmt"

	"strings"
	"time"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

// VerifyEpisodePlaylist performs one L1 check for (site, vod, season, ep) and
// reports how long it took.
//
// The CMS is asked
// for the current episode address (an address that has expired since the strm
// was written is re-resolved, not trusted), the returned body is fetched once
// and parsed. It returns the first failure and a zero duration; a nil error
// means the first tag was #EXTM3U and the playlist parsed, which is the only
// thing L1 claims (first-segment playability is L2, out of scope).
//
// season is the season the caller already knows (the artifact's `ref.Season` in
// `rk auto`). It is passed through so the write-time judgment is the play-time
// one: a season-2 episode verified against a detail whose lines only declare
// season 1 fails here instead of being written. season <= 0 means "unknown":
// the resolver then reads the detail's own season evidence and refuses a
// cross-season detail (season_ambiguous) rather than picking a line by position.
//
// airDate is the episode's persisted broadcast date ("YYYYMMDD"),
// resolved by the caller from the registry. "" means unknown, and a date-named
// line then refuses (date_unmapped) exactly as it does at play time — which is
// what keeps the write-time check from writing a strm the player cannot locate.
//
// The duration covers the resolver plus the playlist fetch, so it is the
// number the caller can compare with the ~1.7s TTFB measured on production
// /hls calls.
func (s *Server) VerifyEpisodePlaylist(ctx context.Context, cfg cms.Config, vodID int64, season, ep int, airDate string) (time.Duration, error) {
	if season <= 0 || ep <= 0 {
		return 0, fmt.Errorf("invalid episode coordinate S%02dE%02d", season, ep)
	}
	if s == nil {
		return 0, fmt.Errorf("%w: no playback server configured", ErrUpstream)
	}
	started := time.Now()
	client := s.cmsClient(cfg)
	target := cms.EpisodeTarget{Season: season, Episode: ep, AirDate: airDate}
	for attempt := 0; ; attempt++ {
		item, err := client.DetailByID(ctx, vodID)
		if err != nil {
			return 0, err
		}
		err = s.verifyEpisodeDetail(ctx, cfg, item, target)
		if err == nil {
			break
		}
		if attempt > 0 || !item.FromCache || !errors.Is(err, errNoLinePlayed) || ctx.Err() != nil {
			return 0, err
		}
		client.ForgetDetail(item)
	}
	return time.Since(started), nil
}

var errNoLinePlayed = fmt.Errorf("%w: no line played", ErrUpstream)

func (s *Server) verifyEpisodeDetail(ctx context.Context, cfg cms.Config, item *cms.Item, target cms.EpisodeTarget) error {
	ep := target.Episode
	vodID := item.VodID
	lines := cms.ParseLines(item.PlayFrom, item.PlayURL)
	if len(lines) == 0 {
		return fmt.Errorf("%w: site %s vod %d has no play lines", ErrUpstream, cfg.Key, vodID)
	}

	positional := s.playbackRules().PositionalOrDefault()

	candidates := make([]candidateLine, 0, len(lines))
	reasons := make([]string, 0, len(lines))
	for _, line := range lines {
		entry, _, failure := locateInLine(line, target, positional)
		if failure != "" {
			reasons = append(reasons, fmt.Sprintf("%s=%s", line.Name, failure))
			continue
		}
		candidates = append(candidates, candidateLine{
			Site: cfg.Key, VodID: vodID, LineName: line.Name, EpisodeName: entry.Name,
			Episode: ep, URL: entry.URL, Endpoint: item.Endpoint,
		})
	}
	candidates, _, _, fallback := s.prepareCandidatePool(candidates, 0)
	candidates = append(candidates, fallback...)

	if len(candidates) == 0 {
		declared := false
		for _, line := range lines {
			if declaresEpisodeNumber(line, target) {
				declared = true
				break
			}
		}
		if ep > cms.MaxEpisodes(lines) && !declared {
			return fmt.Errorf("%w: site %s vod %d has %d episodes, ep=%d",
				ErrEpisodeOutOfRange, cfg.Key, vodID, cms.MaxEpisodes(lines), ep)
		}
		return fmt.Errorf("%w: site %s vod %d ep %d: no line can prove this episode (%s)",
			ErrUpstream, cfg.Key, vodID, ep, strings.Join(reasons, "; "))
	}

	timeout := cfg.ProbeTimeout
	if timeout <= 0 {
		timeout = cms.DefaultProbeTimeout
	}
	probed := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		urls := []string{candidate.URL}
		path, suffix := candidate.URL, ""
		if i := strings.IndexAny(path, "?#"); i >= 0 {
			path, suffix = path[:i], path[i:]
		}
		path = strings.TrimRight(path, "/")
		if !strings.HasSuffix(strings.ToLower(path), ".m3u8") {
			urls = append(urls, path+"/index.m3u8"+suffix)
		}
		for _, raw := range urls {
			_, err := s.resolvePlaylist(ctx, cfg.ForEndpoint(item.Endpoint), raw, timeout, episodeResponse, masterKeep)
			if !errors.Is(err, errNoLinePlayed) {
				return err
			}
		}
		probed = append(probed, candidate.LineName)
	}
	return fmt.Errorf("%w: site %s vod %d ep %d (located but probe failed: %s)",
		errNoLinePlayed, cfg.Key, vodID, ep, strings.Join(probed, "; "))
}

// VerifyDepth says how deeply one stored address was checked. The two levels are
// deliberately separate facts, because they answer different questions:
//
//   - VerifyManifest: the address answered with a parseable HLS playlist
//     (#EXTM3U). It proves the entry still resolves and the server still hands
//     out a playlist; it proves nothing about the media behind it (production had
//     playlists answering 200 with 931 all-JPEG segments).
//   - VerifyFirstSegment: manifest plus the playlist's first segment was fetched
//     within the sample budget and its bytes are media — the same judgement the
//     play-time sampling probe makes. This is the depth that says "the player
//     would get bytes", and it costs one extra bounded GET.
//
// A re-verification pass must report which depth it reached, so "verified" never
// silently means the cheaper one.
type VerifyDepth string

const (
	VerifyManifest     VerifyDepth = "manifest"
	VerifyFirstSegment VerifyDepth = "first_segment"
)

// VerifyStage is the stage a check actually reached, which is not the same thing
// as the depth it was asked for: a first_segment request whose /hls answer was
// 503 never got past the manifest, and a request that parsed a master playlist
// stops there too. Reporting the requested depth as if it were the reached stage
// would tell an operator "the segment is broken" when the entry never answered.
type VerifyStage string

const (
	// VerifyStageManifest: the check stopped at (or before) the playlist.
	VerifyStageManifest VerifyStage = "manifest"
	// VerifyStageSegment: the check moved on to the first segment.
	VerifyStageSegment VerifyStage = "segment"
)

// ParseVerifyDepth maps a CLI/JSON spelling onto a depth. An unknown or empty
// value is rejected instead of defaulting, so a typo cannot silently downgrade a
// spot check to the cheaper depth.
func ParseVerifyDepth(raw string) (VerifyDepth, error) {
	switch VerifyDepth(strings.ToLower(strings.TrimSpace(string(raw)))) {
	case VerifyManifest:
		return VerifyManifest, nil
	case VerifyFirstSegment, "first-segment", "segment":
		return VerifyFirstSegment, nil
	default:
		return "", fmt.Errorf("play: unknown verify depth %q (want manifest or first-segment)", raw)
	}
}

// PlaylistCheck reports one URL-shaped L1 result. The zero Status means "no
// HTTP response arrived" (DNS/TCP/TLS/timeout), which is a different failure
// from "the server answered 404" and from "the server answered 200 with HTML".
//
// Status and Duration are filled even when the returned error is non-nil: the
// caller needs them to classify the failure.
type PlaylistCheck struct {
	// URL is the address the check fetched, byte for byte as given.
	URL string
	// Status is the final HTTP status (after redirects), or 0 without a response.
	Status int
	// Duration covers the fetch plus the parse (and the first-segment sample when
	// one was taken); zero when the URL was rejected before any request.
	Duration time.Duration
	// Depth is the depth this check was asked for. It is set even on failure, so a
	// caller can tell which request it made.
	Depth VerifyDepth
	// Stage is the stage the check actually reached (manifest / segment). A
	// first_segment request that never got a playlist reports VerifyStageManifest.
	Stage VerifyStage
	// Segments is the number of segments the parsed playlist declared (0 for a
	// master playlist or a body that did not parse).
	Segments int
	// SampledBytes is how many bytes of the first segment were read (0 when the
	// depth stopped at the manifest).
	SampledBytes int64
	// Media is the byte-level verdict on the sampled segment ("mpeg-ts",
	// "iso-bmff", "elementary-stream", "unknown-container", "not-media"); empty
	// when nothing was sampled.
	Media string
}

// VerifyPlaylistURL performs the same L1 judgement /hls applies, against one
// absolute playlist URL (re-verifying a stored artifact must probe
// the address the strm file actually contains, not a freshly resolved one).
//
// The error wraps ErrUpstream (transport, non-200), ErrTooLarge (body cap),
// ErrHTMLManifest (HTML body) or ErrBadPlaylist (other non-HLS content). Transport errors are
// wrapped with %w so callers can still match context.DeadlineExceeded and
// net.Error timeouts.
func (s *Server) VerifyPlaylistURL(ctx context.Context, target string) (PlaylistCheck, error) {
	return s.VerifyURL(ctx, target, VerifyManifest, 0)
}

// VerifyURL performs the shared L1 judgement at the requested depth.
//
// VerifyFirstSegment samples the first segment of the playlist it just parsed,
// through the same sampleSegment used by the play-time probe: bounded read, the
// same media floor, the same byte-level sniff. It does not decrypt (the proxy
// does that per segment); for an encrypted first segment the verdict is
// "unknown-container", which is reported as sampled-but-unproven rather than as
// a failure — exactly how the sampling probe treats ciphertext.
func (s *Server) VerifyURL(ctx context.Context, target string, depth VerifyDepth, sampleBytes int64) (PlaylistCheck, error) {
	check := PlaylistCheck{URL: target, Depth: depth, Stage: VerifyStageManifest}
	policy := masterKeep
	if depth == VerifyFirstSegment {
		policy = masterReject
	}
	resolved, err := s.resolvePlaylist(ctx, cms.Config{}, target, 0, verifyResponse, policy)
	check.Status = resolved.status
	check.Duration = resolved.duration
	if resolved.Playlist != nil {
		check.Segments = len(resolved.Segments)
	}
	if err != nil {
		return check, err
	}
	if depth != VerifyFirstSegment {
		return check, nil
	}
	check.Stage = VerifyStageSegment
	parsed := resolved.Playlist
	segment := parsed.Segments[0].URI
	_, read, sampleDuration, kind, sampleErr := s.sampleSegment(ctx, cms.Config{}, segment, sampleBytes, nil)
	check.Duration += sampleDuration
	check.SampledBytes = read
	if sampleErr == nil && parsed.Segments[0].Key.Encrypted() {
		kind = mediaUnknown
	}
	if read > 0 {
		// The verdict describes bytes we actually saw. A canceled or refused
		// request read nothing, so it must not claim a container ("unknown" would
		// read like a media verdict about the segment).
		check.Media = kind.String()
	}
	if sampleErr != nil {
		return check, sampleErr
	}
	if kind == mediaUnknown {
		// Ciphertext or a container this build does not know: the bytes arrived,
		// so the network path is proven, but the body is not proven media. Kept
		// apart from ErrNotMedia — "we could not tell" is not "it is broken", and
		// only a real verification may advance verified_at.
		return check, fmt.Errorf("%w: first segment is not a recognized media container (encrypted or unknown format)",
			ErrSegmentUnproven)
	}
	return check, nil
}

// SegmentTarget names the *exact* line a re-check must reproduce: the vod, the
// episode, the endpoint (mirror) that produced the failing line and the line name.
//
// It exists because a site's detail can hold several lines and several mirrors: a
// re-check that only says "site + vod + episode" can pick a
// healthy sibling line or mirror and report Verified=true for a line that is still
// broken. The target is the identity the failure carried, and the
// re-check must reproduce it or refuse.
type SegmentTarget struct {
	VodID   int64
	Season  int
	Episode int
	AirDate string
	// Endpoint is the credential-free token (cms.EndpointToken) of the endpoint
	// whose line failed. Required: an empty token cannot be compared.
	Endpoint string
	// Line is the failing line's name, byte-for-byte as the CMS reports it.
	Line string
}

// Complete reports whether the target can be reproduced at all. A failure that
// names no line (an address only) cannot: the item then stays pending.
func (t SegmentTarget) Complete() bool {
	return t.VodID > 0 && t.Episode > 0 && strings.TrimSpace(t.Endpoint) != "" && strings.TrimSpace(t.Line) != ""
}

// String renders the identity for diagnostics.
func (t SegmentTarget) String() string {
	return fmt.Sprintf("vod=%d S%02dE%02d endpoint=%s line=%s", t.VodID, t.Season, t.Episode, t.Endpoint, t.Line)
}

// SegmentEvidence is the playback-strength judgement of one (site, vod, episode):
// the playlist resolved, and the first segment was fetched and judged by the same
// code the player's request uses (probeLine → media container sniffing).
//
// It exists for `rk queue resolve playback_unhealthy retry` on a *site* scope: an
// operator re-check must be able to say "this line now serves media" and not only
// "the playlist parses" (L1 alone is not playback evidence, ).
type SegmentEvidence struct {
	Site        string
	Endpoint    string
	VodID       int64
	Line        string
	EpisodeName string
	// Sampled / Verified mirror lineMetrics: bytes arrived / bytes are media.
	Sampled  bool
	Verified bool
	Detail   string
	// IdentityMatched is true only when the re-check reproduced the requested
	// target (same endpoint, same line, the episode located on it). Verified must
	// never be trusted for closing an item unless this is true.
	IdentityMatched bool
	// Reason explains a failed identity match (line gone, other mirror, episode not
	// on that line, …). Empty when the identity matched.
	Reason string
}

// Recovers reports whether this evidence proves the line serves media again.
func (e SegmentEvidence) Recovers() bool { return e.Sampled && e.Verified }

// VerifyEpisodeSegmentTarget re-checks the *exact* line a failure named.
//
// It resolves the detail, requires the answering endpoint to be the one that
// produced the failure, finds the line by name, locates the episode inside that
// line with the shared arbitration (locateInLine) and finally measures the first
// segment with the same judgement the player uses.
//
// A mismatch is an answer, not an error: the evidence comes back with
// IdentityMatched=false and a Reason, so the caller keeps the operator item
// pending instead of closing it on an unrelated line. An error means the detail
// could not be fetched at all.
func (s *Server) VerifyEpisodeSegmentTarget(ctx context.Context, cfg cms.Config, target SegmentTarget) (SegmentEvidence, error) {
	evidence := SegmentEvidence{Site: cfg.Key, VodID: target.VodID}
	if s == nil {
		return evidence, fmt.Errorf("%w: no playback server configured", ErrUpstream)
	}
	if !target.Complete() {
		evidence.Reason = "incomplete recheck target (missing endpoint or line name), cannot verify line identity"
		return evidence, nil
	}
	endpoint, ok := cfg.EndpointByID(target.Endpoint)
	if !ok {
		evidence.Reason = fmt.Sprintf("failed endpoint %s no longer configured for this site", target.Endpoint)
		return evidence, nil
	}
	pinned := cfg.ForEndpoint(endpoint)
	client := s.cmsClient(pinned)

	item, err := client.DetailByID(ctx, target.VodID)
	if err != nil {
		return evidence, err
	}
	// The detail may have come from another mirror of the same site (the client
	// fails over inside a shared ID space). The failing line lived on the target
	// endpoint; a different endpoint is a different mirror, and a healthy sibling
	// mirror proves nothing about this one.
	answering := cms.EndpointToken(item.Endpoint)
	evidence.Endpoint = answering
	if item.VodID != target.VodID {
		evidence.Reason = "detail returned a different vod_id"
		return evidence, nil
	}
	if answering != strings.TrimSpace(target.Endpoint) {
		evidence.Reason = fmt.Sprintf("another mirror answered (%s instead of failed %s), recovery unconfirmed",
			firstNonEmptyString(answering, "unknown"), target.Endpoint)
		return evidence, nil
	}

	lines := cms.ParseLines(item.PlayFrom, item.PlayURL)
	// The line name must be a unique identity inside this detail. `cms.ParseLines`
	// keeps duplicate names (a vod can carry both the healthy and the broken
	// "主线"), and picking the first would close the item on the wrong line. The
	// comparison folds case exactly like the recovery key, so "A" and "a" count as
	// the same name here too.
	var line *cms.Line
	matches := 0
	for i := range lines {
		if foldLineName(lines[i].Name) != foldLineName(target.Line) {
			continue
		}
		matches++
		if line == nil {
			line = &lines[i]
		}
	}
	switch {
	case matches == 0:
		evidence.Reason = fmt.Sprintf("line %q missing from details, recovery unconfirmed", target.Line)
		return evidence, nil
	case matches > 1:
		evidence.Reason = fmt.Sprintf("found %d lines named %q, identity ambiguous. Keeping pending",
			matches, target.Line)
		return evidence, nil
	}
	evidence.Line = line.Name

	season := target.Season
	if season <= 0 {
		season = 1
	}
	entry, _, failure := locateInLine(*line, cms.EpisodeTarget{
		Season: season, Episode: target.Episode, AirDate: target.AirDate,
	}, s.playbackRules().PositionalOrDefault())
	if failure != "" {
		evidence.Reason = fmt.Sprintf("cannot locate S%02dE%02d on this line (%s)", season, target.Episode, failure)
		return evidence, nil
	}
	evidence.EpisodeName = entry.Name
	evidence.IdentityMatched = true

	lineCandidate := candidateLine{
		Site:        cfg.Key,
		VodID:       target.VodID,
		VodName:     item.VodName,
		LineName:    line.Name,
		EpisodeName: entry.Name,
		Episode:     target.Episode,
		URL:         entry.URL,
		Endpoint:    item.Endpoint,
	}
	metrics := s.probeLine(ctx, cfg.ForEndpoint(item.Endpoint), lineCandidate)
	evidence.Sampled = metrics.Sampled
	evidence.Verified = metrics.Verified
	evidence.Detail = rklog.Redact(metrics.FailureDetail)
	if evidence.Detail == "" {
		evidence.Detail = fmt.Sprintf("sampled=%t verified=%t", metrics.Sampled, metrics.Verified)
	}
	return evidence, nil
}

// firstNonEmptyString returns the first trimmed non-empty value.
func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
