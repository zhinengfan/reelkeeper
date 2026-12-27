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
	return r.cfg.Store.AdvanceDelivery(ctx, step, j.Version, state, record.Ref, record.SHA256)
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
	_, resetErr := r.cfg.Store.AdvanceDelivery(ctx, step, j.Version, store.DeliveryNotSent, "", "")
	return out, reason, errors.Join(err, resetErr)
}

func (r *Runner) remotePending(ctx context.Context, j registry.DownloadJob, step registry.DeliveryStep, reason string) (registry.DownloadJob, string, error) {
	next, err := r.recordRemote(ctx, j, step, registry.SubmissionUnknown, nil)
	if err != nil {
		return j, "delivery_receipt", err
	}
	if next.Checks >= r.policyConfig().MaxAttempts {
		return r.failStep(ctx, j, step.Phase+"_unresolved", "check the original account before resolving this attempt")
	}
	return r.waitDelivery(ctx, j, reason, next.Checks)
}

func (r *Runner) transferRecord(ctx context.Context, step registry.DeliveryStep, s *remoteDelivery) (transferReceipt, error) {
	var record transferReceipt
	if step.ReceiptRef == "" {
		if step.State != registry.SubmissionSubmitted && step.State != registry.SubmissionUnknown {
			return record, errDeliveryRecord
		}
		record.Transfer = drive.OfficialTransfer{State: drive.Unknown, Selection: s.Selection}
		return record, nil
	}
	if r.readPrivate(ctx, step.ReceiptRef, step.ReceiptSHA256, &record) != nil || record.Transfer.Selection != s.Selection {
		return record, errDeliveryRecord
	}
	if step.State == registry.SubmissionConfirmed && !s.matchesTarget(record.Target) {
		return record, errDeliveryRecord
	}
	return record, nil
}

func (s *remoteDelivery) matchesTarget(t drive.OfficialTarget) bool {
	return t.SourceRef == s.File.Ref && t.Size == s.File.Size && t.Name == s.File.Name &&
		len(t.Ref) == 64 && t.ID != "" && t.Version != ""
}

func (r *Runner) inspectTransfer(ctx context.Context, j registry.DownloadJob, s *remoteDelivery, step registry.DeliveryStep) error {
	record, err := r.transferRecord(ctx, step, s)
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

func (r *Runner) advanceTransfer(ctx context.Context, j registry.DownloadJob, a registry.DownloadAttempt, spec deliverySpec, cfg rules.DownloadRules) (registry.DownloadJob, string, error) {
	step, err := r.cfg.Store.DeliveryStep(ctx, a.ID, registry.DeliveryTransfer)
	if err != nil {
		return j, "delivery_receipt", err
	}
	s := spec.Remote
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
		if err = r.inspectTransfer(ctx, j, s, step); err != nil {
			if errors.Is(err, errDeliveryRecord) {
				return r.waitDelivery(ctx, j, "delivery_record", 1)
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
