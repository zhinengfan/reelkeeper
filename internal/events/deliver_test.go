package events

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// deliveredBody is the webhook request body this test asserts on.
type deliveredBody struct {
	ID      int64          `json:"id"`
	Topic   string         `json:"topic"`
	Payload map[string]any `json:"payload"`
}

// recordingWebhook is a subscriber that records every POST body.
type recordingWebhook struct {
	mu     sync.Mutex
	bodies []deliveredBody
	server *httptest.Server
}

func newRecordingWebhook(t *testing.T) *recordingWebhook {
	t.Helper()
	hook := &recordingWebhook{}
	hook.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body deliveredBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode webhook body: %v", err)
		}
		hook.mu.Lock()
		hook.bodies = append(hook.bodies, body)
		hook.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(hook.server.Close)
	return hook
}

func (h *recordingWebhook) received() []deliveredBody {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]deliveredBody(nil), h.bodies...)
}

func (h *recordingWebhook) waitFor(t *testing.T, want int) []deliveredBody {
	t.Helper()
	waitFor(t, 3*time.Second, "webhook deliveries", func() bool { return len(h.received()) >= want })
	return h.received()
}

// transitionEvent is the payload shape store.TransitionTitle writes.
type transitionEvent struct {
	TMDBID int64  `json:"tmdb_id"`
	From   string `json:"from"`
	To     string `json:"to"`
}

// seedTransitionedTitle inserts one title and moves it Discovered → Matched
// through the store, which writes the transition event.
func seedTransitionedTitle(t *testing.T, st *store.Store) (tmdbID, eventID int64) {
	t.Helper()
	ctx := context.Background()
	tmdbID = 4242
	now := time.Now().Unix()
	title := &registry.Title{
		TMDBID:       tmdbID,
		MediaType:    "tv",
		State:        registry.StateDiscovered,
		DiscoveredAt: &now,
		UpdatedAt:    &now,
	}
	if err := st.CreateTitle(ctx, title); err != nil {
		t.Fatalf("CreateTitle: %v", err)
	}
	eventID, err := st.TransitionTitleWithEvent(ctx, tmdbID, registry.StateMatched)
	if err != nil {
		t.Fatalf("TransitionTitleWithEvent: %v", err)
	}
	return tmdbID, eventID
}

func countEvents(t *testing.T, st *store.Store) int {
	t.Helper()
	rows, err := st.EventsSince(context.Background(), 0, 0)
	if err != nil {
		t.Fatalf("EventsSince: %v", err)
	}
	return len(rows)
}

// Acceptance item 2 (bus half): EmitDelivered really POSTs to a subscriber.
func TestEmitDeliveredPostsToSubscriber(t *testing.T) {
	st := newTestStore(t)
	tmdbID, eventID := seedTransitionedTitle(t, st)
	hook := newRecordingWebhook(t)
	before := countEvents(t, st)

	bus := newTestBus(t, st, BusConfig{Dispatcher: DispatcherConfig{
		Subscribers: []Subscriber{{URL: hook.server.URL, Events: []string{TopicAll}}},
		RetryDelays: []time.Duration{},
	}})
	err := bus.EmitDelivered(context.Background(), Event{
		Topic:   TopicTitleMatched,
		Payload: transitionEvent{TMDBID: tmdbID, From: "Discovered", To: "Matched"},
	})
	if err != nil {
		t.Fatalf("EmitDelivered: %v", err)
	}

	received := hook.waitFor(t, 1)
	body := received[0]
	if body.Topic != TopicTitleMatched {
		t.Errorf("delivered topic = %q, want %q", body.Topic, TopicTitleMatched)
	}
	if body.ID != eventID {
		t.Errorf("delivered id = %d, want %d (resolved from the transition row)", body.ID, eventID)
	}
	if got := int64(body.Payload["tmdb_id"].(float64)); got != tmdbID {
		t.Errorf("payload tmdb_id = %d, want %d", got, tmdbID)
	}

	// Acceptance item 3: delivery never writes to the event stream.
	if after := countEvents(t, st); after != before {
		t.Errorf("event rows = %d after delivery, want %d (the bus must not write)", after, before)
	}
}

