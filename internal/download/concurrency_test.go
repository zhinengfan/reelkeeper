package download

import (
	"context"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

type blockedSearch struct {
	*fakeAdapter
	entered chan struct{}
	resume  chan struct{}
}

func (b blockedSearch) Search(ctx context.Context, q SearchQuery) ([]Candidate, error) {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-b.resume:
		return b.fakeAdapter.Search(ctx, q)
	}
}

func TestCancelDuringSearchPreventsLateSubmission(t *testing.T) {
	f := newFixture(t)
	b := blockedSearch{f.adapter, make(chan struct{}, 1), make(chan struct{})}
	f.cfg.Indexer = b
	f.cfg.Locks = fileLocks{dir: f.lockDir}
	r := f.runner(t)
	f.plan(t)
	pending := f.runUntil(t, r, registry.JobSearching, 2)
	ctx, cancel := context.WithTimeout(f.ctx, 3*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); _, _ = r.RunDue(ctx, 1) }()
	select {
	case <-b.entered:
	case <-ctx.Done():
		t.Fatal("indexer not called")
	}
	guard, stop := context.WithTimeout(ctx, 500*time.Millisecond)
	defer stop()
	unlock, err := f.cfg.Locks.LockScheduler(guard)
	if err != nil {
		t.Fatal("network call held the scheduler", err)
	}
	unlock()
	closed, err := r.Cancel(guard, pending.ID, pending.Version)
	if err != nil || closed.State != registry.JobCanceled {
		t.Fatalf("cancel: %+v %v", closed, err)
	}
	close(b.resume)
	<-done
	attempts, err := f.st.ListAttempts(ctx, pending.ID)
	if err != nil || len(attempts) != 0 || f.jobs(t)[0].State != registry.JobCanceled || f.adapter.submit != 0 {
		t.Fatalf("late search result changed canceled job, attempts=%d err=%v", len(attempts), err)
	}
}
