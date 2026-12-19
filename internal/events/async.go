package events

// Bounded asynchronous event submission. Playback failures and CMS endpoint observations must never wait
// for SQLite or a webhook: a locked registry (migration, WAL/lock contention) used to delay the player's
// 502 by tens of seconds when the handler called AppendEvent synchronously. An AsyncSink decouples the
// two: AppendEvent only enqueues; a background worker opens the store / delivers events and retries
// transient failures — the request path depends on neither SQLite nor delivery. The queue is bounded: a
// full queue drops the event and increments Dropped (and logs a warning) — the observable degradation:
// playback keeps working and the failure stays in the structured log. Close is bounded too: it refuses
// new items by closing the queue under a mutex (so a concurrent append can never send on a closed
// channel), drains for at most DrainTimeout, and reports what could not be flushed.

import (
	"context"
	"errors"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultAsyncQueueSize   = 64
	defaultAsyncDrain       = 2 * time.Second
	defaultAsyncAttempts    = 3
	defaultAsyncRetryBase   = 150 * time.Millisecond
	defaultAsyncEventMaxAge = 30 * time.Second
	// asyncEmitTimeout bounds one persistence/webhook emission. The emit
	// function may itself ignore the context (store.Open does), but the timeout
	// still bounds the bookkeeping around a cooperative implementation.
	asyncEmitTimeout = 5 * time.Second
)

// AsyncConfig tunes one AsyncSink. The zero value is production-ready.
type AsyncConfig struct {
	QueueSize     int
	DrainTimeout  time.Duration
	RetryAttempts int
	RetryBase     time.Duration
	// MaxAge drops an event that could not be emitted for this long; it keeps a
	// dead store/webhook from pinning the worker forever.
	MaxAge time.Duration
	Logger *log.Logger
}

type asyncItem struct {
	topic    string
	payload  any
	queuedAt time.Time
	// job is a unit of non-event work (playback-queue convergence) that shares
	// the same bounded worker: one non-blocking boundary for everything the
	// request path hands off, not a second queue.
	job func(context.Context) error
}

// AsyncSink submits events to emit from a bounded background queue. It
// implements the same AppendEvent shape as Bus, so callers (internal/play's
// EventSink) do not know whether delivery is synchronous or not.
type AsyncSink struct {
	emit   func(context.Context, string, any) error
	logger *log.Logger
	cfg    AsyncConfig

	queue   chan asyncItem
	done    chan struct{}
	closing chan struct{}

	mu        sync.Mutex
	stopping  bool
	once      sync.Once
	abandoned atomic.Bool
	dropped   atomic.Int64
}

// NewAsyncSink starts the worker. emit is the durable side (store append +
// optional Bus.Emit); it must be safe to call from one goroutine at a time.
func NewAsyncSink(emit func(context.Context, string, any) error, cfg AsyncConfig) *AsyncSink {
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = defaultAsyncQueueSize
	}
	if cfg.DrainTimeout <= 0 {
		cfg.DrainTimeout = defaultAsyncDrain
	}
	if cfg.RetryAttempts <= 0 {
		cfg.RetryAttempts = defaultAsyncAttempts
	}
	if cfg.RetryBase <= 0 {
		cfg.RetryBase = defaultAsyncRetryBase
	}
	if cfg.MaxAge <= 0 {
		cfg.MaxAge = defaultAsyncEventMaxAge
	}
	if cfg.Logger == nil {
		cfg.Logger = log.Default()
	}
	sink := &AsyncSink{
		emit:    emit,
		logger:  cfg.Logger,
		cfg:     cfg,
		queue:   make(chan asyncItem, cfg.QueueSize),
		done:    make(chan struct{}),
		closing: make(chan struct{}),
	}
	go sink.run()
	return sink
}

// AppendEvent enqueues one event and returns immediately. It never waits for
// SQLite or a webhook, and a full queue is an observable drop rather than an
// error the caller must handle: the caller's HTTP response is already determined
// and must not change because the event stream is degraded.
//
// An empty topic is a caller bug, not degradation: it is returned as an error
// instead of silently vanishing (and so is a sink wired without an emitter).
func (s *AsyncSink) AppendEvent(_ context.Context, topic string, payload any) error {
	if s == nil {
		return nil
	}
	if s.emit == nil {
		return errors.New("events: append event: sink has no emitter configured")
	}
	if topic == "" {
		return errors.New("events: append event: empty topic")
	}
	s.enqueue(asyncItem{topic: topic, payload: payload, queuedAt: time.Now()})
	return nil
}

