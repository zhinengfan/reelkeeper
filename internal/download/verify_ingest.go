package download

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/mediaprobe"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func (r *Runner) advanceVerifying(ctx context.Context, job registry.DownloadJob) (registry.DownloadJob, string, error) {
	attempt, err := r.latestAttempt(ctx, job.ID)
	if err != nil {
		return job, "attempt", err
	}
	authorization, candidate, err := r.authorizeAttempt(ctx, job, attempt)
	if err != nil {
		return r.authorizationFailure(ctx, job, err)
	}
	if !r.matchesAttemptTarget(attempt) {
		return r.waitForAttemptTarget(ctx, job)
	}
	ledger, err := r.ledgerFor(ctx, attempt.ID, job)
	if err != nil {
		return r.failStep(ctx, job, "ledger", err.Error())
	}
	if ledger.SourceRelPath == nil || ledger.Bytes == nil {
		return r.failStep(ctx, job, "ledger", "selected source evidence missing")
	}
	if attempt.IsDelivery() {
		spec, err := r.deliveryInput(ctx, job, attempt)
		if err != nil || deliveryName(spec) != *ledger.SourceRelPath || spec.Bytes != *ledger.Bytes || ledger.SHA256 == nil {
			return r.waitDelivery(ctx, job, "delivery_record", 1)
		}
		return r.verifySource(ctx, job, attempt, ledger, authorization, candidate, ExternalFile{Name: *ledger.SourceRelPath, Size: spec.Bytes}, "")
	}
	handle := r.adapterHandle(*attempt.ExternalID)
	state, found, err := r.cfg.Adapter.Inspect(ctx, handle)
	if err != nil || !found || !exactExternalState(state, handle, r.cfg.SavePath, r.cfg.Category) || (!candidate.Selective && (!state.Complete || state.Progress < 1)) {
		return r.failStep(ctx, job, "torrent_changed", "torrent is no longer the exact complete managed task")
	}
	var selected ExternalFile
	if candidate.Selective {
		selected, err = r.boundFile(ctx, job, attempt, state)
		if err != nil || ledger.SourceFileIndex == nil || *ledger.SourceFileIndex != selected.Index {
			return r.failStep(ctx, job, "invalid_torrent_file", "bound file changed")
		}
	} else {
		files, err := r.cfg.Adapter.ListFiles(ctx, handle)
		if err != nil {
			return r.failStep(ctx, job, "files_changed", err.Error())
		}
		selected, err = selectEpisodeFile(files, state.SavePath, *job.Season, *job.Episode)
		if err != nil {
			return r.failStep(ctx, job, "invalid_torrent_file", err.Error())
		}
	}
	if selected.Progress != 1 || selected.Priority <= 0 || selected.Size != *ledger.Bytes || filepath.ToSlash(selected.Name) != *ledger.SourceRelPath {
		return r.failStep(ctx, job, "invalid_torrent_file", "selected file changed after downloading observation")
	}
	source, err := sourcePathUnderRoot(state.SavePath, selected.Name)
	if err != nil {
		return r.sourceFailure(ctx, job, err)
	}
	return r.verifySource(ctx, job, attempt, ledger, authorization, candidate, selected, source)
}

