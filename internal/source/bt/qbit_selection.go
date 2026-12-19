package bt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// ErrCommandNotSent means preflight failed before any torrent mutation.
var ErrCommandNotSent = errors.New("qbittorrent: command not sent")

// SelectionSupported checks the Web API contract. Callers must still verify
// stopped state, file indexes and priorities before starting a torrent.
func (c *QBClient) SelectionSupported(ctx context.Context) (bool, error) {
	raw, err := c.appVersion(ctx, "webapiVersion")
	if err != nil {
		return false, err
	}
	v := qbVersionNumbers(raw)
	if len(v) != 2 && len(v) != 3 {
		return false, errors.New("qbittorrent: invalid Web API version")
	}
	// The WebUI API wiki documents index since 2.8.2. Minor versions can
	// break compatibility; check WebAPI_Changelog.md before extending the range.
	if v[0] != 2 || v[1] < 8 || v[1] > 17 {
		return false, nil
	}
	return v[1] > 8 || (len(v) == 3 && v[2] >= 2), nil
}

func qbVersionNumbers(raw string) []int {
	parts := strings.Split(raw, ".")
	numbers := make([]int, len(parts))
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 || strconv.Itoa(n) != part {
			return nil
		}
		numbers[i] = n
	}
	return numbers
}

// SetFilePriority applies skip (0) or normal (1) to explicit Files indexes.
func (c *QBClient) SetFilePriority(ctx context.Context, hash string, indexes []int, priority int) error {
	hash, err := normalizeHash(hash)
	if err != nil {
		return fmt.Errorf("qbittorrent filePrio: %w", err)
	}
	if priority != 0 && priority != 1 {
		return errors.New("qbittorrent filePrio: priority must be 0 or 1")
	}
	if len(indexes) == 0 {
		return errors.New("qbittorrent filePrio: no file indexes")
	}
	ids := make([]string, len(indexes))
	seen := make(map[int]bool, len(indexes))
	for i, index := range indexes {
		if index < 0 || index > math.MaxInt32 || seen[index] {
			return fmt.Errorf("qbittorrent filePrio: invalid or duplicate file index %d", index)
		}
		seen[index] = true
		ids[i] = strconv.Itoa(index)
	}
	return c.postTorrent(ctx, "filePrio", url.Values{
		"hash":     {hash},
		"id":       {strings.Join(ids, "|")},
		"priority": {strconv.Itoa(priority)},
	})
}

// Start requests that qBittorrent start one torrent.
func (c *QBClient) Start(ctx context.Context, hash string) error {
	return c.setTorrentState(ctx, hash, "resume", "start")
}

// Stop requests that qBittorrent stop one torrent without removing it.
func (c *QBClient) Stop(ctx context.Context, hash string) error {
	return c.setTorrentState(ctx, hash, "pause", "stop")
}

func (c *QBClient) setTorrentState(ctx context.Context, hash, method4, method5 string) error {
	hash, err := normalizeHash(hash)
	if err != nil {
		return fmt.Errorf("qbittorrent %s: %w", method5, err)
	}
	// Pick the documented endpoint before writing. A failed POST may already
	// have taken effect, so never retry it under the other name.
	raw, err := c.Version(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCommandNotSent, err)
	}
	v := qbVersionNumbers(strings.TrimPrefix(raw, "v"))
	if (len(v) != 3 && len(v) != 4) || (v[0] != 4 && v[0] != 5) {
		return fmt.Errorf("%w: unsupported application version", ErrCommandNotSent)
	}
	method := method5
	if v[0] == 4 {
		method = method4
	}
	return c.postTorrent(ctx, method, url.Values{"hashes": {hash}})
}

func (c *QBClient) postTorrent(ctx context.Context, method string, form url.Values) error {
	payload := form.Encode()
	resp, err := c.do(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/api/v2/torrents/"+method, strings.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return req, nil
	})
	if err != nil {
		return fmt.Errorf("qbittorrent %s: %w", method, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("qbittorrent %s: HTTP %d", method, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return fmt.Errorf("qbittorrent %s: read response: %w", method, err)
	}
	answer := strings.TrimSpace(string(body))
	if len(body) == 64 || (answer != "" && answer != "Ok." && answer != "Ok") {
		return fmt.Errorf("qbittorrent %s: unexpected response", method)
	}
	return nil
}
