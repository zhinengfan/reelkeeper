package download

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type dueJob struct {
	job      registry.DownloadJob
	at       time.Time
	kind     workKind
	resource string
	recover  func(context.Context, *RecoveryReport)
}

func (r *Runner) RunDue(ctx context.Context, limit int) (RunReport, error) {
	if err := r.cfg.Store.CheckDispatch(); err != nil {
		return RunReport{}, err
	}
	// One executor tick is one round: stamp it so every transition line of the
	// tick shares an id. A caller that already stamped the round (`rk auto`
	// does) keeps its id.
	ctx, _ = rklog.EnsureRound(ctx)
	report := RunReport{}
	policy, err := r.cfg.Policy.CurrentPolicy()
	if err != nil {
		return report, err
	}
	cfg := policy.DownloadConfig().Effective()
	if limit <= 0 || limit > cfg.MaxTasksPerRound {
		limit = cfg.MaxTasksPerRound
	}
	if r.service == nil {
		report.Errors = append(report.Errors, r.recoverSelections(ctx)...)
	}
	due, err := r.dueJobs(ctx, cfg, &report)
	if err != nil {
		return report, err
	}
	if r.service != nil {
		due = r.withRecovery(ctx, cfg, due, &report)
		r.service.run(ctx, r, due, limit, &report)
	} else {
		for _, candidate := range due {
			if report.Advanced >= limit || ctx.Err() != nil {
				break
			}
			r.runStep(ctx, candidate.job, &report)
		}
	}
	return report, ctx.Err()
}

func (r *Runner) dueJobs(ctx context.Context, cfg rules.DownloadRules, report *RunReport) ([]dueJob, error) {
	now := r.now()
	unlock, err := r.cfg.Locks.LockScheduler(ctx)
	if err != nil {
		return nil, err
	}
	jobs, err := r.cfg.Store.ListJobs(ctx, store.JobFilter{ActiveOnly: true})
	unlock()
	if err != nil {
		return nil, fmt.Errorf("download: list due jobs: %w", err)
	}
	var due []dueJob
	for _, job := range jobs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		at := time.Unix(job.UpdatedAt, 0)
		if at.After(now) {
			at = now
		}
		if job.State == registry.JobWaiting {
			if job.Paused() || job.NextAttemptAt == nil {
				continue
			}
			at = time.Unix(*job.NextAttemptAt, 0)
			if at.After(now) {
				continue
			}
		}
		var a registry.DownloadAttempt
		if job.State == registry.JobDownloading || r.service != nil && job.AttemptNo > 0 {
			attempts, err := r.cfg.Store.ListAttempts(ctx, job.ID)
			if err != nil {
				report.Errors = append(report.Errors, err.Error())
				continue
			}
			if len(attempts) > 0 && attempts[0].Generation == job.AttemptNo {
				a = attempts[0]
			}
			if job.State == registry.JobDownloading && a.StallSince != nil && a.LastSeenAt != nil {
				at = time.Unix(*a.LastSeenAt, 0).Add(cfg.PollInterval)
				if stall := time.Unix(*a.StallSince, 0).Add(cfg.StallAfter); stall.Before(at) {
					at = stall
				}
			}
		}
		if !at.After(now) {
			due = append(due, dueJob{job: job, at: at, kind: jobKind(job, a), resource: attemptKey(a)})
		}
	}
	sort.SliceStable(due, func(i, j int) bool {
		if due[i].at.Equal(due[j].at) {
			return due[i].job.State == registry.JobQueued && due[j].job.State != registry.JobQueued
		}
		return due[i].at.Before(due[j].at)
	})
	return due, nil
}

func (r *Runner) runStep(ctx context.Context, job registry.DownloadJob, report *RunReport) {
	_, step, err := r.stepJob(ctx, job, nil)
	if r.service == nil && errors.Is(err, store.ErrVersionConflict) && job.State == registry.JobRequested {
		current, readErr := r.cfg.Store.GetJob(ctx, job.ID)
		if readErr != nil {
			report.Errors = append(report.Errors, readErr.Error())
			return
		}
		if current.Version == job.Version+1 && current.State == registry.JobSearching && current.AttemptNo == job.AttemptNo {
			_, step, err = r.stepJob(ctx, current, nil)
		}
	}
	if errors.Is(err, store.ErrVersionConflict) && step.Reason == "job_busy" {
		return
	}
	report.Advanced++
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("job %d: %v", job.ID, err))
	}
	report.Steps = append(report.Steps, step)
}