func (r *Runner) verifySource(ctx context.Context, job registry.DownloadJob, attempt registry.DownloadAttempt, ledger registry.DownloadAttemptEpisode, authorization jobAuthorization, candidate Candidate, selected ExternalFile, source string) (registry.DownloadJob, string, error) {
	episode, err := r.cfg.Store.GetEpisode(ctx, job.TMDBID, *job.Season, *job.Episode)
	if ctx.Err() != nil {
		return job, "episode_metadata", ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		out, waitErr := r.wait(ctx, job, "episode_metadata", "episode lookup timed out", r.now().Add(authorization.config.PollInterval))
		return out, "episode_metadata", waitErr
	}
	if err != nil {
		return r.failStep(ctx, job, "episode_metadata", err.Error())
	}
	if _, known := rules.QualityRank(candidate.Quality); !known && !attempt.IsDelivery() {
		capacity, err := r.checkCapacity(ctx, authorization.config, selected.Size)
		if err != nil {
			return job, "capacity", err
		}
		if !capacity.Sufficient {
			return r.waitForCandidateCapacity(ctx, job, authorization.config, selected.Size, capacity)
		}
		if checker, ok := r.cfg.Verifier.(interface{ CheckTools(context.Context) error }); ok {
			if err := checker.CheckTools(ctx); err != nil {
				return r.waitForVerifier(ctx, job, authorization.config)
			}
		}
	}
	stageDir := filepath.Join(r.cfg.StagingDir, fmt.Sprintf("job-%d-attempt-%d", job.ID, attempt.ID))
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return job, "staging", err
	}
	if err := r.checkPrivateStageDir(stageDir); err != nil {
		if !errors.Is(err, errUpgradeChanged) {
			return job, "staging", err
		}
		return r.failStep(ctx, job, "staging", "staging directory is not private")
	}
	mediaInfo, err := os.Stat(r.cfg.MediaRoot)
	if err != nil {
		return job, "staging_filesystem", err
	}
	stageInfo, err := os.Stat(stageDir)
	if err != nil {
		return job, "staging_filesystem", err
	}
	mediaDev, _, mediaOK := deviceInode(mediaInfo)
	stageDev, _, stageOK := deviceInode(stageInfo)
	if !mediaOK || !stageOK || mediaDev != stageDev {
		return r.failStep(ctx, job, "staging_filesystem", "private staging and destination media root are on different filesystems")
	}
	stagePath := filepath.Join(stageDir, filepath.Base(selected.Name))
	var dev, ino uint64
	var digest string
	if attempt.IsDelivery() {
		step, err := r.cfg.Store.DeliveryStep(ctx, attempt.ID, registry.DeliveryFetch)
		if err != nil {
			return job, "delivery_receipt", err
		}
		receipt, err := r.stagedReceipt(ctx, step)
		if err != nil {
			return r.waitDelivery(ctx, job, "delivery_record", 1)
		}
		observed, err := stageEvidence(ctx, stagePath, selected.Size, *ledger.SHA256)
		if err != nil || observed != receipt {
			return r.waitDelivery(ctx, job, "staging_changed", 1)
		}
		dev, ino, digest = receipt.Dev, receipt.Ino, receipt.Digest
	} else {
		_, dev, ino, digest, err = copyToStaging(ctx, source, stagePath, selected.Size)
	}
	if errors.Is(err, os.ErrNotExist) {
		return r.sourceFailure(ctx, job, err)
	}
	if err != nil {
		return r.failStep(ctx, job, "staging", err.Error())
	}
	if ledger.SHA256 != nil && !strings.EqualFold(*ledger.SHA256, digest) {
		return r.failStep(ctx, job, "staging", "retained staging file changed")
	}
	if err := r.hook(ctx, "staging", map[string]any{"job_id": job.ID, "attempt_id": attempt.ID, "path": stagePath, "dev": dev, "ino": ino, "sha256": digest}); err != nil {
		return job, "staging", err
	}
	policy := verifyPolicy(authorization.config.Verify, authorization.quality, episode, selected.Size, digest)
	verification, err := r.cfg.Verifier.Verify(ctx, stagePath, policy)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return job, "verification", ctxErr
	}
	probed := err == nil
	if probed {
		err = ValidateVerification(verification, policy)
	}
	ledger.MeasuredQuality = measuredQuality(verification)
	ledger.MeasuredWidth, ledger.MeasuredHeight = max(0, verification.Width), max(0, verification.Height)
	if mediaprobe.ClassOf(err) == mediaprobe.ClassInvalidDimensions || errors.Is(err, errQualityUnknown) || err == nil && ledger.MeasuredQuality == "" {
		err = errQualityUnknown
	}
	if errors.Is(err, errBelowQuality) && (!authorization.quality.Legacy || authorization.quality.Minimum != job.MinQuality) &&
		verification.Width >= job.MinWidth && verification.Height >= job.MinHeight {
		err = errQualityChanged
	}
	if errors.Is(err, errQualityUnknown) || errors.Is(err, errQualityChanged) {
		ledger.SHA256 = stringPtr(digest)
		if saveErr := r.cfg.Store.UpsertAttemptEpisode(ctx, ledger); saveErr != nil {
			return job, "ledger", saveErr
		}
		return r.holdQuality(ctx, job, err)
	}
	if job.UpgradeFrom != nil && err == nil {
		old, oldKnown := rules.QualityRank(authorization.localQuality)
		measured, known := rules.QualityRank(ledger.MeasuredQuality)
		target, targetKnown := rules.QualityRank(job.TargetQuality)
		if !oldKnown || !known || !targetKnown || measured <= old || measured < target {
			err = fmt.Errorf("%w: measured %dx%d cannot upgrade %s to %s", ErrVerification, verification.Width, verification.Height, authorization.localQuality, job.TargetQuality)
		}
	}
	if err != nil {
		if attempt.IsDelivery() && (toolUnavailable(err) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			return r.waitForVerifier(ctx, job, authorization.config)
		}
		reason := verificationRejection(verification, err, digest)
		if (attempt.IsDelivery() && reason == "") || inconclusiveProbe(err) {
			if ledger.SHA256 == nil {
				ledger.SHA256 = stringPtr(digest)
				if err := r.cfg.Store.UpsertAttemptEpisode(ctx, ledger); err != nil {
					return job, "ledger", err
				}
			}
			return r.waitForStep(ctx, job, "verification", registry.VerificationReview)
		}
		if probed && verification.Complete && verification.Bytes == selected.Size && strings.EqualFold(verification.SHA256, digest) &&
			verification.VideoStreams > 0 && verification.AudioStreams > 0 && verification.DecodedFrames > 0 &&
			verification.Duration > 0 && outsideRuntime(verification.Duration, policy) {
			reason = durationPrefix + strconv.FormatInt(int64(verification.Duration), 10)
		} else if attempt.DownloaderKind == rules.SourceKindPan && verification.Complete && !errors.Is(err, errBelowQuality) {
			reason = "invalid_media"
		}
		if removeErr := removeExactFile(stagePath, dev, ino, selected.Size, digest); removeErr != nil {
			return r.failStep(ctx, job, "staging_cleanup", removeErr.Error())
		}
		if toolUnavailable(err) {
			return r.waitForVerifier(ctx, job, authorization.config)
		}
		if attempt.DownloaderKind == rules.SourceKindPan {
			return r.rejectFile(ctx, job, attempt, ledger, reason, r.handoff == nil)
		}
		if reason != "" && !attempt.IsDelivery() && (candidate.Manifest || job.UpgradeFrom != nil) {
			unplayable := verification.VideoStreams < 1 || verification.AudioStreams < 1 || verification.DecodedFrames < 1
			if mediaprobe.ClassOf(err) == mediaprobe.ClassDecodeFailed ||
				verification.Complete && verification.Bytes == selected.Size && unplayable {
				reason = "invalid_media"
			}
			return r.rejectFile(ctx, job, attempt, ledger, reason, candidate.Manifest)
		}
		return r.failStep(ctx, job, "verification", err.Error())
	}
	ledger.State = registry.AttemptEpisodeVerified
	ledger.Bytes, ledger.SHA256 = int64Ptr(verification.Bytes), stringPtr(verification.SHA256)
	if err := r.cfg.Store.UpsertAttemptEpisode(ctx, ledger); err != nil {
		return job, "ledger", err
	}
	out, err := r.transition(ctx, job, registry.JobIngesting, registry.JobTransition{})
	return out, "ingesting", err
}

