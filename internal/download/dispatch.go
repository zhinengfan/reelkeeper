package download

import (
	"context"
	"sync"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type workKind int

const (
	recoveryWork workKind = iota
	progressWork
	searchWork
	fileWork
	workKinds
)

// ForService gives one save cycle its own in-flight work and round-robin cursor.
// The caller may overlap ticks, but must drain them before closing the store.
func ForService(r *Runner) (*Runner, int) {
	local := *r
	local.service = &dispatch{}
	return &local, int(workKinds)
}

// Check the journal and bindings before planning. RunDue budgets remote
// probes and file work so startup never waits for a large file.
func (r *Runner) checkRecovery(ctx context.Context) (RecoveryReport, error) {
	var report RecoveryReport
	ingests, err := r.pendingIngests(ctx)
	if err != nil {
		return report, err
	}
	ids, err := r.cfg.Store.UnresolvedSubmissions(ctx, true)
	if err != nil {
		return report, err
	}
	for _, ingest := range ingests {
		ids = append(ids, ingest.AttemptID)
	}
	jobs, err := r.cfg.Store.ListJobs(ctx, store.JobFilter{ActiveOnly: true})
	if err != nil {
		return report, err
	}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		_, job, err := r.attemptOwner(ctx, id)
		if err != nil {
			report.Errors = append(report.Errors, err.Error())
		} else if job.State.ClosesCoordinate() {
			jobs = append(jobs, job)
		}
	}
	for _, job := range jobs {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if job.AttemptNo == 0 || job.State == registry.JobCompleted {
			continue
		}
		if _, err := r.forJob(ctx, job); err != nil {
			report.Errors = append(report.Errors, err.Error())
		}
	}
	return report, ctx.Err()
}

func jobKind(job registry.DownloadJob, attempt registry.DownloadAttempt) workKind {
	state := job.State
	if state == registry.JobWaiting && job.ResumeState != nil {
		state = registry.JobState(*job.ResumeState)
	}
	switch state {
	case registry.JobRequested, registry.JobSearching:
		return searchWork
	case registry.JobVerifying, registry.JobIngesting:
		return fileWork
	case registry.JobDownloading:
		if attempt.IsDelivery() {
			if attempt.SubmissionState == registry.SubmissionUnknown {
				return recoveryWork
			}
			return fileWork
		}
	case registry.JobQueued:
		if attempt.SubmissionState == registry.SubmissionSubmitted || attempt.SubmissionState == registry.SubmissionUnknown {
			return recoveryWork
		}
		if attempt.IsDelivery() {
			return fileWork
		}
	}
	return progressWork
}

func attemptKey(a registry.DownloadAttempt) string {
	if a.ExternalID == nil {
		return ""
	}
	return transferLockKey(a.DownloaderKind, a.DownloaderInstanceID, *a.ExternalID)
}

type dispatch struct {
	mu     sync.Mutex
	next   workKind
	cursor [workKinds]int
	active [workKinds]*dueJob
}

func (d *dispatch) busy(candidate *dueJob) bool {
	for _, current := range d.active {
		if current == nil {
			continue
		}
		if (candidate.job.ID != 0 && candidate.job.ID == current.job.ID) ||
			(candidate.resource != "" && candidate.resource == current.resource) {
			return true
		}
	}
	return false
}

