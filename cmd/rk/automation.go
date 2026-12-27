package main

import (
	"context"
	"errors"
	"log"
	"path/filepath"
	"sync"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type stageStatus struct {
	Interval time.Duration `json:"-"`
	Seconds  int64         `json:"interval_seconds"`
	Running  bool          `json:"running"`
	Last     int64         `json:"last,omitempty"`
	Next     int64         `json:"next,omitempty"`
	Reason   string        `json:"reason,omitempty"`
	Count    int           `json:"count"`
}
type saveStatus struct {
	Sync         stageStatus `json:"sync"`
	Plan         stageStatus `json:"plan"`
	Download     stageStatus `json:"download"`
	Configured   bool        `json:"configured"`
	ReloadFailed bool        `json:"reload_failed,omitempty"`
}

func (s *saveStatus) applyPolicy(policy rules.DownloadRules) {
	if !policy.Auto && s.Plan.Interval > 0 {
		s.Plan.block("download_auto_disabled")
	}
}

func (s *saveStatus) applyTargets(boundOnly bool, err error) {
	if err == nil {
		if boundOnly && s.Plan.Interval > 0 {
			s.Plan.block("downloader_required")
		}
		return
	}
	reason := "download_config_invalid"
	if errors.Is(err, errNoBTSource) {
		reason = "downloader_required"
	}
	s.Download.block(reason)
	if s.Plan.Interval > 0 {
		s.Plan.block(reason)
	}
}

func (s *stageStatus) block(reason string) {
	s.Interval, s.Seconds, s.Reason, s.Next, s.Running = 0, 0, reason, 0, false
}

func (s *stageStatus) every(interval, fallback time.Duration) {
	if interval == 0 {
		interval = fallback
	}
	s.Interval, s.Seconds, s.Reason = interval, int64(interval/time.Second), ""
}

func librarySyncEnabled(doc *config.Sources) bool {
	if doc.FNTv.SyncUserState != nil {
		return doc.SyncUserStateEnabled()
	}
	ref := doc.Automation.FavoriteRef
	return fntvBase("", doc) != "" || doc.FNTv.Credential != "" || setup.LibraryManaged() ||
		(ref != "" && ref != setup.FollowDisabled)
}

func saveIntervals(doc *config.Sources, opts *serveOptions) saveStatus {
	conf := doc.Automation
	var state saveStatus
	state.Configured = conf.Enabled
	state.Sync.block("disabled")
	state.Plan.block("disabled")
	state.Download.block("disabled")
	if conf.Enabled {
		state.Sync.every(conf.SyncInterval, defaultAutoInterval)
		state.Plan.every(conf.PlanInterval, defaultAutoInterval)
		state.Download.every(conf.DownloadInterval, time.Minute)
		if !librarySyncEnabled(doc) {
			state.Sync.block("sync_user_state_disabled")
		}
		if opts.autoExplicit && opts.autoInterval <= 0 {
			state.Sync.block("auto_interval_zero")
			state.Plan.block("auto_interval_zero")
		}
	} else if librarySyncEnabled(doc) && opts.autoInterval > 0 {
		state.Sync.every(opts.autoInterval, 0)
	}
	if opts.downloadInterval > 0 {
		state.Download.every(opts.downloadInterval, 0)
		if !conf.Enabled && opts.autoInterval > 0 {
			state.Plan.every(opts.autoInterval, 0)
		}
	} else if opts.downloadExplicit {
		state.Download.block("download_interval_zero")
		if state.Plan.Interval > 0 {
			state.Plan.block("download_interval_zero")
		}
	}
	return state
}

type saveController struct {
	runtime   *serveRuntime
	opts      *serveOptions
	global    *globalOptions
	reports   saveReports
	switching sync.Mutex
	activeMu  sync.RWMutex
	active    *store.Store
	mu        sync.Mutex
	revision  string
	quiet     chan struct{}
	status    saveStatus
	cancel    context.CancelFunc
	reload    chan struct{}
	check     chan struct{}
}

func newSaveController(global *globalOptions, opts *serveOptions) *saveController {
	return &saveController{global: global, opts: opts, reload: make(chan struct{}, 1), check: make(chan struct{}, 1)}
}

func (c *saveController) snapshot() saveStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status
}

