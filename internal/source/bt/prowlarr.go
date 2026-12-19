package bt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultProwlarrTimeout bounds one search request when the config leaves
	// Timeout at zero.
	DefaultProwlarrTimeout = 30 * time.Second

	// maxTorrentBytes caps a .torrent download. Real torrents are a few hundred
	// KB; anything near this limit is a misbehaving indexer, not a torrent.
	maxTorrentBytes = 16 << 20

	// maxSearchBody caps the JSON search response. A 200 MB body would exhaust
	// memory long before it decoded.
	maxSearchBody = 8 << 20
)

// DefaultCategories searches TV (5000) and movies (2000) in Prowlarr's
// newznab-style category space. Callers may override them per search.
var DefaultCategories = []int{5000, 2000}

// ProwlarrConfig is one Prowlarr endpoint. APIKey comes from an environment
// variable (PROWLARR_API_KEY by default) and must never be written to disk.
type ProwlarrConfig struct {
	URL     string        // Base URL, e.g. http://prowlarr:9696.
	APIKey  string        // X-Api-Key value; empty is rejected by NewProwlarr.
	Timeout time.Duration // Whole-request timeout; zero means DefaultProwlarrTimeout.
}

// Release is one search hit, already normalized to what selection needs.
type Release struct {
	GUID        string    // Prowlarr's stable release id when supplied.
	Title       string    // Torrent name, the only text later naming may use.
	Size        int64     // Bytes reported by the indexer (an estimate, like seeders).
	Seeders     int       // Indexer's estimate; qBittorrent's real swarm may differ.
	Indexer     string    // Prowlarr indexer display name, for diagnostics.
	DownloadURL string    // Prowlarr proxy or external .torrent URL.
	MagnetURL   string    // Only a real magnet: URI; preferred because qB can fetch it directly.
	PublishDate time.Time // Zero when the indexer omitted or malformed it.

	// InfoURL is the indexer's human page. It is kept for diagnostics only and
	// is never fetched.
	InfoURL string

	// Protocol is "torrent" or "usenet". qBittorrent only accepts torrents, so
	// Search drops everything else.
	Protocol string

	// MediaType is the type the indexer's newznab category states ("tv" /
	// "movie"), or "" when the answer carries no usable category. It is
	// identity evidence: a movie hit is eliminated from a tv search, while an
	// uncategorised hit is kept (missing evidence is not a conflict).
	MediaType string
}

// ProwlarrClient is a Prowlarr HTTP client. It reuses one *http.Client so
// connections are pooled across searches.
type ProwlarrClient struct {
	cfg  ProwlarrConfig
	base *url.URL
	hc   *http.Client
}

// NewProwlarr validates cfg and returns a client. A missing API key is a
// configuration error, not a 401 later: the operator can fix it immediately.
func NewProwlarr(cfg ProwlarrConfig) (*ProwlarrClient, error) {
	base, err := parseBaseURL(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("prowlarr: %w", err)
	}
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("prowlarr: API key is empty (set PROWLARR_API_KEY)")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultProwlarrTimeout
	}
	return &ProwlarrClient{
		cfg:  cfg,
		base: base,
		hc: &http.Client{
			Timeout: cfg.Timeout,
			Transport: &prowlarrTransport{
				origin: prowlarrOrigin(base),
				apiKey: cfg.APIKey,
				next:   http.DefaultTransport,
			},
		},
	}, nil
}

type prowlarrTransport struct {
	origin string
	apiKey string
	next   http.RoundTripper
}

// RoundTrip applies the key to each destination after the client resolves redirects.
func (t *prowlarrTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	if prowlarrOrigin(req.URL) == t.origin {
		req.Header.Set("X-Api-Key", t.apiKey)
	} else {
		req.Header.Del("X-Api-Key")
	}
	return t.next.RoundTrip(req)
}