func inconclusiveProbe(err error) bool {
	switch mediaprobe.ClassOf(err) {
	case mediaprobe.ClassProbeFailed, mediaprobe.ClassProbeMalformed:
		return true
	case mediaprobe.ClassDecodeFailed:
		// A command killed at its own deadline may report only the signal.
		var exit *exec.ExitError
		var start *os.PathError
		return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
			errors.As(err, &start) || errors.As(err, &exit) && exit.ExitCode() < 0
	}
	return false
}

// The v4 per-file rejection code carries the measured nanoseconds. A later
// search must use the current runtime and tolerance, not the old verdict.
const durationPrefix = "duration_ns_"

func rejectedDuration(reason string) (time.Duration, bool) {
	raw, ok := strings.CutPrefix(reason, durationPrefix)
	if !ok {
		return 0, false
	}
	ns, err := strconv.ParseInt(raw, 10, 64)
	return time.Duration(ns), err == nil && ns > 0
}

func outsideRuntime(actual time.Duration, policy VerifyPolicy) bool {
	if policy.ExpectedDuration <= 0 {
		return actual < policy.MinDuration
	}
	expected := float64(policy.ExpectedDuration)
	return actual < time.Duration(expected*(1-policy.DurationTolerance)) ||
		actual > time.Duration(expected*(1+policy.DurationTolerance))
}

func (r *Runner) waitForVerifier(ctx context.Context, job registry.DownloadJob, cfg rules.DownloadRules) (registry.DownloadJob, string, error) {
	out, err := r.wait(ctx, job, "verifier_unavailable", "ffmpeg or ffprobe unavailable", r.now().Add(cfg.PollInterval))
	return out, "verifier_unavailable", err
}

