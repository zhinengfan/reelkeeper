// Package cms implements the AppleCMS/maccms source adapter: it searches a
// CMS site, splits its play lines, and probes addresses until it finds a
// playable m3u8.
//
// It deliberately stops at "here is a playable address". Parsing m3u8
// contents, AES-128 decryption, the playback endpoint, and writing strm files
// belong to the playback/materialization layers, not to this package.
package cms

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultTimeout bounds one full HTTP request when Config.Timeout is unset.
	DefaultTimeout = 20 * time.Second

	// DefaultProbeTimeout bounds a single Probe candidate. A dead address must
	// not be able to stall the whole line-selection chain.
	DefaultProbeTimeout = 8 * time.Second

	// desktopUA is a desktop Chrome UA. Many CMS sites reject Go's default
	// user agent (or any non-browser UA) before serving JSON.
	desktopUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

// Config describes one CMS site, matching one entry of sources.yaml.
type Config struct {
	Key     string        // Stable site key, e.g. "demoalpha".
	Name    string        // Display name, e.g. "示例甲".
	API     string        // AppleCMS API base, e.g. https://alpha.example/api.php/provide/vod/.
	Referer string        // The site's real domain, e.g. https://www.alpha.example/.
	Timeout time.Duration // Whole-request timeout; zero means DefaultTimeout.
	Purpose Purpose       // Zero or unknown uses PurposeBackground.

	// ProbeTimeout bounds one Probe candidate; zero means DefaultProbeTimeout.
	// It is optional beyond the Config contract: call sites that do not
	// care about per-candidate probing can leave it alone.
	ProbeTimeout time.Duration

	// Endpoints is the ordered API endpoint list of one site: the identity
	// baseline first, then mirrors. Empty means the
	// single api above, so a sources.yaml without mirrors keeps working.
	// When set, API/Referer are ignored by the adapter's own calls and are kept
	// only for consumers that read the base URL directly.
	Endpoints []Endpoint

	// APIPolicy adds a station-wide gate above the existing physical endpoint
	// quotas and cooldowns. Zero disables the gate. Strict stations fill it in
	// the config mapping; Probe/playlist/segment calls never use it.
	APIPolicy APIPolicy
}

// Client is a CMS site client. One Client owns one *http.Client so that
// connections are pooled across Search and Probe calls; do not create a new
// Client per request.
type Client struct {
	cfg   Config
	hc    *http.Client
	cache *ResultCache
	gates *siteGateRegistry
}

// New returns a Client for cfg, applying timeout defaults.
func New(cfg Config) *Client {
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.Purpose != PurposePlayback {
		cfg.Purpose = PurposeBackground
	}
	return &Client{
		cfg:   cfg,
		hc:    &http.Client{Timeout: cfg.Timeout},
		cache: NewResultCache(DefaultResultCacheCapacity),
		gates: newSiteGateRegistry(),
	}
}

// Config returns the effective configuration, including timeout defaults.
func (c *Client) Config() Config { return c.cfg }

// ShareRoundState attaches one auto round's cache and admission gates without
// changing the client's site/purpose configuration.
func (c *Client) ShareRoundState(cache *ResultCache, gates *SiteGateRegistry) *Client {
	if c == nil {
		return c
	}
	if cache != nil {
		c.cache = cache
	}
	if gates != nil {
		c.gates = gates
	}
	return c
}

// CoolSite applies a station-level cooldown after a logical 429. It is separate
// from the physical endpoint circuit so sibling endpoints are not hammered by
// the next call while Retry-After is active.
func (c *Client) CoolSite(until time.Time) {
	if c != nil {
		c.gates.cool(c.site(), c.cfg.Purpose, until)
	}
}

// ExpireResults advances only this cache's clock. It is used by deterministic
// tests; production TTLs always use the real clock.
func (c *Client) ExpireResults(age time.Duration) {
	if c != nil && c.cache != nil {
		c.cache.mu.Lock()
		base := c.cache.now()
		c.cache.now = func() time.Time { return base.Add(age) }
		c.cache.mu.Unlock()
	}
}

