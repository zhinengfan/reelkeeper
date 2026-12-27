package cms

// Endpoint mirrors and runtime endpoint health. One stable site key
// (sources.yaml cms[].key) carries an ordered list of API endpoints (original
// plus mirrors); this file is the one place deciding which endpoint a request talks
// to, so every consumer shares one policy instead of its own retry loop. Three
// facts kept apart: a transport failure cools that endpoint for a bounded time;
// missing content is a normal CMS answer that never cools an endpoint; the media
// CDN is a third independent fact — media failures never
// cool an API endpoint. Detail-by-ID depends on identity: a vod_id only means
// something inside its issuing endpoint's ID space — replayed only when
// `shared_id: true`; a shared endpoint answering with a different vod_id is revoked.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Sentinels for fast-failure paths that touch no network.
var (
	// ErrIDSpaceUnconfirmed means a call that needs the site key's vod_id space
	// (detail-by-ID, locator-issuing search) has no endpoint declared to share
	// it. Replaying or issuing an ID on an unconfirmed endpoint could point at
	// another work, so the adapter refuses instead of guessing. Catalogs whose
	// ID space is not shared belong under their own cms[].key.
	ErrIDSpaceUnconfirmed = errors.New("cms: endpoint id space unconfirmed")
	// ErrEndpointsCoolingDown means every eligible endpoint is cooling down and
	// none has come due: the request returns without touching the network.
	ErrEndpointsCoolingDown = errors.New("cms: endpoints cooling down")
	// ErrRecoveryProbeInFlight means the only usable endpoint is a recovering one
	// whose single recovery probe is already held by another request.
	ErrRecoveryProbeInFlight = errors.New("cms: recovery probe in flight")
	ErrEndpointQuota         = errors.New("cms: endpoint request quota exhausted")
)

// Endpoint is one API address of a CMS site.
//
// Endpoints of one site are ordered: the first one is the site's identity
// baseline (the address that defines cms[].key and its vod_id space), and the
// rest are mirrors. Empty Config.Endpoints means "the single api", i.e.
// a configuration without mirrors keeps working unchanged.
type Endpoint struct {
	// API is the AppleCMS JSON API base, e.g. https://mirror.example/api.php/provide/vod/.
	// Query parameters already present here are preserved on every request (some
	// sites carry an API key there).
	API string
	// Referer is this endpoint's real site domain. A mirror usually needs its
	// own domain, not the primary's.
	Referer string
	// SharedID asserts that this endpoint serves the same vod_id space as the
	// site key. Only such endpoints may issue a persisted locator (`site|vod`,
	// written by rk auto / rk episode fetch), receive an old locator's detail
	// request, or answer a category listing whose IDs become discovery dedupe
	// keys. An unconfirmed mirror serves only the stable playback entry's
	// title search (SearchTitles). The identity baseline is implicitly shared;
	// extra endpoints must declare it.
	SharedID bool
}

// referer returns the Referer to send to this endpoint, falling back to the
// endpoint's own origin when the operator left it empty.
func (e Endpoint) referer() string {
	if ref := strings.TrimSpace(e.Referer); ref != "" {
		return ref
	}
	return originOf(e.API)
}

// endpointList returns the effective ordered endpoint list. An explicit
// Endpoints list wins; otherwise the single api is one endpoint that
// shares the site's own ID space by definition.
func (c *Client) endpointList() []Endpoint {
	return c.cfg.EndpointList()
}

// EndpointList returns the effective ordered endpoint list of this config. An
// explicit Endpoints list wins; otherwise the single api is one endpoint that
// shares the site's own ID space by definition.
func (c Config) EndpointList() []Endpoint {
	if len(c.Endpoints) > 0 {
		out := make([]Endpoint, 0, len(c.Endpoints))
		for _, endpoint := range c.Endpoints {
			endpoint.API = strings.TrimSpace(endpoint.API)
			endpoint.Referer = strings.TrimSpace(endpoint.Referer)
			if endpoint.API == "" {
				continue
			}
			out = append(out, endpoint)
		}
		return out
	}
	api := strings.TrimSpace(c.API)
	if api == "" {
		return nil
	}
	return []Endpoint{{API: api, Referer: strings.TrimSpace(c.Referer), SharedID: true}}
}