func (c *saveController) publish(s saveStatus) {
	c.mu.Lock()
	c.status = s
	c.mu.Unlock()
}

func (c *saveController) reloadConfig() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancel != nil {
		c.cancel()
	}
	select {
	case c.reload <- struct{}{}:
	default:
	}
}

func (c *saveController) checkNow() {
	select {
	case c.check <- struct{}{}:
	default:
	}
}

// pause drains the previous cycle before publishing new credentials or grants.
// The caller must resume, including when publication fails.
func (c *saveController) pause(ctx context.Context) (func(), error) {
	c.switching.Lock()
	c.mu.Lock()
	quiet := c.quiet
	if c.cancel != nil {
		c.cancel()
	}
	c.mu.Unlock()
	resume := func() {
		c.reloadConfig()
		c.switching.Unlock()
	}
	if quiet != nil {
		select {
		case <-quiet:
		case <-ctx.Done():
			resume()
			return nil, ctx.Err()
		}
	}
	return resume, nil
}

func (c *saveController) runningRevision() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.revision
}

func (c *saveController) start(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if c.runtime != nil {
			defer c.runtime.releaseInitial()
		}
		for ctx.Err() == nil {
			c.switching.Lock()
			child, cancel := context.WithCancel(ctx)
			quiet := make(chan struct{})
			c.mu.Lock()
			select {
			case <-c.reload:
			default:
			}
			c.cancel, c.quiet = cancel, quiet
			c.mu.Unlock()
			c.switching.Unlock()
			base, loadErr := rules.ReadSnapshot(resolveDataDir(c.global))
			cycle := c.build(child)
			checkRevision := func() {
				if loadErr != nil || child.Err() != nil {
					return
				}
				if current, err := rules.ReadSnapshot(base.Dir); err != nil || current.Revision() != base.Revision() {
					c.reloadConfig()
				}
			}
			rev := ""
			if loadErr == nil {
				rev = base.Revision()
				checkRevision()
			}
			var finish func()
			if c.runtime != nil && child.Err() == nil {
				var err error
				finish, err = c.runtime.activate(child, rev)
				if err != nil && child.Err() == nil {
					log.Print("rk serve: cannot apply playback and maintenance configuration")
					cycle.status.ReloadFailed = true
					rev = ""
				}
			}
			if cycle.registryBusy {
				cycle = c.retryStartup(child, cycle)
				checkRevision()
			}
			c.activeMu.Lock()
			if cycle.stack != nil {
				c.active = cycle.stack.store
			}
			c.activeMu.Unlock()
			c.mu.Lock()
			c.status, c.revision = cycle.status, rev
			c.mu.Unlock()
			cycle.run(child, c.check, c.publish)
			if finish != nil {
				<-child.Done()
				finish()
			}
			c.activeMu.Lock()
			c.active = nil
			cycle.stack.Close()
			c.activeMu.Unlock()
			cancel()
			close(quiet)
			select {
			case <-ctx.Done():
				return
			case <-c.reload:
				c.reports.record(download.PlanReport{})
			}
		}
	}()
	return done
}

// Retry only the blocked save controller. Playback and maintenance have
// already loaded the new configuration and must not restart for every lock.
func (c *saveController) retryStartup(ctx context.Context, cycle *saveCycle) *saveCycle {
	for delay := time.Second; cycle.registryBusy && ctx.Err() == nil; delay = min(2*delay, time.Minute) {
		cycle.stack.Close()
		cycle.stack = nil
		next := time.Now().Add(delay).Unix()
		report := func(name string, s *stageStatus) {
			if s.Interval > 0 {
				s.Reason, s.Next = "registry_busy", next
				cycle.health.finish(name, *s)
			}
		}
		report("sync", &cycle.status.Sync)
		report("plan", &cycle.status.Plan)
		report("download", &cycle.status.Download)
		c.mu.Lock()
		c.status, c.revision = cycle.status, ""
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return cycle
		case <-time.After(delay):
			failed := cycle.status.ReloadFailed
			cycle = c.build(ctx)
			cycle.status.ReloadFailed = failed
		}
	}
	return cycle
}

