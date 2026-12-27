package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/fntv"
)

// TestWriteScanFailureJSONEncodeFailureIsSaidOutLoud: same rule as rules_apply —
// an unencodable --json failure report must be said out loud on stderr, never
// pass as silence (the exit code is already non-zero).
func TestWriteScanFailureJSONEncodeFailureIsSaidOutLoud(t *testing.T) {
	var stderr bytes.Buffer
	writeScanFailure(failingWriter{}, &stderr, scanTriggerResult{Error: "request_failed"}, true)
	if !strings.Contains(stderr.String(), "encode JSON report") {
		t.Errorf("stderr does not name the encode failure: %s", stderr.String())
	}
}

func scanTestSources(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sources.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write sources.yaml: %v", err)
	}
	return path
}

func setTestAuthX(t *testing.T) {
	t.Helper()
	t.Setenv(fntv.AuthXSaltEnv, "fixture-salt")
	t.Setenv(fntv.AuthXAPIKeyEnv, "fixture-key")
}

// TestScanTriggerWithoutTokenFailsAndNeverPretendsSuccess:
// the inotify hint must be present and the command must return an error
// (which makes cobra exit non-zero). It must not call the network either.
func TestScanTriggerWithoutTokenFailsAndNeverPretendsSuccess(t *testing.T) {
	t.Setenv("FNTV_TOKEN", "")
	t.Setenv("FNTV_BASE", "")
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, `{"code":0,"data":true}`)
	}))
	defer server.Close()

	var out, errOut bytes.Buffer
	err := runScanTrigger(context.Background(), &scanTriggerOptions{
		base:        server.URL,
		sourcesPath: filepath.Join(t.TempDir(), "missing.yaml"),
		timeout:     time.Second,
	}, &out, &errOut, false)
	if err == nil {
		t.Fatal("scan trigger succeeded without FNTV_TOKEN")
	}
	if !strings.Contains(err.Error(), scanMissingTokenHint) {
		t.Fatalf("error = %q, want the inotify hint %q", err, scanMissingTokenHint)
	}
	if hits.Load() != 0 {
		t.Fatalf("requests = %d, want 0 without a token", hits.Load())
	}
}

func TestScanTriggerWithoutTokenJSONDocument(t *testing.T) {
	t.Setenv("FNTV_TOKEN", "")
	t.Setenv("FNTV_BASE", "")

	var out, errOut bytes.Buffer
	err := runScanTrigger(context.Background(), &scanTriggerOptions{
		base:        "http://127.0.0.1:1",
		sourcesPath: filepath.Join(t.TempDir(), "missing.yaml"),
		timeout:     100 * time.Millisecond,
	}, &out, &errOut, true)
	if err == nil {
		t.Fatal("scan trigger succeeded without FNTV_TOKEN")
	}
	var result scanTriggerResult
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("decode JSON: %v\n%s", err, out.String())
	}
	if result.Triggered {
		t.Error("json triggered = true without a token")
	}
	if result.Libraries != 0 {
		t.Errorf("json libraries = %d, want 0", result.Libraries)
	}
	if result.Error != "missing_token" {
		t.Errorf("json error = %q, want missing_token", result.Error)
	}
	if !strings.Contains(result.Hint, "via inotify") {
		t.Errorf("json hint = %q, want the inotify fallback", result.Hint)
	}
}

