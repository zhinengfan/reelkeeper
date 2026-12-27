package download

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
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
	return state, nil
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
		return ExternalState{}, errors.Join(requestErr, t.remember(context.WithoutCancel(ctx), previous, files))
	}
	state, err := t.inspect(ctx)
	if err != nil {
		return state, err
	}
	if start && !torrentRunning(state.State) || !start && !torrentStopped(state.State) {
		return state, errors.Join(unconfirmed, requestErr)
	}
	if _, err := t.readFiles(ctx); err != nil {
		return state, err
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
	if err := t.remember(ctx, t.row.SelectionState, next); err != nil {
		return err
	}
	if err := t.runner.cfg.Store.CheckDispatch(); err != nil {
		return err
	}
	writeErr := t.driver.SetFilePriority(ctx, t.handle, ids, priority)
	if _, err := t.readFiles(ctx); err != nil {
		return errors.Join(unconfirmed, err, writeErr)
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
	case "stopping", "adjusting", "staged", "stopped":
		if !stopped {
			return state, unconfirmed
		}
		phase := t.row.SelectionState
		if phase == "stopping" {
			phase = "adjusting"
		}
		if err := t.remember(ctx, phase, files); err != nil {
			return state, err
		}
	default:
		return state, unconfirmed
	}
	firstStart := launch && t.stoppedBeforeFirstStart(state)
	wanted, err := t.wanted(ctx, files, firstStart)
	if err != nil {
		return state, err
	}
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
	capacity, err := t.runner.transferCapacity(ctx, cfg, t.handle.ID)
	if err != nil {
		return err
	}
	if !capacity.Sufficient {
		return selectionError("capacity_candidate")
	}
	return nil
}

func (t *transfer) stoppedBeforeFirstStart(state ExternalState) bool {
	return t != nil && t.row.Ownership == registry.TorrentOwnershipUnresolved &&
		t.row.SelectionState == "staged" && torrentStopped(state.State) && t.owns(state)
}

func (r *Runner) confirmSelected(ctx context.Context, job registry.DownloadJob, attempt registry.DownloadAttempt, state ExternalState) (registry.DownloadJob, string, error) {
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
	if t.stoppedBeforeFirstStart(state) &&
		(errors.Is(err, invalidSelection) || errors.Is(err, changedSelection) || errors.Is(err, unconfirmed) || errors.Is(err, selectionError("file_selection_unavailable"))) {
		observed, inspectErr := t.inspect(ctx)
		if inspectErr == nil && torrentStopped(observed.State) {
			return r.rejectFile(ctx, job, attempt, registry.DownloadAttemptEpisode{}, reason, true)
		}
	}
	out, waitErr := r.wait(ctx, job, reason, "file selection could not be confirmed", r.now().Add(r.policyConfig().PollInterval))
	return out, reason, waitErr
}

// One successful readback applies to all currently bound files. A restart
// can finish confirming a partially recorded group without another start.
func (t *transfer) confirmBindings(ctx context.Context, primary registry.DownloadJob, state ExternalState, files []ExternalFile) (registry.DownloadJob, string, error) {
	r := t.runner
	if err := r.cfg.Store.FinishSelection(ctx, t.row); err != nil {
		return primary, "selection_pending", err
	}
	selected := map[string]int{}
	for _, f := range files {
		if f.Priority == 1 {
			selected[f.Name] = f.Index
		}
	}
	for _, b := range t.bindings {
		index, wanted := selected[b.Name]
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
		if b.LedgerState != registry.AttemptEpisodeRejected && (b.SubmissionState == registry.SubmissionSubmitted || b.SubmissionState == registry.SubmissionUnknown) {
			return b.AttemptID
		}
	}
	return 0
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
		state, err := t.inspect(ctx)
		if err != nil {
			return err
		}
		if _, err = t.reconcile(ctx, state, false); err != nil {
			if !t.stoppedBeforeFirstStart(state) || !(errors.Is(err, changedSelection) || errors.Is(err, invalidSelection)) {
				return err
			}
			for _, b := range t.bindings {
				if b.Current && !b.JobState.ClosesCoordinate() && b.LedgerState != registry.AttemptEpisodeRejected {
					return err
				}
			}
		}
	}
	return r.cfg.Store.FinishSelection(ctx, t.row)
}

var ErrSelectionPending = errors.New("local demand withdrawn, external file selection not confirmed")

func (r *Runner) retrySelections(ctx context.Context) []string {
	hashes, err := r.cfg.Store.PendingSelections(ctx, r.cfg.AdapterKind, r.cfg.AdapterInstanceID)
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
	return r.releaseSelection(ctx, hash)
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
	if err == nil && a.ExternalID != nil {
		c, _ := attemptCandidate(a)
		if c.Selective {
			if syncErr := r.releaseSelection(ctx, *a.ExternalID); syncErr != nil {
				return out, "selection_pending", nil
			}
		}
	}
	return out, reason, err
}
