package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// Event is one item of the lifecycle stream. Its JSON form is also the webhook
// request body:
//
//	{"id":42,"at":1792679690,"topic":"title.available","payload":{...}}
type Event struct {
	ID      int64  `json:"id"`
	At      int64  `json:"at"`
	Topic   string `json:"topic"`
	Payload any    `json:"payload"`
}

// ErrClosed is returned by Emit after Close has started. The event is not
// persisted in that case, so a caller may retry against a new Bus.
var ErrClosed = errors.New("events: bus is closed")

// Bus defaults. The queue is intentionally small: a stalled consumer must cost
// a few dropped deliveries, not unbounded memory.
const (
	defaultQueueSize = 256
	defaultWorkers   = 4
)

// BusConfig tunes a Bus. The zero value is production-ready.
type BusConfig struct {
	// QueueSize is the number of events waiting for a delivery worker. When it
	// is full, Emit drops the delivery (the event is still in SQLite) and logs
	// a warning.
	QueueSize int

	// Workers is how many events are dispatched concurrently. Each dispatch
	// still respects Dispatcher.MaxConcurrent HTTP requests.
	Workers int

	// Logger receives drop warnings. Default: log.Default().
	Logger *log.Logger

	// Dispatcher configures webhook delivery. Subscribers may be left empty
	// when NewWithConfig is given hooks instead.
	Dispatcher DispatcherConfig
}

// Bus is the lifecycle event bus: Emit writes the event to the registry
// synchronously and hands delivery to a bounded worker pool, so a slow webhook
// can never stall a state transition.
//
// EmitDelivered is the other entry point: it only delivers, because
// store.TransitionTitle already wrote the event. Splitting the two is what keeps
// one transition from producing two rows in the stream.
type Bus struct {
	store      *store.Store
	logger     *log.Logger
	dispatcher *Dispatcher

	queue   chan Event
	done    chan struct{}
	workers sync.WaitGroup

	// Close stops admission before waiting for accepted producers to finish enqueueing.
	lifecycle sync.Mutex
	closed    bool
	producers sync.WaitGroup

	dropped atomic.Uint64
}

// Sink is the delivery side of a Bus. lifecycle.Engine depends on this narrow
// interface so its tests can count deliveries without starting
// HTTP workers, and so the engine never decides how an event is transported.
type Sink interface {
	// EmitDelivered hands an already-persisted event to the delivery workers.
	// It never writes to the event stream.
	EmitDelivered(ctx context.Context, ev Event) error
}

// New builds a Bus from a registry store and a hooks.yaml document. It is the
// documented constructor; NewWithConfig adds tuning for tests and
// for callers that build subscriptions programmatically.
func New(st *store.Store, hooks *config.Hooks) *Bus {
	return NewWithConfig(st, hooks, BusConfig{})
}

// NewWithConfig builds a Bus and starts its delivery workers.
//
// Subscriptions come from cfg.Dispatcher.Subscribers when that is non-empty;
// otherwise they are flattened from hooks (on_available + on_watching).
func NewWithConfig(st *store.Store, hooks *config.Hooks, cfg BusConfig) *Bus {
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = defaultQueueSize
	}
	if cfg.Workers <= 0 {
		cfg.Workers = defaultWorkers
	}
	if cfg.Logger == nil {
		cfg.Logger = log.Default()
	}
	if len(cfg.Dispatcher.Subscribers) == 0 {
		cfg.Dispatcher.Subscribers = SubscribersFromHooks(hooks)
	}
	if cfg.Dispatcher.Logger == nil {
		cfg.Dispatcher.Logger = cfg.Logger
	}

	b := &Bus{
		store:  st,
		logger: cfg.Logger,
		queue:  make(chan Event, cfg.QueueSize),
		done:   make(chan struct{}),
	}
	if cfg.Dispatcher.OnFailure == nil {
		cfg.Dispatcher.OnFailure = b.recordWebhookFailure
	}
	b.dispatcher = NewDispatcher(cfg.Dispatcher)

	b.workers.Add(cfg.Workers)
	for i := 0; i < cfg.Workers; i++ {
		go b.work()
	}
	return b
}

