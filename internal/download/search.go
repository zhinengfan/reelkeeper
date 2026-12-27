package download

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download/decision"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	selector "github.com/zhinengfan/reelkeeper/internal/select"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func (r *Runner) advanceSearching(ctx context.Context, job registry.DownloadJob, scope ...int64) (registry.DownloadJob, string, error) {
	authorization, err := r.authorize(ctx, job)
	if err != nil {
		return r.authorizationFailure(ctx, job, err)
	}
	resume, err := r.resumableAttempt(ctx, job)
	if errors.Is(err, ErrSelectionPending) {
		out, waitErr := r.wait(ctx, job, "selection_pending", "previous file release is not confirmed", r.now().Add(authorization.config.PollInterval))
		return out, "selection_pending", waitErr
	}
	if err != nil {
		return job, "attempts", err
	}
	if resume {
		// A crash/capacity pause after the durable bundle must resume that
		// candidate, never search for or switch to another one.
		out, err := r.transition(ctx, job, registry.JobQueued, registry.JobTransition{})
		return out, "queued", err
	}
	cfg := authorization.config
	capacity, err := r.checkCapacity(ctx, cfg, 0)
	if err != nil {
		return job, "capacity", err
	}
	if !capacity.Sufficient {
		return r.waitForCandidateCapacity(ctx, job, cfg, 0, capacity)
	}
	order := authorization.decision.DownloadKinds
	fallback := func(kind string, complete bool) (jobAuthorization, bool, error) {
		if len(order) != 2 || order[1] != kind || !complete && !cfg.SkipFailedSources {
			return jobAuthorization{}, false, nil
		}
		current, err := r.authorize(ctx, job)
		if err != nil {
			return jobAuthorization{}, false, err
		}
		allowed := current.decision.Allows(kind) && (complete || current.config.SkipFailedSources)
		return current, allowed, nil
	}
	if r.handoff != nil || order[0] == rules.SourceKindPan {
		candidate := r.searchDelivery(ctx, job, authorization)
		if err := ctx.Err(); err != nil {
			return job, "drive_search", err
		}
		if candidate.Drive.ID != "" || candidate.Next != "" {
			return r.queueDelivery(ctx, job, authorization, candidate)
		}
		miss := candidate.Reason == "delivery_missing" || candidate.Reason == "delivery_policy"
		next, allowed, err := fallback(rules.SourceKindBT, miss)
		if err != nil {
			return r.authorizationFailure(ctx, job, err)
		}
		if !allowed {
			return r.queueDelivery(ctx, job, authorization, candidate)
		}
		authorization = next
	}
	titles, _, err := r.trustedTitles(ctx, authorization.title)
	if err != nil {
		return job, "title_metadata", err
	}
	if len(titles) == 0 {
		return r.searchFailure(ctx, job, "title_metadata", "title has no usable name")
	}
	needs := []searchNeed{{job: job, auth: authorization}}
	if len(order) == 1 {
		needs, err = r.seasonNeeds(ctx, needs[0], scope)
	}
	if err != nil {
		return job, "season", err
	}
	if len(needs) == 0 {
		out, err := r.wait(ctx, job, "episode_conflict", "more than one active job for this episode", r.now().Add(cfg.PollInterval))
		return out, "episode_conflict", err
	}
	plan, searchErr := r.findSources(ctx, needs, titles)
	if err := decision.Record(ctx, r.cfg.Store, plan.round); err != nil && r.cfg.Logger != nil {
		r.cfg.Logger.Log(rklog.LevelWarn, "download.decision_missing", map[string]any{"job_id": job.ID})
	}
	if ctx.Err() != nil {
		return job, "search", ctx.Err()
	}
	if _, ok := plan.picks[*job.Episode]; !ok {
		next, allowed, err := fallback(rules.SourceKindPan, searchErr == nil && !plan.round.Partial)
		if err != nil {
			return r.authorizationFailure(ctx, job, err)
		}
		if allowed {
			candidate := r.searchDelivery(ctx, job, next)
			return r.queueDelivery(ctx, job, next, candidate)
		}
	}
	return r.queueSearch(ctx, needs, plan, searchErr)
}

