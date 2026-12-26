// Package fntv implements the small subset of the 飞牛影视 HTTP API that
// ReelKeeper needs for operations: a token-free health probe, the media library
// scan triggers, and a best-effort library count. The authenticated /v/api/v1/*
// surface is signed as follows:
// POST hash = md5(compact JSON body); sign = md5([SECRET, path, nonce,
// timestamp_ms, hash, APIKEY].join("_")); header = authx:
// nonce={n}&timestamp={ts}&sign={s}. Signing uses FNTV_AUTHX_SALT and
// FNTV_AUTHX_API_KEY; the login token is configured separately through
// FNTV_TOKEN.
package fntv

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DefaultBase is where 飞牛影视 listens on the NAS.
// It is only a fallback for commands that must issue a request; the CLI always
// lets sources.yaml and FNTV_BASE win.
const DefaultBase = "http://127.0.0.1:8005"

// scan endpoints (appendix A).
const (
	clientName         = "web"
	clientVersion      = "631"
	pathScanAll        = "/v/api/v1/mdb/scanall"
	pathScanLibrary    = "/v/api/v1/mdb/scan/"
	pathLibraryList    = "/v/api/v1/mdb/list"
	defaultTimeout     = 2 * time.Second
	defaultBodyLimit   = 1 << 20
	healthBodyLimit    = 4 << 10
	errorSnippetLength = 200
)

// Sentinel errors so the CLI can turn failures into actionable hints.
var (
	// ErrTokenMissing means the caller tried an authenticated endpoint without
	// a token. It is never returned by Health, which is token-free.
	ErrTokenMissing = errors.New("FNTV_TOKEN is not set")

	// ErrAuthFailed means 飞牛 rejected the login token. The CLI maps this to
	// "token 可能已过期" instead of a generic HTTP error.
	ErrAuthFailed = errors.New("FNTV authentication failed (Auth Failed)")
)

// Config configures one client.
type Config struct {
	Signing    *SigningConfig
	BaseURL    string        // Empty = DefaultBase.
	Token      string        // Empty = authenticated calls return ErrTokenMissing.
	Timeout    time.Duration // Per-request timeout; zero = 2s.
	HTTPClient *http.Client  // Tests may inject a client; zero builds one.
}

// Client talks to one 飞牛影视 instance.
type Client struct {
	baseURL string
	token   string
	signing SigningConfig
	hc      *http.Client
}

// New builds a client, applying the documented defaults.
func New(cfg Config) *Client {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		base = DefaultBase
	}
	base = strings.TrimRight(base, "/")

	hc := cfg.HTTPClient
	if hc == nil {
		timeout := cfg.Timeout
		if timeout <= 0 {
			timeout = defaultTimeout
		}
		hc = &http.Client{Timeout: timeout}
	}
	signing := SigningFromEnv()
	if cfg.Signing != nil {
		signing = *cfg.Signing
	}
	client := *hc
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{baseURL: base, token: strings.TrimSpace(cfg.Token), signing: signing, hc: &client}
}

// BaseURL returns the normalized endpoint, for display only.
func (c *Client) BaseURL() string {
	if c == nil {
		return ""
	}
	return c.baseURL
}

// TokenConfigured reports whether a token was supplied.
func (c *Client) TokenConfigured() bool {
	return c != nil && c.token != ""
}

// Health is the result of the token-free GET /health probe.
//
// 飞牛 answers /health with its single-page app shell (HTTP 200, text/html),
// not with a JSON document, so "reachable" only means "something answered on
// the media server port". That is exactly what an operations overview needs;
// business JSON stays on the signed /v/api/v1/* endpoints.
type Health struct {
	URL        string `json:"url"`
	OK         bool   `json:"ok"`
	StatusCode int    `json:"status_code,omitempty"`
	LatencyMS  int64  `json:"latency_ms"`
	Detail     string `json:"detail,omitempty"`
}

// Health probes GET {base}/health with no token and no signature. A transport
// error is returned (with a best-effort Health value) so callers can show why
// the server is unreachable; an HTTP 4xx/5xx is a normal OK=false result.
func (c *Client) Health(ctx context.Context) (*Health, error) {
	if c == nil {
		return nil, errors.New("fntv: nil client")
	}
	target := c.baseURL + "/health"
	health := &Health{URL: target}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return health, fmt.Errorf("fntv: build health request: %w", err)
	}
	req.Header.Set("User-Agent", "rk/1.0 (+reelkeeper)")
	req.Header.Set("Accept", "*/*")

	started := time.Now()
	resp, err := c.hc.Do(req)
	health.LatencyMS = time.Since(started).Milliseconds()
	if err != nil {
		return health, fmt.Errorf("fntv: GET %s: %w", target, err)
	}
	defer resp.Body.Close()

	health.StatusCode = resp.StatusCode
	health.Detail = http.StatusText(resp.StatusCode)
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, healthBodyLimit))
	if readErr != nil {
		return health, fmt.Errorf("fntv: read %s: %w", target, readErr)
	}
	health.OK = resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusBadRequest
	if !health.OK && len(bytes.TrimSpace(body)) > 0 {
		health.Detail = snippet(body)
	}
	return health, nil
}

