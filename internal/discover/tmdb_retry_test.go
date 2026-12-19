package discover_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/discover"
)

// dropTMDBConnection closes the TCP connection before a response, reproducing
// the "tmdb /trending/tv/week: request failed: EOF" production failure.
func dropTMDBConnection(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		t.Errorf("httptest ResponseWriter does not implement http.Hijacker; cannot simulate EOF")
		return
	}
	connection, _, err := hijacker.Hijack()
	if err != nil {
		t.Errorf("hijack connection: %v", err)
		return
	}
	_ = connection.Close()
}

// Acceptance item 2 (discover half): the ranking-list client also retries one EOF.
func TestTMDBPullRetriesOnceAfterEOF(t *testing.T) {
	var attempts int32
	server := newTMDBStubServer(t, func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&attempts, 1) == 1 {
			dropTMDBConnection(t, w)
			return
		}
		_, _ = w.Write([]byte(`{"page":1,"total_pages":1,"results":[
			{"id":94796,"name":"爱的迫降","first_air_date":"2019-12-14","origin_country":["KR"],"popularity":1}
		]}`))
	})

	candidates, err := newTestTMDB(server.URL).Pull(context.Background(), discover.Options{Limit: 5})
	if err != nil {
		t.Fatalf("Pull after EOF retry: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("len(candidates) = %d, want 1", len(candidates))
	}
	if got := atomic.LoadInt32(&attempts); got != 2 {
		t.Errorf("attempts = %d, want 2 (one retry after EOF)", got)
	}
}

// Acceptance item 3 (discover half): a 404 is final, exactly one request.
func TestTMDBPullDoesNotRetryA404(t *testing.T) {
	var attempts int32
	server := newTMDBStubServer(t, func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&attempts, 1)
		http.NotFound(w, nil)
	})

	if _, err := newTestTMDB(server.URL).Pull(context.Background(), discover.Options{Limit: 5}); err == nil {
		t.Fatal("Pull = nil error, want 404")
	}
	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Errorf("attempts = %d, want 1 (404 must not be retried)", got)
	}
}

type tmdbCancelTransport func(*http.Request) (*http.Response, error)

func (f tmdbCancelTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestTMDBRetryReturnsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &http.Client{Transport: tmdbCancelTransport(func(*http.Request) (*http.Response, error) {
		cancel()
		return nil, io.EOF
	})}
	source := discover.NewTMDB(discover.TMDBConfig{APIKey: "test", HTTPClient: client})
	_, err := source.Pull(ctx, discover.Options{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Pull error = %v, want context.Canceled", err)
	}
}