// EndpointID returns the credential-free identifier of endpoint in this
// configuration. It is a hash of the API base, so it reveals no host, path,
// query or Referer, and it stays stable when endpoints are reordered. The
// playback layer puts it on client-visible URLs (instead of the API base) and
// resolves it back through EndpointByID on the next request.
func (c Config) EndpointID(endpoint Endpoint) (string, bool) {
	api := strings.TrimSpace(endpoint.API)
	if api == "" {
		return "", false
	}
	for _, candidate := range c.EndpointList() {
		if candidate.API == api {
			return endpointID(api), true
		}
	}
	return "", false
}

// EndpointByID resolves a credential-free endpoint identifier to one configured
// endpoint. Only membership can make an unauthenticated URL parameter effective;
// an unknown or ambiguous id is rejected.
func (c Config) EndpointByID(id string) (Endpoint, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return Endpoint{}, false
	}
	var (
		found   Endpoint
		matches int
	)
	for _, candidate := range c.EndpointList() {
		if endpointID(candidate.API) == id {
			found = candidate
			matches++
		}
	}
	if matches != 1 {
		return Endpoint{}, false
	}
	return found, true
}

// EndpointToken is the credential-free identifier of one endpoint, used as the
// endpoint component of the playback line-memory key. It is the same value the
// playback URLs carry as e=, so the segment-failure feedback and the next
// selection agree on which endpoint's CDN failed. An empty endpoint (a line
// with no recorded endpoint) yields "".
func EndpointToken(endpoint Endpoint) string {
	api := strings.TrimSpace(endpoint.API)
	if api == "" {
		return ""
	}
	return endpointID(api)
}

// endpointID is the 8-hex-char credential-free identifier of one API base.
func endpointID(api string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(api)))
	return hex.EncodeToString(sum[:4])
}

// ForEndpoint returns a copy of the configuration pinned to one endpoint: its
// API base and Referer, with no further failover. The playback layer uses it to
// fetch a line (playlist, segment, key) with the Referer and query parameters of
// the endpoint that actually produced the line, rather than the primary's.
func (c Config) ForEndpoint(endpoint Endpoint) Config {
	if strings.TrimSpace(endpoint.API) == "" {
		return c
	}
	pinned := c
	pinned.API = strings.TrimSpace(endpoint.API)
	pinned.Referer = strings.TrimSpace(endpoint.Referer)
	pinned.Endpoints = []Endpoint{{
		API:      pinned.API,
		Referer:  pinned.Referer,
		SharedID: endpoint.SharedID,
	}}
	return pinned
}

// CanReplayID checks the endpoint's membership and current ID declaration.
func (c *Client) CanReplayID(endpoint Endpoint) bool {
	known, ok := c.cfg.EndpointByID(EndpointToken(endpoint))
	if !ok || known != endpoint || !known.SharedID {
		return false
	}
	endpointHealth.mu.Lock()
	defer endpointHealth.mu.Unlock()
	return !endpointHealth.idRevokedLocked(c.site(), endpoint.API)
}

// SharedIDSiblings returns the configured shared-ID siblings of a source
// endpoint that can still issue locators. DetailByID checks each sibling's
// current eligibility, cooldown and recovery slot when it runs.
func (c *Client) SharedIDSiblings(source Endpoint) []Endpoint {
	if !c.CanReplayID(source) {
		return nil
	}

	var siblings []Endpoint
	for _, endpoint := range c.endpointList() {
		if endpoint.API == source.API || !endpoint.SharedID {
			continue
		}
		if _, ok := c.cfg.EndpointByID(EndpointToken(endpoint)); ok {
			siblings = append(siblings, endpoint)
		}
	}
	return siblings
}

