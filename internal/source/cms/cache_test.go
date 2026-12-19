package cms

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestCMSResultCacheTTLEmptyCapacityAndFingerprint(t *testing.T) {
	now := time.Unix(2000, 0)
	cache := NewResultCache(2)
	cache.now = func() time.Time { return now }
	searchKey := ResultCacheKey{Fingerprint: "v1", Site: "a", Purpose: PurposePlayback, Semantics: "search", Keyword: "one"}
	cache.putSearch(searchKey, []Item{{VodID: 1}}, EmptySearchResultTTL)
	cache.putSearch(searchKey, nil, EmptySearchResultTTL)
	if items, ok := cache.getSearch(searchKey); !ok || len(items) != 0 {
		t.Fatalf("empty cache hit = %v/%v", items, ok)
	}
	now = now.Add(EmptySearchResultTTL)
	if _, ok := cache.getSearch(searchKey); ok {
		t.Fatal("empty result survived its 10s TTL")
	}
	cache.putSearch(searchKey, []Item{{VodID: 1}}, EmptySearchResultTTL)
	now = now.Add(SearchResultTTL - time.Nanosecond)
	if _, ok := cache.getSearch(searchKey); !ok {
		t.Fatal("non-empty result expired before 30s")
	}
	now = now.Add(time.Nanosecond)
	if _, ok := cache.getSearch(searchKey); ok {
		t.Fatal("non-empty result survived 30s")
	}
	cache.putSearch(searchKey, []Item{{VodID: 1}}, EmptySearchResultTTL)
	detailKey := ResultCacheKey{Fingerprint: "v1", Site: "a", Purpose: PurposePlayback, Semantics: "detail", Endpoint: "api", VodID: 1}
	cache.putDetail(detailKey, &Item{VodID: 1})
	// Access does not make the oldest insertion younger: capacity pressure
	// removes expired entries first, then the oldest remaining entry.
	_, _ = cache.getSearch(searchKey)
	third := searchKey
	third.Keyword = "third"
	cache.putSearch(third, []Item{{VodID: 3}}, EmptySearchResultTTL)
	if cache.Len() != 2 {
		t.Fatalf("bounded cache length = %d, want 2", cache.Len())
	}
	if _, ok := cache.getSearch(searchKey); ok {
		t.Fatal("oldest cache entry was not evicted")
	}
	if _, ok := cache.getDetail(detailKey); !ok {
		t.Fatal("newer detail entry was evicted before the oldest search entry")
	}
	now = now.Add(DetailResultTTL - time.Nanosecond)
	if _, ok := cache.getDetail(detailKey); !ok {
		t.Fatal("detail expired before 30s")
	}
	now = now.Add(time.Nanosecond)
	if _, ok := cache.getDetail(detailKey); ok {
		t.Fatal("detail survived 30s")
	}
	changed := searchKey
	changed.Fingerprint = "v2"
	if _, ok := cache.getSearch(changed); ok {
		t.Fatal("configuration fingerprint did not isolate cache entries")
	}
}

