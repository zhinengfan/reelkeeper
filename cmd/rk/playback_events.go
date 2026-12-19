package main

// Playback event wiring for `rk serve`. Playback failures and CMS endpoint
// observations share the lifecycle's event stream and webhook subscribers, but
// the player's response must not wait for either: the request path only enqueues
// into events.AsyncSink (bounded); a background worker lazily opens the registry,
// builds events.Bus from hooks.yaml, appends and delivers — so a locked SQLite
// or a dead webhook never delays a 502 by tens of seconds. Degradation stays
// observable and local: a full queue drops the event and logs the drop; an
// unloadable hooks.yaml falls back to a plain SQLite append (rows stay
// traceable), reported once at startup; a missing registry only fails the
// background append — nothing creates a database, and /seg.ts never reads it.

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/events"
	"github.com/zhinengfan/reelkeeper/internal/play"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// playbackPersister is the durable side of the playback event path. The real
// implementation opens the registry lazily and reuses events.Bus; tests inject a
// blocking/failing implementation to prove the request path does not wait.
type playbackPersister interface {
	AppendEvent(ctx context.Context, topic string, payload any) error
	Close()
}

// playbackEvents is the play.EventSink handed to internal/play. AppendEvent is
// the AsyncSink's enqueue, so play's synchronous call never touches SQLite or a
// webhook.
type playbackEvents struct {
	*events.AsyncSink
	persister playbackPersister
	logger    *log.Logger
	// queue turns play.failed events into scoped decision_queue items and closes
	// them when playback recovers. nil = no queue integration (tests).
	queue *playbackQueue
}

// newPlaybackEvents builds the production sink for rk serve.
func newPlaybackEvents(registry *playbackRegistry, hooksPath string, logger *log.Logger) *playbackEvents {
	if logger == nil {
		logger = log.Default()
	}
	persister := newPlaybackPersister(registry, hooksPath, logger)
	return newPlaybackEventsWithPersister(persister, logger)
}

// newPlaybackEventsWithPersister is the seam used by tests: the async submission
// boundary and its EventSink contract are the same as production.
func newPlaybackEventsWithPersister(persister playbackPersister, logger *log.Logger) *playbackEvents {
	if logger == nil {
		logger = log.Default()
	}
	queue := (*playbackQueue)(nil)
	if provider, ok := persister.(interface{ PlaybackQueue() *playbackQueue }); ok {
		queue = provider.PlaybackQueue()
	}
	return &playbackEvents{
		AsyncSink: events.NewAsyncSink(persister.AppendEvent, events.AsyncConfig{Logger: logger}),
		persister: persister,
		logger:    logger,
		queue:     queue,
	}
}

// PlaybackSucceeded implements play.SelectionSink for the playback failure todo
// queue. The
// convergence (resolving pending queue items for this title/site) is a database
// write, so it goes through the same bounded worker as the events: a successful
// playlist response must not wait for SQLite.
func (p *playbackEvents) PlaybackSucceeded(record play.SelectionRecord) {
	if p == nil || p.queue == nil || p.AsyncSink == nil {
		return
	}
	p.AsyncSink.Submit(func(ctx context.Context) error {
		p.queue.recordSelection(ctx, record)
		return nil
	})
}

// StartHealthObserver installs the CMS transition hook and returns an idempotent
// unsubscribe. Observations go through the same bounded queue as play.failed.
func (p *playbackEvents) StartHealthObserver() (stop func()) {
	previous := cms.SetHealthObserver(p.observe)
	var once sync.Once
	return func() {
		once.Do(func() { cms.SetHealthObserver(previous) })
	}
}

// observe converts one CMS observation into the event payload and enqueues it.
// It runs on the playback/automation goroutine and must stay non-blocking.
func (p *playbackEvents) observe(obs cms.EndpointObservation) {
	payload := events.EndpointObservation{
		Site:                         obs.Site,
		Endpoint:                     obs.Token,
		SharedID:                     obs.SharedID,
		OK:                           obs.OK,
		Cooling:                      obs.Cooling,
		CoolingUntil:                 unixOrZero(obs.CoolingUntil),
		Failures:                     obs.Failures,
		Stage:                        string(obs.Stage),
		Purpose:                      string(obs.Purpose),
		Action:                       string(obs.Action),
		CooldownScope:                obs.CooldownScope,
		NextProbeAt:                  unixOrZero(obs.NextProbeAt),
		SoftProbeAt:                  unixOrZero(obs.SoftProbeAt),
		QueryProbeAt:                 unixOrZero(obs.QueryProbeAt),
		Egress:                       obs.Egress,
		EntryEgress:                  obs.EntryEgress,
		EgressProbeAt:                unixOrZero(obs.EgressProbeAt),
		BackgroundEgressProbeAt:      unixOrZero(obs.BackgroundEgressProbeAt),
		EntryEgressProbeAt:           unixPointer(obs.EntryEgressProbeAt),
		EntryBackgroundEgressProbeAt: unixPointer(obs.EntryBackgroundEgressProbeAt),
		Kind:                         string(obs.Kind),
		Error:                        obs.Error,
		Revoked:                      obs.IDSpaceRevoked,
		At:                           observationUnix(obs),
		ObservationOrder:             obs.ObservationOrder,
	}
	if err := p.AppendEvent(context.Background(), events.TopicSourceEndpoint, payload); err != nil {
		// The enqueue boundary itself failed (no sink wired / no emitter): the
		// observation is lost, so say so — the request path stays unaffected.
		p.logger.Printf("warn: rk serve: cannot queue endpoint observation (site=%s endpoint=%s): %v",
			payload.Site, payload.Endpoint, err)
	}
}

