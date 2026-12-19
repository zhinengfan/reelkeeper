package play

// bounded memory between playback requests. Two facts, two lifetimes: a successful
// selection is preferred for playback.cache_ttl (no re-search per click), but the
// cached URL is always re-fetched before serving — CMS addresses expire, and a stale
// entry must never become a black screen. A failed line is remembered for
// playback.failure_ttl only as a demotion signal: it never hard-drops a line — one bad
// sample must not suppress a site forever, and an expired sample is not a conclusion.
// The selection half keeps a bounded list of usable lines, so a cache hit can fall to
// the runner-up when the winner just failed; capped because the cache is bounded state
// fed by unauthenticated clicks. Both live in process memory, not SQLite: playback runs
// dozens of times a minute; the registry records titles, not network jitter.

import (
	"strconv"
	"strings"
	"sync"
	"time"
)

// Capacity bounds: both memories live in a long-running process and
// one of them is fed by an unauthenticated endpoint, so "grow forever" was a
// remote memory-growth path. The caps are far above any real episode count; when
// they are reached, expired entries go first and then the oldest one.
const (
	maxCacheEntries  = 256
	maxHealthEntries = 512
	// maxRetainedLines bounds how many usable lines one cache entry keeps: the
	// winner first, then the runners-up that were verified in the same request.
	// Three is enough for "the champion's segments died, the second line plays"
	// and keeps the worst case at maxCacheEntries*maxRetainedLines lines.
	maxRetainedLines = 3
)

// playCache is the in-memory selection cache plus the line health memory.
type playCache struct {
	mu sync.Mutex
	// now is time.Now in production; tests replace it to cross TTLs without
	// sleeping.
	now func() time.Time

	cacheTTL   time.Duration
	failureTTL time.Duration

	entries map[string]cacheEntry
	health  map[string]lineHealth
}

// cacheEntry is one remembered selection.
type cacheEntry struct {
	// Work and AirDate are the registry evidence used during selection.
	Work    WorkRef
	AirDate string
	// Lines is the ordered material a past request found usable: Lines[0] is the
	// line that played, the rest are retained runners-up in ranking order. A
	// cache hit walks this list, so a line whose playlist still parses but whose
	// segments started failing can be replaced by the next one without a fresh
	// search (bounded by maxRetainedLines).
	Lines []cachedLine
	At    time.Time
}

// cachedLine is one remembered line with the measurements of the request that
// produced it. Re-using the measurements keeps the score stable between clicks;
// the playlist itself is re-fetched on every request, because CMS addresses
// expire.
type cachedLine struct {
	Line    candidateLine
	Sampled bool
	// Verified is the level of evidence the sample gave: a recognized media
	// container (true) or only a network measurement of possibly-ciphertext
	// (false). Ranking prefers verified lines, so the cache must keep the flag.
	Verified       bool
	ThroughputKBps float64
	TTFB           time.Duration
}

// lineHealth is one line's recent failure memory.
type lineHealth struct {
	failures int
	lastAt   time.Time
	class    string
}

// newPlayCache builds a cache with the given lifetimes. A zero or negative TTL
// disables that half (cache_ttl: 0 / failure_ttl: 0).
func newPlayCache(cacheTTL, failureTTL time.Duration) *playCache {
	return &playCache{
		now:        time.Now,
		cacheTTL:   cacheTTL,
		failureTTL: failureTTL,
		entries:    make(map[string]cacheEntry),
		health:     make(map[string]lineHealth),
	}
}

// lineState is what the failure memory currently knows about one line. The
// zero value means "no recent failure", which is also what an expired entry
// returns: a stale sample is not a conclusion.
type lineState struct {
	Failures  int
	LastClass string
	LastAt    time.Time
}

// knownBad reports whether a real failure was observed recently. This is the
// only definition of "known bad" in the package: it is a statement about the
// failure memory, not about a measurement.
func (state lineState) knownBad() bool { return state.Failures > 0 }

// get returns a live cache entry.
func (c *playCache) get(key string) (cacheEntry, bool) {
	if c == nil || c.cacheTTL <= 0 {
		return cacheEntry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return cacheEntry{}, false
	}
	if c.now().Sub(entry.At) >= c.cacheTTL {
		delete(c.entries, key)
		return cacheEntry{}, false
	}
	return entry, true
}

// put remembers one selection, evicting when the cap is reached.
func (c *playCache) put(key string, entry cacheEntry) {
	if c == nil || c.cacheTTL <= 0 {
		return
	}
	entry.At = c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; !exists && len(c.entries) >= maxCacheEntries {
		c.evictEntriesLocked()
	}
	c.entries[key] = entry
}