func TestCMSCacheHitsAndRevocation(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Query().Get("ids") == "7" && r.URL.Query().Get("bad") == "1" {
			_, _ = w.Write([]byte(`{"code":1,"list":[{"vod_id":8}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":1,"list":[{"vod_id":"7","vod_name":"Seven"}]}`))
	}))
	defer server.Close()
	client := New(Config{Key: "cache", API: server.URL, Purpose: PurposePlayback})
	defer func() {
		endpointHealth.mu.Lock()
		delete(endpointHealth.sites, client.site())
		delete(endpointHealth.revokedIDs, idSpaceKey{client.site(), server.URL})
		delete(endpointHealth.egress, physicalEndpointKey(server.URL))
		endpointHealth.mu.Unlock()
	}()
	item, err := client.DetailByID(context.Background(), 7)
	if err != nil || item == nil {
		t.Fatalf("detail = %v/%v", item, err)
	}
	if _, err := client.DetailByID(context.Background(), 7); err != nil || calls.Load() != 1 {
		t.Fatalf("cached detail = %v, calls=%d", err, calls.Load())
	}
	if _, err := client.SearchTitles(context.Background(), "seven"); err != nil {
		t.Fatal(err)
	}
	key := searchCacheKey(client.ConfigFingerprint(), client.site(), client.cfg.Purpose, "search_titles", "seven")
	if _, err := client.SearchTitles(context.Background(), "seven"); err != nil || calls.Load() != 2 {
		t.Fatalf("cached search = %v, calls=%d key=%+v cache=%+v entry=%+v", err, calls.Load(), key, client.cache.searches, client.cache.searches[key])
	}
	endpointHealth.mu.Lock()
	delete(endpointHealth.egress, physicalEndpointKey(server.URL))
	delete(endpointHealth.sites, client.site())
	endpointHealth.mu.Unlock()

	// A mismatching shared ID response revokes the declaration; both a cache
	// hit and a direct detail call must refuse it afterwards. Keep the same API
	// identity and use a separate client so its empty cache cannot hide it.
	badServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":1,"list":[{"vod_id":8}]}`))
	}))
	defer badServer.Close()
	bad := client.Config()
	bad.API = client.endpointList()[0].API
	badHTTP := *client.hc
	badHTTP.Transport = rewriteHostTransport{host: badServer.URL, base: http.DefaultTransport}
	badClient := New(bad)
	badClient.hc = &badHTTP
	_, err = badClient.DetailByID(context.Background(), 7)
	if err == nil {
		t.Fatal("expected mismatching vod_id response")
	}
	if client.CanReplayID(client.endpointList()[0]) {
		t.Fatal("shared ID was not revoked")
	}
	_, err = client.DetailByID(context.Background(), 7)
	if !errors.Is(err, ErrIDSpaceUnconfirmed) {
		t.Fatalf("cached detail after revocation = %v", err)
	}
	if _, err := client.SearchTitles(context.Background(), "seven"); !errors.Is(err, ErrIDSpaceUnconfirmed) {
		t.Fatalf("cached title search after revocation = %v", err)
	}
}

func TestCMSCacheSeparatesSearchSemanticsAndPurpose(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"code":1,"list":[{"vod_id":7,"vod_name":"Seven"}]}`))
	}))
	defer server.Close()
	playback := New(Config{Key: "semantics", API: server.URL, Purpose: PurposePlayback})
	background := New(Config{Key: "semantics", API: server.URL, Purpose: PurposeBackground})
	background.ShareState(playback)
	if _, err := playback.Search(context.Background(), "seven"); err != nil {
		t.Fatal(err)
	}
	if _, err := playback.SearchTitles(context.Background(), "seven"); err != nil {
		t.Fatal(err)
	}
	if _, err := background.Search(context.Background(), "seven"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 {
		t.Fatalf("search semantics/purpose shared a cache entry: calls=%d", calls.Load())
	}
	if _, err := playback.Search(context.Background(), "seven"); err != nil {
		t.Fatal(err)
	}
	if _, err := playback.SearchTitles(context.Background(), "seven"); err != nil {
		t.Fatal(err)
	}
	if _, err := background.Search(context.Background(), "seven"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 {
		t.Fatalf("repeat positive calls missed cache: calls=%d", calls.Load())
	}
}

type rewriteHostTransport struct {
	host string
	base http.RoundTripper
}

func (t rewriteHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	copy := req.Clone(req.Context())
	parsed, _ := http.NewRequest(req.Method, t.host+req.URL.RequestURI(), nil)
	copy.URL = parsed.URL
	return t.base.RoundTrip(copy)
}

func TestCMSErrorsAreNotCached(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("upstream error"))
	}))
	defer server.Close()
	client := New(Config{Key: "errors", API: server.URL, Purpose: PurposePlayback})
	client.cache = NewResultCache(1)
	endpointHealth.mu.Lock()
	delete(endpointHealth.sites, client.site())
	delete(endpointHealth.egress, physicalEndpointKey(server.URL))
	endpointHealth.mu.Unlock()
	defer func() {
		endpointHealth.mu.Lock()
		delete(endpointHealth.sites, client.site())
		delete(endpointHealth.egress, physicalEndpointKey(server.URL))
		endpointHealth.mu.Unlock()
	}()
	for i := 0; i < 2; i++ {
		if _, err := client.SearchTitles(context.Background(), "retry"); err == nil {
			t.Fatal("expected error")
		}
		endpointHealth.mu.Lock()
		delete(endpointHealth.egress, physicalEndpointKey(server.URL))
		delete(endpointHealth.sites, client.site())
		endpointHealth.mu.Unlock()
	}
	if calls.Load() != 2 {
		t.Fatalf("errors were cached: calls=%d", calls.Load())
	}
}
