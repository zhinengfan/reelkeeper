package fntv

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

var fixtureSigning = SigningConfig{Salt: "fixture-salt", APIKey: "fixture-key"}

func setSigningEnv(t *testing.T) {
	t.Helper()
	t.Setenv(AuthXSaltEnv, fixtureSigning.Salt)
	t.Setenv(AuthXAPIKeyEnv, fixtureSigning.APIKey)
}

// The empty POST body and millisecond timestamp are part of this known vector.
func TestSignatureMatchesAppendixAKnownVector(t *testing.T) {
	got := signature(fixtureSigning, http.MethodPost, "/v/api/v1/mdb/scanall", 123456, 1729600000000, nil)
	const want = "4c2c7d32acc6cc9e5810951b2ed80c1f"
	if got != want {
		t.Fatalf("signature = %s, want %s", got, want)
	}
}

// TestHashGETQueryMatchesBundleSemantics pins the GET canonicalization copied
// from the real bundle: keys sorted, decoded key=value pairs joined with "&".
// ?b=2&a=hello+world therefore hashes "a=hello world&b=2".
func TestHashGETQueryMatchesBundleSemantics(t *testing.T) {
	const path = "/v/api/v1/mdb/list?b=2&a=hello+world"
	const want = "10b568a211868babfe108d20fef5c7f6"
	if got := hashGETQuery(path); got != want {
		t.Fatalf("hashGETQuery(%q) = %s, want %s", path, got, want)
	}
	if got := hashGETQuery("/v/api/v1/mdb/list"); got != "d41d8cd98f00b204e9800998ecf8427e" {
		t.Fatalf("hashGETQuery(no query) = %s, want md5(empty)", got)
	}

	// The signature joins the pathname only; the query is represented by the
	// hash. A naive implementation that joins path?query would fail here.
	got := signature(fixtureSigning, http.MethodGet, "/v/api/v1/mdb/list?b=2&a=hello+world",
		123456, 1729600000000, nil)
	const wantSign = "64e7025224fd91d78e2cc7549d0b12d7"
	if got != wantSign {
		t.Fatalf("GET signature = %s, want %s (pathname without query in the join)", got, wantSign)
	}
}

// TestAuthxHeaderFields proves the header carries a nonce in the bundle's
// range, a 13-digit millisecond timestamp, and a signature over exactly those
// values. The expected signature is recomputed here without calling
// signature(), so a bug in the helper cannot hide itself.
func TestAuthxHeaderFields(t *testing.T) {
	const path = "/v/api/v1/mdb/scanall"

	header := authxHeader(fixtureSigning, http.MethodPost, path, nil)
	values, err := url.ParseQuery(header)
	if err != nil {
		t.Fatalf("parse authx %q: %v", header, err)
	}
	nonce, err := strconv.ParseInt(values.Get("nonce"), 10, 64)
	if err != nil || nonce < 100000 || nonce > 999999 {
		t.Fatalf("nonce = %q, want 100000..999999", values.Get("nonce"))
	}
	timestamp := values.Get("timestamp")
	if len(timestamp) != 13 {
		t.Fatalf("timestamp = %q, want 13-digit milliseconds", timestamp)
	}
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		t.Fatalf("parse timestamp %q: %v", timestamp, err)
	}
	if delta := time.Since(time.UnixMilli(ts)); delta > time.Minute || delta < -time.Minute {
		t.Fatalf("timestamp %d is %v away from now, want milliseconds", ts, delta)
	}

	bodySum := md5.Sum(nil)
	raw := strings.Join([]string{
		fixtureSigning.Salt,
		path,
		values.Get("nonce"),
		timestamp,
		hex.EncodeToString(bodySum[:]),
		fixtureSigning.APIKey,
	}, "_")
	want := md5.Sum([]byte(raw))
	if got := values.Get("sign"); got != hex.EncodeToString(want[:]) {
		t.Fatalf("sign = %s, want %x for %q", got, want, raw)
	}
}

