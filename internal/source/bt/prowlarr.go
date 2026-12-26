package bt

import (
	"bytes"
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

// DefaultProwlarrTimeout bounds legacy requests. SearchWithStatus uses the
// shorter of that timeout and the remaining per-source budget.
const DefaultProwlarrTimeout = 30 * time.Second

// DefaultCategories searches TV (5000) and movies (2000) in Prowlarr's
// newznab-style category space. Callers may override them per search.
var DefaultCategories = []int{5000, 2000}

// ProwlarrConfig is one Prowlarr endpoint. APIKey comes from an environment
// variable (PROWLARR_API_KEY by default) and must never be written to disk.
type ProwlarrConfig struct {
	IndexerIDs []int
	URL        string        // Base URL, e.g. http://prowlarr:9696.
	APIKey     string        `json:"-"` // X-Api-Key value; empty is rejected by NewProwlarr.
	Timeout    time.Duration // Whole-request timeout; zero means DefaultProwlarrTimeout.
}

// Release is one search hit, already normalized to what selection needs.
type Release struct {
	GUID        string    `json:"-"` // Prowlarr's stable release id when supplied.
	Title       string    // Torrent name, the only text later naming may use.
	Size        int64     // Bytes reported by the indexer (an estimate, like seeders).
	Seeders     int       // Indexer's estimate; qBittorrent's real swarm may differ.
	Indexer     string    // Indexer display name, for diagnostics.
	IndexerID   int       // Prowlarr ID within the configured instance.
	DownloadURL string    `json:"-"` // Prowlarr proxy or external .torrent URL.
	MagnetURL   string    `json:"-"` // Only a real magnet: URI; preferred because qB can fetch it directly.
	PublishDate time.Time // Zero when the indexer omitted or malformed it.

	// InfoURL is the indexer's human page. It is kept for diagnostics only and
	// is never fetched.
	InfoURL string `json:"-"`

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
	cfg    ProwlarrConfig
	base   *url.URL
	hc     *http.Client
	health indexerHealth
	slots  chan struct{}
}

// NewProwlarr validates cfg and returns a client. A missing API key is a
// configuration error, not a 401 later: the operator can fix it immediately.
func NewProwlarr(cfg ProwlarrConfig) (*ProwlarrClient, error) {
	base, err := parseBaseURL(cfg.URL)
	if err != nil || base.User != nil || base.Hostname() == "" {
		return nil, errors.New("prowlarr: invalid base URL")
	}
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("prowlarr: API key is empty (set PROWLARR_API_KEY)")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultProwlarrTimeout
	}
	return &ProwlarrClient{
		cfg:   cfg,
		base:  base,
		hc:    newIndexerHTTP(base, cfg.APIKey, false, cfg.Timeout),
		slots: make(chan struct{}, 2),
	}, nil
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

// Search is the legacy single endpoint call. Use SearchWithStatus for
// per-indexer discovery, timeouts and diagnostics.
func (c *ProwlarrClient) Search(ctx context.Context, query string, categories []int) ([]Release, error) {
	return c.search(ctx, query, categories, 0)
}

func (c *ProwlarrClient) search(ctx context.Context, query string, categories []int, indexerID int) ([]Release, error) {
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
	if indexerID > 0 {
		params.Set("indexerIds", strconv.Itoa(indexerID))
	}
	for _, category := range categories {
		params.Add("categories", strconv.Itoa(category))
	}
	endpoint.RawQuery = params.Encode()

	data, err := indexerGET(ctx, c.hc, endpoint, "application/json", maxSearchBody)
	if errors.Is(err, ErrUnauthorized) {
		return nil, fmt.Errorf("%w: prowlarr search, check PROWLARR_API_KEY", err)
	}
	if err != nil {
		return nil, fmt.Errorf("prowlarr search: %w", err)
	}
	if indexerID == 0 && len(bytes.TrimSpace(data)) == 0 {
		return []Release{}, nil
	}
	payload, err := decodeList[prowlarrRelease](data)
	if err != nil {
		return nil, err
	}
	releases := make([]Release, 0, len(payload))
	for _, item := range payload {
		if indexerID > 0 && item.IndexerID != 0 && item.IndexerID != indexerID {
			return nil, errIndexerResponse
		}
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
			IndexerID:   indexerID,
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
	return downloadTorrent(ctx, c.hc, c.base, downloadURL)
}

func decodeList[T any](data []byte) ([]T, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if tok, err := decoder.Token(); err != nil || tok != json.Delim('[') {
		return nil, errIndexerResponse
	}
	var items []T
	for decoder.More() {
		var item *T
		if len(items) == maxSearchItems {
			return nil, errResponseSize
		}
		if decoder.Decode(&item) != nil || item == nil {
			return nil, errIndexerResponse
		}
		items = append(items, *item)
	}
	if tok, err := decoder.Token(); err != nil || tok != json.Delim(']') {
		return nil, errIndexerResponse
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errIndexerResponse
	}
	return items, nil
}

// prowlarrRelease mirrors the fields this adapter reads from the Prowlarr v1
// search response. Unknown fields are ignored by encoding/json.
type prowlarrRelease struct {
	IndexerID   int           `json:"indexerId"`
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
