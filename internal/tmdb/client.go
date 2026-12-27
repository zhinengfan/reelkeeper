// Package tmdb is a tiny TMDB v3 client for title matching.
//
// The API key comes from Config.APIKey or TMDB_API_KEY. Search results are
// deliberately not cached: matching is a low-frequency operation and TMDB's
// rate limit is generous enough.
package tmdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// DefaultBaseURL is the TMDB v3 API root. Tests replace it with an httptest
// server through Config.BaseURL.
const DefaultBaseURL = "https://api.themoviedb.org/3"

// maxResponseBytes caps one response so a misbehaving proxy cannot
// exhaust memory.
const maxResponseBytes = 4 << 20

const (
	requestAttempts = 2
	retryBackoff    = 250 * time.Millisecond
)

// Config configures a Client.
type Config struct {
	// An empty APIKey uses TMDB_API_KEY.
	APIKey string
	// Language defaults to zh-CN.
	Language string
	// Timeout defaults to 10s.
	Timeout time.Duration
	// BaseURL defaults to DefaultBaseURL; tests point it at httptest.
	BaseURL string
}

// Result is one TMDB search hit.
type Result struct {
	ID           int64
	Name         string
	OriginalName string
	Year         int
	Origin       []string
	Popularity   float64
	Overview     string
}

// Client talks to the TMDB v3 API.
type Client struct {
	apiKey   string
	language string
	baseURL  string
	http     *http.Client
}

// New builds a client. The key is resolved once, here, so no request ever has
// to read the environment.
func New(cfg Config) *Client {
	key := strings.TrimSpace(cfg.APIKey)
	if key == "" {
		key = strings.TrimSpace(os.Getenv("TMDB_API_KEY"))
	}
	language := strings.TrimSpace(cfg.Language)
	if language == "" {
		language = "zh-CN"
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &Client{
		apiKey:   key,
		language: language,
		baseURL:  baseURL,
		http:     &http.Client{Timeout: timeout},
	}
}

// SearchTV searches TV shows. year is optional (0 = any year).
func (c *Client) SearchTV(ctx context.Context, query string, year int) ([]Result, error) {
	return c.search(ctx, "/search/tv", query, year)
}

// SearchMovie searches movies. year is optional (0 = any year).
func (c *Client) SearchMovie(ctx context.Context, query string, year int) ([]Result, error) {
	return c.search(ctx, "/search/movie", query, year)
}

func (c *Client) search(ctx context.Context, endpoint, query string, year int) ([]Result, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("tmdb %s: query is empty", endpoint)
	}
	params := url.Values{"query": {query}, "include_adult": {"false"}}
	if year > 0 {
		params.Set("year", strconv.Itoa(year))
	}
	var payload searchResponse
	if err := c.get(ctx, endpoint, params, &payload); err != nil {
		return nil, err
	}
	return payload.toResults(), nil
}

// waitBeforeRetry pauses retryBackoff unless the caller's context ends first.
func waitBeforeRetry(ctx context.Context) bool {
	timer := time.NewTimer(retryBackoff)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// retryableTransportError reports whether err is a connection-layer failure:
// the request never got a complete HTTP answer, so trying once more is cheap and
// safe. Decode/build errors and cancellation are excluded.
//
// Classification is typed wherever a typed form exists; every entry below was
// checked against real error text captured on 2026-12-11, not against guesses:
//
//	io.EOF / io.ErrUnexpectedEOF      peer hung up (samples #5, #6, #G)
//	net.Error.Timeout()               client deadline / blackholed dial (samples
//	                                  #2, #3, #F)
//	syscall.ECONNREFUSED              dial to a closed port (sample #1); reached
//	                                  through *net.OpError, so no "connection
//	                                  refused" prose match is needed
//	syscall.ECONNRESET                 peer RST mid-request (sample #7)
//	net.ErrClosed                     "write/read on closed connection" (sample #8)
//	net.DNSError.IsTemporary          DNS SERVFAIL "server misbehaving" (samples
//	                                  E/E2): transient, but Timeout() is false, so
//	                                  it used to be classified as permanent
//	h2 "stream error: stream ID"      RST_STREAM(INTERNAL_ERROR) from a CDN/gateway
//	                                  (sample I); TMDB production is HTTP/2 + TLS1.3
//	                                  (sample J). This is the one remaining text
//	                                  match: the typed form needs
//	                                  golang.org/x/net/http2, which is not a
//	                                  dependency, and net/http exposes no typed
//	                                  alternative.
//
// Removed (each had no real-text support or duplicated a typed check):
// "eof" and "i/o timeout" (already typed), "tls handshake" (no capture matches
// it; the real texts are "remote error: tls: handshake failure" and "tls:
// failed to verify certificate: …", both permanent), "temporary failure in
// name resolution" (glibc resolver prose; this binary is CGO_ENABLED=0, so
// netgo emits "no such host"/"server misbehaving"), and "broken pipe": EPIPE is
// deliberately not retried — it never reproduced in the 2026-12-11 sampling (a
// GET-only client writes its request before the peer can half-close), and no
// typed syscall.EPIPE check replaces it.
//
// TLS failures stay non-retryable: the real texts (self-signed, protocol
// mismatch, no shared suite, plaintext-to-TLS) are configuration errors with
// no reliable transient signal.
func retryableTransportError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	if errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, net.ErrClosed) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsTemporary {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "stream error: stream id")
}

