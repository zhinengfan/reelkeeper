// Package guard is the only network boundary used by the compiled search plugins.
package guard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"pansou/internal/panwire"
)

var sessions sync.Map
var denied = errors.New("search request refused")

type Session struct {
	ctx       context.Context
	source    panwire.Source
	transport http.RoundTripper
	mu        sync.Mutex
	remaining int64
	requests  int
	status    string
}

// Each ID is scheduled once. Calls in init or outside the source deadline fail closed.
func Start(ctx context.Context, source panwire.Source, transport http.RoundTripper) *Session {
	if transport == nil {
		transport = &http.Transport{
			DialContext:            dialPublic,
			MaxResponseHeaderBytes: 32 << 10,
			TLSHandshakeTimeout:    panwire.SourceTimeout,
			DisableKeepAlives:      true,
		}
	}
	s := &Session{ctx: ctx, source: source, transport: transport, remaining: panwire.MaxBody}
	sessions.Store(source.ID, s)
	return s
}

func (s *Session) Finish() string {
	sessions.CompareAndDelete(s.source.ID, s)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status == "" && s.requests == 0 {
		return panwire.Unavailable
	}
	return s.status
}

func Do(id string, _ *http.Client, original *http.Request) (*http.Response, error) {
	value, ok := sessions.Load(id)
	if !ok {
		return nil, denied
	}
	s := value.(*Session)
	// Serialize subrequests within one source. Four different sources can run at once.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status != "" || s.ctx.Err() != nil {
		return nil, denied
	}
	if s.requests >= 24 || s.remaining <= 0 {
		return s.fail(panwire.Limit)
	}
	if !s.allowed(original) {
		return s.fail(panwire.Restricted)
	}
	s.requests++
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	stop := context.AfterFunc(original.Context(), cancel)
	defer stop()
	req := original.Clone(ctx)
	req.Host = ""
	req.Header = make(http.Header)
	for _, key := range []string{"Accept", "Accept-Language", "Content-Type", "Origin", "Referer", "X-Requested-With", "X-Tsr-Serverfn"} {
		if value := original.Header.Get(key); value != "" {
			req.Header.Set(key, value)
		}
	}
	if cookie := original.Header.Get("Cookie"); s.source.Policy == "guest_session" && cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	req.Header.Set("User-Agent", "ReelKeeper-PanSearch/1")
	// RoundTrip never follows a Location. A parser may read it as a share hint.
	resp, err := s.transport.RoundTrip(req)
	if err != nil {
		switch {
		case ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded):
			return s.fail(panwire.Timeout)
		case errors.Is(err, denied):
			return s.fail(panwire.Restricted)
		default:
			return s.fail(panwire.Unavailable)
		}
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return s.fail(panwire.RateLimited)
	case http.StatusForbidden, http.StatusUnauthorized:
		return s.fail(panwire.Restricted)
	case http.StatusNotFound, http.StatusGone:
		return s.fail(panwire.Invalid)
	}
	if resp.StatusCode >= 400 {
		return s.fail(panwire.Unavailable)
	}
	// The standard Transport negotiated gzip and decodes it before this read.
	if coding := resp.Header.Get("Content-Encoding"); coding != "" && coding != "identity" {
		return s.fail(panwire.Invalid)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, s.remaining+1))
	if int64(len(b)) > s.remaining {
		return s.fail(panwire.Limit)
	}
	if err != nil {
		if ctx.Err() != nil {
			return s.fail(panwire.Timeout)
		}
		return s.fail(panwire.Invalid)
	}
	s.remaining -= int64(len(b))
	resp.Body = io.NopCloser(bytes.NewReader(b))
	resp.ContentLength = int64(len(b))
	return resp, nil
}

func (s *Session) fail(status string) (*http.Response, error) {
	s.status = status
	return nil, denied
}

func (s *Session) allowed(req *http.Request) bool {
	if !s.source.Selectable() || (s.source.Methods != "get" && s.source.Methods != "get+post") {
		return false
	}
	if req.Method != http.MethodGet && (req.Method != http.MethodPost || s.source.Methods != "get+post") {
		return false
	}
	u := req.URL
	if u == nil || u.User != nil || u.Opaque != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return false
	}
	sum := sha256.Sum256([]byte(u.Scheme + "://" + strings.ToLower(u.Host)))
	key := fmt.Sprintf("%x", sum[:8])
	for _, allowed := range strings.Split(s.source.Origins, ",") {
		if key == allowed {
			return true
		}
	}
	return false
}

var globalIPv6 = netip.MustParsePrefix("2000::/3")
var special = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"),
}

func public(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.Zone() != "" || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	if ip.Is6() && !globalIPv6.Contains(ip) {
		return false
	}
	for _, p := range special {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

func dialPublic(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, denied
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		if !public(ip) {
			return nil, denied
		}
	}
	// Dial the checked address, never the name a second time.
	d := net.Dialer{Timeout: 2 * time.Second}
	for _, ip := range ips {
		conn, err := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
	}
	return nil, errors.New("unreachable")
}