// Stage names the CMS call an observation belongs to. Playback fetch failures
// (playlist/segment) are not API stages: they belong to internal/play's line
// health, because an API can be healthy while its media CDN is not.
type Stage string

const (
	StageSearch Stage = "search" // ac=detail&wd=
	StageList   Stage = "list"   // ac=detail&t= / class=
	StageDetail Stage = "detail" // ac=detail&ids=
)

// ErrorKind is the machine-readable half of an endpoint failure. It is recorded
// in the health snapshot so later diagnostics (logs, status) can tell a TLS
// reset from a 403, a timeout, or broken JSON without parsing Chinese prose.
type ErrorKind string

const (
	// KindNetwork means the request did not produce an HTTP response at all
	// (DNS, TCP, TLS/SNI reset, connection reset, EOF).
	KindNetwork ErrorKind = "network"
	// KindCanceled means the caller stopped the request (player hung up or
	// service shutdown). It is never the endpoint's fault: it does not
	// cool, and diagnostics must not confuse it with a network failure.
	KindCanceled ErrorKind = "canceled"
	// KindTimeout means the request (or the caller's budget for it) expired.
	KindTimeout ErrorKind = "timeout"
	// KindAccessDenied means the endpoint answered 401/403. On the production NAS
	// this is the Cloudflare challenge / egress-block signature, so it must cool.
	KindAccessDenied ErrorKind = "access_denied"
	// KindRateLimited means the endpoint answered 429.
	KindRateLimited ErrorKind = "rate_limited"
	// KindUpstreamFailed means the endpoint answered 5xx: an explicit upstream
	// failure, not a semantic answer about the request.
	KindUpstreamFailed ErrorKind = "upstream_failed"
	// KindHTTPStatus means a non-200 status that describes the request, not the
	// endpoint's health (400/404/410/…): parameters and missing content. It is
	// recorded but never cools.
	KindHTTPStatus ErrorKind = "http_status"
	// KindProtocol means an HTTP 200 body that cannot be used, such as broken
	// JSON or an oversized body.
	KindProtocol ErrorKind = "protocol"
	// KindIDMismatch means a shared_id endpoint answered a detail-by-ID request
	// without the requested vod_id: the declared ID space cannot be trusted.
	KindIDMismatch ErrorKind = "id_mismatch"
)

// classifyStatus maps a non-200 HTTP status onto its error kind. The split is
// about attribution: 401/403 (egress block / CF challenge), 429 (throttling) and
// 5xx (upstream failure) are the endpoint's problem and cool; 400/404/410 describe
// the request or missing content and must not.
func classifyStatus(status int) ErrorKind {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return KindAccessDenied
	case status == http.StatusTooManyRequests:
		return KindRateLimited
	case status >= 500:
		return KindUpstreamFailed
	default:
		return KindHTTPStatus
	}
}

// EndpointFailure is one failed attempt against one endpoint, with everything
// later diagnostics need: which endpoint, which stage, which error kind, when,
// and the underlying error (already sanitized; see callJSON).
type EndpointFailure struct {
	Endpoint Endpoint
	Stage    Stage
	Kind     ErrorKind
	At       time.Time
	Err      error
	// Headers contains only the diagnostic whitelist. Response bodies, cookies,
	// Authorization and complete query strings are never retained.
	Headers map[string]string `json:"headers,omitempty"`
}

// UpstreamError is returned for every failed API call, including the common
// single-endpoint case, so FailuresOf can always answer which endpoint/stage/
// kind failed. Its message preserves the original single-attempt text and
// Unwrap preserves errors.Is / errors.As behaviour.
type UpstreamError struct {
	Site     string
	Stage    Stage
	What     string
	Purpose  Purpose
	Attempts []EndpointFailure

	// CoolingDown reports a cooldown that affected this call. NextProbeAt is
	// the earliest known recovery time.
	CoolingDown   bool
	NextProbeAt   time.Time
	CooldownScope string
	// ProbeInFlight is true when the only usable endpoint is recovering and
	// another request already holds its single recovery probe.
	ProbeInFlight  bool
	QuotaExhausted bool
}

