package bt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultQBTimeout bounds one qBittorrent API request when Config.Timeout
	// is zero. Add/list operations are tiny; 30s is already generous.
	DefaultQBTimeout = 30 * time.Second

	// maxQBResponseBody caps API responses. /torrents/info for a large library
	// is a few MB at most; an unbounded read would be a memory bug.
	maxQBResponseBody = 16 << 20
)

// QBConfig is one qBittorrent WebUI endpoint. Username/Password come from
// environment variables and must never be logged. Both may be empty when the
// client's local-auth bypass is enabled for the operator's LAN subnet,
// but a normal installation will reject that with ErrUnauthorized.
type QBConfig struct {
	URL      string        // Base URL, e.g. http://qbittorrent:8086.
	Username string        // From QB_USERNAME.
	Password string        // From QB_PASSWORD.
	Timeout  time.Duration // Whole-request timeout; zero means DefaultQBTimeout.
}

// TorrentInfo is the subset of qBittorrent's /torrents/info fields this
// adapter uses. JSON tags are the qBittorrent names.
type TorrentInfo struct {
	Hash         string  `json:"hash"`
	Name         string  `json:"name"`
	Size         int64   `json:"size"`
	Progress     float64 `json:"progress"`
	State        string  `json:"state"`
	SavePath     string  `json:"save_path"`
	ContentPath  string  `json:"content_path"`
	Category     string  `json:"category"`
	Tags         string  `json:"tags"`
	Downloaded   int64   `json:"downloaded"`
	AmountLeft   int64   `json:"amount_left"`
	DLSpeed      int64   `json:"dlspeed"`
	ETA          int64   `json:"eta"`
	CompletionOn int64   `json:"completion_on"`
	Seeds        int     `json:"num_complete"`   // Swarm seeders qB currently sees.
	Peers        int     `json:"num_incomplete"` // Swarm leechers qB currently sees.
}

// FileInfo is one entry of /torrents/files.
type FileInfo struct {
	Index        *int    `json:"index"` // nil when absent; zero is a valid file index.
	Name         string  `json:"name"`  // Relative to the torrent root; includes folders.
	Size         int64   `json:"size"`
	Progress     float64 `json:"progress"`
	Priority     int     `json:"priority"` // 0 = do not download.
	IsSeed       bool    `json:"is_seed"`
	Availability float64 `json:"availability"`
}

// QBClient is a qBittorrent WebUI API v2 client. It keeps a cookie jar so the
// SID obtained by Login is reused by every later call, and logs in lazily on
// the first request.
type QBClient struct {
	cfg  QBConfig
	base string
	hc   *http.Client

	mu       sync.Mutex // guards loggedIn and loginCount
	loggedIn bool
	logins   int // successful login calls, exported to tests through LoginCount
}

