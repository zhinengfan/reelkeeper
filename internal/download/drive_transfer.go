package download

import (
	"context"
	"errors"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/source/drive"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type transferReceipt struct {
	Transfer drive.OfficialTransfer
	Target   drive.OfficialTarget
}

func (r *Runner) recordRemote(ctx context.Context, j registry.DownloadJob, step registry.DeliveryStep, state string, v any) (registry.DeliveryStep, error) {
	// A shutdown between a response and the journal write must not drop a known task ID.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var record StoredPayload
	if v != nil {
		var err error
		record, err = r.privateRecord(ctx, v)
		if err != nil {
			return step, err
		}
	}
	return r.cfg.Store.AdvanceDelivery(ctx, step, j.Version, state, record.Ref, record.SHA256, r.now().Unix())
}

func (r *Runner) remoteNotSent(ctx context.Context, j registry.DownloadJob, step registry.DeliveryStep, reason string) (registry.DownloadJob, string, error) {
	// Persist the delay or stop before making another send possible. A crash
	// between writes leaves a send marker, so recovery can only inspect.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	checks := step.Checks + 1
	var out registry.DownloadJob
	var err error
	if checks >= r.policyConfig().MaxAttempts {
		out, reason, err = r.failStep(ctx, j, step.Phase+"_not_sent", reason)
	} else {
		out, reason, err = r.waitDelivery(ctx, j, reason, checks)
	}
	_, resetErr := r.cfg.Store.AdvanceDelivery(ctx, step, j.Version, store.DeliveryNotSent, "", "", r.now().Unix())
	return out, reason, errors.Join(err, resetErr)
}

func (r *Runner) remotePending(ctx context.Context, j registry.DownloadJob, step registry.DeliveryStep, reason string) (registry.DownloadJob, string, error) {
	next, err := r.recordRemote(ctx, j, step, registry.SubmissionUnknown, nil)
	if err != nil {
		return j, "delivery_receipt", err
	}
	return r.waitRemoteCheck(ctx, j, next, reason)
}

func (r *Runner) nextRemoteCheck(step registry.DeliveryStep) time.Time {
	return time.Unix(step.UpdatedAt, 0).Add(r.backoff(step.Checks))
}

func (r *Runner) remoteCheckDue(step registry.DeliveryStep) bool {
	return step.Checks == 0 || step.Checks < r.policyConfig().MaxAttempts && !r.nextRemoteCheck(step).After(r.now())
}

func (r *Runner) waitRemoteCheck(ctx context.Context, j registry.DownloadJob, step registry.DeliveryStep, reason string) (registry.DownloadJob, string, error) {
	if step.Checks >= r.policyConfig().MaxAttempts {
		return r.failStep(ctx, j, step.Phase+"_unresolved", "check the original account before resolving this attempt")
	}
	out, err := r.wait(ctx, j, reason, "waiting for verified drive evidence", r.nextRemoteCheck(step))
	return out, reason, err
}

func (r *Runner) transferRecord(ctx context.Context, j registry.DownloadJob, step registry.DeliveryStep, spec deliverySpec) (transferReceipt, *remoteDelivery, error) {
	var record transferReceipt
	s := spec.Remote
	if step.ReceiptRef == "" {
		if step.State != registry.SubmissionSubmitted && step.State != registry.SubmissionUnknown {
			return record, nil, errDeliveryRecord
		}
		record.Transfer = drive.OfficialTransfer{State: drive.Unknown, Selection: s.Selection}
		return record, s, nil
	}
	if r.readPrivate(ctx, step.ReceiptRef, step.ReceiptSHA256, &record) != nil {
		return record, nil, errDeliveryRecord
	}
	if record.Transfer.Selection != s.Selection {
		// File identity survives a share change. The provider's selection
		// proof, and therefore the target, still belong to the old share.
		ref, sha, err := r.cfg.Store.DeliveryOrigin(ctx, step)
		var original deliverySpec
		if err != nil || r.readPrivate(ctx, ref, sha, &original) != nil || original.Remote == nil ||
			!original.matches(j, *r.delivery) || original.Remote.Selection != record.Transfer.Selection ||
			original.File != spec.File || original.versionID(r.delivery.Provider) != spec.versionID(r.delivery.Provider) {
			return record, nil, errDeliveryRecord
		}
		s = original.Remote
	}
	if step.State == registry.SubmissionConfirmed && !s.matchesTarget(record.Target) {
		return record, nil, errDeliveryRecord
	}
	return record, s, nil
}

func (s *remoteDelivery) matchesTarget(t drive.OfficialTarget) bool {
	return t.SourceRef == s.File.Ref && t.Size == s.File.Size && t.Name == s.File.Name &&
		len(t.Ref) == 64 && t.ID != "" && t.Version != ""
}

func (r *Runner) inspectTransfer(ctx context.Context, j registry.DownloadJob, spec deliverySpec, step registry.DeliveryStep) error {
	record, s, err := r.transferRecord(ctx, j, step, spec)
	if err != nil {
		return err
	}
	targets, err := r.delivery.Client.InspectTransfer(ctx, s.selected(), record.Transfer)
	if err != nil {
		return err
	}
	if len(targets) != 1 || !s.matchesTarget(targets[0]) ||
		record.Target != (drive.OfficialTarget{}) && record.Target != targets[0] {
		return drive.ErrOfficialEvidence
	}
	record.Target = targets[0]
	_, err = r.recordRemote(ctx, j, step, registry.SubmissionConfirmed, record)
	return err
}

func (r *Runner) advanceTransfer(ctx context.Context, j registry.DownloadJob, a registry.DownloadAttempt, spec deliverySpec, cfg rules.DownloadRules, step registry.DeliveryStep) (registry.DownloadJob, string, error) {
	s := spec.Remote
	var err error
	if step.State == registry.SubmissionPending {
		var out registry.DownloadJob
		var reason string
		step, out, reason, err = r.reserveDelivery(ctx, j, a, spec, cfg, step)
		if err != nil || reason != "" {
			return out, reason, err
		}
		receipt, callErr := r.delivery.Client.Transfer(ctx, s.Share.input(), s.selected(), s.Selection)
		if receipt.State == drive.NotSent {
			return r.remoteNotSent(ctx, j, step, DriveReason(callErr, "transfer_not_sent"))
		}
		if receipt.Selection != s.Selection {
			return r.remotePending(ctx, j, step, "transfer_unknown")
		}
		// Acceptance is not delivery. Preserve the provider receipt even if
		// the selected object isn't visible in the destination yet.
		step, err = r.recordRemote(ctx, j, step, registry.SubmissionUnknown, transferReceipt{Transfer: receipt})
		if err != nil {
			return j, "delivery_receipt", err
		}
		if err = r.hook(ctx, "transfer_accepted", map[string]any{"attempt_id": a.ID}); err != nil {
			return j, "transfer_accepted", err
		}
	}
	if step.State != registry.SubmissionConfirmed {
		if err = r.inspectTransfer(ctx, j, spec, step); err != nil {
			if errors.Is(err, errDeliveryRecord) {
				return r.remotePending(ctx, j, step, "delivery_record")
			}
			return r.remotePending(ctx, j, step, DriveReason(err, "transfer_unknown"))
		}
		if err = r.hook(ctx, "transfer_confirmed", map[string]any{"attempt_id": a.ID}); err != nil {
			return j, "transfer_confirmed", err
		}
	}
	out, err := r.transition(ctx, j, registry.JobDownloading, registry.JobTransition{})
	return out, "transfer_confirmed", err
}
