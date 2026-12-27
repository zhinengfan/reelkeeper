package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type heldDownload struct {
	*loopingOps
	calls    atomic.Int32
	release  chan struct{}
	canceled chan struct{}
}

func TestSaveControllerReloadCancelsSearch(t *testing.T) {
	e := newWiringEnv(t)
	t.Setenv("TMDB_API_KEY", "")
	t.Setenv("FNTV_TOKEN", "")
	started := make(chan struct{}, 1)
	canceled := make(chan struct{}, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/api/v1/indexer" {
			_, _ = w.Write([]byte(`[{"id":1,"enable":true}]`))
			return
		}
		if req.URL.Path != "/api/v1/search" {
			http.NotFound(w, req)
			return
		}
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-req.Context().Done():
			select {
			case canceled <- struct{}{}:
			default:
			}
		case <-ctx.Done():
		}
	}))
	defer index.Close()
	defer cancel()
	e.sourcesYAML(t, strings.ReplaceAll(e.goodBTEntries(), e.prowlarr.URL, index.URL))
	e.writeRules(t, "download:\n  auto: true\n  kinds: [bt]\n  capacity:\n    headroom_gb: 0.001\n    minimum_reserve_gb: 0.001\n")
	st := e.deps(t).Store
	name, aired := "测试剧", "20240101"
	if err := st.CreateTitle(ctx, &registry.Title{TMDBID: 501, MediaType: "tv", NameZH: &name, State: registry.StateAvailable}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertEpisode(ctx, &registry.Episode{TMDBID: 501, Season: 1, Episode: 2, AirDate: &aired}); err != nil {
		t.Fatal(err)
	}
	job := seedDownloadJob(t, st, 501, registry.JobSearching)
	controller := newSaveController(&globalOptions{config: e.dir}, &serveOptions{autoInterval: time.Hour, downloadInterval: time.Hour})
	done := controller.start(ctx)
	defer func() { cancel(); <-done }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatalf("search did not start: %+v", controller.snapshot().Download)
	}
	if err := st.UpsertEpisode(ctx, &registry.Episode{TMDBID: 501, Season: 1, Episode: 3, AirDate: &aired, State: episodeRowStatePtr(store.EpisodeStateDiscovered)}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSaveIntent(ctx, registry.LocalSaveIntent{TMDBID: 501, MediaType: "tv", Scope: registry.SaveScopeSeason, Season: intPtrCLI(1), Mode: registry.SaveModeOn, TargetQuality: "1080p"}); err != nil {
		t.Fatal(err)
	}
	controller.checkNow()
	guard, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	for controller.snapshot().Plan.Count == 0 {
		select {
		case <-guard.Done():
			t.Fatalf("blocked search prevented planning: %+v", controller.snapshot())
		case <-time.After(5 * time.Millisecond):
		}
	}
	jobs, err := st.ListJobs(ctx, store.JobFilter{TMDBID: 501})
	if err != nil || len(jobs) != 2 || *jobs[1].Episode != 3 || jobs[1].State != registry.JobRequested || !controller.snapshot().Download.Running {
		t.Fatalf("expected a new request while searching: jobs=%d err=%v", len(jobs), err)
	}
	resume, err := controller.pause(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer resume()
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("old search survived the configuration pause")
	}
	current, err := st.GetJob(ctx, job.ID)
	if err != nil || current.Version != job.Version || current.State != registry.JobSearching || current.AttemptNo != 0 {
		t.Fatalf("cancellation changed the job: state=%s version=%d err=%v", current.State, current.Version, err)
	}
}

func (o *heldDownload) RunDue(ctx context.Context, _ int) (download.RunReport, error) {
	if o.calls.Add(1) == 1 {
		o.emit("started")
		select {
		case <-ctx.Done():
			close(o.canceled)
			<-o.release
			return download.RunReport{}, ctx.Err()
		case <-o.release:
		}
	}
	o.emit("finished")
	return download.RunReport{Advanced: 1}, nil
}

func TestSaveCycleWhileDownloadIsBusy(t *testing.T) {
	for _, trigger := range []string{"timer", "check"} {
		t.Run(trigger, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			controller := newSaveController(nil, &serveOptions{})
			ops := &heldDownload{loopingOps: newLoopingOps(), release: make(chan struct{}), canceled: make(chan struct{})}
			cycle := saveCycle{ops: ops, reports: &controller.reports}
			cycle.sync = func(context.Context) (int, string) {
				ops.emit("Sync")
				return 1, ""
			}
			interval := time.Hour
			if trigger == "timer" {
				interval = 20 * time.Millisecond
			}
			cycle.status.Sync.every(interval, 0)
			cycle.status.Plan.every(interval, 0)
			cycle.status.Download.every(interval, 0)
			done := make(chan struct{})
			go func() {
				defer close(done)
				cycle.run(ctx, controller.check, controller.publish)
			}()
			defer func() {
				cancel()
				close(ops.release)
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					t.Error("scheduler did not drain the download")
				}
			}()
			waitForCall(t, ops.loopingOps, "started")
			if trigger == "check" {
				controller.checkNow()
			}
			waitForCall(t, ops.loopingOps, "Sync")
			waitForCall(t, ops.loopingOps, "Plan")
			if state := controller.snapshot().Download; !state.Running || state.Last != 0 || ops.calls.Load() != 1 {
				t.Fatalf("unfinished download was duplicated or marked complete: %+v, calls=%d", state, ops.calls.Load())
			}
			cancel()
			select {
			case <-ops.canceled:
			case <-time.After(2 * time.Second):
				t.Fatal("download never got the stop signal")
			}
			select {
			case <-done:
				t.Fatal("scheduler returned before the writer released its files")
			case <-time.After(20 * time.Millisecond):
			}
		})
	}
}

func TestSaveCycleCoalescesChecksDuringDownload(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	controller := newSaveController(nil, &serveOptions{})
	ops := &heldDownload{loopingOps: newLoopingOps(), release: make(chan struct{}), canceled: make(chan struct{})}
	cycle := saveCycle{ops: ops, reports: &controller.reports}
	cycle.status.Plan.every(time.Hour, 0)
	cycle.status.Download.every(time.Hour, 0)
	controller.checkNow()
	done := make(chan struct{})
	go func() {
		defer close(done)
		cycle.run(ctx, controller.check, controller.publish)
	}()
	defer func() {
		cancel()
		select {
		case <-ops.release:
		default:
			close(ops.release)
		}
		<-done
	}()
	waitForCall(t, ops.loopingOps, "started")
	for i := 0; i < 3; i++ {
		controller.checkNow()
		waitForCall(t, ops.loopingOps, "Plan")
	}
	close(ops.release)
	waitForCall(t, ops.loopingOps, "finished")
	waitForCall(t, ops.loopingOps, "finished")
	cancel()
	<-done
	if ops.calls.Load() != 2 || len(controller.check) > 0 {
		t.Fatalf("overlapping checks started %d downloads, pending=%d", ops.calls.Load(), len(controller.check))
	}
}
