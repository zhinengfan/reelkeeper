package discover

// TMDB chart source. internal/tmdb's Client only searches by name; discovery
// needs charts, so this file calls two endpoints itself (reusing its
// conventions, without changing it):
//
//	GET /3/trending/{tv|movie}/{day|week}?language=zh-CN&page=N
//	GET /3/discover/{tv|movie}?with_origin_country=KR&sort_by=popularity.desc&page=N
//
// The API key is read only from TMDB_API_KEY (or TMDBConfig.APIKey in tests) and
// never reaches disk, logs or error text. Chart items carry year, country and ID:
// Year is usable directly; ExternalID holds the TMDB ID as a dedupe key only.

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
	"time"
)

const (
	// TMDBDefaultBaseURL is the TMDB v3 API root; tests point BaseURL at httptest.
	TMDBDefaultBaseURL = "https://api.themoviedb.org/3"

	// tmdbPageSize is TMDB's fixed per-page count (20 for both trending and discover).
	tmdbPageSize = 20

	// tmdbMaxPages guards against an abnormal total_pages causing endless paging.
	tmdbMaxPages = 10

	// tmdbDefaultWindow is the trending time window.
	tmdbDefaultWindow = "week"

	// tmdbMaxResponseBytes caps one page response.
	tmdbMaxResponseBytes = 4 << 20

	// tmdbAttempts is one request + at most one retry; tmdbRetryBackoff waits
	// before it. Only connection-layer errors (EOF / reset / i/o timeout / TLS)
	// are retried.
	tmdbAttempts     = 2
	tmdbRetryBackoff = 250 * time.Millisecond
)

// TMDBConfig configures the TMDB source.
type TMDBConfig struct {
	// APIKey is optional and test-only; empty reads TMDB_API_KEY.
	APIKey string
	// BaseURL defaults to the official endpoint; tests point it at httptest.
	BaseURL string
	// Language defaults to zh-CN.
	Language string
	// MediaType decides trending/{tv|movie} or discover/{tv|movie}; empty = tv.
	// Like douban, Options has no MediaType field, so it is configured here.
	MediaType string
	// Window is the trending window: day | week, default week.
	Window string
	// HTTPClient defaults to a 15s timeout.
	HTTPClient *http.Client
}

// TMDB is the TMDB chart implementation of discover.Source.
type TMDB struct {
	apiKey    string
	baseURL   string
	language  string
	mediaType string
	window    string
	http      *http.Client
}

// NewTMDB builds a TMDB source. The key is resolved once here; later requests never read the environment.
func NewTMDB(cfg TMDBConfig) *TMDB {
	key := strings.TrimSpace(cfg.APIKey)
	if key == "" {
		key = strings.TrimSpace(os.Getenv("TMDB_API_KEY"))
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = TMDBDefaultBaseURL
	}
	language := strings.TrimSpace(cfg.Language)
	if language == "" {
		language = "zh-CN"
	}
	window := strings.ToLower(strings.TrimSpace(cfg.Window))
	if window != "day" && window != "week" {
		window = tmdbDefaultWindow
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &TMDB{
		apiKey:    key,
		baseURL:   baseURL,
		language:  language,
		mediaType: normalizeDoubanTMDBMediaType(cfg.MediaType),
		window:    window,
		http:      client,
	}
}

// Name implements discover.Source.
func (t *TMDB) Name() string { return "tmdb" }

// Endpoint names the list a Pull with these options would use, for logs and
// for discovered_from ("trending" / "discover:KR"). It contains no secrets.
func (t *TMDB) Endpoint(opts Options) string {
	if strings.TrimSpace(opts.Region) != "" {
		return "discover:" + strings.ToUpper(strings.TrimSpace(opts.Region))
	}
	return "trending"
}

// Pull fetches a TMDB chart. A non-empty Region uses discover (filtered by
// production country), otherwise trending.
func (t *TMDB) Pull(ctx context.Context, opts Options) ([]Candidate, error) {
	if t.apiKey == "" {
		return nil, errors.New("tmdb: TMDB_API_KEY is not set")
	}
	mediaType := t.mediaType
	if override := normalizeDoubanTMDBMediaType(opts.Class); override != "" {
		mediaType = override
	}
	if mediaType == "" {
		mediaType = MediaTV
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = tmdbPageSize
	}
	region := strings.ToUpper(strings.TrimSpace(opts.Region))

	candidates := make([]Candidate, 0, limit)
	seen := make(map[int64]struct{}, limit)
	for page := 1; page <= tmdbMaxPages && len(candidates) < limit; page++ {
		items, totalPages, err := t.fetchPage(ctx, mediaType, region, page)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if item.ID == 0 {
				continue
			}
			if _, duplicate := seen[item.ID]; duplicate {
				continue
			}
			candidate, ok := item.toCandidate(mediaType)
			if !ok {
				continue
			}
			seen[item.ID] = struct{}{}
			candidates = append(candidates, candidate)
			if len(candidates) >= limit {
				break
			}
		}
		if len(items) < tmdbPageSize || (totalPages > 0 && page >= totalPages) {
			break
		}
	}
	return candidates, nil
}

