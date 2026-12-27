package download

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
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
	if err != nil || !store.ValidPayloadRef(stored.Ref, stored.SHA256, "") {
		return StoredPayload{}, errDeliveryRecord
	}
	return stored, nil
}

func (r *Runner) readPrivate(ctx context.Context, ref, sha string, v any) error {
	if !store.ValidPayloadRef(ref, sha, "") {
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
	if a.JobID != j.ID || !r.matchesAttemptTarget(a) || a.PayloadRef == nil || a.PayloadSHA256 == nil || a.ExternalID == nil ||
		r.readPrivate(ctx, *a.PayloadRef, *a.PayloadSHA256, &spec) != nil || !spec.matches(j, *r.delivery) ||
		*a.ExternalID != *a.PayloadSHA256 && *a.ExternalID != spec.versionID(r.delivery.Provider) {
		return spec, errDeliveryRecord
	}
	return spec, nil
}

// An inode, mtime or share reference can change without changing the file.
// The private payload and selection still bind the exact approved source.
func (s deliverySpec) versionID(provider string) string {
	version := s.SHA256
	if s.Remote != nil {
		file := s.Remote.File
		version = fmt.Sprintf("%q %q %d", file.ID, file.Version, file.Size)
	}
	key := fmt.Sprintf("%q %q %q %d %d %d %s", provider, s.DriveID, s.Identity, s.TMDBID, s.Season, s.Episode, version)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
}

func (s deliverySpec) excludedHandoff(provider string, excluded map[string]string) bool {
	if len(excluded) == 0 {
		return false
	}
	if excluded[s.versionID(provider)] != "" {
		return true
	}
	// A false declaration identifies only this manifest and file binding.
	// A replacement may legitimately have the originally declared digest.
	raw, _ := json.Marshal(s)
	return excluded[fmt.Sprintf("%x", sha256.Sum256(raw))] != ""
}

type deliveryCandidate struct {
	Next   string
	Drive  Drive
	Spec   deliverySpec
	Reason string
}

// Only a rejected, completed delivery can return to the original route.
// An accepted transfer by itself does not settle a possibly pending fetch.
func (r *Runner) rejectedDelivery(ctx context.Context, j registry.DownloadJob, a registry.DownloadAttempt) (bool, error) {
	if a.DownloaderKind != rules.SourceKindPan || a.SubmissionState != registry.SubmissionConfirmed || a.FailureClass != nil ||
		(j.State != registry.JobSearching && j.State != registry.JobRequested && j.State != registry.JobWaiting) {
		return false, nil
	}
	ledger, err := r.ledgerFor(ctx, a.ID, j)
	if err != nil || ledger.State != registry.AttemptEpisodeRejected {
		return false, err
	}
	fetch, err := r.cfg.Store.DeliveryStep(ctx, a.ID, registry.DeliveryFetch)
	return fetch.State == registry.SubmissionConfirmed, err
}

func (r *Runner) searchDelivery(ctx context.Context, j registry.DownloadJob, auth jobAuthorization) deliveryCandidate {
	var best deliveryCandidate
	excluded, err := r.cfg.Store.DeliveryExclusions(ctx, j, auth.quality.MinWidth, auth.quality.MinHeight)
	if err != nil {
		return deliveryCandidate{Reason: "delivery_record"}
	}
	var policy *VerifyPolicy
	for id, reason := range excluded {
		duration, ok := rejectedDuration(reason)
		if !ok {
			continue
		}
		if policy == nil {
			episode, err := r.cfg.Store.GetEpisode(ctx, j.TMDBID, *j.Season, *j.Episode)
			if err != nil {
				return deliveryCandidate{Reason: "episode_metadata"}
			}
			p := verifyPolicy(auth.config.Verify, auth.quality, episode, 0, "")
			policy = &p
		}
		if outsideRuntime(duration, *policy) {
			excluded[id] = "delivery_policy"
		} else {
			delete(excluded, id)
		}
	}
	reason := "delivery_missing"
	drives := r.cfg.Drives
	if r.shareRef != "" {
		drives = nil
	} else if r.handoff != nil && r.delivery != nil {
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
				return deliveryCandidate{Reason: "handoff_invalid"}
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
		if spec.Bytes > auth.config.MaxEpisodeBytes() || auth.quality.Rejection(spec.Quality) != "" || spec.excludedHandoff(d.Provider, excluded) {
			if reason == "delivery_missing" {
				reason = "delivery_policy"
			}
			continue
		}
		if best.Drive.ID == "" || auth.quality.Priority(spec.Quality) > auth.quality.Priority(best.Spec.Quality) {
			best = deliveryCandidate{Drive: d, Spec: spec}
		}
	}
	if best.Drive.ID != "" {
		return best
	}
	if r.handoff != nil {
		return deliveryCandidate{Reason: reason}
	}
	return r.findRemote(ctx, j, auth, reason, excluded)
}

func (r *Runner) queueDelivery(ctx context.Context, j registry.DownloadJob, auth jobAuthorization, candidate deliveryCandidate) (registry.DownloadJob, string, error) {
	if err := ctx.Err(); err != nil {
		return j, "drive_search", err
	}
	if candidate.Reason != "" {
		next := r.now().Add(r.backoff(1)).Unix()
		out, err := r.transition(ctx, j, registry.JobWaiting, registry.JobTransition{
			ResumeState: j.State, WaitReason: candidate.Reason, NextAttemptAt: &next, PanCursor: candidate.Next,
		})
		return out, candidate.Reason, err
	}
	d, spec := candidate.Drive, candidate.Spec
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
	id := spec.versionID(d.Provider)
	if d.Provider == rules.SourceKindBT {
		kind, channel = registry.DeliveryBTFile, rules.SourceKindBT
		id = stored.SHA256
	}
	if !current.decision.Allows(channel) {
		return r.authorizationFailure(ctx, j, ErrAuthorization)
	}
	if current.quality.Rejection(spec.Quality) != "" {
		return r.holdQuality(ctx, j, errQualityChanged)
	}
	c := Candidate{Provider: d.Provider, MediaType: j.MediaType, Quality: spec.Quality, Size: spec.Bytes, ExternalID: id, PayloadKind: "delivery", PayloadSHA256: stored.SHA256}
	snapshot, err := c.Snapshot()
	if err != nil {
		return j, "snapshot", err
	}
	name := deliveryName(spec)
	path := r.deliveryRoot(d)
	sub := store.DownloadSubmission{
		JobVersion: j.Version, Delivery: &store.DeliveryBinding{Transfer: spec.Remote != nil},
		Attempt: registry.DownloadAttempt{JobID: j.ID, DownloaderKind: kind, DownloaderInstanceID: d.ID,
			SavePath: &path, Category: &d.Identity, ExternalID: &id, PayloadRef: &stored.Ref, PayloadSHA256: &stored.SHA256, CandidateSnapshot: &snapshot},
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