func (e *UpstreamError) Error() string {
	switch {
	case len(e.Attempts) == 1:
		// Byte-identical to the pre-aggregation error, so existing messages,
		// tests and errors.Is callers keep working.
		return e.Attempts[0].Err.Error()
	case len(e.Attempts) > 1:
		parts := make([]string, 0, len(e.Attempts))
		for _, attempt := range e.Attempts {
			// Labels are credential-free ids, never the API base or its query.
			parts = append(parts, fmt.Sprintf("endpoint #%s: %v",
				endpointID(attempt.Endpoint.API), attempt.Err))
		}
		return fmt.Sprintf("cms %s: %s: every endpoint failed (%d): %s",
			e.Site, e.What, len(e.Attempts), strings.Join(parts, "; "))
	case e.CoolingDown:
		return fmt.Sprintf("cms %s: %s: endpoint cooling down for %s; next %s recovery probe at %s",
			e.Site, e.What, e.Purpose, e.CooldownScope, e.NextProbeAt.UTC().Format(time.RFC3339))
	case e.ProbeInFlight:
		return fmt.Sprintf("cms %s: %s: a recovery probe is already in flight for the only usable endpoint",
			e.Site, e.What)
	case e.QuotaExhausted:
		return fmt.Sprintf("cms %s: %s: endpoint request quota exhausted for %s", e.Site, e.What, e.Purpose)
	default:
		return fmt.Sprintf("cms %s: %s: no endpoint attempted", e.Site, e.What)
	}
}

// Unwrap returns the last attempt's error so callers can still match
// context.DeadlineExceeded, net.Error and HTTP-status errors (the playback
// classifier depends on it).
func (e *UpstreamError) Unwrap() error {
	if len(e.Attempts) == 0 {
		return nil
	}
	return e.Attempts[len(e.Attempts)-1].Err
}

// Is maps the fast-failure modes onto their sentinels so later diagnostics can
// classify a refused call without parsing the message.
func (e *UpstreamError) Is(target error) bool {
	switch target {
	case ErrEndpointsCoolingDown:
		return e.CoolingDown
	case ErrRecoveryProbeInFlight:
		return e.ProbeInFlight
	case ErrEndpointQuota:
		return e.QuotaExhausted
	default:
		return false
	}
}

// FailuresOf returns the per-endpoint attempts behind err, or nil when err was
// not an aggregated upstream failure. It is the interface later diagnostics use
// to read endpoint/stage/kind without re-parsing the message, and it now covers
// the single-attempt path too (the most common one).
func FailuresOf(err error) []EndpointFailure {
	var upstream *UpstreamError
	if errors.As(err, &upstream) {
		return upstream.Attempts
	}
	return nil
}

// displayError carries a sanitized message while keeping the original cause for
// errors.Is / errors.As (timeouts, TLS errors, context deadlines).
type displayError struct {
	msg string
	err error
}

func (e *displayError) Error() string { return e.msg }
func (e *displayError) Unwrap() error { return e.err }

// upstreamURLPattern matches URLs that appear in Go error strings.
var upstreamURLPattern = regexp.MustCompile(`https?://[^\s"'<>]+`)

// redactUpstreamText strips credentials from one diagnostic string: every URL
// keeps scheme://host/path (bounded) and loses userinfo, query and fragment.
// callJSON never puts upstream response bodies into messages, so this is the
// whole client-facing surface of an endpoint error.
func redactUpstreamText(text string) string {
	return upstreamURLPattern.ReplaceAllStringFunc(text, redactUpstreamURL)
}

// decodeJSONError wraps one envelope decode failure the way every other
// client-facing error is wrapped: the rendered message loses any URL's query
// (redactUpstreamText), while the json error itself stays reachable for
// errors.Is / errors.As (%w, not %s).
func decodeJSONError(site, what string, err error) error {
	wrapped := fmt.Errorf("cms %s: %s: decode JSON: %w", site, what, err)
	return &displayError{msg: redactUpstreamText(wrapped.Error()), err: wrapped}
}

