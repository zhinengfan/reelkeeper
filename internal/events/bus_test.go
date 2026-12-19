package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func quietLogger() *log.Logger {
	return log.New(io.Discard, "", 0)
}

// newTestBus builds a Bus and registers a cleanup Close, so individual tests
// can also call Close explicitly (it is idempotent).
func newTestBus(t *testing.T, st *store.Store, cfg BusConfig) *Bus {
	t.Helper()
	if cfg.Logger == nil {
		cfg.Logger = quietLogger()
	}
	b := NewWithConfig(st, nil, cfg)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := b.Close(ctx); err != nil {
			t.Errorf("Bus.Close: %v", err)
		}
	})
	return b
}

func eventsWithTopic(t *testing.T, st *store.Store, topic string) []registry.Event {
	t.Helper()
	rows, err := st.EventsSince(context.Background(), 0, 0)
	if err != nil {
		t.Fatalf("EventsSince: %v", err)
	}
	var out []registry.Event
	for _, row := range rows {
		if row.Topic != nil && *row.Topic == topic {
			out = append(out, row)
		}
	}
	return out
}

func waitFor(t *testing.T, timeout time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, what)
}

// Acceptance #2: a mock webhook that sleeps 5s must not delay Emit.
func TestEmitPersistsAndDoesNotBlockOnSlowWebhook(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	st := newTestStore(t)
	b := newTestBus(t, st, BusConfig{
		Dispatcher: DispatcherConfig{
			Subscribers: []Subscriber{{URL: srv.URL}},
			RetryDelays: []time.Duration{}, // No retries needed here.
		},
	})

	start := time.Now()
	err := b.Emit(context.Background(), TopicTitleAvailable, map[string]any{"tmdb_id": 85552})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if elapsed >= 100*time.Millisecond {
		t.Fatalf("Emit blocked for %v (want < 100ms) with a 5s webhook", elapsed)
	}
	t.Logf("EVIDENCE [#2] Emit returned in %v while the webhook was blocked", elapsed)

	rows := eventsWithTopic(t, st, TopicTitleAvailable)
	if len(rows) != 1 {
		t.Fatalf("persisted title.available events = %d, want 1", len(rows))
	}
	if rows[0].Payload == nil || !strings.Contains(*rows[0].Payload, "85552") {
		t.Fatalf("persisted payload = %v, want tmdb_id 85552", rows[0].Payload)
	}

	// Let the blocked delivery finish, then prove it really happened.
	close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("webhook calls = %d, want 1", calls.Load())
	}
}

