package download

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func torrentStopped(state string) bool {
	switch strings.ToLower(state) {
	case "stoppeddl", "stoppedup", "pauseddl", "pausedup":
		return true
	}
	return false
}

func torrentRunning(state string) bool {
	switch strings.ToLower(state) {
	case "downloading", "uploading", "stalleddl", "stalledup", "queueddl", "queuedup", "forceddl", "forcedup":
		return true
	}
	return false
}

func (t *transfer) remember(ctx context.Context, phase string, files []ExternalFile) error {
	digest := fileFingerprint(files)
	if t.row.SelectionState == phase && t.row.SelectionHash == digest {
		return nil
	}
	if err := t.runner.cfg.Store.SetTorrentSelection(ctx, t.row, phase, digest); err != nil {
		return err
	}
	t.row.SelectionState, t.row.SelectionHash = phase, digest
	return nil
}

func (t *transfer) inspect(ctx context.Context) (ExternalState, error) {
	state, found, err := t.runner.cfg.Adapter.Inspect(ctx, t.handle)
	if err != nil {
		return state, err
	}
	if !found {
		return state, selectionError("torrent_missing")
	}
	if !t.owns(state) {
		return state, unowned
	}
	// A canceled owner and its queued siblings need the same evidence
	// for a pending command, even when the add is already visible.
	switch t.row.SelectionState {
	case "starting":
		if !torrentRunning(state.State) {
			return state, unconfirmed
		}
	case "selecting", "stopping":
		if !torrentStopped(state.State) {
			return state, unconfirmed
		}
	default:
		return state, nil
	}
	_, err = t.readFiles(ctx)
	return state, err
}

var commandRejected = errors.New("selection command not sent")

func (t *transfer) restoreSelection(ctx context.Context, phase string, files []ExternalFile) error {
	if err := t.remember(context.WithoutCancel(ctx), phase, files); err != nil {
		return err
	}
	return commandRejected
}

// A missing reply can follow a successful write. Check the actual state
// before deciding whether a write failed, never repeat an uncertain start.
func (t *transfer) setRunning(ctx context.Context, start bool, files []ExternalFile) (ExternalState, error) {
	previous := t.row.SelectionState
	phase, confirmed := "stopping", "adjusting"
	if start {
		phase, confirmed = "starting", "running"
	}
	if err := t.remember(ctx, phase, files); err != nil {
		return ExternalState{}, err
	}
	if err := t.runner.cfg.Store.CheckDispatch(); err != nil {
		return ExternalState{}, err
	}
	var requestErr error
	if start {
		requestErr = t.driver.Start(ctx, t.handle)
	} else {
		requestErr = t.driver.Stop(ctx, t.handle)
	}
	if errors.Is(requestErr, bt.ErrCommandNotSent) {
		return ExternalState{}, t.restoreSelection(ctx, previous, files)
	}
	state, err := t.inspect(ctx)
	if err != nil {
		return state, errors.Join(err, requestErr)
	}
	return state, t.remember(ctx, confirmed, files)
}