// redactUpstreamURL keeps only scheme://host/path for one raw URL.
func redactUpstreamURL(raw string) string {
	trailing := ""
	for len(raw) > 0 && strings.ContainsRune(":.,;)]}", rune(raw[len(raw)-1])) {
		trailing = string(raw[len(raw)-1]) + trailing
		raw = raw[:len(raw)-1]
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		if idx := strings.Index(raw, "://"); idx >= 0 {
			return raw[:idx+3] + "…" + trailing
		}
		return "…" + trailing
	}
	path := parsed.EscapedPath()
	if len(path) > 120 {
		path = path[:120] + "…"
	}
	out := parsed.Scheme + "://" + parsed.Host + path
	if parsed.RawQuery != "" {
		out += "?…"
	}
	if parsed.Fragment != "" {
		out += "#…"
	}
	return out + trailing
}

// callError carries the classified kind of one failed HTTP call.
type callError struct {
	kind       ErrorKind
	status     int
	err        error
	headers    map[string]string
	retryAfter time.Time
}

func (e *callError) Error() string { return e.err.Error() }
func (e *callError) Unwrap() error { return e.err }

// BackgroundSiteFailure distinguishes a station outage from a bad query.
// A 500 for one title must not suppress another title's playback check.
// Refused admissions are not new attempts.
func BackgroundSiteFailure(err error) (time.Time, bool) {
	var upstream *UpstreamError
	if IsSiteRateLimited(err) && errors.As(err, &upstream) {
		return upstream.NextProbeAt, true
	}
	var retryAfter time.Time
	attempts := FailuresOf(err)
	for _, attempt := range attempts {
		var call *callError
		if !errors.As(attempt.Err, &call) {
			return time.Time{}, false
		}
		switch attempt.Kind {
		case KindNetwork, KindTimeout, KindAccessDenied, KindRateLimited:
		case KindUpstreamFailed:
			switch call.status {
			case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			default:
				return time.Time{}, false
			}
		default:
			return time.Time{}, false
		}
		if call.retryAfter.After(retryAfter) {
			retryAfter = call.retryAfter
		}
	}
	return retryAfter, len(attempts) > 0
}

// apiOutcome is what one endpoint's 200 body meant.
type apiOutcome int

const (
	// apiUsable: the body answers the call. Content absence (an empty search)
	// is usable: the site answered, so the endpoint is healthy and there is no
	// reason to ask another endpoint.
	apiUsable apiOutcome = iota
	// apiAbsent: the body is a valid CMS answer that this endpoint does not have
	// the content for (detail ids= the site does not know). The endpoint stays
	// healthy; the next endpoint may still have it (mirrors synchronise at
	// different times).
	apiAbsent
	// apiUnusable: the body cannot be used (broken JSON, or a detail reply with a
	// contradictory vod_id). That is a protocol failure of this endpoint.
	apiUnusable
)

// errAllAbsent is returned by fetchAPI when every attempted endpoint answered
// "no such content". DetailByID translates it into ErrNotFound.
var errAllAbsent = errors.New("cms: every endpoint reports content absent")

// errIDMismatch marks a detail reply whose vod_id contradicts the requested one;
// fetchAPI records it as KindIDMismatch rather than as generic broken JSON.
var errIDMismatch = errors.New("cms: vod_id mismatch")