type saveCycle struct {
	registryBusy bool
	health       *roundHealth
	stack        *autoStack
	ops          downloadOps
	reports      *saveReports
	status       saveStatus
	sync         func(context.Context) (int, string)
}

func (c *saveController) build(ctx context.Context) *saveCycle {
	opts := c.opts
	path := resolveSourcesPath(c.global, opts.sources)
	doc, err := config.LoadSources(path)
	if doc == nil {
		doc = &config.Sources{}
	}
	state := saveIntervals(doc, opts)
	cycle := &saveCycle{reports: &c.reports, status: state, health: newRoundHealth(resolveDataDir(c.global), doc, state.Download.Interval)}
	block := func(reason string) *saveCycle {
		for _, stage := range []*stageStatus{&cycle.status.Sync, &cycle.status.Plan, &cycle.status.Download} {
			if stage.Interval > 0 {
				stage.block(reason)
			}
		}
		log.Printf("rk serve: save scheduler unavailable (%s)", reason)
		return cycle
	}
	if err != nil && missingInitialSources(c.global, opts) {
		if state.Sync.Interval > 0 || state.Download.Interval > 0 {
			return block("setup_pending")
		}
		return cycle
	}
	if err != nil || doc.Services.Validate() != nil {
		return block("sources_invalid")
	}
	dir := resolveDataDir(c.global)
	if err := syncEnrollment(ctx, dir, doc); err != nil {
		if store.IsBusy(err) {
			cycle.registryBusy = true
			return cycle
		}
		cycle.status.Sync.block("favorite_setup_pending")
	}
	if state.Download.Interval == 0 && cycle.status.Sync.Interval == 0 {
		return cycle
	}
	policy, err := rules.Load(dir)
	if err != nil {
		return block("rules_invalid")
	}
	cycle.status.applyPolicy(policy.DownloadConfig())
	dbPath := filepath.Join(dir, "registry.db")
	st, err := store.Open(dbPath)
	if err != nil {
		if store.IsBusy(err) {
			cycle.registryBusy = true
			return cycle
		}
		return block("registry_unavailable")
	}
	cycle.stack = &autoStack{store: st}
	if cycle.status.Sync.Interval > 0 {
		syncer := roundSyncForSources(doc, path, func(format string, args ...any) { log.Printf("rk serve: "+format, args...) })
		if syncer.skipReason != "" {
			cycle.status.Sync.block("fntv_authorization_required")
		} else if aux, err := lifecycle.OpenRegistry(dbPath); err != nil {
			if store.IsBusy(err) {
				cycle.registryBusy = true
				return cycle
			}
			cycle.status.Sync.block("sync_registry_unavailable")
		} else {
			cycle.stack.aux = aux
			cycle.stack.engine = lifecycle.New(st, policy, lifecycle.WithUserStates(aux))
			cycle.sync = func(ctx context.Context) (int, string) { return syncer.run(ctx, cycle.stack) }
		}
	}
	if state.Download.Interval == 0 {
		return cycle
	}
	runner, wiring, err := buildDownloadRunner(downloadWiringDeps{
		Policy: policy, Store: st, DataDir: dir, SourcesPath: path, MediaRoot: opts.autoMediaRoot, Health: cycle.health,
		SavePath: opts.downloadSavePath, Category: opts.downloadCategory,
	})
	cycle.status.applyTargets(wiring.BoundOnly, err)
	if err != nil {
		log.Printf("rk serve: save execution unavailable (%s)", cycle.status.Download.Reason)
		return cycle
	}
	cycle.ops = runner
	return cycle
}

