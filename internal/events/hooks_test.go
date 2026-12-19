package events

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/config"
)

func TestSubscribersFromHooks(t *testing.T) {
	hooks := &config.Hooks{
		Subscriptions: config.HookSet{
			OnAvailable: []config.HookSubscription{
				{URL: "http://webhook-2.example/hook", Events: []string{TopicTitleAvailable, TopicEpisodeMaterialized}},
				{URL: "http://legacy-host-15.example/hook", Events: []string{"*"}},
			},
			OnWatching: []config.HookSubscription{
				{URL: "http://webhook-1.example/hook", Events: []string{TopicUserWatching}},
				// The same endpoint and filter under two groups must not double-deliver.
				{URL: "http://legacy-host-15.example/hook", Events: []string{"*"}},
			},
		},
	}

	subs := SubscribersFromHooks(hooks)
	if len(subs) != 3 {
		t.Fatalf("subscribers = %d (%+v), want 3", len(subs), subs)
	}
	if subs[0].URL != "http://webhook-2.example/hook" || len(subs[0].Events) != 2 {
		t.Errorf("subs[0] = %+v", subs[0])
	}
	if subs[1].URL != "http://legacy-host-15.example/hook" || len(subs[1].Events) != 1 || subs[1].Events[0] != "*" {
		t.Errorf("subs[1] = %+v", subs[1])
	}
	if subs[2].URL != "http://webhook-1.example/hook" || subs[2].Events[0] != TopicUserWatching {
		t.Errorf("subs[2] = %+v", subs[2])
	}
	if got := SubscribersFromHooks(nil); len(got) != 0 {
		t.Errorf("SubscribersFromHooks(nil) = %+v, want empty", got)
	}
}

func TestLoadSubscribersSupportsOnAnyAndEnvExpansion(t *testing.T) {
	t.Setenv("HOOK_HOST", "http://webhook-1.example")
	path := filepath.Join(t.TempDir(), "hooks.yaml")
	body := `
hooks:
  on_available:
    - url: http://webhook-2.example/hook
      events: [title.available, episode.materialized]
  on_watching:
    - url: ${HOOK_HOST}/hook
      events: [user.watching]
  on_any:
    - url: http://webhook-3.example/hook
      events: ["*"]
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write hooks.yaml: %v", err)
	}

	subs, err := LoadSubscribers(path)
	if err != nil {
		t.Fatalf("LoadSubscribers: %v", err)
	}
	if len(subs) != 3 {
		t.Fatalf("subscribers = %d (%+v), want 3", len(subs), subs)
	}
	// Groups are sorted, so on_any comes first.
	if subs[0].URL != "http://webhook-3.example/hook" || subs[0].Events[0] != "*" {
		t.Errorf("on_any subscriber = %+v", subs[0])
	}
	foundExpanded := false
	for _, sub := range subs {
		if sub.URL == "http://webhook-1.example/hook" {
			foundExpanded = true
		}
	}
	if !foundExpanded {
		t.Errorf("${HOOK_HOST} was not expanded: %+v", subs)
	}
}

func TestLoadSubscribersRejectsInvalidEntries(t *testing.T) {
	cases := map[string]string{
		"missing url": `
hooks:
  on_any:
    - events: ["*"]
`,
		"relative url": `
hooks:
  on_any:
    - url: webhook-2.example/hook
      events: ["*"]
`,
		"empty topic pattern": `
hooks:
  on_any:
    - url: http://webhook-2.example/hook
      events: [""]
`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hooks.yaml")
			if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
				t.Fatalf("write hooks.yaml: %v", err)
			}
			_, err := LoadSubscribers(path)
			if err == nil {
				t.Fatal("LoadSubscribers accepted an invalid document")
			}
			if !strings.Contains(err.Error(), "hooks") {
				t.Errorf("error %q should name the hooks file", err)
			}
		})
	}
}