func (r *Runner) resumableAttempt(ctx context.Context, job registry.DownloadJob) (bool, error) {
	attempts, err := r.cfg.Store.ListAttempts(ctx, job.ID)
	if err != nil || len(attempts) == 0 {
		return false, err
	}
	a := attempts[0]
	if a.Generation != job.AttemptNo || a.SubmissionState == registry.SubmissionFailed {
		return false, nil
	}
	ledger, err := r.ledgerFor(ctx, a.ID, job)
	if err != nil {
		return false, err
	}
	if ledger.State == registry.AttemptEpisodeVerified || ledger.State == registry.AttemptEpisodePublished {
		ingests, err := r.cfg.Store.ListIngests(ctx, store.IngestFilter{AttemptID: a.ID})
		if err != nil || len(ingests) != 0 && ingests[0].State == registry.IngestRolledBack {
			return false, err
		}
	}
	if ledger.State == registry.AttemptEpisodeRejected && !a.IsDelivery() && !settledBTFile(a) {
		return false, ErrSelectionPending
	}
	return ledger.State != registry.AttemptEpisodeRejected, nil
}

func activeByEpisode(jobs []registry.DownloadJob, season int) map[int][]registry.DownloadJob {
	active := make(map[int][]registry.DownloadJob)
	for _, j := range jobs {
		if j.Season != nil && *j.Season == season && j.Episode != nil {
			active[*j.Episode] = append(active[*j.Episode], j)
		}
	}
	return active
}

func (r *Runner) seasonNeeds(ctx context.Context, first searchNeed, scope []int64) ([]searchNeed, error) {
	jobs, err := r.cfg.Store.ListJobs(ctx, store.JobFilter{ActiveOnly: true, TMDBID: first.job.TMDBID})
	if err != nil {
		return nil, err
	}
	active := activeByEpisode(jobs, *first.job.Season)
	if len(active[*first.job.Episode]) > 1 {
		return nil, nil
	}
	needs := []searchNeed{first}
	if len(scope) == 1 || (!first.packs() && len(scope) == 0) {
		return needs, nil
	}
	for _, peer := range jobs {
		if len(needs) >= decision.MaxEpisodes {
			break
		}
		if peer.ID == first.job.ID || peer.Route != first.job.Route || peer.Season == nil || *peer.Season != *first.job.Season || peer.Episode == nil || len(active[*peer.Episode]) > 1 ||
			(peer.State != registry.JobRequested && peer.State != registry.JobSearching) ||
			(len(scope) > 0 && !slices.Contains(scope, peer.ID)) {
			continue
		}
		resume, err := r.resumableAttempt(ctx, peer)
		if err != nil {
			return nil, err
		}
		if resume {
			continue
		}
		auth, err := r.authorize(ctx, peer)
		if err != nil {
			if deniedGrant(err) {
				continue
			}
			return nil, err
		}
		if len(auth.decision.DownloadKinds) != 1 || auth.decision.DownloadKinds[0] != rules.SourceKindBT {
			continue
		}
		n := searchNeed{job: peer, auth: auth}
		if n.packs() != first.packs() {
			continue
		}
		if peer.State == registry.JobRequested {
			n.job, err = r.transition(ctx, peer, registry.JobSearching, registry.JobTransition{})
			if err != nil {
				return nil, err
			}
		}
		needs = append(needs, n)
	}
	return needs, nil
}