func (s *saveCycle) run(ctx context.Context, check <-chan struct{}, publish func(saveStatus)) {
	slots := 1
	if r, ok := s.ops.(*download.Runner); ok {
		s.ops, slots = download.ForService(r)
	}
	type stage struct {
		name    string
		state   *stageStatus
		next    time.Time
		pending bool
		run     func(context.Context) (int, string)
	}
	executor := &stage{name: "download", state: &s.status.Download, run: func(ctx context.Context) (int, string) {
		result, err := s.ops.RunDue(ctx, 0)
		if err != nil || len(result.Errors) > 0 {
			return result.Advanced, "download_failed"
		}
		return result.Advanced, downloadIssue(result)
	}}
	stages := []*stage{
		{name: "sync", state: &s.status.Sync, run: s.sync},
		{name: "plan", state: &s.status.Plan, run: func(ctx context.Context) (int, string) {
			result, err := s.reports.plan(ctx, s.ops, time.Now())
			if err != nil || len(result.Errors) > 0 {
				return len(result.Created), "plan_failed"
			}
			for _, w := range result.Waiting {
				if w.Reason == "capacity" || w.Reason == "episode_date_pending" {
					return len(result.Created), w.Reason
				}
			}
			return len(result.Created), ""
		}},
		executor,
	}
	round, _ := rklog.EnsureRound(ctx)
	if ctx.Err() == nil && s.status.Download.Interval > 0 {
		result, err := s.ops.Recover(round)
		if err != nil {
			s.status.Download.block("recovery_failed")
			s.status.Plan.block("recovery_failed")
			publish(s.status)
		} else {
			log.Printf("rk serve: download recover ingests=%d reconciled=%d errors=%d", result.Ingests, result.Reconciled, len(result.Errors))
		}
	}
	if ctx.Err() == nil {
		for _, job := range stages {
			if job.state.Interval <= 0 {
				s.health.finish(job.name, *job.state)
			}
		}
	}
	type downloadResult struct {
		count  int
		reason string
	}
	finished := make(chan downloadResult, slots)
	running := 0
	defer func() {
		for running > 0 {
			<-finished
			running--
		}
	}()
	complete := func(job *stage, count int, reason string) {
		if ctx.Err() != nil {
			return
		}
		state := job.state
		now := time.Now()
		state.Count, state.Reason, state.Last = count, reason, now.Unix()
		state.Running = job == executor && running > 0
		if job != executor {
			job.next = now.Add(state.Interval)
		}
		if !job.pending {
			state.Next = job.next.Unix()
		}
		s.health.finish(job.name, *state)
		publish(s.status)
		if reason != "" {
			log.Printf("rk serve: save round %s", reason)
		}
	}
	takeCheck := func() bool {
		select {
		case <-check:
			return true
		default:
			return false
		}
	}
	force := true
	for ctx.Err() == nil {
		force = takeCheck() || force
		now := time.Now()
		recheckAfterRun := false
		var earliest time.Time
		for _, job := range stages {
			state := job.state
			if state.Interval <= 0 || job.run == nil || ctx.Err() != nil {
				continue
			}
			if force || job.pending || !now.Before(job.next) {
				if job == executor && running == slots {
					job.pending = true
					state.Next = 0
					continue
				}
				job.pending = false
				state.Running = true
				state.Next = 0
				if job == executor {
					job.next = time.Now().Add(state.Interval)
					state.Next = job.next.Unix()
				}
				publish(s.status)
				if job == executor {
					recheckAfterRun = slots == 1 && takeCheck()
					running++
					go func(ctx context.Context) {
						count, reason := executor.run(ctx)
						finished <- downloadResult{count, reason}
					}(round)
				} else {
					count, reason := job.run(round)
					complete(job, count, reason)
				}
			}
			if earliest.IsZero() || job.next.Before(earliest) {
				earliest = job.next
			}
		}
		if earliest.IsZero() && running == 0 {
			return
		}
		force = recheckAfterRun
		var timer <-chan time.Time
		var wake *time.Timer
		if !earliest.IsZero() {
			wake = time.NewTimer(time.Until(earliest))
			timer = wake.C
		}
		select {
		case <-ctx.Done():
		case result := <-finished:
			running--
			if running == 0 || result.count != 0 || result.reason != "" {
				complete(executor, result.count, result.reason)
			}
		case <-check:
			force = true
		case <-timer:
		}
		if wake != nil {
			wake.Stop()
		}
		round, _ = rklog.EnsureRound(ctx)
	}
}
