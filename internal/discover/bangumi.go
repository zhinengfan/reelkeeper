package discover

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// bangumiDefaultBaseURL is the Bangumi v0 API root.
	bangumiDefaultBaseURL = "https://api.bgm.tv"

	// bangumiDefaultUserAgent is required: api.bgm.tv answers 403 to a request
	// with no User-Agent header. The format follows Bangumi's API guideline
	// (product/version plus a project URL) so they can contact us if we
	// misbehave.
	bangumiDefaultUserAgent = "reelkeeper/0.1 (https://github.com/zhinengfan/reelkeeper)"

	bangumiDefaultTimeout = 15 * time.Second

	// bangumiPageSize is the largest page this source asks for. Keeping it
	// small keeps a single failed response cheap and makes offset pagination
	// observable in tests. Bangumi accepts larger limits; there is no reason
	// to stress the API.
	bangumiPageSize = 20

	// bangumiDefaultLimit is the number of candidates returned when Options
	// leaves Limit at zero.
	bangumiDefaultLimit = 20

	// bangumiMaxResponseBytes caps one response body. The calendar response is
	// ~82 KB; anything in the megabytes is a proxy error page, not Bangumi.
	bangumiMaxResponseBytes = 8 << 20

	// bangumiErrorBodyBytes is how much of a failed response body is quoted in
	// an error. Enough to see "Forbidden"/an HTML title, small enough to keep
	// logs readable.
	bangumiErrorBodyBytes = 256
)

// BangumiConfig configures a BangumiSource. The zero value is usable: it talks
// to api.bgm.tv with the required User-Agent.
type BangumiConfig struct {
	// BaseURL overrides https://api.bgm.tv. Tests point it at httptest.
	BaseURL string
	// UserAgent overrides the default. It is never allowed to be empty on the
	// wire: an empty UA is the documented way to get a 403 from Bangumi.
	UserAgent string
	// Timeout bounds one HTTP request; zero means bangumiDefaultTimeout.
	Timeout time.Duration
}

// BangumiSource pulls anime works (not episodes) from Bangumi.
//
// Two modes are supported through Options.Tag:
//   - "" or "rank": the all-time ranking (v0/subjects?type=2&sort=rank)
//   - "calendar": the weekly broadcast table (v0/calendar)
type BangumiSource struct {
	baseURL   string
	userAgent string
	hc        *http.Client
}

// NewBangumi returns a source for cfg with defaults applied. It performs no
// network I/O; Pull validates the URL so a typo fails on use, not at startup.
func NewBangumi(cfg BangumiConfig) *BangumiSource {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = bangumiDefaultBaseURL
	}
	userAgent := strings.TrimSpace(cfg.UserAgent)
	if userAgent == "" {
		userAgent = bangumiDefaultUserAgent
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = bangumiDefaultTimeout
	}
	return &BangumiSource{
		baseURL:   baseURL,
		userAgent: userAgent,
		hc:        &http.Client{Timeout: timeout},
	}
}

// Name implements Source.
func (s *BangumiSource) Name() string { return "bangumi" }

// Pull implements Source. Options.Tag selects the mode ("rank" by default,
// "calendar" for the weekly airing table); Options.Limit caps the result.
func (s *BangumiSource) Pull(ctx context.Context, opts Options) ([]Candidate, error) {
	switch mode := strings.ToLower(strings.TrimSpace(opts.Tag)); mode {
	case "", "rank":
		return s.pullRank(ctx, opts)
	case "calendar", "daily":
		return s.pullCalendar(ctx, opts)
	default:
		return nil, fmt.Errorf("bangumi: unknown mode %q (want \"rank\" or \"calendar\")", opts.Tag)
	}
}

