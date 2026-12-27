package download

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

type Instance struct {
	Driver                       BTDownloader
	SavePath, Category, Identity string
}

type driveRef struct {
	Root     string `json:"root"`
	ID       string `json:"id"`
	Identity string `json:"identity"`
}

type jobRoute struct {
	ShareRef string         `json:"share_ref,omitempty"`
	Drives   []driveRef     `json:"drives,omitempty"`
	Handoff  *StoredPayload `json:"handoff,omitempty"`
	Torrent  *StoredPayload `json:"torrent,omitempty"`
	Kinds    []string       `json:"kinds"`
	Instance string         `json:"instance,omitempty"`
	Identity string         `json:"identity,omitempty"`
	SavePath string         `json:"save_path,omitempty"`
	Category string         `json:"category,omitempty"`
}

// BoundBTInstanceID reads the saved BT target without resolving a default.
func BoundBTInstanceID(job registry.DownloadJob) string {
	var route jobRoute
	if json.Unmarshal([]byte(job.Route), &route) != nil || !route.includesBT() {
		return ""
	}
	return route.Instance
}

func (route jobRoute) includesBT() bool {
	return slices.Contains(route.Kinds, rules.SourceKindBT) &&
		(len(route.Kinds) == 1 || len(route.Kinds) == 2 && slices.Contains(route.Kinds, rules.SourceKindPan))
}

func (route jobRoute) matchesBTTarget(r *Runner) bool {
	return route.Instance == r.cfg.AdapterInstanceID && route.Identity == r.cfg.Identity &&
		route.SavePath == filepath.Clean(r.cfg.SavePath) && route.Category == r.cfg.Category
}

func (r *Runner) snapshot(decision rules.RouteDecision) string {
	route := jobRoute{Kinds: r.availableKinds(decision.DownloadKinds), Torrent: r.input, Handoff: r.handoff, ShareRef: r.shareRef}
	if slices.Contains(route.Kinds, rules.SourceKindPan) {
		for _, d := range r.cfg.Drives {
			route.Drives = append(route.Drives, driveRef{ID: d.ID, Identity: d.Identity, Root: d.Root})
		}
	}
	if slices.Contains(route.Kinds, rules.SourceKindBT) {
		route.Instance = r.cfg.AdapterInstanceID
		route.Identity = r.cfg.Identity
		route.SavePath = filepath.Clean(r.cfg.SavePath)
		route.Category = r.cfg.Category
	}
	data, _ := json.Marshal(route)
	return string(data)
}

func (r *Runner) withInstance(id string) (*Runner, bool) {
	if id != "" && id == r.cfg.AdapterInstanceID && r.cfg.Adapter != nil {
		return r, true
	}
	instance, ok := r.cfg.Instances[id]
	if !ok {
		return nil, false
	}
	bound := *r
	bound.cfg.Adapter = instance.Driver
	bound.cfg.AdapterInstanceID = id
	bound.cfg.AdapterKind = instance.Driver.Kind()
	bound.cfg.SavePath = instance.SavePath
	bound.cfg.Category = instance.Category
	bound.cfg.Identity = instance.Identity
	return &bound, true
}