// NewFromHooksFile builds a Bus from a hooks.yaml file. Unlike New it reads the
// document through LoadSubscribers, which is group-agnostic, so the documented
// on_any wildcard group works even though config.HookSet does not model it yet.
// This is the entry point a future `rk serve` should use when hooks.yaml
// exists; New remains the documented constructor.
func NewFromHooksFile(st *store.Store, path string, cfg BusConfig) (*Bus, error) {
	subs, err := LoadSubscribers(path)
	if err != nil {
		return nil, err
	}
	cfg.Dispatcher.Subscribers = subs
	return NewWithConfig(st, nil, cfg), nil
}

// Emit writes the event to the registry and queues it for webhook delivery.
//
// The SQLite append is synchronous — a caller that gets nil knows the event is
// durable. Delivery is not: it happens on a worker, so Emit stays well below
// the 100ms budget even when every subscriber is slow. A full delivery queue
// drops this event's delivery with a warning rather than blocking the caller.
func (b *Bus) Emit(ctx context.Context, topic string, payload any) error {
	if !b.beginEmit() {
		return ErrClosed
	}
	defer b.producers.Done()

	if b.store == nil {
		return errors.New("emit event: nil registry store")
	}
	row, err := b.store.AppendEventRow(ctx, topic, payload)
	if err != nil {
		return fmt.Errorf("emit event %q: %w", topic, err)
	}
	if b.dispatcher.matches(topic) {
		ev := Event{ID: row.ID, At: *row.At, Topic: topic}
		if row.Payload != nil {
			ev.Payload = json.RawMessage(*row.Payload)
		}
		b.enqueue(ev)
	}
	return nil
}

// EmitDelivered delivers an event that is already durable in the event stream
// and does not write anything.
//
// This is the entry point for transitions: store.TransitionTitle appends the
// row inside the state transaction, so calling Emit afterwards would create a
// second event for the same move.
//
// ev.ID should be the id of the row that was just written (its appended event).
// When it is 0 — for transitions a matcher performed itself — the id is resolved
// from the newest rows of the stream by topic + tmdb_id; when that fails too the
// delivery keeps id 0 and a warning is logged rather than dropping the event.
//
// Delivery is queued: a slow or dead subscriber costs a dropped delivery, never
// a stalled lifecycle step.
func (b *Bus) EmitDelivered(ctx context.Context, ev Event) error {
	if !b.beginEmit() {
		return ErrClosed
	}
	defer b.producers.Done()
	if ev.Topic == "" {
		return errors.New("events: deliver event with empty topic")
	}
	if !b.dispatcher.matches(ev.Topic) {
		return nil
	}
	if ev.ID <= 0 {
		id, err := b.resolveEventID(ctx, ev)
		if err != nil {
			b.logger.Printf("events: warning: deliver %s: resolve event id: %v", ev.Topic, err)
		} else {
			ev.ID = id
		}
	}
	if ev.At == 0 {
		ev.At = time.Now().Unix()
	}
	b.enqueue(ev)
	return nil
}

func (b *Bus) beginEmit() bool {
	b.lifecycle.Lock()
	defer b.lifecycle.Unlock()
	if b.closed {
		return false
	}
	b.producers.Add(1)
	return true
}

func (b *Bus) enqueue(ev Event) {
	select {
	case b.queue <- ev:
	default:
		b.dropped.Add(1)
		b.logger.Printf("events: warning: delivery queue full (%d), dropping %s (event id %d); the event is still in the registry",
			cap(b.queue), ev.Topic, ev.ID)
	}
}

// transitionLookback bounds how many rows resolveEventID walks back while
// looking for the transition that was just written. One is the normal case; the
// extra rows cover a concurrent writer that appended between the transition and
// this call.
const transitionLookback = 8

// resolveEventID finds the newest event row matching the topic and tmdb_id of
// ev. It reads only; a miss returns (0, nil) so the caller delivers with id 0.
func (b *Bus) resolveEventID(ctx context.Context, ev Event) (int64, error) {
	if b.store == nil {
		return 0, errors.New("nil registry store")
	}
	wanted, hasID := payloadTMDBID(ev.Payload)
	if !hasID {
		return 0, nil
	}
	latest, err := b.store.LatestEventID(ctx)
	if err != nil {
		return 0, err
	}
	for id := latest; id > 0 && id > latest-transitionLookback; id-- {
		rows, err := b.store.EventsSince(ctx, id-1, 1)
		if err != nil {
			return 0, err
		}
		if len(rows) == 0 || rows[0].ID != id {
			continue
		}
		topic := ""
		if rows[0].Topic != nil {
			topic = *rows[0].Topic
		}
		if topic != ev.Topic {
			continue
		}
		if found, ok := payloadTMDBID(rows[0].Payload); ok && found == wanted {
			return id, nil
		}
	}
	return 0, nil
}

