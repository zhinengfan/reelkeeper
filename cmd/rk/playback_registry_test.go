package main

// Shared-registry lifecycle during shutdown.
//
// store.Open ignores contexts and can block for tens of seconds on a
// migration/WAL wait. The playback registry used to hold its mutex across that
// call, so runServe's deferred playbackStore.Close waited for it even after
// AsyncSink.Close returned. These tests inject a blocking opener and pin the
// real order: request path unaffected, Close does not wait, a late handle is
// released instead of published, and nothing reopens after closing.

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/events"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// TestPlaybackRegistryCloseDoesNotWaitForBlockedOpen is the deterministic
// registry-level regression: Close returns immediately while store.Open is
// blocked, a later open fails without calling the opener again, and the store
// that arrives late is closed.
func TestPlaybackRegistryCloseDoesNotWaitForBlockedOpen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "registry.db")
	createEmptyRegistry(t, dir)

	release := make(chan struct{})
	started := make(chan struct{}, 1)
	openedCh := make(chan *store.Store, 1)
	var calls atomic.Int64
	original := playbackStoreOpen
	playbackStoreOpen = func(p string) (*store.Store, error) {
		calls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		st, err := store.Open(p)
		openedCh <- st
		return st, err
	}
	var releaseOnce sync.Once
	releaseOpen := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		releaseOpen()
		playbackStoreOpen = original
	})

	registry := newPlaybackRegistry(path)
	openErr := make(chan error, 1)
	go func() {
		_, err := registry.open(context.Background())
		openErr <- err
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("injected opener was never called")
	}

	startedClose := time.Now()
	if err := registry.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// The bound is generous for a loaded -race run; the proof is that the opener
	// is still blocked (release happens later), so any finite return is non-blocking.
	if elapsed := time.Since(startedClose); elapsed > 2*time.Second {
		t.Errorf("Close took %s while store.Open was blocked, want a non-blocking close", elapsed)
	}

	// After closing, open must fail without opening another store.
	if _, err := registry.open(context.Background()); err == nil {
		t.Error("open succeeded after Close")
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("opener calls after a post-close open = %d, want 1 (no reopen)", got)
	}

	releaseOpen()
	select {
	case err := <-openErr:
		if err == nil {
			t.Error("the blocked open succeeded after Close; its handle must not be published")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked open did not finish after release")
	}
	var late *store.Store
	select {
	case late = <-openedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("late store was not produced")
	}
	if late == nil {
		t.Fatal("late store is nil")
	}
	if err := late.AppendEvent(context.Background(), "test", map[string]int{"n": 1}); err == nil {
		t.Error("late store is still open; it must be released by the registry")
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("opener calls = %d, want 1 (nothing reopened)", got)
	}
}

// TestServeShutdownDoesNotWaitForBlockedRegistryOpen covers the real serve defer
// order: AsyncSink.Close (bounded) → playbackStore.Close (must not wait for the
// worker's store.Open) → return. The legacy entry still answers without the DB.
func TestServeShutdownDoesNotWaitForBlockedRegistryOpen(t *testing.T) {
	cmsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(cmsSrv.Close)
	dir := serveTestConfig(t, cmsSrv.URL+"/api.php/provide/vod/", "")
	createEmptyRegistry(t, dir)

	f, err := os.OpenFile(filepath.Join(dir, "sources.yaml"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("playback:\n  search_timeout: 100ms\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	release := make(chan struct{})
	started := make(chan struct{}, 1)
	openedCh := make(chan *store.Store, 1)
	var calls atomic.Int64
	original := playbackStoreOpen
	playbackStoreOpen = func(p string) (*store.Store, error) {
		calls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		st, err := store.Open(p)
		openedCh <- st
		return st, err
	}
	var releaseOnce sync.Once
	releaseOpen := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		releaseOpen()
		playbackStoreOpen = original
	})

	addr, cancel, done := runServeForTest(t, dir)

	// The old entry must not wait for the blocked registry opener (it only
	// enqueues its failure event).
	startedRequest := time.Now()
	resp, err := http.Get("http://" + addr + "/hls?tmdb=1&type=tv&season=1&ep=1")
	if err != nil {
		t.Fatalf("GET /hls: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("playback status = %d, want 503", resp.StatusCode)
	}
	if elapsed := time.Since(startedRequest); elapsed > 500*time.Millisecond {
		t.Errorf("playback failure took %s while the registry opener was blocked", elapsed)
	}

	// Wait until the event worker really is inside store.Open.
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("event worker never reached the blocked registry opener")
	}

	// Shutdown: AsyncSink drains for 2s, then playbackStore.Close must return
	// without waiting for the blocked open.
	startedShutdown := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("runServe: %v", err)
		}
	case <-time.After(15 * time.Second):
		// The opener is released only after this select, so a timeout here means
		// shutdown really is waiting for store.Open.
		t.Fatal("rk serve shutdown is still blocked by the registry open")
	}
	if elapsed := time.Since(startedShutdown); elapsed > 12*time.Second {
		t.Errorf("shutdown took %s, want the bounded drain only", elapsed)
	}

	// Release the opener: the late handle must be closed, and no new open may
	// happen after closing.
	releaseOpen()
	var late *store.Store
	select {
	case late = <-openedCh:
	case <-time.After(10 * time.Second):
		t.Fatal("blocked opener did not finish after release")
	}
	if late == nil {
		t.Fatal("late store is nil")
	}
	// openedCh exposes the handle before finishOpen can close it.
	waitForRoundSync(t, "the late playback store to close", 2*time.Second, func() bool {
		_, err := late.LatestEventID(context.Background())
		return err != nil
	})
	if err := late.AppendEvent(context.Background(), "test", map[string]int{"n": 1}); err == nil {
		t.Error("late store is still open after serve shutdown")
	}
	time.Sleep(100 * time.Millisecond)
	if got := calls.Load(); got != 1 {
		t.Errorf("opener calls = %d, want 1 (no reopen after close)", got)
	}
}

// TestPlaybackPersisterFallsBackToSQLiteWhenHooksBroken is the synchronous
// replacement for a wall-clock wait: an unloadable hooks.yaml must still append
// the event to SQLite, immediately and without a bus.
func TestPlaybackPersisterFallsBackToSQLiteWhenHooksBroken(t *testing.T) {
	dir := t.TempDir()
	createEmptyRegistry(t, dir)
	path := filepath.Join(dir, "registry.db")
	hooksPath := filepath.Join(dir, "hooks.yaml")
	if err := os.WriteFile(hooksPath, []byte("hooks: [this is not yaml\n"), 0o644); err != nil {
		t.Fatalf("write hooks.yaml: %v", err)
	}

	registry := newPlaybackRegistry(path)
	persister := newPlaybackPersister(registry, hooksPath, log.New(io.Discard, "", 0))
	if persister.HookError() == nil {
		t.Fatal("broken hooks.yaml did not produce HookError")
	}
	if err := persister.AppendEvent(context.Background(), events.TopicPlayFailed, map[string]int{"n": 1}); err != nil {
		t.Fatalf("AppendEvent with broken hooks: %v", err)
	}

	st, err := store.OpenReadOnly(path)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer st.Close()
	rows, err := st.EventsSince(context.Background(), 0, 10)
	if err != nil {
		t.Fatalf("EventsSince: %v", err)
	}
	found := false
	for _, row := range rows {
		if row.Topic != nil && *row.Topic == events.TopicPlayFailed {
			found = true
		}
	}
	if !found {
		t.Errorf("no play.failed row after the synchronous fallback: %+v", rows)
	}
	persister.Close()
	_ = registry.Close()
}