func (r *Runner) queueSearch(ctx context.Context, needs []searchNeed, plan searchPlan, searchErr error) (registry.DownloadJob, string, error) {
	primary := needs[0].job
	reason := "queued"
	var submissions []store.DownloadSubmission
	var pending []registry.DownloadJob
	payloads := map[string]StoredPayload{}
	for i, n := range needs {
		job := n.job
		pick, ok := plan.picks[*job.Episode]
		if searchErr != nil || !ok {
			class, detail := plan.round.Episodes[i].Reason, "no matching file passed policy"
			if searchErr != nil {
				class, detail = "search_failed", "search request failed"
			}
			out, why, err := r.searchFailure(ctx, job, class, detail)
			if err != nil {
				return primary, why, err
			}
			if i == 0 {
				primary, reason = out, why
			}
			continue
		}
		cfg := n.auth.config
		selected := pick.candidate
		estimate := selected.Size
		if selected.Manifest {
			estimate = pick.file.Size
		}
		capacity, err := r.checkCapacity(ctx, cfg, estimate)
		if err != nil {
			return primary, "capacity", err
		}
		if !capacity.Sufficient {
			out, why, err := r.waitForCandidateCapacity(ctx, job, cfg, selected.Size, capacity)
			if err != nil {
				return primary, why, err
			}
			if i == 0 {
				primary, reason = out, why
			}
			continue
		}
		stored, ok := payloads[selected.ExternalID]
		if !ok {
			stored, err = r.cfg.Payloads.Put(ctx, fmt.Sprintf("job-%d", job.ID), selected.Payload)
			if err != nil {
				return primary, "payload", err
			}
			payloads[selected.ExternalID] = stored
		}
		auth, err := r.authorize(ctx, job)
		if err == nil && auth.quality.Rejection(selected.Quality) != "" {
			err = errQualityChanged
		}
		if err != nil {
			out, why, err := r.authorizationFailure(ctx, job, err)
			if err != nil {
				return primary, why, err
			}
			if i == 0 {
				primary, reason = out, why
			}
			continue
		}
		bundle, err := r.submission(job, pick, stored)
		if err != nil {
			return primary, "candidate_snapshot", err
		}
		submissions = append(submissions, bundle)
		pending = append(pending, job)
	}
	if len(submissions) == 0 {
		return primary, reason, nil
	}
	bound, err := r.cfg.Store.CreateDownloadSubmissions(ctx, submissions)
	if errors.Is(err, store.ErrExists) {
		// The entire reservation rolled back. Replan each affected job after backoff.
		for _, job := range pending {
			out, waitErr := r.wait(ctx, job, "external_conflict", "download reservation changed during search", r.now().Add(r.backoff(job.AttemptNo+1)))
			if waitErr != nil {
				return primary, "submission_bundle", waitErr
			}
			if job.ID == primary.ID {
				primary, reason = out, "external_conflict"
			}
		}
		return primary, reason, nil
	}
	if err != nil {
		return primary, "submission_bundle", err
	}
	for _, b := range bound {
		out, err := r.transition(ctx, b.Job, registry.JobQueued, registry.JobTransition{})
		if err != nil {
			return primary, "queued", err
		}
		if out.ID == primary.ID {
			primary = out
		}
	}
	if primary.State != registry.JobQueued {
		return primary, reason, nil
	}
	unlock, err := r.lockJob(ctx, primary)
	if err != nil {
		return primary, "job_busy", err
	}
	defer unlock()
	return r.advanceQueued(ctx, primary)
}

func (r *Runner) submission(job registry.DownloadJob, pick fileChoice, stored StoredPayload) (store.DownloadSubmission, error) {
	selected := pick.candidate
	snapshot, err := selected.Snapshot()
	if err != nil {
		return store.DownloadSubmission{}, err
	}
	ledger := registry.DownloadAttemptEpisode{Season: *job.Season, Episode: *job.Episode, State: registry.AttemptEpisodePlanned}
	if pick.file.Name != "" {
		ledger.SourceRelPath = &pick.file.Name
		ledger.Bytes = &pick.file.Size
	}
	submission := store.DownloadSubmission{
		JobVersion: job.Version,
		Attempt: registry.DownloadAttempt{
			JobID: job.ID, CandidateSnapshot: stringPtr(snapshot),
			PayloadRef: stringPtr(stored.Ref), PayloadSHA256: stringPtr(stored.SHA256),
			DownloaderKind: r.cfg.AdapterKind, DownloaderInstanceID: r.cfg.AdapterInstanceID,
			ExternalID: stringPtr(selected.ExternalID), SavePath: stringPtr(r.cfg.SavePath),
			Category: stringPtr(r.cfg.Category), SubmissionState: registry.SubmissionPending,
		},
		Torrent: registry.DownloadTorrent{
			DownloaderKind: r.cfg.AdapterKind, DownloaderInstanceID: r.cfg.AdapterInstanceID,
			Infohash: selected.ExternalID, Ownership: registry.TorrentOwnershipUnresolved,
			ExpectedSavePath: stringPtr(r.cfg.SavePath), ExpectedCategory: stringPtr(r.cfg.Category),
		},
		Episode: ledger,
	}
	if selected.Selective {
		submission.Torrent.SelectionState = "staged"
	}
	return submission, nil
}

