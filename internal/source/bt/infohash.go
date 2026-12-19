package bt

import (
	"bytes"
	"crypto/sha1"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// This file computes the v1 infohash locally. Prowlarr's search response has
// no hash field, and after adding a magnet the CLI needs the hash to poll
// qBittorrent. Deriving it from the magnet or from the .torrent bytes is the
// only dependency-free way to know it.

// InfoHashV1 returns the lowercase hex SHA-1 of the torrent's "info"
// dictionary, i.e. the v1 infohash qBittorrent uses in /torrents/info.
func InfoHashV1(torrent []byte) (string, error) {
	root, _, err := torrentInfo(torrent)
	if err != nil {
		return "", err
	}
	sum := sha1.Sum(root["info"])
	return hex.EncodeToString(sum[:]), nil
}

// MagnetInfoHash extracts the btih hash from a magnet URI and returns it in
// the lowercase hex form qBittorrent's API uses. Both 40-char hex and 32-char
// base32 hashes are accepted; the latter appears in older magnet links.
func MagnetInfoHash(magnet string) (string, error) {
	magnet = strings.TrimSpace(magnet)
	if !strings.HasPrefix(strings.ToLower(magnet), "magnet:") {
		return "", fmt.Errorf("bt: %q is not a magnet URI", truncate(magnet, 60))
	}
	parsed, err := url.Parse(magnet)
	if err != nil {
		return "", fmt.Errorf("bt: parse magnet: %w", err)
	}
	for _, xt := range parsed.Query()["xt"] {
		const prefix = "urn:btih:"
		if len(xt) < len(prefix) || !strings.EqualFold(xt[:len(prefix)], prefix) {
			continue
		}
		raw := strings.TrimSpace(xt[len(prefix):])
		switch len(raw) {
		case 40:
			hash := strings.ToLower(raw)
			if _, err := hex.DecodeString(hash); err != nil {
				return "", fmt.Errorf("bt: magnet btih %q is not hexadecimal", hash)
			}
			return hash, nil
		case 32:
			decoded, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(raw))
			if err != nil {
				return "", fmt.Errorf("bt: decode base32 magnet btih: %w", err)
			}
			if len(decoded) != 20 {
				return "", fmt.Errorf("bt: magnet btih decodes to %d bytes, want 20", len(decoded))
			}
			return hex.EncodeToString(decoded), nil
		default:
			return "", fmt.Errorf("bt: magnet btih has %d characters, want 32 or 40", len(raw))
		}
	}
	return "", errors.New("bt: magnet has no urn:btih parameter")
}

// Keep slices of the original encoding: the v1 hash covers the exact info bytes.
type bvalue []byte

func torrentInfo(data []byte) (root, info map[string]bvalue, err error) {
	if len(data) == 0 || len(data) > maxTorrentBytes {
		return nil, nil, errors.New("bt: invalid torrent size")
	}
	root, err = bvalue(bytes.TrimRight(data, "\r\n")).dict()
	if err != nil {
		return nil, nil, err
	}
	info, err = root["info"].dict()
	if err != nil || info["pieces"].bytes() == nil {
		return nil, nil, errors.New("bt: missing v1 info dictionary or pieces")
	}
	return root, info, nil
}

var errBencode = errors.New("bt: invalid or oversized bencode")

const maxBencodeItems = 10000

func (v bvalue) dict() (map[string]bvalue, error) {
	if len(v) == 0 || v[0] != 'd' {
		return nil, errBencode
	}
	fields := make(map[string]bvalue)
	n, err := v.scan(0, func(key []byte, val bvalue) {
		fields[string(key)] = val
	})
	if err != nil || n != len(v) {
		return nil, errBencode
	}
	return fields, nil
}

func (v bvalue) list(limit int) ([]bvalue, error) {
	if len(v) == 0 || v[0] != 'l' {
		return nil, errBencode
	}
	var items []bvalue
	_, err := v.scan(0, func(_ []byte, val bvalue) {
		items = append(items, val)
	})
	if err != nil || len(items) == 0 || len(items) > limit {
		return nil, errBencode
	}
	return items, nil
}

func (v bvalue) bytes() []byte {
	if len(v) == 0 || v[0] < '0' || v[0] > '9' {
		return nil
	}
	return v[bytes.IndexByte(v, ':')+1:]
}

func (v bvalue) positiveInt() int64 {
	if len(v) < 3 || v[0] != 'i' || v[1] == '-' {
		return 0
	}
	n, _ := strconv.ParseInt(string(v[1:len(v)-1]), 10, 64)
	return n
}

// scan validates a whole value and visits only its immediate children.
// Unknown metadata is bounded and skipped without constructing a parse tree.
func (v bvalue) scan(depth int, visit func([]byte, bvalue)) (int, error) {
	if depth > 32 || len(v) == 0 {
		return 0, errBencode
	}
	switch v[0] {
	case 'i':
		end := bytes.IndexByte(v, 'e')
		if end < 2 || end > 21 || v[1] == '+' || (v[1] == '0' && end > 2) || (v[1] == '-' && v[2] == '0') {
			return 0, errBencode
		}
		if _, err := strconv.ParseInt(string(v[1:end]), 10, 64); err != nil {
			return 0, errBencode
		}
		return end + 1, nil
	case 'l', 'd':
		var prev []byte
		i := 1
		for count := 0; i < len(v); count++ {
			if v[i] == 'e' {
				return i + 1, nil
			}
			if count >= maxBencodeItems {
				return 0, errBencode
			}
			if v[0] == 'd' {
				key, next, err := scanBencodeString(v, i)
				if err != nil || (prev != nil && bytes.Compare(prev, key) >= 0) {
					return 0, errBencode
				}
				prev, i = key, next
			}
			n, err := v[i:].scan(depth+1, nil)
			if err != nil {
				return 0, err
			}
			if visit != nil {
				visit(prev, v[i:i+n])
			}
			i += n
		}
		return 0, errBencode
	default:
		_, end, err := scanBencodeString(v, 0)
		return end, err
	}
}

func scanBencodeString(data []byte, start int) ([]byte, int, error) {
	length := 0
	for i := start; i < len(data); i++ {
		c := data[i]
		if c == ':' {
			if i == start || length > len(data)-i-1 {
				return nil, 0, errBencode
			}
			return data[i+1 : i+1+length], i + 1 + length, nil
		}
		if c < '0' || c > '9' || (i > start && data[start] == '0') {
			return nil, 0, errBencode
		}
		length = length*10 + int(c-'0')
		if length > len(data) {
			return nil, 0, errBencode
		}
	}
	return nil, 0, errBencode
}
