package cms

import (
	"context"
	"io"
	"net/http"
	"strings"
)

const (
	// m3u8Magic is the first line of every valid HLS media/master playlist.
	m3u8Magic = "#EXTM3U"

	// probeSniffBytes is the only part of a candidate body we ever read. An
	// 89KB playlist must not be buffered just to decide
	// whether it is playable.
	probeSniffBytes = 1024
)

// Probe decides whether raw can serve an m3u8 and returns the address that
// actually works.
//
// Some URLs are parse pages: try raw first, then <raw without trailing slash> +
// "/index.m3u8". A candidate passes only on HTTP 200 whose body starts with
// "#EXTM3U". The first pass wins; if none pass, ok is false.
//
// Each candidate gets its own timeout (Config.ProbeTimeout, default
// DefaultProbeTimeout) so a dead address cannot stall the link-selection chain.
// The body is read through io.LimitReader and closed; it never stays in memory.
//
// A probe failure is a media/CDN fact, not an API endpoint failure: it never
// cools an endpoint down. Callers that know which endpoint produced the line
// use ProbeFrom so the request carries that endpoint's Referer.
func (c *Client) Probe(ctx context.Context, raw string) (real string, ok bool) {
	referer := ""
	if endpoints := c.endpointList(); len(endpoints) > 0 {
		referer = endpoints[0].referer()
	}
	return c.probeWithReferer(ctx, raw, referer)
}

// ProbeFrom is Probe with the Referer of the endpoint that produced the line.
// A mirror's CDN can require the mirror's domain, so the
// endpoint travels with the item instead of falling back to the primary.
func (c *Client) ProbeFrom(ctx context.Context, raw string, endpoint Endpoint) (real string, ok bool) {
	return c.probeWithReferer(ctx, raw, endpoint.referer())
}

// probeWithReferer probes one address with an explicit Referer.
func (c *Client) probeWithReferer(ctx context.Context, raw, referer string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	for _, candidate := range probeCandidates(raw) {
		if c.probeOne(ctx, candidate, referer) {
			return candidate, true
		}
	}
	return "", false
}

// probeCandidates returns raw followed by the parser-page fallback. A URL that
// already names an .m3u8 file is not a directory, so it gets no fallback.
func probeCandidates(raw string) []string {
	candidates := []string{raw}
	path, suffix := raw, ""
	if i := strings.IndexAny(raw, "?#"); i >= 0 {
		path, suffix = raw[:i], raw[i:]
	}
	trimmed := strings.TrimRight(path, "/")
	if trimmed != "" && !strings.HasSuffix(strings.ToLower(trimmed), ".m3u8") {
		candidates = append(candidates, trimmed+"/index.m3u8"+suffix)
	}
	return candidates
}

// probeOne performs one bounded HEAD-less GET and checks the playlist magic.
func (c *Client) probeOne(ctx context.Context, target, referer string) bool {
	timeout := c.cfg.ProbeTimeout
	if timeout <= 0 {
		timeout = DefaultProbeTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := c.newRequestWithReferer(probeCtx, target, referer)
	if err != nil {
		return false
	}
	req.Header.Set("Accept", "*/*")

	resp, err := c.hc.Do(req)
	if err != nil {
		return false
	}
	// Do not drain: draining would read the whole playlist. Closing early is
	// enough; the connection simply is not reused for a dead/oversized body.
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return false
	}

	buf := make([]byte, probeSniffBytes)
	// ReadAtLeast returns as soon as the 7-byte magic is available; LimitReader
	// guarantees we never read more than 1KB even if the body is huge.
	if _, err := io.ReadAtLeast(io.LimitReader(resp.Body, probeSniffBytes), buf, len(m3u8Magic)); err != nil {
		return false
	}
	return string(buf[:len(m3u8Magic)]) == m3u8Magic
}