// NewQB validates cfg and returns a client. Cookies are stored with the
// standard library jar: no per-call login, and a 403 triggers exactly one
// re-login before failing.
func NewQB(cfg QBConfig) (*QBClient, error) {
	base, err := parseBaseURL(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("qbittorrent: %w", err)
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultQBTimeout
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, fmt.Errorf("qbittorrent: create cookie jar: %w", err)
	}
	return &QBClient{
		cfg:  cfg,
		base: strings.TrimRight(base.String(), "/"),
		hc: &http.Client{
			Timeout: cfg.Timeout, Jar: jar,
			// Never replay credentials or a torrent command at a redirected URL.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// Config returns the effective configuration, including defaults.
func (c *QBClient) Config() QBConfig { return c.cfg }

// LoginCount reports how many successful logins this client performed. Tests
// use it to prove cookie reuse; production code should ignore it.
func (c *QBClient) LoginCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.logins
}

// Login authenticates and stores the SID cookie in the client's jar.
func (c *QBClient) Login(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loginLocked(ctx)
}

// loginLocked performs the login request. The caller holds c.mu.
func (c *QBClient) loginLocked(ctx context.Context) error {
	form := url.Values{}
	form.Set("username", c.cfg.Username)
	form.Set("password", c.cfg.Password)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/api/v2/auth/login",
		strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("qbittorrent login: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// qBittorrent 4.1+ rejects API calls without a Referer/Origin that matches
	// the WebUI, as CSRF protection. Both are harmless on older versions.
	req.Header.Set("Referer", c.base+"/")
	req.Header.Set("Origin", c.base)

	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("qbittorrent login: %w", classifyTransportError(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w: qBittorrent login returned HTTP %d; check QB_USERNAME/QB_PASSWORD",
			ErrUnauthorized, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("qbittorrent login: HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if err != nil {
		return fmt.Errorf("qbittorrent login: read response: %w", err)
	}
	answer := strings.TrimSpace(string(body))
	switch {
	case strings.HasPrefix(answer, "Ok"):
		c.loggedIn = true
		c.logins++
		return nil
	case strings.HasPrefix(answer, "Fails"), strings.HasPrefix(answer, "Unauthorized"):
		c.loggedIn = false
		return fmt.Errorf("%w: qBittorrent rejected the credentials; check QB_USERNAME/QB_PASSWORD",
			ErrUnauthorized)
	default:
		c.loggedIn = false
		return fmt.Errorf("qbittorrent login: unexpected response %q", truncate(answer, 120))
	}
}

// ensureLogin logs in once. Later calls are a cheap mutex check; the cookie
// jar carries the SID for all requests.
func (c *QBClient) ensureLogin(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loggedIn {
		return nil
	}
	return c.loginLocked(ctx)
}

// do sends a request built by build, logging in first. A 401/403 triggers one
// re-login (the SID may have expired after a WebUI restart) and one retry;
// after that the error is ErrUnauthorized.
func (c *QBClient) do(ctx context.Context, build func() (*http.Request, error)) (*http.Response, error) {
	for attempt := 0; attempt < 2; attempt++ {
		if err := c.ensureLogin(ctx); err != nil {
			return nil, err
		}
		req, err := build()
		if err != nil {
			return nil, err
		}
		resp, err := c.hc.Do(req)
		if err != nil {
			return nil, classifyTransportError(err)
		}
		if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
			return resp, nil
		}
		resp.Body.Close()
		c.mu.Lock()
		c.loggedIn = false
		c.mu.Unlock()
		if attempt == 1 {
			return nil, fmt.Errorf("%w: qBittorrent rejected the request with HTTP %d",
				ErrUnauthorized, resp.StatusCode)
		}
	}
	return nil, fmt.Errorf("%w: qBittorrent request failed", ErrUnauthorized)
}

// ErrAddRejected means qBittorrent answered "Fails". The add may already exist,
// so callers must reconcile with Info(hash) instead of treating this as proof
// that no torrent was created.
var ErrAddRejected = errors.New("qbittorrent add: rejected (duplicate or invalid torrent)")

// AddOptions carries stable qB facts used by the neutral download adapter.
type AddOptions struct {
	SavePath string
	Category string
	Tags     []string
	Stopped  bool // Add stopped with the original file layout for preselection.
}

// Add hands a magnet URI (or a plain http URL qBittorrent can fetch) to the
// downloader. savePath empty means "use the client's default save path".
func (c *QBClient) Add(ctx context.Context, magnetOrURL, savePath string) error {
	return c.AddWithOptions(ctx, magnetOrURL, "", AddOptions{SavePath: savePath})
}

// AddWithOptions submits one magnet/URL with explicit save path, category and
// tags. It is the same client and endpoint as Add; no second qB integration is
// introduced.
func (c *QBClient) AddWithOptions(ctx context.Context, magnetOrURL, fileName string, opts AddOptions) error {
	magnetOrURL = strings.TrimSpace(magnetOrURL)
	if magnetOrURL == "" {
		return errors.New("qbittorrent add: magnet or URL is empty")
	}
	// qB treats each line of urls as a separate torrent.
	if strings.ContainsAny(magnetOrURL, "\r\n") {
		return errors.New("qbittorrent add: expected a single magnet or URL")
	}
	lower := strings.ToLower(magnetOrURL)
	if !strings.HasPrefix(lower, "magnet:") && !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return fmt.Errorf("qbittorrent add: %q is not a magnet or http(s) URL", truncate(magnetOrURL, 60))
	}
	return c.add(ctx, map[string]string{"urls": magnetOrURL}, "", opts, nil...)
}

// AddFile uploads a .torrent body. Prowlarr's download URLs require its API
// key, which qBittorrent does not have, so the caller fetches the bytes and
// hands them over here.
func (c *QBClient) AddFile(ctx context.Context, name string, data []byte, savePath string) error {
	return c.AddFileWithOptions(ctx, name, data, AddOptions{SavePath: savePath})
}

// AddFileWithOptions uploads one .torrent body with the same stable facts as
// AddWithOptions.
func (c *QBClient) AddFileWithOptions(ctx context.Context, name string, data []byte, opts AddOptions) error {
	if len(data) == 0 {
		return errors.New("qbittorrent add file: empty torrent")
	}
	if strings.ContainsAny(name, "\r\n") {
		return errors.New("qbittorrent add file: invalid multipart filename")
	}
	if strings.TrimSpace(name) == "" {
		name = "release.torrent"
	}
	if !strings.HasSuffix(strings.ToLower(name), ".torrent") {
		name += ".torrent"
	}
	return c.add(ctx, nil, name, opts, data)
}

// add posts one multipart/form-data request. qBittorrent requires multipart
// for the torrents/add endpoint; urlencoded works on some versions but not all.
func (c *QBClient) add(ctx context.Context, fields map[string]string, fileName string, opts AddOptions, data ...[]byte) error {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	if opts.Stopped {
		supported, err := c.SelectionSupported(ctx)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrCommandNotSent, err)
		}
		if !supported {
			return fmt.Errorf("%w: Web API does not support file selection", ErrCommandNotSent)
		}
		if err := writer.WriteField("contentLayout", "Original"); err != nil {
			return fmt.Errorf("qbittorrent add: write contentLayout: %w", err)
		}
	}
	for key, value := range fields {
		if err := writer.WriteField(key, value); err != nil {
			return fmt.Errorf("qbittorrent add: write field %s: %w", key, err)
		}
	}
	if opts.SavePath != "" {
		if err := writer.WriteField("savepath", opts.SavePath); err != nil {
			return fmt.Errorf("qbittorrent add: write savepath: %w", err)
		}
	}
	if opts.Category != "" {
		if err := writer.WriteField("category", opts.Category); err != nil {
			return fmt.Errorf("qbittorrent add: write category: %w", err)
		}
	}
	if len(opts.Tags) > 0 {
		if err := writer.WriteField("tags", strings.Join(opts.Tags, ",")); err != nil {
			return fmt.Errorf("qbittorrent add: write tags: %w", err)
		}
	}
	// autoTMM=false keeps the explicit savepath; without it many qB setups
	// redirect the torrent into a category folder and the materializer then
	// looks in the wrong place.
	if err := writer.WriteField("autoTMM", "false"); err != nil {
		return fmt.Errorf("qbittorrent add: write autoTMM: %w", err)
	}
	// Override the global preference under both qB 4 and qB 5 field names.
	for _, field := range []string{"paused", "stopped"} {
		if err := writer.WriteField(field, strconv.FormatBool(opts.Stopped)); err != nil {
			return fmt.Errorf("qbittorrent add: write %s: %w", field, err)
		}
	}
	if len(data) > 0 {
		part, err := writer.CreateFormFile("torrents", fileName)
		if err != nil {
			return fmt.Errorf("qbittorrent add: create file part: %w", err)
		}
		if _, err := part.Write(data[0]); err != nil {
			return fmt.Errorf("qbittorrent add: write torrent: %w", err)
		}
	}
	contentType := writer.FormDataContentType()
	if err := writer.Close(); err != nil {
		return fmt.Errorf("qbittorrent add: close multipart writer: %w", err)
	}

	// Keep the payload as bytes: c.do may retry once after a 403, and a
	// consumed bytes.Buffer would send an empty body on the retry.
	payload := body.Bytes()
	resp, err := c.do(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/api/v2/torrents/add", bytes.NewReader(payload))
		if err != nil {
			return nil, fmt.Errorf("qbittorrent add: build request: %w", err)
		}
		req.Header.Set("Content-Type", contentType)
		return req, nil
	})
	if err != nil {
		return fmt.Errorf("qbittorrent add: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("qbittorrent add: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if err != nil {
		return fmt.Errorf("qbittorrent add: read response: %w", err)
	}
	if strings.HasPrefix(strings.TrimSpace(string(answer)), "Fails") {
		return ErrAddRejected
	}
	return nil
}

// Info returns one torrent by hash. A missing hash maps to ErrTorrentNotFound
// so callers can distinguish "still adding" from a transport failure.
func (c *QBClient) Info(ctx context.Context, hash string) (*TorrentInfo, error) {
	hash, err := normalizeHash(hash)
	if err != nil {
		return nil, fmt.Errorf("qbittorrent info: %w", err)
	}
	var torrents []TorrentInfo
	if err := c.getJSON(ctx, "/api/v2/torrents/info?hashes="+url.QueryEscape(hash), &torrents); err != nil {
		return nil, fmt.Errorf("qbittorrent info %s: %w", hash, err)
	}
	if torrents != nil && len(torrents) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrTorrentNotFound, hash)
	}
	if len(torrents) != 1 || !strings.EqualFold(torrents[0].Hash, hash) {
		return nil, errors.New("qbittorrent info: response does not identify the requested torrent")
	}
	return &torrents[0], nil
}

