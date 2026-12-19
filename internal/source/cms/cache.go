package cms

import (
	"crypto/sha256"
	"encoding/json"
	"strings"
	"sync"
	"time"
)

const (
	DefaultResultCacheCapacity = 256
	SearchResultTTL            = 30 * time.Second
	EmptySearchResultTTL       = 10 * time.Second
	DetailResultTTL            = 30 * time.Second
)

type ResultCacheKey struct {
	Fingerprint string
	Site        string
	Purpose     Purpose
	Semantics   string
	Keyword     string
	Endpoint    string
	VodID       int64
}

type resultCacheEntry[T any] struct {
	key    ResultCacheKey
	value  T
	expiry time.Time
	used   uint64
}

// ResultCache is bounded, instance-owned and stores successful decoded values
// only. It intentionally does not cache HTTP bodies or errors.
type ResultCache struct {
	mu       sync.Mutex
	capacity int
	now      func() time.Time
	used     uint64
	searches map[ResultCacheKey]*resultCacheEntry[[]Item]
	details  map[ResultCacheKey]*resultCacheEntry[*Item]
}

func NewResultCache(capacity int) *ResultCache {
	if capacity <= 0 {
		capacity = DefaultResultCacheCapacity
	}
	return &ResultCache{capacity: capacity, now: time.Now,
		searches: make(map[ResultCacheKey]*resultCacheEntry[[]Item]),
		details:  make(map[ResultCacheKey]*resultCacheEntry[*Item])}
}

func (c *ResultCache) SetNow(now func() time.Time) {
	if c != nil && now != nil {
		c.mu.Lock()
		c.now = now
		c.mu.Unlock()
	}
}

func (c *ResultCache) getSearch(key ResultCacheKey) ([]Item, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.searches[key]
	if entry == nil || !c.now().Before(entry.expiry) {
		if entry != nil {
			delete(c.searches, key)
		}
		return nil, false
	}
	return cloneItems(entry.value), true
}

func (c *ResultCache) putSearch(key ResultCacheKey, items []Item, emptyTTL time.Duration) {
	if c == nil {
		return
	}
	ttl := SearchResultTTL
	if len(items) == 0 {
		ttl = emptyTTL
	}
	value := cloneItems(items)
	c.put(key, value, ttl)
}

func (c *ResultCache) getDetail(key ResultCacheKey) (*Item, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.details[key]
	if entry == nil || !c.now().Before(entry.expiry) {
		if entry != nil {
			delete(c.details, key)
		}
		return nil, false
	}
	return cloneItem(entry.value), true
}

func (c *ResultCache) putDetail(key ResultCacheKey, item *Item) {
	if c == nil || item == nil {
		return
	}
	c.put(ResultCacheKey{Fingerprint: key.Fingerprint, Site: key.Site, Purpose: key.Purpose, Semantics: "detail", Endpoint: key.Endpoint, VodID: key.VodID}, cloneItem(item), DetailResultTTL)
}

func (c *ResultCache) put(key ResultCacheKey, value any, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	c.removeExpiredLocked(now)
	c.used++
	expiry, used := now.Add(ttl), c.used
	// Replacing an existing key does not consume another capacity slot.
	delete(c.searches, key)
	delete(c.details, key)
	// Typed maps avoid interface assertions in the request path. Capacity is
	// shared by both call semantics, so evict the globally oldest entry.
	for c.sizeLocked() >= c.capacity {
		if !c.evictOldestLocked() {
			break
		}
	}
	switch typed := value.(type) {
	case []Item:
		c.searches[key] = &resultCacheEntry[[]Item]{key: key, value: typed, expiry: expiry, used: used}
	case *Item:
		c.details[key] = &resultCacheEntry[*Item]{key: key, value: typed, expiry: expiry, used: used}
	}
}

func (c *ResultCache) sizeLocked() int { return len(c.searches) + len(c.details) }

func (c *ResultCache) removeExpiredLocked(now time.Time) {
	for key, entry := range c.searches {
		if !now.Before(entry.expiry) {
			delete(c.searches, key)
		}
	}
	for key, entry := range c.details {
		if !now.Before(entry.expiry) {
			delete(c.details, key)
		}
	}
}

