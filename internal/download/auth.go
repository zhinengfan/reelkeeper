package download

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

var errFavoritePending = errors.New("favorite sync required")
var errEpisodePending = errors.New("episode date is missing or unaired")

type AuthGrant struct {
	FollowFavorite           bool
	Kind                     registry.JobAuthorization
	IntentID, IntentRevision int64
	ExplicitUpgrade          string
}

type jobAuthorization struct {
	grant        AuthGrant
	proposed     *registry.FavoritePolicy
	title        *registry.Title
	config       rules.DownloadRules
	decision     rules.RouteDecision
	localQuality string
	quality      rules.QualityPolicy
}

func (r *Runner) route(ctx context.Context, policy rules.DownloadPolicy, title *registry.Title, grant AuthGrant) (jobAuthorization, error) {
	favorite, err := r.cfg.Store.IsFavorited(ctx, title.TMDBID)
	if err != nil {
		return jobAuthorization{}, err
	}
	return routeFor(policy, title, grant, favorite), nil
}

func routeFor(policy rules.DownloadPolicy, title *registry.Title, grant AuthGrant, favorite bool) jobAuthorization {
	mode := rules.RouteSave
	if grant.FollowFavorite {
		mode = rules.RouteFavorite
	}
	if grant.Kind == registry.JobAuthorizationManual {
		mode = rules.RouteManual
	}
	return jobAuthorization{grant: grant, title: title, config: policy.DownloadConfig().Effective(), decision: policy.RouteFor(title, favorite, mode)}
}

type gateInput struct {
	publishedPath string
	coord         coordinate
	job           *registry.DownloadJob
	now           time.Time
	episode       *registry.Episode
	intent        *registry.LocalSaveIntent
	active        bool
}

type gateDecision struct {
	allowedKinds                         []string
	quality                              rules.QualityPolicy
	localQuality, skip, detail           string
	blocked, upgradeAllowed, unsupported bool
	upgrade                              *int64
	missing                              *registry.Artifact
}

func (r *Runner) evaluateGate(ctx context.Context, auth jobAuthorization, in gateInput) (gateDecision, error) {
	grant, cfg, route := auth.grant, auth.config, auth.decision
	manual := grant.Kind == registry.JobAuthorizationManual
	planning := in.job == nil
	var q rules.QualityPolicy
	if planning {
		q = auth.planQuality(in.intent)
	} else {
		q = auth.currentQuality(*in.job, in.intent)
	}
	result := gateDecision{quality: q, blocked: true, allowedKinds: r.availableKinds(route.DownloadKinds)}
	deny := func(reason string) (gateDecision, error) { result.skip = reason; return result, nil }

	if reason := unsupportedPolicyReason(cfg); reason != "" {
		result.detail = route.Denial
		result.unsupported = true
		return deny(reason)
	}
	if len(result.allowedKinds) == 0 && route.Allows(rules.SourceKindBT) {
		if r.cfg.Adapter == nil && len(r.cfg.Instances) > 0 {
			return deny("downloader_required")
		}
		if r.cfg.Adapter != nil && !r.canUseBT() {
			result.unsupported = true
			return deny("manual_delivery_required")
		}
	}
	if !manual && !cfg.Auto || !strings.EqualFold(route.Action, rules.ActionDownload) || !route.Download || len(result.allowedKinds) == 0 {
		result.detail = route.Denial
		return deny("route_permission")
	}
	if q.Preferred == "" {
		return deny("quality_unspecified")
	}
	if ok, _ := rules.MeetsQualityFloor(q.Preferred, q.Minimum); planning && !ok {
		return deny("below_min_quality")
	}
	result.blocked = false
	if !manual {
		i := in.intent
		if i == nil || i.ID != grant.IntentID || i.Revision != grant.IntentRevision {
			return deny("intent_stale")
		}
		if !registry.SaveIntentProtecting(i) {
			result.detail = i.State + "/" + i.Mode
			return deny("intent_not_active_on")
		}
	}
	result.upgradeAllowed = manual && grant.ExplicitUpgrade != "" || !manual && q.Upgrade == rules.UpgradeAuto && cfg.QualityUpgrade == rules.UpgradeAuto
	coord := in.coord
	if reason, err := r.blockedByRegistry(ctx, auth.title, coord); err != nil || reason != "" {
		result.skip = reason
		return result, err
	}
	if planning && grant.FollowFavorite {
		var decision registry.SaveDecision
		if auth.proposed != nil {
			decision = registry.SaveDecision{Authorization: grant.Kind, Intent: *in.intent, Favorite: auth.proposed}
		} else {
			var err error
			decision, err = r.cfg.Store.DecideEpisodeSave(ctx, registry.EpisodeKey{MediaType: auth.title.MediaType, TMDBID: auth.title.TMDBID, Season: coord.season, Episode: coord.episode})
			if err != nil {
				return result, err
			}
		}
		if decision.Reason != "" {
			return deny(decision.Reason)
		}
		if decision.Favorite == nil || decision.Intent.ID != grant.IntentID || decision.Intent.Revision != grant.IntentRevision {
			return deny("intent_stale")
		}
		result.allowedKinds = allowedKinds(result.allowedKinds, decision)
		if len(result.allowedKinds) == 0 {
			return deny("channel_not_allowed")
		}
	}
	if planning || grant.FollowFavorite {
		if in.episode == nil {
			row, err := r.cfg.Store.GetEpisode(ctx, auth.title.TMDBID, coord.season, coord.episode)
			if errors.Is(err, store.ErrNotFound) {
				return deny("episode_unregistered")
			}
			if err != nil {
				return result, err
			}
			in.episode = &row
		}
		when := in.now
		if r.cfg.Location != nil {
			when = when.In(r.cfg.Location)
		}
		if !episodeAired(*in.episode, when) {
			if manual {
				return deny("episode_unaired_or_unknown")
			}
			if in.episode.AirDate != nil {
				if day, err := time.Parse("20060102", *in.episode.AirDate); err == nil {
					result.detail = day.Format("2006-01-02")
					return deny("episode_unaired")
				}
			}
			return deny("episode_dates_missing")
		}
	}
	if in.active {
		return deny("active_job")
	}
	local, missing, err := r.localArtifactState(ctx, auth.title, coord, in.publishedPath)
	if err != nil {
		return result, err
	}
	upgrade := !planning && in.job.UpgradeFrom != nil
	if planning {
		upgrade = result.upgradeAllowed && (manual || local)
	}
	if upgrade {
		if !local {
			return deny("local_missing")
		}
		if !manual && !result.upgradeAllowed {
			return deny("upgrade_disabled")
		}
		if planning {
			result.quality.Require(q.Preferred)
		}
		result.upgrade, result.localQuality, result.skip, err = r.upgradeSource(ctx, auth.title, coord, q.Preferred)
		if err == nil && result.skip == "" && (result.upgrade == nil || !planning && *result.upgrade != *in.job.UpgradeFrom) {
			return deny("upgrade_source_changed")
		}
		return result, err
	}
	if local {
		return deny("local_present")
	}
	if !manual && missing != nil {
		result.missing = missing
		if !cfg.Repair.AutoRedownload {
			return deny("repair_disabled")
		}
		if planning && (missing.WrittenAt == nil || *missing.WrittenAt == 0 || in.now.Unix()-*missing.WrittenAt < int64(cfg.Repair.GracePeriod/time.Second)) {
			return deny("repair_grace")
		}
	}
	return result, nil
}