func (r *Runner) stepJob(ctx context.Context, job registry.DownloadJob, scope []int64) (registry.DownloadJob, JobStep, error) {
	unlock, err := r.lockJob(ctx, job)
	if err != nil {
		return job, JobStep{JobID: job.ID, From: job.State, To: job.State, Reason: "job_busy"}, err
	}
	defer unlock()
	out, reason, err := r.advanceOne(ctx, job, scope...)
	return out, JobStep{JobID: job.ID, From: job.State, To: out.State, Reason: reason}, err
}

func (r *Runner) resumeWaiting(ctx context.Context, job registry.DownloadJob) (registry.DownloadJob, string, error) {
	if job.ResumeState == nil {
		return job, "waiting", fmt.Errorf("download: waiting job has no resume_state")
	}
	resume := registry.JobState(*job.ResumeState)
	if resume == registry.JobIngesting {
		return r.advanceIngesting(ctx, job)
	}
	if resume == registry.JobQueued || resume == registry.JobDownloading || resume == registry.JobVerifying {
		attempt, err := r.latestAttempt(ctx, job.ID)
		if err != nil {
			return job, "attempt", err
		}
		if _, _, err := r.authorizeAttempt(ctx, job, attempt); err != nil {
			if resume == registry.JobQueued && !attempt.IsDelivery() {
				return r.queuedDenial(ctx, job, attempt, err)
			}
			return r.authorizationFailure(ctx, job, err)
		}
	} else if _, err := r.authorize(ctx, job); err != nil {
		return r.authorizationFailure(ctx, job, err)
	}
	out, err := r.transition(ctx, job, resume, registry.JobTransition{})
	return out, "resume", err
}

func (r *Runner) advanceOne(ctx context.Context, job registry.DownloadJob, scope ...int64) (registry.DownloadJob, string, error) {
	if job.State.ClosesCoordinate() {
		return job, "terminal", nil
	}
	if job.Paused() || job.State == registry.JobWaiting && job.NextAttemptAt != nil && time.Unix(*job.NextAttemptAt, 0).After(r.now()) {
		return job, "waiting", nil
	}
	bound, err := r.forJob(ctx, job)
	if err != nil {
		if !errors.Is(err, errTarget) {
			return job, "binding", err
		}
		if _, denial := r.authorize(ctx, job); deniedGrant(denial) {
			return r.authorizationFailure(ctx, job, denial)
		}
		return r.waitForAttemptTarget(ctx, job)
	}
	r = bound
	switch job.State {
	case registry.JobWaiting:
		return r.resumeWaiting(ctx, job)
	case registry.JobRequested:
		if _, err := r.authorize(ctx, job); err != nil {
			return r.authorizationFailure(ctx, job, err)
		}
		out, err := r.transition(ctx, job, registry.JobSearching, registry.JobTransition{})
		return out, "searching", err
	case registry.JobSearching:
		return r.advanceSearching(ctx, job, scope...)
	case registry.JobQueued:
		if r.delivery != nil {
			return r.advanceDelivery(ctx, job)
		}
		return r.advanceQueued(ctx, job)
	case registry.JobDownloading:
		if r.delivery != nil {
			return r.advanceDelivery(ctx, job)
		}
		return r.advanceDownloading(ctx, job)
	case registry.JobVerifying:
		return r.advanceVerifying(ctx, job)
	case registry.JobIngesting:
		return r.advanceIngesting(ctx, job)
	default:
		return job, "terminal", nil
	}
}

func (r *Runner) pendingIngests(ctx context.Context) ([]registry.LibraryIngest, error) {
	ingests, err := r.cfg.Store.ListIngests(ctx, store.IngestFilter{States: []registry.IngestState{
		registry.IngestPrepared, registry.IngestPublished, registry.IngestRollingBack, registry.IngestCommitted,
	}})
	if err != nil {
		return nil, err
	}
	pending := ingests[:0]
	for _, ingest := range ingests {
		if ingest.State == registry.IngestCommitted && ingest.CleanedAt != nil && (ingest.ScanNotifiedAt != nil || r.cfg.ScanNotifier == nil) {
			continue
		}
		pending = append(pending, ingest)
	}
	return pending, nil
}

func (r *Runner) attemptOwner(ctx context.Context, id int64) (registry.DownloadAttempt, registry.DownloadJob, error) {
	a, err := r.cfg.Store.GetAttempt(ctx, id)
	if err != nil {
		return a, registry.DownloadJob{}, err
	}
	job, err := r.cfg.Store.GetJob(ctx, a.JobID)
	return a, job, err
}