// TestScanTriggerAllVerifiesAuthHeaders: the mock checks every
// authx field (nonce range, millisecond timestamp, signature shape) plus the
// token headers, and the success document reports the real library count.
func TestScanTriggerAllVerifiesAuthHeaders(t *testing.T) {
	setTestAuthX(t)
	t.Setenv("FNTV_TOKEN", "tok-ops-123")
	t.Setenv("FNTV_BASE", "")

	var listHits, scanHits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v/api/v1/mdb/list":
			listHits.Add(1)
			assertScanAuthHeaders(t, r, "tok-ops-123")
			_, _ = io.WriteString(w, `{"code":0,"data":[{"guid":"a"},{"guid":"b"},{"guid":"c"}]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v/api/v1/mdb/scanall":
			scanHits.Add(1)
			assertScanAuthHeaders(t, r, "tok-ops-123")
			body, _ := io.ReadAll(io.LimitReader(r.Body, 64))
			if len(body) != 0 {
				t.Errorf("scanall body = %q, want an empty body", body)
			}
			_, _ = io.WriteString(w, `{"code":0,"data":true}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	var out, errOut bytes.Buffer
	err := runScanTrigger(context.Background(), &scanTriggerOptions{
		base:        server.URL,
		sourcesPath: filepath.Join(t.TempDir(), "missing.yaml"),
		timeout:     2 * time.Second,
	}, &out, &errOut, true)
	if err != nil {
		t.Fatalf("scan trigger: %v (stderr: %s)", err, errOut.String())
	}
	if listHits.Load() != 1 || scanHits.Load() != 1 {
		t.Fatalf("requests list=%d scan=%d, want 1/1", listHits.Load(), scanHits.Load())
	}

	var result scanTriggerResult
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("decode JSON: %v\n%s", err, out.String())
	}
	var human bytes.Buffer
	err = runScanTrigger(context.Background(), &scanTriggerOptions{base: server.URL, sourcesPath: filepath.Join(t.TempDir(), "missing.yaml"), timeout: 2 * time.Second}, &human, &errOut, false)
	if err != nil || !strings.Contains(human.String(), "request accepted") || !strings.Contains(human.String(), "Progress is not monitored") || listHits.Load() != 2 || scanHits.Load() != 2 {
		t.Fatalf("%s %v", human.String(), err)
	}
	if !result.Triggered || result.Libraries != 3 || result.Scope != "all" {
		t.Fatalf("result = %+v, want triggered=true libraries=3 scope=all", result)
	}
	if strings.Contains(out.String(), "tok-ops-123") || strings.Contains(errOut.String(), "tok-ops-123") {
		t.Fatal("command output leaks FNTV_TOKEN")
	}
}

func TestScanTriggerLibraryUsesGUIDOnly(t *testing.T) {
	setTestAuthX(t)
	t.Setenv("FNTV_TOKEN", "tok-ops-123")
	t.Setenv("FNTV_BASE", "")

	var listHits, scanHits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v/api/v1/mdb/list":
			listHits.Add(1)
			_, _ = io.WriteString(w, `{"code":0,"data":[]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v/api/v1/mdb/scan/1579e75a-guid":
			scanHits.Add(1)
			assertScanAuthHeaders(t, r, "tok-ops-123")
			body, _ := io.ReadAll(io.LimitReader(r.Body, 128))
			if string(body) != `{"guid":"1579e75a-guid"}` {
				t.Errorf("scan body = %q, want the bundle's {guid} payload", body)
			}
			_, _ = io.WriteString(w, `{"code":0,"data":true}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	var out, errOut bytes.Buffer
	err := runScanTrigger(context.Background(), &scanTriggerOptions{
		library:     "1579e75a-guid",
		base:        server.URL,
		sourcesPath: filepath.Join(t.TempDir(), "missing.yaml"),
		timeout:     2 * time.Second,
	}, &out, &errOut, true)
	if err != nil {
		t.Fatalf("scan trigger --library: %v (stderr: %s)", err, errOut.String())
	}
	if listHits.Load() != 0 {
		t.Errorf("mdb/list requests = %d, want 0 for --library", listHits.Load())
	}
	if scanHits.Load() != 1 {
		t.Errorf("scan requests = %d, want 1", scanHits.Load())
	}

	var result scanTriggerResult
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("decode JSON: %v\n%s", err, out.String())
	}
	if !result.Triggered || result.Libraries != 1 || result.Scope != "library" ||
		result.LibraryGUID != "1579e75a-guid" {
		t.Fatalf("result = %+v, want one library scan of the given guid", result)
	}
}