func (r *Runner) forJob(ctx context.Context, job registry.DownloadJob) (*Runner, error) {
	if job.Route == "" {
		if r.cfg.Adapter == nil {
			return nil, errTarget
		}
		local := *r
		local.kinds = []string{rules.SourceKindBT}
		r = &local
		if job.AttemptNo > 0 {
			a, err := r.latestAttempt(ctx, job.ID)
			if err != nil {
				return nil, err
			}
			if bound, ok := r.withInstance(a.DownloaderInstanceID); ok && bound.matchesAttemptTarget(a) {
				return bound, nil
			}
		} else if len(r.cfg.Instances) == 0 || r.cfg.LegacyDefault {
			return r, nil
		}
		return nil, errTarget
	}
	var route jobRoute
	if err := json.Unmarshal([]byte(job.Route), &route); err != nil || len(route.Kinds) == 0 || len(route.Kinds) > 2 {
		return nil, errTarget
	}
	bound := *r
	bound.kinds = route.Kinds
	bound.cfg.Drives = nil
	bound.cfg.Adapter = nil
	if slices.Contains(route.Kinds, rules.SourceKindBT) {
		target, ok := r.withInstance(route.Instance)
		if ok && route.matchesBTTarget(target) {
			bound.cfg = target.cfg
			bound.cfg.Drives = nil
		}
	}
	if slices.Contains(route.Kinds, rules.SourceKindPan) {
		for _, ref := range route.Drives {
			for _, d := range r.cfg.Drives {
				if d.ID == ref.ID && d.Identity == ref.Identity && d.Root == ref.Root {
					bound.cfg.Drives = append(bound.cfg.Drives, d)
					break
				}
			}
		}
	}
	if route.ShareRef != "" {
		if job.Authorization != registry.JobAuthorizationManual || len(route.Kinds) != 1 || route.Kinds[0] != rules.SourceKindPan || route.Torrent != nil || route.Handoff != nil || len(route.ShareRef) != 64 {
			return nil, errTarget
		}
		bound.shareRef = route.ShareRef
	}
	if route.Torrent != nil || route.Handoff != nil {
		if job.Authorization != registry.JobAuthorizationManual || len(route.Kinds) != 1 || route.Torrent != nil && route.Handoff != nil {
			return nil, errTarget
		}
		if route.Torrent != nil {
			if bound.cfg.Adapter == nil {
				return nil, errTarget
			}
			bound.input = route.Torrent
			bound.cfg.Indexer = torrentInput{payloads: r.cfg.Payloads, stored: route.Torrent}
		} else {
			if route.Kinds[0] == rules.SourceKindBT {
				if bound.cfg.Adapter == nil {
					return nil, errTarget
				}
				bound.delivery = bound.downloadFolder()
			} else if len(bound.cfg.Drives) != 1 {
				return nil, errTarget
			}
			bound.handoff = route.Handoff
		}
	}
	originalRoute := func() (*Runner, error) {
		if len(bound.cfg.Drives) != len(route.Drives) || len(bound.availableKinds(route.Kinds)) != len(route.Kinds) {
			return nil, errTarget
		}
		return &bound, nil
	}
	if job.AttemptNo > 0 {
		attempts, err := r.cfg.Store.ListAttempts(ctx, job.ID)
		if err != nil {
			return nil, err
		}
		if len(attempts) > 0 && attempts[0].Generation == job.AttemptNo && attempts[0].SubmissionState != registry.SubmissionFailed {
			a := attempts[0]
			if !slices.Contains(route.Kinds, a.Channel()) {
				return nil, errTarget
			}
			rejected, err := r.reselectable(ctx, job, a)
			if err != nil {
				return nil, err
			}
			if rejected {
				return originalRoute()
			}
			bound.kinds = []string{a.Channel()}
			if a.IsDelivery() {
				for i, d := range bound.cfg.Drives {
					if d.ID == a.DownloaderInstanceID {
						bound.delivery = &bound.cfg.Drives[i]
						break
					}
				}
			}
			if !bound.matchesAttemptTarget(a) {
				return nil, errTarget
			}
			return &bound, nil
		}
	}
	return originalRoute()
}

func (r *Runner) reselectable(ctx context.Context, job registry.DownloadJob, a registry.DownloadAttempt) (bool, error) {
	if a.IsDelivery() {
		return r.rejectedDelivery(ctx, job, a)
	}
	if job.State != registry.JobSearching && job.State != registry.JobRequested && (job.State != registry.JobWaiting || job.ResumeState == nil || *job.ResumeState != string(registry.JobSearching)) {
		return false, nil
	}
	if !settledBTFile(a) {
		return false, nil
	}
	ledger, err := r.ledgerFor(ctx, a.ID, job)
	return ledger.State == registry.AttemptEpisodeRejected, err
}

