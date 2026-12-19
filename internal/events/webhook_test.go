package events

import (
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDispatcherRetriesWithInjectedBackoff(t *testing.T) {
	var mu sync.Mutex
	var stamps []time.Time
	failure := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		stamps = append(stamps, time.Now())
		mu.Unlock()
		http.Error(w, "down", http.StatusBadGateway)
	}))
	defer srv.Close()

	delay := []time.Duration{20 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond}
	d := NewDispatcher(DispatcherConfig{
		Subscribers: []Subscriber{{URL: srv.URL}},
		RetryDelays: delay,
		Logger:      quietLogger(),
		OnFailure: func(_ context.Context, _ Event, _ Subscriber, attempts int, err error) {
			if attempts != 4 {
				t.Errorf("OnFailure attempts = %d, want 4", attempts)
			}
			if err == nil {
				t.Error("OnFailure err = nil, want the last delivery error")
			}
			select {
			case failure <- struct{}{}:
			default:
			}
		},
	})
	d.Dispatch(context.Background(), Event{ID: 7, At: time.Now().Unix(), Topic: TopicTitleAvailable})

	select {
	case <-failure:
	case <-time.After(5 * time.Second):
		t.Fatal("OnFailure was not called")
	}
	mu.Lock()
	calls := len(stamps)
	mu.Unlock()
	if calls != 4 {
		t.Fatalf("attempts = %d, want 4", calls)
	}
}

func TestDispatcherStopsAfterSuccess(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			http.Error(w, "not yet", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	var failures atomic.Int64
	d := NewDispatcher(DispatcherConfig{
		Subscribers: []Subscriber{{URL: srv.URL}},
		RetryDelays: []time.Duration{10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond},
		Logger:      quietLogger(),
		OnFailure:   func(context.Context, Event, Subscriber, int, error) { failures.Add(1) },
	})
	d.Dispatch(context.Background(), Event{Topic: TopicTitleAvailable})

	if got := calls.Load(); got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}
	if got := failures.Load(); got != 0 {
		t.Fatalf("OnFailure calls = %d, want 0", got)
	}
}

func TestDispatcherSkipsUnsubscribedTopics(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	d := NewDispatcher(DispatcherConfig{
		Subscribers: []Subscriber{{URL: srv.URL, Events: []string{"title.*"}}},
		RetryDelays: []time.Duration{},
		Logger:      quietLogger(),
	})
	d.Dispatch(context.Background(), Event{Topic: TopicEpisodeMaterialized})
	if calls.Load() != 0 {
		t.Fatalf("calls = %d, want 0 for an unsubscribed topic", calls.Load())
	}
	d.Dispatch(context.Background(), Event{Topic: TopicTitleAvailable})
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1 for a subscribed topic", calls.Load())
	}
}

func TestDispatcherHonoursContextCancellation(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	d := NewDispatcher(DispatcherConfig{
		Subscribers: []Subscriber{{URL: srv.URL}},
		RetryDelays: []time.Duration{time.Hour},
		Logger:      quietLogger(),
	})
	done := make(chan struct{})
	go func() {
		d.Dispatch(ctx, Event{Topic: TopicTitleAvailable})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Dispatch ignored a cancelled context")
	}
	if calls.Load() != 0 {
		t.Fatalf("calls = %d, want 0 with an already-cancelled context", calls.Load())
	}
}

func TestDispatcherEmptySubscribers(t *testing.T) {
	d := NewDispatcher(DispatcherConfig{Logger: quietLogger()})
	if d.HasSubscribers() {
		t.Fatal("HasSubscribers() = true with no subscribers")
	}
	d.Dispatch(context.Background(), Event{Topic: TopicAll}) // Must not block or panic.
}

func TestDispatcherMarshalErrorRecordsFailure(t *testing.T) {
	var failures atomic.Int64
	d := NewDispatcher(DispatcherConfig{
		Subscribers: []Subscriber{{URL: "http://127.0.0.1:1/hook"}},
		RetryDelays: []time.Duration{},
		Logger:      quietLogger(),
		OnFailure: func(_ context.Context, _ Event, _ Subscriber, attempts int, err error) {
			failures.Add(1)
			if attempts != 0 || err == nil {
				t.Errorf("attempts=%d err=%v, want 0 and a marshal error", attempts, err)
			}
		},
	})
	d.Dispatch(context.Background(), Event{Topic: TopicTitleAvailable, Payload: make(chan int)})
	if failures.Load() != 1 {
		t.Fatalf("failures = %d, want 1", failures.Load())
	}
}

func TestDispatcherCancellationIsNotADeliveryFailure(t *testing.T) {
	var failures atomic.Int64
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	d := NewDispatcher(DispatcherConfig{
		Subscribers: []Subscriber{{URL: "http://127.0.0.1:1"}},
		RetryDelays: []time.Duration{}, Logger: quietLogger(),
		OnFailure: func(context.Context, Event, Subscriber, int, error) { failures.Add(1) },
	})
	d.Dispatch(ctx, Event{Topic: TopicPlayFailed})
	if n := failures.Load(); n != 0 {
		t.Errorf("reported %d delivery failures after cancellation, want 0", n)
	}
}

func TestDispatcherSubscribersCopy(t *testing.T) {
	d := NewDispatcher(DispatcherConfig{Subscribers: []Subscriber{{Events: []string{TopicPlayFailed}}}})
	d.Subscribers()[0].Events[0] = TopicSourceProbe
	if got := d.Subscribers()[0].Events[0]; got != TopicPlayFailed {
		t.Errorf("changing returned filter changed dispatcher filter to %q", got)
	}
}

// captureLogs collects log lines for assertions.
type captureLogs struct {
	mu    sync.Mutex
	lines []string
}

func (c *captureLogs) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, string(p))
	return len(p), nil
}

func (c *captureLogs) joined() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.lines, "")
}

// TestDispatcherFailedLogCarriesEventID pins the traceability of the warning:
// a delivery that gave up must name the event (id/topic/subscriber), not just
// the URL — otherwise the log cannot be traced back to one event in the stream.
func TestDispatcherFailedLogCarriesEventID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusBadGateway)
	}))
	defer srv.Close()

	logs := &captureLogs{}
	d := NewDispatcher(DispatcherConfig{
		Subscribers: []Subscriber{{URL: srv.URL}},
		RetryDelays: []time.Duration{},
		Logger:      log.New(logs, "", 0),
	})
	d.Dispatch(context.Background(), Event{ID: 42, At: time.Now().Unix(), Topic: TopicTitleAvailable})

	line := logs.joined()
	if !strings.Contains(line, "event_id=42") {
		t.Errorf("log = %q, want the event id", line)
	}
	if !strings.Contains(line, "topic="+TopicTitleAvailable) {
		t.Errorf("log = %q, want the topic", line)
	}
	if !strings.Contains(line, "sub="+srv.URL) {
		t.Errorf("log = %q, want the subscriber", line)
	}
}
