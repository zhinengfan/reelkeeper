package pan

// HandoffDownloader is the lifecycle-facing adapter of the pan channel. It
// composes three jobs into the interfaces the engine knows: Prepare
// (share → direct QAS run → readable mount dir), Download (mount dir → media
// library, copy only) and AuditStaging (evidence about the staging, after the
// artifact rows were written). Keeping them as three methods instead of one
// "do everything" call is what lets the engine put registration between the copy
// and the report: the pan package never sees a store and cannot decide that a
// copy was registered. The audit never deletes the cloud copy: this build has no
// safe remote-delete contract.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
)

// HandoffDownloader wires a Handoff (external transfer + mount wait) to a
// Downloader (the local copy).
type HandoffDownloader struct {
	// Handoff performs the share → mount staging. Required.
	Handoff *Handoff
	// Copy performs the mount → media-library copy. Required.
	Copy *Downloader
}

var (
	_ lifecycle.Downloader       = (*HandoffDownloader)(nil)
	_ lifecycle.TransferPreparer = (*HandoffDownloader)(nil)
	_ lifecycle.StagingAuditor   = (*HandoffDownloader)(nil)
)

// Prepare implements lifecycle.TransferPreparer: it makes the share readable
// under the mount for one landing object.
//
// Idempotent by construction: the staging directory is derived from
// (share, tmdb, season), so a retry after a failed registration finds the same
// directory and does not even ask QAS again. No QAS task is created or saved.
//
// A transfer that was accepted but whose files are not visible yet is reported as
// lifecycle.ErrTransferPending (retryable), and a transfer that produced nothing
// as a hard error: the engine turns the first into reason=transfer_pending and
// the second into reason=failed, which are the two different fixes an operator
// needs.
func (d *HandoffDownloader) Prepare(ctx context.Context, req lifecycle.PrepareRequest) (*lifecycle.PrepareResult, error) {
	if d == nil || d.Handoff == nil {
		return nil, fmt.Errorf("%w: handoff is not configured", lifecycle.ErrNoTransferAdapter)
	}
	identity := TransferIdentity{ShareURL: req.ShareURL, TMDBID: req.TMDBID, Season: req.Season}
	result, err := d.Handoff.EnsureMounted(ctx, TransferRequest{Identity: identity, Title: req.Title})
	if err != nil {
		if errors.Is(err, ErrMountNotReady) ||
			errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			// A pending transfer or a caller that gave up: retryable, and nothing was
			// copied or cleaned.
			return nil, fmt.Errorf("%w: %w", lifecycle.ErrTransferPending, err)
		}
		return nil, err
	}
	detail := "transfer prior_mount=false"
	if result.PriorMount {
		detail = "transfer prior_mount=true"
	}
	if result.MountWaited > 0 {
		detail += fmt.Sprintf(" mount_wait=%s", result.MountWaited.Round(100*time.Millisecond))
	}
	if !result.RunDone && !result.PriorMount {
		detail += " run_stream_incomplete=true"
	}
	return &lifecycle.PrepareResult{
		ShareURL:   result.ShareURL,
		MountPath:  result.MountPath,
		TaskName:   result.TaskName,
		SavePath:   result.SavePath,
		PriorMount: result.PriorMount,
		MediaFiles: len(result.MediaFiles),
		Detail:     detail,
	}, nil
}

// Download implements lifecycle.Downloader: the local copy only.
//
// DeleteAfterCopy is forced off: the engine is the only component that knows the
// artifact row was written, and the copy step must never give up the source.
func (d *HandoffDownloader) Download(ctx context.Context, req lifecycle.DownloadRequest) (*lifecycle.DownloadResult, error) {
	if d == nil || d.Copy == nil {
		return nil, fmt.Errorf("pan handoff downloader: copy is not configured: %w", lifecycle.ErrNoDownloader)
	}
	req.DeleteAfterCopy = false
	return d.Copy.Download(ctx, req)
}

// AuditStaging implements lifecycle.StagingAuditor.
//
// The engine calls it only after every artifact row of the copy was written
// and passes the staging files it registered. The
// handoff re-derives the staging from the identity and reports whether the local
// evidence identifies it as exactly this copy's media.
//
// It deletes nothing and makes no network call: removing the cloud copy cannot be
// made safe with the QAS API this build has (recursive `/delete_file`, no
// conditional delete, no atomic remote listing), so the staging and the cloud copy
// are kept and reported.
func (d *HandoffDownloader) AuditStaging(ctx context.Context, req lifecycle.AuditStagingRequest) (lifecycle.StagingAudit, error) {
	if d == nil || d.Handoff == nil {
		return lifecycle.StagingAudit{Retained: true, Reason: "handoff is not configured"}, fmt.Errorf("pan handoff downloader: handoff is not configured")
	}
	audit, err := d.Handoff.AuditStaging(ctx, StagingAuditRequest{
		Identity: TransferIdentity{
			ShareURL: req.ShareURL,
			TMDBID:   req.TMDBID,
			Season:   req.Season,
		},
		TaskName:        req.TaskName,
		SavePath:        req.SavePath,
		MountPath:       req.MountPath,
		RegisteredPaths: req.RegisteredPaths,
	})
	if err != nil {
		return lifecycle.StagingAudit{Retained: true, Reason: "staging audit failed: " + err.Error()}, err
	}
	reason := "staging does not belong to this copy"
	if audit.Eligible {
		reason = "local evidence complete; remote cleanup is not implemented in this build"
	} else if len(audit.Problems) > 0 {
		reason = strings.Join(audit.Problems, "; ")
	}
	return lifecycle.StagingAudit{
		Retained: true,
		Eligible: audit.Eligible,
		Reason:   reason,
		Detail: fmt.Sprintf("staging=%s local_media=%d registered_media=%d eligible=%t remote_deletion=false",
			audit.MountStaging, audit.LocalMedia, audit.RegisteredMedia, audit.Eligible),
	}, nil
}