// List returns every torrent. "rk source check" uses it as a liveness probe;
// the materializer never needs the whole list.
func (c *QBClient) List(ctx context.Context) ([]TorrentInfo, error) {
	var torrents []TorrentInfo
	if err := c.getJSON(ctx, "/api/v2/torrents/info", &torrents); err != nil {
		return nil, fmt.Errorf("qbittorrent list: %w", err)
	}
	return torrents, nil
}

// Files lists the files inside one torrent. Paths are relative to the torrent
// root and may contain folders.
func (c *QBClient) Files(ctx context.Context, hash string) ([]FileInfo, error) {
	hash, err := normalizeHash(hash)
	if err != nil {
		return nil, fmt.Errorf("qbittorrent files: %w", err)
	}
	var rows []struct {
		FileInfo
		Priority *int `json:"priority"`
	}
	if err := c.getJSON(ctx, "/api/v2/torrents/files?hash="+url.QueryEscape(hash), &rows); err != nil {
		return nil, fmt.Errorf("qbittorrent files %s: %w", hash, err)
	}
	files := make([]FileInfo, len(rows))
	for i, row := range rows {
		files[i] = row.FileInfo
		files[i].Priority = -1 // A missing priority cannot prove a file was skipped.
		if row.Priority != nil {
			files[i].Priority = *row.Priority
		}
	}
	return files, nil
}

