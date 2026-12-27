package download

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type stagedDelivery struct {
	Size     int64
	Dev, Ino uint64
	Digest   string
}

func (r *Runner) deliveryPath(j registry.DownloadJob, a registry.DownloadAttempt, s deliverySpec) string {
	return filepath.Join(r.cfg.StagingDir, fmt.Sprintf("job-%d-attempt-%d", j.ID, a.ID), deliveryName(s))
}

func (r *Runner) prepareDelivery(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return errDeliveryFile
	}
	root, err := libraryfile.NewRootGuard(r.cfg.StagingDir)
	if err != nil || root.Check() != nil || !libraryfile.WithinRoot(root.Lexical(), dir) {
		return errDeliveryFile
	}
	if err := r.checkPrivateStageDir(dir); err != nil {
		return errDeliveryFile
	}
	media, _, ok := libraryfile.DirectoryIdentity(r.cfg.MediaRoot)
	stage, _, valid := libraryfile.DirectoryIdentity(dir)
	if !ok || !valid || media != stage {
		return errDeliveryFile
	}
	return nil
}

func stageEvidence(ctx context.Context, dst string, size int64, digest string) (stagedDelivery, error) {
	info, dev, ino, err := regularIdentity(dst)
	if err != nil || info.Size() != size || digest == "" {
		return stagedDelivery{}, errDeliveryFile
	}
	sum, n, err := libraryfile.HashLocalFile(ctx, dst)
	if err != nil || n != size || sum != digest {
		return stagedDelivery{}, errDeliveryFile
	}
	now, err := os.Lstat(dst)
	if err != nil || !os.SameFile(info, now) || info.ModTime() != now.ModTime() || info.Size() != now.Size() {
		return stagedDelivery{}, errDeliveryFile
	}
	return stagedDelivery{Size: size, Dev: dev, Ino: ino, Digest: digest}, nil
}

func (s deliverySpec) stage(ctx context.Context, d Drive, dst string) (stagedDelivery, error) {
	if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
		return stageEvidence(ctx, dst, s.Bytes, s.SHA256)
	}
	dir := filepath.Dir(dst)
	tmp := filepath.Join(dir, ".handoff")
	if info, err := os.Lstat(tmp); err == nil {
		if !info.Mode().IsRegular() {
			return stagedDelivery{}, errDeliveryFile
		}
		rklog.WarnPermissions("staging", info.Mode())
		if os.Remove(tmp) != nil {
			return stagedDelivery{}, errDeliveryFile
		}
	}
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return stagedDelivery{}, errDeliveryFile
	}
	defer os.Remove(tmp)
	_, err = s.copy(ctx, d, out)
	if err == nil {
		err = out.Sync()
	}
	closeErr := out.Close()
	if err != nil {
		return stagedDelivery{}, err
	}
	if closeErr != nil || os.Link(tmp, dst) != nil || os.Chmod(dst, 0644) != nil || libraryfile.SyncDir(dir) != nil {
		return stagedDelivery{}, errDeliveryFile
	}
	return stageEvidence(ctx, dst, s.Bytes, s.SHA256)
}

