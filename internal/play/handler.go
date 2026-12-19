package play

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	selector "github.com/zhinengfan/reelkeeper/internal/select"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

const (
	// DefaultMaxPlaylistBytes bounds an upstream playlist. Real playlists are
	// tens to hundreds of KB; 16 MiB leaves room for a whole season list.
	DefaultMaxPlaylistBytes int64 = 16 << 20
	// DefaultMaxSegmentBytes bounds one decrypted segment. A 10-second TS
	// segment is a few MB; the limit keeps a hostile body out of memory.
	DefaultMaxSegmentBytes int64 = 32 << 20
	// DefaultUpstreamTimeout bounds one upstream request.
	DefaultUpstreamTimeout = 30 * time.Second
	// DefaultKeyTTL bounds how long a downloaded AES key is reused.
	DefaultKeyTTL = 30 * time.Minute

	mimePlaylist = "application/vnd.apple.mpegurl"
	mimeTS       = "video/mp2t"

	// desktopUA mirrors internal/source/cms. CMS origin servers reject Go's
	// default user agent, and segment CDNs inherit the same policy.
	desktopUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

// SiteResolver maps the "site" query parameter to the CMS configuration that
// supplies the Referer and API base for upstream requests. The boolean is
// false for an unknown site, which the handler turns into a 404.
type SiteResolver func(site string) (cms.Config, bool)

// Server serves the playback endpoints: /health, /hls and /seg.ts.
type Server struct {
	Resolve SiteResolver
	// CMSPurpose identifies the caller of a dedicated verifier. A server
	// serving player traffic leaves it unset and uses playback.
	CMSPurpose cms.Purpose
	// NewClient builds the CMS client used for playback probing and playback
	// verification. Nil means cms.New. Tests inject it to control timeouts;
	// production leaves it nil.
	NewClient func(cms.Config) *cms.Client
	// Client fetches upstream playlists, segments, and keys. Nil means an
	// http.Client with DefaultUpstreamTimeout.
	Client *http.Client
	// Keys caches AES-128 keys by URL and Referer. Nil means a cache with DefaultKeyTTL.
	Keys *KeyCache
	// MaxPlaylistBytes and MaxSegmentBytes bound upstream response bodies.
	// Zero means the corresponding Default.
	MaxPlaylistBytes int64
	MaxSegmentBytes  int64

	// --- the stable /hls?tmdb= entry ----------------------------------------

	// Sites is the enabled CMS site table (sources.yaml cms[] with alive: true).
	// An empty table makes playback answer
	// "no_sites" without touching the network.
	Sites []cms.Config
	// LookupTitle resolves TMDB id → work identity from the registry. Nil means
	// this process has no registry access and playback answers 503.
	LookupTitle TitleLookup
	// EpisodeAirDate resolves the persisted broadcast date ("YYYYMMDD") of one
	// episode coordinate. It reads registry.episode.air_date and
	// must never fetch metadata: playback uses stored coordinates only. Nil (or an
	// empty answer) leaves the target without a date, which the locator reports as
	// date_unmapped instead of guessing.
	EpisodeAirDate EpisodeAirDateLookup
	// Selection is the CMS rule set (selection.cms.yaml). Nil means the
	// built-in CMS defaults.
	Selection *selector.Rules
	// SelectionError is set when selection.cms.yaml exists but cannot be loaded.
	// The stable entry then answers 503 (class selection_rules_invalid) instead of
	// silently scoring with defaults.
	SelectionError error
	// Playback is the sources.yaml playback: block. The zero value is valid and
	// resolves to the documented defaults.
	Playback config.PlaybackRules
	// Events records play.failed rows. Nil means "log only"; the handler says so
	// instead of pretending the failure was persisted.
	Events EventSink
	// Logger receives the structured playback lines. Nil means rklog.Default().
	Logger *rklog.Logger

	// cache is the bounded selection/health memory, created at mount time.
	cache   *playCache
	startup *startupFlights
	cms     *cms.Client
	cmsMu   sync.Mutex
}

// NewServer returns a Server with production defaults.
func NewServer(resolve SiteResolver) *Server {
	return &Server{
		Resolve:          resolve,
		Client:           &http.Client{Timeout: DefaultUpstreamTimeout},
		Keys:             NewKeyCache(DefaultKeyTTL),
		MaxPlaylistBytes: DefaultMaxPlaylistBytes,
		MaxSegmentBytes:  DefaultMaxSegmentBytes,
		cache:            newPlayCache(config.DefaultPlaybackCacheTTL, config.DefaultPlaybackFailureTTL),
		cms:              cms.New(cms.Config{}),
	}
}

// Handler returns the HTTP handler for the playback endpoints. Mount it at the
// server root; /health, /hls and /seg.ts are absolute paths.
func (s *Server) Handler() http.Handler {
	// Fill zero-value defaults once at mount time, not per request, so the
	// handler stays race-free when used from multiple goroutines.
	if s.Client == nil {
		s.Client = &http.Client{Timeout: DefaultUpstreamTimeout}
	}
	if s.Keys == nil {
		s.Keys = NewKeyCache(DefaultKeyTTL)
	}
	if s.MaxPlaylistBytes <= 0 {
		s.MaxPlaylistBytes = DefaultMaxPlaylistBytes
	}
	if s.MaxSegmentBytes <= 0 {
		s.MaxSegmentBytes = DefaultMaxSegmentBytes
	}
	if s.Logger == nil {
		s.Logger = rklog.Default()
	}
	// The playback memories are per-server state; mounting the handler more than
	// once on the same Server would reset them, which is fine (they are caches).
	rules := s.Playback.WithDefaults()
	s.cache = newPlayCache(rules.EffectiveCacheTTL(), rules.EffectiveFailureTTL())
	s.startup = &startupFlights{}
	s.cmsMu.Lock()
	if s.cms == nil {
		s.cms = cms.New(cms.Config{})
	}
	s.cmsMu.Unlock()

	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/hls", s.handleHLS)
	mux.HandleFunc("/seg.ts", s.handleSegment)
	return withCORS(mux)
}

// withCORS adds the headers browser players need to every response, including
// errors and HEAD probes.
func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "*")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if !allowGetHead(w, r) {
		return
	}
	const body = "ok"
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = io.WriteString(w, body)
	}
}