func verifyPolicy(cfg rules.DownloadVerifyRules, quality rules.QualityPolicy, episode registry.Episode, size int64, digest string) VerifyPolicy {
	expected := time.Duration(0)
	if episode.RuntimeMinutes != nil && *episode.RuntimeMinutes > 0 {
		expected = time.Duration(*episode.RuntimeMinutes) * time.Minute
	}
	return VerifyPolicy{
		floorResolved: true,
		Probe:         cfg.Probe, Decode: cfg.Decode, Hash: cfg.Hash,
		EnforceQualityFloor: cfg.EnforceQualityFloor, MinWidth: quality.MinWidth, MinHeight: quality.MinHeight,
		ResolutionTolerance: cfg.ResolutionTolerance, TargetQuality: quality.Preferred,
		MinQuality: quality.Minimum, ExpectedBytes: size,
		MinDuration: cfg.MinDuration, ExpectedDuration: expected,
		DurationTolerance: cfg.TMDBDurationTolerance, ExpectedSHA256: digest,
	}
}

func (r *Runner) ledgerFor(ctx context.Context, attemptID int64, job registry.DownloadJob) (registry.DownloadAttemptEpisode, error) {
	rows, err := r.cfg.Store.ListAttemptEpisodes(ctx, attemptID)
	if err != nil {
		return registry.DownloadAttemptEpisode{}, err
	}
	for _, row := range rows {
		if row.Season == *job.Season && row.Episode == *job.Episode {
			return row, nil
		}
	}
	return registry.DownloadAttemptEpisode{}, fmt.Errorf("download: attempt ledger row missing: %w", store.ErrNotFound)
}

func (r *Runner) resumeIngest(ctx context.Context, job registry.DownloadJob) (registry.DownloadJob, error) {
	if job.State != registry.JobWaiting {
		return job, nil
	}
	return r.transition(ctx, job, registry.JobIngesting, registry.JobTransition{})
}

func (r *Runner) advanceIngesting(ctx context.Context, job registry.DownloadJob) (registry.DownloadJob, string, error) {
	attempt, err := r.latestAttempt(ctx, job.ID)
	if err != nil {
		return job, "attempt", err
	}
	ingests, err := r.cfg.Store.ListIngests(ctx, store.IngestFilter{AttemptID: attempt.ID})
	if err != nil {
		return job, "ingest_lookup", err
	}
	if len(ingests) > 0 {
		return r.recoverIngest(ctx, job, attempt, ingests[0])
	}
	auth, _, err := r.authorizeAttempt(ctx, job, attempt)
	if err != nil {
		if deniedGrant(err) {
			if cleanErr := r.removeUnpreparedStaging(ctx, job, attempt); cleanErr != nil {
				return job, "staging", cleanErr
			}
		}
		return r.authorizationFailure(ctx, job, err)
	}
	if job.State == registry.JobWaiting {
		out, err := r.resumeIngest(ctx, job)
		return out, "resume", err
	}
	return r.prepareIngest(ctx, job, attempt, auth.title)
}

