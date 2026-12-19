package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/events"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// recordingSink captures every delivery the engine makes.
type recordingSink struct {
	mu       sync.Mutex
	received []events.Event
	err      error
}

func (s *recordingSink) EmitDelivered(_ context.Context, ev events.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.received = append(s.received, ev)
	return s.err
}

func (s *recordingSink) all() []events.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]events.Event(nil), s.received...)
}

// payloadOf decodes the transition payload of one delivered event.
func payloadOf(t *testing.T, ev events.Event) struct {
	TMDBID int64  `json:"tmdb_id"`
	From   string `json:"from"`
	To     string `json:"to"`
} {
	t.Helper()
	out := struct {
		TMDBID int64  `json:"tmdb_id"`
		From   string `json:"from"`
		To     string `json:"to"`
	}{}
	encoded, err := json.Marshal(ev.Payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	if err := json.Unmarshal(encoded, &out); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	return out
}

// fullChainEngine wires the three capability callbacks so one title can walk
// Discovered → Matched → Sourced → Materialized → Available.
func fullChainEngine(env *testEnv, sink EventSink) *Engine {
	return env.newEngine(
		WithMatcher(MatcherFunc(func(_ context.Context, title *registry.Title) (*MatchResult, error) {
			return &MatchResult{TMDBID: title.TMDBID, Detail: "fake match"}, nil
		})),
		WithSourceFinder(SourceFinderFunc(func(_ context.Context, req SourceRequest) (*SourceResult, error) {
			alive := true
			return &SourceResult{Sources: []SourceCandidate{{
				Kind: "cms", Quality: "1080p", Locator: "stub|1", Alive: &alive,
			}}}, nil
		})),
		WithMaterializer(MaterializerFunc(func(_ context.Context, req MaterializeRequest) (*MaterializeResult, error) {
			return &MaterializeResult{Done: true, Detail: "fake materialize"}, nil
		})),
		WithEventSink(sink),
	)
}

// advanceUntilStable calls AdvanceAll until nothing moves (or a hard cap), the
// same pass loop the pipeline uses.
func advanceUntilStable(t *testing.T, engine *Engine) {
	t.Helper()
	for pass := 0; pass < 8; pass++ {
		steps, err := engine.AdvanceAll(context.Background(), 0)
		if err != nil {
			t.Fatalf("AdvanceAll: %v", err)
		}
		progress := 0
		for _, step := range steps {
			if step.Err == nil && step.To != step.From {
				progress++
			}
		}
		if progress == 0 {
			return
		}
	}
	t.Fatal("advanceUntilStable did not settle")
}

// every transition the engine performs is delivered once, with
// the real event id, the right topic and the from/to payload — and the delivery
// writes nothing itself.
func TestEngineDeliversEveryPersistedTransition(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 601, registry.StateDiscovered, "测试剧")
	sink := &recordingSink{}
	engine := fullChainEngine(env, sink)

	advanceUntilStable(t, engine)

	delivered := sink.all()
	wantTopics := []string{
		events.TopicTitleMatched,
		events.TopicTitleSourced,
		events.TopicTitleMaterialized,
		events.TopicTitleAvailable,
	}
	if len(delivered) != len(wantTopics) {
		t.Fatalf("delivered %d events (%+v), want %d", len(delivered), delivered, len(wantTopics))
	}
	for i, want := range wantTopics {
		if delivered[i].Topic != want {
			t.Errorf("delivery %d topic = %q, want %q", i, delivered[i].Topic, want)
		}
		payload := payloadOf(t, delivered[i])
		if payload.TMDBID != 601 {
			t.Errorf("delivery %d tmdb_id = %d, want 601", i, payload.TMDBID)
		}
		wantTo := []registry.State{
			registry.StateMatched, registry.StateSourced,
			registry.StateMaterialized, registry.StateAvailable,
		}[i]
		if payload.To != wantTo.String() {
			t.Errorf("delivery %d to = %q, want %q", i, payload.To, wantTo)
		}
		if delivered[i].ID <= 0 {
			t.Errorf("delivery %d id = %d, want the persisted event id", i, delivered[i].ID)
		}
	}

	// The delivered id must be the id of the row describing the same move, and
	// there must be exactly one row per move: delivery never writes.
	stored := env.events(t)
	if len(stored) != len(wantTopics) {
		t.Fatalf("stored events = %d, want %d (delivery must not append)", len(stored), len(wantTopics))
	}
	byID := make(map[int64]registry.Event, len(stored))
	for _, row := range stored {
		byID[row.ID] = row
	}
	for _, ev := range delivered {
		row, ok := byID[ev.ID]
		if !ok {
			t.Errorf("delivered id %d has no stored row", ev.ID)
			continue
		}
		if row.Topic == nil || *row.Topic != ev.Topic {
			t.Errorf("stored topic for id %d = %v, want %q", ev.ID, row.Topic, ev.Topic)
		}
	}
}