func (r *Runner) reconcileIngest(ctx context.Context, job registry.DownloadJob, attempt registry.DownloadAttempt, ingest registry.LibraryIngest, report *RecoveryReport) {
	bound, bindErr := r.forJob(ctx, job)
	if bindErr != nil {
		if ingest.State != registry.IngestCommitted {
			report.Errors = append(report.Errors, bindErr.Error())
			return
		}
		bound = r
	}
	if err := bound.resumeRecordedIngest(ctx, job, attempt, ingest); err != nil {
		report.Errors = append(report.Errors, err.Error())
	} else {
		report.Ingests++
	}
}

func (r *Runner) Recover(ctx context.Context) (RecoveryReport, error) {
	if err := r.cfg.Store.CheckDispatch(); err != nil {
		return RecoveryReport{}, err
	}
	// A recovery pass is one round for the executor; it shares the id when the
	// caller already stamped one (the serve tick recovers then runs due in one).
	ctx, _ = rklog.EnsureRound(ctx)
	report := RecoveryReport{}
	if r.service != nil {
		return r.checkRecovery(ctx)
	}
	r.reconcileClosed(ctx, &report)
	report.Errors = append(report.Errors, r.recoverSelections(ctx)...)
	ingests, err := r.pendingIngests(ctx)
	if err != nil {
		return report, err
	}
	for _, ingest := range ingests {
		attempt, job, err := r.attemptOwner(ctx, ingest.AttemptID)
		if err != nil {
			report.Errors = append(report.Errors, err.Error())
			continue
		}
		r.reconcileIngest(ctx, job, attempt, ingest, &report)
	}
	jobs, err := r.cfg.Store.ListJobs(ctx, store.JobFilter{ActiveOnly: true})
	if err != nil {
		return report, err
	}
	sort.SliceStable(jobs, func(i, j int) bool { return jobs[i].ID < jobs[j].ID })
	for _, job := range jobs {
		if job.State == registry.JobRequested || job.State == registry.JobWaiting {
			continue
		}
		if job.State == registry.JobSearching {
			resume, err := r.resumableAttempt(ctx, job)
			if err != nil {
				report.Errors = append(report.Errors, err.Error())
				continue
			}
			if !resume {
				continue
			}
			if _, err := r.transition(ctx, job, registry.JobQueued, registry.JobTransition{}); err != nil {
				report.Errors = append(report.Errors, err.Error())
			}
			continue
		}
		if job.State == registry.JobIngesting {
			continue
		}
		if job.State == registry.JobQueued || job.State == registry.JobDownloading {
			a, err := r.latestAttempt(ctx, job.ID)
			if err != nil {
				report.Errors = append(report.Errors, err.Error())
				continue
			}
			if a.IsDelivery() {
				continue
			}
			c, err := attemptCandidate(a)
			if err != nil {
				report.Errors = append(report.Errors, err.Error())
				continue
			}
			if c.Selective && a.SubmittedAt == nil {
				continue
			}
		}
		if _, _, err := r.stepJob(ctx, job, nil); err != nil {
			report.Errors = append(report.Errors, err.Error())
		} else {
			report.Reconciled++
		}
	}
	return report, nil
}

func (r *Runner) recoverIngest(ctx context.Context, job registry.DownloadJob, attempt registry.DownloadAttempt, ingest registry.LibraryIngest) (registry.DownloadJob, string, error) {
	switch ingest.State {
	case registry.IngestPrepared:
		return r.publishIngest(ctx, job, attempt, ingest)
	case registry.IngestPublished:
		return r.commitIngest(ctx, job, attempt, ingest)
	case registry.IngestRollingBack, registry.IngestRolledBack:
		return r.rollbackIngest(ctx, job, ingest)
	case registry.IngestCommitted:
		return r.finishCommitted(ctx, job, ingest)
	default:
		return job, "ingest_state", fmt.Errorf("download: recover unknown ingest state %s", ingest.State)
	}
}