func (r *Runner) prepareIngest(ctx context.Context, job registry.DownloadJob, attempt registry.DownloadAttempt, title *registry.Title) (registry.DownloadJob, string, error) {
	ledger, err := r.ledgerFor(ctx, attempt.ID, job)
	if err != nil {
		return r.failStep(ctx, job, "ledger", err.Error())
	}
	if ledger.State != registry.AttemptEpisodeVerified || ledger.SourceRelPath == nil || ledger.Bytes == nil || ledger.SHA256 == nil {
		return r.failStep(ctx, job, "ledger", "verification evidence is incomplete")
	}
	stagePath := filepath.Join(r.cfg.StagingDir, fmt.Sprintf("job-%d-attempt-%d", job.ID, attempt.ID), filepath.Base(*ledger.SourceRelPath))
	info, dev, ino, err := regularIdentity(stagePath)
	if err != nil {
		return r.failStep(ctx, job, "staging", err.Error())
	}
	if info.Size() != *ledger.Bytes {
		return r.failStep(ctx, job, "staging", "staging size changed")
	}
	if err := verifyFileEvidence(stagePath, dev, ino, *ledger.Bytes, *ledger.SHA256); err != nil {
		return r.failStep(ctx, job, "staging", err.Error())
	}
	finalPath, err := r.cfg.Library.ExpectedPath(title, *job.Season, *job.Episode, ledger.MeasuredQuality, filepath.Ext(*ledger.SourceRelPath))
	if err != nil {
		return r.failStep(ctx, job, "final_path", err.Error())
	}
	if !filepath.IsAbs(finalPath) || !libraryfile.WithinRoot(r.cfg.MediaRoot, finalPath) {
		return r.failStep(ctx, job, "final_path", "final path is outside the configured media root")
	}
	if _, statErr := os.Lstat(finalPath); statErr == nil {
		if job.UpgradeFrom != nil || verifyFileEvidence(finalPath, dev, ino, *ledger.Bytes, *ledger.SHA256) != nil {
			return r.failStep(ctx, job, "destination_exists", "final path is occupied by another file")
		}
	} else if !os.IsNotExist(statErr) {
		return r.failStep(ctx, job, "destination_exists", statErr.Error())
	}
	var oldID *int64
	var oldPath, oldSHA, archivePath *string
	if job.UpgradeFrom != nil {
		archivePath = stringPtr(r.upgradeArchivePath(job, attempt.ID))
	} else {
		oldID, oldPath, oldSHA, err = r.oldStrmEvidence(ctx, job)
		if err != nil {
			return r.failStep(ctx, job, "old_strm", err.Error())
		}
	}
	rootInfo, err := os.Stat(r.cfg.MediaRoot)
	if err != nil {
		return r.failStep(ctx, job, "media_root", err.Error())
	}
	rootDev, rootIno, ok := deviceInode(rootInfo)
	if !ok {
		return r.failStep(ctx, job, "media_root", "media root identity unavailable")
	}
	rootID := fmt.Sprintf("%d:%d", rootDev, rootIno)
	format := strings.TrimPrefix(strings.ToLower(filepath.Ext(finalPath)), ".")
	ingest, err := r.cfg.Store.PrepareIngest(ctx, registry.LibraryIngest{
		AttemptID: attempt.ID, MediaType: job.MediaType, TMDBID: job.TMDBID,
		Season: job.Season, Episode: job.Episode, State: registry.IngestPrepared,
		MediaRootID: stringPtr(rootID), StagingPath: stagePath, StagedDev: int64(dev), StagedIno: int64(ino),
		StagedSHA256: *ledger.SHA256, StagedBytes: *ledger.Bytes, Format: format,
		FinalPath: finalPath, OldStrmArtifactID: oldID, OldStrmPath: oldPath, OldStrmSHA256: oldSHA,
		RollbackArchivePath: archivePath,
	})
	if err != nil {
		return job, "prepare_ingest", err
	}
	if err := r.hook(ctx, "prepared", map[string]any{"job_id": job.ID, "ingest_id": ingest.ID, "path": stagePath}); err != nil {
		return job, "prepared", err
	}
	return job, "prepared", nil
}

func (r *Runner) oldStrmEvidence(ctx context.Context, job registry.DownloadJob) (*int64, *string, *string, error) {
	artifacts, err := r.cfg.Store.ListArtifactsFiltered(ctx, store.ArtifactFilter{TMDBID: job.TMDBID, Kind: "strm"})
	if err != nil {
		return nil, nil, nil, err
	}
	var found *registry.Artifact
	for i := range artifacts {
		artifact := &artifacts[i]
		if artifact.Season != nil && artifact.Episode != nil && *artifact.Season == *job.Season && *artifact.Episode == *job.Episode && artifact.Path != nil {
			if found != nil {
				return nil, nil, nil, errors.New("download: multiple strm artifacts for one episode")
			}
			found = artifact
		}
	}
	if found == nil {
		return nil, nil, nil, nil
	}
	info, err := os.Lstat(*found.Path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, nil, nil, nil
	}
	digest, _, err := libraryfile.HashLocalFile(ctx, *found.Path)
	if err != nil {
		return nil, nil, nil, err
	}
	return int64Ptr(found.ID), stringPtr(*found.Path), stringPtr(digest), nil
}

