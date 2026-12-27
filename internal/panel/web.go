package panel

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io/fs"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

const (
	sessionCookie = "rk_panel"
	csrfHeader    = "X-CSRF-Token"
	maxFailures   = 5
)

func validateNetwork(opts *Options) error {
	addr, err := netip.ParseAddrPort(opts.Addr)
	if err != nil || addr.Addr().Zone() != "" {
		return errors.New("set a numeric setup listen address and port")
	}
	if opts.HostGateway.IsValid() {
		opts.HostGateway = opts.HostGateway.Unmap()
		if !opts.HostGateway.Is4() || !opts.HostGateway.IsPrivate() || opts.TrustedProxy.IsValid() ||
			opts.TLSConfig != nil || opts.Origin == "" || !addr.Addr().IsUnspecified() || !addr.Addr().Is4() {
			return errors.New("a host gateway requires an IPv4 container listener and a loopback HTTP origin")
		}
	}
	if opts.TrustedProxy.IsValid() {
		opts.TrustedProxy = opts.TrustedProxy.Unmap()
		if opts.TLSConfig != nil || opts.TrustedProxy.IsUnspecified() || opts.TrustedProxy.IsMulticast() || opts.Origin == "" {
			return errors.New("set one trusted HTTPS proxy address and the public HTTPS origin")
		}
	}
	scheme := "http"
	if opts.TLSConfig != nil {
		cfg := opts.TLSConfig.Clone()
		if len(cfg.Certificates) == 0 && cfg.GetCertificate == nil {
			return errors.New("setup HTTPS requires a certificate")
		}
		cfg.MinVersion = max(cfg.MinVersion, tls.VersionTLS12)
		opts.TLSConfig = cfg
		scheme = "https"
	} else if opts.TrustedProxy.IsValid() {
		scheme = "https"
	} else if !addr.Addr().IsLoopback() && !opts.HostGateway.IsValid() {
		return errors.New("non-loopback setup requires TLS or a trusted HTTPS proxy")
	}
	if opts.Origin == "" && !addr.Addr().IsUnspecified() {
		return nil
	}
	u, err := url.Parse(opts.Origin)
	if err != nil || u.Scheme != scheme || u.Hostname() == "" || u.User != nil ||
		u.Path != "" && u.Path != "/" || strings.ContainsAny(opts.Origin, "#?%") || strings.HasSuffix(u.Host, ":") {
		return errors.New("set the public setup origin without a path or credentials")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 || strconv.FormatUint(n, 10) != port {
			return errors.New("invalid public setup port")
		}
	}
	host, _ := netip.ParseAddr(u.Hostname())
	if opts.HostGateway.IsValid() && (!host.IsLoopback() || !host.Is4()) {
		return errors.New("Docker host HTTP is limited to a numeric IPv4 loopback origin")
	}
	if host.IsUnspecified() || (scheme == "http" && !host.IsLoopback() && u.Hostname() != "localhost") {
		return errors.New("use a loopback origin for local HTTP or set up HTTPS")
	}
	opts.Origin = scheme + "://" + strings.ToLower(u.Host)
	return nil
}

func (s *Service) allowed(origin *url.URL, r *http.Request) bool {
	if !strings.EqualFold(r.Host, origin.Host) || len(r.Header.Values("Forwarded")) != 0 {
		return false
	}
	if site := r.Header.Get("Sec-Fetch-Site"); strings.HasPrefix(r.URL.Path, "/api/") && site != "" && site != "same-origin" && site != "none" {
		return false
	}
	origins := r.Header.Values("Origin")
	if r.Method != http.MethodGet || len(origins) != 0 {
		if len(origins) != 1 || origins[0] != origin.String() {
			return false
		}
	}
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	proto := r.Header.Values("X-Forwarded-Proto")
	host := r.Header.Values("X-Forwarded-Host")
	if s.opts.TrustedProxy.IsValid() {
		return peer.Addr().Unmap() == s.opts.TrustedProxy &&
			len(proto) == 1 && proto[0] == "https" &&
			(len(host) == 0 || len(host) == 1 && strings.EqualFold(host[0], origin.Host))
	}
	if len(proto) != 0 || len(host) != 0 || len(r.Header.Values("X-Forwarded-For")) != 0 {
		return false
	}
	if s.opts.HostGateway.IsValid() {
		for key := range r.Header {
			if strings.HasPrefix(strings.ToLower(key), "x-forwarded-") {
				return false
			}
		}
		return r.TLS == nil && origin.Scheme == "http" && peer.Addr().Unmap() == s.opts.HostGateway
	}
	return r.TLS != nil || origin.Scheme == "http" && peer.Addr().IsLoopback()
}

