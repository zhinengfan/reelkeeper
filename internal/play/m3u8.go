// Package play implements ReelKeeper's playback endpoint. 飞牛影视 cannot play AES-128 encrypted HLS. The
// endpoint therefore fetches the upstream playlist, rewrites every segment to this proxy, decrypts
// AES-128-CBC segments with the standard library, and serves plain MPEG-TS back to the player.
// Three hard requirements learned from real playback failures: segment URLs must end in ".ts" —
// ffmpeg's HLS demuxer only accepts whitelisted segment extensions (fact #6), which is why the
// route is "/seg.ts" and not "/seg"; the segment endpoint must answer HEAD as well as GET, because
// 飞牛 probes with HEAD before playing; and EXT-X-KEY URIs are frequently relative to the playlist
// URL, so they must be absolutized during parsing.
package play

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// Key is one EXT-X-KEY declaration that applies to the segments that follow
// it. Method is "AES-128" or "NONE"; URI is absolute; IV is canonical
// lowercase hex without a "0x" prefix (empty when the playlist omitted it, in
// which case the media sequence number is the IV).
type Key struct {
	Method string
	URI    string
	IV     string
}

// Encrypted reports whether segments under this key need AES-128 decryption.
func (k *Key) Encrypted() bool {
	return k != nil && k.URI != "" && strings.EqualFold(k.Method, "AES-128")
}

// Segment is one media segment. Key is the key in effect for this specific
// segment: a playlist may switch keys midway.
type Segment struct {
	URI string // Absolute when Parse received a base URL.
	Seq int    // Media sequence number of this segment.
	Key *Key   // nil or Method=NONE means plaintext.
}

// Playlist is a parsed HLS playlist, master or media.
type Playlist struct {
	IsMaster bool
	Variants []string // Absolute child playlist URLs when IsMaster.
	Key      *Key     // The last key seen (media playlists); segments carry their own.
	Segments []Segment
	Raw      string   // Normalized playlist text (LF line endings).
	Base     *url.URL // Playlist URL used to resolve relative references.
}

// Parse parses an HLS playlist and absolutizes every key and segment URI
// against base. base should be the URL the playlist was actually served from
// (after redirects); when it is nil, relative references are kept as-is and
// Rewrite's sourceURL is used as a fallback.
func Parse(raw string, base *url.URL) (*Playlist, error) {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")

	p := &Playlist{Raw: normalized, Base: base}

	lines := strings.Split(normalized, "\n")
	header := false
	seq := 0
	var currentKey *Key
	pendingVariant := false

	for i, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !header {
			line = strings.TrimPrefix(line, "\ufeff")
			if line != "#EXTM3U" {
				lower := strings.ToLower(strings.TrimSpace(line))
				if strings.HasPrefix(lower, "<!doctype html") || strings.HasPrefix(lower, "<html") {
					return nil, fmt.Errorf("%w: line %d: HTML body", ErrHTMLManifest, i+1)
				}
				return nil, fmt.Errorf("%w: line %d: first tag is %q, want #EXTM3U",
					ErrBadPlaylist, i+1, line)
			}
			if lines[i] != line {
				lines[i] = line
				p.Raw = strings.Join(lines, "\n")
			}
			header = true
			continue
		}

		switch {
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			// The next URI line belongs to this variant stream.
			p.IsMaster = true
			pendingVariant = true

		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			value := strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"))
			n, err := strconv.Atoi(value)
			if err != nil || n < 0 {
				return nil, fmt.Errorf("%w: line %d: media sequence %q: %v",
					ErrBadPlaylist, i+1, value, err)
			}
			seq = n

		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			key, err := parseKey(strings.TrimPrefix(line, "#EXT-X-KEY:"), base)
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", i+1, err)
			}
			currentKey = key
			p.Key = key

		case strings.HasPrefix(line, "#"):
			// Any other tag is irrelevant to proxying and is preserved verbatim
			// by Rewrite.

		default:
			abs, err := absolutize(base, line)
			if err != nil {
				return nil, fmt.Errorf("%w: line %d: %q: %v", ErrBadPlaylist, i+1, line, err)
			}
			if pendingVariant {
				p.Variants = append(p.Variants, abs)
				pendingVariant = false
				continue
			}
			p.Segments = append(p.Segments, Segment{URI: abs, Seq: seq, Key: currentKey})
			seq++
		}
	}

	if !header {
		return nil, fmt.Errorf("%w: empty playlist", ErrBadPlaylist)
	}
	return p, nil
}

