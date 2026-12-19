package discover

// Douban ranking source: the JSON endpoint the douban web app itself calls.
// User-Agent and Referer are mandatory; requests pause 200ms apart or get
// rate-limited. No year is returned, so Candidate.Year stays 0 and match
// resolves it via TMDB. 403 / empty subjects / bad JSON are errors, never a
// silent empty list: an empty chart almost always means the endpoint changed
// or we are rate-limited, and silence would disguise a down source as
// "nothing new today" (deliberate deviation from Source's contract).
//
//	GET https://movie.douban.com/j/search_subjects
//	    ?type=tv|movie&tag=热门&sort=recommend&page_limit=20&page_start=0

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// DoubanDefaultBaseURL is the douban site root; tests point BaseURL at httptest.
	DoubanDefaultBaseURL = "https://movie.douban.com"

	// doubanSearchPath is the ranking JSON endpoint.
	doubanSearchPath = "/j/search_subjects"

	// doubanPageSize is the fixed per-page size. The endpoint accepts larger
	// page_limit, but pages stay at 20 so pagination is exercised
	// (Limit=45 → 20+20+5).
	doubanPageSize = 20

	// DoubanDefaultTag is the default chart when no tag is given.
	DoubanDefaultTag = "热门"

	// doubanDefaultDelay separates consecutive requests; douban blocks fast clients.
	doubanDefaultDelay = 200 * time.Millisecond

	// doubanUserAgent must look like a real browser: a self-identifying UA like "rk/1.0" gets 403.
	doubanUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"

	// doubanMaxResponseBytes caps one page response so a broken proxy cannot blow up memory.
	doubanMaxResponseBytes = 4 << 20
)

// DoubanConfig configures the douban source.
type DoubanConfig struct {
	// BaseURL defaults to https://movie.douban.com; tests point it at httptest.
	BaseURL string
	// MediaType decides the requested type=tv|movie. Empty = tv.
	//
	// discover.Options has no MediaType field (shared interface), so the type
	// is configured here; Options.Class is also accepted when it happens to be
	// tv/movie, letting callers override it.
	MediaType string
	// Delay pauses between consecutive requests. 0 = default 200ms; negative =
	// no pause (tests), so unit tests do not really wait.
	Delay time.Duration
	// HTTPClient defaults to an http.Client with a 15s timeout.
	HTTPClient *http.Client
	// UserAgent defaults to a desktop Chrome UA; tests may override it.
	UserAgent string
}

// Douban is the douban implementation of discover.Source.
type Douban struct {
	baseURL   string
	mediaType string
	delay     time.Duration
	userAgent string
	http      *http.Client
}

// NewDouban builds a douban source. It makes no network requests.
func NewDouban(cfg DoubanConfig) *Douban {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DoubanDefaultBaseURL
	}
	mediaType := normalizeDoubanTMDBMediaType(cfg.MediaType)
	delay := cfg.Delay
	switch {
	case delay < 0:
		delay = 0
	case delay == 0:
		delay = doubanDefaultDelay
	}
	userAgent := strings.TrimSpace(cfg.UserAgent)
	if userAgent == "" {
		userAgent = doubanUserAgent
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &Douban{
		baseURL:   baseURL,
		mediaType: mediaType,
		delay:     delay,
		userAgent: userAgent,
		http:      client,
	}
}

// Name implements discover.Source.
func (d *Douban) Name() string { return "douban" }

// Pull fetches the douban chart, paging by page_start until Limit items or the
// end of the chart. Requests pause Delay apart; ctx cancellation returns at once.
func (d *Douban) Pull(ctx context.Context, opts Options) ([]Candidate, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = doubanPageSize
	}
	tag := strings.TrimSpace(opts.Tag)
	if tag == "" {
		tag = DoubanDefaultTag
	}
	mediaType := d.mediaType
	if override := normalizeDoubanTMDBMediaType(opts.Class); override != "" {
		// Options.Class is the spare media-type override entry for douban.
		mediaType = override
	}
	if mediaType == "" {
		mediaType = MediaTV
	}

	candidates := make([]Candidate, 0, limit)
	seen := make(map[string]struct{}, limit)
	for start := 0; len(candidates) < limit; start += doubanPageSize {
		if start > 0 {
			if err := sleepDoubanContext(ctx, d.delay); err != nil {
				return nil, fmt.Errorf("douban: wait before page at %d: %w", start, err)
			}
		}

		subjects, err := d.fetchPage(ctx, mediaType, tag, start)
		if err != nil {
			return nil, err
		}
		if len(subjects) == 0 {
			if start == 0 {
				// Empty on the first page usually means the endpoint changed or we are rate-limited; never treat it as "nothing today".
				return nil, fmt.Errorf("douban: empty subjects for type=%s tag=%q (endpoint blocked or changed?)", mediaType, tag)
			}
			break
		}

		for _, subject := range subjects {
			if subject.ID == "" {
				continue
			}
			if _, duplicate := seen[subject.ID]; duplicate {
				continue
			}
			seen[subject.ID] = struct{}{}
			candidates = append(candidates, subject.toCandidate(mediaType, tag))
			if len(candidates) >= limit {
				break
			}
		}

		if len(subjects) < doubanPageSize {
			break // 最后一页，继续请求只会拿到 0 条。
		}
	}
	return candidates, nil
}

