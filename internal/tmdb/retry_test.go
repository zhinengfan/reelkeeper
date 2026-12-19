package tmdb

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCancellationBeforeRetry(t *testing.T) {
	for _, endpoint := range []string{"search", "season"} {
		t.Run(endpoint, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			client := New(Config{APIKey: "test-key"})
			calls := 0
			client.http = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				cancel()
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			})}
			var err error
			if endpoint == "search" {
				_, err = client.SearchTV(ctx, "x", 0)
			} else {
				_, err = client.Season(ctx, 1, 1)
			}
			if !errors.Is(err, context.Canceled) || calls != 1 {
				t.Errorf("error=%v calls=%d, want context.Canceled and one request", err, calls)
			}
		})
	}
}

// dropConnection closes the TCP connection before writing any response, which
// is what the production log called "request failed: EOF".
func dropConnection(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		t.Errorf("httptest ResponseWriter does not implement http.Hijacker; cannot simulate EOF")
		return
	}
	connection, _, err := hijacker.Hijack()
	if err != nil {
		t.Errorf("hijack connection: %v", err)
		return
	}
	_ = connection.Close()
}

// Acceptance item 2 (match half): one EOF is retried once, and the second
// response is used.
func TestSearchRetriesOnceAfterConnectionEOF(t *testing.T) {
	var attempts int32
	stub := newSearchStub(t, func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&attempts, 1) == 1 {
			dropConnection(t, w)
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"id":1,"name":"x","first_air_date":"2020-01-01"}]}`))
	})

	results, err := stub.client().SearchTV(context.Background(), "x", 2020)
	if err != nil {
		t.Fatalf("SearchTV after EOF retry: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("results = %+v, want one result", results)
	}
	if got := atomic.LoadInt32(&attempts); got != 2 {
		t.Errorf("attempts = %d, want 2 (one retry after EOF)", got)
	}
}

// A 4xx is a real answer: no retry, otherwise every bad query burns quota.
// (TestNoRetryOn404 in client_test.go already covers this; this test pins the
// exact "only one request" contract next to the retry whitelist.)
func TestSearchDoesNotRetryA4xx(t *testing.T) {
	var attempts int32
	stub := newSearchStub(t, func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&attempts, 1)
		http.NotFound(w, nil)
	})

	if _, err := stub.client().SearchTV(context.Background(), "x", 0); err == nil {
		t.Fatal("SearchTV = nil error, want 404")
	}
	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Errorf("attempts = %d, want 1 (404 must not be retried)", got)
	}
}

// A cancelled caller must stop the retry instead of sleeping for the backoff.
func TestSearchDoesNotRetryACancelledContext(t *testing.T) {
	var attempts int32
	stub := newSearchStub(t, func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&attempts, 1)
		dropConnection(t, w)
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := stub.client().SearchTV(ctx, "x", 0); err == nil {
		t.Fatal("SearchTV = nil error, want a cancellation/transport error")
	}
	if got := atomic.LoadInt32(&attempts); got != 0 {
		t.Errorf("attempts = %d, want 0 for an already-cancelled context", got)
	}
}

// TestRetryableTransportErrorRecordedSamples pins the classification against
// the real connection-layer texts captured on 2026-12-11;
// where the sample text carries a
// typed form, the fixture is the typed error that produces that text, so the
// test fails if a typed check is replaced by prose again.
func TestRetryableTransportErrorRecordedSamples(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantText string // substring of the captured text
		want     bool
	}{
		{
			// §2 #1: "request failed: dial tcp 127.0.0.1:37617: connect: connection refused".
			name:     "dial to a closed port (ECONNREFUSED)",
			err:      &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 37617}, Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)},
			wantText: "connect: connection refused",
			want:     true,
		},
		{
			// §2 #7: "read tcp 127.0.0.1:57406->127.0.0.1:36275: read: connection reset by peer".
			name:     "peer RST mid-request (ECONNRESET)",
			err:      &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)},
			wantText: "read: connection reset by peer",
			want:     true,
		},
		{
			// §2 #8: "write tcp …: use of closed network connection".
			name:     "write on a closed connection (net.ErrClosed)",
			err:      &net.OpError{Op: "write", Net: "tcp", Err: net.ErrClosed},
			wantText: "use of closed network connection",
			want:     true,
		},
		{
			// §2 #F: "dial udp …: i/o timeout" — the typed timeout covers it.
			name:     "resolver i/o timeout (net.Error.Timeout)",
			err:      &net.OpError{Op: "dial", Net: "udp", Err: os.ErrDeadlineExceeded},
			wantText: "i/o timeout",
			want:     true,
		},
		{
			// §2 E/E2: "lookup X on 127.0.0.53:53: server misbehaving" — SERVFAIL
			// is transient (IsTemporary) but not a Timeout(), which is why it used
			// to be classified as permanent.
			name:     "DNS SERVFAIL is transient",
			err:      &net.DNSError{Err: "server misbehaving", Name: "probe.invalid", Server: "127.0.0.53:53", IsTemporary: true},
			wantText: "server misbehaving",
			want:     true,
		},
		{
			// §2 I: "request failed: stream error: stream ID 1; INTERNAL_ERROR;
			// received from peer" — the recorded shape of a CDN/gateway RST_STREAM
			// on the HTTP/2 path TMDB production uses (§2 J).
			name:     "HTTP/2 stream error",
			err:      errors.New("stream error: stream ID 1; INTERNAL_ERROR; received from peer"),
			wantText: "stream error: stream ID 1",
			want:     true,
		},
		{
			// §2 #9: NXDOMAIN is permanent; no host ever appears.
			name:     "DNS NXDOMAIN stays permanent",
			err:      &net.DNSError{Err: "no such host", Name: "probe.invalid", Server: "127.0.0.53:53", IsNotFound: true},
			wantText: "no such host",
			want:     false,
		},
		{
			// §2 A: a certificate problem is a configuration error.
			name:     "self-signed certificate",
			err:      errors.New("tls: failed to verify certificate: x509: certificate signed by unknown authority"),
			wantText: "failed to verify certificate",
			want:     false,
		},
		{
			// §2 C: no shared cipher suite.
			name:     "TLS handshake failure",
			err:      errors.New("remote error: tls: handshake failure"),
			wantText: "handshake failure",
			want:     false,
		},
		{
			// §2 D: protocol version mismatch.
			name:     "TLS protocol version mismatch",
			err:      errors.New("remote error: tls: protocol version not supported"),
			wantText: "protocol version not supported",
			want:     false,
		},
		{
			// §2 #4: https client against a plaintext listener.
			name:     "plaintext peer behind an https URL",
			err:      errors.New("http: server gave HTTP response to HTTPS client"),
			wantText: "server gave HTTP response to HTTPS client",
			want:     false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if !strings.Contains(test.err.Error(), test.wantText) {
				t.Fatalf("fixture text %q does not contain the captured text %q", test.err, test.wantText)
			}
			if got := retryableTransportError(test.err); got != test.want {
				t.Fatalf("retryableTransportError(%v) = %v, want %v", test.err, got, test.want)
			}
		})
	}
}

// TestRetryableTransportErrorRemovedFragments pins the fragments dropped with
// the real samples: prose alone no longer classifies anything. The typed forms
// those entries duplicated (io.EOF, timeouts, ECONNREFUSED, ECONNRESET,
// net.ErrClosed) are covered above; "broken pipe" and the glibc resolver prose
// were never observed (the binary is CGO_ENABLED=0).
func TestRetryableTransportErrorRemovedFragments(t *testing.T) {
	for _, text := range []string{
		"request failed: EOF",
		"read response: unexpected EOF",
		"write tcp 127.0.0.1:50768->127.0.0.1:39381: write: broken pipe",
		"dial tcp: lookup probe.invalid on 127.0.0.1:53: temporary failure in name resolution",
	} {
		if retryableTransportError(errors.New(text)) {
			t.Errorf("retryableTransportError(%q) = true, want false: prose-only fragments were removed", text)
		}
	}
}

// TestRetryableTransportErrorRealErrors keeps the local, reproducible errors:
// the same typed forms the captured samples carry, produced by the real network
// stack rather than a hand-built struct.
func TestRetryableTransportErrorRealErrors(t *testing.T) {
	// Connection refused: dialing a closed local port produces a real
	// *net.OpError ("connect: connection refused").
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := listener.Addr().String()
	listener.Close()
	conn, dialErr := net.Dial("tcp", addr)
	if dialErr == nil {
		conn.Close()
		t.Fatal("dial to a closed port = nil error, want connection refused")
	}
	if !retryableTransportError(dialErr) {
		t.Errorf("connection refused (%v) = not retryable, want retryable", dialErr)
	}
	if !errors.Is(dialErr, syscall.ECONNREFUSED) {
		t.Errorf("connection refused (%v) = not errors.Is(syscall.ECONNREFUSED), want typed", dialErr)
	}

	// A connection used after Close: real "use of closed network connection",
	// typed as net.ErrClosed.
	worker := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer worker.Close()
	conn, err = net.Dial("tcp", worker.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	conn.Close()
	buf := make([]byte, 1)
	readErr := error(nil)
	if _, readErr = conn.Read(buf); readErr == nil {
		t.Fatal("read on a closed connection = nil, want an error")
	} else if !retryableTransportError(readErr) {
		t.Errorf("closed connection (%v) = not retryable, want retryable", readErr)
	}
	if !errors.Is(readErr, net.ErrClosed) {
		t.Errorf("closed connection (%v) = not errors.Is(net.ErrClosed), want typed", readErr)
	}

	// A TLS mismatch is a real, permanent error: capture §2 #4/C/D all land on
	// "not retryable", and retrying would not change a configuration mistake.
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer plain.Close()
	tlsConn, tlsErr := tls.Dial("tcp", plain.Listener.Addr().String(), &tls.Config{ServerName: "example.test"})
	if tlsErr == nil {
		tlsConn.Close()
		t.Fatal("TLS dial to a plain server = nil, want a handshake failure")
	}
	if retryableTransportError(tlsErr) {
		t.Errorf("tls handshake failure (%v) = retryable, want not retryable", tlsErr)
	}

	// A client deadline is a real timeout error (net.Error.Timeout()).
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer slow.Close()
	client := &http.Client{Timeout: 20 * time.Millisecond}
	req, err := http.NewRequest(http.MethodGet, slow.URL, nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if _, timeoutErr := client.Do(req); timeoutErr == nil {
		t.Fatal("timed-out request = nil error, want a timeout")
	} else if !retryableTransportError(timeoutErr) {
		t.Errorf("timeout (%v) = not retryable, want retryable", timeoutErr)
	}

	// The typed boundary: EOF forms are connection failures; cancellation and
	// decode errors are not.
	if !retryableTransportError(io.EOF) || !retryableTransportError(io.ErrUnexpectedEOF) {
		t.Error("EOF forms = not retryable, want retryable")
	}
	if retryableTransportError(context.Canceled) {
		t.Error("context.Canceled = retryable, want not")
	}
	if retryableTransportError(&json.SyntaxError{}) {
		t.Error("decode error = retryable, want not")
	}
}
