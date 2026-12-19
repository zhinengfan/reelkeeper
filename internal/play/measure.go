package play

// verify a candidate line and sample its first segment. A CMS "detail" reply or
// even a working playlist URL says nothing about whether the first segment
// downloads at a usable speed — the production /hls path learned that
// repeatedly. Every candidate therefore goes through the same two bounded steps
// before it can win: playlist — fetch the URL, parse it, resolve a master to one
// media playlist; sample — read at most sample_bytes of the first segment,
// measure TTFB and throughput. Both steps are bounded by playback.request_timeout
// and by the caller's budget. A failed playlist disqualifies the line; a failed
// sample does not (the playlist is still playable) but is recorded and reported,
// so the operator never sees a silent "measured" claim.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"strconv"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

// lineMetrics is the measured state of one candidate line.
type lineMetrics struct {
	Line candidateLine

	// PlaylistOK is true when the playlist (media, or the first variant of a
	// master) parsed and contained at least one segment. Only these lines can be
	// selected.
	PlaylistOK bool
	// PlaylistURL is the URL that parsed (after redirects and after resolving a
	// master to its first variant). It is what the proxy serves from.
	PlaylistURL string
	// Playlist is the verified top-level manifest. Serving it directly avoids a
	// second request that could return different segment URLs after probing.
	Playlist *Playlist
	// FirstSegmentURL is the final media-playlist segment sampled after master
	// resolution. Quorum compares its origin, not the master playlist's origin.
	FirstSegmentURL string
	// SharedSample indicates that another playback request started the probe.
	SharedSample bool
	// reusedCacheFailure identifies the diagnostic associated with a reused probe.
	reusedCacheFailure *siteFailure
	// StartupRejected marks a failed primary in sibling failover or a sibling
	// that did not verify media, including cases otherwise ranked as unmeasured.
	StartupRejected bool
	// Sampled is true when a usable first segment arrived and its throughput was
	// measured. It says nothing about whether the bytes are media: see Verified.
	Sampled bool
	// Verified is true when those bytes are a recognized media container, so the
	// sample proves the content and not only the network. An encrypted first
	// segment is measured but not verified here — its body is ciphertext, and the
	// segment proxy judges the decrypted bytes.
	Verified bool
	// TTFB is the time until the first segment byte; SampleBytes is how much was
	// read; ThroughputKBps is bytes/elapsed over the sampled window.
	TTFB           time.Duration
	SampleBytes    int64
	SampleElapsed  time.Duration
	ThroughputKBps float64

	// EncryptedSample is true when the sampled playlist declared an AES-128 key for
	// the first segment: the body is ciphertext, so its container was not judged
	// here (the segment proxy judges the decrypted bytes).
	EncryptedSample bool

	// FailureStage / FailureClass / FailureDetail describe the first failure,
	// redacted. A line may have PlaylistOK true and still carry a sample failure.
	FailureStage  string
	FailureClass  string
	FailureDetail string
	// FailureStatus and FailureKind keep media HTTP attribution structured and
	// separate from CMS API health.
	FailureStatus int
	FailureKind   string
}

func (s *Server) probeLine(ctx context.Context, cfg cms.Config, line candidateLine) lineMetrics {
	rules := s.playbackRules()
	metrics := lineMetrics{Line: line}
	if ctx != nil && ctx.Err() != nil {
		metrics.FailureStage = failStageProbe
		metrics.FailureClass = classifyContext(ctx)
		metrics.FailureDetail = "not attempted: playback request ended before the probe"
		return metrics
	}

	resolved, err := s.resolvePlaylist(ctx, cfg, line.URL, rules.RequestTimeout, playlistResponse, masterFollowFirst)
	if err != nil {
		metrics.FailureStage = failStageProbe
		metrics.FailureClass = classifyProbeFailure(ctx, err, resolved.status)
		if errors.Is(err, ErrPlaylistNotMedia) {
			metrics.FailureClass = failClassBadManifest
		}
		if errors.Is(err, ErrUpstream) || errors.Is(err, ErrTooLarge) {
			metrics.FailureStatus = resolved.status
		}
		if resolved.status >= 400 {
			metrics.FailureKind = mediaFailureKind(resolved.status)
		}
		metrics.FailureDetail = rklog.Redact(err.Error())
		return metrics
	}
	playlist := resolved.Playlist
	metrics.PlaylistOK = true
	metrics.PlaylistURL = resolved.url
	metrics.Playlist = playlist
	metrics.FirstSegmentURL = playlist.Segments[0].URI

	sampleCtx, cancelSample := bounded(ctx, rules.RequestTimeout)
	defer cancelSample()
	ttfb, read, elapsed, kind, sampleErr := s.sampleSegment(sampleCtx, cfg, playlist.Segments[0].URI, rules.SampleBytes, &metrics.FirstSegmentURL)
	metrics.TTFB = ttfb
	metrics.SampleBytes = read
	metrics.SampleElapsed = elapsed
	if sampleErr == nil && elapsed > 0 && read > 0 {
		// The segment proxy judges AES-128 content after decryption. A signature
		// in the bytes received before decryption only contributes to throughput.
		encrypted := playlist.Segments[0].Key.Encrypted()
		metrics.EncryptedSample = encrypted
		switch {
		case encrypted || kind != mediaUnknown:
			metrics.ThroughputKBps = float64(read) / 1024 / elapsed.Seconds()
			metrics.Sampled = true
			metrics.Verified = !encrypted
		default:
			// The size floor passed, yet the body matches no known container:
			// reporting it as measured is exactly the mistake the field case made.
			metrics.FailureStage = failStageSample
			metrics.FailureClass = failClassMediaUnverified
			metrics.FailureDetail = fmt.Sprintf(
				"first segment matched no known media container (%s); the proxy still judges it on playback",
				kind)
		}
	}
	if sampleErr != nil {
		var httpFailure *mediaHTTPError
		// Not disqualifying: the playlist is valid and the proxy may still play
		// it. But a failed sample is *not* a measurement: Sampled stays false, so
		// a partial read (a few bytes then a reset) can no longer produce a
		// flattering throughput number, and the ranking keeps the line in the
		// "untried" group instead of the "measured" one.
		// A canceled sample says nothing about the line, so it is reported as
		// canceled and never becomes failure memory.
		metrics.FailureStage = failStageSample
		metrics.FailureClass = classifySampleFailure(ctx, sampleErr)
		if errors.As(sampleErr, &httpFailure) {
			metrics.FailureClass = failClassHTTPError
			metrics.FailureStatus = httpFailure.status
			metrics.FailureKind = mediaFailureKind(httpFailure.status)
		}
		metrics.FailureDetail = rklog.Redact(sampleErr.Error())
	}
	return metrics
}