func (r *Runner) publishIngest(ctx context.Context, job registry.DownloadJob, attempt registry.DownloadAttempt, ingest registry.LibraryIngest) (registry.DownloadJob, string, error) {
	prepared := PreparedFile{Path: ingest.FinalPath, Dev: uint64(ingest.StagedDev), Ino: uint64(ingest.StagedIno), Size: ingest.StagedBytes, SHA256: ingest.StagedSHA256}
	_, statErr := os.Lstat(ingest.FinalPath)
	finalExists := statErr == nil
	if !finalExists && !os.IsNotExist(statErr) {
		return job, "final_path", statErr
	}
	if !finalExists {
		if err := checkIngestBytes(ingest.StagingPath, ingest); err != nil {
			return r.ingestFailure(ctx, job, ingest, err)
		}
		unlock, err := r.cfg.Locks.LockLibrary(ctx)
		if err != nil {
			return job, "library_lock", err
		}
		defer unlock()
		current, err := r.cfg.Store.GetJob(ctx, job.ID)
		if err != nil {
			return job, "job", err
		}
		if current.State == registry.JobCanceled {
			return r.rollbackIngest(ctx, job, ingest)
		}
		if _, _, err := r.authorizeAttempt(ctx, current, attempt); err != nil {
			return r.ingestFailure(ctx, job, ingest, err)
		}
		if job.UpgradeFrom != nil {
			if err := r.cfg.Store.CheckDispatch(); err != nil {
				return job, "maintenance", err
			}
			if err := r.backupUpgrade(ctx, current, ingest); err != nil {
				return r.ingestFailure(ctx, job, ingest, err)
			}
		}
	}
	job, err := r.resumeIngest(ctx, job)
	if err != nil {
		return job, "resume", err
	}
	source := ingest.StagingPath
	if finalExists {
		source = ingest.FinalPath
	}
	if err := r.cfg.Store.CheckDispatch(); err != nil {
		return job, "maintenance", err
	}
	file, err := r.cfg.Library.Publish(ctx, source, ingest.FinalPath, prepared)
	if err != nil {
		if errors.Is(err, libraryfile.ErrDestinationExists) {
			return r.holdRegistration(ctx, job, "destination_conflict")
		}
		return job, "publish", err
	}
	if file.Path != prepared.Path || file.Dev != prepared.Dev || file.Ino != prepared.Ino || file.Size != prepared.Size || !strings.EqualFold(file.SHA256, prepared.SHA256) {
		return r.holdRegistration(ctx, job, "publication_mismatch")
	}
	published, err := r.cfg.Store.TransitionIngest(ctx, ingest.ID, ingest.Version, registry.IngestPublished, "")
	if err != nil {
		return job, "publish_state", err
	}
	if err := r.hook(ctx, "published", map[string]any{"job_id": job.ID, "ingest_id": published.ID}); err != nil {
		return job, "published", err
	}
	return job, "published", nil
}

func (r *Runner) holdRegistration(ctx context.Context, job registry.DownloadJob, detail string) (registry.DownloadJob, string, error) {
	const reason = "registration_review"
	if job.State.ClosesCoordinate() || job.Paused() || job.State == registry.JobWaiting && job.WaitReason != nil &&
		*job.WaitReason == reason && job.NextAttemptAt != nil && *job.NextAttemptAt > r.now().Unix() {
		return job, reason, nil
	}
	out, err := r.wait(ctx, job, reason, detail, r.now().Add(max(time.Minute, r.policyConfig().PollInterval)))
	return out, reason, err
}

func (r *Runner) checkPublished(ctx context.Context, job registry.DownloadJob, attempt registry.DownloadAttempt, ingest registry.LibraryIngest) error {
	if err := checkLinks(ingest, ingest.FinalPath); err != nil {
		return err
	}
	// Recheck the grant before reading a potentially large file on every recovery pass.
	if _, _, err := r.authorizeAttemptForPath(ctx, job, attempt, ingest.FinalPath); err != nil {
		return err
	}
	if job.UpgradeFrom != nil {
		old, err := r.verifyUpgradeFiles(ctx, job, ingest)
		if err != nil {
			return err
		}
		if err := checkLinks(old, old.FinalPath); err != nil {
			return err
		}
	} else if err := checkIngestBytes(ingest.FinalPath, ingest); err != nil {
		return err
	}
	return nil
}