func (t *transfer) setPriority(ctx context.Context, files []ExternalFile, wanted map[string]bool, priority int) error {
	next := slices.Clone(files)
	var ids []int
	for i, f := range files {
		if f.Priority != priority && wanted[f.Name] == (priority == 1) {
			next[i].Priority = priority
			ids = append(ids, f.Index)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	previous := t.row.SelectionState
	phase := previous
	if phase == "staged" {
		phase = "selecting"
	}
	if err := t.remember(ctx, phase, next); err != nil {
		return err
	}
	if err := t.runner.cfg.Store.CheckDispatch(); err != nil {
		return err
	}
	writeErr := t.driver.SetFilePriority(ctx, t.handle, ids, priority)
	if errors.Is(writeErr, bt.ErrCommandNotSent) {
		return t.restoreSelection(ctx, previous, files)
	}
	_, readErr := t.readFiles(ctx)
	// Only an acknowledged but ignored selection may use the stopped-add fallback.
	if readErr == nil || writeErr == nil && errors.Is(readErr, changedSelection) {
		if err := t.remember(ctx, previous, next); err != nil {
			return err
		}
	}
	if readErr != nil {
		return errors.Join(unconfirmed, readErr, writeErr)
	}
	copy(files, next)
	return nil
}

func (t *transfer) reconcile(ctx context.Context, state ExternalState, launch bool) (ExternalState, error) {
	if !t.owns(state) {
		return state, unowned
	}
	ok, err := t.driver.SelectionSupported(ctx)
	if err != nil || !ok {
		return state, selectionError("file_selection_unavailable")
	}
	files, err := t.readFiles(ctx)
	if err != nil {
		return state, err
	}
	stopped := torrentStopped(state.State)
	switch t.row.SelectionState {
	case "running":
		if stopped {
			return state, pausedSelection
		}
		if !torrentRunning(state.State) {
			return state, unconfirmed
		}
	case "starting":
		if !torrentRunning(state.State) {
			return state, unconfirmed
		}
		if err := t.remember(ctx, "running", files); err != nil {
			return state, err
		}
	case "stopping", "adjusting", "staged", "selecting", "stopped":
		if !stopped {
			return state, unconfirmed
		}
		phase := t.row.SelectionState
		if phase == "stopping" {
			phase = "adjusting"
		} else if phase == "selecting" {
			phase = "staged"
		}
		if err := t.remember(ctx, phase, files); err != nil {
			return state, err
		}
	default:
		return state, unconfirmed
	}
	firstStart := launch && t.row.SelectionState == "staged"
	wanted, err := t.wanted(ctx, files, firstStart)
	if err != nil {
		return state, err
	}
	t.requested = wanted
	adding := false
	for _, f := range files {
		if wanted[f.Name] && f.Priority == 0 {
			if launch {
				adding = true
			} else {
				delete(wanted, f.Name)
			}
		}
	}
	if !stopped && adding {
		if err := t.checkSpace(ctx, files); err != nil {
			return state, err
		}
	}
	if !stopped && (adding || len(wanted) == 0) {
		state, err = t.setRunning(ctx, false, files)
		if err != nil {
			return state, err
		}
		stopped = true
	}
	if err := t.setPriority(ctx, files, wanted, 0); err != nil {
		return state, err
	}
	if adding {
		if err := t.setPriority(ctx, files, wanted, 1); err != nil {
			return state, err
		}
	}
	if len(wanted) == 0 {
		return state, t.remember(ctx, "stopped", files)
	}
	// Cancel may need to restore siblings after our own stop for reselection.
	if !stopped || (!launch && t.row.SelectionState != "adjusting") {
		return state, nil
	}
	if err := t.runner.hook(ctx, "selection_before_start", map[string]any{"torrent_id": t.row.ID}); err != nil {
		return state, err
	}
	state, err = t.inspect(ctx)
	if err != nil {
		return state, err
	}
	if !torrentStopped(state.State) {
		return state, unconfirmed
	}
	files, err = t.readFiles(ctx)
	if err != nil {
		return state, err
	}
	current, err := t.wanted(ctx, files, firstStart)
	if err != nil {
		return state, err
	}
	if !maps.Equal(current, wanted) {
		return state, selectionError("authorization_changed")
	}
	for _, f := range files {
		if (f.Priority == 1) != wanted[f.Name] {
			return state, unconfirmed
		}
	}
	if err := t.checkSpace(ctx, files); err != nil {
		return state, err
	}
	return t.setRunning(ctx, true, files)
}

func (t *transfer) checkSpace(ctx context.Context, files []ExternalFile) error {
	policy, err := t.runner.cfg.Policy.CurrentPolicy()
	if err != nil {
		return err
	}
	cfg := policy.DownloadConfig().Effective()
	var total int64
	for _, f := range files {
		total += f.Size
	}
	if total > cfg.MaxPackBytes() {
		return selectionError("size_over_cap")
	}
	if err := t.runner.checkPublication(); err != nil {
		return selectionError("staging_filesystem")
	}
	capacity, err := t.runner.transferCapacity(ctx, cfg, t.handle.ID)
	if err != nil {
		return err
	}
	if !capacity.Sufficient {
		return selectionError("capacity_candidate")
	}
	return nil
}

func (t *transfer) mayAbandonStagedSelection(state ExternalState) bool {
	if t == nil || t.row.SelectionState != "staged" || !torrentStopped(state.State) || !t.owns(state) {
		return false
	}
	// Once the add is confirmed, only finish a rejection already in progress.
	// A later mismatch can be a manual edit in the downloader.
	return t.row.Ownership == registry.TorrentOwnershipUnresolved || slices.ContainsFunc(t.bindings, func(b store.TorrentBinding) bool {
		return b.SelectionPending && b.LedgerState == registry.AttemptEpisodeRejected
	})
}

func (t *transfer) commandPending() bool {
	return t.row.SelectionState == "starting" || t.row.SelectionState == "selecting" || t.row.SelectionState == "stopping"
}

func (r *Runner) confirmSelected(ctx context.Context, job registry.DownloadJob, attempt registry.DownloadAttempt, state ExternalState) (registry.DownloadJob, string, error) {
	observed := state
	t, err := r.loadTransfer(ctx, *attempt.ExternalID)
	if err == nil {
		state, err = t.reconcile(ctx, state, true)
	}
	if err == nil {
		var files []ExternalFile
		files, err = t.readFiles(ctx)
		if err == nil {
			return t.confirmBindings(ctx, job, state, files)
		}
	}
	reason := selectionReason(err)
	if errors.Is(err, store.ErrVersionConflict) || errors.Is(err, store.ErrMaintenance) {
		return job, reason, err
	}
	if t != nil && t.commandPending() {
		if id := t.unconfirmedAdd(); id != 0 {
			owner, loadErr := r.cfg.Store.GetAttempt(ctx, id)
			if loadErr != nil {
				return job, "attempt", loadErr
			}
			return r.awaitReceipt(ctx, job, owner, string(unconfirmed))
		}
		return t.waitForSelection(ctx, job, string(unconfirmed))
	}
	if errors.Is(err, commandRejected) {
		ctx = context.WithoutCancel(ctx)
		if err := t.confirmAdd(ctx, observed, true); err != nil {
			return job, "confirm", err
		}
		return t.waitForSelection(ctx, job, reason)
	}
	if errors.Is(err, unowned) {
		if t != nil && !t.submitted() {
			return r.rejectFile(ctx, job, attempt, registry.DownloadAttemptEpisode{}, reason, true)
		}
		if attempt.SubmissionState == registry.SubmissionSubmitted || attempt.SubmissionState == registry.SubmissionUnknown {
			return r.awaitReceipt(ctx, job, attempt, reason)
		}
	}
	// Only a proven stopped, never-started add can be abandoned. A lost
	// start reply or a manual pause needs reconciliation, not a second add.
	if t.mayAbandonStagedSelection(state) &&
		(errors.Is(err, invalidSelection) || errors.Is(err, changedSelection) || errors.Is(err, unconfirmed) || errors.Is(err, selectionError("file_selection_unavailable"))) {
		observed, inspectErr := t.inspect(ctx)
		if inspectErr == nil && torrentStopped(observed.State) {
			if err := t.confirmAdd(ctx, observed, false); err != nil {
				return job, "confirm", err
			}
			return r.rejectFile(ctx, job, attempt, registry.DownloadAttemptEpisode{}, reason, true)
		}
	}
	out, waitErr := r.wait(ctx, job, reason, "file selection could not be confirmed", r.now().Add(r.policyConfig().PollInterval))
	return out, reason, waitErr
}

// All queued files in this command share the delay. Review and retry remain per episode.
func (t *transfer) waitForSelection(ctx context.Context, primary registry.DownloadJob, reason string) (registry.DownloadJob, string, error) {
	r := t.runner
	for _, b := range t.bindings {
		if !b.Current || b.LedgerState != registry.AttemptEpisodePlanned || b.JobID == primary.ID || b.JobState != registry.JobQueued && b.JobState != registry.JobWaiting {
			continue
		}
		job, err := r.cfg.Store.GetJob(ctx, b.JobID)
		if err != nil {
			return primary, "job", err
		}
		if job.Paused() || job.NextAttemptAt != nil && *job.NextAttemptAt > r.now().Unix() {
			continue
		}
		if t.requested != nil && !t.requested[b.Name] || t.requested == nil && job.StepFailures == 0 {
			continue
		}
		if job.State == registry.JobWaiting && job.ResumeState != nil && *job.ResumeState == string(registry.JobQueued) {
			job, _, err = r.resumeWaiting(ctx, job)
			if err != nil {
				return primary, "queued", err
			}
		}
		if job.State == registry.JobQueued {
			if _, _, err := r.waitForStep(ctx, job, reason, registry.SubmissionReview); err != nil {
				return primary, reason, err
			}
		}
	}
	return r.waitForStep(ctx, primary, reason, registry.SubmissionReview)
}

// One successful readback applies to all currently bound files. A restart
// can finish confirming a partially recorded group without another start.
func (t *transfer) confirmBindings(ctx context.Context, primary registry.DownloadJob, state ExternalState, files []ExternalFile) (registry.DownloadJob, string, error) {
	r := t.runner
	selected := map[string]int{}
	for _, f := range files {
		if f.Priority == 1 {
			selected[f.Name] = f.Index
		}
	}
	owner := t.unconfirmedAdd()
	for _, b := range t.bindings {
		index, wanted := selected[b.Name]
		if !wanted && b.AttemptID == owner {
			if err := t.confirmAdd(ctx, state, false); err != nil {
				return primary, "confirm", err
			}
		}
		if !b.Current || !wanted || b.LedgerState != registry.AttemptEpisodePlanned || b.Index != nil && *b.Index != index || (b.JobState != registry.JobQueued && b.JobState != registry.JobWaiting) {
			continue
		}
		job, err := r.cfg.Store.GetJob(ctx, b.JobID)
		if err != nil {
			return primary, "job", err
		}
		if job.Paused() {
			continue
		}
		a, err := r.cfg.Store.GetAttempt(ctx, b.AttemptID)
		if err != nil {
			return primary, "attempt", err
		}
		if a.Generation != job.AttemptNo || !r.matchesAttemptTarget(a) {
			continue
		}
		if job.State == registry.JobWaiting && job.ResumeState != nil && *job.ResumeState == string(registry.JobQueued) {
			job, _, err = r.resumeWaiting(ctx, job)
			if err != nil {
				return primary, "queued", err
			}
		}
		if job.State != registry.JobQueued {
			continue
		}
		out, reason, err := r.confirmManagedTorrent(ctx, job, a, state)
		if err != nil {
			return primary, reason, err
		}
		if b.JobID == primary.ID {
			primary = out
		}
	}
	if err := r.cfg.Store.FinishSelection(ctx, t.row); err != nil {
		return primary, "selection_pending", err
	}
	if primary.State != registry.JobDownloading {
		out, err := r.wait(ctx, primary, string(changedSelection), "bound file not selected", r.now().Add(r.policyConfig().PollInterval))
		return out, string(changedSelection), err
	}
	return primary, "downloading", nil
}

// A second episode in the same pack can recover the original add. All
// episodes use the submitting attempt's deadline and remaining checks.
func (r *Runner) probeSharedAdd(ctx context.Context, job registry.DownloadJob, attempt registry.DownloadAttempt, pack *transfer, id int64) (registry.DownloadJob, string, error) {
	owner, err := r.cfg.Store.GetAttempt(ctx, id)
	if err != nil {
		return job, "attempt", err
	}
	if r.deferReceipt(owner) {
		return r.holdReceipt(ctx, job, owner)
	}
	state, err := pack.inspect(ctx)
	if err != nil {
		return r.awaitReceipt(ctx, job, owner, selectionReason(err))
	}
	return r.confirmSelected(ctx, job, attempt, state)
}

func (t *transfer) unconfirmedAdd() int64 {
	for _, b := range t.bindings {
		if b.SubmissionState == registry.SubmissionSubmitted || b.SubmissionState == registry.SubmissionUnknown {
			return b.AttemptID
		}
	}
	return 0
}

// The job transition marks a withdrawal in the same transaction. Read that
// decision after commit instead of inferring it from the old candidate.
func (r *Runner) releasePendingSelection(ctx context.Context, job registry.DownloadJob) error {
	if job.AttemptNo == 0 {
		return nil
	}
	a, err := r.latestAttempt(ctx, job.ID)
	if err != nil {
		return err
	}
	if a.Generation != job.AttemptNo || a.FailureClass == nil || *a.FailureClass != "selection_pending" {
		return nil
	}
	addPending := a.SubmissionState == registry.SubmissionSubmitted || a.SubmissionState == registry.SubmissionUnknown
	if job.State == registry.JobFailed && (addPending || a.Rechecks >= r.policyConfig().MaxAttempts) {
		return nil
	}
	bound, err := r.forJob(ctx, job)
	if err != nil && !errors.Is(err, errTarget) {
		return err
	}
	if err != nil || a.ExternalID == nil || !bound.matchesAttemptTarget(a) {
		return ErrSelectionPending
	}
	err = bound.releaseSelection(ctx, *a.ExternalID)
	if err == nil || errors.Is(err, store.ErrVersionConflict) || errors.Is(err, store.ErrMaintenance) {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("%w: %s", ErrSelectionPending, selectionReason(err))
}

func (r *Runner) releaseSelection(ctx context.Context, hash string) error {
	t, err := r.loadTransfer(ctx, hash)
	if err != nil {
		return err
	}
	// An unknown add has one probe budget, including after cancellation.
	if t.unconfirmedAdd() != 0 {
		return ErrSelectionPending
	}
	if t.submitted() {
		if err := t.withdraw(ctx); err != nil {
			return err
		}
	}
	return r.cfg.Store.FinishSelection(ctx, t.row)
}

func (t *transfer) withdraw(ctx context.Context) error {
	r := t.runner
	pending, err := t.pendingWithdrawal(ctx)
	if err != nil {
		return err
	}
	state, err := t.inspect(ctx)
	if err == nil {
		_, err = t.reconcile(ctx, state, false)
	}
	if err == nil || errors.Is(err, store.ErrVersionConflict) || errors.Is(err, store.ErrMaintenance) {
		return err
	}
	if pending.ID != 0 && (pending.Rechecks > 0 || t.commandPending() || errors.Is(err, commandRejected) || errors.Is(err, unconfirmed)) {
		if err := r.cfg.Store.RecordWithdrawalProbe(context.WithoutCancel(ctx), pending, r.now().Unix()); err != nil {
			return err
		}
		return ErrSelectionPending
	}
	if !t.mayAbandonStagedSelection(state) || !(errors.Is(err, changedSelection) || errors.Is(err, invalidSelection)) {
		return err
	}
	for _, b := range t.bindings {
		if b.Current && !b.JobState.ClosesCoordinate() && b.LedgerState != registry.AttemptEpisodeRejected {
			return err
		}
	}
	return nil
}

var ErrSelectionPending = errors.New("local demand withdrawn, external file selection not confirmed")

func (r *Runner) retrySelections(ctx context.Context) []string {
	hashes, err := r.cfg.Store.PendingSelections(ctx, r.cfg.AdapterKind, r.cfg.AdapterInstanceID, r.policyConfig().MaxAttempts)
	if err != nil {
		return []string{err.Error()}
	}
	var failures []string
	for _, hash := range hashes {
		if ctx.Err() != nil {
			break
		}
		if err := r.retrySelection(ctx, hash); err != nil {
			failures = append(failures, selectionReason(err))
		}
	}
	return failures
}

func (r *Runner) retrySelection(ctx context.Context, hash string) error {
	unlock, err := r.cfg.Locks.LockWork(ctx, transferLockKey(r.cfg.AdapterKind, r.cfg.AdapterInstanceID, hash))
	if err != nil {
		return err
	}
	defer unlock()
	err = r.releaseSelection(ctx, hash)
	if errors.Is(err, ErrSelectionPending) {
		return nil
	}
	return err
}

func (r *Runner) rejectFile(ctx context.Context, job registry.DownloadJob, a registry.DownloadAttempt, ledger registry.DownloadAttemptEpisode, reason string, retry bool) (registry.DownloadJob, string, error) {
	transition := registry.JobTransition{
		RejectedAttempt: a.ID, MeasuredQuality: ledger.MeasuredQuality, MeasuredWidth: ledger.MeasuredWidth, MeasuredHeight: ledger.MeasuredHeight,
		ErrorClass: reason, ErrorDetail: "candidate file rejected",
	}
	next := registry.JobFailed
	if retry && job.AttemptNo < r.policyConfig().MaxAttempts {
		next = registry.JobWaiting
		at := r.now().Add(r.backoff(job.AttemptNo)).Unix()
		transition.ResumeState, transition.WaitReason, transition.NextAttemptAt = registry.JobSearching, reason, &at
	}
	out, err := r.transition(ctx, job, next, transition)
	if err != nil {
		return out, reason, err
	}
	err = r.releasePendingSelection(ctx, out)
	if errors.Is(err, ErrSelectionPending) {
		return out, "selection_pending", nil
	}
	return out, reason, err
}