// Acceptance #3: the delivered body and headers match the contract.
func TestDeliverBodyAndHeaders(t *testing.T) {
	type capture struct {
		method      string
		contentType string
		eventHeader string
		raw         string
		body        map[string]any
	}
	got := make(chan capture, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		got <- capture{
			method:      r.Method,
			contentType: r.Header.Get("Content-Type"),
			eventHeader: r.Header.Get("X-ReelKeeper-Event"),
			raw:         string(raw),
			body:        body,
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	st := newTestStore(t)
	b := newTestBus(t, st, BusConfig{
		Dispatcher: DispatcherConfig{
			Subscribers: []Subscriber{{URL: srv.URL, Events: []string{"title.*"}}},
			RetryDelays: []time.Duration{},
		},
	})
	want := map[string]any{"tmdb_id": float64(85552), "state": "Available"}
	if err := b.Emit(context.Background(), TopicTitleAvailable, map[string]any{"tmdb_id": 85552, "state": "Available"}); err != nil {
		t.Fatalf("Emit: %v", err)
	}

	var c capture
	select {
	case c = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("webhook was not called within 5s")
	}

	if c.method != http.MethodPost {
		t.Errorf("method = %s, want POST", c.method)
	}
	if c.contentType != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", c.contentType)
	}
	if c.eventHeader != TopicTitleAvailable {
		t.Errorf("X-ReelKeeper-Event = %q, want %q", c.eventHeader, TopicTitleAvailable)
	}
	if id, ok := c.body["id"].(float64); !ok || id != 1 {
		t.Errorf("body id = %v, want 1", c.body["id"])
	}
	if at, ok := c.body["at"].(float64); !ok || at <= 0 {
		t.Errorf("body at = %v, want a positive timestamp", c.body["at"])
	}
	if c.body["topic"] != TopicTitleAvailable {
		t.Errorf("body topic = %v, want %q", c.body["topic"], TopicTitleAvailable)
	}
	payload, ok := c.body["payload"].(map[string]any)
	if !ok {
		t.Fatalf("body payload = %#v, want an object", c.body["payload"])
	}
	for key, value := range want {
		if payload[key] != value {
			t.Errorf("payload[%s] = %v, want %v", key, payload[key], value)
		}
	}
	t.Logf("EVIDENCE [#3] %s Content-Type=%s X-ReelKeeper-Event=%s body=%s",
		c.method, c.contentType, c.eventHeader, c.raw)
}

// Acceptance #4 and #5: four attempts at 1s/2s/4s, then webhook.failed.
func TestRetryBackoffAndFailureEvent(t *testing.T) {
	if testing.Short() {
		t.Skip("uses the real 1s/2s/4s backoff (about 7s)")
	}

	var mu sync.Mutex
	var stamps []time.Time
	var calls atomic.Int64
	fourth := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		stamps = append(stamps, time.Now())
		n := len(stamps)
		mu.Unlock()
		calls.Add(1)
		if n == 4 {
			select {
			case fourth <- struct{}{}:
			default:
			}
		}
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer srv.Close()

	st := newTestStore(t)
	b := newTestBus(t, st, BusConfig{
		Dispatcher: DispatcherConfig{
			Subscribers: []Subscriber{{URL: srv.URL}},
			// nil RetryDelays = production defaults 1s/2s/4s.
		},
	})
	if err := b.Emit(context.Background(), TopicTitleAvailable, map[string]any{"tmdb_id": 1}); err != nil {
		t.Fatalf("Emit: %v", err)
	}

	select {
	case <-fourth:
	case <-time.After(20 * time.Second):
		t.Fatalf("only %d webhook attempts; want 4 (1 + 3 retries)", calls.Load())
	}

	mu.Lock()
	attempts := append([]time.Time(nil), stamps...)
	mu.Unlock()
	if len(attempts) != 4 {
		t.Fatalf("attempts = %d, want exactly 4", len(attempts))
	}
	for i, want := range retryDelays() {
		gap := attempts[i+1].Sub(attempts[i])
		if gap < want-50*time.Millisecond { // Timers never fire early; allow tiny clock noise.
			t.Errorf("gap %d = %v, want >= %v", i+1, gap, want)
		}
		t.Logf("EVIDENCE [#4] attempt %d → %d gap = %v (schedule %v)", i+1, i+2, gap, want)
	}

	// Acceptance #5: exactly one webhook.failed event, with the contract fields.
	var failure *registry.Event
	waitFor(t, 5*time.Second, "webhook.failed event", func() bool {
		rows := eventsWithTopic(t, st, TopicWebhookFailed)
		if len(rows) == 0 {
			return false
		}
		failure = &rows[0]
		return true
	})
	if failure.Payload == nil {
		t.Fatal("webhook.failed payload is NULL")
	}
	var payload webhookFailurePayload
	if err := json.Unmarshal([]byte(*failure.Payload), &payload); err != nil {
		t.Fatalf("decode webhook.failed payload: %v (%s)", err, *failure.Payload)
	}
	if payload.URL != srv.URL || payload.Topic != TopicTitleAvailable || payload.EventID != 1 {
		t.Errorf("webhook.failed payload = %+v", payload)
	}
	if payload.Attempts != 4 {
		t.Errorf("webhook.failed attempts = %d, want 4", payload.Attempts)
	}
	if !strings.Contains(payload.Error, "500") {
		t.Errorf("webhook.failed error = %q, want it to mention 500", payload.Error)
	}
	t.Logf("EVIDENCE [#5] webhook.failed payload = %s", *failure.Payload)

	// No fifth call: retries are finite.
	time.Sleep(200 * time.Millisecond)
	if calls.Load() != 4 {
		t.Errorf("webhook calls = %d after failure, want 4", calls.Load())
	}
}

// Acceptance #7: at most 4 simultaneous deliveries.
func TestConcurrencyLimit(t *testing.T) {
	const total = 20
	var current, max, calls int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		running := atomic.AddInt64(&current, 1)
		for {
			observed := atomic.LoadInt64(&max)
			if running <= observed || atomic.CompareAndSwapInt64(&max, observed, running) {
				break
			}
		}
		atomic.AddInt64(&calls, 1)
		time.Sleep(30 * time.Millisecond)
		atomic.AddInt64(&current, -1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	st := newTestStore(t)
	b := newTestBus(t, st, BusConfig{
		Workers:   8,
		QueueSize: 64,
		Dispatcher: DispatcherConfig{
			Subscribers:   []Subscriber{{URL: srv.URL}},
			MaxConcurrent: 4,
			RetryDelays:   []time.Duration{},
		},
	})

	for i := 0; i < total; i++ {
		if err := b.Emit(context.Background(), TopicTitleAvailable, map[string]int{"n": i}); err != nil {
			t.Fatalf("Emit %d: %v", i, err)
		}
	}
	waitFor(t, 10*time.Second, "20 deliveries", func() bool { return atomic.LoadInt64(&calls) == total })

	if got := atomic.LoadInt64(&max); got > 4 {
		t.Fatalf("max concurrent deliveries = %d, want <= 4", got)
	}
	if dropped := b.Dropped(); dropped != 0 {
		t.Errorf("dropped = %d, want 0 (queue is 64)", dropped)
	}
	t.Logf("EVIDENCE [#7] %d events delivered, max concurrent webhook requests = %d (cap 4)",
		total, atomic.LoadInt64(&max))
}

// Acceptance #8: a full queue drops delivery but never blocks Emit.
func TestQueueFullDropsWithoutBlocking(t *testing.T) {
	blocked := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(entered) })
		<-blocked
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	st := newTestStore(t)
	b := newTestBus(t, st, BusConfig{
		Workers:   1,
		QueueSize: 1,
		Dispatcher: DispatcherConfig{
			Subscribers: []Subscriber{{URL: srv.URL}},
			RetryDelays: []time.Duration{},
		},
	})

	if err := b.Emit(context.Background(), TopicTitleAvailable, map[string]int{"n": 1}); err != nil {
		t.Fatalf("Emit 1: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first delivery never started")
	}
	if err := b.Emit(context.Background(), TopicTitleAvailable, map[string]int{"n": 2}); err != nil {
		t.Fatalf("Emit 2: %v", err)
	}

	start := time.Now()
	if err := b.Emit(context.Background(), TopicTitleAvailable, map[string]int{"n": 3}); err != nil {
		t.Fatalf("Emit 3: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed >= 100*time.Millisecond {
		t.Fatalf("Emit blocked for %v with a full queue, want immediate return", elapsed)
	}
	if b.Dropped() == 0 {
		t.Fatal("Dropped() = 0, want at least one dropped delivery")
	}
	t.Logf("EVIDENCE [#8] Emit with a full queue returned in %v; dropped = %d",
		elapsed, b.Dropped())

	// All three events are still durable: only delivery was dropped.
	rows := eventsWithTopic(t, st, TopicTitleAvailable)
	if len(rows) != 3 {
		t.Fatalf("persisted events = %d, want 3", len(rows))
	}

	close(blocked)
}

// Acceptance #10: concurrent Emit + Close under -race.
func TestConcurrentEmitAndClose(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	st := newTestStore(t)
	b := NewWithConfig(st, nil, BusConfig{
		QueueSize: 32,
		Workers:   4,
		Logger:    quietLogger(),
		Dispatcher: DispatcherConfig{
			Subscribers: []Subscriber{{URL: srv.URL, Events: []string{"*"}}},
			RetryDelays: []time.Duration{},
		},
	})

	const goroutines = 8
	var wg sync.WaitGroup
	var accepted, rejected, unexpected atomic.Int64
	start := make(chan struct{})
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			<-start
			for i := 0; i < 10_000; i++ {
				err := b.Emit(context.Background(), TopicTitleAvailable, map[string]int{"g": g, "i": i})
				switch {
				case err == nil:
					accepted.Add(1)
				case errors.Is(err, ErrClosed):
					rejected.Add(1)
					return
				default:
					unexpected.Add(1)
					t.Errorf("Emit: %v", err)
					return
				}
			}
		}(g)
	}
	close(start)
	time.Sleep(5 * time.Millisecond) // Let the goroutines overlap with Close.

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := b.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	wg.Wait()

	if rejected.Load() == 0 {
		t.Errorf("no Emit saw ErrClosed; the test did not overlap Close")
	}
	if unexpected.Load() != 0 {
		t.Errorf("unexpected Emit errors = %d", unexpected.Load())
	}
	if err := b.Emit(context.Background(), TopicTitleAvailable, nil); !errors.Is(err, ErrClosed) {
		t.Errorf("Emit after Close = %v, want ErrClosed", err)
	}
	rows, err := st.EventsSince(context.Background(), 0, 0)
	if err != nil {
		t.Fatalf("EventsSince: %v", err)
	}
	if int64(len(rows)) != accepted.Load() {
		t.Errorf("persisted events = %d, accepted Emits = %d", len(rows), accepted.Load())
	}
	t.Logf("EVIDENCE [#10] -race Emit/Close: accepted=%d rejected=%d persisted=%d",
		accepted.Load(), rejected.Load(), len(rows))
}