// TestScanTriggerAuthFailedSuggestsExpiredToken.
func TestScanTriggerAuthFailedSuggestsExpiredToken(t *testing.T) {
	setTestAuthX(t)
	t.Setenv("FNTV_TOKEN", "expired-token-value")
	t.Setenv("FNTV_BASE", "")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"code":0,"data":[{"guid":"a"}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"code":5000,"msg":"Auth Failed"}`)
	}))
	defer server.Close()

	for _, asJSON := range []bool{false, true} {
		t.Run(map[bool]string{false: "human", true: "json"}[asJSON], func(t *testing.T) {
			var out, errOut bytes.Buffer
			err := runScanTrigger(context.Background(), &scanTriggerOptions{
				base:        server.URL,
				sourcesPath: filepath.Join(t.TempDir(), "missing.yaml"),
				timeout:     2 * time.Second,
			}, &out, &errOut, asJSON)
			if err == nil {
				t.Fatal("scan trigger succeeded against Auth Failed")
			}
			if !strings.Contains(err.Error(), "may have expired") {
				t.Fatalf("error = %q, want a token-expired hint", err)
			}
			if !strings.Contains(err.Error(), "Auth Failed") {
				t.Fatalf("error = %q, want the upstream message", err)
			}
			if strings.Contains(err.Error(), "expired-token-value") ||
				strings.Contains(out.String(), "expired-token-value") {
				t.Fatal("output leaks FNTV_TOKEN")
			}
			if asJSON {
				var result scanTriggerResult
				if err := json.Unmarshal(out.Bytes(), &result); err != nil {
					t.Fatalf("decode JSON: %v\n%s", err, out.String())
				}
				if result.Triggered || result.Error != "auth_failed" ||
					!strings.Contains(result.Hint, "may have expired") {
					t.Fatalf("json failure = %+v, want auth_failed + expired hint", result)
				}
			}
		})
	}
}

func TestResolveScanBasePrecedence(t *testing.T) {
	sourcesPath := scanTestSources(t, "fntv:\n  base: http://from-yaml:8005\n")
	t.Setenv("FNTV_BASE", "http://from-env:8005")

	base, _ := resolveScanBase(&scanTriggerOptions{
		base:        "http://from-flag:8005",
		sourcesPath: sourcesPath,
	})
	if base != "http://from-flag:8005" {
		t.Errorf("base = %q, want the --base flag to win", base)
	}

	base, _ = resolveScanBase(&scanTriggerOptions{sourcesPath: sourcesPath})
	if base != "http://from-env:8005" {
		t.Errorf("base = %q, want the environment to override sources.yaml", base)
	}

	base, _ = resolveScanBase(&scanTriggerOptions{
		sourcesPath: filepath.Join(t.TempDir(), "missing.yaml"),
	})
	if base != "http://from-env:8005" {
		t.Errorf("base = %q, want FNTV_BASE to win over the default", base)
	}

	t.Setenv("FNTV_BASE", "")
	base, _ = resolveScanBase(&scanTriggerOptions{sourcesPath: sourcesPath})
	if base != "http://from-yaml:8005" {
		t.Errorf("base = %q, want sources.yaml to win over the default", base)
	}
	base, _ = resolveScanBase(&scanTriggerOptions{
		sourcesPath: filepath.Join(t.TempDir(), "missing.yaml"),
	})
	if base != fntv.DefaultBase {
		t.Errorf("base = %q, want the default %q", base, fntv.DefaultBase)
	}
}

// assertScanAuthHeaders validates the appendix-A header set. The exact md5
// vector is pinned in internal/fntv's tests; here the mock checks every
// field's shape and range, which is what a real server would reject first.
func assertScanAuthHeaders(t *testing.T, r *http.Request, token string) {
	t.Helper()
	if got := r.Header.Get("authorization"); got != token {
		t.Errorf("authorization = %q, want the FNTV_TOKEN value", got)
	}
	if got := r.Header.Get("Cookie"); got != "Trim-MC-token="+token {
		t.Errorf("Cookie = %q, want Trim-MC-token", got)
	}
	if got := r.Header.Get("x-trim-client"); got != "web" {
		t.Errorf("x-trim-client = %q, want web", got)
	}
	if got := r.Header.Get("x-trim-client-version"); got != "631" {
		t.Errorf("x-trim-client-version = %q, want 631", got)
	}

	header := r.Header.Get("authx")
	if header == "" {
		t.Fatal("authx header is missing")
	}
	values, err := url.ParseQuery(header)
	if err != nil {
		t.Fatalf("parse authx %q: %v", header, err)
	}
	nonce, err := strconv.ParseInt(values.Get("nonce"), 10, 64)
	if err != nil || nonce < 100000 || nonce > 999999 {
		t.Errorf("authx nonce = %q, want 100000..999999", values.Get("nonce"))
	}
	timestamp := values.Get("timestamp")
	if len(timestamp) != 13 {
		t.Errorf("authx timestamp = %q, want 13-digit milliseconds", timestamp)
	} else if ts, err := strconv.ParseInt(timestamp, 10, 64); err != nil {
		t.Errorf("parse timestamp %q: %v", timestamp, err)
	} else if delta := time.Since(time.UnixMilli(ts)); delta > time.Minute || delta < -time.Minute {
		t.Errorf("authx timestamp %d is %v from now, want milliseconds", ts, delta)
	}
	sign := values.Get("sign")
	if len(sign) != 32 || strings.Trim(sign, "0123456789abcdef") != "" {
		t.Errorf("authx sign = %q, want 32 lowercase hex characters", sign)
	}
}
