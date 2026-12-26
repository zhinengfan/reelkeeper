package download

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

var errDeliveryRecord = errors.New("download: private delivery record unavailable or changed")

func (r *Runner) privateRecord(ctx context.Context, v any) (StoredPayload, error) {
	raw, err := json.Marshal(v)
	if err != nil || len(raw) > maxDeliveryMetadata {
		return StoredPayload{}, errDeliveryRecord
	}
	stored, err := r.cfg.Payloads.Put(ctx, "delivery", raw)
	if err != nil || filepath.Base(stored.Ref) != stored.SHA256+".payload" {
		return StoredPayload{}, errDeliveryRecord
	}
	stored.Ref = filepath.Base(stored.Ref)
	return stored, nil
}

func (r *Runner) readPrivate(ctx context.Context, ref, sha string, v any) error {
	if len(sha) != 64 || ref != sha+".payload" || filepath.Base(ref) != ref {
		return errDeliveryRecord
	}
	raw, err := r.cfg.Payloads.Read(ctx, ref, sha)
	if err != nil || len(raw) > maxDeliveryMetadata || json.Unmarshal(raw, v) != nil {
		return errDeliveryRecord
	}
	return nil
}

func (r *Runner) deliveryInput(ctx context.Context, j registry.DownloadJob, a registry.DownloadAttempt) (deliverySpec, error) {
	var spec deliverySpec
	if a.JobID != j.ID || !r.matchesAttemptTarget(a) || a.PayloadRef == nil || a.PayloadSHA256 == nil || a.ExternalID == nil || *a.ExternalID != *a.PayloadSHA256 ||
		r.readPrivate(ctx, *a.PayloadRef, *a.PayloadSHA256, &spec) != nil || !spec.matches(j, *r.delivery) {
		return spec, errDeliveryRecord
	}
	return spec, nil
}

func (r *Runner) findDelivery(ctx context.Context, j registry.DownloadJob, auth jobAuthorization) (Drive, deliverySpec, string) {
	if r.shareRef != "" {
		return r.findRemote(ctx, j, auth, "delivery_missing")
	}
	var best deliverySpec
	var chosen Drive
	reason := "delivery_missing"
	drives := r.cfg.Drives
	if r.handoff != nil && r.delivery != nil {
		drives = []Drive{*r.delivery}
	}
	for _, d := range drives {
		if d.Root == "" {
			continue
		}
		var spec deliverySpec
		var err error
		if r.handoff != nil {
			err = r.readPrivate(ctx, r.handoff.Ref, r.handoff.SHA256, &spec)
			if err != nil || !spec.matches(j, d) {
				return d, spec, "handoff_invalid"
			}
		} else {
			spec, err = d.handoff(j, auth.config.MaxEpisodeBytes())
		}
		if err != nil {
			reason = "handoff_invalid"
			continue
		}
		if spec.Bytes == 0 {
			continue
		}
		if spec.Bytes > auth.config.MaxEpisodeBytes() || auth.quality.Rejection(spec.Quality) != "" {
			if reason == "delivery_missing" {
				reason = "delivery_policy"
			}
			continue
		}
		if chosen.ID == "" || auth.quality.Priority(spec.Quality) > auth.quality.Priority(best.Quality) {
			chosen, best = d, spec
		}
	}
	if chosen.ID != "" {
		return chosen, best, ""
	}
	if r.handoff == nil {
		return r.findRemote(ctx, j, auth, reason)
	}
	return chosen, best, reason
}

// An empty reason returns control to search before any external action.
func (r *Runner) searchDelivery(ctx context.Context, j registry.DownloadJob, auth jobAuthorization, fallback bool) (registry.DownloadJob, string, error) {
	d, spec, reason := r.findDelivery(ctx, j, auth)
	if ctx.Err() != nil {
		return j, "drive_search", ctx.Err()
	}
	if reason != "" {
		if fallback && (reason == "delivery_missing" || reason == "delivery_policy" || auth.config.SkipFailedSources) {
			return j, "", nil
		}
		return r.waitDelivery(ctx, j, reason, 1)
	}
	capacity, err := r.checkCapacity(ctx, auth.config, spec.Bytes)
	if err != nil {
		return j, "capacity", err
	}
	if !capacity.Sufficient {
		return r.waitForCandidateCapacity(ctx, j, auth.config, spec.Bytes, capacity)
	}
	stored, err := r.privateRecord(ctx, spec)
	if err != nil {
		return j, "payload", err
	}
	current, err := r.authorize(ctx, j)
	if err != nil {
		return r.authorizationFailure(ctx, j, err)
	}
	kind, channel := rules.SourceKindPan, rules.SourceKindPan
	if d.Provider == rules.SourceKindBT {
		kind, channel = registry.DeliveryBTFile, rules.SourceKindBT
	}
	if !current.decision.Allows(channel) {
		return r.authorizationFailure(ctx, j, ErrAuthorization)
	}
	if current.quality.Rejection(spec.Quality) != "" {
		return r.holdQuality(ctx, j, errQualityChanged)
	}
	c := Candidate{Provider: d.Provider, MediaType: j.MediaType, Quality: spec.Quality, Size: spec.Bytes, ExternalID: stored.SHA256, PayloadKind: "delivery", PayloadSHA256: stored.SHA256}
	snapshot, err := c.Snapshot()
	if err != nil {
		return j, "snapshot", err
	}
	name := deliveryName(spec)
	path := r.deliveryRoot(d)
	sub := store.DownloadSubmission{
		JobVersion: j.Version, Delivery: &store.DeliveryBinding{Transfer: spec.Remote != nil},
		Attempt: registry.DownloadAttempt{JobID: j.ID, DownloaderKind: kind, DownloaderInstanceID: d.ID,
			SavePath: &path, Category: &d.Identity, ExternalID: &stored.SHA256, PayloadRef: &stored.Ref, PayloadSHA256: &stored.SHA256, CandidateSnapshot: &snapshot},
		Episode: registry.DownloadAttemptEpisode{Season: spec.Season, Episode: spec.Episode, Bytes: &spec.Bytes, SourceRelPath: &name},
	}
	pairs, err := r.cfg.Store.CreateDownloadSubmissions(ctx, []store.DownloadSubmission{sub})
	if err != nil {
		return j, "reservation", err
	}
	j = pairs[0].Job
	if err = r.hook(ctx, "delivery_reserved", map[string]any{"job_id": j.ID, "attempt_id": pairs[0].Attempt.ID}); err != nil {
		return j, "reservation", err
	}
	out, err := r.transition(ctx, j, registry.JobQueued, registry.JobTransition{})
	return out, "delivery_queued", err
}

func (r *Runner) waitDelivery(ctx context.Context, j registry.DownloadJob, reason string, checks int) (registry.DownloadJob, string, error) {
	out, err := r.wait(ctx, j, reason, "waiting for verified drive evidence", r.now().Add(r.backoff(checks)))
	return out, reason, err
}

func deliveryName(spec deliverySpec) string {
	return "video" + strings.ToLower(filepath.Ext(spec.File))
}
