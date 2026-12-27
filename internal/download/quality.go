package download

import (
	"context"
	"errors"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

func (a jobAuthorization) planQuality(intent *registry.LocalSaveIntent) rules.QualityPolicy {
	if intent != nil {
		return a.decision.Quality(a.config, intent.TargetQuality, intent.MinQuality)
	}
	q := a.decision.Quality(a.config, a.grant.ExplicitUpgrade, "")
	q.Upgrade = rules.UpgradeManual
	return q
}

func snapshotQuality(job *registry.DownloadJob, q rules.QualityPolicy) {
	job.TargetQuality, job.MinQuality = q.Preferred, q.Minimum
	job.MinWidth, job.MinHeight = q.MinWidth, q.MinHeight
	job.QualityUpgrade, job.QualityRevision = string(q.Upgrade), q.Revision()
	job.LegacyQuality = q.Legacy
}

func jobQuality(job registry.DownloadJob) rules.QualityPolicy {
	return rules.QualityPolicy{
		Preferred: job.TargetQuality, Minimum: job.MinQuality,
		MinWidth: job.MinWidth, MinHeight: job.MinHeight,
		Upgrade: rules.UpgradePolicy(job.QualityUpgrade), Legacy: job.LegacyQuality,
	}
}

func (a jobAuthorization) currentQuality(job registry.DownloadJob, intent *registry.LocalSaveIntent) rules.QualityPolicy {
	q := jobQuality(job)
	if job.QualityRevision == "" {
		// A pre-v4 job has a target, but no recorded pixel floor.
		q.Tighten(a.config.Verify, "")
	}
	if job.UpgradeFrom != nil {
		a.grant.ExplicitUpgrade = job.TargetQuality
		q.Require(job.TargetQuality)
	}
	current := a.planQuality(intent)
	storedRank, _ := rules.QualityRank(q.Minimum)
	currentRank, _ := rules.QualityRank(current.Minimum)
	if currentRank > storedRank || currentRank == storedRank && !current.Legacy {
		q.Minimum, q.Legacy = current.Minimum, current.Legacy
	}
	q.MinWidth = max(q.MinWidth, current.MinWidth)
	q.MinHeight = max(q.MinHeight, current.MinHeight)
	return q
}

var (
	errQualityChanged = errors.New("the selected file no longer meets the current quality floor")
	errQualityUnknown = errors.New("cannot determine the resolution of the staged file")
)

func (r *Runner) checkAttemptQuality(ctx context.Context, job registry.DownloadJob, attempt registry.DownloadAttempt, candidate Candidate, quality rules.QualityPolicy) error {
	ingesting := job.State == registry.JobIngesting || job.State == registry.JobWaiting && job.ResumeState != nil && *job.ResumeState == string(registry.JobIngesting)
	if !ingesting {
		if quality.Rejection(candidate.Quality) != "" {
			return errQualityChanged
		}
		return nil
	}
	ledger, err := r.ledgerFor(ctx, attempt.ID, job)
	if err != nil {
		return err
	}
	w, h := ledger.MeasuredWidth, ledger.MeasuredHeight
	if job.QualityRevision == "" && (w == 0 || h == 0) {
		// Pre-v4 ledgers only establish the lower bound of the measured band.
		w, h = rules.QualityDimensions(ledger.MeasuredQuality)
	}
	if ledger.MeasuredQuality == "" || measuredQuality(Verification{Width: w, Height: h}) != ledger.MeasuredQuality {
		return errQualityUnknown
	}
	if w < quality.MinWidth || h < quality.MinHeight {
		return errQualityChanged
	}
	return nil
}

func (r *Runner) holdQuality(ctx context.Context, job registry.DownloadJob, cause error) (registry.DownloadJob, string, error) {
	reason := "quality_policy_changed"
	if errors.Is(cause, errQualityUnknown) {
		reason = "quality_unknown"
	}
	if job.State == registry.JobWaiting && job.WaitReason != nil && *job.WaitReason == reason && job.NextAttemptAt != nil && *job.NextAttemptAt > r.now().Unix() {
		return job, reason, nil
	}
	out, err := r.wait(ctx, job, reason, cause.Error(), r.now().Add(r.policyConfig().PollInterval))
	return out, reason, err
}