func writePlaylistBody(w http.ResponseWriter, r *http.Request, rewritten string) {
	w.Header().Set("Content-Type", mimePlaylist)
	w.Header().Set("Content-Length", strconv.Itoa(len(rewritten)))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = io.WriteString(w, rewritten)
	}
}

// handleSegment fetches one upstream segment, decrypts it when a key is
// present, and returns plain MPEG-TS. HEAD performs the same work as GET so
// the response headers (especially Content-Length) are identical.
func (s *Server) handleSegment(w http.ResponseWriter, r *http.Request) {
	if !allowGetHead(w, r) {
		return
	}

	query := r.URL.Query()
	target := strings.TrimSpace(query.Get("u"))
	site := query.Get("site")
	keyURL := strings.TrimSpace(query.Get("k"))
	ivText := strings.TrimSpace(query.Get("iv"))
	msText := strings.TrimSpace(query.Get("ms"))

	if target == "" {
		writeError(w, r, http.StatusBadRequest, "missing u parameter")
		return
	}
	if !isHTTPURL(target) {
		writeError(w, r, http.StatusBadRequest, "u must be an absolute http(s) URL")
		return
	}

	cfg, ok := s.siteOrFail(w, r, site)
	if !ok {
		return
	}
	// e= names the CMS endpoint that produced the playlist. It is validated
	// against the configured endpoint list, so a caller can only select an
	// endpoint the operator configured (and never inject a Referer or API base).
	// The same id scopes the line failure memory: two endpoints of one site can
	// serve the same vod/line/episode from different CDNs.
	cfg, endpointID := endpointFromID(cfg, query.Get("e"))

	// ln identifies the line that produced the playlist this segment came from
	// and scopes cooldown to that line.
	// The value comes from an unauthenticated query parameter, so only a
	// well-formed key naming a configured site is recorded: random
	// ln values must not create memory entries.
	lineKey := strings.TrimSpace(query.Get("ln"))
	if lineKey != "" && !s.knownLineKey(lineKey) {
		lineKey = ""
	}

	var seq int64
	if msText != "" {
		n, err := strconv.ParseInt(msText, 10, 64)
		if err != nil || n < 0 {
			writeError(w, r, http.StatusBadRequest, "invalid ms parameter")
			return
		}
		seq = n
	}

	// Client-side parameters are validated before any upstream work and never touch
	// the line memory: a broken player must not demote a good line, and a bad request
	// must not even cost the CDN a fetch.
	var iv []byte
	if keyURL != "" {
		if !isHTTPURL(keyURL) {
			writeError(w, r, http.StatusBadRequest, "k must be an absolute http(s) URL")
			return
		}
		if ivText != "" {
			parsedIV, ivErr := ParseIVHex(ivText)
			if ivErr != nil {
				writeError(w, r, http.StatusBadRequest, ivErr.Error())
				return
			}
			iv = parsedIV
		} else {
			// HLS default: media sequence as a 128-bit big-endian integer.
			iv = DefaultIV(seq)
		}
	}

	body, err := s.fetchSegmentWithRetries(r.Context(), cfg, target, lineKey, endpointID)
	if err != nil {
		s.fail(w, r, err)
		return
	}

	if keyURL != "" {
		key, keyErr := s.Keys.Get(r.Context(), keyURL, refererFor(cfg), func(ctx context.Context) ([]byte, error) {
			return s.fetchKey(ctx, cfg, keyURL)
		})
		if keyErr != nil {
			// The key host is an upstream dependency of this line, so this is a real
			// failure of the line: recorded with a stable class, redacted, so the next
			// selection can demote it.
			s.recordSegmentFailure(lineKey, endpointID, classifyKeyFailure(r.Context(), keyErr), keyErr)
			s.fail(w, r, keyErr)
			return
		}

		plain, decryptErr := DecryptAES128(key, iv, body)
		if decryptErr != nil {
			s.recordSegmentFailure(lineKey, endpointID, failClassDecryptFailed, decryptErr)
			s.fail(w, r, decryptErr)
			return
		}
		body = plain
	}

	// The bytes decide, not the CDN's headers: a playlist whose segments announce
	// video/mp2t and are JPEG images played as a black screen (field evidence
	// 9ef09dc). The judgement runs after decryption, so encrypted segments are
	// checked as the player will receive them.
	kind := sniffSegment(body)
	if kind == mediaNotMedia {
		err := fmt.Errorf("%w: %s", ErrNotMedia, describeNonMedia(body, ""))
		s.recordSegmentFailure(lineKey, endpointID, failClassNotMedia, err)
		s.fail(w, r, err)
		return
	}

	// Only now is the segment known good: the bytes arrived *and* they survived key
	// lookup, decryption and the content judgement. Recording the success earlier
	// (at the first 200) let a JPEG or a stale ciphertext wipe a reliable failure
	// record. An unrecognized container is passed through for compatibility but
	// proves nothing about the content, so it never clears that record either.
	if kind != mediaUnknown && lineKey != "" {
		// A verified segment clears the failure record of *this endpoint's* line
		// only; another endpoint with the same vod/line keeps its own record.
		s.cache.noteSuccess(scopedLineKey(lineKey, endpointID))
	}
	if kind == mediaUnknown {
		// Passed through for compatibility (an unsupported container, or bytes that
		// survived decryption as garbage). Reported so a black screen has a trace,
		// but it neither clears nor creates a failure record: unprovable is not false.
		s.logJSON("playback.segment_unverified", map[string]any{
			"line":     lineKey,
			"endpoint": endpointID,
			"bytes":    len(body),
		})
	}

	w.Header().Set("Content-Type", mimeTS)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(body)
	}
}

