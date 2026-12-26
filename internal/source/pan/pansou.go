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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/source/pan/panwire"
)

const (
	// DefaultTimeout bounds one search request. PanSou fans out to plugins and
	// Telegram channels, so a cold request can take 20+ seconds; 30s leaves
	// room without letting a dead instance hang the CLI.
	DefaultTimeout = 30 * time.Second

	// searchPath is appended to Config.Base. PanSou's own API path is stable.
	searchPath = "/api/search"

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
	// Base selects an explicit endpoint or BuiltinBase. No automatic fallback.
	Base string

	// Timeout bounds one Search call. Zero means DefaultTimeout.
	Timeout time.Duration

	// Types lists the cloud providers to query, e.g. ["quark"]. Empty means
	// ["quark"]. Order is preserved in the result.
	Types []string

	// Only for BuiltinBase. A grant covers one reviewed ID, never a wildcard.
	ApprovedSources []string
	DisabledSources []string
}

// Result is one share link returned by PanSou.
//
// Source is kept even though it is not written to the source table: it tells
// the operator (and a future trust heuristic) whether a link came from a
// PanSou plugin ("plugin:sample") or a Telegram channel ("tg:sample").
type Result struct {
	Type     string `json:"-"`
	URL      string `json:"url"`
	Password string `json:"password,omitempty"`
	Note     string `json:"note,omitempty"`
	Source   string `json:"source,omitempty"`
	DateTime string `json:"datetime,omitempty"`
}

// Client is a PanSou client. One Client owns one *http.Client so connections
// are pooled across searches; do not create a Client per request.
type Client struct {
	cfg     Config
	hc      *http.Client
	builtin *builtinSearch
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
	cfg.ApprovedSources = slices.Clone(cfg.ApprovedSources)
	cfg.DisabledSources = slices.Clone(cfg.DisabledSources)

	return &Client{
		cfg:     cfg,
		hc:      &http.Client{Timeout: cfg.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		builtin: &bundled,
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
		return "", errors.New("pan: invalid base URL")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", errors.New("pan: base URL scheme must be http or https")
	}
	if parsed.Hostname() == "" || parsed.User != nil {
		return "", errors.New("pan: base URL needs a host and must omit credentials")
	}
	if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return "", errors.New("pan: base URL must not contain a query or fragment")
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
	MergedByType map[string][]Result `json:"merged_by_type"`
}

// An 8 MiB array of empty objects expands to hundreds of MiB of Result
// structs. Count tokens before allocating slices. A full hit needs at most
// 14 tokens including braces, with two spare per hit for envelope fields.
func decodeReply(body []byte, dst any) error {
	const maxTokens = 16 * panwire.MaxSources * panwire.MaxHits
	if len(body) > maxTokens {
		d := json.NewDecoder(bytes.NewReader(body))
		for n := 0; ; n++ {
			if _, err := d.Token(); err != nil {
				if !errors.Is(err, io.EOF) {
					return err
				}
				break
			}
			if n >= maxTokens {
				return errors.New("excessive search response")
			}
		}
	}
	return json.Unmarshal(body, dst)
}

func validShare(raw string) bool {
	link, err := url.Parse(raw)
	return err == nil && link.User == nil && link.Hostname() != "" && (link.Scheme == "http" || link.Scheme == "https")
}

// Search preserves the share-only API. SearchWithStatus also returns partial
// coverage, source health, and leads which cannot authorize a transfer.
func (c *Client) Search(ctx context.Context, keyword string, limit int) ([]Result, error) {
	report, err := c.SearchWithStatus(ctx, keyword, limit)
	return report.Results, err
}

func (c *Client) external(ctx context.Context, keyword string, limit int) (SearchReport, error) {
	var report SearchReport
	endpoint, err := c.endpoint()
	if err != nil {
		return report, err
	}
	payload, err := json.Marshal(searchRequest{KW: keyword, Res: "merge", CloudTypes: c.cfg.Types})
	if err != nil || len(payload) > panwire.MaxRequest {
		return report, errors.New("pan: search request too large")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return report, errors.New("pan: invalid search endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", browserUA)
	resp, err := c.hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return report, context.DeadlineExceeded
		}
		return report, errors.New("pan: external search failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return report, fmt.Errorf("pan: HTTP %d: %s", resp.StatusCode, strings.ToLower(http.StatusText(resp.StatusCode)))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, panwire.MaxResponse+1))
	if err != nil {
		return report, errors.New("pan: cannot read search response")
	}
	if len(body) > panwire.MaxResponse {
		return report, fmt.Errorf("pan: response exceeds %d bytes", panwire.MaxResponse)
	}
	var envelope searchResponse
	if decodeReply(body, &envelope) != nil {
		return report, errors.New("pan: cannot decode JSON response")
	}
	if envelope.Code != 0 {
		message := strings.TrimSpace(envelope.Message)
		if message == "" {
			message = strings.TrimSpace(envelope.Msg)
		}
		return report, fmt.Errorf("pan: server returned code %d: %s", envelope.Code, publicMessage(message, keyword))
	}
	report.Results = []Result{}
	if envelope.Data == nil {
		return report, nil
	}
	kinds := c.cfg.Types
	if !slices.Contains(kinds, "magnet") && len(envelope.Data.MergedByType["magnet"]) > 0 {
		kinds = append(slices.Clone(kinds), "magnet")
	}
	for _, kind := range kinds {
		for _, raw := range envelope.Data.MergedByType[kind] {
			raw.Type = kind
			raw.URL = strings.TrimSpace(raw.URL)
			if raw.URL == "" {
				continue
			}
			raw.Source = strings.TrimSpace(raw.Source)
			raw.Note = strings.TrimSpace(raw.Note)
			if strings.HasPrefix(strings.ToLower(raw.URL), "magnet:?") {
				report.Hints = append(report.Hints, Hint{Source: raw.Source, Note: raw.Note, Magnet: raw.URL, Reason: "manifest_unavailable"})
				continue
			}
			if kind == "magnet" || !validShare(raw.URL) || (limit > 0 && len(report.Results) >= limit) {
				report.Partial = true
				continue
			}
			raw.Password = strings.TrimSpace(raw.Password)
			raw.DateTime = strings.TrimSpace(raw.DateTime)
			report.Results = append(report.Results, raw)
		}
	}
	return report, nil
}

// Preserve short, plain error descriptions. A server may echo credentials,
// share URLs, response bodies or signed requests in its message.
func publicMessage(s, keyword string) string {
	const generic = "external search failed"
	if len(s) > 120 || len(strings.Fields(s)) < 2 {
		return generic
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == ' ') {
			return generic
		}
	}
	lower := strings.ToLower(s)
	if strings.Contains(lower, strings.ToLower(keyword)) {
		return generic
	}
	for _, key := range []string{"token", "cookie", "authorization", "bearer", "secret", "password", "passcode"} {
		if strings.Contains(lower, key) {
			return generic
		}
	}
	return s
}