func prowlarrOrigin(u *url.URL) string {
	host := u.Hostname()
	if addr, err := netip.ParseAddr(host); err == nil {
		host = addr.String()
	} else {
		// DNS names are ASCII case-insensitive. Keep non-ASCII labels distinct.
		host = strings.Map(func(r rune) rune {
			if r >= 'A' && r <= 'Z' {
				return r + ('a' - 'A')
			}
			return r
		}, host)
	}
	port := u.Port()
	if port != "" {
		port = strings.TrimLeft(port, "0")
	} else {
		switch u.Scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	return u.Scheme + "://" + net.JoinHostPort(host, port)
}

// Config returns the effective configuration, including defaults.
func (c *ProwlarrClient) Config() ProwlarrConfig { return c.cfg }

// Search queries Prowlarr's unified search endpoint. An empty result is a
// successful search, not an error. A 401/403 becomes ErrUnauthorized.
func (c *ProwlarrClient) Search(ctx context.Context, query string, categories []int) ([]Release, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, errors.New("prowlarr search: query is empty")
	}
	if len(categories) == 0 {
		categories = DefaultCategories
	}

	endpoint := c.base.JoinPath("api/v1/search")
	params := endpoint.Query()
	params.Set("query", query)
	params.Set("type", "search")
	for _, category := range categories {
		params.Add("categories", strconv.Itoa(category))
	}
	endpoint.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("prowlarr search %q: build request: %w", query, err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("prowlarr search %q: %w", query, classifyTransportError(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("%w: prowlarr search %q returned HTTP %d; check PROWLARR_API_KEY",
			ErrUnauthorized, query, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("prowlarr search %q: HTTP %d: %s",
			query, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var payload []prowlarrRelease
	decoder := json.NewDecoder(io.LimitReader(resp.Body, maxSearchBody))
	if err := decoder.Decode(&payload); err != nil {
		if errors.Is(err, io.EOF) {
			// An empty body is an empty result set on some Prowlarr builds.
			return []Release{}, nil
		}
		return nil, fmt.Errorf("prowlarr search %q: decode response: %w", query, err)
	}

	releases := make([]Release, 0, len(payload))
	for _, item := range payload {
		protocol := strings.ToLower(strings.TrimSpace(item.Protocol))
		if protocol != "" && protocol != "torrent" {
			// Usenet releases cannot be added to qBittorrent; silently keeping
			// them would make Select pick an unusable "best" candidate.
			continue
		}
		release := Release{
			GUID:        strings.TrimSpace(item.GUID),
			Title:       strings.TrimSpace(item.Title),
			Size:        item.Size,
			Seeders:     item.Seeders,
			Indexer:     strings.TrimSpace(item.Indexer),
			DownloadURL: strings.TrimSpace(item.DownloadURL),
			InfoURL:     strings.TrimSpace(item.InfoURL),
			Protocol:    protocol,
			MediaType:   MediaTypeForCategories(item.categoryIDs()),
		}
		// Prowlarr's magnetUrl is not always a magnet: Mikan and Nyaa put the
		// indexer's own HTTP /download proxy there. MagnetURL means "a magnet:
		// URI" and nothing else; any other value belongs in DownloadURL, which
		// the caller fetches and uploads to qBittorrent as a file.
		rawMagnet := strings.TrimSpace(item.MagnetURL)
		switch {
		case isMagnetURI(rawMagnet):
			release.MagnetURL = rawMagnet
		case rawMagnet != "" && release.DownloadURL == "":
			release.DownloadURL = rawMagnet
		}
		if release.MagnetURL == "" {
			if guid := strings.TrimSpace(item.GUID); isMagnetURI(guid) {
				// Some indexers put the magnet in guid and leave magnetUrl null.
				release.MagnetURL = guid
			}
		}
		release.PublishDate = parseProwlarrDate(item.PublishDate)
		releases = append(releases, release)
	}
	return releases, nil
}

// Download fetches .torrent bytes for the caller to upload to qBittorrent.
func (c *ProwlarrClient) Download(ctx context.Context, downloadURL string) ([]byte, error) {
	downloadURL = strings.TrimSpace(downloadURL)
	if downloadURL == "" {
		return nil, errors.New("prowlarr download: URL is empty")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return nil, fmt.Errorf("prowlarr download: build request: %w", err)
	}

	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("prowlarr download: %w", classifyTransportError(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("%w: prowlarr download returned HTTP %d; check PROWLARR_API_KEY",
			ErrUnauthorized, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("prowlarr download: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTorrentBytes+1))
	if err != nil {
		return nil, fmt.Errorf("prowlarr download: read body: %w", err)
	}
	if len(data) > maxTorrentBytes {
		return nil, fmt.Errorf("prowlarr download: response exceeds %d bytes", maxTorrentBytes)
	}
	if len(data) == 0 {
		return nil, errors.New("prowlarr download: empty response")
	}
	return data, nil
}

// prowlarrRelease mirrors the fields this adapter reads from the Prowlarr v1
// search response. Unknown fields are ignored by encoding/json.
type prowlarrRelease struct {
	GUID        string        `json:"guid"`
	Title       string        `json:"title"`
	Size        int64         `json:"size"`
	Seeders     int           `json:"seeders"`
	Indexer     string        `json:"indexer"`
	DownloadURL string        `json:"downloadUrl"`
	MagnetURL   string        `json:"magnetUrl"`
	InfoURL     string        `json:"infoUrl"`
	PublishDate string        `json:"publishDate"`
	Protocol    string        `json:"protocol"`
	Categories  []prowlarrCat `json:"categories"`
}

// prowlarrCat is one newznab category Prowlarr attaches to a search hit.
type prowlarrCat struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// categoryIDs flattens the category list for MediaTypeForCategories.
func (r prowlarrRelease) categoryIDs() []int {
	if len(r.Categories) == 0 {
		return nil
	}
	ids := make([]int, 0, len(r.Categories))
	for _, category := range r.Categories {
		ids = append(ids, category.ID)
	}
	return ids
}

// isMagnetURI reports whether raw is a real magnet link. The scheme decides:
// Prowlarr's magnetUrl field also carries its own HTTP /download proxy for
// indexers like Mikan and Nyaa.
func isMagnetURI(raw string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(raw)), "magnet:")
}

// parseProwlarrDate accepts RFC3339 and the two other layouts Prowlarr
// forwards from indexers. A malformed date must not fail a search.
func parseProwlarrDate(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	layouts := []string{
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed
		}
	}
	return time.Time{}
}

func parseBaseURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("URL is empty")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse URL %q: %w", raw, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("URL %q must use http or https", raw)
	}
	if parsed.Host == "" {
		return nil, fmt.Errorf("URL %q has no host", raw)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("URL %q must not contain a query or fragment", raw)
	}
	return parsed, nil
}

// classifyTransportError turns "the deadline expired" into ErrTimeout so
// callers can tell a slow indexer from a broken URL with errors.Is.
func classifyTransportError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %v", ErrTimeout, err)
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return fmt.Errorf("%w: %v", ErrTimeout, err)
	}
	return err
}