// Version returns the qBittorrent version string, e.g. "v5.0.3.10".
func (c *QBClient) Version(ctx context.Context) (string, error) {
	return c.appVersion(ctx, "version")
}

func (c *QBClient) appVersion(ctx context.Context, method string) (string, error) {
	resp, err := c.do(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/api/v2/app/"+method, nil)
		if err != nil {
			return nil, fmt.Errorf("build request: %w", err)
		}
		return req, nil
	})
	if err != nil {
		return "", fmt.Errorf("qbittorrent version: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("qbittorrent version: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 257))
	if err != nil {
		return "", fmt.Errorf("qbittorrent version: read response: %w", err)
	}
	if len(body) > 256 {
		return "", errors.New("qbittorrent version: response too long")
	}
	version := strings.TrimSpace(string(body))
	if version == "" {
		return "", errors.New("qbittorrent version: empty response")
	}
	return version, nil
}

// Wait polls Info until the torrent finishes. A timeout returns ErrTimeout
// together with the last known state; the download keeps running in
// qBittorrent, so the operator can resume later without re-adding anything.
func (c *QBClient) Wait(ctx context.Context, hash string, timeout, interval time.Duration) (*TorrentInfo, error) {
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, ErrTimeout)
	defer cancel()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var last *TorrentInfo
	for ctx.Err() == nil {
		info, err := c.Info(ctx, hash)
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			return last, fmt.Errorf("qbittorrent wait %s: %w", hash, err)
		}
		last = info
		if info.State == "error" || info.State == "missingFiles" {
			return info, fmt.Errorf("qbittorrent wait %s: torrent entered state %q", hash, info.State)
		}
		if info.Progress >= 1 {
			return info, nil
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	cause := context.Cause(ctx)
	if last != nil && errors.Is(cause, ErrTimeout) {
		return last, fmt.Errorf("%w: torrent %s still %.1f%% after %s (state=%s, %.0f MB left); it keeps downloading in qBittorrent",
			cause, hash, last.Progress*100, timeout, last.State, float64(last.AmountLeft)/(1<<20))
	}
	return last, fmt.Errorf("qbittorrent wait %s: %w", hash, cause)
}

// getJSON performs one authenticated GET and decodes a JSON body.
func (c *QBClient) getJSON(ctx context.Context, path string, out any) error {
	resp, err := c.do(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
		if err != nil {
			return nil, fmt.Errorf("build request %s: %w", path, err)
		}
		req.Header.Set("Accept", "application/json")
		return req, nil
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	decoder := json.NewDecoder(io.LimitReader(resp.Body, maxQBResponseBody))
	if err := decoder.Decode(out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

// normalizeHash validates an infohash. qBittorrent v1 hashes are 40 hex
// characters; v5 also exposes 64-character v2 hashes.
func normalizeHash(raw string) (string, error) {
	hash := strings.ToLower(strings.TrimSpace(raw))
	if hash == "" {
		return "", errors.New("infohash is empty")
	}
	if len(hash) != 40 && len(hash) != 64 {
		return "", fmt.Errorf("infohash %q must be 40 or 64 hex characters", hash)
	}
	for _, char := range hash {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return "", fmt.Errorf("infohash %q is not hexadecimal", hash)
		}
	}
	return hash, nil
}

// truncate shortens text for an error message without leaking a full body.
func truncate(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return text[:limit] + "…"
}
