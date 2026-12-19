// Package pan implements the cloud-drive (网盘) source adapter.
//
// Scope: search PanSou for share links, record them as source rows (kind=pan),
// and detect 飞牛's rclone mounts. The transfer of a share into the user's own
// drive is the separate QAS handoff (qas.go + handoff.go), which speaks the
// documented quark-auto-save API and keeps the share identity as source.locator
// until the files are readable under the mount. Configure the search URL in pan[].base.
package pan

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// DefaultTimeout bounds one search request. PanSou fans out to plugins and
	// Telegram channels, so a cold request can take 20+ seconds; 30s leaves
	// room without letting a dead instance hang the CLI.
	DefaultTimeout = 30 * time.Second

	// searchPath is appended to Config.Base. PanSou's own API path is stable.
	searchPath = "/api/search"

	// maxSearchBody caps one response. 16 MiB is far above a real result set
	// (~20 KB for 48 links) and keeps a hostile/broken instance bounded.
	maxSearchBody = 16 << 20

	// defaultCloudType is the provider searched when Config.Types is empty.
	defaultCloudType = "quark"
)

// browserUA is sent because public instances may sit behind a WAF that rejects
// Go's default user agent. It is a normal desktop Chrome UA, not a spoof of a
// specific user.
const browserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

// Config describes one PanSou endpoint, matching one sources.yaml pan[] entry.
type Config struct {
	// Base is required for searches. A trailing slash is tolerated.
	Base string

	// Timeout bounds one Search call. Zero means DefaultTimeout.
	Timeout time.Duration

	// Types lists the cloud providers to query, e.g. ["quark"]. Empty means
	// ["quark"]. Order is preserved in the result.
	Types []string
}

// Result is one share link returned by PanSou.
//
// Source is kept even though it is not written to the source table: it tells
// the operator (and a future trust heuristic) whether a link came from a
// PanSou plugin ("plugin:sample") or a Telegram channel ("tg:sample").
type Result struct {
	URL      string `json:"url"`
	Password string `json:"password,omitempty"`
	Note     string `json:"note,omitempty"`
	Source   string `json:"source,omitempty"`
	DateTime string `json:"datetime,omitempty"`
}

// Client is a PanSou client. One Client owns one *http.Client so connections
// are pooled across searches; do not create a Client per request.
type Client struct {
	cfg Config
	hc  *http.Client
}

// New returns a Client for cfg, applying defaults and de-duplicating Types.
func New(cfg Config) *Client {
	cfg.Base = strings.TrimSpace(cfg.Base)
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}

	types := make([]string, 0, len(cfg.Types))
	seen := make(map[string]struct{}, len(cfg.Types))
	for _, cloudType := range cfg.Types {
		cloudType = strings.TrimSpace(cloudType)
		if cloudType == "" {
			continue
		}
		if _, dup := seen[cloudType]; dup {
			continue
		}
		seen[cloudType] = struct{}{}
		types = append(types, cloudType)
	}
	if len(types) == 0 {
		types = []string{defaultCloudType}
	}
	cfg.Types = types

	return &Client{
		cfg: cfg,
		hc:  &http.Client{Timeout: cfg.Timeout},
	}
}

// Base returns the configured PanSou root.
func (c *Client) Base() string { return c.cfg.Base }

// Types returns the effective cloud-provider filter.
func (c *Client) Types() []string {
	out := make([]string, len(c.cfg.Types))
	copy(out, c.cfg.Types)
	return out
}

// endpoint validates Config.Base and appends PanSou's search path.
func (c *Client) endpoint() (string, error) {
	base := c.Base()
	if base == "" {
		return "", fmt.Errorf("pan: configure pan[].base in sources.yaml before searching")
	}
	parsed, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("pan %s: parse base URL: %w", c.Base(), err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("pan %s: base URL scheme must be http or https", c.Base())
	}
	if parsed.Host == "" {
		return "", fmt.Errorf("pan %s: base URL is missing a host", c.Base())
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("pan %s: base URL must not contain a query or fragment", c.Base())
	}
	return strings.TrimRight(base, "/") + searchPath, nil
}