func TestScanAllSendsTokenAndSignature(t *testing.T) {
	var seen *http.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != pathScanAll {
			t.Errorf("request = %s %s, want POST %s", r.Method, r.URL.Path, pathScanAll)
		}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 64))
		if len(body) != 0 {
			t.Errorf("body = %q, want an empty body for scanall", body)
		}
		if got := r.Header.Get("authorization"); got != "tok-123" {
			t.Errorf("authorization = %q", got)
		}
		if got := r.Header.Get("Cookie"); got != "Trim-MC-token=tok-123" {
			t.Errorf("Cookie = %q", got)
		}
		if got := r.Header.Get("x-trim-client"); got != "web" {
			t.Errorf("x-trim-client = %q", got)
		}
		if got := r.Header.Get("x-trim-client-version"); got != "631" {
			t.Errorf("x-trim-client-version = %q", got)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q", got)
		}
		if r.Header.Get("authx") == "" {
			t.Error("authx header is empty")
		}
		seen = r
		_, _ = io.WriteString(w, `{"code":0,"data":true}`)
	}))
	defer server.Close()

	setSigningEnv(t)
	client := New(Config{BaseURL: server.URL, Token: "tok-123", Timeout: 2 * time.Second})
	if err := client.ScanAll(context.Background()); err != nil {
		t.Fatalf("ScanAll: %v", err)
	}
	if seen == nil {
		t.Fatal("server never saw a request")
	}
}

func TestScanLibraryEscapesGUID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if want := pathScanLibrary + "1579e75a"; r.URL.Path != want {
			t.Errorf("path = %q, want %q", r.URL.Path, want)
		}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 128))
		if string(body) != `{"guid":"1579e75a"}` {
			t.Errorf("body = %q, want the bundle's {guid} payload", body)
		}
		_, _ = io.WriteString(w, `{"code":0,"data":true}`)
	}))
	defer server.Close()

	setSigningEnv(t)
	client := New(Config{BaseURL: server.URL, Token: "tok"})
	if err := client.ScanLibrary(context.Background(), " 1579e75a "); err != nil {
		t.Fatalf("ScanLibrary: %v", err)
	}
}

func TestScanWithoutTokenNeverCallsTheNetwork(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		_, _ = io.WriteString(w, `{"code":0,"data":true}`)
	}))
	defer server.Close()

	client := New(Config{BaseURL: server.URL})
	if err := client.ScanAll(context.Background()); !errors.Is(err, ErrTokenMissing) {
		t.Fatalf("ScanAll error = %v, want ErrTokenMissing", err)
	}
	if err := client.ScanLibrary(context.Background(), "guid"); !errors.Is(err, ErrTokenMissing) {
		t.Fatalf("ScanLibrary error = %v, want ErrTokenMissing", err)
	}
	if requests != 0 {
		t.Fatalf("requests = %d, want 0 without a token", requests)
	}
}

func TestScanWithoutSigningKeyNeverCallsTheNetwork(t *testing.T) {
	t.Setenv(AuthXSaltEnv, "fixture-salt")
	t.Setenv(AuthXAPIKeyEnv, "")
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("scan made a request without signing configuration")
	}))
	defer server.Close()

	client := New(Config{BaseURL: server.URL, Token: "fixture-token"})
	err := client.ScanAll(context.Background())
	if !errors.Is(err, ErrSigningConfigMissing) || !strings.Contains(err.Error(), AuthXAPIKeyEnv) {
		t.Fatalf("ScanAll error = %v, want missing %s", err, AuthXAPIKeyEnv)
	}
}

func TestScanAuthFailedIsRecognized(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{name: "code in JSON", status: http.StatusOK, body: `{"code":5000,"msg":"Auth Failed"}`},
		{name: "401 code only", status: http.StatusOK, body: `{"code":401}`},
		{name: "message only", status: http.StatusOK, body: `{"message":"Auth Failed"}`},
		{name: "http 401", status: http.StatusUnauthorized, body: `{"code":401,"msg":"unauthorized"}`},
		{name: "http 403", status: http.StatusForbidden, body: `forbidden`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.body)
			}))
			defer server.Close()

			setSigningEnv(t)
			client := New(Config{BaseURL: server.URL, Token: "expired-token"})
			err := client.ScanAll(context.Background())
			if !errors.Is(err, ErrAuthFailed) {
				t.Fatalf("error = %v, want ErrAuthFailed", err)
			}
			if strings.Contains(err.Error(), "expired-token") {
				t.Fatalf("error leaks the token: %v", err)
			}
		})
	}
}