// doubanSubject is one entry of the wire format.
type doubanSubject struct {
	Title        string `json:"title"`
	ID           string `json:"id"`
	EpisodesInfo string `json:"episodes_info"`
	Rate         string `json:"rate"`
	IsNew        bool   `json:"is_new"`
	Cover        string `json:"cover"`
	URL          string `json:"url"`
}

type doubanResponse struct {
	Subjects []doubanSubject `json:"subjects"`
}

// fetchPage performs one page request.
func (d *Douban) fetchPage(ctx context.Context, mediaType, tag string, start int) ([]doubanSubject, error) {
	requestURL, err := d.buildURL(mediaType, tag, start)
	if err != nil {
		return nil, fmt.Errorf("douban: build request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, fmt.Errorf("douban: build request: %w", err)
	}
	request.Header.Set("User-Agent", d.userAgent)
	request.Header.Set("Referer", DoubanDefaultBaseURL+"/")
	request.Header.Set("Accept", "application/json, text/javascript, */*; q=0.01")

	response, err := d.http.Do(request)
	if err != nil {
		return nil, fmt.Errorf("douban: request page %d: %w", start/doubanPageSize, err)
	}
	defer response.Body.Close()

	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusForbidden:
		return nil, fmt.Errorf("douban: HTTP 403 on page %d (blocked: check User-Agent / Referer or lower request rate)", start/doubanPageSize)
	default:
		return nil, fmt.Errorf("douban: HTTP %d on page %d", response.StatusCode, start/doubanPageSize)
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, doubanMaxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("douban: read page %d: %w", start/doubanPageSize, err)
	}
	var payload doubanResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("douban: decode page %d: %w", start/doubanPageSize, err)
	}
	return payload.Subjects, nil
}

// buildURL assembles one request URL. Values are escaped, so a tag like "国产剧"
// works without the caller pre-encoding it.
func (d *Douban) buildURL(mediaType, tag string, start int) (string, error) {
	parsed, err := url.Parse(d.baseURL + doubanSearchPath)
	if err != nil {
		return "", err
	}
	query := parsed.Query()
	query.Set("type", mediaType)
	query.Set("tag", tag)
	query.Set("sort", "recommend")
	query.Set("page_limit", strconv.Itoa(doubanPageSize))
	query.Set("page_start", strconv.Itoa(start))
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

// toCandidate maps one subject onto the discovery contract.
func (s doubanSubject) toCandidate(mediaType, tag string) Candidate {
	remark := strings.TrimSpace(s.EpisodesInfo)
	if remark == "" {
		remark = strings.TrimSpace(s.Rate)
	}
	return Candidate{
		Title:      strings.TrimSpace(s.Title),
		Year:       0, // 接口不给年份：交给 match 用标题去 TMDB 找。
		MediaType:  mediaType,
		Origin:     DoubanOriginFromTag(tag),
		ExternalID: strings.TrimSpace(s.ID),
		Source:     "douban",
		Remark:     remark,
		Score:      parseDoubanRate(s.Rate),
	}
}

// parseDoubanRate parses "6.8" and maps "" / garbage to 0.
func parseDoubanRate(raw string) float64 {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0
	}
	rate, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || math.IsNaN(rate) || math.IsInf(rate, 0) {
		return 0
	}
	return rate
}

// DoubanOriginFromTag infers the production country from a douban tag. Only
// the four charts that name a country are recognized; general charts like
// "热门"/"最新" cannot be inferred and stay empty.
func DoubanOriginFromTag(tag string) string {
	switch strings.TrimSpace(tag) {
	case "韩剧":
		return "KR"
	case "美剧":
		return "US"
	case "日剧":
		return "JP"
	case "国产剧":
		return "CN"
	default:
		return ""
	}
}

// normalizeDoubanTMDBMediaType accepts the two registry types and maps everything
// else to "". "anime" is deliberately not accepted here: registry.title only
// allows tv | movie.
func normalizeDoubanTMDBMediaType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case MediaTV:
		return MediaTV
	case MediaMovie:
		return MediaMovie
	default:
		return ""
	}
}

// sleepDoubanContext waits d or until ctx is done, whichever comes first.
func sleepDoubanContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