func (r *Runner) waitForCandidateCapacity(ctx context.Context, job registry.DownloadJob, cfg rules.DownloadRules, size int64, capacity CapacityResult) (registry.DownloadJob, string, error) {
	next := r.now().Add(cfg.PollInterval)
	out, err := r.wait(ctx, job, "capacity_candidate", fmt.Sprintf("candidate=%d free=%d required=%d", size, capacity.FreeBytes, capacity.RequiredBytes), next)
	return out, "capacity_candidate", err
}

func (r *Runner) searchFailure(ctx context.Context, job registry.DownloadJob, class, detail string) (registry.DownloadJob, string, error) {
	if class == "quality_policy_changed" {
		return r.holdQuality(ctx, job, errQualityChanged)
	}
	nextAttempt := job.AttemptNo + 1
	if nextAttempt >= r.policyConfig().MaxAttempts {
		out, err := r.fail(ctx, job, class, detail)
		return out, class, err
	}
	at := r.now().Add(r.backoff(nextAttempt)).Unix()
	out, err := r.transition(ctx, job, registry.JobWaiting, registry.JobTransition{
		ResumeState: registry.JobSearching, WaitReason: class, NextAttemptAt: &at,
		ErrorClass: class, ErrorDetail: detail, AttemptNo: intPtr(nextAttempt),
	})
	return out, class, err
}

// candidateFilterReason is the single eligibility decision shared by the
// automatic search step and the manual read-only dry-run. An empty reason means
// the candidate is eligible; anything else names the gate that rejected it.
func candidateFilterReason(candidate Candidate, titles []string, year *int, season, episode int, quality rules.QualityPolicy, cfg rules.DownloadRules) string {
	if reason := candidateTitleFilterReason(candidate, titles, year); reason != "" {
		return reason
	}
	if reason := candidatePolicyReason(candidate, cfg.MaxEpisodeBytes()); reason != "" {
		return reason
	}
	if bt.ReleaseEpisodeCount(candidate.Title) != 1 {
		return "not_single_episode"
	}
	releaseSeason, releaseEpisode, explicit := bt.ReleaseCoordinates(candidate.Title)
	if explicit {
		if releaseSeason != season || releaseEpisode != episode {
			return "wrong_coordinates"
		}
	} else {
		if releaseEpisode == 0 || releaseEpisode != episode {
			return "wrong_coordinates"
		}
	}
	return quality.Rejection(candidate.Quality)
}

func candidatePolicyReason(candidate Candidate, capBytes int64) string {
	if candidate.Size <= 0 {
		return "missing_size"
	}
	if candidate.Size > capBytes {
		return "size_over_cap"
	}
	if candidate.Seeders < bt.DefaultMinSeeders && !candidate.Imported {
		return "seeders_below_floor"
	}
	if candidate.MediaType != "" && !strings.EqualFold(candidate.MediaType, "tv") {
		return "wrong_media_type"
	}
	return ""
}

func candidateTitleFilterReason(candidate Candidate, titles []string, year *int) string {
	if strings.TrimSpace(candidate.Title) == "" {
		return "missing_title"
	}
	if !bt.MatchesEpisodeReleaseTitle(candidate.Title, titles) {
		return "wrong_title"
	}
	return candidateYearReason(candidate, titles, year)
}

func candidateYearReason(candidate Candidate, titles []string, year *int) string {
	if releaseYear := bt.ParseReleaseYear(candidate.Title, titles); year != nil && *year > 0 && releaseYear > 0 &&
		(releaseYear-*year > selector.DefaultBTYearTolerance || *year-releaseYear > selector.DefaultBTYearTolerance) {
		return "wrong_year"
	}
	return ""
}

func normalizeHydratedCandidate(candidate *Candidate) error {
	if candidate == nil || len(candidate.Payload) == 0 || !v1HashPattern.MatchString(candidate.ExternalID) {
		return ErrUnknownHash
	}
	candidate.ExternalID = strings.ToLower(candidate.ExternalID)
	if candidate.PayloadKind != "magnet" && candidate.PayloadKind != "torrent" {
		return ErrUnknownHash
	}
	sum := sha256.Sum256(candidate.Payload)
	candidate.PayloadSHA256 = hex.EncodeToString(sum[:])
	return nil
}