func (r *Runner) Cancel(ctx context.Context, jobID, expectedVersion int64) (registry.DownloadJob, error) {
	if err := r.cfg.Store.CheckDispatch(); err != nil {
		return registry.DownloadJob{}, err
	}
	job, err := r.cfg.Store.GetJob(ctx, jobID)
	if err != nil {
		return registry.DownloadJob{}, err
	}
	if job.Version != expectedVersion {
		return job, fmt.Errorf("cancel download job %d version %d (want %d): %w", job.ID, job.Version, expectedVersion, store.ErrVersionConflict)
	}
	if job.State == registry.JobCompleted {
		return job, nil
	}
	if job.AttemptNo > 0 {
		unlock, err := r.lockJob(ctx, job)
		if err != nil {
			return job, err
		}
		defer unlock()
	}
	attempts, err := r.cfg.Store.ListAttempts(ctx, jobID)
	if err != nil {
		return job, err
	}
	bound, bindErr := r.forJob(ctx, job)
	if bindErr == nil {
		r = bound
	}
	alreadyCanceled := job.State == registry.JobCanceled
	var ingests []registry.LibraryIngest
	if len(attempts) > 0 {
		ingests, err = r.cfg.Store.ListIngests(ctx, store.IngestFilter{AttemptID: attempts[0].ID})
		if err != nil {
			return job, err
		}
		if !alreadyCanceled && len(ingests) > 0 && ingests[0].State == registry.IngestCommitted {
			finished, _, err := r.finishCommitted(ctx, job, ingests[0])
			return finished, err
		}
		if len(ingests) == 0 {
			if err := r.removeUnpreparedStaging(ctx, job, attempts[0]); err != nil {
				return job, err
			}
		}
	}
	if !alreadyCanceled {
		job, err = r.transition(ctx, job, registry.JobCanceled, registry.JobTransition{})
		if err != nil {
			return job, err
		}
	}
	if len(ingests) > 0 && ingests[0].State != registry.IngestRolledBack {
		job, _, err = r.recoverIngest(ctx, job, attempts[0], ingests[0])
		if err != nil {
			return job, err
		}
	}
	if len(attempts) > 0 && attempts[0].ExternalID != nil {
		a := attempts[0]
		if alreadyCanceled && (a.FailureClass == nil || *a.FailureClass != "selection_pending") {
			return job, nil
		}
		c, _ := attemptCandidate(a)
		if c.Selective {
			if bindErr != nil || !r.matchesAttemptTarget(a) {
				return job, ErrSelectionPending
			}
			if err := r.releaseSelection(ctx, *a.ExternalID); err != nil {
				return job, fmt.Errorf("%w: %s", ErrSelectionPending, selectionReason(err))
			}
		}
	}
	return job, nil
}

// Before PrepareIngest the ledger owns verified and held staging evidence.
// Clean it before recording cancellation so a restarted runner can retry the
// operation without leaving a staged file attached to a terminal job.
func (r *Runner) removeUnpreparedStaging(ctx context.Context, job registry.DownloadJob, attempt registry.DownloadAttempt) error {
	if job.Season == nil || job.Episode == nil {
		return nil
	}
	ledger, err := r.ledgerFor(ctx, attempt.ID, job)
	if err != nil {
		return err
	}
	if (ledger.State != registry.AttemptEpisodeVerified && ledger.State != registry.AttemptEpisodePlanned) || ledger.SourceRelPath == nil || ledger.Bytes == nil || ledger.SHA256 == nil {
		return nil
	}
	rel := filepath.Join(fmt.Sprintf("job-%d-attempt-%d", job.ID, attempt.ID), filepath.Base(*ledger.SourceRelPath))
	path := filepath.Join(r.cfg.StagingDir, rel)
	stageDir, err := os.Lstat(filepath.Dir(path))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !stageDir.IsDir() || stageDir.Mode().Perm() != 0o700 {
		return fmt.Errorf("download: refusing to remove unprepared staging outside a private directory")
	}
	_, dev, ino, err := regularIdentity(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	path, err = sourcePathUnderRoot(r.cfg.StagingDir, rel)
	if err != nil {
		return err
	}
	if err := removeExactFile(path, dev, ino, *ledger.Bytes, *ledger.SHA256); err != nil {
		return err
	}
	return libraryfile.SyncDir(filepath.Dir(path))
}

func (r *Runner) resumeRecordedIngest(ctx context.Context, job registry.DownloadJob, attempt registry.DownloadAttempt, prev registry.LibraryIngest) error {
	unlock, err := r.lockJob(ctx, job)
	if err != nil {
		return err
	}
	defer unlock()
	current, err := r.cfg.Store.GetIngest(ctx, prev.ID)
	if err != nil {
		return err
	}
	if current.Version != prev.Version || job.Paused() {
		return nil
	}
	_, _, err = r.recoverIngest(ctx, job, attempt, current)
	return err
}
