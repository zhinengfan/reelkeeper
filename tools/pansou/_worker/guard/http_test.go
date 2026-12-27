package guard

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pansou/internal/panwire"
)

func fixture(url string) panwire.Source {
	h := sha256.Sum256([]byte(url))
	return panwire.Source{ID: "plugin:fixture", Feature: "search", Policy: "anonymous", Methods: "get", Origins: fmt.Sprintf("%x", h[:8])}
}

func TestNoEgressWithoutSourceAndOrigin(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer srv.Close()
	s := fixture("https://index.example")
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	if _, err := Do(s.ID, nil, req); err == nil {
		t.Fatal("request ran at init")
	}
	session := Start(context.Background(), s, srv.Client().Transport)
	if _, err := Do(s.ID, nil, req); err == nil || session.Finish() != panwire.Restricted {
		t.Fatal("off-list host")
	}
	s = fixture(srv.URL)
	session = Start(context.Background(), s, nil)
	if _, err := Do(s.ID, srv.Client(), req); err == nil || session.Finish() != panwire.Restricted {
		t.Fatal("loopback or plugin transport accepted")
	}
	s.Feature = "direct"
	session = Start(context.Background(), s, srv.Client().Transport)
	req.Method = http.MethodPost
	if _, err := Do(s.ID, nil, req); err == nil || session.Finish() != panwire.Restricted {
		t.Fatal("side effect allowed")
	}
	if calls.Load() != 0 {
		t.Fatal("unexpected origin request")
	}
}

func TestNoRedirectOrForwardedCredentials(t *testing.T) {
	var calls atomic.Int32
	private := []string{"Authorization", "Cookie", "X-Forwarded-For", "Proxy-Authorization", "X-Api-Key", "X-Unknown"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		for _, k := range private {
			if r.Header.Get(k) != "" {
				t.Errorf("forwarded %s", k)
			}
		}
		if r.Header.Get("Accept") != "application/json" {
			t.Error("lost search content negotiation")
		}
		http.Redirect(w, r, "/second", http.StatusFound)
	}))
	defer srv.Close()
	src := fixture(srv.URL)
	s := Start(context.Background(), src, srv.Client().Transport)
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	req.Header.Set("Accept", "application/json")
	for _, k := range private {
		req.Header.Set(k, "fixture")
	}
	resp, err := Do(src.ID, nil, req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if s.Finish() != "" || resp.StatusCode != http.StatusFound || calls.Load() != 1 {
		t.Fatal("followed redirect or lost response")
	}
}

func TestRequestBudgetAndApprovedPost(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost {
			t.Error("lost approved query method")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	src := fixture(srv.URL)
	src.Methods = "get+post"
	session := Start(context.Background(), src, srv.Client().Transport)
	req, _ := http.NewRequest(http.MethodPost, srv.URL, nil)
	for range 24 {
		resp, err := Do(src.ID, nil, req)
		if err != nil {
			t.Fatal("approved query was refused")
		}
		resp.Body.Close()
	}
	if _, err := Do(src.ID, nil, req); err == nil || session.Finish() != panwire.Limit || calls.Load() != 24 {
		t.Fatal("request budget not enforced")
	}
	if _, err := Do(src.ID, nil, req); err == nil {
		t.Fatal("finished source could still make requests")
	}
}

func TestGuestSessionIsLimitedToReviewedSource(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "guest=temporary" || r.Header.Get("Authorization") != "" {
			t.Error("wrong guest credentials")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	src := fixture(srv.URL)
	src.Policy = "guest_session"
	session := Start(context.Background(), src, srv.Client().Transport)
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	req.Header.Set("Cookie", "guest=temporary")
	req.Header.Set("Authorization", "fixture")
	resp, err := Do(src.ID, nil, req)
	if err != nil || session.Finish() != "" {
		t.Fatal("temporary session refused")
	}
	resp.Body.Close()
}

func TestCumulativeDecodedBudget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		writer := gzip.NewWriter(w)
		io.WriteString(writer, strings.Repeat("a", panwire.MaxBody/2+1))
		writer.Close()
	}))
	defer srv.Close()
	src := fixture(srv.URL)
	s := Start(context.Background(), src, srv.Client().Transport)
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	req.Header.Set("Accept-Encoding", "gzip, br")
	resp, err := Do(src.ID, nil, req)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || len(b) != panwire.MaxBody/2+1 {
		t.Fatal("not the decoded body")
	}
	if _, err := Do(src.ID, nil, req); err == nil || s.Finish() != panwire.Limit {
		t.Fatal("decoder exceeded budget across calls")
	}
}

func TestDeadlineAndStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	src := fixture(srv.URL)
	for path, want := range map[string]string{"/fast": panwire.RateLimited, "/slow": panwire.Timeout} {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		s := Start(ctx, src, srv.Client().Transport)
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		_, err := Do(src.ID, nil, req)
		cancel()
		if err == nil || s.Finish() != want {
			t.Errorf("%s: missing %s status", path, want)
		}
	}
}

func TestAddressSpace(t *testing.T) {
	for _, raw := range []string{"0.0.0.0", "10.0.0.5", "100.64.1.2", "127.0.0.1", "169.254.169.254", "192.168.0.1", "198.18.0.1", "203.0.113.1", "224.0.0.1", "240.0.0.1", "::1", "::ffff:127.0.0.1", "fc00::a", "fe80::1", "64:ff9b::7f00:1", "2002:7f00:1::"} {
		if public(netip.MustParseAddr(raw)) {
			t.Errorf("accepted %s", raw)
		}
	}
	for _, raw := range []string{"8.8.8.8", "2600::1"} {
		if !public(netip.MustParseAddr(raw)) {
			t.Error("rejected global address")
		}
	}
}