// tmdbItem is the union of the trending and discover result fields.
type tmdbItem struct {
	ID            int64    `json:"id"`
	Name          string   `json:"name"`
	Title         string   `json:"title"`
	OriginalName  string   `json:"original_name"`
	OriginalTitle string   `json:"original_title"`
	FirstAirDate  string   `json:"first_air_date"`
	ReleaseDate   string   `json:"release_date"`
	OriginCountry []string `json:"origin_country"`
	Popularity    float64  `json:"popularity"`
	VoteAverage   float64  `json:"vote_average"`
}

type tmdbResponse struct {
	Page       int        `json:"page"`
	TotalPages int        `json:"total_pages"`
	Results    []tmdbItem `json:"results"`
}

// fetchPage performs one list request. A connection-layer failure (EOF,
// connection reset, i/o timeout, TLS handshake) is retried once after
// tmdbRetryBackoff; an HTTP status error and a decode error are final, so a 4xx
// never costs a second call.
func (t *TMDB) fetchPage(ctx context.Context, mediaType, region string, page int) ([]tmdbItem, int, error) {
	requestURL, endpoint, err := t.buildURL(mediaType, region, page)
	if err != nil {
		return nil, 0, fmt.Errorf("tmdb: build request: %w", err)
	}
	var lastErr error
	for attempt := 0; attempt < tmdbAttempts; attempt++ {
		items, totalPages, retry, err := t.fetchPageOnce(ctx, endpoint, requestURL)
		if err == nil {
			return items, totalPages, nil
		}
		lastErr = err
		if !retry || attempt == tmdbAttempts-1 {
			break
		}
		if !tmdbWaitBeforeRetry(ctx) {
			return nil, 0, fmt.Errorf("tmdb %s: wait before retry: %w", endpoint, ctx.Err())
		}
	}
	return nil, 0, lastErr
}

// fetchPageOnce is one HTTP attempt. retry reports a connection-layer failure
// that is worth one more request.
func (t *TMDB) fetchPageOnce(ctx context.Context, endpoint, requestURL string) ([]tmdbItem, int, bool, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, 0, false, fmt.Errorf("tmdb %s: build request: %w", endpoint, err)
	}
	request.Header.Set("Accept", "application/json")

	response, err := t.http.Do(request)
	if err != nil {
		inner := sanitizeTMDBRequestError(err)
		return nil, 0, tmdbRetryableTransportError(inner),
			fmt.Errorf("tmdb %s: request failed: %w", endpoint, inner)
	}
	defer response.Body.Close()

	switch {
	case response.StatusCode == http.StatusOK:
	case response.StatusCode == http.StatusUnauthorized:
		return nil, 0, false, fmt.Errorf("tmdb %s: HTTP 401 (TMDB_API_KEY rejected)", endpoint)
	case response.StatusCode == http.StatusTooManyRequests:
		return nil, 0, false, fmt.Errorf("tmdb %s: HTTP 429 (rate limited)", endpoint)
	default:
		return nil, 0, false, fmt.Errorf("tmdb %s: HTTP %d", endpoint, response.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, tmdbMaxResponseBytes))
	if err != nil {
		return nil, 0, tmdbRetryableTransportError(err),
			fmt.Errorf("tmdb %s: read response: %w", endpoint, err)
	}
	var payload tmdbResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, 0, false, fmt.Errorf("tmdb %s: decode response: %w", endpoint, err)
	}
	return payload.Results, payload.TotalPages, false, nil
}

