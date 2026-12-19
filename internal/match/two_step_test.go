package match

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// transitionPayload is what store.TransitionTitle writes for one move.
type transitionPayload struct {
	TMDBID int64  `json:"tmdb_id"`
	From   string `json:"from"`
	To     string `json:"to"`
}

// storedTransitions returns the title.* transitions in the stream, oldest first.
func storedTransitions(t *testing.T, pipe *pipeline) []struct {
	Topic   string
	Payload transitionPayload
} {
	t.Helper()
	rows, err := pipe.store.EventsSince(context.Background(), 0, 0)
	if err != nil {
		t.Fatalf("EventsSince: %v", err)
	}
	out := make([]struct {
		Topic   string
		Payload transitionPayload
	}, 0, len(rows))
	for _, row := range rows {
		if row.Topic == nil {
			continue
		}
		var payload transitionPayload
		if row.Payload != nil {
			if err := json.Unmarshal([]byte(*row.Payload), &payload); err != nil {
				t.Fatalf("decode payload %q: %v", *row.Payload, err)
			}
		}
		out = append(out, struct {
			Topic   string
			Payload transitionPayload
		}{Topic: *row.Topic, Payload: payload})
	}
	return out
}

// A newly matched title must be inserted as Discovered
// and then transitioned, so `rk events tail` sees title.matched and the event
// carries from=Discovered to=Matched. Inserting it directly as Matched is the
// bug that produced "titles:21 events:0".
func TestMatchRunCreatesTitleThroughTheTwoStepPath(t *testing.T) {
	pipe := newPipeline(t,
		"corrections:\n  - pattern: \"^黑暗荣耀$\"\n    tmdb_id: 128011\n    media_type: tv\n",
		`{"results":[]}`)

	outcome, err := pipe.matcher.Run(context.Background(), "黑暗荣耀", 2022)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !outcome.Transitioned {
		t.Errorf("outcome.Transitioned = false, want true (a new row was created and matched)")
	}

	title, err := pipe.store.GetTitle(context.Background(), 128011)
	if err != nil {
		t.Fatalf("GetTitle: %v", err)
	}
	if title.State != registry.StateMatched {
		t.Errorf("state = %s, want Matched", title.State)
	}

	transitions := storedTransitions(t, pipe)
	if len(transitions) != 1 {
		t.Fatalf("transitions = %d (%+v), want exactly 1", len(transitions), transitions)
	}
	move := transitions[0]
	if move.Topic != "title.matched" {
		t.Errorf("topic = %q, want title.matched", move.Topic)
	}
	if move.Payload.TMDBID != 128011 {
		t.Errorf("payload tmdb_id = %d, want 128011", move.Payload.TMDBID)
	}
	if move.Payload.From != "Discovered" || move.Payload.To != "Matched" {
		t.Errorf("payload = %s→%s, want Discovered→Matched", move.Payload.From, move.Payload.To)
	}
}

// A title that already exists in Matched must not produce a second event or a
// second delivery when the same raw title is matched again (the alias table
// makes that a zero-network path).
func TestMatchRunDoesNotReEmitForAnAlreadyMatchedTitle(t *testing.T) {
	pipe := newPipeline(t,
		"corrections:\n  - pattern: \"^信号$\"\n    tmdb_id: 65432\n    media_type: tv\n",
		`{"results":[]}`)
	ctx := context.Background()

	first, err := pipe.matcher.Run(ctx, "信号", 2016)
	if err != nil {
		t.Fatalf("first Run: %v", err)
	}
	if !first.Transitioned {
		t.Fatalf("first Run Transitioned = false, want true")
	}
	second, err := pipe.matcher.Run(ctx, "信号", 2016)
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if second.Transitioned {
		t.Errorf("second Run Transitioned = true, want false")
	}
	if transitions := storedTransitions(t, pipe); len(transitions) != 1 {
		t.Errorf("transitions = %d, want 1", len(transitions))
	}
}

// Confirm goes through the same path: a brand new row from decision_queue is
// Discovered first, then Matched.
func TestMatchConfirmCreatesTitleThroughTheTwoStepPath(t *testing.T) {
	pipe := newPipeline(t, emptyCorrections, `{"results":[]}`)
	ctx := context.Background()

	queueID, err := pipe.store.PushDecision(ctx, KindNoMatch, QueuePayload{
		RawTitle: "黑暗荣耀", Year: 2022, MediaType: "tv",
	})
	if err != nil {
		t.Fatalf("PushDecision: %v", err)
	}
	outcome, err := pipe.matcher.Confirm(ctx, ConfirmOptions{QueueID: queueID, TMDBID: 128011})
	if err != nil {
		t.Fatalf("Confirm: %v", err)
	}
	if !outcome.TitleCreated {
		t.Errorf("TitleCreated = false, want true")
	}
	if outcome.TitleState != registry.StateMatched.String() {
		t.Errorf("TitleState = %q, want Matched", outcome.TitleState)
	}
	transitions := storedTransitions(t, pipe)
	if len(transitions) != 1 || transitions[0].Topic != "title.matched" {
		t.Fatalf("transitions = %+v, want one title.matched", transitions)
	}
	if transitions[0].Payload.From != "Discovered" {
		t.Errorf("from = %q, want Discovered", transitions[0].Payload.From)
	}
}