// evictEntriesLocked drops expired selections, then the oldest ones, until the
// map is below its cap. Callers hold c.mu.
func (c *playCache) evictEntriesLocked() {
	now := c.now()
	for key, entry := range c.entries {
		if now.Sub(entry.At) >= c.cacheTTL {
			delete(c.entries, key)
		}
	}
	for len(c.entries) >= maxCacheEntries {
		oldestKey := ""
		var oldest time.Time
		for key, entry := range c.entries {
			if oldestKey == "" || entry.At.Before(oldest) {
				oldestKey, oldest = key, entry.At
			}
		}
		if oldestKey == "" {
			return
		}
		delete(c.entries, oldestKey)
	}
}

// drop forgets the selection that failed the check, if it has not been replaced.
func (c *playCache) drop(key string, at time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok && entry.At.Equal(at) {
		delete(c.entries, key)
	}
	c.mu.Unlock()
}

// noteFailure increments one line's failure count. The count only matters
// inside failureTTL; after that it restarts from zero.
func (c *playCache) noteFailure(key, class string) {
	if c == nil || c.failureTTL <= 0 || key == "" {
		return
	}
	// A canceled fetch (the player hung up, the process is shutting down) says
	// nothing about the line. The caller skips it too; this guard keeps the
	// invariant "only real failures are remembered" in one place.
	if class == failClassCanceled {
		return
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.health[key]; !exists && len(c.health) >= maxHealthEntries {
		c.evictHealthLocked(now)
	}
	entry := c.health[key]
	if entry.lastAt.IsZero() || now.Sub(entry.lastAt) >= c.failureTTL {
		entry.failures = 0
	}
	entry.failures++
	entry.lastAt = now
	entry.class = class
	c.health[key] = entry
}

// evictHealthLocked drops expired line memories, then the oldest ones. Callers
// hold c.mu.
func (c *playCache) evictHealthLocked(now time.Time) {
	for key, entry := range c.health {
		if now.Sub(entry.lastAt) >= c.failureTTL {
			delete(c.health, key)
		}
	}
	for len(c.health) >= maxHealthEntries {
		oldestKey := ""
		var oldest time.Time
		for key, entry := range c.health {
			if oldestKey == "" || entry.lastAt.Before(oldest) {
				oldestKey, oldest = key, entry.lastAt
			}
		}
		if oldestKey == "" {
			return
		}
		delete(c.health, oldestKey)
	}
}

// noteSuccess clears one line's failure memory: a line that just served
// segments is not demoted by an old sample.
func (c *playCache) noteSuccess(key string) {
	if c == nil || key == "" {
		return
	}
	c.mu.Lock()
	delete(c.health, key)
	c.mu.Unlock()
}

// state returns the live failure memory for one line (zero value = none).
func (c *playCache) state(key string) lineState {
	if c == nil || c.failureTTL <= 0 || key == "" {
		return lineState{}
	}
	c.mu.Lock()
	entry, ok := c.health[key]
	c.mu.Unlock()
	if !ok {
		return lineState{}
	}
	if c.now().Sub(entry.lastAt) >= c.failureTTL {
		// Expired: a line recovers on its own after failure_ttl, which is what
		// keeps one bad sample from suppressing a site forever.
		return lineState{}
	}
	return lineState{Failures: entry.failures, LastClass: entry.class, LastAt: entry.lastAt}
}

// failures returns the live failure count for one line.
func (c *playCache) failures(key string) int { return c.state(key).Failures }

// lineState is the Server-facing accessor for the whole remembered state of one
// candidate line, scoped to the CMS endpoint that produced it.
func (s *Server) lineState(line candidateLine) lineState {
	if s == nil {
		return lineState{}
	}
	return s.cache.state(lineMemoryKey(line))
}

// validLineKey reports whether key has the shape lineKey() produces:
// "site|vodID|lineName|episodeName". Only keys of this shape are recorded from
// the unauthenticated /seg.ts ln= parameter; anything else is ignored so a client
// cannot create arbitrary memory entries.
func validLineKey(key string) bool {
	parts := strings.Split(key, "|")
	if len(parts) != 4 {
		return false
	}
	if strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[2]) == "" {
		return false
	}
	vodID, err := strconv.ParseInt(parts[1], 10, 64)
	return err == nil && vodID > 0
}

// playKey is the cache identity of one requested episode.
func playKey(tmdbID int64, mediaType string, season, episode int) string {
	return mediaType + "|" + strconv.FormatInt(tmdbID, 10) + "|" +
		strconv.Itoa(season) + "|" + strconv.Itoa(episode)
}
