package cms

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// APIRate is a station-wide token bucket plus an in-flight limit. A zero value
// means the purpose keeps the existing physical endpoint quota.
type APIRate struct {
	Burst          int
	RefillInterval time.Duration
	MaxInFlight    int
}

// APIPolicy isolates playback admission from background work at the same site.
type APIPolicy struct {
	Playback   APIRate
	Background APIRate
}

func (p APIPolicy) rate(purpose Purpose) APIRate {
	if purpose == PurposeBackground {
		return p.Background
	}
	return p.Playback
}

type siteGateKey struct {
	site    string
	purpose Purpose
}

type siteGate struct {
	rate    APIRate
	tokens  float64
	updated time.Time
	active  int
	until   time.Time
	change  chan struct{}
	stop    chan struct{}
}

// siteGateRegistry belongs to a Server or auto-round cache scope, never the
// package. Every endpoint of one site+purpose therefore shares one admission
// decision while different sites and purposes remain independent.
type siteGateRegistry struct {
	mu     sync.Mutex
	sites  map[siteGateKey]*siteGate
	paused map[string]bool
	now    func() time.Time
	closed bool
}

func newSiteGateRegistry() *siteGateRegistry {
	return &siteGateRegistry{sites: make(map[siteGateKey]*siteGate), now: time.Now}
}

func (r *siteGateRegistry) close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	gates := make([]*siteGate, 0, len(r.sites))
	for _, gate := range r.sites {
		gates = append(gates, gate)
	}
	r.sites = make(map[siteGateKey]*siteGate)
	r.mu.Unlock()
	for _, gate := range gates {
		close(gate.stop)
	}
}

// PauseBackground skips the site for the rest of this auto round, including
// stable URL verification. Player requests use a separate admission policy.
func (r *siteGateRegistry) PauseBackground(site string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.paused == nil {
		r.paused = make(map[string]bool)
	}
	r.paused[site] = true
}

func (r *siteGateRegistry) begin(ctx context.Context, key siteGateKey, policy APIRate) (*siteAttempt, error) {
	if r == nil {
		return nil, nil
	}
	if key.purpose == PurposeBackground {
		r.mu.Lock()
		paused := r.paused[key.site]
		r.mu.Unlock()
		if paused {
			return nil, ErrEndpointsCoolingDown
		}
	}
	if policy.Burst <= 0 || policy.RefillInterval <= 0 || policy.MaxInFlight <= 0 {
		return nil, nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return nil, context.Canceled
		}
		now := r.now()
		gate := r.sites[key]
		if gate == nil {
			gate = &siteGate{rate: policy, tokens: float64(policy.Burst), updated: now, stop: make(chan struct{})}
			r.sites[key] = gate
		}
		if gate.rate != policy {
			// Configuration reloads create a new cache/gate scope; this fallback
			// keeps direct programmatic clients from retaining an obsolete bucket.
			gate.rate, gate.tokens, gate.updated = policy, float64(policy.Burst), now
		}
		gate.refillLocked(now)
		if gate.until.After(now) {
			if gate.change == nil {
				gate.change = make(chan struct{})
			}
			stop := gate.stop
			delay := gate.until.Sub(now)
			r.mu.Unlock()
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-stop:
				timer.Stop()
				return nil, context.Canceled
			case <-timer.C:
			}
			continue
		}
		if gate.active < gate.rate.MaxInFlight && gate.tokens >= 1 {
			gate.tokens--
			gate.active++
			r.mu.Unlock()
			return &siteAttempt{registry: r, key: key}, nil
		}
		if gate.change == nil {
			gate.change = make(chan struct{})
		}
		change, stop := gate.change, gate.stop
		paced := gate.active < gate.rate.MaxInFlight && gate.tokens < 1
		delay := gate.updated.Add(gate.rate.RefillInterval).Sub(r.now())
		if delay < time.Millisecond {
			delay = time.Millisecond
		}
		r.mu.Unlock()

		if !paced {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-stop:
				return nil, context.Canceled
			case <-change:
			}
			continue
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-stop:
			timer.Stop()
			return nil, context.Canceled
		case <-change:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (g *siteGate) refillLocked(now time.Time) {
	if now.Before(g.updated) {
		now = g.updated
	}
	steps := now.Sub(g.updated) / g.rate.RefillInterval
	if steps <= 0 {
		return
	}
	g.tokens = min(float64(g.rate.Burst), g.tokens+float64(steps))
	g.updated = g.updated.Add(time.Duration(steps) * g.rate.RefillInterval)
}

type siteAttempt struct {
	registry *siteGateRegistry
	key      siteGateKey
	once     sync.Once
}

func (a *siteAttempt) finish() { a.release(false) }

func (a *siteAttempt) release(refund bool) {
	if a == nil || a.registry == nil {
		return
	}
	a.once.Do(func() {
		a.registry.mu.Lock()
		gate := a.registry.sites[a.key]
		if gate != nil {
			gate.active--
			if refund {
				gate.refillLocked(a.registry.now())
				gate.tokens = min(float64(gate.rate.Burst), gate.tokens+1)
			}
			if gate.change != nil {
				close(gate.change)
				gate.change = nil
			}
		}
		a.registry.mu.Unlock()
	})
}

func (r *siteGateRegistry) cool(site string, purpose Purpose, until time.Time) {
	if r == nil {
		return
	}
	r.mu.Lock()
	gate := r.sites[siteGateKey{site: site, purpose: purpose}]
	if gate != nil && until.After(gate.until) {
		gate.until = until
	}
	r.mu.Unlock()
}

func parseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	const maxRetryAfterSeconds = int64((1<<63 - 1) / int64(time.Second))
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 && seconds <= maxRetryAfterSeconds {
		return time.Duration(seconds) * time.Second, true
	}
	when, err := http.ParseTime(value)
	if err != nil || when.IsZero() {
		return 0, false
	}
	if when.After(now) {
		return when.Sub(now), true
	}
	return 0, false
}

// DiagnosticHeaders copies only the documented non-secret rate-limit headers.
// It deliberately has no access to cookies, Authorization, the request query or
// the response body.
func DiagnosticHeaders(header map[string][]string) map[string]string {
	out := make(map[string]string)
	for key, values := range header {
		lower := strings.ToLower(key)
		allowed := lower == "retry-after" || lower == "cf-mitigated" || lower == "cf-ray" ||
			lower == "server" || lower == "content-type" || strings.HasPrefix(lower, "ratelimit-") ||
			strings.HasPrefix(lower, "x-ratelimit-")
		if allowed && len(values) > 0 {
			out[lower] = values[0]
		}
	}
	return out
}

// SiteGateRegistry is the instance-owned station gate scope shared by an auto
// round or playback server. Its implementation remains private to the adapter.
type SiteGateRegistry = siteGateRegistry

func NewSiteGateRegistry() *SiteGateRegistry { return newSiteGateRegistry() }

func (r *SiteGateRegistry) Close() { r.close() }

// ErrSiteRateLimited preserves the original error while marking a logical call
// that must not continue to a sibling endpoint.
type ErrSiteRateLimited struct{ Err error }

func (e *ErrSiteRateLimited) Error() string { return e.Err.Error() }
func (e *ErrSiteRateLimited) Unwrap() error { return e.Err }

func IsSiteRateLimited(err error) bool {
	var limited *ErrSiteRateLimited
	return errors.As(err, &limited)
}
