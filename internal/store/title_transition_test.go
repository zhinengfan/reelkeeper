package store_test

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// TransitionTitleWithEvent must report the id of the event row it wrote, and the
// row must be the one describing this move (the caller relies on it to put a
// real id into the webhook body).
func TestTransitionTitleWithEventReturnsTheEventID(t *testing.T) {
	s, ctx := newStore(t)
	title := &registry.Title{TMDBID: 501, MediaType: "tv", State: registry.StateDiscovered}
	if err := s.CreateTitle(ctx, title); err != nil {
		t.Fatalf("CreateTitle: %v", err)
	}

	eventID, err := s.TransitionTitleWithEvent(ctx, 501, registry.StateMatched)
	if err != nil {
		t.Fatalf("TransitionTitleWithEvent: %v", err)
	}
	if eventID <= 0 {
		t.Fatalf("event id = %d, want > 0", eventID)
	}

	latest, err := s.LatestEventID(ctx)
	if err != nil {
		t.Fatalf("LatestEventID: %v", err)
	}
	if latest != eventID {
		t.Errorf("LatestEventID = %d, want %d", latest, eventID)
	}

	rows, err := s.EventsSince(ctx, eventID-1, 1)
	if err != nil {
		t.Fatalf("EventsSince: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != eventID {
		t.Fatalf("rows = %+v, want exactly id %d", rows, eventID)
	}
	if rows[0].Topic == nil || *rows[0].Topic != "title.matched" {
		t.Fatalf("topic = %v, want title.matched", rows[0].Topic)
	}
	var payload struct {
		TMDBID int64  `json:"tmdb_id"`
		From   string `json:"from"`
		To     string `json:"to"`
	}
	if rows[0].Payload == nil {
		t.Fatal("payload is NULL")
	}
	if err := json.Unmarshal([]byte(*rows[0].Payload), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if payload.TMDBID != 501 || payload.From != "Discovered" || payload.To != "Matched" {
		t.Errorf("payload = %+v, want 501 Discovered→Matched", payload)
	}
}

// The plain TransitionTitle keeps working and still writes exactly one event.
func TestTransitionTitleStillWritesOneEvent(t *testing.T) {
	s, ctx := newStore(t)
	title := &registry.Title{TMDBID: 502, MediaType: "tv", State: registry.StateDiscovered}
	if err := s.CreateTitle(ctx, title); err != nil {
		t.Fatalf("CreateTitle: %v", err)
	}
	if err := s.TransitionTitle(ctx, 502, registry.StateMatched); err != nil {
		t.Fatalf("TransitionTitle: %v", err)
	}
	rows, err := s.EventsSince(ctx, 0, 0)
	if err != nil {
		t.Fatalf("EventsSince: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("events = %d, want 1", len(rows))
	}
}

// LatestEventID on an empty stream is 0, not an error.
func TestLatestEventIDOnEmptyStream(t *testing.T) {
	s, ctx := newStore(t)
	id, err := s.LatestEventID(ctx)
	if err != nil {
		t.Fatalf("LatestEventID: %v", err)
	}
	if id != 0 {
		t.Errorf("LatestEventID = %d, want 0", id)
	}
}

// An illegal edge must not append an event, so the reported id stays invalid
// instead of pointing at somebody else's row.
func TestTransitionTitleWithEventRejectsIllegalEdge(t *testing.T) {
	s, ctx := newStore(t)
	title := &registry.Title{TMDBID: 503, MediaType: "tv", State: registry.StateDiscovered}
	if err := s.CreateTitle(ctx, title); err != nil {
		t.Fatalf("CreateTitle: %v", err)
	}
	eventID, err := s.TransitionTitleWithEvent(ctx, 503, registry.StateAvailable)
	if err == nil {
		t.Fatal("illegal transition returned nil error")
	}
	if eventID != 0 {
		t.Errorf("event id = %d, want 0 for a rejected transition", eventID)
	}
	if _, err := s.LatestEventID(ctx); err != nil {
		t.Fatalf("LatestEventID: %v", err)
	}
	rows, listErr := s.EventsSince(ctx, 0, 0)
	if listErr != nil {
		t.Fatalf("EventsSince: %v", listErr)
	}
	if len(rows) != 0 {
		t.Errorf("events = %d, want 0", len(rows))
	}
	if !errors.Is(err, store.ErrInvalidTransition) {
		t.Errorf("error = %v, want store.ErrInvalidTransition", err)
	}
}