// ScanAll triggers POST /v/api/v1/mdb/scanall (full library scan, which also
// cleans up rows whose files were deleted).
//
// The request carries no body: the 飞牛 web bundle calls
// `R.mdb.scanAll()` with no data, and its signer hashes an empty string for a
// null/undefined POST body (appendix A's "POST: md5(compact JSON body)").
func (c *Client) ScanAll(ctx context.Context) error {
	if err := c.requireAuth(); err != nil {
		return err
	}
	_, err := c.call(ctx, http.MethodPost, pathScanAll, nil)
	return err
}

// ScanLibrary triggers POST /v/api/v1/mdb/scan/{guid} for one media library.
//
// The bundle calls `R.mdb.scan({guid})`, so the body is the compact JSON
// {"guid":"…"} (dir_list is optional and omitted here). The guid also appears
// in the path, which is what the signature covers.
func (c *Client) ScanLibrary(ctx context.Context, guid string) error {
	if err := c.requireAuth(); err != nil {
		return err
	}
	guid = strings.TrimSpace(guid)
	if guid == "" {
		return errors.New("fntv: library guid is empty")
	}
	body, err := json.Marshal(struct {
		GUID string `json:"guid"`
	}{GUID: guid})
	if err != nil {
		return fmt.Errorf("fntv: encode scan body: %w", err)
	}
	_, err = c.call(ctx, http.MethodPost, pathScanLibrary+url.PathEscape(guid), body)
	return err
}

// LibraryCount reads GET /v/api/v1/mdb/list and counts the media libraries.
// The real response is a {code,msg,data} envelope whose data is an array of
// library objects (see countLibraries). It is best-effort: a shape this
// function does not recognize is an error the caller can downgrade to a
// warning.
func (c *Client) LibraryCount(ctx context.Context) (int, error) {
	if err := c.requireAuth(); err != nil {
		return 0, err
	}
	data, err := c.call(ctx, http.MethodGet, pathLibraryList, nil)
	if err != nil {
		return 0, err
	}
	return countLibraries(data)
}

// requireAuth checks credentials before a signed request.
func (c *Client) requireAuth() error {
	if c == nil {
		return errors.New("fntv: nil client")
	}
	if c.token == "" {
		return ErrTokenMissing
	}
	return c.signing.Err()
}

// call performs an authenticated request and unwraps the {code,msg,data}
// envelope. Codes 0 and 200 indicate success.
func (c *Client) call(ctx context.Context, method, path string, body []byte) (json.RawMessage, error) {
	raw, status, err := c.do(ctx, method, path, body)
	if err != nil {
		return nil, err
	}

	var envelope apiEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("fntv: %s %s: expected JSON (HTTP %d): %s",
			method, path, status, snippet(raw))
	}
	message := envelope.message()
	if isAuthFailure(envelope.Code, message) {
		return nil, fmt.Errorf("%w: %s", ErrAuthFailed, message)
	}
	if envelope.Code == nil {
		return nil, fmt.Errorf("fntv: %s %s: response lacks a valid code", method, path)
	}
	if *envelope.Code != 0 && *envelope.Code != http.StatusOK {
		if message == "" {
			message = "(no error message)"
		}
		return nil, fmt.Errorf("fntv: %s %s: code %d: %s", method, path, *envelope.Code, message)
	}
	return envelope.Data, nil
}

// do sends one request with the full appendix-A header set and returns the
// response body plus status code.
func (c *Client) do(ctx context.Context, method, path string, body []byte) ([]byte, int, error) {
	if c == nil {
		return nil, 0, errors.New("fntv: nil client")
	}

	target := c.baseURL + path
	var reader io.Reader
	if method == http.MethodPost {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, 0, fmt.Errorf("fntv: build %s %s: %w", method, path, err)
	}
	req.Header.Set("User-Agent", "rk/1.0 (+reelkeeper)")
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}

	// 飞牛 checks the login token in two places (appendix A) and verifies the
	// signature in authx. All three must be present.
	req.Header.Set("authorization", c.token)
	req.Header.Set("Cookie", "Trim-MC-token="+c.token)
	req.Header.Set("x-trim-client", clientName)
	req.Header.Set("x-trim-client-version", clientVersion)
	req.Header.Set("authx", authxHeader(c.signing, method, path, body))

	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("fntv: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, defaultBodyLimit))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, resp.StatusCode, fmt.Errorf("%w: HTTP %d: %s",
			ErrAuthFailed, resp.StatusCode, snippet(raw))
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, resp.StatusCode, fmt.Errorf("fntv: %s %s: HTTP %d: %s",
			method, path, resp.StatusCode, snippet(raw))
	}
	if readErr != nil {
		return nil, resp.StatusCode, fmt.Errorf("fntv: read %s %s: %w", method, path, readErr)
	}
	return raw, resp.StatusCode, nil
}