func allowedKinds(kinds []string, d registry.SaveDecision) []string {
	return slices.DeleteFunc(slices.Clone(kinds), func(kind string) bool { return !d.AllowsKind(kind) })
}

func (r *Runner) authorize(ctx context.Context, expected registry.DownloadJob) (jobAuthorization, error) {
	return r.authorizeForPath(ctx, expected, "")
}

func (r *Runner) authorizeForPath(ctx context.Context, expected registry.DownloadJob, publishedPath string) (jobAuthorization, error) {
	var denied jobAuthorization
	job, err := r.cfg.Store.GetJob(ctx, expected.ID)
	if err != nil {
		return denied, err
	}
	if job.Version != expected.Version || job.State != expected.State {
		return denied, store.ErrVersionConflict
	}
	if job.State.ClosesCoordinate() || !job.ValidGrant() {
		return denied, fmt.Errorf("%w: inactive job or invalid grant", ErrAuthorization)
	}
	if job.Season == nil || job.Episode == nil {
		return denied, ErrUnsupported
	}
	available := r.availableKinds([]string{rules.SourceKindBT, rules.SourceKindPan})
	if len(available) == 0 {
		return denied, errTarget
	}
	proof, err := r.cfg.Store.CheckJobSaveGrant(ctx, job, available[0])
	if err == nil && proof.Reason == "channel_not_allowed" && len(available) > 1 {
		proof, err = r.cfg.Store.CheckJobSaveGrant(ctx, job, available[1])
	}
	if err != nil {
		return denied, err
	}
	return r.authorizeGrant(ctx, job, proof, publishedPath)
}

func (r *Runner) CheckRetry(ctx context.Context, job registry.DownloadJob) error {
	proof, err := r.cfg.Store.CheckJobRetry(ctx, job)
	if err != nil {
		return err
	}
	bound, err := r.forJob(ctx, job)
	if err != nil {
		return err
	}
	_, err = bound.authorizeGrant(ctx, job, proof, "")
	return err
}

