package download

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
)

func budgetIndexers(t *testing.T, count int, search func(http.ResponseWriter, *http.Request, string, string)) Indexers {
	t.Helper()
	var indexes Indexers
	for i := range count {
		name := fmt.Sprintf("instance%d", i)
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/indexer":
				fmt.Fprint(w, `[{"id":1,"enable":true},{"id":2,"enable":true},{"id":3,"enable":false}]`)
			case "/api/v1/indexerstatus":
				fmt.Fprint(w, "[]")
			case "/api/v1/search":
				id := r.URL.Query().Get("indexerIds")
				if id != "1" && id != "2" {
					t.Error("disabled or unscoped indexer")
					return
				}
				search(w, r, name, id)
			default:
				t.Error("unexpected route")
			}
		}))
		t.Cleanup(s.Close)
		client, err := bt.NewProwlarr(bt.ProwlarrConfig{URL: s.URL, APIKey: "fixture"})
		if err != nil {
			t.Fatal(err)
		}
		indexes = append(indexes, ReleaseIndex{ID: name, Client: client})
	}
	return indexes
}

func TestIndexersShareSearchBudget(t *testing.T) {
	for _, tc := range []struct {
		name      string
		instances int
		fastPeers int
		wantErr   error
	}{
		{"four busy instances", 4, 0, context.DeadlineExceeded},
		{"fast peer in each instance", 2, 2, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var active, peak atomic.Int32
			full := make(chan struct{})
			var once sync.Once
			canceled := make(chan string, tc.instances*2)
			indexes := budgetIndexers(t, tc.instances, func(w http.ResponseWriter, r *http.Request, name, id string) {
				if strings.HasPrefix(r.URL.Query().Get("query"), "First") {
					n := active.Add(1)
					defer active.Add(-1)
					for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
					}
					if n == 4 {
						once.Do(func() { close(full) })
					}
					if tc.fastPeers == 0 || id == "1" {
						<-r.Context().Done()
						canceled <- name + id
						return
					}
					select {
					case <-full:
					case <-r.Context().Done():
						return
					}
				}
				fmt.Fprintf(w, `[{"title":"%s%s","indexerId":%s}]`, name, id, id)
			})

			ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
			defer cancel()
			skipped := make(map[string]bool)
			offers, err := indexes.Search(ctx, SearchQuery{Titles: []string{"First"}, Receipt: func(name string, result bt.SearchResult) {
				for _, src := range result.Sources {
					if src.Status == bt.SourceSkipped && src.Reason == "search_budget" && src.RetryAt == nil {
						skipped[name+fmt.Sprint(src.IndexerID)] = true
					}
				}
				if tc.fastPeers > 0 && result.Status != bt.SearchPartial {
					t.Errorf("status for %s = %s, want partial", name, result.Status)
				}
			}})
			if peak.Load() != 4 {
				t.Fatalf("peak active HTTP searches = %d, want 4", peak.Load())
			}
			if ctx.Err() != nil || len(offers) != tc.fastPeers || !errors.Is(err, tc.wantErr) {
				t.Fatalf("offers=%d search error=%v parent error=%v", len(offers), err, ctx.Err())
			}
			for range 4 - tc.fastPeers {
				select {
				case source := <-canceled:
					if skipped[source] {
						t.Fatalf("active source %s reported as skipped", source)
					}
				case <-ctx.Done():
					t.Fatal("outstanding request did not stop in the search budget")
				}
			}
			if tc.fastPeers > 0 {
				return
			}
			if len(skipped) != 4 {
				t.Fatalf("expected four pending sources without cooldown, got %v", skipped)
			}
			resumed, err := indexes.Search(context.Background(), SearchQuery{Titles: []string{"Retry"}})
			for _, offer := range resumed {
				delete(skipped, offer.Title)
			}
			if err != nil || len(resumed) != 4 || len(skipped) != 0 {
				t.Fatalf("resumed=%d missed=%v error=%v", len(resumed), skipped, err)
			}
		})
	}
}

func TestIndexersDiscoveryAndCapsShareOnlyTheirRound(t *testing.T) {
	var started atomic.Int32
	full := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/indexer" && r.URL.Query().Get("t") != "caps" {
			t.Error("search started before discovery completed")
		}
		if started.Add(1) == 4 {
			close(full)
		}
		<-r.Context().Done()
	}))
	defer s.Close()
	var blocked Indexers
	for i := range 4 {
		p, err := bt.NewProwlarr(bt.ProwlarrConfig{URL: s.URL, APIKey: "fixture"})
		if err != nil {
			t.Fatal(err)
		}
		n, err := bt.NewTorznab(bt.TorznabConfig{URL: s.URL})
		if err != nil {
			t.Fatal(err)
		}
		blocked = append(blocked, ReleaseIndex{fmt.Sprintf("p%d", i), p}, ReleaseIndex{fmt.Sprintf("n%d", i), n})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	skipped := 0
	go func() {
		_, err := blocked.Search(ctx, SearchQuery{Titles: []string{"Busy"}, Receipt: func(_ string, result bt.SearchResult) {
			for _, src := range result.Sources {
				if src.Status == bt.SourceSkipped && src.Reason == "canceled" && src.RetryAt == nil {
					skipped++
				}
			}
		}})
		done <- err
	}()
	select {
	case <-full:
	case <-ctx.Done():
		t.Fatal("discovery never filled four slots")
	}
	independent := budgetIndexers(t, 4, func(w http.ResponseWriter, r *http.Request, name, id string) {
		fmt.Fprint(w, `[{"title":"Other"}]`)
	})
	offers, err := independent.Search(ctx, SearchQuery{Titles: []string{"Other"}})
	cancel()
	if err != nil || len(offers) != 8 {
		t.Fatalf("independent search blocked, offers=%d err=%v", len(offers), err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) || started.Load() != 4 || skipped != 4 {
		t.Fatalf("discovery requests=%d skipped=%d err=%v", started.Load(), skipped, err)
	}
}

func TestIndexersPartialMissWaitsBeforeDriveFallback(t *testing.T) {
	f, drive := btFirstFixture(t)
	f.cfg.Indexer = budgetIndexers(t, 4, func(w http.ResponseWriter, r *http.Request, name, id string) {
		if name == "instance3" && id == "2" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, "[]")
	})
	f.plan(t)
	job := driveRun(t, f, registry.JobWaiting)
	if drive.search != 0 || job.NextAttemptAt == nil || strValue(job.WaitReason) != "no_candidate" {
		t.Fatalf("partial miss started a drive search or skipped retry: searches=%d reason=%s", drive.search, strValue(job.WaitReason))
	}
}
