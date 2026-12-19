package events

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"sync"
	"time"
)

// Subscriber is one webhook endpoint from hooks.yaml. An empty Events list means "every topic"; a list
// entry may be an exact topic or a wildcard such as "title.*".
type Subscriber struct {
	URL    string   `yaml:"url" json:"url"`
	Events []string `yaml:"events" json:"events,omitempty"`
}

// Matches reports whether this subscriber wants topic.
func (s Subscriber) Matches(topic string) bool {
	if len(s.Events) == 0 {
		return true
	}
	for _, pattern := range s.Events {
		if MatchTopic(pattern, topic) {
			return true
		}
	}
	return false
}

// Default delivery limits. They are deliberately modest: this runs on the NAS
// next to 飞牛, so a burst of events must not exhaust file descriptors or
// saturate the LAN.
const (
	// DefaultWebhookTimeout bounds one HTTP attempt. A hook that cannot answer
	// in five seconds is broken for our purposes; it will be retried.
	DefaultWebhookTimeout = 5 * time.Second
	// DefaultMaxConcurrent caps simultaneous webhook requests across the whole
	// dispatcher.
	DefaultMaxConcurrent = 4
)

// retryDelays is the backoff between attempts. Three retries after the first
// attempt, at 1s / 2s / 4s.
func retryDelays() []time.Duration {
	return []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
}

// DispatcherConfig configures a Dispatcher. Every field is optional; the zero
// value uses the defaults above.
type DispatcherConfig struct {
	// Subscribers are the endpoints to deliver to. They are read-only once the
	// dispatcher is built.
	Subscribers []Subscriber

	// Client is the HTTP client. When nil a client with Timeout set is built;
	// every attempt is additionally bounded by Timeout through the request
	// context.
	Client *http.Client

	// Timeout bounds one HTTP attempt. Default: DefaultWebhookTimeout (5s).
	Timeout time.Duration

	// MaxConcurrent caps simultaneous HTTP requests. Default 4.
	MaxConcurrent int

	// RetryDelays is the wait before each retry. A nil slice uses 1s/2s/4s; a
	// non-nil empty slice disables retries (used by tests).
	RetryDelays []time.Duration

	// Logger receives warnings. Default: log.Default().
	Logger *log.Logger

	// OnFailure is called exactly once per event/subscriber that exhausted its
	// retries. Bus uses it to append a webhook.failed event.
	OnFailure func(ctx context.Context, event Event, sub Subscriber, attempts int, err error)
}

// Dispatcher delivers events to the matching subscribers, with retries and a
// global concurrency limit. Dispatch is synchronous: it returns after every
// matching subscriber has succeeded or exhausted its retries. The Bus calls it
// from its worker pool, which is what keeps Emit non-blocking.
type Dispatcher struct {
	cfg     DispatcherConfig
	client  *http.Client
	timeout time.Duration
	retries []time.Duration
	sem     chan struct{}
	logger  *log.Logger
}

// NewDispatcher builds a Dispatcher and fills in defaults.
func NewDispatcher(cfg DispatcherConfig) *Dispatcher {
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultWebhookTimeout
	}
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = DefaultMaxConcurrent
	}
	if cfg.RetryDelays == nil {
		cfg.RetryDelays = retryDelays()
	}
	if cfg.Logger == nil {
		cfg.Logger = log.Default()
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: cfg.Timeout}
	}
	return &Dispatcher{
		cfg:     cfg,
		client:  cfg.Client,
		timeout: cfg.Timeout,
		retries: append([]time.Duration(nil), cfg.RetryDelays...),
		sem:     make(chan struct{}, cfg.MaxConcurrent),
		logger:  cfg.Logger,
	}
}

// Subscribers returns a copy of the configured subscriptions.
func (d *Dispatcher) Subscribers() []Subscriber {
	out := make([]Subscriber, len(d.cfg.Subscribers))
	for i, sub := range d.cfg.Subscribers {
		sub.Events = slices.Clone(sub.Events)
		out[i] = sub
	}
	return out
}

// HasSubscribers reports whether any subscriptions are configured.
func (d *Dispatcher) HasSubscribers() bool {
	return len(d.cfg.Subscribers) > 0
}

func (d *Dispatcher) matches(topic string) bool {
	for _, sub := range d.cfg.Subscribers {
		if sub.Matches(topic) {
			return true
		}
	}
	return false
}

// Dispatch delivers event to every matching subscriber and waits for the
// deliveries to finish. Subscribers are served concurrently; the number of
// in-flight HTTP requests is capped by MaxConcurrent.
func (d *Dispatcher) Dispatch(ctx context.Context, event Event) {
	var matched []Subscriber
	for _, sub := range d.cfg.Subscribers {
		if sub.Matches(event.Topic) {
			matched = append(matched, sub)
		}
	}
	if len(matched) == 0 {
		return
	}

	body, err := json.Marshal(event)
	if err != nil {
		// Emit already persisted the event, so a payload that cannot be sent
		// must not panic the worker. Record it as a failure instead.
		for _, sub := range matched {
			d.failed(ctx, event, sub, 0, fmt.Errorf("marshal event: %w", err))
		}
		return
	}

	var wg sync.WaitGroup
	for _, sub := range matched {
		wg.Add(1)
		go func(sub Subscriber) {
			defer wg.Done()
			d.deliver(ctx, event, sub, body)
		}(sub)
	}
	wg.Wait()
}

// deliver runs one delivery with the retry schedule.
func (d *Dispatcher) deliver(ctx context.Context, event Event, sub Subscriber, body []byte) {
	var lastErr error
	for attempt := 1; ; attempt++ {
		if err := d.post(ctx, sub, event.Topic, body); err == nil {
			return
		} else {
			lastErr = err
		}

		if ctx.Err() != nil {
			return
		}
		if attempt > len(d.retries) {
			d.failed(ctx, event, sub, attempt, lastErr)
			return
		}
		if !sleepContext(ctx, d.retries[attempt-1]) {
			// The caller gave up (process shutdown or a test deadline). Do not
			// pretend the delivery failed on the wire; just stop.
			return
		}
	}
}

// failed reports a delivery that will not be retried. The log line carries the
// event id, topic and subscriber: without them the warning cannot be traced
// back to one event in the stream.
func (d *Dispatcher) failed(ctx context.Context, event Event, sub Subscriber, attempts int, err error) {
	d.logger.Printf("events: webhook delivery failed: event_id=%d topic=%s sub=%s attempts=%d: %v",
		event.ID, event.Topic, sub.URL, attempts, err)
	if d.cfg.OnFailure != nil {
		d.cfg.OnFailure(ctx, event, sub, attempts, err)
	}
}

// post performs one HTTP attempt. It acquires a concurrency slot for the whole
// request, including the response read, so the cap really is "requests on the
// wire" rather than "goroutines started".
func (d *Dispatcher) post(ctx context.Context, sub Subscriber, topic string, body []byte) error {
	select {
	case d.sem <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("wait for delivery slot: %w", ctx.Err())
	}
	defer func() { <-d.sem }()

	attemptCtx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, sub.URL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build webhook request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-ReelKeeper-Event", topic)
	req.Header.Set("User-Agent", "rk-events")

	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("post %s: %w", sub.URL, err)
	}
	defer resp.Body.Close()
	// Drain a little so a keep-alive connection can be reused; never read an
	// unbounded error page from a broken endpoint.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("post %s: unexpected status %s", sub.URL, resp.Status)
	}
	return nil
}

// sleepContext waits for d or until ctx is done. It reports whether the full
// delay elapsed.
func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