func (d *dispatch) reserve(due []dueJob, limit int) []*dueJob {
	var groups [workKinds][]*dueJob
	for i := range due {
		kind := due[i].kind
		groups[kind] = append(groups[kind], &due[i])
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var picked []*dueJob
	// At the default budget of one, rotate both classes and jobs within
	// each class. A failing recovery must not monopolize every recovery tick.
	start := d.next
	for i := workKind(0); i < workKinds && len(picked) < limit; i++ {
		kind := (start + i) % workKinds
		if d.active[kind] != nil {
			continue
		}
		group := groups[kind]
		for j := range group {
			index := (d.cursor[kind] + j) % len(group)
			if d.busy(group[index]) {
				continue
			}
			work := *group[index]
			picked = append(picked, &work)
			d.active[kind] = &work
			d.cursor[kind] = index + 1
			d.next = (kind + 1) % workKinds
			break
		}
	}
	return picked
}

func (d *dispatch) run(ctx context.Context, r *Runner, due []dueJob, limit int, report *RunReport) {
	picked := d.reserve(due, limit)
	results := make([]RunReport, len(picked))
	var wg sync.WaitGroup
	for i, work := range picked {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ctx.Err() == nil {
				if work.recover == nil {
					r.runStep(ctx, work.job, &results[i])
				} else {
					var rec RecoveryReport
					work.recover(ctx, &rec)
					results[i] = RunReport{Advanced: 1, Errors: rec.Errors}
				}
			}
			d.mu.Lock()
			d.active[work.kind] = nil
			d.mu.Unlock()
		}()
	}
	wg.Wait()
	for _, result := range results {
		report.Advanced += result.Advanced
		report.Steps = append(report.Steps, result.Steps...)
		report.Errors = append(report.Errors, result.Errors...)
	}
}

func (r *Runner) withRecovery(ctx context.Context, cfg rules.DownloadRules, active []dueJob, report *RunReport) []dueJob {
	var due []dueJob
	now := r.now()
	ids, err := r.cfg.Store.UnresolvedSubmissions(ctx, true)
	if err != nil {
		report.Errors = append(report.Errors, err.Error())
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return nil
		}
		job, a, ready, err := r.closedProbe(ctx, id, now, cfg.MaxAttempts)
		if err != nil {
			report.Errors = append(report.Errors, err.Error())
			continue
		}
		if !ready || !job.State.ClosesCoordinate() || a.Generation != job.AttemptNo {
			continue
		}
		due = append(due, dueJob{kind: recoveryWork, job: job, resource: attemptKey(a), recover: func(ctx context.Context, report *RecoveryReport) {
			if !a.IsDelivery() {
				unlock, err := r.lockJob(ctx, job)
				if err != nil {
					report.Errors = append(report.Errors, err.Error())
					return
				}
				defer unlock()
			}
			r.reconcileAttempt(ctx, job, a, now, report)
		}})
	}
	for _, bound := range r.selectionRunners() {
		hashes, err := r.cfg.Store.PendingSelections(ctx, bound.cfg.AdapterKind, bound.cfg.AdapterInstanceID)
		if err != nil {
			report.Errors = append(report.Errors, err.Error())
			continue
		}
		for _, hash := range hashes {
			key := transferLockKey(bound.cfg.AdapterKind, bound.cfg.AdapterInstanceID, hash)
			due = append(due, dueJob{kind: recoveryWork, resource: key, recover: func(ctx context.Context, report *RecoveryReport) {
				if err := bound.retrySelection(ctx, hash); err != nil {
					report.Errors = append(report.Errors, selectionReason(err))
				}
			}})
		}
	}
	ingests, err := r.pendingIngests(ctx)
	if err != nil {
		report.Errors = append(report.Errors, err.Error())
	}
	for _, ingest := range ingests {
		if ctx.Err() != nil {
			return nil
		}
		a, job, err := r.attemptOwner(ctx, ingest.AttemptID)
		if err != nil {
			report.Errors = append(report.Errors, err.Error())
			continue
		}
		work := dueJob{kind: recoveryWork, job: job, resource: attemptKey(a), recover: func(ctx context.Context, report *RecoveryReport) {
			r.reconcileIngest(ctx, job, a, ingest, report)
		}}
		if job.State.ClosesCoordinate() {
			due = append(due, work)
		} else if ingest.State == registry.IngestCommitted && a.Generation == job.AttemptNo {
			// A crash after commit can leave the job active. Replace its normal
			// step only if due, even if the original downloader is no longer bound.
			for i, step := range active {
				if step.job.ID == job.ID && step.job.Version == job.Version {
					active[i] = work
					break
				}
			}
		}
	}
	return append(due, active...)
}