// Only a finished file or a candidate rejected before sending may yield its route.
// For a shared torrent, the downloader must also have confirmed deselection.
func settledBTFile(a registry.DownloadAttempt) bool {
	return a.DownloaderKind == rules.SourceKindBT && a.FailureClass == nil &&
		(a.SubmissionState == registry.SubmissionConfirmed || a.SubmissionState == registry.SubmissionPending && a.SubmittedAt == nil)
}

func (r *Runner) availableKinds(kinds []string) []string {
	order := r.kinds
	if order == nil {
		order = kinds
	}
	var out []string
	for _, k := range order {
		if !slices.Contains(kinds, k) {
			continue
		}
		if k == rules.SourceKindBT && r.canUseBT() || k == rules.SourceKindPan && len(r.cfg.Drives) > 0 {
			out = append(out, k)
		}
	}
	return out
}

func (r *Runner) canUseBT() bool {
	if r.cfg.Adapter == nil {
		return false
	}
	if r.delivery != nil && r.delivery.Provider == rules.SourceKindBT {
		return true
	}
	caps := r.cfg.Adapter.Capabilities()
	return caps.Submit && caps.Inspect && caps.ListFiles
}

func (r *Runner) downloadFolder() *Drive {
	return &Drive{ID: r.cfg.AdapterInstanceID, Provider: rules.SourceKindBT, Root: r.cfg.SavePath, Identity: r.cfg.Identity}
}

var errTarget = errors.New("configured downloader no longer matches the recorded instance, path or category")

