package events

import (
	"context"
	"errors"
	"io"
	"log"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func asyncQuietLogger() *log.Logger { return log.New(io.Discard, "", 0) }

// TestAsyncSinkAppendDoesNotWaitForEmit is the core contract: enqueueing is
// immediate even while the durable side is blocked.
func TestAsyncSinkAppendDoesNotWaitForEmit(t *testing.T) {
	release := make(chan struct{})
	delivered := make(chan string, 1)
	sink := NewAsyncSink(func(context.Context, string, any) error {
		<-release
		delivered <- "ok"
		return nil
	}, AsyncConfig{Logger: asyncQuietLogger()})
	defer sink.Close()

	started := time.Now()
	if err := sink.AppendEvent(context.Background(), "play.failed", map[string]int{"n": 1}); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 100*time.Millisecond {
		t.Errorf("AppendEvent took %s while emit was blocked, want an immediate enqueue", elapsed)
	}
	select {
	case <-delivered:
		t.Fatal("event was delivered synchronously; the emit must run in the worker")
	default:
	}
	close(release)
	select {
	case <-delivered:
	case <-time.After(time.Second):
		t.Fatal("event was not delivered after the emit unblocked")
	}
}

// TestAsyncSinkRetriesTransientFailures keeps a bounded store/webhook hiccup
// from losing the event.
func TestAsyncSinkRetriesTransientFailures(t *testing.T) {
	var mu sync.Mutex
	attempts := 0
	delivered := make(chan string, 1)
	sink := NewAsyncSink(func(context.Context, string, any) error {
		mu.Lock()
		attempts++
		current := attempts
		mu.Unlock()
		if current < 3 {
			return errors.New("store busy")
		}
		delivered <- "ok"
		return nil
	}, AsyncConfig{RetryBase: 5 * time.Millisecond, Logger: asyncQuietLogger()})
	defer sink.Close()

	if err := sink.AppendEvent(context.Background(), "source.endpoint", map[string]int{"n": 1}); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}
	select {
	case <-delivered:
	case <-time.After(time.Second):
		t.Fatal("event was not delivered after transient failures")
	}
	mu.Lock()
	defer mu.Unlock()
	if attempts != 3 {
		t.Errorf("attempts = %d, want 3", attempts)
	}
}

// TestAsyncSinkDropsWhenQueueFull pins the observable degradation: the event is
// dropped, counted and logged; AppendEvent itself never fails or blocks.
func TestAsyncSinkDropsWhenQueueFull(t *testing.T) {
	block := make(chan struct{})
	sink := NewAsyncSink(func(context.Context, string, any) error {
		<-block
		return nil
	}, AsyncConfig{QueueSize: 1, Logger: asyncQuietLogger()})
	defer func() {
		close(block)
		sink.Close()
	}()

	// First item is taken by the blocked worker, second fills the queue, the rest
	// are dropped.
	if err := sink.AppendEvent(context.Background(), "play.failed", 1); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}
	deadline := time.Now().Add(time.Second)
	for sink.Dropped() == 0 && time.Now().Before(deadline) {
		_ = sink.AppendEvent(context.Background(), "play.failed", 2)
		sink.AppendEvent(context.Background(), "play.failed", 3)
		time.Sleep(time.Millisecond)
	}
	if sink.Dropped() == 0 {
		t.Fatal("a full queue did not count a dropped event")
	}
}

// TestAsyncSinkCloseIsBoundedWithABlockedWorker proves shutdown does not wait
// per event (or forever) when the durable side is stuck.
func TestAsyncSinkCloseIsBoundedWithABlockedWorker(t *testing.T) {
	block := make(chan struct{})
	sink := NewAsyncSink(func(context.Context, string, any) error {
		<-block
		return nil
	}, AsyncConfig{DrainTimeout: 100 * time.Millisecond, Logger: asyncQuietLogger()})

	if err := sink.AppendEvent(context.Background(), "play.failed", 1); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}
	time.Sleep(20 * time.Millisecond) // let the worker pick the item and block

	started := time.Now()
	sink.Close()
	elapsed := time.Since(started)
	if elapsed > time.Second {
		t.Errorf("Close took %s with a blocked worker, want the bounded drain", elapsed)
	}
	close(block)
}

// TestAsyncSinkCloseIsSafeWithConcurrentAppend is the send/close race: Close
// closes the queue while producers append. The mutex-guarded stopping flag must
// make this panic-free under -race.
func TestAsyncSinkCloseIsSafeWithConcurrentAppend(t *testing.T) {
	sink := NewAsyncSink(func(context.Context, string, any) error { return nil },
		AsyncConfig{QueueSize: 4, Logger: asyncQuietLogger()})

	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_ = sink.AppendEvent(context.Background(), "play.failed", n)
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		sink.Close()
	}()
	wg.Wait()

	// Appending after Close is safe and counted, not a panic.
	if err := sink.AppendEvent(context.Background(), "play.failed", 1); err != nil {
		t.Errorf("AppendEvent after Close: %v", err)
	}
}