func (r *Runner) awaitReceipt(ctx context.Context, job registry.DownloadJob, attempt registry.DownloadAttempt, class string) (registry.DownloadJob, string, error) {
	if attempt.SubmissionState == registry.SubmissionConfirmed {
		out, err := r.wait(ctx, job, "add_unknown", "submission ownership unresolved", r.now().Add(r.policyConfig().PollInterval))
		return out, "add_unknown", err
	}
	a, err := r.cfg.Store.MarkDownloadUnknown(ctx, attempt.ID, r.now().Unix(), class)
	if err != nil {
		return job, "add_unknown", fmt.Errorf("mark attempt %d unreconciled: %w", attempt.ID, err)
	}
	return r.holdReceipt(ctx, job, a)
}

func (r *Runner) deferReceipt(owner registry.DownloadAttempt) bool {
	return owner.SubmissionState == registry.SubmissionUnknown && (owner.Rechecks >= r.policyConfig().MaxAttempts || r.receiptDue(owner).After(r.now()))
}

func (r *Runner) receiptDue(owner registry.DownloadAttempt) time.Time {
	if owner.LastSeenAt == nil || owner.Rechecks == 0 {
		return time.Time{}
	}
	return time.Unix(*owner.LastSeenAt, 0).Add(r.backoff(owner.Rechecks)).Truncate(time.Second)
}

func (r *Runner) holdReceipt(ctx context.Context, job registry.DownloadJob, owner registry.DownloadAttempt) (registry.DownloadJob, string, error) {
	if owner.Rechecks < r.policyConfig().MaxAttempts {
		reason, detail := "add_unknown", "waiting for the original add receipt"
		if owner.FailureClass != nil && *owner.FailureClass == "external_conflict" {
			reason, detail = "external_conflict", "same infohash exists without matching downloader ownership"
		}
		out, err := r.wait(ctx, job, reason, detail, r.receiptDue(owner))
		return out, reason, err
	}
	const reason = "receipt_required"
	const message = "check the original downloader and resolve the recorded attempt before retrying"
	if owner.JobID == job.ID {
		return r.failStep(ctx, job, reason, message)
	}
	out, err := r.wait(ctx, job, reason, message, r.now().Add(r.backoff(owner.Rechecks)))
	return out, reason, err
}

func (r *Runner) reconcileAfterSubmit(ctx context.Context, job registry.DownloadJob, attempt registry.DownloadAttempt, submitErr error) (registry.DownloadJob, string, error) {
	handle := r.adapterHandle(*attempt.ExternalID)
	state, found, inspectErr := r.cfg.Adapter.Inspect(ctx, handle)
	if inspectErr != nil || !found {
		class := "add_unknown"
		if inspectErr != nil {
			class = "add_unreconciled"
		} else if submitErr != nil {
			class += "_after_error"
		}
		return r.awaitReceipt(ctx, job, attempt, class)
	}
	return r.confirmObservedTorrent(ctx, job, attempt, handle, state)
}

func (r *Runner) confirmObservedTorrent(ctx context.Context, job registry.DownloadJob, attempt registry.DownloadAttempt, handle ExternalHandle, state ExternalState) (registry.DownloadJob, string, error) {
	c, err := attemptCandidate(attempt)
	if err != nil {
		return job, "candidate_snapshot", err
	}
	if c.Selective {
		return r.confirmSelected(ctx, job, attempt, state)
	}
	if exactExternalState(state, handle, r.cfg.SavePath, r.cfg.Category) {
		owned, err := r.hasSubmissionTag(ctx, attempt, handle, state.Tags)
		if err != nil {
			return job, "torrent_ownership", err
		}
		if owned {
			return r.confirmManagedTorrent(ctx, job, attempt, state)
		}
	}
	if c.Manifest && attempt.SubmittedAt == nil {
		return r.rejectFile(ctx, job, attempt, registry.DownloadAttemptEpisode{}, "external_conflict", true)
	}
	return r.awaitReceipt(ctx, job, attempt, "external_conflict")
}