func (r *Runner) selectionRunners() []*Runner {
	if len(r.cfg.Instances) == 0 {
		if r.cfg.Adapter == nil {
			return nil
		}
		return []*Runner{r}
	}
	ids := make([]string, 0, len(r.cfg.Instances))
	for id := range r.cfg.Instances {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var runners []*Runner
	for _, id := range ids {
		bound, _ := r.withInstance(id)
		runners = append(runners, bound)
	}
	return runners
}

func (r *Runner) recoverSelections(ctx context.Context) []string {
	var failures []string
	for _, bound := range r.selectionRunners() {
		failures = append(failures, bound.retrySelections(ctx)...)
	}
	return failures
}

// A verified add belongs to its submitter even when only a sibling can start.
// Keep a canceled submitter's withdrawal pending until selection is verified.
func (t *transfer) confirmAdd(ctx context.Context, state ExternalState, rejected bool) error {
	id := t.unconfirmedAdd()
	if id == 0 {
		return nil
	}
	s := t.runner.cfg.Store
	a, err := s.GetAttempt(ctx, id)
	if err != nil {
		return err
	}
	if a.Tags == nil || !slices.Contains(state.Tags, *a.Tags) || !t.runner.matchesAttemptTarget(a) {
		return unowned
	}
	now := t.runner.now().Unix()
	job, err := s.GetJob(ctx, a.JobID)
	if err != nil {
		return err
	}
	if !job.State.ClosesCoordinate() {
		_, err = s.ConfirmDownloadSubmission(ctx, id, registry.TorrentOwnershipManaged, &state.State, &state.SavePath, &state.Category, now)
		return err
	}
	// Settle the late add before counting the first failed withdrawal.
	if err := s.RecordClosedProbe(ctx, a, now, true); err != nil || !rejected {
		return err
	}
	a, err = s.GetAttempt(ctx, id)
	if err != nil {
		return err
	}
	return s.RecordClosedProbe(ctx, a, now, false)
}

// A second cancellation must not give the same pack a fresh retry budget.
func (t *transfer) pendingWithdrawal(ctx context.Context) (registry.DownloadAttempt, error) {
	r := t.runner
	var pending registry.DownloadAttempt
	for _, b := range t.bindings {
		if !b.SelectionPending || !b.JobState.ClosesCoordinate() {
			continue
		}
		a, err := r.cfg.Store.GetAttempt(ctx, b.AttemptID)
		if err != nil {
			return pending, err
		}
		if a.Rechecks >= r.policyConfig().MaxAttempts || r.receiptDue(a).After(r.now()) {
			return pending, ErrSelectionPending
		}
		if pending.ID == 0 || a.Rechecks > pending.Rechecks {
			pending = a
		}
	}
	return pending, nil
}

func (r *Runner) reconcileClosed(ctx context.Context, report *RecoveryReport) {
	ids, err := r.cfg.Store.UnresolvedSubmissions(ctx, true)
	if err != nil {
		report.Errors = append(report.Errors, err.Error())
		return
	}
	now, cfg := r.now(), r.policyConfig()
	budget := cfg.MaxTasksPerRound
	for _, id := range ids {
		if budget == 0 || ctx.Err() != nil {
			break
		}
		job, a, due, err := r.closedProbe(ctx, id, now, cfg.MaxAttempts)
		if err != nil {
			report.Errors = append(report.Errors, err.Error())
			continue
		}
		if !due {
			continue
		}
		if r.reconcileAttempt(ctx, job, a, now, report) {
			budget--
		}
	}
}

func (r *Runner) closedProbe(ctx context.Context, id int64, now time.Time, maxAttempts int) (registry.DownloadJob, registry.DownloadAttempt, bool, error) {
	a, err := r.cfg.Store.GetAttempt(ctx, id)
	if err != nil || a.Rechecks >= maxAttempts || a.LastSeenAt != nil && time.Unix(*a.LastSeenAt, 0).Add(r.backoff(a.Rechecks)).After(now) {
		return registry.DownloadJob{}, a, false, err
	}
	// A sibling may have confirmed the add since UnresolvedSubmissions ran.
	if a.SubmissionState != registry.SubmissionSubmitted && a.SubmissionState != registry.SubmissionUnknown &&
		(a.FailureClass == nil || *a.FailureClass != "action_open") {
		return registry.DownloadJob{}, a, false, nil
	}
	job, err := r.cfg.Store.GetJob(ctx, a.JobID)
	return job, a, err == nil, err
}

func (r *Runner) reconcileAttempt(ctx context.Context, job registry.DownloadJob, a registry.DownloadAttempt, now time.Time, report *RecoveryReport) bool {
	bound, err := r.forJob(ctx, job)
	if err != nil || !bound.matchesAttemptTarget(a) {
		report.Errors = append(report.Errors, errTarget.Error())
		return false
	}
	if a.IsDelivery() {
		if complete, err := bound.reconcileDelivery(ctx, job, a); err != nil {
			report.Errors = append(report.Errors, err.Error())
		} else if complete {
			report.Reconciled++
		}
		return true
	}
	unlock, err := r.lockJob(ctx, job)
	if err != nil {
		report.Errors = append(report.Errors, err.Error())
		return false
	}
	defer unlock()
	current, err := r.cfg.Store.GetAttempt(ctx, a.ID)
	if err != nil {
		report.Errors = append(report.Errors, err.Error())
		return false
	}
	// Cancellation can change the pending action without advancing rechecks.
	if current.SubmissionState != a.SubmissionState || current.Rechecks != a.Rechecks ||
		(current.FailureClass == nil) != (a.FailureClass == nil) ||
		current.FailureClass != nil && *current.FailureClass != *a.FailureClass {
		return false
	}
	state, owned, err := bound.inspectQueuedOwnership(ctx, current)
	if err != nil {
		report.Errors = append(report.Errors, err.Error())
	}
	// A matching receipt lets file selection recovery proceed, even if
	// the original stopped add hasn't downloaded anything yet.
	reconciled := owned && (state.Complete || current.FailureClass != nil && *current.FailureClass == "selection_pending")
	if err := r.cfg.Store.RecordClosedProbe(ctx, current, now.Unix(), reconciled); err != nil {
		report.Errors = append(report.Errors, err.Error())
	} else if reconciled {
		report.Reconciled++
	}
	return true
}
