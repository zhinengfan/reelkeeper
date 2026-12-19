package play

import (
	"context"
	"slices"
	"sync/atomic"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

const (
	taskPending int32 = iota
	taskRunning
	taskDone
	taskDoneCanceled
	taskDoneNotAttempted
)

type probeTask struct {
	line      candidateLine
	phase     atomic.Int32
	outcome   lineMetrics
	collected bool
}

type siteState struct {
	ready     []int
	pending   int
	indices   []int
	plan      mirrorPlan
	remaining []int
}

type selectionRound struct {
	srv               *Server
	ctx               context.Context
	target            startupTarget
	rules             config.PlaybackRules
	sites             map[string]*siteState
	tasks             []*probeTask
	rotation          []*siteState
	cursor            int
	active, expanding int
	results           chan *probeTask
	expanded          chan mirrorExpansion
	cmsSlots          chan struct{}
	metrics           []lineMetrics
	failures          []siteFailure
}

func (s *Server) measureAllWithDiagnostics(ctx context.Context, target startupTarget, lines []candidateLine, rules config.PlaybackRules) ([]lineMetrics, []siteFailure, selectionDiagnostics) {
	ctx, cancel := context.WithCancel(ctx)
	r := selectionRound{
		srv: s, ctx: ctx, target: target, rules: rules,
		sites:    make(map[string]*siteState),
		results:  make(chan *probeTask, rules.MediaConcurrency),
		expanded: make(chan mirrorExpansion, len(lines)),
		cmsSlots: make(chan struct{}, rules.CMSConcurrency),
	}
	for _, line := range lines {
		if r.sites[line.Site] == nil {
			r.sites[line.Site] = &siteState{}
			r.rotation = append(r.rotation, r.sites[line.Site])
		}
		state := r.sites[line.Site]
		task := &probeTask{line: line}
		r.tasks = append(r.tasks, task)
		if _, ok := s.lineConfig(line); !ok {
			r.failures = append(r.failures, siteFailure{
				Site: line.Site, VodID: line.VodID, Endpoint: cms.EndpointToken(line.Endpoint),
				Stage: failStageProbe, Class: failClassNoSites, Detail: "CMS endpoint absent from current site configuration",
			})
			task.phase.Store(taskDoneNotAttempted)
			continue
		}
		state.pending++
		state.ready = append(state.ready, len(r.tasks)-1)
	}
	diag := r.run()
	cancel()
	r.drain()
	r.settle(&diag)
	return r.metrics, r.failures, diag
}

func (r *selectionRound) nextReady() (int, bool) {
	for range r.rotation {
		state := r.rotation[r.cursor]
		r.cursor = (r.cursor + 1) % len(r.rotation)
		if len(state.ready) > 0 {
			id := state.ready[0]
			state.ready = state.ready[1:]
			return id, true
		}
	}
	return 0, false
}

func (r *selectionRound) run() selectionDiagnostics {
	diag := selectionDiagnostics{StopReason: stopReasonAllAttempted}
	var settle <-chan time.Time
	var quorumAt time.Time
	for {
		if r.ctx.Err() != nil {
			diag.StopReason = stopReasonBudget
			return diag
		}
		for settle == nil && r.active < r.rules.MediaConcurrency {
			id, ok := r.nextReady()
			if !ok {
				break
			}
			task := r.tasks[id]
			r.active++
			go r.probe(task, id)
		}
		if r.active+r.expanding == 0 {
			return diag
		}
		select {
		case <-r.ctx.Done():
			diag.StopReason = stopReasonBudget
			return diag
		case <-settle:
			diag.SettleMS = time.Since(quorumAt).Milliseconds()
			return diag
		case detail := <-r.expanded:
			state := r.collectExpansion(detail)
			if settle == nil && r.ctx.Err() == nil {
				r.nextMirror(state)
			}
		case task := <-r.results:
			r.collect(task)
			if settle != nil || r.ctx.Err() != nil {
				continue
			}
			if r.quorumReady() {
				diag.VerifiedQuorum = DefaultVerifiedQuorum
				diag.StopReason = stopReasonQuorum
				quorumAt = time.Now()
				timer := time.NewTimer(DefaultSettleWindow)
				defer timer.Stop()
				settle = timer.C
				continue
			}
			state := r.sites[task.line.Site]
			if task.line.MirrorOf.API != "" {
				if accepted, _ := r.srv.rankLines([]lineMetrics{task.outcome}); len(accepted) == 0 {
					r.nextMirror(state)
				}
				continue
			}
			state.indices = append(state.indices, len(r.metrics)-1)
			state.pending--
			if state.pending == 0 {
				state.plan = r.srv.planMirrors(r.metrics, state.indices)
				r.nextMirror(state)
			}
		}
	}
}

func (r *selectionRound) nextMirror(state *siteState) {
	if len(state.remaining) > 0 {
		state.ready = state.remaining[:1]
		state.remaining = state.remaining[1:]
		return
	}
	if len(state.plan.peers) == 0 {
		return
	}
	endpoint := state.plan.peers[0]
	state.plan.peers = state.plan.peers[1:]
	plan := state.plan
	r.expanding++
	go func() {
		select {
		case r.cmsSlots <- struct{}{}:
			defer func() { <-r.cmsSlots }()
			r.expanded <- r.srv.expandMirror(r.ctx, r.target, plan, endpoint, r.rules)
		case <-r.ctx.Done():
			failure := siteFailure{
				Site: plan.source.Site, VodID: plan.source.VodID, Endpoint: cms.EndpointToken(endpoint),
				Stage: failStageSearch, Class: classifyContext(r.ctx), Detail: "mirror details exceeded CMS admission budget",
			}
			r.expanded <- mirrorExpansion{site: plan.source.Site, failures: []siteFailure{failure}}
		}
	}()
}

func (r *selectionRound) probe(task *probeTask, id int) {
	line := task.line
	cfg, ok := r.srv.lineConfig(line)
	switch {
	case r.ctx.Err() != nil:
		task.phase.Store(taskDoneNotAttempted)
	case !ok:
		task.outcome = lineMetrics{
			Line: line, StartupRejected: true, FailureStage: failStageMatch,
			FailureClass: failClassIDSpaceUnconfirmed, FailureDetail: "shared vod_id endpoint became ineligible during media probe",
		}
		task.phase.Store(taskDone)
	default:
		task.phase.Store(taskRunning)
		metric, canceled := r.srv.probeStartup(r.ctx, cfg, r.target, line)
		task.outcome = requireMirrorSample(metric)
		if canceled {
			task.phase.Store(taskDoneCanceled)
		} else {
			task.phase.Store(taskDone)
		}
	}
	probeSendHook(r.ctx, id)
	r.results <- task
}

func (r *selectionRound) collect(task *probeTask) {
	r.active--
	task.collected = true
	if task.phase.Load() != taskDoneNotAttempted {
		r.metrics = append(r.metrics, task.outcome)
	}
}

func (r *selectionRound) settle(diag *selectionDiagnostics) {
	for _, task := range r.tasks {
		phase := task.phase.Load()
		if !task.collected && phase == taskDone {
			r.metrics = append(r.metrics, task.outcome)
		}
		label := candidateLabel(task.line)
		if task.line.MirrorOf.API != "" {
			label += "/mirror"
		}
		switch phase {
		case taskPending, taskDoneNotAttempted:
			if !slices.Contains(diag.NotAttempted, label) {
				diag.NotAttempted = append(diag.NotAttempted, label)
			}
		case taskRunning, taskDoneCanceled:
			if !slices.Contains(diag.CanceledProbes, label) {
				diag.CanceledProbes = append(diag.CanceledProbes, label)
			}
		}
	}
	r.metrics = slices.DeleteFunc(r.metrics, func(m lineMetrics) bool { return m.FailureClass == failClassCanceled })
}

func (r *selectionRound) quorumReady() bool {
	states := make(map[string]lineState, len(r.metrics))
	var eligible []lineMetrics
	for _, item := range r.metrics {
		if _, ok := r.srv.lineConfig(item.Line); !ok || item.FailureClass == failClassCanceled {
			continue
		}
		states[lineMemoryKey(item.Line)] = r.srv.lineState(item.Line)
		eligible = append(eligible, item)
	}
	return verifiedQuorumCount(eligible, states, r.rules, len(r.sites) == 1) >= DefaultVerifiedQuorum
}

func (r *selectionRound) collectExpansion(detail mirrorExpansion) *siteState {
	r.expanding--
	r.failures = append(r.failures, detail.failures...)
	state := r.sites[detail.site]
	for _, line := range detail.lines {
		state.remaining = append(state.remaining, len(r.tasks))
		r.tasks = append(r.tasks, &probeTask{line: line})
	}
	return state
}

func (r *selectionRound) drain() {
	for r.active+r.expanding > 0 {
		if r.target.flights == nil && len(r.results) == 0 && len(r.expanded) == 0 {
			return
		}
		select {
		case task := <-r.results:
			r.collect(task)
		case detail := <-r.expanded:
			r.collectExpansion(detail)
		}
	}
}