// EmitDelivered must not duplicate an event that the store already wrote: one
// transition, one row, one delivery.
func TestEmitDeliveredDoesNotDuplicateTheStoredEvent(t *testing.T) {
	st := newTestStore(t)
	_, eventID := seedTransitionedTitle(t, st)
	hook := newRecordingWebhook(t)
	bus := newTestBus(t, st, BusConfig{Dispatcher: DispatcherConfig{
		Subscribers: []Subscriber{{URL: hook.server.URL, Events: []string{TopicAll}}},
		RetryDelays: []time.Duration{},
	}})

	if err := bus.EmitDelivered(context.Background(), Event{
		ID:      eventID,
		Topic:   TopicTitleMatched,
		Payload: transitionEvent{TMDBID: 4242, From: "Discovered", To: "Matched"},
	}); err != nil {
		t.Fatalf("EmitDelivered: %v", err)
	}
	hook.waitFor(t, 1)

	if got := countEvents(t, st); got != 1 {
		t.Errorf("event rows = %d, want 1 (store wrote it, the bus only delivers)", got)
	}
}

// A bus without subscribers returns immediately and still writes nothing.
func TestEmitDeliveredWithoutSubscribersIsANoop(t *testing.T) {
	st := newTestStore(t)
	bus := newTestBus(t, st, BusConfig{})
	before := countEvents(t, st)
	if err := bus.EmitDelivered(context.Background(), Event{Topic: TopicTitleSourced, Payload: transitionEvent{TMDBID: 7}}); err != nil {
		t.Fatalf("EmitDelivered: %v", err)
	}
	if after := countEvents(t, st); after != before {
		t.Errorf("event rows = %d, want %d", after, before)
	}
	if dropped := bus.Dropped(); dropped != 0 {
		t.Errorf("dropped = %d, want 0", dropped)
	}
}

func TestEmitDeliveredRejectsEmptyTopic(t *testing.T) {
	bus := newTestBus(t, newTestStore(t), BusConfig{})
	if err := bus.EmitDelivered(context.Background(), Event{}); err == nil {
		t.Fatal("EmitDelivered with an empty topic returned nil, want an error")
	}
}

func TestEmitDeliveredAfterCloseReturnsErrClosed(t *testing.T) {
	st := newTestStore(t)
	bus := NewWithConfig(st, nil, BusConfig{Logger: quietLogger()})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := bus.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	err := bus.EmitDelivered(context.Background(), Event{Topic: TopicTitleMatched})
	if !errors.Is(err, ErrClosed) {
		t.Fatalf("EmitDelivered after Close = %v, want ErrClosed", err)
	}
}

// RecordSourceProbe is what closes the "status always says 未探测" gap: it must
// land in the stream with a parseable payload.
func TestRecordSourceProbeAppendsAProbeEvent(t *testing.T) {
	st := newTestStore(t)
	probe := SourceProbe{Site: "demoalpha", Kind: "cms", OK: false, Error: "HTTP 500"}
	if err := RecordSourceProbe(context.Background(), st, probe); err != nil {
		t.Fatalf("RecordSourceProbe: %v", err)
	}
	rows := eventsWithTopic(t, st, TopicSourceProbe)
	if len(rows) != 1 {
		t.Fatalf("source.probe rows = %d, want 1", len(rows))
	}
	if rows[0].Payload == nil {
		t.Fatal("probe payload is NULL")
	}
	var decoded SourceProbe
	if err := json.Unmarshal([]byte(*rows[0].Payload), &decoded); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if decoded.Site != "demoalpha" || decoded.OK || decoded.At == 0 {
		t.Errorf("decoded probe = %+v, want site demoalpha, ok=false, at!=0", decoded)
	}
	if err := RecordSourceProbe(context.Background(), st, SourceProbe{Site: ""}); err == nil {
		t.Error("RecordSourceProbe with an empty site returned nil, want an error")
	}
}