// searchRequest is PanSou's documented POST body. res=merge asks the server to
// merge plugins/channels, and cloud_types narrows the answer to one drive.
type searchRequest struct {
	KW         string   `json:"kw"`
	Res        string   `json:"res"`
	CloudTypes []string `json:"cloud_types"`
}

// searchResponse is PanSou's envelope. Code 0 means success; anything else is
// a server-side failure even when the HTTP status is 200.
type searchResponse struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Msg     string      `json:"msg"`
	Data    *searchData `json:"data"`
}

type searchData struct {
	Total        int                    `json:"total"`
	MergedByType map[string][]rawResult `json:"merged_by_type"`
}

type rawResult struct {
	URL      string `json:"url"`
	Password string `json:"password"`
	Note     string `json:"note"`
	Source   string `json:"source"`
	DateTime string `json:"datetime"`
}

// Search asks PanSou for share links matching keyword.
//
// It requests Config.Types in order and returns the results of those types,
// preserving PanSou's order inside each type. A limit > 0 truncates the final
// slice; limit <= 0 means "everything the server returned".
//
// An empty merged_by_type is a normal outcome (no match): it returns an empty
// slice and a nil error. Transport failures, timeouts, non-2xx statuses,
// oversized bodies, malformed JSON and code != 0 all return contextual errors.
func (c *Client) Search(ctx context.Context, keyword string, limit int) ([]Result, error) {
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return nil, fmt.Errorf("pan %s: search: empty keyword", c.Base())
	}
	endpoint, err := c.endpoint()
	if err != nil {
		return nil, err
	}

	payload, err := json.Marshal(searchRequest{
		KW:         keyword,
		Res:        "merge",
		CloudTypes: c.cfg.Types,
	})
	if err != nil {
		return nil, fmt.Errorf("pan %s: search %q: encode request: %w", c.Base(), keyword, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("pan %s: search %q: build request: %w", c.Base(), keyword, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", browserUA)

	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("pan %s: search %q: %w", c.Base(), keyword, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("pan %s: search %q: HTTP %d: %s",
			c.Base(), keyword, resp.StatusCode, collapseWhitespace(string(snippet)))
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSearchBody+1))
	if err != nil {
		return nil, fmt.Errorf("pan %s: search %q: read body: %w", c.Base(), keyword, err)
	}
	if len(body) > maxSearchBody {
		return nil, fmt.Errorf("pan %s: search %q: response exceeds %d bytes", c.Base(), keyword, maxSearchBody)
	}

	var envelope searchResponse
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("pan %s: search %q: decode JSON: %w", c.Base(), keyword, err)
	}
	if envelope.Code != 0 {
		message := strings.TrimSpace(envelope.Message)
		if message == "" {
			message = strings.TrimSpace(envelope.Msg)
		}
		if message == "" {
			message = "no message"
		}
		return nil, fmt.Errorf("pan %s: search %q: server returned code %d: %s",
			c.Base(), keyword, envelope.Code, message)
	}
	if envelope.Data == nil {
		return []Result{}, nil
	}

	results := make([]Result, 0, envelope.Data.Total)
	for _, cloudType := range c.cfg.Types {
		for _, raw := range envelope.Data.MergedByType[cloudType] {
			link := strings.TrimSpace(raw.URL)
			if link == "" {
				// A link without a URL cannot be recorded or transferred.
				continue
			}
			results = append(results, Result{
				URL:      link,
				Password: strings.TrimSpace(raw.Password),
				Note:     strings.TrimSpace(raw.Note),
				Source:   strings.TrimSpace(raw.Source),
				DateTime: strings.TrimSpace(raw.DateTime),
			})
			if limit > 0 && len(results) >= limit {
				return results, nil
			}
		}
	}
	return results, nil
}

// collapseWhitespace turns a multi-line HTML error body into one readable
// line. PanSou sits behind nginx/Cloudflare, whose error pages are several
// lines of markup that would otherwise wreck the CLI output.
func collapseWhitespace(text string) string {
	return strings.Join(strings.Fields(text), " ")
}