// parseKey parses the attribute list of an EXT-X-KEY tag.
func parseKey(attributes string, base *url.URL) (*Key, error) {
	attrs := parseAttributes(attributes)

	method := strings.ToUpper(strings.TrimSpace(attrs["METHOD"]))
	if method == "" {
		return nil, fmt.Errorf("%w: EXT-X-KEY has no METHOD", ErrBadPlaylist)
	}

	key := &Key{Method: method}
	if uri := strings.TrimSpace(attrs["URI"]); uri != "" {
		abs, err := absolutize(base, uri)
		if err != nil {
			return nil, fmt.Errorf("%w: EXT-X-KEY URI %q: %v", ErrBadPlaylist, uri, err)
		}
		key.URI = abs
	}

	switch method {
	case "NONE":
		return key, nil
	case "AES-128":
		if key.URI == "" {
			return nil, fmt.Errorf("%w: AES-128 EXT-X-KEY has no URI", ErrBadPlaylist)
		}
	default:
		return nil, fmt.Errorf("%w: unsupported EXT-X-KEY METHOD %q", ErrBadPlaylist, method)
	}

	if iv := strings.TrimSpace(attrs["IV"]); iv != "" {
		decoded, err := ParseIVHex(iv)
		if err != nil {
			return nil, fmt.Errorf("%w: EXT-X-KEY IV %q: %v", ErrBadPlaylist, iv, err)
		}
		// Store canonical hex so Rewrite and the segment endpoint agree.
		key.IV = hexLower(decoded)
	}
	return key, nil
}

// parseAttributes splits an HLS attribute list such as
// `METHOD=AES-128,URI="enc.key",IV=0x00` on commas that are not inside
// quotes. Attribute names are upper-cased.
func parseAttributes(s string) map[string]string {
	attrs := make(map[string]string)
	for {
		s = strings.TrimLeft(s, " \t,")
		if s == "" {
			return attrs
		}
		eq := strings.IndexByte(s, '=')
		if eq < 0 {
			return attrs
		}
		name := strings.ToUpper(strings.TrimSpace(s[:eq]))
		s = s[eq+1:]

		var value string
		if strings.HasPrefix(s, `"`) {
			if end := strings.IndexByte(s[1:], '"'); end >= 0 {
				value = s[1 : 1+end]
				s = s[2+end:]
			} else {
				// Unterminated quote: take the rest rather than dropping the key.
				value = s[1:]
				s = ""
			}
		} else if comma := strings.IndexByte(s, ','); comma >= 0 {
			value = s[:comma]
			s = s[comma+1:]
		} else {
			value = s
			s = ""
		}
		attrs[name] = strings.TrimSpace(value)
	}
}

// absolutize resolves ref against base; relative refs stay relative when base
// is nil so Rewrite can retry with sourceURL.
func absolutize(base *url.URL, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", fmt.Errorf("empty URI")
	}
	u, err := url.Parse(ref)
	if err != nil {
		return "", err
	}
	if u.IsAbs() || base == nil {
		return u.String(), nil
	}
	return base.ResolveReference(u).String(), nil
}

// RewriteSegments publishes the media playlist with proxied segment URLs.
func (p *Playlist) RewriteSegments(selfBase, site, lineKey, endpointID string) string {
	selfBase = strings.TrimRight(selfBase, "/")
	var rewritten strings.Builder
	rewritten.Grow(len(p.Raw) + 64)
	segment := 0
	for _, line := range strings.Split(strings.TrimSuffix(p.Raw, "\n"), "\n") {
		tag := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(tag, "#EXT-X-KEY:"), strings.HasPrefix(tag, "#EXT-X-SESSION-KEY:"):
			continue
		case tag == "" || strings.HasPrefix(tag, "#"):
			rewritten.WriteString(line)
		default:
			rewritten.WriteString(selfBase)
			rewritten.WriteString("/seg.ts?")
			rewritten.WriteString(segQuery(p.Segments[segment], site, p.Base, lineKey, endpointID))
			segment++
		}
		rewritten.WriteByte('\n')
	}
	return rewritten.String()
}

// segQuery builds the query for one rewritten media segment. The parameter
// order is (u, k, iv, ms). site is appended last so the
// segment endpoint can send the CMS Referer; without it a segment request
// cannot know which site's Config applies.
func segQuery(seg Segment, site string, base *url.URL, lineKey, endpointID string) string {
	uri := resolveURI(base, seg.URI)

	var keyURL, iv string
	if seg.Key.Encrypted() {
		keyURL, iv = resolveURI(base, seg.Key.URI), seg.Key.IV
	}

	q := "u=" + url.QueryEscape(uri) +
		"&k=" + url.QueryEscape(keyURL) +
		"&iv=" + url.QueryEscape(iv) +
		"&ms=" + strconv.Itoa(seg.Seq)
	if site != "" {
		q += "&site=" + url.QueryEscape(site)
	}
	if lineKey != "" {
		q += "&ln=" + url.QueryEscape(lineKey)
	}
	if endpointID != "" {
		q += "&e=" + url.QueryEscape(endpointID)
	}
	return q
}

// resolveURI resolves ref against base when ref is still relative.
func resolveURI(base *url.URL, ref string) string {
	if base == nil {
		return ref
	}
	u, err := url.Parse(ref)
	if err != nil || u.IsAbs() {
		return ref
	}
	return base.ResolveReference(u).String()
}
