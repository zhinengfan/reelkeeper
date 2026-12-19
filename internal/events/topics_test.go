package events

import (
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestTitleTopicCoversEveryLifecycleState(t *testing.T) {
	cases := map[registry.State]string{
		registry.StateDiscovered:   "title.discovered",
		registry.StateMatched:      "title.matched",
		registry.StateSourced:      "title.sourced",
		registry.StateMaterialized: "title.materialized",
		registry.StateAvailable:    "title.available",
		registry.StateWatching:     "title.watching",
		registry.StateFinished:     "title.finished",
		registry.StateDropped:      "title.dropped",
		registry.StateStale:        "title.stale",
		registry.StatePruned:       "title.pruned",
		registry.StateFailed:       "title.failed",
	}
	if len(cases) != len(registry.LifecycleStates()) {
		t.Fatal("update lifecycle topic fixtures")
	}
	for _, state := range registry.LifecycleStates() {
		want := cases[state]
		if got := state.TitleTopic(); got != want {
			t.Errorf("TitleTopic(%s) = %q, want %q", state, got, want)
		}
	}
}

func TestMatchTopic(t *testing.T) {
	cases := []struct {
		pattern string
		topic   string
		want    bool
	}{
		{"*", "title.available", true},
		{"*", "episode.materialized", true},
		{"*", "webhook.failed", true},
		{"", "title.available", true}, // Empty filter = all.
		{"title.*", "title.available", true},
		{"title.*", "title.matched", true},
		{"title.*", "episode.materialized", false},
		{"title.*", "subtitle.available", false},
		{"title.*", "title", false},
		{"episode.*", "episode.materialized", true},
		{"episode.*", "title.available", false},
		{"source.*", "source.endpoint", true},
		{"source.*", "source.probe", true},
		{"source.*", "title.sourced", false},
		{"title.available", "title.available", true},
		{"title.available", "title.matched", false},
		// Only a trailing ".*" is a wildcard; mid-pattern stars are literal.
		{"title.*.x", "title.available.x", false},
	}
	for _, tc := range cases {
		if got := MatchTopic(tc.pattern, tc.topic); got != tc.want {
			t.Errorf("MatchTopic(%q, %q) = %v, want %v", tc.pattern, tc.topic, got, tc.want)
		}
	}
}

func TestSubscriberMatches(t *testing.T) {
	cases := []struct {
		name string
		sub  Subscriber
		want map[string]bool
	}{
		{
			name: "empty events means all",
			sub:  Subscriber{URL: "http://example/hook"},
			want: map[string]bool{"title.available": true, "episode.materialized": true},
		},
		{
			name: "title wildcard",
			sub:  Subscriber{URL: "http://example/hook", Events: []string{"title.*"}},
			want: map[string]bool{"title.available": true, "episode.materialized": false},
		},
		{
			name: "star and exact mixed",
			sub:  Subscriber{URL: "http://example/hook", Events: []string{"episode.materialized", "*"}},
			want: map[string]bool{"title.available": true, "episode.materialized": true},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for topic, want := range tc.want {
				if got := tc.sub.Matches(topic); got != want {
					t.Errorf("Matches(%q) = %v, want %v", topic, got, want)
				}
			}
		})
	}
}