// tmdbWaitBeforeRetry pauses tmdbRetryBackoff unless the caller's context ends.
func tmdbWaitBeforeRetry(ctx context.Context) bool {
	timer := time.NewTimer(tmdbRetryBackoff)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// tmdbRetryableTransportError reports whether err means the request never got a
// complete HTTP answer. Decode errors, HTTP statuses, and cancellation are not
// retried.
func tmdbRetryableTransportError(err error) bool {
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
	message := strings.ToLower(err.Error())
	for _, fragment := range []string{
		"eof",
		"connection reset",
		"connection refused",
		"broken pipe",
		"i/o timeout",
		"tls handshake",
		"use of closed network connection",
		"temporary failure in name resolution",
	} {
		if strings.Contains(message, fragment) {
			return true
		}
	}
	return false
}

// buildURL assembles one request URL. The key only ever lives in the query
// string of this URL, which is never included in an error.
func (t *TMDB) buildURL(mediaType, region string, page int) (requestURL, endpoint string, err error) {
	if region != "" {
		endpoint = "discover/" + mediaType
	} else {
		endpoint = "trending/" + mediaType + "/" + t.window
	}
	parsed, err := url.Parse(t.baseURL + "/" + endpoint)
	if err != nil {
		return "", "", err
	}
	query := parsed.Query()
	query.Set("api_key", t.apiKey)
	query.Set("language", t.language)
	query.Set("page", strconv.Itoa(page))
	if region != "" {
		query.Set("with_origin_country", region)
		query.Set("sort_by", "popularity.desc")
	}
	parsed.RawQuery = query.Encode()
	return parsed.String(), endpoint, nil
}

// toCandidate maps one TMDB item onto the discovery contract. ok=false means the
// item has no usable title and must be dropped.
func (i tmdbItem) toCandidate(mediaType string) (Candidate, bool) {
	title := tmdbFirstNonEmpty(i.Name, i.Title, i.OriginalName, i.OriginalTitle)
	if title == "" {
		return Candidate{}, false
	}
	origin := ""
	if len(i.OriginCountry) > 0 {
		origin = strings.ToUpper(strings.TrimSpace(i.OriginCountry[0]))
	}
	remark := ""
	if i.VoteAverage > 0 {
		remark = fmt.Sprintf("★%.1f", i.VoteAverage)
	}
	return Candidate{
		Title:      title,
		Year:       yearFromTMDBDate(tmdbFirstNonEmpty(i.FirstAirDate, i.ReleaseDate)),
		MediaType:  mediaType,
		Origin:     origin,
		ExternalID: strconv.FormatInt(i.ID, 10),
		Source:     "tmdb",
		Remark:     remark,
		Score:      i.Popularity,
	}, true
}

// firstNonEmpty returns the first value with non-space content.
func tmdbFirstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// yearFromTMDBDate reads the leading year of YYYY-MM-DD.
func yearFromTMDBDate(date string) int {
	if len(date) < 4 {
		return 0
	}
	year, err := strconv.Atoi(date[:4])
	if err != nil || year < 1800 || year > 2200 {
		return 0
	}
	return year
}

// sanitizeTMDBRequestError unwraps url.Error, whose text contains the full URL
// including api_key. Only the inner error is safe to report.
func sanitizeTMDBRequestError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return urlErr.Err
	}
	return err
}