func (r *Runner) hasSubmissionTag(ctx context.Context, a registry.DownloadAttempt, handle ExternalHandle, tags []string) (bool, error) {
	if a.SubmittedAt != nil && matchesSubmissionTag(tags, a.JobID, a.Tags) {
		return true, nil
	}
	evidence, err := r.cfg.Store.ListManagedTorrentSubmissions(ctx, a.DownloaderKind, handle.InstanceID, handle.ID)
	if err != nil {
		return false, err
	}
	for _, prior := range evidence {
		if matchesSubmissionTag(tags, prior.JobID, prior.Tag) {
			return true, nil
		}
	}
	return false, nil
}

func matchesSubmissionTag(tags []string, jobID int64, expected *string) bool {
	if expected != nil {
		return slices.Contains(tags, *expected)
	}
	return slices.Contains(tags, "reelkeeper") && slices.Contains(tags, fmt.Sprintf("job-%d", jobID))
}

func (r *Runner) confirmManagedTorrent(ctx context.Context, job registry.DownloadJob, attempt registry.DownloadAttempt, state ExternalState) (registry.DownloadJob, string, error) {
	if _, err := r.cfg.Store.ConfirmDownloadSubmission(ctx, attempt.ID, registry.TorrentOwnershipManaged, stringPtr(state.State), stringPtr(state.SavePath), stringPtr(state.Category), r.now().Unix()); err != nil {
		return job, "confirm", err
	}
	out, err := r.transition(ctx, job, registry.JobDownloading, registry.JobTransition{})
	return out, "downloading", err
}

func (r *Runner) authorizeAttempt(ctx context.Context, job registry.DownloadJob, attempt registry.DownloadAttempt) (jobAuthorization, Candidate, error) {
	return r.authorizeAttemptForPath(ctx, job, attempt, "")
}

func (r *Runner) authorizeAttemptForPath(ctx context.Context, job registry.DownloadJob, attempt registry.DownloadAttempt, publishedPath string) (jobAuthorization, Candidate, error) {
	auth, err := r.authorizeForPath(ctx, job, publishedPath)
	if err != nil {
		return auth, Candidate{}, err
	}
	candidate, err := attemptCandidate(attempt)
	if err != nil {
		return auth, Candidate{}, err
	}
	if attempt.IsDelivery() {
		if !auth.decision.Allows(attempt.Channel()) || !r.matchesAttemptTarget(attempt) || candidate.PayloadKind != "delivery" ||
			attempt.PayloadSHA256 == nil || candidate.PayloadSHA256 != *attempt.PayloadSHA256 || attempt.ExternalID == nil || *attempt.ExternalID != candidate.ExternalID ||
			candidate.Provider != r.delivery.Provider || candidate.Manifest || candidate.Selective || candidate.Imported {
			return auth, Candidate{}, fmt.Errorf("%w: invalid delivery binding", ErrAuthorization)
		}
		return auth, candidate, r.checkAttemptQuality(ctx, job, attempt, candidate, auth.quality)
	}
	if !auth.decision.Allows(rules.SourceKindBT) {
		return auth, Candidate{}, ErrAuthorization
	}
	if candidate.Imported && (job.Authorization != registry.JobAuthorizationManual || r.input == nil || attempt.PayloadSHA256 == nil || *attempt.PayloadSHA256 != r.input.SHA256) {
		return auth, Candidate{}, fmt.Errorf("%w: imported payload is outside the original manual grant", ErrAuthorization)
	}
	if candidate.Selective && !auth.config.AllowPack.Allows(job.Authorization == registry.JobAuthorizationManual) {
		return auth, Candidate{}, fmt.Errorf("%w: pack selection disabled", ErrAuthorization)
	}
	titles, _, err := r.trustedTitles(ctx, auth.title)
	if err != nil {
		return auth, Candidate{}, err
	}
	seasonMatch := candidate.Manifest && bt.MatchesSeasonReleaseTitle(candidate.Title, titles, *job.Season) && candidateYearReason(candidate, titles, auth.title.Year) == ""
	if !seasonMatch {
		if reason := candidateTitleFilterReason(candidate, titles, auth.title.Year); reason != "" {
			return auth, Candidate{}, fmt.Errorf("%w: candidate %s", ErrAuthorization, reason)
		}
	}
	return auth, candidate, r.checkAttemptQuality(ctx, job, attempt, candidate, auth.quality)
}

