package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/pipeline"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// automationRuns counts how many rounds closed in the event stream.
func automationRuns(t *testing.T, dir string) int {
	t.Helper()
	dbPath := filepath.Join(dir, "registry.db")
	if _, err := os.Stat(dbPath); err != nil {
		return 0
	}
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	rows, err := st.EventsSince(context.Background(), 0, 0)
	if err != nil {
		t.Fatalf("EventsSince: %v", err)
	}
	count := 0
	for _, row := range rows {
		if row.Topic != nil && *row.Topic == "automation.run" {
			count++
		}
	}
	return count
}

// closeAutoStack is the cleanup the CLI does; tests reuse it so a failing
// assertion cannot leak goroutines.
func closeAutoStack(stack *autoStack) {
	if stack != nil {
		stack.Close()
	}
}

// Acceptance item 9: --auto-interval 0 keeps the previous behaviour — no timer,
// no registry handle, no event written.
func TestServeWithZeroIntervalStartsNoTimer(t *testing.T) {
	dir := writeCLIConfigDir(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // shut down as soon as the server is up

	opts := &serveOptions{addr: "127.0.0.1:0", autoInterval: 0}
	if err := runServe(ctx, &globalOptions{config: dir}, opts); err != nil {
		t.Fatalf("runServe: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "registry.db")); !os.IsNotExist(err) {
		t.Errorf("registry.db was created with --auto-interval 0: %v", err)
	}
	if runs := automationRuns(t, dir); runs != 0 {
		t.Errorf("automation.run events = %d, want 0", runs)
	}
}

// Acceptance item 10: a short interval really runs rounds (the test uses 50ms
// instead of 1s; the ticker semantics are identical).
func TestServeWithShortIntervalRunsRounds(t *testing.T) {
	dir := writeCLIConfigDir(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// One full second leaves room for a slow (race-enabled) start-up while still
	// proving the ticker fires. The cadence itself is 50ms.
	time.AfterFunc(1500*time.Millisecond, cancel)

	opts := &serveOptions{addr: "127.0.0.1:0", autoInterval: 50 * time.Millisecond}
	if err := runServe(ctx, &globalOptions{config: dir}, opts); err != nil {
		t.Fatalf("runServe: %v", err)
	}
	if runs := automationRuns(t, dir); runs < 1 {
		t.Fatalf("automation.run events = %d, want >= 1 (the timer never ran)", runs)
	}
}

// startAutoLoop is the timer itself: interval <= 0 returns a nil channel and
// starts nothing, and a positive interval keeps running rounds until ctx ends.
func TestStartAutoLoopHonoursTheInterval(t *testing.T) {
	t.Run("zero interval starts nothing", func(t *testing.T) {
		dir := writeCLIConfigDir(t)
		stack, err := newAutoStack(&globalOptions{config: dir}, autoBuildOptions{sourcesPath: filepath.Join(dir, "sources.yaml")})
		if err != nil {
			t.Fatalf("newAutoStack: %v", err)
		}
		defer closeAutoStack(stack)

		if done := startAutoLoop(context.Background(), stack, 0, pipeline.Options{}); done != nil {
			t.Fatalf("startAutoLoop(interval=0) = %v, want nil", done)
		}
		if runs := automationRuns(t, dir); runs != 0 {
			t.Errorf("automation.run events = %d, want 0", runs)
		}
	})

	t.Run("negative interval starts nothing", func(t *testing.T) {
		dir := writeCLIConfigDir(t)
		stack, err := newAutoStack(&globalOptions{config: dir}, autoBuildOptions{sourcesPath: filepath.Join(dir, "sources.yaml")})
		if err != nil {
			t.Fatalf("newAutoStack: %v", err)
		}
		defer closeAutoStack(stack)
		if done := startAutoLoop(context.Background(), stack, -time.Second, pipeline.Options{}); done != nil {
			t.Fatalf("startAutoLoop(interval<0) = %v, want nil", done)
		}
	})

	t.Run("positive interval ticks and stops", func(t *testing.T) {
		dir := writeCLIConfigDir(t)
		stack, err := newAutoStack(&globalOptions{config: dir}, autoBuildOptions{sourcesPath: filepath.Join(dir, "sources.yaml")})
		if err != nil {
			t.Fatalf("newAutoStack: %v", err)
		}
		defer closeAutoStack(stack)

		ctx, cancel := context.WithCancel(context.Background())
		done := startAutoLoop(ctx, stack, 20*time.Millisecond, pipeline.Options{})
		if done == nil {
			t.Fatal("startAutoLoop(interval>0) returned nil")
		}

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && automationRuns(t, dir) < 2 {
			time.Sleep(10 * time.Millisecond)
		}
		if runs := automationRuns(t, dir); runs < 2 {
			cancel()
			t.Fatalf("automation.run events = %d, want >= 2", runs)
		}
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("loop did not stop after the context was cancelled")
		}
	})
}

// The serve timer must run the same options rk auto would: an existing
// Discovered title is advanced by the timer (here: a correction-based match, no
// network), which is what makes the timer useful at all.
func TestServeTimerAdvancesExistingTitles(t *testing.T) {
	dir := writeCLIConfigDir(t)
	if err := os.WriteFile(filepath.Join(dir, "corrections.yaml"),
		[]byte("corrections:\n  - pattern: \"^定时器测试$\"\n    tmdb_id: 70001\n    media_type: tv\n"), 0o644); err != nil {
		t.Fatalf("write corrections: %v", err)
	}

	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	now := time.Now().Unix()
	name := "定时器测试"
	if err := st.CreateTitle(context.Background(), &registry.Title{
		TMDBID: -700, MediaType: "tv", NameZH: &name,
		State: registry.StateDiscovered, DiscoveredAt: &now, UpdatedAt: &now,
	}); err != nil {
		t.Fatalf("CreateTitle: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	stack, err := newAutoStack(&globalOptions{config: dir}, autoBuildOptions{
		sourcesPath: filepath.Join(dir, "sources.yaml"),
	})
	if err != nil {
		t.Fatalf("newAutoStack: %v", err)
	}
	defer closeAutoStack(stack)

	ctx, cancel := context.WithCancel(context.Background())
	done := startAutoLoop(ctx, stack, 20*time.Millisecond, pipeline.Options{})
	deadline := time.Now().Add(3 * time.Second)
	var matched bool
	for time.Now().Before(deadline) {
		verify, err := store.Open(filepath.Join(dir, "registry.db"))
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		title, err := verify.GetTitle(ctx, 70001)
		verify.Close()
		if err == nil && title.State == registry.StateMatched {
			matched = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if !matched {
		t.Fatal("the timer never advanced the Discovered title to Matched")
	}
}