// fetchAPI runs one API call with endpoint selection: ordered failover and a
// bounded cooldown. While every eligible endpoint is cooling and not yet due it
// returns ErrEndpointsCoolingDown without a request; once due, each endpoint is
// probed by at most one request per recovery scope. It returns the endpoint
// that answered.
//
// build turns an endpoint into the request URL; a build error is a configuration
// error (empty API base, unparsable URL) and is returned immediately: retrying
// another endpoint would not fix a broken document.
//
// accept inspects a 200 body and decides whether it answers the call. It may
// populate the caller's returned item. fetchAPI records health and ID-space
// evidence from the outcome.
func (c *Client) fetchAPI(
	ctx context.Context,
	stage Stage,
	what string,
	use endpointUse,
	build func(Endpoint) (string, error),
	accept func(body []byte, endpoint Endpoint) (apiOutcome, error),
) (Endpoint, error) {
	if err := ctx.Err(); err != nil {
		return Endpoint{}, err
	}
	endpoints := c.endpointList()
	if len(endpoints) == 0 {
		return Endpoint{}, fmt.Errorf("cms %s: Config.API is empty", c.site())
	}
	call := apiCall{site: c.site(), purpose: c.cfg.Purpose, use: use, query: queryKey{stage, what}}
	upstream := &UpstreamError{Site: call.site, Stage: stage, What: what, Purpose: call.purpose}
	absent := false

	for _, endpoint := range endpoints {
		if err := ctx.Err(); err != nil {
			if len(upstream.Attempts) == 0 {
				return Endpoint{}, err
			}
			break
		}
		attempt, block, err := c.awaitAPIAdmission(ctx, call, endpoint)
		if err != nil {
			return Endpoint{}, err
		}
		if attempt == nil {
			if ctx.Err() != nil {
				return Endpoint{}, ctx.Err()
			}
			if block.action == "" {
				continue // The endpoint cannot serve this ID space.
			}
			endpointHealth.skipped(call, endpoint, physicalEndpointKey(endpoint.API), block)
			if err := ctx.Err(); err != nil && len(upstream.Attempts) == 0 {
				return Endpoint{}, err
			}
			upstream.recordBlock(block)
			continue
		}
		target, err := build(endpoint)
		if err != nil {
			endpointHealth.finish(attempt, false, KindCanceled, nil)
			return Endpoint{}, err
		}
		body, answered, callErr := c.callJSON(ctx, attempt, target)
		var refused *redirectRefusal
		if errors.As(callErr, &refused) {
			endpointHealth.skipped(call, endpoint, refused.key, refused.block)
			endpointHealth.finish(attempt, false, KindCanceled, nil)
			if err := ctx.Err(); err != nil && len(upstream.Attempts) == 0 {
				return Endpoint{}, err
			}
			upstream.recordBlock(refused.block)
			continue
		}
		var kind ErrorKind
		var classified *callError
		if callErr == nil {
			outcome, acceptErr := accept(body, endpoint)
			if outcome != apiUnusable {
				revoked := endpointHealth.finish(attempt, answered, "", nil)
				if revoked && use == useSharedIDEndpoints {
					continue
				}
				if outcome == apiUsable {
					return endpoint, nil
				}
				absent = true
				continue
			}
			kind = KindProtocol
			if errors.Is(acceptErr, errIDMismatch) {
				kind = KindIDMismatch
			}
			callErr = acceptErr
			if callErr == nil {
				callErr = fmt.Errorf("cms %s: %s: unusable response", c.site(), what)
			}
		} else if isCanceledCall(callErr, ctx) {
			kind = KindCanceled
		} else {
			kind = KindNetwork
			if errors.As(callErr, &classified) {
				kind = classified.kind
			}
		}
		if classified != nil && classified.retryAfter.After(time.Time{}) {
			if hop := attempt.egress; hop != nil {
				hop.retryAfter = classified.retryAfter
			}
		}
		retryDeadline := classifiedRetryDeadline(callErr)
		if kind == KindRateLimited {
			// Install the station cooldown before finish releases the site token and
			// wakes waiters; otherwise a queued sibling call can slip through.
			c.gates.cool(call.site, call.purpose, retryDeadline)
		}
		endpointHealth.finish(attempt, answered, kind, callErr)
		failure := EndpointFailure{Endpoint: endpoint, Stage: stage, Kind: kind, At: time.Now(), Err: callErr}
		if classified != nil {
			failure.Headers = classified.headers
		}
		upstream.Attempts = append(upstream.Attempts, failure)
		if ctx.Err() != nil || kind == KindCanceled {
			break
		}
		if kind == KindRateLimited {
			return Endpoint{}, &ErrSiteRateLimited{Err: &UpstreamError{
				Site: call.site, Stage: stage, What: what, Purpose: call.purpose,
				Attempts:    append([]EndpointFailure(nil), upstream.Attempts...),
				CoolingDown: true, NextProbeAt: retryDeadline, CooldownScope: string(scopeEgress),
			}}
		}
	}

	if err := ctx.Err(); err != nil {
		return Endpoint{}, err
	}
	if len(upstream.Attempts) > 0 {
		// Preserve the real request's attribution for a partial failover.
		return Endpoint{}, &UpstreamError{
			Site: call.site, Stage: stage, What: what, Purpose: call.purpose, Attempts: upstream.Attempts,
		}
	}
	if upstream.CoolingDown || upstream.ProbeInFlight || upstream.QuotaExhausted {
		return Endpoint{}, upstream
	}
	if absent {
		return Endpoint{}, errAllAbsent
	}
	if use == useSharedIDEndpoints {
		return Endpoint{}, fmt.Errorf("%w: cms %s: %s: no endpoint is available to replay a vod_id "+
			"(shared_id unconfirmed or the declaration was revoked)", ErrIDSpaceUnconfirmed, c.site(), what)
	}
	return Endpoint{}, errAllAbsent
}