func (r *Runner) inspectQueuedOwnership(ctx context.Context, a registry.DownloadAttempt) (ExternalState, bool, error) {
	if a.ExternalID == nil || !r.matchesAttemptTarget(a) {
		return ExternalState{}, false, nil
	}
	c, err := attemptCandidate(a)
	if err != nil {
		return ExternalState{}, false, err
	}
	if c.Selective {
		t, err := r.loadTransfer(ctx, *a.ExternalID)
		if err != nil {
			var code selectionError
			if errors.As(err, &code) || errors.Is(err, store.ErrNotFound) {
				return ExternalState{}, false, nil
			}
			return ExternalState{}, false, err
		}
		state, err := t.inspect(ctx)
		return state, err == nil, nil
	}
	handle := r.adapterHandle(*a.ExternalID)
	state, found, err := r.cfg.Adapter.Inspect(ctx, handle)
	if err != nil || !found || !exactExternalState(state, handle, r.cfg.SavePath, r.cfg.Category) {
		return state, false, nil
	}
	owned, err := r.hasSubmissionTag(ctx, a, handle, state.Tags)
	return state, owned, err
}

func (r *Runner) queuedDenial(ctx context.Context, job registry.DownloadJob, a registry.DownloadAttempt, cause error) (registry.DownloadJob, string, error) {
	if !deniedGrant(cause) || a.SubmissionState == registry.SubmissionPending {
		return r.authorizationFailure(ctx, job, cause)
	}
	if r.deferReceipt(a) {
		return r.holdReceipt(ctx, job, a)
	}
	state, owned, err := r.inspectQueuedOwnership(ctx, a)
	if err != nil {
		return job, "torrent_ownership", err
	}
	if !owned {
		return r.awaitReceipt(ctx, job, a, "add_unreconciled")
	}
	if a.SubmissionState != registry.SubmissionConfirmed {
		if _, err := r.cfg.Store.ConfirmDownloadSubmission(ctx, a.ID, registry.TorrentOwnershipManaged, stringPtr(state.State), stringPtr(state.SavePath), stringPtr(state.Category), r.now().Unix()); err != nil {
			return job, "confirm", err
		}
	}
	return r.authorizationFailure(ctx, job, cause)
}

