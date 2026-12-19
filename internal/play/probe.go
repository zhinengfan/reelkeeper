package play

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

type responseKind uint8

const (
	playlistResponse responseKind = iota
	episodeResponse
	verifyResponse
	segmentResponse
	keyResponse
)

func (s *Server) fetchResponse(ctx context.Context, cfg cms.Config, target string, kind responseKind) (*http.Response, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: build request: %w", ErrUpstream, err)
	}
	req.Header.Set("User-Agent", desktopUA)
	req.Header.Set("Accept", "*/*")
	if kind == playlistResponse || kind == verifyResponse {
		req.Header.Set("Accept", "application/vnd.apple.mpegurl, application/x-mpegURL, */*")
	}
	if ref := refererFor(cfg); ref != "" {
		req.Header.Set("Referer", ref)
	}
	resp, err := s.upstreamClient().Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: GET %s: %w", ErrUpstream, target, err)
	}
	status := resp.StatusCode
	if status == http.StatusOK || kind == segmentResponse && status == http.StatusPartialContent {
		return resp, status, nil
	}
	defer resp.Body.Close()
	err = fmt.Errorf("%w: GET %s: HTTP %d", ErrUpstream, target, status)
	switch kind {
	case verifyResponse:
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(snippet)))
	case segmentResponse:
		err = &mediaHTTPError{status: status, err: err}
	}
	return nil, status, err
}

func readBody(resp *http.Response, limit int64) ([]byte, error) {
	defer resp.Body.Close()
	return readLimited(resp.Body, limit)
}

func readLimited(reader io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read body: %w", ErrUpstream, err)
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("%w: body exceeds %d bytes", ErrTooLarge, limit)
	}
	return body, nil
}

type masterPolicy uint8

const (
	masterKeep masterPolicy = iota
	masterReject
	masterFollowFirst
)

type resolvedPlaylist struct {
	*Playlist
	url      string
	status   int
	duration time.Duration
}

func (s *Server) fetchPlaylist(ctx context.Context, cfg cms.Config, target string, timeout time.Duration, kind responseKind, limit int64) (resolvedPlaylist, error) {
	var probe *time.Timer
	var cancel context.CancelFunc
	if kind == episodeResponse {
		ctx, cancel = context.WithCancel(ctx)
		probe = time.AfterFunc(timeout, cancel)
		defer probe.Stop()
	} else {
		ctx, cancel = bounded(ctx, timeout)
	}
	defer cancel()
	resp, status, err := s.fetchResponse(ctx, cfg, target, kind)
	result := resolvedPlaylist{status: status}
	if err != nil {
		if kind == episodeResponse {
			return result, errNoLinePlayed
		}
		return result, err
	}
	defer resp.Body.Close()
	var reader io.Reader = resp.Body
	if probe != nil {
		buffered := bufio.NewReader(resp.Body)
		const magic = "#EXTM3U"
		for i := range magic {
			prefix, err := buffered.Peek(i + 1)
			if err != nil || prefix[i] != magic[i] {
				return result, errNoLinePlayed
			}
		}
		if !probe.Stop() {
			return result, errNoLinePlayed
		}
		reader = buffered
	}
	body, err := readLimited(reader, limit)
	if err != nil {
		return result, err
	}
	var base *url.URL
	if resp.Request != nil {
		base = resp.Request.URL
	}
	if base == nil {
		base, err = url.Parse(target)
		if err != nil {
			return result, err
		}
	}
	result.url = base.String()
	result.Playlist, err = Parse(string(body), base)
	return result, err
}

func (s *Server) resolvePlaylist(ctx context.Context, cfg cms.Config, target string, timeout time.Duration, kind responseKind, policy masterPolicy) (resolvedPlaylist, error) {
	limit := DefaultMaxPlaylistBytes
	if s != nil && s.MaxPlaylistBytes > 0 {
		limit = s.MaxPlaylistBytes
	}
	for {
		if !isHTTPURL(target) {
			if kind == episodeResponse {
				return resolvedPlaylist{}, errNoLinePlayed
			}
			return resolvedPlaylist{}, fmt.Errorf("%w: %q is not an absolute http(s) URL", ErrUpstream, target)
		}
		started := time.Now()
		result, err := s.fetchPlaylist(ctx, cfg, target, timeout, kind, limit)
		result.duration = time.Since(started)
		if err == errNoLinePlayed && ctx.Err() != nil {
			return result, ctx.Err()
		}
		if err != nil {
			return result, err
		}
		if policy == masterKeep || !result.IsMaster && len(result.Segments) > 0 {
			return result, nil
		}
		if policy == masterReject {
			return result, fmt.Errorf("%w: master=%v segments=%d", ErrPlaylistNotMedia, result.IsMaster, len(result.Segments))
		}
		if !result.IsMaster || len(result.Variants) == 0 {
			return result, fmt.Errorf("%w: playlist has no media segments", ErrBadPlaylist)
		}
		target = result.Variants[0]
		policy = masterReject
	}
}