// pullRank pages through the ranking endpoint until Limit is reached or the
// API runs out of subjects.
func (s *BangumiSource) pullRank(ctx context.Context, opts Options) ([]Candidate, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = bangumiDefaultLimit
	}

	out := make([]Candidate, 0, min(limit, bangumiPageSize))
	offset := 0
	for len(out) < limit {
		pageSize := min(bangumiPageSize, limit-len(out))
		query := url.Values{
			"type":   {"2"}, // 2 = anime
			"sort":   {"rank"},
			"limit":  {strconv.Itoa(pageSize)},
			"offset": {strconv.Itoa(offset)},
		}
		var page bangumiSubjectPage
		if err := s.getJSON(ctx, "/v0/subjects", query, &page); err != nil {
			return nil, fmt.Errorf("bangumi: rank page offset=%d: %w", offset, err)
		}
		if len(page.Data) == 0 {
			break
		}
		for _, subject := range page.Data {
			if cand, ok := subject.candidate(); ok {
				out = append(out, cand)
			}
		}
		offset += len(page.Data)

		// A short page means this was the last one; a total, when present,
		// lets us stop without one extra request.
		if len(page.Data) < pageSize || (page.Total > 0 && offset >= page.Total) {
			break
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// pullCalendar returns the whole weekly table. Options.Limit, when positive,
// caps the flattened result; zero means "all days" because that is the useful
// default for a "what airs today" query.
func (s *BangumiSource) pullCalendar(ctx context.Context, opts Options) ([]Candidate, error) {
	var days []bangumiCalendarDay
	if err := s.getJSON(ctx, "/calendar", nil, &days); err != nil {
		return nil, fmt.Errorf("bangumi: calendar: %w", err)
	}

	out := make([]Candidate, 0, 128)
	for _, day := range days {
		weekday := strings.TrimSpace(day.Weekday.CN)
		if weekday == "" {
			weekday = strings.TrimSpace(day.Weekday.EN)
		}
		for _, subject := range day.Items {
			cand, ok := subject.candidate()
			if !ok {
				continue
			}
			// The calendar endpoint carries no platform, so the weekday is the
			// useful remark ("星期一") rather than a repeated "TV".
			cand.Remark = weekday
			out = append(out, cand)
			if opts.Limit > 0 && len(out) >= opts.Limit {
				return out, nil
			}
		}
	}
	return out, nil
}

// getJSON performs one GET and decodes a JSON body into out.
func (s *BangumiSource) getJSON(ctx context.Context, path string, query url.Values, out any) error {
	rawURL, err := s.buildURL(path, query)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fmt.Errorf("build request %q: %w", rawURL, err)
	}
	// Every request goes through here, so the UA cannot be forgotten.
	req.Header.Set("User-Agent", s.userAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := s.hc.Do(req)
	if err != nil {
		return fmt.Errorf("GET %s: %w", rawURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		snippet := bangumiErrorSnippet(resp.Body)
		if resp.StatusCode == http.StatusForbidden {
			return fmt.Errorf("GET %s: HTTP 403 (Bangumi requires a non-empty User-Agent): %s", rawURL, snippet)
		}
		return fmt.Errorf("GET %s: HTTP %d: %s", rawURL, resp.StatusCode, snippet)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, bangumiMaxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read %s: %w", rawURL, err)
	}
	if len(body) > bangumiMaxResponseBytes {
		return fmt.Errorf("read %s: response exceeds %d bytes", rawURL, bangumiMaxResponseBytes)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode %s: %w", rawURL, err)
	}
	return nil
}

// buildURL joins the configured base with path, preserving a base path prefix
// such as a reverse proxy's /bgm.
func (s *BangumiSource) buildURL(path string, query url.Values) (string, error) {
	u, err := url.Parse(s.baseURL)
	if err != nil {
		return "", fmt.Errorf("parse base URL %q: %w", s.baseURL, err)
	}
	if u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("base URL %q is not absolute", s.baseURL)
	}
	u.Path = strings.TrimRight(u.Path, "/") + path
	u.RawQuery = query.Encode()
	return u.String(), nil
}

// bangumiErrorSnippet reads a bounded, single-line excerpt of an error body.
func bangumiErrorSnippet(r io.Reader) string {
	body, _ := io.ReadAll(io.LimitReader(r, bangumiErrorBodyBytes))
	s := strings.Join(strings.Fields(string(body)), " ")
	if s == "" {
		return "(empty body)"
	}
	return s
}

// bangumiSubjectPage is one page of /v0/subjects.
type bangumiSubjectPage struct {
	Data  []bangumiSubject `json:"data"`
	Total int              `json:"total"`
	Limit int              `json:"limit"`
}

// bangumiSubject is the subset of a Bangumi subject this layer needs.
type bangumiSubject struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	NameCN   string `json:"name_cn"`
	Date     string `json:"date"`
	AirDate  string `json:"air_date"`
	Platform string `json:"platform"`
	Rating   struct {
		Score float64 `json:"score"`
	} `json:"rating"`
}

// candidate maps a subject to the source-neutral Candidate. It returns false
// for entries with no usable title or id: a nameless candidate cannot be
// matched later, so it must not enter the registry.
func (s bangumiSubject) candidate() (Candidate, bool) {
	if s.ID <= 0 {
		return Candidate{}, false
	}
	title := strings.TrimSpace(s.NameCN)
	if title == "" {
		title = strings.TrimSpace(s.Name)
	}
	if title == "" {
		return Candidate{}, false
	}
	date := s.Date
	if date == "" {
		date = s.AirDate
	}
	return Candidate{
		Title:      title,
		Year:       bangumiYear(date),
		MediaType:  MediaAnime,
		Origin:     "JP",
		ExternalID: strconv.FormatInt(s.ID, 10),
		Source:     "bangumi",
		Remark:     strings.TrimSpace(s.Platform),
		Score:      s.Rating.Score,
	}, true
}

// bangumiYear takes the leading four-digit year from a YYYY-MM-DD date.
func bangumiYear(date string) int {
	date = strings.TrimSpace(date)
	if len(date) < 4 {
		return 0
	}
	year, err := strconv.Atoi(date[:4])
	if err != nil || year < 1900 || year > 2100 {
		return 0
	}
	return year
}

// bangumiCalendarDay is one entry of /calendar.
type bangumiCalendarDay struct {
	Weekday struct {
		EN string `json:"en"`
		CN string `json:"cn"`
		JA string `json:"ja"`
	} `json:"weekday"`
	Items []bangumiSubject `json:"items"`
}

var _ Source = (*BangumiSource)(nil)