func (r *Runner) commitIngest(ctx context.Context, job registry.DownloadJob, attempt registry.DownloadAttempt, ingest registry.LibraryIngest) (registry.DownloadJob, string, error) {
	if job.State.ClosesCoordinate() || job.Paused() {
		return job, "registration_review", nil
	}
	if err := r.hook(ctx, "transaction_b_before", map[string]any{"job_id": job.ID, "ingest_id": ingest.ID}); err != nil {
		return job, "transaction_b_before", err
	}
	if valid, err := r.validIngestPath(ingest); err != nil {
		return job, "ingest_path", err
	} else if !valid {
		return r.holdRegistration(ctx, job, "media_root_changed")
	}
	if err := r.checkPublished(ctx, job, attempt, ingest); err != nil {
		switch {
		case errors.Is(err, errUpgradeChanged):
			return r.holdRegistration(ctx, job, "file_changed")
		case errors.Is(err, errFavoritePending), errors.Is(err, errEpisodePending):
			return r.authorizationFailure(ctx, job, err)
		case deniedGrant(err), errors.Is(err, errQualityChanged), errors.Is(err, errQualityUnknown):
			return r.holdRegistration(ctx, job, "authorization_changed")
		}
		return job, "ingest_check", err
	}
	unlock, err := r.cfg.Locks.LockLibrary(ctx)
	if err != nil {
		return job, "library_lock", err
	}
	err = checkLinks(ingest, ingest.FinalPath)
	if err == nil && job.UpgradeFrom != nil {
		var old registry.LibraryIngest
		old, err = r.upgradePredecessor(ctx, job, ingest)
		if err == nil {
			err = checkLinks(old, old.FinalPath, *ingest.RollbackArchivePath)
		}
	}
	if err != nil {
		unlock()
		if errors.Is(err, errUpgradeChanged) {
			return r.holdRegistration(ctx, job, "file_changed")
		}
		return job, "ingest_check", err
	}
	job, err = r.resumeIngest(ctx, job)
	if err != nil {
		unlock()
		return job, "resume", err
	}
	committed, err := r.cfg.Store.CommitDownloadIngest(ctx, ingest.ID, ingest.Version)
	unlock()
	if err != nil {
		current, readErr := r.cfg.Store.GetIngest(ctx, ingest.ID)
		if readErr == nil && current.State == registry.IngestCommitted {
			committed = current
		} else if errors.Is(err, store.ErrArtifactConflict) || errors.Is(err, store.ErrRegistrationDenied) || errors.Is(err, store.ErrWithdrawn) {
			return r.holdRegistration(ctx, job, "registration_conflict")
		} else {
			out, waitErr := r.wait(ctx, job, "registration_retry", "registration_interrupted", r.now().Add(r.policyConfig().PollInterval))
			return out, "commit_unknown", joinErrors(err, waitErr)
		}
	}
	if err := r.hook(ctx, "transaction_b_after", map[string]any{"job_id": job.ID, "ingest_id": committed.ID}); err != nil {
		return job, "transaction_b_after", err
	}
	return r.finishCommitted(ctx, job, committed)
}

func (r *Runner) finishCommitted(ctx context.Context, job registry.DownloadJob, ingest registry.LibraryIngest) (registry.DownloadJob, string, error) {
	current, err := r.cfg.Store.GetJob(ctx, job.ID)
	if err != nil {
		return job, "job", err
	}
	current, err = r.resumeIngest(ctx, current)
	if err != nil {
		return job, "resume", err
	}
	if current.UpgradeFrom != nil && ingest.CleanedAt == nil {
		if err := r.retireUpgrade(ctx, current, ingest); err != nil {
			return current, "retire_upgrade", err
		}
	}
	if current.State == registry.JobIngesting {
		current, err = r.transition(ctx, current, registry.JobCompleted, registry.JobTransition{})
		if err != nil {
			return current, "complete_job", err
		}
	}
	// Cleanup-side failures are secondary to the committed fact: the job is
	// already recorded as Completed and the ingest is never rolled back. They
	// are recorded (a log line plus the returned error) instead of skipping the
	// rest of the finalization — the scan notification must not wait on staging
	// housekeeping. CleanedAt stays nil, so the next Recover retries the cleanup.
	// The ingest is only replaced when a mark actually lands: a failed mark
	// returns a zero row, and overwriting the committed ingest with it would
	// send the scan notification an empty path and mark it under id 0.
	if err := r.cfg.Store.CheckDispatch(); err != nil {
		return current, "maintenance", err
	}
	var tailErr error
	if ingest.CleanedAt == nil {
		if err := r.cleanupStaging(ingest); err != nil {
			r.logStagingCleanupFailed(job, ingest, err)
			tailErr = fmt.Errorf("staging cleanup: %w", err)
		} else {
			marked, markErr := r.cfg.Store.MarkIngestCleaned(ctx, ingest.ID, ingest.Version, r.now().Unix())
			if markErr != nil {
				tailErr = fmt.Errorf("mark ingest cleaned: %w", markErr)
			} else {
				ingest = marked
			}
		}
	}
	if ingest.ScanNotifiedAt == nil && r.cfg.ScanNotifier != nil {
		if err := r.cfg.Store.CheckDispatch(); err != nil {
			return current, "maintenance", err
		}
		if err := r.cfg.ScanNotifier.Notify(ctx, ingest.FinalPath); err != nil {
			return current, "scan", joinErrors(tailErr, err)
		}
		ingest, err = r.cfg.Store.MarkIngestScanNotified(ctx, ingest.ID, ingest.Version, r.now().Unix())
		if err != nil {
			return current, "scan_state", joinErrors(tailErr, err)
		}
	}
	return current, "completed", tailErr
}