// TestAsyncSinkAbandonsQueueAfterDrainDeadline pins the hard stop: once Close's
// drain deadline expires, the worker must not process the remaining queue nor
// keep retrying (which could reopen a store during shutdown).
func TestAsyncSinkAbandonsQueueAfterDrainDeadline(t *testing.T) {
	block := make(chan struct{})
	var mu sync.Mutex
	attempts := 0
	delivered := make([]int, 0, 2)
	sink := NewAsyncSink(func(_ context.Context, _ string, payload any) error {
		mu.Lock()
		attempts++
		mu.Unlock()
		<-block
		mu.Lock()
		delivered = append(delivered, payload.(int))
		mu.Unlock()
		return nil
	}, AsyncConfig{DrainTimeout: 50 * time.Millisecond, RetryBase: 5 * time.Millisecond, Logger: asyncQuietLogger()})
	defer sink.Close()

	_ = sink.AppendEvent(context.Background(), "play.failed", 1)
	_ = sink.AppendEvent(context.Background(), "source.endpoint", 2)

	// Wait until the worker is blocked in the first emit (item 2 is queued).
	deadline := time.Now().Add(time.Second)
	for {
		mu.Lock()
		started := attempts
		mu.Unlock()
		if started == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker never started the first emit")
		}
		time.Sleep(time.Millisecond)
	}

	started := time.Now()
	sink.Close()
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Errorf("Close took %s with a blocked worker, want the bounded drain", elapsed)
	}
	if sink.Dropped() == 0 {
		t.Error("abandoned queue was not counted as dropped")
	}
	close(block)

	// Give the released worker time to finish the first emit and exit. It must
	// not attempt item 2.
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if attempts != 1 {
		t.Errorf("emit attempts = %d, want 1 (no retry/processing after abandon)", attempts)
	}
	if len(delivered) != 1 || delivered[0] != 1 {
		t.Errorf("delivered = %v, want only the in-flight item", delivered)
	}
}

func TestAsyncSinkCloseDrainsJobsWithoutEmitter(t *testing.T) {
	s := NewAsyncSink(nil, AsyncConfig{})
	ran := make(chan struct{})
	if !s.Submit(func(context.Context) error { close(ran); return nil }) {
		t.Fatal("job refused")
	}
	s.Close()
	if s.Submit(func(context.Context) error { return nil }) {
		t.Fatal("accepted a job after Close")
	}
	select {
	case <-ran:
	default:
		t.Fatal("Close returned before queued job completed")
	}
}

func TestAsyncSinkCloseSkipsRetryBackoff(t *testing.T) {
	entered := make(chan struct{})
	ctx := context.Background()
	s := NewAsyncSink(func(context.Context, string, any) error {
		close(entered)
		return errors.New("temporary write failure")
	}, AsyncConfig{RetryBase: time.Hour, MaxAge: 2 * time.Hour, DrainTimeout: 100 * time.Millisecond, Logger: asyncQuietLogger()})
	if err := s.AppendEvent(ctx, TopicPlayFailed, nil); err != nil {
		t.Fatal(err)
	}
	<-entered
	ran := make(chan struct{})
	if !s.Submit(func(context.Context) error { close(ran); return nil }) {
		t.Fatal("job refused")
	}
	s.Close()
	select {
	case <-ran:
	default:
		t.Fatalf("queued job discarded during retry backoff, dropped=%d", s.Dropped())
	}
}

func TestAsyncSinkMaxAgeBoundsRetry(t *testing.T) {
	delivered := make(chan struct{}, 1)
	var attempts atomic.Int64
	s := NewAsyncSink(func(context.Context, string, any) error {
		if attempts.Add(1) == 1 {
			return errors.New("temporarily unavailable")
		}
		return nil
	}, AsyncConfig{MaxAge: 20 * time.Millisecond, RetryBase: 100 * time.Millisecond, Logger: asyncQuietLogger()})
	defer s.Close()
	if err := s.AppendEvent(context.Background(), TopicPlayFailed, nil); err != nil {
		t.Fatal(err)
	}
	if !s.Submit(func(context.Context) error { delivered <- struct{}{}; return nil }) {
		t.Fatal("job refused")
	}
	<-delivered
	if n := attempts.Load(); n != 1 {
		t.Errorf("emit attempts = %d, want 1 before expiry", n)
	}
}

// TestAsyncSinkAppendEventReturnsCallerBugs pins the non-swallow contract: an
// empty topic or a sink wired without an emitter is a caller bug and comes back
// as an error instead of silently vanishing. A nil sink stays a defensive no-op.
func TestAsyncSinkAppendEventReturnsCallerBugs(t *testing.T) {
	sink := NewAsyncSink(func(context.Context, string, any) error { return nil },
		AsyncConfig{Logger: asyncQuietLogger()})
	defer sink.Close()
	if err := sink.AppendEvent(context.Background(), "", nil); err == nil {
		t.Error("empty topic returned nil, want an error")
	}
	if err := sink.AppendEvent(context.Background(), "play.failed", nil); err != nil {
		t.Errorf("valid topic: %v", err)
	}

	withoutEmitter := NewAsyncSink(nil, AsyncConfig{Logger: asyncQuietLogger()})
	defer withoutEmitter.Close()
	if err := withoutEmitter.AppendEvent(context.Background(), "play.failed", nil); err == nil {
		t.Error("sink without an emitter returned nil, want an error")
	}

	var nilSink *AsyncSink
	if err := nilSink.AppendEvent(context.Background(), "play.failed", nil); err != nil {
		t.Errorf("nil sink: %v, want a defensive no-op", err)
	}
}
