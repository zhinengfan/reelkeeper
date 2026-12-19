package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/store"
)

func newTailStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func seedTailEvents(t *testing.T, st *store.Store) {
	t.Helper()
	for _, item := range []struct {
		topic   string
		payload any
	}{
		{"title.available", map[string]any{"tmdb_id": 85552}},
		{"episode.materialized", map[string]any{"episode": 1}},
		{"title.matched", map[string]any{"tmdb_id": 85552}},
	} {
		if err := st.AppendEvent(context.Background(), item.topic, item.payload); err != nil {
			t.Fatalf("AppendEvent(%s): %v", item.topic, err)
		}
	}
}

// runTailFor runs tailEvents for d and returns what it wrote.
func runTailFor(t *testing.T, st *store.Store, opts tailOptions, d time.Duration) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var buf bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- tailEvents(ctx, st, &buf, opts) }()

	time.Sleep(d)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("tailEvents: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("tailEvents did not return after cancellation")
	}
	return buf.String()
}

func TestTailEventsNDJSONFromStart(t *testing.T) {
	st := newTailStore(t)
	seedTailEvents(t, st)

	out := runTailFor(t, st, tailOptions{since: 0, topic: "*", json: true, poll: 10 * time.Millisecond}, 200*time.Millisecond)
	lines := nonEmptyLines(out)
	if len(lines) != 3 {
		t.Fatalf("lines = %d (%q), want 3", len(lines), out)
	}

	var first eventLine
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("line 1 is not JSON: %v (%s)", err, lines[0])
	}
	if first.ID != 1 || first.Topic != "title.available" || first.At <= 0 {
		t.Errorf("line 1 = %+v", first)
	}
	var payload map[string]any
	if err := json.Unmarshal(first.Payload, &payload); err != nil {
		t.Fatalf("payload is not embedded JSON: %v (%s)", err, first.Payload)
	}
	if payload["tmdb_id"] != float64(85552) {
		t.Errorf("payload = %+v", payload)
	}
	for i, line := range lines {
		var event eventLine
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("line %d is not JSON: %v", i+1, err)
		}
		if event.ID != int64(i+1) {
			t.Errorf("line %d id = %d, want %d", i+1, event.ID, i+1)
		}
	}
	t.Logf("EVIDENCE [#9] NDJSON lines:\n%s", strings.Join(lines, "\n"))
}

func TestTailEventsSinceIsExclusiveAndTopicFilterWorks(t *testing.T) {
	st := newTailStore(t)
	seedTailEvents(t, st)

	out := runTailFor(t, st, tailOptions{since: 1, topic: "title.*", json: true, poll: 10 * time.Millisecond}, 200*time.Millisecond)
	lines := nonEmptyLines(out)
	if len(lines) != 1 {
		t.Fatalf("lines = %d (%q), want 1 (only title.matched after id 1)", len(lines), out)
	}
	var event eventLine
	if err := json.Unmarshal([]byte(lines[0]), &event); err != nil {
		t.Fatalf("line is not JSON: %v", err)
	}
	if event.ID != 3 || event.Topic != "title.matched" {
		t.Fatalf("event = %+v, want id=3 topic=title.matched", event)
	}
}

func TestTailEventsDefaultStartsAtLatest(t *testing.T) {
	st := newTailStore(t)
	seedTailEvents(t, st) // ids 1..3 exist before the tail starts.

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var buf bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- tailEvents(ctx, st, &buf, tailOptions{since: -1, topic: "*", json: true, poll: 10 * time.Millisecond})
	}()

	time.Sleep(250 * time.Millisecond) // Let the tail compute the current end.
	if err := st.AppendEvent(context.Background(), "title.finished", map[string]int{"tmdb_id": 1}); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}
	time.Sleep(250 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("tailEvents: %v", err)
	}

	lines := nonEmptyLines(buf.String())
	if len(lines) != 1 {
		t.Fatalf("lines = %d (%q), want only the new event", len(lines), buf.String())
	}
	var event eventLine
	if err := json.Unmarshal([]byte(lines[0]), &event); err != nil {
		t.Fatalf("line is not JSON: %v", err)
	}
	if event.ID != 4 || event.Topic != "title.finished" {
		t.Fatalf("event = %+v, want id=4 topic=title.finished", event)
	}
}