// joinErrors joins the non-nil errors only. errors.Join with a single non-nil
// argument still wraps it in a *joinError: errors.Is and errors.As walk through
// it anyway (its Unwrap reports the members), but a direct type assertion
// err.(T) on the original would miss — when only one failure exists, its own
// type is what must survive. Two or more failures join as usual.
func joinErrors(errs ...error) error {
	var nonNil []error
	for _, err := range errs {
		if err != nil {
			nonNil = append(nonNil, err)
		}
	}
	switch len(nonNil) {
	case 0:
		return nil
	case 1:
		return nonNil[0]
	default:
		return errors.Join(nonNil...)
	}
}

// logStagingCleanupFailed records the one cleanup failure the round cannot fix
// by itself: staging housekeeping failed after the ingest committed. The error
// also travels back through the step so the round report carries it.
func (r *Runner) logStagingCleanupFailed(job registry.DownloadJob, ingest registry.LibraryIngest, err error) {
	if r.cfg.Logger == nil {
		return
	}
	r.cfg.Logger.Warn("download.staging_cleanup_failed", map[string]any{
		"job_id":    job.ID,
		"ingest_id": ingest.ID,
		"error":     rklog.Redact(err.Error()),
		"detail":    "staging not marked cleaned; the next Recover retries the cleanup",
	})
}

func (r *Runner) cleanupStaging(ingest registry.LibraryIngest) error {
	if _, err := os.Lstat(ingest.StagingPath); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	if err := removeExactFile(ingest.StagingPath, uint64(ingest.StagedDev), uint64(ingest.StagedIno), ingest.StagedBytes, ingest.StagedSHA256); err != nil {
		return err
	}
	if err := libraryfile.SyncDir(filepath.Dir(ingest.StagingPath)); err != nil {
		// The delete completed but is not on disk yet: a persistence fact must
		// be voiced, never swallowed.
		return fmt.Errorf("sync staging directory after cleanup: %w", err)
	}
	return nil
}

func (r *Runner) rollbackIngest(ctx context.Context, job registry.DownloadJob, ingest registry.LibraryIngest) (registry.DownloadJob, string, error) {
	reason := "ingest authorization or evidence failed"
	if ingest.RollbackReason != nil && strings.TrimSpace(*ingest.RollbackReason) != "" {
		reason = *ingest.RollbackReason
	}
	if ingest.State == registry.IngestRolledBack {
		// Only cleanup and the job transition remain. The library path may
		// already belong to someone else after a restart.
		return r.finishRollback(ctx, job, ingest, reason)
	}
	if ingest.State != registry.IngestRollingBack {
		var err error
		ingest, err = r.cfg.Store.RollbackIngest(ctx, ingest.ID, ingest.Version, reason)
		if err != nil {
			return job, "rollback_intent", err
		}
	}
	if err := r.hook(ctx, "rolling_back", map[string]any{"job_id": job.ID, "ingest_id": ingest.ID}); err != nil {
		return job, "rolling_back", err
	}
	if _, err := os.Lstat(ingest.FinalPath); err == nil {
		return r.holdRegistration(ctx, job, "destination_conflict")
	} else if !os.IsNotExist(err) {
		return job, "rollback", err
	}
	ingest, err := r.cfg.Store.TransitionIngest(ctx, ingest.ID, ingest.Version, registry.IngestRolledBack, reason)
	if err != nil {
		return job, "rollback_state", err
	}
	return r.finishRollback(ctx, job, ingest, reason)
}

func (r *Runner) finishRollback(ctx context.Context, job registry.DownloadJob, ingest registry.LibraryIngest, reason string) (registry.DownloadJob, string, error) {
	var tailErr error
	if err := r.cleanupStaging(ingest); err != nil {
		tailErr = fmt.Errorf("staging cleanup: %w", err)
	}
	current, err := r.cfg.Store.GetJob(ctx, job.ID)
	if err != nil {
		return job, "job", joinErrors(err, tailErr)
	}
	if !current.State.ClosesCoordinate() {
		out, err := r.fail(ctx, current, "ingest_rollback", reason)
		return out, "rolled_back", joinErrors(err, tailErr)
	}
	return current, "rolled_back", tailErr
}