func (r *Runner) authorizeGrant(ctx context.Context, job registry.DownloadJob, proof registry.SaveDecision, publishedPath string) (jobAuthorization, error) {
	var denied jobAuthorization
	if proof.Reason != "" {
		if strings.HasPrefix(proof.Reason, "favorite_") && proof.Intent.Mode == registry.SaveModeFollowFavorite {
			return denied, fmt.Errorf("%w: %s", errFavoritePending, proof.Reason)
		}
		return denied, fmt.Errorf("%w: %s", ErrAuthorization, proof.Reason)
	}
	in := gateInput{coord: coordinate{*job.Season, *job.Episode}, job: &job, now: r.now(), publishedPath: publishedPath}
	grant := AuthGrant{Kind: job.Authorization, FollowFavorite: proof.Favorite != nil}
	if job.Authorization == registry.JobAuthorizationIntent {
		grant.IntentID, grant.IntentRevision = *job.IntentID, *job.IntentRevision
		in.intent = &proof.Intent
	}
	title, err := r.cfg.Store.GetTitle(ctx, job.TMDBID)
	if errors.Is(err, store.ErrNotFound) {
		return denied, fmt.Errorf("%w: title missing", ErrAuthorization)
	}
	if err != nil {
		return denied, err
	}
	policy, err := r.cfg.Policy.CurrentPolicy()
	if err != nil {
		return denied, err
	}
	auth, err := r.route(ctx, policy, title, grant)
	if err != nil {
		return denied, err
	}
	auth.decision.DownloadKinds = allowedKinds(auth.decision.DownloadKinds, proof)
	if proof.Favorite != nil && !proof.Favorite.AllowPack {
		auth.config.AllowPack = rules.PackOff
	}
	gate, err := r.evaluateGate(ctx, auth, in)
	if err != nil {
		return denied, err
	}
	if gate.skip != "" {
		if gate.skip == "episode_unaired" || gate.skip == "episode_dates_missing" {
			return denied, fmt.Errorf("%w: %s", errEpisodePending, gate.skip)
		}
		cause := ErrAuthorization
		if gate.unsupported {
			cause = ErrUnsupported
		}
		return denied, fmt.Errorf("%w: %s", cause, gate.skip)
	}
	auth.decision.DownloadKinds = gate.allowedKinds
	auth.localQuality, auth.quality = gate.localQuality, gate.quality
	return auth, nil
}

func pendingGrant(err error) bool {
	return errors.Is(err, errFavoritePending) || errors.Is(err, errEpisodePending)
}

func deniedGrant(err error) bool {
	return errors.Is(err, ErrAuthorization) || errors.Is(err, ErrUnsupported)
}

func (r *Runner) authorizationFailure(ctx context.Context, job registry.DownloadJob, err error) (registry.DownloadJob, string, error) {
	if pendingGrant(err) {
		reason := store.FavoriteSyncRequired
		if errors.Is(err, errEpisodePending) {
			reason = "episode_date_pending"
		}
		out, waitErr := r.wait(ctx, job, reason, err.Error(), r.now().Add(r.policyConfig().PollInterval))
		return out, reason, waitErr
	}
	if errors.Is(err, errQualityChanged) || errors.Is(err, errQualityUnknown) {
		return r.holdQuality(ctx, job, err)
	}
	if !deniedGrant(err) {
		return job, "authorization", err
	}
	return r.failStep(ctx, job, "authorization", err.Error())
}

func (r *Runner) checkCapacity(ctx context.Context, cfg rules.DownloadRules, estimated int64) (CapacityResult, error) {
	return r.cfg.Capacity.Check(ctx, r.cfg.MediaRoot, CapacityPolicy{RequiredFreeBytes: cfg.RequiredFreeBytes(estimated)})
}

func (r *Runner) latestAttempt(ctx context.Context, jobID int64) (registry.DownloadAttempt, error) {
	attempts, err := r.cfg.Store.ListAttempts(ctx, jobID)
	if err != nil {
		return registry.DownloadAttempt{}, err
	}
	if len(attempts) == 0 {
		return registry.DownloadAttempt{}, fmt.Errorf("download: job %d has no attempt", jobID)
	}
	return attempts[0], nil
}

func attemptCandidate(attempt registry.DownloadAttempt) (Candidate, error) {
	if attempt.CandidateSnapshot == nil {
		return Candidate{}, errors.New("download: attempt has no candidate snapshot")
	}
	var candidate Candidate
	if err := json.Unmarshal([]byte(*attempt.CandidateSnapshot), &candidate); err != nil {
		return Candidate{}, err
	}
	return candidate, nil
}

func exactExternalState(state ExternalState, handle ExternalHandle, savePath, category string) bool {
	return state.Handle.InstanceID == handle.InstanceID && strings.EqualFold(state.Handle.ID, handle.ID) &&
		filepath.Clean(state.SavePath) == filepath.Clean(savePath) && state.Category == category
}