// TestEventsTailCommand exercises the real cobra command, including the
// inherited --json flag and --config → registry.db resolution.
func TestEventsTailCommand(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	for _, topic := range []string{"title.available", "episode.materialized"} {
		if err := st.AppendEvent(context.Background(), topic, map[string]int{"n": 1}); err != nil {
			t.Fatalf("AppendEvent: %v", err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"events", "tail", "--config", dir, "--since", "0", "--json"})
	if err := root.ExecuteContext(ctx); err != nil {
		t.Fatalf("rk events tail: %v (%s)", err, out.String())
	}

	lines := nonEmptyLines(out.String())
	if len(lines) != 2 {
		t.Fatalf("lines = %d (%q), want 2", len(lines), out.String())
	}
	if !strings.Contains(lines[0], `"topic":"title.available"`) {
		t.Errorf("line 1 = %s", lines[0])
	}
	t.Logf("EVIDENCE [#9] command output:\n%s", strings.Join(lines, "\n"))
}

func TestRegistryDBPath(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hooks.yaml"), []byte("hooks: {}\n"), 0o644); err != nil {
		t.Fatalf("write hooks.yaml: %v", err)
	}

	cases := map[string]string{
		"":                                filepath.Join(defaultDataDir, "registry.db"),
		dir:                               filepath.Join(dir, "registry.db"),
		filepath.Join(dir, "hooks.yaml"):  filepath.Join(dir, "registry.db"),
		filepath.Join(dir, "missing.yml"): filepath.Join(dir, "registry.db"),
		filepath.Join(dir, "data"):        filepath.Join(dir, "data", "registry.db"),
	}
	for configPath, want := range cases {
		if got := registryDBPath(configPath); got != want {
			t.Errorf("registryDBPath(%q) = %q, want %q", configPath, got, want)
		}
	}
}

func nonEmptyLines(text string) []string {
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// TestTailEventsLimitIsAOneShotQuery is the requirement that an agent
// can read the last failure without following the stream: --limit exits after N
// matching events (and keeps the topic filter).
func TestTailEventsLimitIsAOneShotQuery(t *testing.T) {
	st := newTailStore(t)
	seedTailEvents(t, st)

	var buf bytes.Buffer
	opts := tailOptions{since: 0, topic: "title.*", json: true, poll: 10 * time.Millisecond, limit: 1}
	done := make(chan error, 1)
	go func() { done <- tailEvents(context.Background(), st, &buf, opts) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("tailEvents: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("tailEvents --limit did not return on its own")
	}

	lines := nonEmptyLines(buf.String())
	if len(lines) != 1 {
		t.Fatalf("lines = %d (%q), want exactly 1", len(lines), buf.String())
	}
	var line eventLine
	if err := json.Unmarshal([]byte(lines[0]), &line); err != nil {
		t.Fatalf("line is not JSON: %v", err)
	}
	if line.Topic != "title.available" {
		t.Errorf("topic = %q, want the first matching title.* event", line.Topic)
	}
}

// TestEventsRecentReturnsNewestMatching pins the direction of the two queries:
// `tail` walks forward (so --since 0 --limit 1 is the earliest match), while
// `recent` walks backwards from the newest and prints chronologically.
func TestEventsRecentReturnsNewestMatching(t *testing.T) {
	st := newTailStore(t)
	seedTailEvents(t, st)

	var buf bytes.Buffer
	if err := recentEvents(context.Background(), st, &buf, "title.*", 2, true); err != nil {
		t.Fatalf("recentEvents: %v", err)
	}
	lines := nonEmptyLines(buf.String())
	if len(lines) != 2 {
		t.Fatalf("lines = %d (%q), want 2", len(lines), buf.String())
	}
	var first, second eventLine
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("line 1: %v", err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatalf("line 2: %v", err)
	}
	if first.Topic != "title.available" || second.Topic != "title.matched" {
		t.Errorf("recent order = %s, %s; want title.available then title.matched", first.Topic, second.Topic)
	}
	if first.ID >= second.ID {
		t.Errorf("recent output is not in append order: %d then %d", first.ID, second.ID)
	}

	// A larger limit than matches returns every match, still chronologically.
	buf.Reset()
	if err := recentEvents(context.Background(), st, &buf, "title.*", 10, true); err != nil {
		t.Fatalf("recentEvents(all): %v", err)
	}
	if got := len(nonEmptyLines(buf.String())); got != 2 {
		t.Errorf("all matching events = %d, want 2", got)
	}

	// No match is an empty success.
	buf.Reset()
	if err := recentEvents(context.Background(), st, &buf, "play.failed", 5, true); err != nil {
		t.Fatalf("recentEvents(none): %v", err)
	}
	if strings.TrimSpace(buf.String()) != "" {
		t.Errorf("no-match output = %q, want empty", buf.String())
	}
}

// TestEventsRecentCommand exercises the CLI wiring (--config/--topic/--limit).
func TestEventsRecentCommand(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	for _, topic := range []string{"play.failed", "title.available", "play.failed"} {
		if err := st.AppendEvent(context.Background(), topic, map[string]int{"n": 1}); err != nil {
			t.Fatalf("AppendEvent: %v", err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"events", "recent", "--config", dir, "--topic", "play.failed", "--limit", "2", "--json"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("rk events recent: %v (%s)", err, out.String())
	}
	lines := nonEmptyLines(out.String())
	if len(lines) != 2 {
		t.Fatalf("lines = %d (%q), want 2", len(lines), out.String())
	}
	for i, line := range lines {
		if !strings.Contains(line, `"topic":"play.failed"`) {
			t.Errorf("line %d = %s, want play.failed", i+1, line)
		}
	}
}