// knownLineKey reports whether ln names a line of a configured site. The format is
// lineKey()'s "site|vodID|line|episode".
func (s *Server) knownLineKey(key string) bool {
	if !validLineKey(key) {
		return false
	}
	_, ok := s.siteConfig(lineKeyPartDecode(strings.SplitN(key, "|", 2)[0]))
	return ok
}

// fetchSegmentWithRetries fetches one segment with a bounded number of
// attempts. Every attempt reuses the same upstream URL: an HLS segment from
// another site/line is not a substitute for the requested one (different edit,
// different timestamps — RFC 8216 §6.2.4), so a cross-line retry would corrupt
// playback rather than fix it.
//
// The attempt count is playback.segment_attempts (default 2 = one retry). A 4xx
// is not retried: the address is wrong, and hammering it only wastes the
// player's time. Results feed the in-memory line health so the next
// /hls?tmdb= request demotes a line that just failed for real.
//
// A cancellation is not such a result. When the player hangs up (channel switch,
// stopped video) or the process is stopping, the attempt fails for a reason that
// has nothing to do with the line: it is reported as `playback.segment_canceled`
// and never becomes failure memory, so a switch-away cannot demote a healthy line.
//
// A successful fetch is *not* a successful segment: lineKey is used here only to
// report failures. The caller records the success after the key lookup, the
// decryption and the content judgement (handleSegment).
func (s *Server) fetchSegmentWithRetries(ctx context.Context, cfg cms.Config, target, lineKey, endpointID string) ([]byte, error) {
	attempts := s.playbackRules().SegmentAttempts
	if attempts <= 0 {
		attempts = 1
	}

	var (
		// lastErr / lastStatus describe the last failure that was the line's own
		// (an answer or a real transport fault), as opposed to the caller leaving.
		lastErr     error
		lastStatus  int
		canceledErr error
	)
	for attempt := 1; attempt <= attempts; attempt++ {
		body, status, err := s.fetchSegmentBody(ctx, cfg, target)
		if err == nil {
			// Fetching bytes proves nothing yet: the caller records success only
			// after the key lookup, the decryption and the content judgement.
			return body, nil
		}
		if ctx.Err() != nil {
			canceledErr = err
			break
		}
		lastErr, lastStatus = err, status
		if status >= 400 && status < 500 {
			break
		}
	}

	if lastErr == nil {
		// Every attempt was cut short by the caller: nothing here says the line is
		// broken. (The failure memory refuses the canceled class too; memory.go.)
		cause := canceledErr
		if cause == nil {
			cause = ctx.Err()
		}
		if cause == nil {
			cause = context.Canceled
		}
		s.logJSON("playback.segment_canceled", map[string]any{
			"line":     lineKey,
			"endpoint": endpointID,
			"class":    classifyContext(ctx),
			"error":    rklog.Redact(errText(cause)),
		})
		return nil, cause
	}

	s.recordSegmentFailure(lineKey, endpointID, classifyProbeError(lastErr, lastStatus), lastErr)
	return nil, lastErr
}