// Submit queues a unit of work on the same bounded worker as the events. It
// returns false when the item was dropped (queue full or stopping); the caller
// keeps whatever it already reported to the client, and the drop is counted and
// logged like a dropped event. The job runs with a bounded context.
func (s *AsyncSink) Submit(job func(context.Context) error) bool {
	if s == nil || job == nil {
		return false
	}
	return s.enqueue(asyncItem{queuedAt: time.Now(), job: job})
}

// enqueue tries to hand the item to the worker. The mutex makes stopping and
// sending mutually exclusive: Close closes the queue only after setting
// stopping, so a producer can never send on a closed channel (the old
// notify/close race).
func (s *AsyncSink) enqueue(item asyncItem) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		s.dropped.Add(1)
		return false
	}
	select {
	case s.queue <- item:
		return true
	default:
		s.dropped.Add(1)
		s.logger.Printf("warn: events: queue full (%d), dropped %s (%d dropped in total)",
			cap(s.queue), item.topic, s.dropped.Load())
		return false
	}
}

// Dropped reports how many events were discarded because the queue was full, the
// sink was already stopping, or the drain deadline expired.
func (s *AsyncSink) Dropped() int64 {
	if s == nil {
		return 0
	}
	return s.dropped.Load()
}

func (s *AsyncSink) run() {
	defer close(s.done)
	for item := range s.queue {
		if s.abandoned.Load() {
			return
		}
		s.deliver(item)
	}
}

// deliver retries a transient persistence failure with a bounded backoff. A
// blocked emit is not interrupted (the emit contract does not require it), but
// it is off the request path; the queue is what caps the backlog.
func (s *AsyncSink) deliver(item asyncItem) {
	if item.job != nil {
		ctx, cancel := context.WithTimeout(context.Background(), asyncEmitTimeout)
		err := item.job(ctx)
		cancel()
		if err != nil {
			s.logger.Printf("warn: events: background task failed after request completed: %v", err)
		}
		return
	}
	var lastErr error
	expires := item.queuedAt.Add(s.cfg.MaxAge)
	for attempt := 1; attempt <= s.cfg.RetryAttempts; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), asyncEmitTimeout)
		lastErr = s.emit(ctx, item.topic, item.payload)
		cancel()
		if lastErr == nil {
			return
		}
		delay := s.cfg.RetryBase * time.Duration(attempt)
		if attempt == s.cfg.RetryAttempts || !s.waitRetry(delay, expires) {
			break
		}
	}
	s.logger.Printf("warn: events: dropped %s after storage or delivery failed: %v", item.topic, lastErr)
}

func (s *AsyncSink) waitRetry(delay time.Duration, expires time.Time) bool {
	if time.Until(expires) <= delay {
		return false
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-s.closing:
		return false
	case <-timer.C:
		s.mu.Lock()
		defer s.mu.Unlock()
		return !s.stopping && time.Now().Before(expires)
	}
}

// Close stops accepting events, drains the queue for at most DrainTimeout and
// reports any remaining backlog. A worker stuck inside emit cannot be
// interrupted, so Close does not wait for it beyond that bound; the process is
// exiting or the caller logs the loss.
func (s *AsyncSink) Close() {
	if s == nil || s.queue == nil {
		return
	}
	s.once.Do(func() {
		s.mu.Lock()
		s.stopping = true
		close(s.closing)
		close(s.queue)
		s.mu.Unlock()

		select {
		case <-s.done:
		case <-time.After(s.cfg.DrainTimeout):
			remaining := len(s.queue)
			s.abandoned.Store(true)
			s.dropped.Add(int64(remaining))
			s.logger.Printf("warn: events: queue did not drain within %s. Abandoned %d events without retry",
				s.cfg.DrainTimeout, remaining)
		}
		if dropped := s.dropped.Load(); dropped > 0 {
			s.logger.Printf("warn: events: dropped %d events while queue was full or stopped", dropped)
		}
	})
}