func (c *ResultCache) evictOldestLocked() bool {
	var oldest uint64
	found := false
	for _, entry := range c.searches {
		if !found || entry.used < oldest {
			oldest, found = entry.used, true
		}
	}
	for _, entry := range c.details {
		if !found || entry.used < oldest {
			oldest, found = entry.used, true
		}
	}
	if !found {
		return false
	}
	for key, entry := range c.searches {
		if entry.used == oldest {
			delete(c.searches, key)
			return true
		}
	}
	for key, entry := range c.details {
		if entry.used == oldest {
			delete(c.details, key)
			return true
		}
	}
	return false
}

func (c *ResultCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removeExpiredLocked(c.now())
	return c.sizeLocked()
}

// ForgetDetail discards the specific stale detail, preserving a newer response.
func (c *Client) ForgetDetail(item *Item) {
	if c.cache == nil {
		return
	}
	key := detailCacheKey(c.ConfigFingerprint(), c.site(), c.cfg.Purpose, item.Endpoint, item.VodID)
	c.cache.mu.Lock()
	defer c.cache.mu.Unlock()
	if entry := c.cache.details[key]; entry != nil && entry.value.PlayURL == item.PlayURL {
		delete(c.cache.details, key)
	}
}

// ForgetPlaylist discards cached CMS responses still advertising an expired URL.
func (c *Client) ForgetPlaylist(vodID int64, rawURL string) {
	if c.cache == nil || rawURL == "" {
		return
	}
	fingerprint := c.ConfigFingerprint()
	sameClient := func(key ResultCacheKey) bool {
		return key.Fingerprint == fingerprint && key.Site == c.site() && key.Purpose == c.cfg.Purpose
	}
	hasURL := func(item Item) bool {
		if item.VodID != vodID || !strings.Contains(item.PlayURL, rawURL) {
			return false
		}
		for _, line := range ParseLines(item.PlayFrom, item.PlayURL) {
			for _, episode := range line.Episodes {
				if episode.URL == rawURL {
					return true
				}
			}
		}
		return false
	}
	c.cache.mu.Lock()
	defer c.cache.mu.Unlock()
	for key, entry := range c.cache.searches {
		if !sameClient(key) {
			continue
		}
		for _, item := range entry.value {
			if hasURL(item) {
				delete(c.cache.searches, key)
				break
			}
		}
	}
	for key, entry := range c.cache.details {
		if sameClient(key) && hasURL(*entry.value) {
			delete(c.cache.details, key)
		}
	}
}

func cloneItems(items []Item) []Item {
	out := make([]Item, len(items))
	for i := range items {
		out[i] = *cloneItem(&items[i])
	}
	return out
}

func cloneItem(item *Item) *Item {
	if item == nil {
		return nil
	}
	copy := *item
	return &copy
}

// ConfigFingerprint covers only call semantics and identity configuration, not
// the HTTP transport timeout or admission policy. It never serializes a request
// query into diagnostics.
func (c *Client) ConfigFingerprint() string {
	payload, _ := json.Marshal(struct {
		Site      string
		Name      string
		Purpose   Purpose
		Endpoints []Endpoint
	}{c.site(), c.cfg.Name, c.cfg.Purpose, c.cfg.EndpointList()})
	sum := sha256.Sum256(payload)
	return string(sum[:])
}

func searchCacheKey(fingerprint, site string, purpose Purpose, semantics, keyword string) ResultCacheKey {
	return ResultCacheKey{Fingerprint: fingerprint, Site: site, Purpose: purpose, Semantics: semantics, Keyword: keyword}
}

func detailCacheKey(fingerprint, site string, purpose Purpose, endpoint Endpoint, vodID int64) ResultCacheKey {
	return ResultCacheKey{Fingerprint: fingerprint, Site: site, Purpose: purpose, Semantics: "detail", Endpoint: strings.TrimSpace(endpoint.API), VodID: vodID}
}