// WebhookSubscribers reports how many hook subscriptions were loaded.
func (p *playbackEvents) WebhookSubscribers() int {
	if p == nil {
		return 0
	}
	if persister, ok := p.persister.(interface{ WebhookSubscribers() int }); ok {
		return persister.WebhookSubscribers()
	}
	return 0
}

// HookError reports a hooks.yaml load failure (nil when absent or valid).
func (p *playbackEvents) HookError() error {
	if p == nil {
		return nil
	}
	if persister, ok := p.persister.(interface{ HookError() error }); ok {
		return persister.HookError()
	}
	return nil
}

// Close drains the bounded queue (with a timeout) and then closes the delivery
// bus. It never waits per event; a worker stuck in SQLite is left to the
// process, and the loss is logged by AsyncSink.Close.
func (p *playbackEvents) Close() {
	if p == nil {
		return
	}
	if p.AsyncSink != nil {
		p.AsyncSink.Close()
	}
	if p.persister != nil {
		p.persister.Close()
	}
}

// playbackPersisterImpl is the production durable side: lazy registry + optional
// events.Bus built from hooks.yaml.
type playbackPersisterImpl struct {
	registry  *playbackRegistry
	hooksPath string
	logger    *log.Logger
	// queue is the scoped decision_queue integration; nil keeps the event-only
	// behaviour (tests, or a build without a registry handle).
	queue *playbackQueue

	hooksErr    error
	subscribers int

	mu     sync.Mutex
	bus    *events.Bus
	busErr error
	closed bool
}

// newPlaybackPersister loads hooks.yaml (if present) and returns the persist
// function. Loading only parses the file; no database is opened here.
func newPlaybackPersister(registry *playbackRegistry, hooksPath string, logger *log.Logger) *playbackPersisterImpl {
	if logger == nil {
		logger = log.Default()
	}
	p := &playbackPersisterImpl{
		registry:  registry,
		hooksPath: hooksPath,
		logger:    logger,
		queue:     newPlaybackQueue(registry, logger),
	}
	if _, err := os.Stat(hooksPath); err != nil {
		return p
	}
	subs, err := events.LoadSubscribers(hooksPath)
	if err != nil {
		p.hooksErr = err
		logger.Printf("warn: rk serve: cannot load hooks.yaml, recording playback events without webhook delivery: %v", err)
		return p
	}
	p.subscribers = len(subs)
	return p
}

func (p *playbackPersisterImpl) WebhookSubscribers() int { return p.subscribers }
func (p *playbackPersisterImpl) HookError() error        { return p.hooksErr }

// PlaybackQueue exposes the scoped queue integration to the sink wrapper.
func (p *playbackPersisterImpl) PlaybackQueue() *playbackQueue { return p.queue }

// AppendEvent opens the registry lazily; when a webhook is configured the event
// is appended and delivered by the bus, else it is appended directly.
//
// A play.failed event additionally creates at most one pending decision_queue
// item for its scope. The push is best-effort and reported: losing the
// queue item must never lose the event row.
func (p *playbackPersisterImpl) AppendEvent(ctx context.Context, topic string, payload any) error {
	if p == nil || p.registry == nil {
		return errors.New("playback events: no registry handle")
	}
	st, err := p.registry.open(ctx)
	if err != nil {
		return err
	}
	if topic == events.TopicPlayFailed && p.queue != nil {
		// The event row is the durable fact; the queue item is the operator's
		// to-do. A queue write that fails must not cost the event.
		p.queue.recordFailure(ctx, payload)
	}
	bus := p.busFor(st)
	if bus == nil {
		return st.AppendEvent(ctx, topic, payload)
	}
	return bus.Emit(ctx, topic, payload)
}

// busFor returns the delivery bus, creating it on first use. A nil return means
// "no webhook subscribers"; a creation failure is logged once and remembered.
func (p *playbackPersisterImpl) busFor(st *store.Store) *events.Bus {
	if st == nil || p.subscribers == 0 || p.hooksErr != nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.bus != nil || p.busErr != nil || p.closed {
		return p.bus
	}
	bus, err := events.NewFromHooksFile(st, p.hooksPath, events.BusConfig{Logger: p.logger})
	if err != nil {
		p.busErr = err
		p.logger.Printf("warn: rk serve: playback webhooks unavailable (hooks.yaml): %v", err)
		return nil
	}
	p.bus = bus
	return bus
}

// Close drains and closes the delivery bus. It is safe when no bus was built.
func (p *playbackPersisterImpl) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	bus := p.bus
	p.bus = nil
	p.closed = true
	p.mu.Unlock()
	if bus == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := bus.Close(ctx); err != nil {
		p.logger.Printf("warn: rk serve: close playback event bus: %v", err)
	}
}

// observationUnix picks the time the health recorded; a zero state (tests) falls
// back to now rather than writing 1970 into the stream.
func observationUnix(obs cms.EndpointObservation) int64 {
	if !obs.ObservedAt.IsZero() {
		return obs.ObservedAt.Unix()
	}
	return time.Now().Unix()
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func unixPointer(t time.Time) *int64 {
	value := unixOrZero(t)
	return &value
}

// playbackHooksPath resolves hooks.yaml next to sources.yaml, the same file the
// automation bus uses.
func playbackHooksPath(dataDir string) string {
	return filepath.Join(dataDir, rules.HooksFile)
}