func TestScanInvalidSignIsNotReportedAsExpiredToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"code":5000,"msg":"invalid sign"}`)
	}))
	defer server.Close()

	setSigningEnv(t)
	client := New(Config{BaseURL: server.URL, Token: "tok"})
	err := client.ScanAll(context.Background())
	if err == nil {
		t.Fatal("ScanAll succeeded against invalid sign")
	}
	if errors.Is(err, ErrAuthFailed) {
		t.Fatalf("invalid sign was misreported as auth failure: %v", err)
	}
	if !strings.Contains(err.Error(), "invalid sign") {
		t.Fatalf("error = %v, want the upstream message", err)
	}
}

func TestScanRejectsNonJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "<html>not the API</html>")
	}))
	defer server.Close()

	setSigningEnv(t)
	client := New(Config{BaseURL: server.URL, Token: "tok"})
	err := client.ScanAll(context.Background())
	if err == nil || !strings.Contains(err.Error(), "expected JSON") {
		t.Fatalf("error = %v, want a not-JSON error", err)
	}
}

func TestScanRequiresSuccessCode(t *testing.T) {
	setSigningEnv(t)
	for _, tc := range []struct {
		body string
		ok   bool
	}{
		{body: `null`},
		{body: `{}`},
		{body: `{"code":null}`},
		{body: `{"error":"service unavailable"}`},
		{body: `{"code":0}`, ok: true},
		{body: `{"code":200}`, ok: true},
	} {
		t.Run(tc.body, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				io.WriteString(w, tc.body)
			}))
			defer server.Close()

			client := New(Config{BaseURL: server.URL, Token: "fixture-token"})
			if err := client.ScanAll(context.Background()); (err == nil) != tc.ok {
				t.Fatalf("ScanAll with %s returned %v, want success=%t", tc.body, err, tc.ok)
			}
		})
	}
}

func TestIncompleteHTTPErrorBody(t *testing.T) {
	setSigningEnv(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusServiceUnavailable)
		} else {
			w.WriteHeader(http.StatusUnauthorized)
		}
		io.WriteString(w, "offline")
	}))
	defer server.Close()

	client := New(Config{BaseURL: server.URL, Token: "fixture-token"})
	health, err := client.Health(context.Background())
	if health == nil || health.OK || health.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("Health = %+v, err = %v, want HTTP 503", health, err)
	}
	if err := client.ScanAll(context.Background()); !errors.Is(err, ErrAuthFailed) {
		t.Errorf("ScanAll error = %v, want ErrAuthFailed for HTTP 401", err)
	}
}

func TestHealthNeedsNoTokenOrSignature(t *testing.T) {
	var sawAuth bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Errorf("path = %q, want /health", r.URL.Path)
		}
		if r.Header.Get("authx") != "" || r.Header.Get("authorization") != "" ||
			r.Header.Get("Cookie") != "" {
			sawAuth = true
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<!doctype html><title>飞牛</title>")
	}))
	defer server.Close()

	client := New(Config{BaseURL: server.URL, Token: "tok-that-must-not-be-sent"})
	health, err := client.Health(context.Background())
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	if !health.OK || health.StatusCode != http.StatusOK {
		t.Fatalf("health = %+v, want ok", health)
	}
	if sawAuth {
		t.Fatal("/health must not carry the token or authx header")
	}
}

func TestHealthHTTPFailureIsReportedNotReturnedAsError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "down")
	}))
	defer server.Close()

	health, err := New(Config{BaseURL: server.URL}).Health(context.Background())
	if err != nil {
		t.Fatalf("Health returned a transport error for HTTP 503: %v", err)
	}
	if health.OK || health.StatusCode != http.StatusServiceUnavailable || health.Detail != "down" {
		t.Fatalf("health = %+v, want OK=false with the body as detail", health)
	}
}

func TestHealthTransportErrorIncludesURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	base := server.URL
	server.Close()

	health, err := New(Config{BaseURL: base, Timeout: 200 * time.Millisecond}).Health(context.Background())
	if err == nil {
		t.Fatal("Health succeeded against a closed server")
	}
	if health == nil || !strings.HasPrefix(health.URL, base+"/health") {
		t.Fatalf("health = %+v, want the probed URL", health)
	}
}

// Synthetic entries for GET /v/api/v1/mdb/list, preserving the 17-field shape.
const sampleLibraryListData = `[
  {"guid":"00000000000000000000000000000001","name":"电影","category":"Movie",
   "dir_list":["/srv/example-media/movies/"],"lan":"zh-CN","auto_scrap_subtitle":0,
   "subtitle_lan":"zh-CN","poster":"","poster_type":0,
   "posters":["/masked-1.webp","/masked-2.webp","/masked-3.webp","/masked-4.webp"],
   "view_type":0,"last_update_time":1700000000000,"sort_num":2147483647,
   "auto_progress_thumb":0,"skip_filesize":0,"prefer_local_nfo":0,"refresh_disabled":false},
  {"guid":"00000000000000000000000000000002","name":"TV","category":"TV",
   "dir_list":["/srv/example-media/tv/"],"lan":"zh-CN","auto_scrap_subtitle":0,
   "subtitle_lan":"zh-CN","poster":"","poster_type":0,
   "posters":["/masked-1.webp","/masked-2.webp","/masked-3.webp","/masked-4.webp"],
   "view_type":0,"last_update_time":1700000001000,"sort_num":2147483647,
   "auto_progress_thumb":0,"skip_filesize":0,"prefer_local_nfo":0,"refresh_disabled":false},
  {"guid":"00000000000000000000000000000003","name":"动漫","category":"Mix",
   "dir_list":["/srv/example-media/bangumi/"],"lan":"zh-CN","auto_scrap_subtitle":0,
   "subtitle_lan":"zh-CN","poster":"","poster_type":0,
   "posters":["/masked-1.webp","/masked-2.webp","/masked-3.webp","/masked-4.webp"],
   "view_type":0,"last_update_time":1700000002000,"sort_num":2147483647,
   "auto_progress_thumb":0,"skip_filesize":0,"prefer_local_nfo":0,"refresh_disabled":false}
]`

// libraryListEntry is the recorded element shape (17 fields, fixed order).
// TestLibraryCountArrayResponse parses the fixture into it, so a fixture edit
// that drifts from the captured shape fails the test.
type libraryListEntry struct {
	GUID              string   `json:"guid"`
	Name              string   `json:"name"`
	Category          string   `json:"category"`
	DirList           []string `json:"dir_list"`
	Lan               string   `json:"lan"`
	AutoScrapSubtitle int      `json:"auto_scrap_subtitle"`
	SubtitleLan       string   `json:"subtitle_lan"`
	Poster            string   `json:"poster"`
	PosterType        int      `json:"poster_type"`
	Posters           []string `json:"posters"`
	ViewType          int      `json:"view_type"`
	LastUpdateTime    int64    `json:"last_update_time"`
	SortNum           int64    `json:"sort_num"`
	AutoProgressThumb int      `json:"auto_progress_thumb"`
	SkipFilesize      int      `json:"skip_filesize"`
	PreferLocalNfo    int      `json:"prefer_local_nfo"`
	RefreshDisabled   bool     `json:"refresh_disabled"`
}

// TestLibraryCountArrayResponse pins the only verified shape: data is an array
// of 17-field library objects whose category is Movie / TV / Mix. The endpoint
// is the real path with the real headers; only the payload is a fixture.
func TestLibraryCountArrayResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != pathLibraryList {
			t.Errorf("request = %s %s, want GET %s", r.Method, r.URL.Path, pathLibraryList)
		}
		if r.Header.Get("authorization") != "tok" {
			t.Errorf("authorization = %q, want the token", r.Header.Get("authorization"))
		}
		fmt.Fprintf(w, `{"msg":"","code":0,"data":%s}`, sampleLibraryListData)
	}))
	defer server.Close()

	setSigningEnv(t)
	got, err := New(Config{BaseURL: server.URL, Token: "tok"}).LibraryCount(context.Background())
	if err != nil {
		t.Fatalf("LibraryCount: %v", err)
	}
	if got != 3 {
		t.Fatalf("LibraryCount = %d, want 3", got)
	}

	// The recorded shape itself: field names, category values, absolute
	// dir_list entries. This is the contract the fixture must keep.
	var entries []libraryListEntry
	if err := json.Unmarshal([]byte(sampleLibraryListData), &entries); err != nil {
		t.Fatalf("fixture does not match the recorded element shape: %v", err)
	}
	wantCategories := []string{"Movie", "TV", "Mix"}
	for i, entry := range entries {
		if entry.GUID == "" || entry.Name == "" {
			t.Errorf("entry %d = %+v, want guid and name set", i, entry)
		}
		if entry.Category != wantCategories[i] {
			t.Errorf("entry %d category = %q, want %q", i, entry.Category, wantCategories[i])
		}
		if len(entry.DirList) == 0 || !strings.HasPrefix(entry.DirList[0], "/") {
			t.Errorf("entry %d dir_list = %v, want absolute paths", i, entry.DirList)
		}
	}
}

// TestLibraryCountEmptyArrayIsZero pins the 0-library array form: [] counts 0.
// The empty-library case is synthetic. A null response remains an error.
func TestLibraryCountEmptyArrayIsZero(t *testing.T) {
	setSigningEnv(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"code":0,"data":[]}`)
	}))
	defer server.Close()

	got, err := New(Config{BaseURL: server.URL, Token: "tok"}).LibraryCount(context.Background())
	if err != nil {
		t.Fatalf("LibraryCount: %v", err)
	}
	if got != 0 {
		t.Fatalf("LibraryCount = %d, want 0", got)
	}
}

