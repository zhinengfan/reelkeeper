package play

// The playback response must not depend on event persistence.
//
// The serve wiring hands internal/play an events.AsyncSink: AppendEvent only
// enqueues. This test uses the same EventSink interface with a deliberately
// blocked emit (the "blocked store" simulation) and proves the stable
// /hls?tmdb= entry answers immediately,
// while the events still arrive once the store is released.

import (
	"context"
	"io"
	"log"
	"net/http"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/events"
)

func TestPlaybackResponsesDoNotWaitForEventPersistence(t *testing.T) {
	release := make(chan struct{})
	delivered := make(chan string, 4)
	released := false
	sink := events.NewAsyncSink(func(_ context.Context, topic string, _ any) error {
		<-release
		delivered <- topic
		return nil
	}, events.AsyncConfig{Logger: log.New(io.Discard, "", 0)})
	defer func() {
		if !released {
			close(release)
		}
		sink.Close()
	}()

	// Stable entry: a failing site search becomes a prompt 502.
	broken := &fakeSite{key: "broken", searchStatus: http.StatusForbidden}
	fixture := newStableFixture(t, defaultPlaybackRules(), map[int64]WorkRef{100: work(100)})
	fixture.sites.addSite(t, broken)
	fixture.server.Sites = fixture.sites.siteList()
	fixture.server.Events = sink

	started := time.Now()
	rec := fixture.get(t, "tmdb=100&type=tv&season=1&ep=1")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("stable status = %d, want 502: %s", rec.Code, rec.Body.String())
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Errorf("stable failure took %s while the event store was blocked", elapsed)
	}

	// Nothing was delivered yet: the emit is still blocked.
	select {
	case topic := <-delivered:
		t.Fatalf("event %q was delivered before the store was released", topic)
	default:
	}

	// Release the store: the failure must still reach it.
	close(release)
	released = true
	for i := 0; i < 1; i++ {
		select {
		case topic := <-delivered:
			if topic != events.TopicPlayFailed {
				t.Errorf("delivered topic = %q, want %q", topic, events.TopicPlayFailed)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("only %d of 1 events arrived after releasing the store", i)
		}
	}
}