// payloadTMDBID extracts tmdb_id from a transition payload: either a value that
// json.Marshal turns into an object (the engine passes a struct) or the stored
// JSON text (store.Event carries *string).
func payloadTMDBID(payload any) (int64, bool) {
	var raw []byte
	switch value := payload.(type) {
	case nil:
		return 0, false
	case string:
		raw = []byte(value)
	case *string:
		if value == nil {
			return 0, false
		}
		raw = []byte(*value)
	case []byte:
		raw = value
	default:
		encoded, err := json.Marshal(payload)
		if err != nil {
			return 0, false
		}
		raw = encoded
	}
	var decoded struct {
		TMDBID int64 `json:"tmdb_id"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return 0, false
	}
	if decoded.TMDBID == 0 {
		return 0, false
	}
	return decoded.TMDBID, true
}

// work drains the delivery queue. On Close it keeps draining until the queue
// is empty and then exits, so in-flight deliveries are not lost.
func (b *Bus) work() {
	defer b.workers.Done()
	for event := range b.queue {
		b.dispatcher.Dispatch(context.Background(), event)
	}
}

// Close stops accepting events, drains the delivery queue and waits for the
// workers to finish. Waiting is bounded by ctx: an unreachable endpoint can
// hold a worker through several retry backoffs, and shutdown must not hang
// forever. A timed-out Close leaves the workers running until their current
// deliveries finish; callers must not close the store underneath them.
func (b *Bus) Close(ctx context.Context) error {
	b.lifecycle.Lock()
	if !b.closed {
		b.closed = true
		go func() {
			b.producers.Wait()
			close(b.queue)
			b.workers.Wait()
			close(b.done)
		}()
	}
	b.lifecycle.Unlock()

	select {
	case <-b.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("close event bus: %w", ctx.Err())
	}
}

// Dropped reports how many deliveries were discarded because the queue was
// full. The events themselves are still in the registry.
func (b *Bus) Dropped() uint64 {
	return b.dropped.Load()
}

// Pending reports how many events are waiting for a delivery worker.
func (b *Bus) Pending() int {
	return len(b.queue)
}

// recordWebhookFailure appends a webhook.failed event after a delivery
// exhausted its retries. It deliberately does not enqueue that event: a
// subscriber that watches "*" and is itself broken would otherwise generate a
// failure event for every failure event, forever. The record still shows up in
// `rk events tail`, which keeps the failure visible.
func (b *Bus) recordWebhookFailure(_ context.Context, event Event, sub Subscriber, attempts int, cause error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	payload := webhookFailurePayload{
		URL:      sub.URL,
		Topic:    event.Topic,
		EventID:  event.ID,
		Attempts: attempts,
		Error:    cause.Error(),
	}
	if b.store == nil {
		// A Bus without a store only exists in delivery-only tests; the failure
		// of a subscriber must not turn into a nil-pointer panic.
		b.logger.Printf("events: warning: %s for %s: store is not configured (%v)", TopicWebhookFailed, sub.URL, cause)
		return
	}
	if err := b.store.AppendEvent(ctx, TopicWebhookFailed, payload); err != nil {
		b.logger.Printf("events: warning: record %s for %s: %v", TopicWebhookFailed, sub.URL, err)
	}
}

// webhookFailurePayload is the JSON body of the webhook.failed event.
type webhookFailurePayload struct {
	URL      string `json:"url"`
	Topic    string `json:"topic"`
	EventID  int64  `json:"event_id"`
	Attempts int    `json:"attempts"`
	Error    string `json:"error"`
}

// LatestEventID returns the largest event id in the registry, or 0 when the
// stream is empty.
func LatestEventID(ctx context.Context, st *store.Store) (int64, error) {
	if st == nil {
		return 0, errors.New("latest event id: nil store")
	}
	id, err := st.LatestEventID(ctx)
	if err != nil {
		return 0, fmt.Errorf("latest event id: %w", err)
	}
	return id, nil
}