func (r *Runner) advanceDelivery(ctx context.Context, j registry.DownloadJob) (registry.DownloadJob, string, error) {
	a, err := r.latestAttempt(ctx, j.ID)
	if err != nil {
		return j, "attempt", err
	}
	auth, _, err := r.authorizeAttempt(ctx, j, a)
	if err != nil {
		return r.authorizationFailure(ctx, j, err)
	}
	spec, err := r.deliveryInput(ctx, j, a)
	if err != nil {
		return r.waitDelivery(ctx, j, "delivery_record", 1)
	}
	dst := r.deliveryPath(j, a, spec)
	dir := filepath.Dir(dst)
	if r.prepareDelivery(dir) != nil {
		return r.waitDelivery(ctx, j, "staging_filesystem", 1)
	}
	if j.State == registry.JobQueued && spec.Remote == nil {
		out, err := r.transition(ctx, j, registry.JobDownloading, registry.JobTransition{})
		return out, "handoff", err
	}
	phase := registry.DeliveryFetch
	if j.State == registry.JobQueued {
		phase = registry.DeliveryTransfer
	}
	step, err := r.cfg.Store.DeliveryStep(ctx, a.ID, phase)
	if err != nil {
		return j, "delivery_receipt", err
	}
	if phase == registry.DeliveryFetch && step.State == registry.SubmissionConfirmed {
		return r.acceptDelivery(ctx, j, a, spec, step)
	}
	if spec.Remote != nil {
		if step.State == registry.SubmissionUnknown && !r.canRecheck(&step.UpdatedAt, step.Checks) {
			return r.waitRemoteCheck(ctx, j, step, phase+"_unknown")
		}
		if r.delivery.Client == nil {
			return r.waitDelivery(ctx, j, "drive_unavailable", 1)
		}
		if phase == registry.DeliveryTransfer {
			return r.advanceTransfer(ctx, j, a, spec, auth.config, step)
		}
		return r.advanceCloudFetch(ctx, j, a, spec, auth.config, step, dir)
	}
	if step.State == registry.SubmissionPending {
		var out registry.DownloadJob
		var reason string
		step, out, reason, err = r.reserveDelivery(ctx, j, a, spec, auth.config, step)
		if reason != "" || err != nil {
			return out, reason, err
		}
	}
	if step.State != registry.SubmissionSubmitted {
		return r.waitDelivery(ctx, j, "handoff_unconfirmed", step.Checks)
	}
	if err := r.cfg.Store.CheckDispatch(); err != nil {
		return j, "maintenance", err
	}
	receipt, err := spec.stage(ctx, *r.delivery, dst)
	if err == nil {
		return r.confirmFetch(ctx, j, a, spec, step, receipt)
	}
	if ctx.Err() != nil {
		return j, "handoff_interrupted", ctx.Err()
	}
	if r.handoff == nil && a.DownloaderKind == rules.SourceKindPan {
		if errors.Is(err, errHandoffDigest) {
			return r.rejectFile(ctx, j, a, registry.DownloadAttemptEpisode{}, store.HandoffDigestMismatch, true)
		}
		if errors.Is(err, errHandoffSource) {
			current, err := r.delivery.handoff(j, auth.config.MaxEpisodeBytes())
			if err == nil && current.Bytes > 0 && current != spec {
				if j.AttemptNo < auth.config.MaxAttempts {
					return r.rejectFile(ctx, j, a, registry.DownloadAttemptEpisode{}, store.HandoffReplaced, true)
				}
				// Keep the episode occupied so replanning cannot reset the attempt limit.
				out, err := r.transition(ctx, j, registry.JobWaiting, registry.JobTransition{
					RejectedAttempt: a.ID, ErrorClass: store.HandoffReplaced, ResumeState: registry.JobSearching,
					WaitReason: registry.VerificationReview, NextAttemptAt: int64Ptr(0),
				})
				return out, registry.VerificationReview, err
			}
		}
	}
	step, err = r.cfg.Store.AdvanceDelivery(ctx, step, j.Version, store.HandoffChanged, "", "", r.now().Unix())
	if err != nil {
		return j, "delivery_receipt", err
	}
	if step.Checks >= auth.config.MaxAttempts {
		out, err := r.transition(ctx, j, registry.JobWaiting, registry.JobTransition{
			ResumeState: j.State, WaitReason: registry.VerificationReview, NextAttemptAt: int64Ptr(0),
		})
		return out, registry.VerificationReview, err
	}
	return r.waitDelivery(ctx, j, store.HandoffChanged, step.Checks)
}

func (r *Runner) reserveDelivery(ctx context.Context, j registry.DownloadJob, a registry.DownloadAttempt, spec deliverySpec, cfg rules.DownloadRules, step registry.DeliveryStep) (registry.DeliveryStep, registry.DownloadJob, string, error) {
	if out, reason, err := r.deliveryReady(ctx, j, a, spec, cfg); reason != "" || err != nil {
		return step, out, reason, err
	}
	sent, err := r.cfg.Store.AdvanceDelivery(ctx, step, j.Version, registry.SubmissionSubmitted, "", "", r.now().Unix())
	if err != nil {
		return step, j, "delivery_reservation", err
	}
	boundary := step.Phase + "_reserved"
	if err = r.hook(ctx, boundary, map[string]any{"attempt_id": a.ID}); err != nil {
		return sent, j, boundary, err
	}
	// Recheck capacity after making this reservation visible to other instances.
	out, reason, err := r.deliveryReady(ctx, j, a, spec, cfg)
	if reason == "" && err == nil {
		if err = r.cfg.Store.CheckDispatch(); err == nil {
			return sent, j, "", nil
		}
		reason = "maintenance"
	}
	_, resetErr := r.cfg.Store.AdvanceDelivery(context.WithoutCancel(ctx), sent, j.Version, registry.SubmissionPending, "", "", r.now().Unix())
	return sent, out, reason, errors.Join(err, resetErr)
}