// recordSegmentFailure writes one real segment failure into the line memory and the
// structured log, so the next /hls?tmdb= request demotes the line. Cancellations
// never reach the memory — they are not the line's fault (memory.go refuses that
// class too, and this function reports them as a cancellation, not a failure).
func (s *Server) recordSegmentFailure(lineKey, endpointID, class string, err error) {
	if lineKey == "" {
		return
	}
	if class == failClassCanceled {
		s.logJSON("playback.segment_canceled", map[string]any{
			"line":     lineKey,
			"endpoint": endpointID,
			"class":    class,
			"error":    rklog.Redact(errText(err)),
		})
		return
	}
	s.cache.noteFailure(scopedLineKey(lineKey, endpointID), class)
	payload := map[string]any{
		"line":     lineKey,
		"endpoint": endpointID,
		"class":    class,
		"error":    rklog.Redact(errText(err)),
	}
	var httpFailure *mediaHTTPError
	if errors.As(err, &httpFailure) {
		payload["status"] = httpFailure.status
		payload["kind"] = mediaFailureKind(httpFailure.status)
	}
	s.logJSON("playback.segment_failed", payload)
}

// classifyKeyFailure names a failed key lookup with a stable class. The key URL and
// the key bytes never appear in it, and the classes do not depend on the error text:
// key_failed (the key host answered, but not with a usable key) and timeout keep
// their meaning, while a cancelled request stays a cancellation.
func classifyKeyFailure(ctx context.Context, err error) string {
	switch {
	case err == nil:
		return ""
	case ctx != nil && ctx.Err() != nil:
		return classifyContext(ctx)
	case isTimeoutError(err):
		return failClassTimeout
	default:
		return failClassKeyFailed
	}
}

