package play

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"sync"
	"time"
)

// maxKeyBytes bounds one AES-128 key response. A key is 16 bytes (or 32 hex
// characters); anything larger is a broken or hostile upstream.
const maxKeyBytes = 1 << 10

// KeyCache caches AES-128 keys by URL and request Referer. One playback requests
// dozens of segments that share a key; without the cache each segment would
// download it again. Concurrent first requests share one download as well.
type KeyCache struct {
	mu      sync.Mutex
	entries map[keySource]*keyEntry
	ttl     time.Duration
	now     func() time.Time
}

type keySource struct {
	uri     string
	referer string
}

type keyEntry struct {
	ready chan struct{} // closed once key/err are final
	key   []byte
	err   error
	at    time.Time // zero while the download is in flight
}

// NewKeyCache returns a cache whose entries expire after ttl. A ttl <= 0 keeps
// keys for the process lifetime.
func NewKeyCache(ttl time.Duration) *KeyCache {
	return &KeyCache{
		entries: make(map[keySource]*keyEntry),
		ttl:     ttl,
		now:     time.Now,
	}
}

// Get returns the key for uri, calling fetch at most once for concurrent
// callers. A failed fetch is not cached, so a later request can retry.
func (c *KeyCache) Get(ctx context.Context, uri, referer string, fetch func(context.Context) ([]byte, error)) ([]byte, error) {
	source := keySource{uri, referer}
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[keySource]*keyEntry)
	}
	if c.now == nil {
		c.now = time.Now
	}
	now := c.now()
	if entry, ok := c.entries[source]; ok {
		fresh := entry.at.IsZero() || c.ttl <= 0 || now.Sub(entry.at) < c.ttl
		if fresh {
			c.mu.Unlock()
			select {
			case <-entry.ready:
				return entry.key, entry.err
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		delete(c.entries, source)
	}
	entry := &keyEntry{ready: make(chan struct{})}
	c.entries[source] = entry
	c.mu.Unlock()

	key, err := fetch(ctx)

	c.mu.Lock()
	entry.key, entry.err, entry.at = key, err, c.now()
	if err != nil {
		// Do not poison the cache with a transient failure.
		delete(c.entries, source)
	}
	close(entry.ready)
	c.mu.Unlock()

	return key, err
}

// normalizeKey accepts the two shapes CMS sites actually return: 16 raw bytes
// (the HLS spec) and 32 hex characters (a common non-conforming variant).
func normalizeKey(body []byte) ([]byte, error) {
	if len(body) == AES128KeySize {
		return append([]byte(nil), body...), nil
	}

	trimmed := bytes.TrimSpace(body)
	switch {
	case len(trimmed) == AES128KeySize:
		return append([]byte(nil), trimmed...), nil
	case len(trimmed) == 2*AES128KeySize:
		key, err := hex.DecodeString(string(trimmed))
		if err == nil {
			return key, nil
		}
	}
	return nil, fmt.Errorf("%w: response is %d bytes (want %d raw bytes or %d hex characters)",
		ErrBadKey, len(trimmed), AES128KeySize, 2*AES128KeySize)
}