func classifiedRetryDeadline(err error) time.Time {
	var classified *callError
	if errors.As(err, &classified) {
		return classified.retryAfter
	}
	return time.Time{}
}

func (e *UpstreamError) recordBlock(block admissionBlock) {
	switch block.action {
	case ActionCooldown:
		e.CoolingDown = true
		if e.NextProbeAt.IsZero() || block.until.Before(e.NextProbeAt) {
			e.NextProbeAt = block.until
			e.CooldownScope = string(block.scope)
		}
	case ActionProbeBusy:
		e.ProbeInFlight = true
	case ActionQuota:
		e.QuotaExhausted = true
	}
}

// Quota contention can be transient during parallel L1 checks. Wait within the
// caller's budget while healthy, then recheck all gates before claiming a slot.
func (c *Client) awaitAPIAdmission(ctx context.Context, call apiCall, endpoint Endpoint) (*apiAttempt, admissionBlock, error) {
	var gateErr error
	var attempt *apiAttempt
	var block admissionBlock
	try := func(gateCtx context.Context) admissionBlock {
		siteAttempt, err := c.gates.begin(gateCtx, siteGateKey{site: call.site, purpose: call.purpose}, c.cfg.APIPolicy.rate(call.purpose))
		if err != nil {
			if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				gateErr = err
				return admissionBlock{}
			}
			return block
		}
		attempt, block = endpointHealth.begin(call, endpoint)
		if attempt != nil {
			attempt.siteGate = siteAttempt
		} else {
			siteAttempt.release(true)
		}
		return block
	}
	if try(ctx).action == ActionQuota {
		waitCtx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
		defer cancel()
		block = awaitQuota(waitCtx, block, func() admissionBlock { return try(waitCtx) })
	}
	return attempt, block, gateErr
}

func awaitQuota(ctx context.Context, block admissionBlock, retry func() admissionBlock) admissionBlock {
	for block.action == ActionQuota {
		select {
		case <-ctx.Done():
			return block
		case <-block.slotChange:
			if ctx.Err() != nil {
				return block
			}
			block = retry()
		}
	}
	return block
}

type redirectRefusal struct {
	key   string
	block admissionBlock
}

func (e *redirectRefusal) Error() string { return "cms: redirect target refused admission" }

