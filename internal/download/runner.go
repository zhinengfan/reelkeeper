package download

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

type Runner struct {
	service  *dispatch
	input    *StoredPayload
	handoff  *StoredPayload
	shareRef string
	kinds    []string
	delivery *Drive
	cfg      Config
}

func New(cfg Config) (*Runner, error) {
	if cfg.Policy == nil || cfg.Store == nil || cfg.Adapter == nil && len(cfg.Drives) == 0 && len(cfg.Instances) == 0 {
		return nil, errors.New("download: policy, store and a delivery channel are required")
	}
	for name, path := range map[string]string{
		"media root":        cfg.MediaRoot,
		"private directory": cfg.PrivateDir,
		"staging directory": cfg.StagingDir,
		"lock directory":    cfg.LockDir,
	} {
		if strings.TrimSpace(path) == "" || !filepath.IsAbs(path) {
			return nil, fmt.Errorf("download: %s must be an absolute path", name)
		}
	}
	if libraryfile.WithinRoot(cfg.MediaRoot, cfg.StagingDir) || libraryfile.WithinRoot(cfg.MediaRoot, cfg.PrivateDir) {
		return nil, errors.New("download: private payload/staging directories must be outside the media scan root")
	}
	if cfg.Adapter != nil && !filepath.IsAbs(cfg.SavePath) {
		return nil, errors.New("download: download save path must be an absolute path")
	}
	if cfg.Adapter != nil && strings.TrimSpace(cfg.Category) == "" {
		return nil, errors.New("download: an explicit adapter category is required for exact reconciliation")
	}
	if err := rules.ValidateDownloadRules(cfg.Policy.DownloadConfig()); err != nil {
		return nil, err
	}
	if cfg.Adapter != nil {
		if cfg.AdapterKind == "" {
			cfg.AdapterKind = cfg.Adapter.Kind()
		}
		if cfg.AdapterInstanceID == "" {
			cfg.AdapterInstanceID = cfg.Adapter.InstanceID()
		}
		if cfg.AdapterKind == "" || cfg.AdapterInstanceID == "" {
			return nil, errors.New("download: adapter kind/instance are required")
		}
		if cfg.Indexer == nil {
			cfg.Indexer, _ = cfg.Adapter.(BTIndexer)
		}
	}
	if err := validateDrives(&cfg); err != nil {
		return nil, err
	}
	if len(cfg.Instances) != 0 {
		instances := make(map[string]Instance, len(cfg.Instances))
		for id, endpoint := range cfg.Instances {
			if endpoint.Driver == nil || id == "" || endpoint.Driver.InstanceID() != id || endpoint.Driver.Kind() != "bt" ||
				!filepath.IsAbs(endpoint.SavePath) || endpoint.Category == "" || endpoint.Identity == "" {
				return nil, fmt.Errorf("download: incomplete downloader instance %q", id)
			}
			instances[id] = endpoint
		}
		cfg.Instances = instances
		if cfg.Adapter != nil {
			e, ok := instances[cfg.AdapterInstanceID]
			if !ok || e.SavePath != cfg.SavePath || e.Category != cfg.Category {
				return nil, errors.New("download: default target is not in the instance catalog")
			}
			cfg.Adapter, cfg.Identity = e.Driver, e.Identity
		}
	}
	if cfg.Payloads == nil {
		payloads, err := NewFilePayloadStore(cfg.PrivateDir)
		if err != nil {
			return nil, err
		}
		cfg.Payloads = payloads
	}
	if cfg.Capacity == nil {
		cfg.Capacity = systemCapacity{}
	}
	if cfg.Verifier == nil {
		cfg.Verifier = probeVerifier{ffprobe: cfg.FFprobePath, ffmpeg: cfg.FFMpegPath}
	}
	if cfg.Library == nil {
		cfg.Library = systemLibrary{root: cfg.MediaRoot}
	}
	if cfg.Locks == nil {
		cfg.Locks = fileLocks{dir: cfg.LockDir}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Hooks == nil {
		cfg.Hooks = noopHooks{}
	}
	return &Runner{cfg: cfg}, nil
}

func (r *Runner) now() time.Time { return r.cfg.Now().UTC() }

func (r *Runner) hook(ctx context.Context, boundary string, fields map[string]any) error {
	return r.cfg.Hooks.Boundary(ctx, boundary, fields)
}

func (r *Runner) policyConfig() rules.DownloadRules { return r.cfg.Policy.DownloadConfig().Effective() }

func (r *Runner) adapterHandle(id string) ExternalHandle {
	return ExternalHandle{InstanceID: r.cfg.AdapterInstanceID, ID: id}
}

func (r *Runner) matchesAttemptTarget(attempt registry.DownloadAttempt) bool {
	if attempt.IsDelivery() {
		d := r.delivery
		return d != nil && attempt.DownloaderInstanceID == d.ID && attempt.Category != nil && *attempt.Category == d.Identity && attempt.SavePath != nil && *attempt.SavePath == r.deliveryRoot(*d)
	}
	return r.cfg.Adapter != nil && attempt.DownloaderKind == r.cfg.AdapterKind && attempt.DownloaderInstanceID == r.cfg.AdapterInstanceID &&
		attempt.SavePath != nil && filepath.Clean(*attempt.SavePath) == filepath.Clean(r.cfg.SavePath) &&
		attempt.Category != nil && *attempt.Category == r.cfg.Category
}

func (r *Runner) waitForAttemptTarget(ctx context.Context, job registry.DownloadJob) (registry.DownloadJob, string, error) {
	out, err := r.wait(ctx, job, "external_conflict", "configured downloader instance/path/category differs from the recorded attempt", r.now().Add(r.policyConfig().PollInterval))
	return out, "external_conflict", err
}

func (r *Runner) transition(ctx context.Context, job registry.DownloadJob, next registry.JobState, opts registry.JobTransition) (registry.DownloadJob, error) {
	out, err := r.cfg.Store.TransitionJob(ctx, job.ID, job.Version, next, opts)
	r.logTransition(ctx, job, next, opts, err)
	return out, err
}

// logTransition writes one structured line per job state transition: which job,
// from which state to which state, the attempt it belongs to, and — when the
// transition did not land — why. The attempt id is the latest one for the job;
// it is omitted only when the job has no attempt yet (e.g. requested→searching)
// or the lookup itself failed, which must not mask the transition fact.
//
// The level carries the outcome, not just the call: a transition that landed
// on failed, or landed on waiting with an error class, is a warn — an operator
// filtering warn/error must see every download failure, and error_detail is the
// human reason the class code alone cannot give. A transition that did not
// land at all (the store refused it) is an error. tmdb/season/episode and the
// round id align these lines with lifecycle.step and with the rest of the round.
func (r *Runner) logTransition(ctx context.Context, job registry.DownloadJob, next registry.JobState, opts registry.JobTransition, err error) {
	if r.cfg.Logger == nil {
		return
	}
	fields := map[string]any{
		"job_id": job.ID,
		"from":   string(job.State),
		"to":     string(next),
	}
	if job.TMDBID > 0 {
		fields["tmdb_id"] = job.TMDBID
	}
	if job.Season != nil {
		fields["season"] = *job.Season
	}
	if job.Episode != nil {
		fields["episode"] = *job.Episode
	}
	if round := rklog.RoundFrom(ctx); round != "" {
		fields["round"] = round
	}
	if attempts, listErr := r.cfg.Store.ListAttempts(ctx, job.ID); listErr == nil && len(attempts) > 0 {
		fields["attempt_id"] = attempts[0].ID
	}
	if opts.ErrorClass != "" {
		fields["error_class"] = opts.ErrorClass
	}
	if opts.ErrorDetail != "" {
		fields["error_detail"] = rklog.Redact(opts.ErrorDetail)
	}
	if opts.WaitReason != "" {
		fields["wait_reason"] = opts.WaitReason
	}
	if opts.NextAttemptAt != nil {
		fields["next_attempt_at"] = time.Unix(*opts.NextAttemptAt, 0).UTC().Format(time.RFC3339)
	}
	level := rklog.LevelInfo
	if next == registry.JobFailed || opts.ErrorClass != "" {
		level = rklog.LevelWarn
	}
	if err != nil {
		fields["error"] = rklog.Redact(err.Error())
		level = rklog.LevelError
	}
	r.cfg.Logger.Log(level, "download.job_transition", fields)
}

func (r *Runner) wait(ctx context.Context, job registry.DownloadJob, reason, detail string, nextAt time.Time) (registry.DownloadJob, error) {
	at := nextAt.Unix()
	resume := job.State
	if resume == registry.JobWaiting && job.ResumeState != nil {
		resume = registry.JobState(*job.ResumeState)
	}
	return r.transition(ctx, job, registry.JobWaiting, registry.JobTransition{
		ResumeState:   resume,
		WaitReason:    reason,
		NextAttemptAt: &at,
		ErrorClass:    reason,
		ErrorDetail:   detail,
	})
}

func (r *Runner) fail(ctx context.Context, job registry.DownloadJob, class, detail string) (registry.DownloadJob, error) {
	out, err := r.transition(ctx, job, registry.JobFailed, registry.JobTransition{ErrorClass: class, ErrorDetail: detail})
	if err != nil || job.AttemptNo == 0 {
		return out, err
	}
	attempts, err := r.cfg.Store.ListAttempts(ctx, job.ID)
	if err != nil || len(attempts) == 0 {
		return out, err
	}
	a := attempts[0]
	if a.SubmissionState == registry.SubmissionSubmitted || a.SubmissionState == registry.SubmissionUnknown {
		return out, nil
	}
	if a.Generation == job.AttemptNo && a.ExternalID != nil && a.FailureClass != nil && *a.FailureClass == "selection_pending" && r.matchesAttemptTarget(a) {
		if err := r.releaseSelection(ctx, *a.ExternalID); err != nil {
			return out, fmt.Errorf("%w: %s", ErrSelectionPending, selectionReason(err))
		}
	}
	return out, nil
}

func (r *Runner) failStep(ctx context.Context, job registry.DownloadJob, class, detail string) (registry.DownloadJob, string, error) {
	out, err := r.fail(ctx, job, class, detail)
	return out, class, err
}

func (r *Runner) waitForStep(ctx context.Context, job registry.DownloadJob, reason, review string) (registry.DownloadJob, string, error) {
	failures := job.StepFailures + 1
	var when int64
	if failures >= r.policyConfig().MaxAttempts {
		reason = review
	} else {
		when = r.now().Add(r.backoff(failures)).Unix()
	}
	out, err := r.transition(ctx, job, registry.JobWaiting, registry.JobTransition{
		StepFailed: true, ResumeState: job.State, WaitReason: reason, NextAttemptAt: &when, ErrorClass: reason,
	})
	return out, reason, err
}

func (r *Runner) backoff(attempt int) time.Duration {
	base := r.policyConfig().PollInterval
	if attempt < 1 {
		attempt = 1
	}
	shift := attempt - 1
	if shift > 6 {
		shift = 6
	}
	return base * time.Duration(1<<shift)
}

func stringPtr(value string) *string { return &value }
func int64Ptr(value int64) *int64    { return &value }
func intPtr(value int) *int          { return &value }