func (r *Runner) deliveryReady(ctx context.Context, j registry.DownloadJob, a registry.DownloadAttempt, spec deliverySpec, cfg rules.DownloadRules) (registry.DownloadJob, string, error) {
	if spec.Bytes > cfg.MaxEpisodeBytes() {
		return r.waitDelivery(ctx, j, "episode_limit", 1)
	}
	if checker, ok := r.cfg.Verifier.(interface{ CheckTools(context.Context) error }); ok && checker.CheckTools(ctx) != nil {
		return r.waitForVerifier(ctx, j, cfg)
	}
	_, stage, err := r.cfg.Store.DownloadReservations(ctx, a.DownloaderKind, a.DownloaderInstanceID, *a.ExternalID)
	if err != nil {
		return j, "capacity", err
	}
	capacity, err := r.checkCapacity(ctx, cfg, max(spec.Bytes, stage))
	if err != nil {
		return j, "capacity", err
	}
	if !capacity.Sufficient {
		return r.waitForCandidateCapacity(ctx, j, cfg, spec.Bytes, capacity)
	}
	if _, _, err = r.authorizeAttempt(ctx, j, a); err != nil {
		return r.authorizationFailure(ctx, j, err)
	}
	return j, "", nil
}

func (r *Runner) confirmFetch(ctx context.Context, j registry.DownloadJob, a registry.DownloadAttempt, spec deliverySpec, step registry.DeliveryStep, receipt stagedDelivery) (registry.DownloadJob, string, error) {
	if err := r.hook(ctx, "delivery_staged", map[string]any{"job_id": j.ID, "attempt_id": a.ID}); err != nil {
		return j, "delivery_staged", err
	}
	saved, err := r.privateRecord(ctx, receipt)
	if err != nil {
		return j, "delivery_receipt", err
	}
	step, err = r.cfg.Store.AdvanceDelivery(ctx, step, j.Version, registry.SubmissionConfirmed, saved.Ref, saved.SHA256, r.now().Unix())
	if err != nil {
		return j, "delivery_receipt", err
	}
	return r.acceptDelivery(ctx, j, a, spec, step)
}

func (r *Runner) stagedReceipt(ctx context.Context, step registry.DeliveryStep) (stagedDelivery, error) {
	var receipt stagedDelivery
	if step.Phase != registry.DeliveryFetch || step.State != registry.SubmissionConfirmed || r.readPrivate(ctx, step.ReceiptRef, step.ReceiptSHA256, &receipt) != nil || receipt.Size <= 0 || len(receipt.Digest) != 64 {
		return receipt, errDeliveryRecord
	}
	return receipt, nil
}

func (r *Runner) acceptDelivery(ctx context.Context, j registry.DownloadJob, a registry.DownloadAttempt, spec deliverySpec, step registry.DeliveryStep) (registry.DownloadJob, string, error) {
	receipt, err := r.stagedReceipt(ctx, step)
	if err != nil || receipt.Size != spec.Bytes || spec.SHA256 != "" && spec.SHA256 != receipt.Digest {
		return r.waitDelivery(ctx, j, "delivery_record", 1)
	}
	if spec.Remote != nil && r.promoteFetched(ctx, step, r.deliveryPath(j, a, spec)) != nil {
		return r.waitDelivery(ctx, j, "staging_changed", 1)
	}
	ledger, err := r.ledgerFor(ctx, a.ID, j)
	if err != nil {
		return j, "ledger", err
	}
	ledger.SHA256 = &receipt.Digest
	if err = r.cfg.Store.UpsertAttemptEpisode(ctx, ledger); err != nil {
		return j, "ledger", err
	}
	out, err := r.transition(ctx, j, registry.JobVerifying, registry.JobTransition{})
	return out, "delivery_fetched", err
}

func (r *Runner) reconcileDelivery(ctx context.Context, j registry.DownloadJob, a registry.DownloadAttempt) (bool, error) {
	unlock, err := r.lockJob(ctx, j)
	if err != nil {
		return false, err
	}
	defer unlock()
	spec, err := r.deliveryInput(ctx, j, a)
	if err != nil {
		return false, err
	}
	if spec.Remote != nil {
		return r.reconcileRemote(ctx, j, a, spec)
	}
	// A local copy has no remote side effect.
	step, err := r.cfg.Store.DeliveryStep(ctx, a.ID, registry.DeliveryFetch)
	if err != nil {
		return false, err
	}
	_, err = r.cfg.Store.AdvanceDelivery(ctx, step, j.Version, registry.SubmissionFailed, "", "", r.now().Unix())
	return err == nil, err
}
