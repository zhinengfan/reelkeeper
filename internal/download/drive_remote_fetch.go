package download

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/source/drive"
)

type fetchedFile struct {
	stagedDelivery
	RelativePath string
}

func (r *Runner) advanceCloudFetch(ctx context.Context, j registry.DownloadJob, a registry.DownloadAttempt, spec deliverySpec, cfg rules.DownloadRules, step registry.DeliveryStep, dir string) (registry.DownloadJob, string, error) {
	transfer, err := r.cfg.Store.DeliveryStep(ctx, a.ID, registry.DeliveryTransfer)
	if err != nil || transfer.State != registry.SubmissionConfirmed {
		return r.waitDelivery(ctx, j, "transfer_unconfirmed", 1)
	}
	record, _, err := r.transferRecord(ctx, j, transfer, spec)
	if err != nil {
		return r.waitDelivery(ctx, j, "delivery_record", 1)
	}
	target := record.Target
	var fetched drive.OfficialFetch
	if step.State == registry.SubmissionPending {
		var out registry.DownloadJob
		var reason string
		step, out, reason, err = r.reserveDelivery(ctx, j, a, spec, cfg, step)
		if err != nil || reason != "" {
			return out, reason, err
		}
		fetched, err = r.delivery.Client.Fetch(ctx, target, dir)
		if fetched.State == drive.NotSent {
			return r.remoteNotSent(ctx, j, step, DriveReason(err, "fetch_not_sent"))
		}
		if hookErr := r.hook(ctx, "fetch_returned", map[string]any{"attempt_id": a.ID}); hookErr != nil {
			return j, "fetch_returned", hookErr
		}
	} else {
		fetched, err = r.delivery.Client.InspectFetch(ctx, target, dir)
	}
	if err != nil || fetched.State != drive.Confirmed {
		return r.remotePending(ctx, j, step, DriveReason(err, "fetch_unknown"))
	}
	step, err = r.recordFetchedFile(ctx, j, step, dir, target, fetched)
	if err != nil {
		if errors.Is(err, errDeliveryFile) {
			return r.remotePending(ctx, j, step, "fetch_invalid")
		}
		return j, "delivery_receipt", err
	}
	if err = r.hook(ctx, "fetch_confirmed", map[string]any{"attempt_id": a.ID}); err != nil {
		return j, "fetch_confirmed", err
	}
	return r.acceptDelivery(ctx, j, a, spec, step)
}

func (r *Runner) recordFetchedFile(ctx context.Context, j registry.DownloadJob, step registry.DeliveryStep, dir string, target drive.OfficialTarget, f drive.OfficialFetch) (registry.DeliveryStep, error) {
	digest, err := hex.DecodeString(f.SHA256)
	if err != nil || len(digest) != 32 || f.State != drive.Confirmed || f.Size != target.Size || filepath.Base(f.RelativePath) != target.Name ||
		!libraryfile.WithinRoot(filepath.Join(dir, target.Ref), filepath.Join(dir, f.RelativePath)) {
		return step, errDeliveryFile
	}
	path, err := sourcePathUnderRoot(dir, f.RelativePath)
	if err != nil {
		return step, errDeliveryFile
	}
	info, dev, ino, err := regularIdentity(path)
	if err != nil || info.Size() != f.Size {
		return step, errDeliveryFile
	}
	record := fetchedFile{stagedDelivery: stagedDelivery{Dev: dev, Ino: ino, Size: f.Size, Digest: f.SHA256}, RelativePath: f.RelativePath}
	return r.recordRemote(ctx, j, step, registry.SubmissionConfirmed, record)
}

// The provider downloads directly into the attempt's private staging tree.
// Link without replacement, then remove only the exact staged source inode.
// Either name (or both) can exist after a crash. The verifier hashes it again.
func (r *Runner) promoteFetched(ctx context.Context, step registry.DeliveryStep, dst string) error {
	var record fetchedFile
	if r.readPrivate(ctx, step.ReceiptRef, step.ReceiptSHA256, &record) != nil || record.RelativePath == "" {
		return errDeliveryRecord
	}
	dir := filepath.Dir(dst)
	matches := func(path string) bool {
		info, dev, ino, err := regularIdentity(path)
		return err == nil && dev == record.Dev && ino == record.Ino && info.Size() == record.Size
	}
	src, err := sourcePathUnderRoot(dir, record.RelativePath)
	if errors.Is(err, os.ErrNotExist) && matches(dst) {
		return nil
	}
	if err != nil || src == dst || !matches(src) {
		return errDeliveryFile
	}
	if !matches(dst) && os.Link(src, dst) != nil {
		return errDeliveryFile
	}
	if !matches(dst) || !matches(src) || os.Chmod(dst, 0644) != nil || libraryfile.SyncDir(dir) != nil {
		return errDeliveryFile
	}
	if os.Remove(src) != nil || libraryfile.SyncDir(filepath.Dir(src)) != nil {
		return errDeliveryFile
	}
	return nil
}

func (r *Runner) reconcileRemote(ctx context.Context, j registry.DownloadJob, a registry.DownloadAttempt, spec deliverySpec) (bool, error) {
	transfer, err := r.cfg.Store.DeliveryStep(ctx, a.ID, registry.DeliveryTransfer)
	if err != nil {
		return false, err
	}
	step, err := r.cfg.Store.DeliveryStep(ctx, a.ID, registry.DeliveryFetch)
	if err != nil {
		return false, err
	}
	// Older cancellations could leave action_open between the two sends.
	if transfer.State == registry.SubmissionConfirmed && a.SubmissionState == registry.SubmissionConfirmed &&
		(step.State == registry.SubmissionPending || step.State == registry.SubmissionConfirmed) {
		err = r.cfg.Store.RecordRecoveryProbe(ctx, a, r.now().Unix(), true)
		return err == nil, err
	}
	if transfer.State != registry.SubmissionConfirmed {
		step = transfer
	}
	if (step.State != registry.SubmissionSubmitted && step.State != registry.SubmissionUnknown) || !r.canRecheck(&step.UpdatedAt, step.Checks) {
		return false, nil
	}
	if r.delivery.Client == nil {
		err = drive.ErrOfficialUnsupported
	} else if step.Phase == registry.DeliveryTransfer {
		err = r.inspectTransfer(ctx, j, spec, transfer)
	} else {
		var input transferReceipt
		input, _, err = r.transferRecord(ctx, j, transfer, spec)
		dir := filepath.Dir(r.deliveryPath(j, a, spec))
		var f drive.OfficialFetch
		if err == nil {
			f, err = r.delivery.Client.InspectFetch(ctx, input.Target, dir)
		}
		if err == nil {
			_, err = r.recordFetchedFile(ctx, j, step, dir, input.Target, f)
		}
	}
	if err != nil {
		_, err = r.recordRemote(ctx, j, step, registry.SubmissionUnknown, nil)
		return false, err
	}
	return true, nil
}