// ShareState makes clients built from the same station configuration share the
// process-local gate and positive-result cache. The receiver owns that scope.
func (c *Client) ShareState(owner *Client) *Client {
	if c == nil || owner == nil || c == owner {
		return c
	}
	c.gates, c.cache = owner.gates, owner.cache
	return c
}

// site is a human-readable identifier for error messages.
func (c *Client) site() string {
	switch {
	case c.cfg.Key != "":
		return c.cfg.Key
	case c.cfg.Name != "":
		return c.cfg.Name
	case c.cfg.API != "":
		return c.cfg.API
	default:
		return "cms"
	}
}

// referer returns the configured Referer, or the API origin when it is empty.
// It describes the single-API endpoint; per-endpoint callers use
// Endpoint.referer instead.
func (c *Client) referer() string {
	if c.cfg.Referer != "" {
		return c.cfg.Referer
	}
	return originOf(c.cfg.API)
}

// newRequest builds a GET carrying the headers CMS sites require. Every HTTP
// call in this package goes through here so the UA/Referer cannot be forgotten.
func (c *Client) newRequest(ctx context.Context, rawURL string) (*http.Request, error) {
	return c.newRequestWithReferer(ctx, rawURL, c.referer())
}

// newRequestWithReferer is newRequest with an explicit Referer, which endpoint
// failover needs: a mirror must be asked with its own domain, not the primary's.
func (c *Client) newRequestWithReferer(ctx context.Context, rawURL, referer string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		// rawURL can carry an API key (the endpoint base preserves its query),
		// and the parse error quotes it; the displayed message must lose it
		// while the cause stays reachable for errors.Is / errors.As.
		return nil, &displayError{
			msg: fmt.Sprintf("build request %q: %s", redactUpstreamURL(rawURL), redactUpstreamText(err.Error())),
			err: err,
		}
	}
	req.Header.Set("User-Agent", desktopUA)
	if ref := strings.TrimSpace(referer); ref != "" {
		req.Header.Set("Referer", ref)
	}
	return req, nil
}

// searchURL appends ac=detail and wd=<keyword> to one endpoint's API base,
// preserving any query already present in the base.
func (c *Client) searchURL(apiBase, keyword string) (string, error) {
	return c.queryURL(apiBase, "wd", keyword)
}

// detailURL appends ac=detail and ids=<vodID> to one endpoint's API base.
func (c *Client) detailURL(apiBase string, vodID int64) (string, error) {
	return c.queryURL(apiBase, "ids", strconv.FormatInt(vodID, 10))
}

// classURL appends ac=detail and a category parameter (t=<id> or class=<name>).
func (c *Client) classURL(apiBase, key, value string) (string, error) {
	return c.queryURL(apiBase, key, value)
}

// queryURL adds ac=detail plus one query parameter to an endpoint base,
// preserving parameters already present (some sites carry an API key there).
func (c *Client) queryURL(apiBase, key, value string) (string, error) {
	if strings.TrimSpace(apiBase) == "" {
		return "", fmt.Errorf("cms %s: Config.API is empty", c.site())
	}
	u, err := url.Parse(apiBase)
	if err != nil {
		// The API base may carry an API key as a query parameter; the message is
		// operator/diagnostic-facing, so sanitize it like every other URL. The
		// parse error itself quotes the raw base, so the display stays redacted
		// while the cause stays reachable for errors.Is / errors.As.
		return "", &displayError{
			msg: fmt.Sprintf("cms %s: parse API %q: %s", c.site(), redactUpstreamURL(apiBase), redactUpstreamText(err.Error())),
			err: err,
		}
	}
	if u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("cms %s: API %q is not an absolute URL", c.site(), redactUpstreamURL(apiBase))
	}
	q := u.Query()
	q.Set("ac", "detail")
	q.Set(key, value)
	u.RawQuery = q.Encode()
	return u.String(), nil
}