// sampleSegment reads up to limit bytes of one segment and measures the first
// byte and the whole read. It does not decrypt: the measurement is about the
// network, and decryption is covered by the segment proxy's own tests. It does
// classify the first bytes (media.go), because a body that is an image or an error
// page is not a media segment no matter what Content-Type the CDN claims.
func (s *Server) sampleSegment(ctx context.Context, cfg cms.Config, target string, limit int64, finalURL *string) (time.Duration, int64, time.Duration, mediaKind, error) {
	if limit <= 0 {
		limit = 1
	}
	started := time.Now()
	resp, _, err := s.fetchResponse(ctx, cfg, target, segmentResponse)
	if err != nil {
		return 0, 0, time.Since(started), mediaUnknown, err
	}
	defer resp.Body.Close()
	if finalURL != nil && resp.Request != nil && resp.Request.URL != nil {
		*finalURL = resp.Request.URL.String()
	}
	contentType := resp.Header.Get("Content-Type")
	rangeEnd, rangeTotal := int64(-1), int64(-1)
	if resp.StatusCode == http.StatusPartialContent {
		// net/http transparently decodes a 206 whose Range request was synthesized
		// by a test transport. parseContentRange accepts the same response facts.
		rawRange := resp.Header.Get("Content-Range")
		start, end, total, ok := parseContentRange(rawRange)
		if !ok || start != 0 || end < start || total >= 0 && total <= end {
			return 0, 0, time.Since(started), mediaUnknown, fmt.Errorf("%w: GET %s: Content-Range must be a valid zero-based prefix", ErrInvalidContentRange, target)
		}
		rangeEnd, rangeTotal = end, total
	}

	buf := make([]byte, 32<<10)
	// sniff keeps the first bytes so the body-level judgement does not need a
	// second request; the measurement itself still discards the payload.
	sniff := make([]byte, 0, mediaSniffBytes)
	var (
		read  int64
		first time.Duration
	)
	for read < limit {
		want := int64(len(buf))
		if remaining := limit - read; remaining < want {
			want = remaining
		}
		n, readErr := resp.Body.Read(buf[:want])
		if n > 0 {
			if first == 0 {
				first = time.Since(started)
			}
			if room := mediaSniffBytes - len(sniff); room > 0 {
				if n < room {
					room = n
				}
				sniff = append(sniff, buf[:room]...)
			}
			read += int64(n)
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			// A 206 with a shorter Content-Length is a complete prefix, not a
			// transport failure. Coverage is validated below against Content-Range.
			if readErr == io.ErrUnexpectedEOF && resp.StatusCode == http.StatusPartialContent {
				break
			}
			// Bytes that already arrived still describe the line; report them
			// with the error so the caller can tell "slow" from "dead".
			return first, read, time.Since(started), mediaUnknown,
				fmt.Errorf("%w: GET %s: read body: %w", ErrUpstream, target, readErr)
		}
	}
	if first == 0 {
		first = time.Since(started)
	}
	kind := sniffSegment(sniff)
	if resp.StatusCode == http.StatusPartialContent {
		expected := min(limit, rangeEnd+1)
		if read < expected {
			return first, read, time.Since(started), kind, fmt.Errorf(
				"%w: GET %s: 206 body ended after %d bytes (want %d bytes of the declared prefix)",
				ErrUpstream, target, read, expected)
		}
		if read > rangeEnd+1 || rangeTotal >= 0 && read > rangeTotal {
			return first, read, time.Since(started), kind, fmt.Errorf("%w: GET %s: body exceeds declared Content-Range", ErrInvalidContentRange, target)
		}
	}
	if resp.StatusCode == http.StatusPartialContent && resp.ContentLength >= 0 && resp.ContentLength != rangeEnd+1 {
		return first, read, time.Since(started), kind, fmt.Errorf("%w: GET %s: Content-Length disagrees with Content-Range", ErrInvalidContentRange, target)
	}
	// Sniff before applying the size floor. A recognized but truncated media
	// sample is retryable (sample_failed); HTML/JPEG/documents and bodies with no
	// recognizable container signature remain not_media.
	if kind == mediaNotMedia || kind == mediaUnknown && (looksLikeErrorPage(contentType) || read < config.MinPlaybackSampleBytes) {
		return first, read, time.Since(started), kind, fmt.Errorf(
			"%w: GET %s: %s", ErrNotMedia, target, describeNonMedia(sniff, contentType))
	}
	if read < config.MinPlaybackSampleBytes {
		return first, read, time.Since(started), kind, fmt.Errorf(
			"%w: GET %s: recognized %s sample ended after %d bytes (want at least %d)",
			ErrUpstream, target, kind, read, config.MinPlaybackSampleBytes)
	}
	return first, read, time.Since(started), kind, nil
}