// A matcher that already performed the transition reports Transitioned, and only
// then does the engine deliver: re-advancing the same title must not announce
// title.matched twice.
func TestEngineDoesNotRedeliverAMatchersOwnTransition(t *testing.T) {
	ctx := context.Background()

	run := func(t *testing.T, transitioned bool) []events.Event {
		t.Helper()
		env := newTestEnv(t, defaultRules)
		env.seedTitle(t, 700, registry.StateDiscovered, "临时行")
		sink := &recordingSink{}
		engine := env.newEngine(
			WithMatcher(MatcherFunc(func(_ context.Context, _ *registry.Title) (*MatchResult, error) {
				// Behave like internal/match: create the canonical row as
				// Discovered, then transition it to Matched.
				env.seedTitle(t, 701, registry.StateDiscovered, "正规行")
				if err := env.st.TransitionTitle(ctx, 701, registry.StateMatched); err != nil {
					return nil, err
				}
				return &MatchResult{TMDBID: 701, Transitioned: transitioned}, nil
			})),
			WithEventSink(sink),
		)
		if _, err := engine.Advance(ctx, 700); err != nil {
			t.Fatalf("Advance: %v", err)
		}
		return sink.all()
	}

	if delivered := run(t, false); len(delivered) != 0 {
		t.Errorf("delivered %d events with Transitioned=false, want 0: %+v", len(delivered), delivered)
	}
	delivered := run(t, true)
	if len(delivered) != 1 {
		t.Fatalf("delivered %d events with Transitioned=true, want 1", len(delivered))
	}
	if delivered[0].Topic != events.TopicTitleMatched {
		t.Errorf("topic = %q, want %q", delivered[0].Topic, events.TopicTitleMatched)
	}
}

// A failing sink must never turn a successful transition into a failed step or
// roll the committed state back — but the failure must not be invisible either:
// it is recorded on the step (DeliveryError) so the round's report carries it.
func TestEngineRecordsSinkFailuresWithoutFailingTheStep(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 602, registry.StateDiscovered, "测试剧")
	sink := &recordingSink{err: errors.New("sink connection refused")}
	engine := fullChainEngine(env, sink)

	step, err := engine.Advance(context.Background(), 602)
	if err != nil {
		t.Fatalf("Advance returned an error although the transition succeeded: %v", err)
	}
	if step.Err != nil {
		t.Fatalf("step.Err = %v, want nil", step.Err)
	}
	if got := env.state(t, 602); got != registry.StateMatched {
		t.Errorf("state = %s, want Matched (the committed transition stands)", got)
	}
	if step.DeliveryError == "" {
		t.Fatal("step.DeliveryError is empty, want the sink failure to be recorded")
	}
	if !strings.Contains(step.DeliveryError, "sink connection refused") {
		t.Errorf("step.DeliveryError = %q, want it to carry the sink error", step.DeliveryError)
	}
	// The failure is reported, not retried: exactly one delivery was attempted.
	if delivered := sink.all(); len(delivered) != 1 {
		t.Errorf("deliveries = %d, want 1 (no retry after a failed delivery)", len(delivered))
	}
}

// ErrClosed is the expected shutdown error: the bus is closing by design and
// the event rows stay durable. It must not be recorded as a delivery loss —
// otherwise every closing round looks like it lost events.
func TestEngineIgnoresClosedBusDuringShutdown(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 604, registry.StateDiscovered, "测试剧")
	sink := &recordingSink{err: events.ErrClosed}
	engine := fullChainEngine(env, sink)

	step, err := engine.Advance(context.Background(), 604)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if step.DeliveryError != "" {
		t.Errorf("step.DeliveryError = %q, want empty: ErrClosed is the expected shutdown error", step.DeliveryError)
	}
	if got := env.state(t, 604); got != registry.StateMatched {
		t.Errorf("state = %s, want Matched (the committed transition stands)", got)
	}
	if delivered := sink.all(); len(delivered) != 1 {
		t.Errorf("deliveries = %d, want 1", len(delivered))
	}
}

// WithEventSink(nil) must not install a sink (and must not panic).
func TestWithEventSinkNilIsANoop(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 603, registry.StateDiscovered, "测试剧")
	engine := env.newEngine(WithEventSink(nil),
		WithMatcher(MatcherFunc(func(_ context.Context, title *registry.Title) (*MatchResult, error) {
			return &MatchResult{TMDBID: title.TMDBID}, nil
		})))
	if _, err := engine.Advance(context.Background(), 603); err != nil {
		t.Fatalf("Advance: %v", err)
	}
}