var errMissingAPIKey = errors.New("TMDB_API_KEY is not set")

// RequiresAuthorization identifies configuration failures that retrying
// the same credentials cannot fix.
func RequiresAuthorization(err error) bool {
	return errors.Is(err, errMissingAPIKey) || errors.Is(err, httpStatusError(http.StatusUnauthorized)) || errors.Is(err, httpStatusError(http.StatusForbidden))
}

type httpStatusError int

func (s httpStatusError) Error() string {
	return fmt.Sprintf("HTTP %d", int(s))
}

func (c *Client) get(ctx context.Context, endpoint string, extra url.Values, out any) error {
	if c.apiKey == "" {
		return fmt.Errorf("tmdb %s: %w", endpoint, errMissingAPIKey)
	}
	requestURL, err := c.endpointURL(endpoint, extra)
	if err != nil {
		return fmt.Errorf("tmdb %s: build request: %w", endpoint, err)
	}

	for attempt := 1; ; attempt++ {
		retry, err := c.doGet(ctx, endpoint, requestURL, out)
		if !retry || attempt == requestAttempts {
			return err
		}
		if !waitBeforeRetry(ctx) {
			return fmt.Errorf("tmdb %s: %w", endpoint, ctx.Err())
		}
	}
}

// endpointURL assembles the request URL. The key lives only in this URL, which
// is never included in an error (see sanitizeRequestError).
func (c *Client) endpointURL(endpoint string, extra url.Values) (string, error) {
	u, err := url.Parse(c.baseURL + endpoint)
	if err != nil {
		return "", err
	}
	params := u.Query()
	for key, values := range extra {
		for _, value := range values {
			params.Add(key, value)
		}
	}
	params.Set("api_key", c.apiKey)
	params.Set("language", c.language)
	u.RawQuery = params.Encode()
	return u.String(), nil
}

// doGet performs one HTTP attempt and decodes the body into out. retry reports
// whether the failure is retriable (connection-layer error, 429, 5xx).
func (c *Client) doGet(ctx context.Context, endpoint, requestURL string, out any) (retry bool, err error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return false, fmt.Errorf("tmdb %s: build request: %w", endpoint, err)
	}
	request.Header.Set("Accept", "application/json")

	response, err := c.http.Do(request)
	if err != nil {
		inner := sanitizeRequestError(err)
		return retryableTransportError(inner), fmt.Errorf("tmdb %s: request failed: %w", endpoint, inner)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		retry = response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500
		return retry, fmt.Errorf("tmdb %s: %w", endpoint, httpStatusError(response.StatusCode))
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes))
	if err != nil {
		return retryableTransportError(err), fmt.Errorf("tmdb %s: read response: %w", endpoint, err)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return false, fmt.Errorf("tmdb %s: decode response: %w", endpoint, err)
	}
	return false, nil
}

// sanitizeRequestError unwraps url.Error, whose Error() text contains the full
// request URL including api_key. Reporting the inner error avoids leaking the
// key into logs.
func sanitizeRequestError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return urlErr.Err
	}
	return err
}

// searchResponse is the union of /search/tv and /search/movie fields.
type searchResponse struct {
	Results []struct {
		ID            int64    `json:"id"`
		Name          string   `json:"name"`
		Title         string   `json:"title"`
		OriginalName  string   `json:"original_name"`
		OriginalTitle string   `json:"original_title"`
		FirstAirDate  string   `json:"first_air_date"`
		ReleaseDate   string   `json:"release_date"`
		OriginCountry []string `json:"origin_country"`
		Popularity    float64  `json:"popularity"`
		Overview      string   `json:"overview"`
	} `json:"results"`
}

// toResults maps the wire format to Result. TV and movie responses differ only
// in field names, so one mapper handles both.
func (p searchResponse) toResults() []Result {
	results := make([]Result, 0, len(p.Results))
	for _, item := range p.Results {
		if item.ID <= 0 {
			continue
		}
		name := item.Name
		if name == "" {
			name = item.Title
		}
		original := item.OriginalName
		if original == "" {
			original = item.OriginalTitle
		}
		date := item.FirstAirDate
		if date == "" {
			date = item.ReleaseDate
		}
		results = append(results, Result{
			ID:           item.ID,
			Name:         name,
			OriginalName: original,
			Year:         yearFromDate(date),
			Origin:       append([]string(nil), item.OriginCountry...),
			Popularity:   item.Popularity,
			Overview:     item.Overview,
		})
	}
	return results
}

// yearFromDate reads the leading year of an ISO date (YYYY-MM-DD).
func yearFromDate(date string) int {
	if len(date) < 4 {
		return 0
	}
	year, err := strconv.Atoi(date[:4])
	if err != nil || year < 1800 || year > 2200 {
		return 0
	}
	return year
}