func TestLatestEventID(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	if got, err := LatestEventID(ctx, st); err != nil || got != 0 {
		t.Fatalf("LatestEventID(empty) = %d, %v; want 0, nil", got, err)
	}
	for _, topic := range []string{"a.one", "a.two", "a.three"} {
		if err := st.AppendEvent(ctx, topic, nil); err != nil {
			t.Fatalf("AppendEvent(%s): %v", topic, err)
		}
	}
	if got, err := LatestEventID(ctx, st); err != nil || got != 3 {
		t.Fatalf("LatestEventID = %d, %v; want 3, nil", got, err)
	}
}

func TestEmitAssignsThePersistedID(t *testing.T) {
	got := make(chan float64, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if id, ok := body["id"].(float64); ok {
			got <- id
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	st := newTestStore(t)
	for i := 0; i < 3; i++ {
		if err := st.AppendEvent(context.Background(), "seed.event", map[string]int{"i": i}); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	b := newTestBus(t, st, BusConfig{
		Dispatcher: DispatcherConfig{
			Subscribers: []Subscriber{{URL: srv.URL}},
			RetryDelays: []time.Duration{},
		},
	})
	if err := b.Emit(context.Background(), TopicTitleAvailable, map[string]int{"n": 4}); err != nil {
		t.Fatalf("Emit: %v", err)
	}
	select {
	case id := <-got:
		if id != 4 {
			t.Fatalf("webhook id = %v, want 4", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("webhook was not called")
	}
}

// The documented on_any group must work through the file loader, even though
// config.HookSet only models on_available/on_watching.
func TestNewFromHooksFileDeliversOnAny(t *testing.T) {
	delivered := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		delivered <- r.Header.Get("X-ReelKeeper-Event")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	path := filepath.Join(t.TempDir(), "hooks.yaml")
	body := fmt.Sprintf("hooks:\n  on_any:\n    - url: %s\n      events: [\"*\"]\n", srv.URL)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write hooks.yaml: %v", err)
	}

	st := newTestStore(t)
	b, err := NewFromHooksFile(st, path, BusConfig{
		Logger: quietLogger(),
		Dispatcher: DispatcherConfig{
			RetryDelays: []time.Duration{},
		},
	})
	if err != nil {
		t.Fatalf("NewFromHooksFile: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = b.Close(ctx)
	})

	if err := b.Emit(context.Background(), TopicSourceProbe, map[string]string{"site": "demoalpha"}); err != nil {
		t.Fatalf("Emit: %v", err)
	}
	select {
	case topic := <-delivered:
		if topic != TopicSourceProbe {
			t.Fatalf("delivered topic = %q, want %q", topic, TopicSourceProbe)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("on_any subscriber was not called")
	}
}

func TestBusIgnoresUnsubscribedTopicsBeforeQueueing(t *testing.T) {
	first := make(chan struct{})
	release := make(chan struct{})
	var delivered atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if delivered.Add(1) == 1 {
			close(first)
			<-release
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	b := newTestBus(t, newTestStore(t), BusConfig{QueueSize: 1, Workers: 1, Dispatcher: DispatcherConfig{
		Subscribers: []Subscriber{{URL: server.URL, Events: []string{TopicPlayFailed}}},
	}})
	ctx := context.Background()
	if err := b.Emit(ctx, TopicPlayFailed, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-first:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("first webhook did not start")
	}
	for _, topic := range []string{TopicSourceEndpoint, TopicPlayFailed} {
		if err := b.Emit(ctx, topic, nil); err != nil {
			t.Error(err)
		}
	}
	close(release)
	if err := b.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if n := delivered.Load(); n != 2 || b.Dropped() != 0 {
		t.Fatalf("received %d subscribed events, dropped %d; want 2 and 0", n, b.Dropped())
	}
}

type pausedPayload struct {
	entered, release chan struct{}
	once             sync.Once
}

func (p *pausedPayload) MarshalJSON() ([]byte, error) {
	p.once.Do(func() {
		close(p.entered)
		<-p.release
	})
	return []byte("1"), nil
}

func TestBusCloseDeadlineDuringEmit(t *testing.T) {
	b := newTestBus(t, newTestStore(t), BusConfig{})
	payload := &pausedPayload{entered: make(chan struct{}), release: make(chan struct{})}
	emit := make(chan error, 1)
	go func() { emit <- b.Emit(context.Background(), TopicPlayFailed, payload) }()
	<-payload.entered
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	closed := make(chan error, 1)
	go func() { closed <- b.Close(ctx) }()
	select {
	case err := <-closed:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Close returned %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Error("Close still waiting for Emit after cancellation")
	}
	close(payload.release)
	if err := <-emit; err != nil {
		t.Fatal(err)
	}
}

func TestBusQueuesPersistedPayload(t *testing.T) {
	first := make(chan struct{})
	release := make(chan struct{})
	var value atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var event struct{ Payload map[string]int }
		if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
			t.Error(err)
		}
		if event.Payload == nil {
			close(first)
			<-release
		} else {
			value.Store(int64(event.Payload["count"]))
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	b := newTestBus(t, newTestStore(t), BusConfig{Workers: 1, Dispatcher: DispatcherConfig{
		Subscribers: []Subscriber{{URL: server.URL}},
	}})
	ctx := context.Background()
	if err := b.Emit(ctx, TopicPlayFailed, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-first:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("first webhook did not start")
	}
	payload := map[string]int{"count": 1}
	err := b.Emit(ctx, TopicPlayFailed, payload)
	payload["count"] = 2
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if got := value.Load(); got != 1 {
		t.Fatalf("webhook received count %d, want persisted value 1", got)
	}
}

func TestConcurrentIdenticalEmitsUseTheirOwnRowIDs(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	hook := newRecordingWebhook(t)
	cfg := BusConfig{Dispatcher: DispatcherConfig{
		Subscribers: []Subscriber{{URL: hook.server.URL, Events: []string{TopicPlayFailed}}},
	}}
	buses := []*Bus{newTestBus(t, st, cfg), newTestBus(t, st, cfg)}
	for _, bus := range buses {
		if err := bus.Emit(ctx, "seed", nil); err != nil {
			t.Fatal(err)
		}
	}

	start := make(chan struct{})
	results := make(chan error, len(buses))
	for _, bus := range buses {
		go func(b *Bus) {
			<-start
			results <- b.Emit(ctx, TopicPlayFailed, map[string]int{"episode": 1})
		}(bus)
	}
	close(start)
	for range buses {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	for _, bus := range buses {
		if err := bus.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}

	rows := eventsWithTopic(t, st, TopicPlayFailed)
	bodies := hook.received()
	if len(rows) != 2 || len(bodies) != 2 {
		t.Fatalf("stored %d matching events, delivered %d; want 2 each", len(rows), len(bodies))
	}
	got := []int64{bodies[0].ID, bodies[1].ID}
	slices.Sort(got)
	want := []int64{rows[0].ID, rows[1].ID}
	if !slices.Equal(got, want) {
		t.Fatalf("delivered row IDs %v, SQLite row IDs %v", got, want)
	}
}
