package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// loopingOps records the exact executor call sequence and signals each call so
// the test never sleeps guessing whether a tick happened.
type loopingOps struct {
	mu     sync.Mutex
	calls  []string
	notify chan string
}

func newLoopingOps() *loopingOps {
	return &loopingOps{notify: make(chan string, 16)}
}

func (o *loopingOps) emit(call string) {
	o.mu.Lock()
	o.calls = append(o.calls, call)
	o.mu.Unlock()
	select {
	case o.notify <- call:
	default:
	}
}

func (o *loopingOps) snapshot() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.calls...)
}

func (o *loopingOps) RunDue(_ context.Context, limit int) (download.RunReport, error) {
	o.emit(fmt.Sprintf("RunDue(limit=%d)", limit))
	return download.RunReport{Advanced: 1}, nil
}

func (o *loopingOps) Recover(context.Context) (download.RecoveryReport, error) {
	o.emit("Recover")
	return download.RecoveryReport{}, nil
}

func (o *loopingOps) Cancel(context.Context, int64, int64) (registry.DownloadJob, error) {
	o.emit("Cancel")
	return registry.DownloadJob{}, nil
}

func (o *loopingOps) PlanTitle(context.Context, time.Time, int64) (download.PlanReport, error) {
	o.emit("PlanTitle")
	return download.PlanReport{}, nil
}

func waitForCall(t *testing.T, ops *loopingOps, want string) {
	t.Helper()
	timeout := time.NewTimer(2 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case call := <-ops.notify:
			if call == want {
				return
			}
		case <-timeout.C:
			t.Fatalf("did not see %q; calls=%v", want, ops.snapshot())
		}
	}
}

func TestStartDownloadLoopDisabledStartsNoGoroutine(t *testing.T) {
	ops := newLoopingOps()
	if done := startDownloadLoop(context.Background(), ops, 0); done != nil {
		t.Fatal("interval 0 returned a done channel (a goroutine was started)")
	}
	if done := startDownloadLoop(context.Background(), nil, time.Millisecond); done != nil {
		t.Fatal("nil executor returned a done channel")
	}
	time.Sleep(20 * time.Millisecond)
	if calls := ops.snapshot(); len(calls) != 0 {
		t.Fatalf("disabled loop called executor: %v", calls)
	}
}

func TestStartDownloadLoopRecoversOnceBeforeFirstRunDueAndStopsCleanly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ops := newLoopingOps()
	done := startDownloadLoop(ctx, ops, 5*time.Millisecond)
	if done == nil {
		t.Fatal("enabled interval returned nil done channel")
	}
	waitForCall(t, ops, "Recover")
	waitForCall(t, ops, "RunDue(limit=0)")
	waitForCall(t, ops, "RunDue(limit=0)") // second tick must not Recover again

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("download loop did not close its done channel after cancel")
	}
	calls := ops.snapshot()
	if len(calls) < 3 || calls[0] != "Recover" || strings.HasPrefix(calls[1], "Recover") {
		t.Fatalf("call order = %v, want one Recover before every RunDue", calls)
	}
	for _, call := range calls[1:] {
		if call != "RunDue(limit=0)" {
			t.Fatalf("unexpected call after Recover: %q in %v", call, calls)
		}
	}
	after := len(calls)
	time.Sleep(25 * time.Millisecond)
	if got := len(ops.snapshot()); got != after {
		t.Fatalf("executor called %d more times after shutdown: %v", got-after, ops.snapshot())
	}
}

func TestWaitDownloadLoopToleratesNilAndBoundedTimeouts(t *testing.T) {
	waitDownloadLoop(nil, time.Millisecond) // must not block
	done := make(chan struct{})
	close(done)
	waitDownloadLoop(done, time.Millisecond)
	// A stuck loop must not hold shutdown forever (well under the 2s ceiling).
	stuck := make(chan struct{})
	start := time.Now()
	waitDownloadLoop(stuck, 10*time.Millisecond)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("waitDownloadLoop blocked for %s on a stuck loop", elapsed)
	}
}

func TestServeDownloadIntervalZeroKeepsHTTPOnly(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sources.yaml"), []byte("cms: []\nfntv:\n  media_root: "+filepath.Join(dir, "media")+"\n"), 0o644); err != nil {
		t.Fatalf("write sources: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rules.yaml"), []byte("match:\n  auto_accept_score: 0.85\nrouting: []\n"), 0o644); err != nil {
		t.Fatalf("write rules: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	global := &globalOptions{config: dir}
	opts := &serveOptions{addr: "127.0.0.1:0", sources: filepath.Join(dir, "sources.yaml")}
	result := make(chan error, 1)
	go func() { result <- runServe(ctx, global, opts) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("runServe with --download-interval 0: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runServe did not shut down cleanly")
	}

	dbPath := filepath.Join(dir, "registry.db")
	if _, err := os.Stat(dbPath); err == nil {
		s, err := store.Open(dbPath)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer s.Close()
		jobs, err := s.ListJobs(context.Background(), store.JobFilter{})
		if err != nil || len(jobs) != 0 {
			t.Fatalf("interval 0 created jobs: %v err=%v", jobs, err)
		}
	}
}

// openFDsForPath counts file descriptors in this process that point at path.
// It is the observable handle-release assertion for serve shutdown: an
// autoStack that was never closed leaves the registry (and its aux handle)
// open here. /proc is Linux-specific, which matches the local test host; on a
// platform without it the test skips rather than claiming a false pass.
func openFDsForPath(t *testing.T, path string) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("cannot inspect /proc/self/fd: %v", err)
	}
	count := 0
	for _, entry := range entries {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", entry.Name()))
		if err == nil && target == path {
			count++
		}
	}
	return count
}

func TestServeDownloadOnlyModeClosesStackHandles(t *testing.T) {
	e := newWiringEnv(t)
	e.sourcesYAML(t, e.goodBTEntries())
	e.writeRules(t, "download:\n  auto: true\n  kinds: [bt]\n")
	dbPath := filepath.Join(e.dir, "registry.db")
	if n := openFDsForPath(t, dbPath); n != 0 {
		t.Fatalf("registry has %d open descriptors before serve starts", n)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opts := &serveOptions{
		addr:             "127.0.0.1:0",
		sources:          filepath.Join(e.dir, "sources.yaml"),
		autoInterval:     0, // download-only mode: no auto timer branch
		downloadInterval: 20 * time.Millisecond,
	}
	result := make(chan error, 1)
	go func() { result <- runServe(ctx, &globalOptions{config: e.dir}, opts) }()

	// Wait until the stack (and its registry handles) exist. If they never
	// appear the test cannot prove anything about closing them.
	deadline := time.Now().Add(3 * time.Second)
	for openFDsForPath(t, dbPath) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	during := openFDsForPath(t, dbPath)
	if during == 0 {
		cancel()
		<-result
		t.Fatal("download-only serve never opened registry.db handles")
	}

	cancel()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("download-only serve shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("download-only serve did not shut down cleanly")
	}
	if after := openFDsForPath(t, dbPath); after != 0 {
		t.Fatalf("registry.db still has %d open descriptors after download-only serve returned (had %d during serve): autoStack.Close was not deferred at runServe scope",
			after, during)
	}
}