// fetchSegmentBody performs one bounded segment GET with the site's Referer and
// returns the HTTP status alongside the error so retries can skip 4xx.
func (s *Server) fetchSegmentBody(ctx context.Context, cfg cms.Config, target string) ([]byte, int, error) {
	resp, status, err := s.fetchResponse(ctx, cfg, target, segmentResponse)
	if err != nil {
		return nil, status, err
	}
	limit := s.MaxSegmentBytes
	if limit <= 0 {
		limit = DefaultMaxSegmentBytes
	}
	body, err := readBody(resp, limit)
	if err != nil {
		return nil, status, err
	}
	if resp.StatusCode == http.StatusPartialContent {
		start, end, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || start != 0 || total <= 0 || end != total-1 || int64(len(body)) != total || (resp.ContentLength >= 0 && resp.ContentLength != total) {
			return nil, resp.StatusCode, fmt.Errorf("%w: GET %s: HTTP 206 does not contain the complete segment", ErrInvalidContentRange, target)
		}
	}
	return body, resp.StatusCode, nil
}

// errText renders one error for a log line without inventing a nil case.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// fetchKey downloads and validates one AES-128 key.
func (s *Server) fetchKey(ctx context.Context, cfg cms.Config, keyURL string) ([]byte, error) {
	resp, _, err := s.fetchResponse(ctx, cfg, keyURL, keyResponse)
	if err != nil {
		return nil, err
	}
	body, err := readBody(resp, maxKeyBytes)
	if err != nil {
		return nil, err
	}
	return normalizeKey(body)
}

// siteOrFail resolves site and writes the matching 400/404 itself.
func (s *Server) siteOrFail(w http.ResponseWriter, r *http.Request, site string) (cms.Config, bool) {
	if s.Resolve != nil {
		if cfg, ok := s.Resolve(site); ok {
			return cfg, true
		}
	}
	if strings.TrimSpace(site) == "" {
		writeError(w, r, http.StatusBadRequest, "missing site parameter")
	} else {
		writeError(w, r, http.StatusNotFound, fmt.Sprintf("unknown site %q", site))
	}
	return cms.Config{}, false
}

// fail maps a fetch/parse/decrypt error to a short 502. It never leaves an
// empty 200 behind. The body is redacted: it is client-visible, and upstream
// playlist URLs are commonly signed while CMS API bases may carry an API key.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	writeError(w, r, http.StatusBadGateway, rklog.Redact(err.Error()))
}

// endpointFromID pins cfg to the configured endpoint named by the credential-free
// id e=. It returns cfg unchanged (and an empty id) when e= is missing or not one
// of the site's endpoints. The parameter comes from an unauthenticated URL, so
// only configuration membership can make it effective.
func endpointFromID(cfg cms.Config, id string) (cms.Config, string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return cfg, ""
	}
	endpoint, ok := cfg.EndpointByID(id)
	if !ok {
		return cfg, ""
	}
	canonical, _ := cfg.EndpointID(endpoint)
	return cfg.ForEndpoint(endpoint), canonical
}

// refererFor returns the Referer CMS sites expect. It mirrors
// internal/source/cms: an explicit Referer wins, otherwise the API origin is a
// reasonable browser-like fallback.
func refererFor(cfg cms.Config) string {
	if cfg.Referer != "" {
		return cfg.Referer
	}
	u, err := url.Parse(cfg.API)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host + "/"
}

// selfBase reconstructs the externally visible base URL of this endpoint,
// honouring reverse-proxy headers.
func selfBase(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		scheme = strings.TrimSpace(strings.Split(proto, ",")[0])
	}
	host := r.Host
	if forwarded := r.Header.Get("X-Forwarded-Host"); forwarded != "" {
		host = strings.TrimSpace(strings.Split(forwarded, ",")[0])
	}
	return scheme + "://" + host
}

// isHTTPURL accepts only absolute http(s) URLs. The play endpoint is
// unauthenticated by necessity (飞牛 calls it directly), so at least the URL
// scheme is constrained.
func isHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	switch u.Scheme {
	case "http", "https":
		return true
	default:
		return false
	}
}

// allowGetHead writes a 405 for other methods and reports whether to proceed.
func allowGetHead(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	w.Header().Set("Allow", "GET, HEAD, OPTIONS")
	writeError(w, r, http.StatusMethodNotAllowed, "method not allowed")
	return false
}

// writeError writes a short plain-text error. For HEAD the body is omitted but
// the headers are identical to GET.
func writeError(w http.ResponseWriter, r *http.Request, status int, message string) {
	body := message + "\n"
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, body)
	}
}