// callJSON performs one bounded CMS JSON GET with endpoint's Referer and the
// browser UA. The boolean records receipt of HTTP headers for egress recovery.
//
// Error messages are safe to show to a player or store in an event: a transport
// error keeps its cause (for errors.Is) behind a message whose URL has lost its
// query/fragment/userinfo, and an HTTP status error never includes the upstream
// response body. The API base can carry an API key as a query parameter, so it must not travel in diagnostics.
func (c *Client) callJSON(ctx context.Context, attempt *apiAttempt, target string) ([]byte, bool, error) {
	// CheckRedirect runs before net/http installs its per-hop deadline. Give
	// admission waiting the same whole-chain budget as the HTTP request.
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	what := attempt.call.query.what
	req, err := c.newRequestWithReferer(ctx, target, attempt.endpoint.referer())
	if err != nil {
		// The request error can carry the endpoint's query (an API key lives
		// there); the message is redacted, the cause stays reachable for
		// errors.Is / errors.As — the same shape as the transport failure below.
		return nil, false, &callError{kind: KindNetwork,
			err: &displayError{
				msg: fmt.Sprintf("cms %s: %s: %s", c.site(), what, redactUpstreamText(err.Error())),
				err: err,
			}}
	}
	req.Header.Set("Accept", "application/json")

	client := *c.hc
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		key := physicalEndpointKey(req.URL.String())
		if prev := attempt.egress; prev != nil && prev.key != key && req.Response != nil {
			// net/http normally closes the previous body after this callback.
			// Close it before freeing its slot and waiting on another endpoint.
			_ = req.Response.Body.Close()
			req.Response.Body = http.NoBody
		}
		try := func() admissionBlock { return endpointHealth.redirect(attempt, key) }
		if block := awaitQuota(ctx, try(), try); block.action != "" {
			return &redirectRefusal{key: key, block: block}
		}
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		var headers map[string]string
		if resp != nil {
			headers = DiagnosticHeaders(resp.Header)
		}
		return nil, resp != nil, &callError{
			kind:    classifyCallError(err),
			headers: headers,
			err: &displayError{
				msg: fmt.Sprintf("cms %s: %s: %s", c.site(), what, redactUpstreamText(err.Error())),
				err: err,
			},
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		// Do not read the body: it is upstream prose and may echo the query or
		// credentials. The status and its attribution are the diagnosis.
		retryAfter := time.Time{}
		now := time.Now()
		if delay, ok := parseRetryAfter(resp.Header.Get("Retry-After"), now); ok {
			retryAfter = now.Add(delay)
		}
		return nil, true, &callError{kind: classifyStatus(resp.StatusCode), status: resp.StatusCode,
			err:     fmt.Errorf("cms %s: %s: HTTP %d", c.site(), what, resp.StatusCode),
			headers: DiagnosticHeaders(resp.Header), retryAfter: retryAfter}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSearchBody+1))
	if err != nil {
		return nil, true, &callError{kind: classifyCallError(err), headers: DiagnosticHeaders(resp.Header),
			err: fmt.Errorf("cms %s: %s: read body: %w", c.site(), what, err)}
	}
	if len(body) > maxSearchBody {
		return nil, true, &callError{kind: KindProtocol, headers: DiagnosticHeaders(resp.Header),
			err: fmt.Errorf("cms %s: %s: response exceeds %d bytes", c.site(), what, maxSearchBody)}
	}
	return body, true, nil
}

// classifyCallError names why an HTTP call failed before a response arrived.
func classifyCallError(err error) ErrorKind {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return KindCanceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return KindTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return KindTimeout
	}
	return KindNetwork
}

// isCanceledCall reports whether a failed call was stopped by the caller rather
// than by the endpoint. A cancellation is not evidence against the endpoint, so
// it neither cools it down nor justifies another attempt.
func isCanceledCall(err error, ctx context.Context) bool {
	if errors.Is(err, context.Canceled) {
		return true
	}
	return ctx != nil && errors.Is(ctx.Err(), context.Canceled)
}

// originOf returns scheme://host/ for an API base, or "" when it cannot be
// parsed. It is the same browser-like fallback Client.referer uses.
func originOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host + "/"
}