// apiEnvelope is the response shape shared by the /v/api/v1/* endpoints:
// {"code":0,"msg":"","data":...}. Some builds use "message" instead of "msg",
// so both are accepted.
type apiEnvelope struct {
	Code    *int            `json:"code"`
	Msg     string          `json:"msg"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (e apiEnvelope) message() string {
	if strings.TrimSpace(e.Msg) != "" {
		return e.Msg
	}
	return e.Message
}

// isAuthFailure recognizes the ways 飞牛 says "your login token is no good".
// "invalid sign" is deliberately not matched: that is a signing bug, not an
// expired token, and telling the operator to refresh the token would hide it.
func isAuthFailure(code *int, message string) bool {
	if code != nil && (*code == http.StatusUnauthorized || *code == http.StatusForbidden) {
		return true
	}
	lower := strings.ToLower(message)
	for _, phrase := range []string{
		"auth failed", "authentication failed", "unauthorized",
		"token expired", "token invalid", "invalid token",
		"登录已过期", "未登录", "认证失败", "鉴权失败",
	} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return strings.Contains(lower, "auth") &&
		(strings.Contains(lower, "fail") || strings.Contains(lower, "expire"))
}

// authxHeader produces nonce={n}&timestamp={ts}&sign={s} for one request.
func authxHeader(signing SigningConfig, method, path string, body []byte) string {
	nonce := randomNonce()
	timestamp := time.Now().UnixMilli()
	sign := signature(signing, method, path, nonce, timestamp, body)
	return fmt.Sprintf("nonce=%d&timestamp=%d&sign=%s", nonce, timestamp, sign)
}

// signature is the pure form of appendix A:
//
//	hash = md5(body) for POST, md5(canonical query) for GET
//	sign = md5([SECRET, path, nonce, ts, hash, APIKEY].join("_"))
//
// timestamp is milliseconds, not seconds. The GET canonicalization follows the
// actual bundle: sort query keys, join the decoded
// `key=value` pairs with "&", and hash that string. For a query-less GET
// (mdb/list) it reduces to md5("").
func signature(signing SigningConfig, method, path string, nonce, timestamp int64, body []byte) string {
	var hash string
	if method == http.MethodGet {
		hash = hashGETQuery(path)
	} else {
		hash = md5Hex(string(body))
	}
	raw := strings.Join([]string{
		signing.Salt,
		requestPath(path),
		strconv.FormatInt(nonce, 10),
		strconv.FormatInt(timestamp, 10),
		hash,
		signing.APIKey,
	}, "_")
	return md5Hex(raw)
}

// requestPath mirrors mu()'s first return value: the URL pathname without the
// query string, still percent-encoded as it appears on the wire.
func requestPath(path string) string {
	parsed, err := url.Parse(path)
	if err != nil {
		return path
	}
	return parsed.EscapedPath()
}

// hashGETQuery implements pu() + hu() from the bundle: the query is parsed into
// decoded key/value pairs, keys are sorted, and the pairs are joined with "&".
// The bundle's URLSearchParams round-trip ends in decodeURIComponent, so the
// hashed string contains the decoded values.
func hashGETQuery(path string) string {
	parsed, err := url.Parse(path)
	if err != nil || parsed.RawQuery == "" {
		return md5Hex("")
	}
	values, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		return md5Hex(parsed.RawQuery)
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var parts []string
	for _, key := range keys {
		for _, value := range values[key] {
			parts = append(parts, key+"="+value)
		}
	}
	return md5Hex(strings.Join(parts, "&"))
}

func md5Hex(text string) string {
	sum := md5.Sum([]byte(text))
	return hex.EncodeToString(sum[:])
}

// randomNonce mirrors the bundle's 100000..999999 range.
func randomNonce() int64 {
	n, err := rand.Int(rand.Reader, big.NewInt(900000))
	if err != nil {
		return time.Now().UnixNano()%900000 + 100000
	}
	return 100000 + n.Int64()
}

// countLibraries counts the media libraries in the `data` field of
// GET /v/api/v1/mdb/list. The caller unwraps the envelope. Only arrays
// are accepted, including an empty array. Null or a different shape is an
// error so that an API change cannot silently turn into a count of zero.
func countLibraries(data json.RawMessage) (int, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return 0, errors.New("fntv: mdb/list response lacks data")
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return 0, errors.New("fntv: mdb/list data is null")
	}
	if trimmed[0] != '[' {
		return 0, fmt.Errorf("fntv: expected mdb/list data array, got %s: %s",
			describeJSONShape(trimmed), snippet(trimmed))
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return 0, fmt.Errorf("fntv: mdb/list data array: %w", err)
	}
	return len(items), nil
}

// describeJSONShape names the JSON type of raw and, for an object, its sorted
// keys, so a single warning line identifies the next shape change.
func describeJSONShape(raw []byte) string {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return "invalid JSON"
	}
	switch typed := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		return "object with keys: " + strings.Join(keys, ", ")
	case []any:
		return fmt.Sprintf("array (%d items)", len(typed))
	case string:
		return "string"
	case bool:
		return "boolean"
	case nil:
		return "null"
	case float64:
		return "number"
	default:
		return fmt.Sprintf("%T", value)
	}
}

func snippet(raw []byte) string {
	text := strings.TrimSpace(string(raw))
	if len(text) > errorSnippetLength {
		text = text[:errorSnippetLength] + "…"
	}
	return text
}