func (s *Service) serveWeb(win *window, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; object-src 'none'; frame-ancestors 'none'; form-action 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	if !s.allowed(win.origin, r) {
		reject(w, http.StatusForbidden)
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/api/") {
		s.asset(w, r)
		return
	}
	if r.URL.Path == "/api/pair" {
		var request struct {
			Code string `json:"code"`
		}
		if readJSON(w, r, 1024, &request) {
			s.pair(win, w, request.Code)
		}
		return
	}
	if !s.authorize(win, w, r) {
		return
	}
	if r.URL.Path != "/api/close" {
		s.admin.ServeHTTP(w, r)
		return
	}
	if !readJSON(w, r, 1024, &struct{}{}) {
		return
	}
	s.mu.Lock()
	if s.window != win {
		s.mu.Unlock()
		reject(w, http.StatusUnauthorized)
		return
	}
	s.stopLocked()
	s.mu.Unlock()
	http.SetCookie(w, win.cookie("", -1))
	respond(w, Status{}, nil)
}

func (s *Service) asset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		reject(w, http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name == "" {
		name = "index.html"
	}
	switch path.Ext(name) {
	case ".html", ".css", ".js", ".svg", ".woff2", ".png", ".ico":
	default:
		reject(w, http.StatusNotFound)
		return
	}
	if !fs.ValidPath(name) {
		reject(w, http.StatusNotFound)
		return
	}
	data, err := fs.ReadFile(s.opts.Assets, name)
	if err != nil {
		reject(w, http.StatusNotFound)
		return
	}
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}

func (win *window) cookie(value string, age int) *http.Cookie {
	return &http.Cookie{
		Name: sessionCookie, Value: value, Path: "/api/", MaxAge: age,
		Secure: win.origin.Scheme == "https", HttpOnly: true, SameSite: http.SameSiteStrictMode,
	}
}

func (s *Service) pair(win *window, w http.ResponseWriter, code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.window != win || !time.Now().Before(win.deadline) || win.code == "" {
		reject(w, http.StatusUnauthorized)
		return
	}
	if win.failures >= maxFailures {
		reject(w, http.StatusTooManyRequests)
		return
	}
	if subtle.ConstantTimeCompare([]byte(code), []byte(win.code)) != 1 {
		win.failures++
		reject(w, http.StatusUnauthorized)
		return
	}
	var tokens [64]byte
	if _, err := rand.Read(tokens[:]); err != nil {
		reject(w, http.StatusServiceUnavailable)
		return
	}
	win.code = ""
	win.session = base64.RawURLEncoding.EncodeToString(tokens[:32])
	win.csrf = base64.RawURLEncoding.EncodeToString(tokens[32:])
	win.expires = time.Now().Add(time.Hour)
	s.touchLocked(win)
	http.SetCookie(w, win.cookie(win.session, 3600))
	respond(w, map[string]string{"csrf": win.csrf}, nil)
}

func (s *Service) authorize(win *window, w http.ResponseWriter, r *http.Request) bool {
	cookie, err := r.Cookie(sessionCookie)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.window != win || !time.Now().Before(win.deadline) || win.session == "" || err != nil ||
		subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(win.session)) != 1 {
		reject(w, http.StatusUnauthorized)
		return false
	}
	if r.Method != http.MethodGet {
		values := r.Header.Values(csrfHeader)
		if len(values) != 1 || subtle.ConstantTimeCompare([]byte(values[0]), []byte(win.csrf)) != 1 {
			reject(w, http.StatusForbidden)
			return false
		}
	}
	s.touchLocked(win)
	if r.Method == http.MethodGet && r.URL.Path == "/api/status" {
		w.Header().Set(csrfHeader, win.csrf)
	}
	return true
}
