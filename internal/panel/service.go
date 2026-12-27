package panel

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	DefaultAddr = "127.0.0.1:7571"
	maxIdle     = 15 * time.Minute
	maxCodeTTL  = 5 * time.Minute
)

type Options struct {
	DataDir      string
	Addr         string
	Origin       string     // Exact public origin, required behind a reverse proxy.
	HostGateway  netip.Addr // Explicit Docker host peer for a loopback-only port mapping.
	TrustedProxy netip.Addr // One HTTPS terminator. It must overwrite X-Forwarded-Proto.
	TLSConfig    *tls.Config
	Assets       fs.FS // Root contains index.html and its local assets.
	IdleTimeout  time.Duration
	CodeTTL      time.Duration
}

type Service struct {
	opts  Options
	admin http.Handler
	local []localServer

	mu     sync.Mutex
	closed bool
	window *window
}

type localServer struct {
	server   *http.Server
	listener net.Listener
}

// Each open owns a listener, pairing code, session, timer and cancellation scope.
type window struct {
	server   *http.Server
	listener net.Listener
	cancel   context.CancelFunc
	origin   *url.URL
	timer    *time.Timer
	deadline time.Time
	expires  time.Time
	code     string
	failures int
	session  string
	csrf     string
}

type sessionKey struct{}

// SessionContext cancels pending account bindings even between browser requests.
// Use the shorter request context for work that ends with the HTTP response.
func SessionContext(ctx context.Context) context.Context {
	if lifetime, ok := ctx.Value(sessionKey{}).(context.Context); ok {
		return lifetime
	}
	return ctx
}

// Start opens only the two local sockets. The web listener is opt-in on every boot.
func Start[D any](opts Options, admin Admin[D], agent Agent) (*Service, error) {
	if opts.DataDir == "" || admin == nil || agent == nil || opts.Assets == nil {
		return nil, errors.New("setup requires a data directory, application and assets")
	}
	if index, err := fs.Stat(opts.Assets, "index.html"); err != nil || !index.Mode().IsRegular() {
		return nil, errors.New("missing setup page")
	}
	if opts.Addr == "" {
		opts.Addr = DefaultAddr
	}
	if opts.IdleTimeout <= 0 || opts.IdleTimeout > maxIdle {
		opts.IdleTimeout = maxIdle
	}
	if opts.CodeTTL <= 0 || opts.CodeTTL > maxCodeTTL {
		opts.CodeTTL = maxCodeTTL
	}
	if err := validateNetwork(&opts); err != nil {
		return nil, err
	}

	s := &Service{opts: opts, admin: adminAPI(admin)}
	control, err := listenLocal(opts.DataDir, controlDir)
	if err != nil {
		return nil, err
	}
	limited, err := listenLocal(opts.DataDir, agentDir)
	if err != nil {
		control.Close()
		return nil, err
	}
	s.local = []localServer{
		{newServer(http.HandlerFunc(s.controlAPI)), control},
		{newServer(agentAPI(agent)), limited},
	}
	for _, endpoint := range s.local {
		go endpoint.server.Serve(endpoint.listener)
	}
	return s, nil
}

func newServer(handler http.Handler) *http.Server {
	return &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      time.Minute,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          log.New(io.Discard, "", 0),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			if r.RequestURI != r.URL.Path || (r.Method == http.MethodGet && r.ContentLength != 0) {
				reject(w, http.StatusBadRequest)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
			defer cancel()
			handler.ServeHTTP(w, r.WithContext(ctx))
		}),
	}
}

// Close stops local control and the web listener. It never stops playback.
func (s *Service) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.stopLocked()
	s.mu.Unlock()
	var err error
	for _, endpoint := range s.local {
		err = errors.Join(err, endpoint.listener.Close(), endpoint.server.Close())
	}
	return err
}

func (s *Service) openLocked() (Opening, error) {
	if s.closed {
		return Opening{}, ErrUnavailable
	}
	n, err := rand.Int(rand.Reader, big.NewInt(100000000))
	if err != nil {
		return Opening{}, ErrUnavailable
	}
	s.stopLocked()
	ln, err := net.Listen("tcp", s.opts.Addr)
	if err != nil {
		return Opening{}, ErrListen
	}
	origin := s.opts.Origin
	if origin == "" {
		scheme := "http"
		if s.opts.TLSConfig != nil {
			scheme = "https"
		}
		origin = scheme + "://" + ln.Addr().String()
	}
	if s.opts.TLSConfig != nil {
		ln = tls.NewListener(ln, s.opts.TLSConfig)
	}
	lifetime, cancel := context.WithCancel(context.Background())
	u, _ := url.Parse(origin) // Validated at startup or constructed from the TCP address.
	// Browser origins omit the default port.
	if u.Scheme == "https" && u.Port() == "443" || u.Scheme == "http" && u.Port() == "80" {
		u.Host = strings.TrimSuffix(u.Host, ":"+u.Port())
	}
	win := &window{
		listener: ln, cancel: cancel, origin: u,
		code: fmt.Sprintf("%08d", n), expires: time.Now().Add(s.opts.CodeTTL),
	}
	win.server = newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.serveWeb(win, w, r)
	}))
	win.server.BaseContext = func(net.Listener) context.Context {
		return context.WithValue(lifetime, sessionKey{}, lifetime)
	}
	s.window = win
	s.touchLocked(win)
	go func() {
		_ = win.server.Serve(ln)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.window == win {
			s.stopLocked()
		}
	}()
	return Opening{URL: u.String(), Code: win.code, ExpiresAt: win.deadline}, nil
}

func (s *Service) touchLocked(win *window) {
	win.deadline = time.Now().Add(s.opts.IdleTimeout)
	if win.expires.Before(win.deadline) {
		win.deadline = win.expires
	}
	if win.timer == nil {
		win.timer = time.AfterFunc(time.Until(win.deadline), func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.window == win && !time.Now().Before(win.deadline) {
				s.stopLocked()
			}
		})
	} else {
		win.timer.Reset(time.Until(win.deadline))
	}
}

func (s *Service) stopLocked() {
	win := s.window
	if win == nil {
		return
	}
	s.window = nil
	win.timer.Stop()
	win.cancel()
	win.listener.Close()
	// Release the port before replying to /api/close, but let that response finish.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if win.server.Shutdown(ctx) != nil {
			win.server.Close()
		}
	}()
}