type mediaHTTPError struct {
	status int
	err    error
}

func mediaFailureKind(status int) string {
	switch status {
	case http.StatusForbidden:
		return "media_forbidden"
	case http.StatusNotFound:
		return "media_not_found"
	case http.StatusTooManyRequests:
		return "media_rate_limited"
	default:
		return "media_http_error"
	}
}

func (e *mediaHTTPError) HTTPStatus() int { return e.status }
func (e *mediaHTTPError) Error() string   { return e.err.Error() }
func (e *mediaHTTPError) Unwrap() error   { return e.err }

func parseContentRange(value string) (start, end, total int64, ok bool) {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, "bytes ") {
		return 0, 0, 0, false
	}
	parts := strings.Split(strings.TrimPrefix(value, "bytes "), "/")
	if len(parts) != 2 {
		return 0, 0, 0, false
	}
	bounds := strings.Split(parts[0], "-")
	if len(bounds) != 2 {
		return 0, 0, 0, false
	}
	var err error
	start, err = strconv.ParseInt(strings.TrimSpace(bounds[0]), 10, 64)
	if err != nil || start < 0 {
		return 0, 0, 0, false
	}
	end, err = strconv.ParseInt(strings.TrimSpace(bounds[1]), 10, 64)
	if err != nil || end < start {
		return 0, 0, 0, false
	}
	if strings.TrimSpace(parts[1]) == "*" {
		total = -1
	} else {
		total, err = strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
		if err != nil || total <= end {
			return 0, 0, 0, false
		}
	}
	return start, end, total, true
}

// looksLikeErrorPage reports a Content-Type that cannot be a media segment.
// Empty or video/* / application/octet-stream are accepted (many CDNs send
// those); the size floor above is the second signal.
func looksLikeErrorPage(contentType string) bool {
	contentType = strings.ToLower(strings.TrimSpace(contentType))
	switch {
	case contentType == "":
		return false
	case strings.HasPrefix(contentType, "text/"):
		return true
	case strings.Contains(contentType, "html"), strings.Contains(contentType, "json"),
		strings.Contains(contentType, "xml"):
		return true
	default:
		return false
	}
}

// classifyProbeFailure is classifyProbeError with the cancellation rule applied:
// when the caller's context is done, the fetch failed because nobody is waiting
// any more, not because the line is broken.
//
// The caller's context (not the per-fetch timeout child) is the one inspected: a
// child deadline means "this line was too slow" and stays a timeout, while a done
// parent means "the request ended".
func classifyProbeFailure(ctx context.Context, err error, status int) string {
	if err == nil {
		return ""
	}
	if ctx != nil && ctx.Err() != nil {
		return classifyContext(ctx)
	}
	return classifyProbeError(err, status)
}

// classifySampleFailure does the same for the first-segment sample.
func classifySampleFailure(ctx context.Context, err error) string {
	return classifyProbeFailure(ctx, err, 0)
}

// classifyProbeError names a failed probe so the failure record says what
// happened without carrying the URL.
func classifyProbeError(err error, status int) string {
	switch {
	case err == nil:
		return ""
	case isTimeoutError(err):
		return failClassTimeout
	case status >= 400 && status < 500:
		return failClassHTTPError
	case status >= 500:
		return failClassHTTPError
	case errors.Is(err, ErrHTMLManifest):
		return failClassHTMLResponse
	case errors.Is(err, ErrNotMedia):
		return failClassNotMedia
	case strings.Contains(err.Error(), ErrBadPlaylist.Error()):
		return failClassBadManifest
	default:
		return failClassSampleFailed
	}
}

// upstreamClient returns the HTTP client used for probing and segments.
func (s *Server) upstreamClient() *http.Client {
	if s != nil && s.Client != nil {
		return s.Client
	}
	return &http.Client{Timeout: DefaultUpstreamTimeout}
}