func (r *Runner) advanceQueued(ctx context.Context, job registry.DownloadJob) (registry.DownloadJob, string, error) {
	attempt, err := r.latestAttempt(ctx, job.ID)
	if err != nil {
		return job, "attempt", err
	}
	if attempt.ExternalID == nil || attempt.PayloadRef == nil || attempt.PayloadSHA256 == nil {
		return r.failStep(ctx, job, "attempt_evidence", "external id/payload evidence missing")
	}
	if r.deferReceipt(attempt) {
		return r.holdReceipt(ctx, job, attempt)
	}
	authorization, candidate, err := r.authorizeAttempt(ctx, job, attempt)
	if err != nil {
		return r.queuedDenial(ctx, job, attempt, err)
	}
	if !r.matchesAttemptTarget(attempt) {
		return r.waitForAttemptTarget(ctx, job)
	}
	handle := r.adapterHandle(*attempt.ExternalID)
	var pack *transfer
	if candidate.Selective && attempt.SubmissionState == registry.SubmissionPending {
		pack, err = r.loadTransfer(ctx, handle.ID)
		if err != nil {
			return job, "selection_pending", err
		}
		if id := pack.unconfirmedAdd(); id != 0 {
			return r.probeSharedAdd(ctx, job, attempt, pack, id)
		}
	}
	state, found, inspectErr := r.cfg.Adapter.Inspect(ctx, handle)
	if !found && (attempt.SubmissionState != registry.SubmissionPending || attempt.SubmittedAt != nil) {
		return r.awaitReceipt(ctx, job, attempt, "add_unreconciled")
	}
	if inspectErr != nil {
		next := r.now().Add(r.backoff(attempt.SubmitCount))
		out, err := r.wait(ctx, job, "add_unknown", "Inspect failed before submit", next)
		return out, "add_unknown", err
	}
	if found {
		return r.confirmObservedTorrent(ctx, job, attempt, handle, state)
	}
	if !candidate.Manifest || candidate.PayloadKind != "torrent" {
		if attempt.SubmittedAt != nil {
			out, err := r.wait(ctx, job, "add_unknown", "previous submission has no verified manifest", r.now().Add(authorization.config.PollInterval))
			return out, "add_unknown", err
		}
		return r.rejectFile(ctx, job, attempt, registry.DownloadAttemptEpisode{}, "manifest_unavailable", true)
	}
	if pack != nil {
		if pack.submitted() || pack.row.SelectionState != "staged" || pack.row.Ownership != registry.TorrentOwnershipUnresolved {
			out, err := r.wait(ctx, job, "add_unknown", "previous add has no confirmed external state", r.now().Add(r.policyConfig().PollInterval))
			return out, "add_unknown", err
		}
		if err := pack.readManifest(ctx); err != nil {
			return r.failStep(ctx, job, "invalid_manifest", "cannot verify bound files")
		}
	}
	capacity, err := r.transferCapacity(ctx, authorization.config, candidate.ExternalID)
	if err != nil {
		return job, "capacity", err
	}
	if !capacity.Sufficient {
		return r.waitForCandidateCapacity(ctx, job, authorization.config, candidate.Size, capacity)
	}
	payload, err := r.cfg.Payloads.Read(ctx, *attempt.PayloadRef, *attempt.PayloadSHA256)
	if err != nil {
		return r.failStep(ctx, job, "payload", err.Error())
	}
	var tag string
	if attempt.Tags == nil {
		var nonce [16]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return job, "submission_tag", err
		}
		tag = "rk-attempt-" + hex.EncodeToString(nonce[:])
	}
	beforeSubmit := attempt
	attempt, err = r.cfg.Store.MarkAttemptSubmitted(ctx, attempt.ID, tag)
	if err != nil {
		return job, "mark_submitted", err
	}
	if err := r.hook(ctx, "submitted_before", map[string]any{"job_id": job.ID, "attempt_id": attempt.ID}); err != nil {
		return job, "submitted_before", err
	}
	authorization, _, err = r.authorizeAttempt(ctx, job, attempt)
	if err != nil {
		if revertErr := r.cfg.Store.RevertUnsentDownloadSubmission(ctx, beforeSubmit); revertErr != nil {
			return job, "authorization", joinErrors(err, revertErr)
		}
		return r.queuedDenial(ctx, job, beforeSubmit, err)
	}
	capacity, err = r.transferCapacity(ctx, authorization.config, candidate.ExternalID)
	if err != nil || !capacity.Sufficient {
		if revertErr := r.cfg.Store.RevertUnsentDownloadSubmission(ctx, beforeSubmit); err != nil || revertErr != nil {
			return job, "capacity", joinErrors(err, revertErr)
		}
		return r.waitForCandidateCapacity(ctx, job, authorization.config, candidate.Size, capacity)
	}
	if err := r.cfg.Store.CheckDispatch(); err != nil {
		return job, "maintenance", joinErrors(err, r.cfg.Store.RevertUnsentDownloadSubmission(context.WithoutCancel(ctx), beforeSubmit))
	}
	submitErr := r.cfg.Adapter.Submit(ctx, SubmitRequest{
		Handle: handle, Payload: payload, PayloadKind: candidate.PayloadKind, PayloadSHA256: *attempt.PayloadSHA256,
		SavePath: r.cfg.SavePath, Category: r.cfg.Category, Stopped: candidate.Selective,
		Tags: []string{"reelkeeper", fmt.Sprintf("job-%d", job.ID), *attempt.Tags},
	})
	if errors.Is(submitErr, bt.ErrCommandNotSent) {
		if err := r.cfg.Store.RevertUnsentDownloadSubmission(context.WithoutCancel(ctx), beforeSubmit); err != nil {
			return job, "mark_submitted", err
		}
		out, err := r.wait(ctx, job, "file_selection_unavailable", "downloader preflight failed before submission", r.now().Add(authorization.config.PollInterval))
		return out, "file_selection_unavailable", err
	}
	return r.reconcileAfterSubmit(ctx, job, attempt, submitErr)
}