// TestLibraryCountShapeChangesAreErrors pins the removal of the object
// fallbacks: anything but an array is an error whose text names the actual
// type (and an object's keys), so the next fnOS shape change is visible in
// rk scan trigger's warning instead of being silently guessed at.
// These shapes were never observed in a real environment (report §5).
func TestLibraryCountShapeChangesAreErrors(t *testing.T) {
	setSigningEnv(t)
	tests := []struct{ data, wantErr string }{
		{`{"list":[{"guid":"a"}]}`, "expected mdb/list data array, got object with keys: list"},
		{`{"items":[{"guid":"a"}],"total":1}`, "object with keys: items, total"},
		{`{"data":[{"guid":"a"}]}`, "object with keys: data"}, // an unwrapped envelope is not a list
		{`{"guid":"a","name":"电影"}`, "object with keys: guid, name"},
		{`{}`, "object with keys: "},
		{`null`, "data is null"},
		{`"text"`, "got string"},
		{`42`, "got number"},
	}
	for _, test := range tests {
		t.Run(test.data, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"code":0,"data":%s}`, test.data)
			}))
			defer server.Close()

			count, err := New(Config{BaseURL: server.URL, Token: "tok"}).LibraryCount(context.Background())
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("LibraryCount = %d, %v, want an error containing %q", count, err, test.wantErr)
			}
			if !strings.Contains(err.Error(), "mdb/list") {
				t.Errorf("error %q does not name the endpoint", err)
			}
		})
	}
}

// A missing data field is an error too (call() leaves Data nil).
func TestLibraryCountMissingDataIsAnError(t *testing.T) {
	setSigningEnv(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"code":0}`)
	}))
	defer server.Close()

	count, err := New(Config{BaseURL: server.URL, Token: "tok"}).LibraryCount(context.Background())
	if err == nil || !strings.Contains(err.Error(), "lacks data") {
		t.Fatalf("LibraryCount = %d, %v, want a missing-data error", count, err)
	}
}

// TestDescribeJSONShape covers the diagnostic vocabulary, including shapes the
// endpoint never wraps in valid JSON (so they cannot go through LibraryCount).
func TestDescribeJSONShape(t *testing.T) {
	for _, test := range []struct{ raw, want string }{
		{`{"b":1,"a":2}`, "object with keys: a, b"},
		{`{}`, "object with keys: "},
		{`"text"`, "string"},
		{`true`, "boolean"},
		{`null`, "null"},
		{`42`, "number"},
		{`[1,2]`, "array (2 items)"},
		{`not-json`, "invalid JSON"},
	} {
		if got := describeJSONShape([]byte(test.raw)); got != test.want {
			t.Errorf("describeJSONShape(%s) = %q, want %q", test.raw, got, test.want)
		}
	}
}
