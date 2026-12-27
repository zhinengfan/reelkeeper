package download

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	trace "github.com/zhinengfan/reelkeeper/internal/download/decision"
	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type coordinate struct{ season, episode int }

// Plan only reads policy/metadata/filesystem facts and writes Registry rows. It
// never calls the downloader, payload store, publisher, verifier or scan hook.
func (r *Runner) Plan(ctx context.Context, now time.Time) (PlanReport, error) {
	return r.plan(ctx, now, planScope{})
}

func (r *Runner) PlanTitle(ctx context.Context, now time.Time, tmdbID int64) (PlanReport, error) {
	if tmdbID <= 0 {
		return PlanReport{Now: now.Unix()}, fmt.Errorf("download: PlanTitle requires a positive tmdb_id, got %d", tmdbID)
	}
	return r.plan(ctx, now, planScope{tmdb: tmdbID})
}

type planScope struct {
	tmdb            int64
	season, episode int
	preview         bool
	takeover        *store.FavoritePreview
	held            map[registry.EpisodeKey]bool
}

// PlanSelection narrows an existing grant to one registered episode or season.
// A preview never refreshes metadata, creates jobs or records telemetry.
func (r *Runner) PlanSelection(ctx context.Context, now time.Time, key registry.EpisodeKey, preview bool) (PlanReport, error) {
	if key.MediaType != "tv" || key.TMDBID <= 0 || key.Season <= 0 || key.Episode < 0 {
		return PlanReport{}, ErrUnsupported
	}
	local := *r
	local.cfg.RefreshDates = nil
	return local.plan(ctx, now, planScope{tmdb: key.TMDBID, season: key.Season, episode: key.Episode, preview: preview})
}

// plan is the single planner implementation. onlyTMDBID == 0 means the full
// round; a positive value narrows the intent set (and therefore every job write)
// to that one title. Everything else — permission, save-mode, withdrawal,
// exclusion, aired/quality checks and active-job de-duplication — is shared.
func (r *Runner) plan(ctx context.Context, now time.Time, scope planScope) (PlanReport, error) {
	if !scope.preview {
		if err := r.cfg.Store.CheckDispatch(); err != nil {
			return PlanReport{}, err
		}
	}
	onlyTMDBID := scope.tmdb
	report := PlanReport{Now: now.Unix()}
	if now.IsZero() {
		now = r.now()
		report.Now = now.Unix()
	}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	policy, err := r.cfg.Policy.CurrentPolicy()
	if err != nil {
		return report, err
	}
	cfg := policy.DownloadConfig().Effective()
	intents, err := r.cfg.Store.ListSaveIntents(ctx, 0, true)
	if err != nil {
		return report, fmt.Errorf("download: plan intents: %w", err)
	}
	sort.SliceStable(intents, func(i, j int) bool { return intents[i].ID < intents[j].ID })
	if onlyTMDBID > 0 {
		// Narrow before any title-level work: a PlanTitle call must not even
		// look at another title's intents, so its errors/skips cannot leak into
		// the caller's report and no job can be created for it.
		filtered := make([]registry.LocalSaveIntent, 0, len(intents))
		for _, intent := range intents {
			if intent.TMDBID == onlyTMDBID {
				filtered = append(filtered, intent)
			}
		}
		intents = filtered
	}
	activeJobs, err := r.cfg.Store.ListJobs(ctx, store.JobFilter{ActiveOnly: true})
	if err != nil {
		return report, fmt.Errorf("download: plan active jobs: %w", err)
	}
	active := make(map[registry.EpisodeKey]bool, len(activeJobs))
	for _, job := range activeJobs {
		if job.Season != nil && job.Episode != nil {
			active[registry.EpisodeKey{MediaType: job.MediaType, TMDBID: job.TMDBID, Season: *job.Season, Episode: *job.Episode}] = true
		}
	}

	targets := intents
	if scope.takeover != nil {
		targets = proposedIntents(scope.takeover)
		intents = append(intents, targets...)
	}
	checks := map[seasonKey]string{}
	plans := map[seasonKey][]trace.Episode{}
	for _, intent := range targets {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if intent.State == registry.SaveIntentCanceled {
			continue
		}
		title, err := r.cfg.Store.GetTitle(ctx, intent.TMDBID)
		if err != nil {
			report.Errors = append(report.Errors, err.Error())
			continue
		}
		if title.MediaType != intent.MediaType {
			report.Skipped = append(report.Skipped, PlanSkip{TMDBID: intent.TMDBID, Scope: intent.Scope, Reason: "intent_title_type_mismatch"})
			continue
		}
		grant := AuthGrant{FollowFavorite: intent.Mode == registry.SaveModeFollowFavorite, Kind: registry.JobAuthorizationIntent, IntentID: intent.ID, IntentRevision: intent.Revision}
		var auth jobAuthorization
		if scope.takeover != nil {
			auth = routeFor(policy, title, grant, true)
			auth.proposed = &scope.takeover.Policy
		} else {
			auth, err = r.route(ctx, policy, title, grant)
			if err != nil {
				report.Errors = append(report.Errors, err.Error())
				continue
			}
		}
		if title.MediaType != "tv" {
			report.Skipped = append(report.Skipped, PlanSkip{TMDBID: intent.TMDBID, Scope: intent.Scope, Reason: "unsupported_media_type", Detail: "BT plans require TV episodes"})
			continue
		}
		episodes, err := r.planEpisodes(ctx, now, auth, intent, intents, checks)
		if err != nil {
			report.Errors = append(report.Errors, err.Error())
			continue
		}
		if len(episodes) == 0 && registry.SaveIntentProtecting(&intent) {
			key := intent.Key()
			reason := "episode_dates_missing"
			detail := checks[seasonKey{intent.TMDBID, key.Season}]
			if key.Season == 0 {
				detail = "season_required"
			}
			if !cfg.Auto || !auth.decision.Download {
				reason = "route_permission"
				detail = auth.decision.Denial
			}
			report.Skipped = append(report.Skipped, PlanSkip{TMDBID: intent.TMDBID, Season: key.Season, Episode: key.Episode, Scope: intent.Scope, Reason: reason, Detail: detail})
		}
		for _, episode := range episodes {
			if scope.season != 0 && scope.season != episode.Season || scope.episode != 0 && scope.episode != episode.Episode {
				continue
			}
			report.Considered++
			coord := coordinate{season: episode.Season, episode: episode.Episode}
			selected, ok := registry.ResolveSaveIntent(intents, title.MediaType, title.TMDBID, coord.season, coord.episode)
			if !ok || selected.ID != intent.ID {
				if !ok && grant.FollowFavorite {
					report.Skipped = append(report.Skipped, PlanSkip{TMDBID: intent.TMDBID, Season: coord.season, Episode: coord.episode, Scope: intent.Scope, Reason: "favorite_season_not_allowed"})
				} else if scope.takeover != nil && selected.Mode != registry.SaveModeFollowFavorite {
					report.Skipped = append(report.Skipped, PlanSkip{TMDBID: intent.TMDBID, Season: coord.season, Episode: coord.episode, Scope: selected.Scope, Reason: "manual_decision"})
				}
				// A broader intent may enumerate an episode governed by a more
				// specific intent. That specific row performs the decision once.
				continue
			}
			candidate := registry.DownloadJob{
				MediaType: title.MediaType, TMDBID: title.TMDBID, Season: &coord.season, Episode: &coord.episode,
				State: registry.JobRequested, Authorization: grant.Kind, IntentID: &grant.IntentID, IntentRevision: &grant.IntentRevision,
				CreatedAt: now.Unix(), UpdatedAt: now.Unix(),
			}
			key := registry.EpisodeKey{MediaType: title.MediaType, TMDBID: title.TMDBID, Season: coord.season, Episode: coord.episode}
			gate, err := r.evaluateGate(ctx, auth, gateInput{coord: coord, intent: &selected, episode: &episode, now: now, active: active[key] || scope.held[key]})
			if err != nil {
				report.Errors = append(report.Errors, err.Error())
				continue
			}
			quality := gate.quality.Preferred
			group := seasonKey{title.TMDBID, coord.season}
			evidence := trace.Episode{Episode: coord.episode, Authorization: "intent", IntentID: &selected.ID, IntentRevision: &selected.Revision,
				TargetQuality: quality, MinQuality: gate.quality.Minimum, QualityUpgrade: string(gate.quality.Upgrade),
				UpgradeAllowed: gate.upgradeAllowed}
			skip := func(reason, detail string) {
				report.Skipped = append(report.Skipped, PlanSkip{TMDBID: title.TMDBID, Season: coord.season, Episode: coord.episode, Scope: selected.Scope, Reason: reason, Detail: detail, TargetQuality: quality, MinQuality: gate.quality.Minimum, LocalQuality: evidence.LocalQuality})
				if reason != "active_job" {
					evidence.Outcome, evidence.Reason = "not_searched", reason
					plans[group] = append(plans[group], evidence)
				}
			}
			if gate.skip == "repair_grace" {
				evidence.Outcome, evidence.Reason = "waiting", "repair_grace"
				plans[group] = append(plans[group], evidence)
				report.Waiting = append(report.Waiting, PlanWait{TMDBID: title.TMDBID, Season: coord.season, Episode: coord.episode, Reason: "repair_grace", Detail: "registered local artifact is missing; waiting for repair grace"})
				continue
			}
			if gate.skip != "" {
				evidence.LocalQuality = gate.localQuality
				if gate.skip == "episode_dates_missing" {
					gate.detail = checks[group]
					evidence.DateReason = gate.detail
				} else if gate.skip == "episode_unaired" {
					evidence.AirDate = gate.detail
				}
				skip(gate.skip, gate.detail)
				continue
			}
			if scope.takeover != nil && gate.upgrade != nil {
				skip("upgrade_only", "")
				continue
			}
			missing := gate.missing
			snapshotQuality(&candidate, gate.quality)
			candidate.UpgradeFrom = gate.upgrade
			capacity, err := r.cfg.Capacity.Check(ctx, r.cfg.MediaRoot, CapacityPolicy{RequiredFreeBytes: cfg.RequiredFreeBytes(0)})
			if err != nil {
				if scope.takeover != nil && ctx.Err() == nil {
					skip("capacity_unknown", "")
					continue
				}
				report.Errors = append(report.Errors, err.Error())
				continue
			}
			if scope.takeover == nil {
				// A takeover proposal has no stored intent until confirmation.
				current, err := r.cfg.Store.GetSaveIntent(ctx, selected.ID)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					report.Errors = append(report.Errors, err.Error())
					continue
				}
				if err != nil || current.Revision != selected.Revision || current.State != registry.SaveIntentActive || current.Mode != selected.Mode {
					skip("intent_changed", "")
					continue
				}
			}
			effective := auth.decision
			effective.DownloadKinds = gate.allowedKinds
			candidate.Route = r.snapshot(effective)
			if scope.preview {
				report.Created = append(report.Created, candidate)
				if scope.takeover != nil && !capacity.Sufficient {
					report.Waiting = append(report.Waiting, PlanWait{TMDBID: title.TMDBID, Season: coord.season, Episode: coord.episode, Reason: "capacity"})
				}
				continue
			}
			job, err := r.cfg.Store.CreateJob(ctx, candidate)
			if errors.Is(err, store.ErrExists) {
				skip("active_job", "")
				continue
			}
			if err != nil {
				report.Errors = append(report.Errors, err.Error())
				continue
			}
			active[key] = true
			if !capacity.Sufficient {
				next := now.Add(cfg.PollInterval)
				job, err = r.wait(ctx, job, "capacity", fmt.Sprintf("free=%d required=%d", capacity.FreeBytes, capacity.RequiredBytes), next)
				if err != nil {
					report.Errors = append(report.Errors, err.Error())
					continue
				}
				evidence.Outcome, evidence.Reason, evidence.JobID = "waiting", "capacity", job.ID
				plans[group] = append(plans[group], evidence)
				report.Waiting = append(report.Waiting, PlanWait{TMDBID: title.TMDBID, Season: coord.season, Episode: coord.episode, JobID: job.ID, Reason: "capacity", Detail: fmt.Sprintf("free=%d required=%d", capacity.FreeBytes, capacity.RequiredBytes)})
				// The waiting job is durable; only the event row can fail. A lost
				// fact goes into the report — it must not vanish silently.
				if err := r.cfg.Store.AppendEvent(ctx, "download.capacity.waiting", map[string]any{"job_id": job.ID, "free_bytes": capacity.FreeBytes, "required_bytes": capacity.RequiredBytes}); err != nil {
					report.Errors = append(report.Errors, fmt.Sprintf("job %d: capacity waiting event: %v", job.ID, err))
				}
			}
			if missing != nil {
				if err := r.cfg.Store.AppendEvent(ctx, "download.repair.requested", map[string]any{"job_id": job.ID, "artifact_id": missing.ID, "path": missing.Path}); err != nil {
					report.Errors = append(report.Errors, fmt.Sprintf("job %d: repair requested event: %v", job.ID, err))
				}
			}
			report.Created = append(report.Created, job)
		}
	}
	if scope.preview {
		return report, nil
	}
	for key, eps := range plans {
		if err := r.recordSkipped(ctx, key.tmdb, key.season, eps); err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("download planning evidence: %v", err))
		}
	}
	return report, nil
}

func (r *Runner) recordSkipped(ctx context.Context, tmdb int64, season int, eps []trace.Episode) error {
	for len(eps) > 0 {
		n := min(len(eps), trace.MaxEpisodes)
		if err := trace.Record(ctx, r.cfg.Store, trace.Round{TMDBID: tmdb, Season: season, Episodes: eps[:n]}); err != nil {
			return err
		}
		eps = eps[n:]
	}
	return nil
}

func unsupportedPolicyReason(cfg rules.DownloadRules) string {
	if cfg.ExternalTorrentReuse {
		return "unsupported_external_torrent_reuse"
	}
	if cfg.AllowPack == rules.PackLegacy {
		return "unsupported_pack"
	}
	if !strings.EqualFold(strings.TrimSpace(cfg.StrmPolicy), "keep") {
		return "unsupported_strm_policy"
	}
	return ""
}

func (r *Runner) episodesForIntent(ctx context.Context, intent registry.LocalSaveIntent) ([]registry.Episode, error) {
	switch intent.Scope {
	case registry.SaveScopeEpisode:
		episode, err := r.cfg.Store.GetEpisode(ctx, intent.TMDBID, *intent.Season, *intent.Episode)
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return []registry.Episode{episode}, err
	case registry.SaveScopeSeason:
		return r.cfg.Store.ListEpisodes(ctx, intent.TMDBID, *intent.Season, 0)
	case registry.SaveScopeTitle:
		return r.cfg.Store.ListAllEpisodes(ctx, intent.TMDBID, 0)
	default:
		return nil, nil
	}
}

func (r *Runner) blockedByRegistry(ctx context.Context, title *registry.Title, coord coordinate) (string, error) {
	withdrawals, err := r.cfg.Store.ListWithdrawals(ctx, title.TMDBID)
	if err != nil {
		return "", err
	}
	for _, w := range withdrawals {
		if w.RestoredAt != nil {
			continue
		}
		if w.Scope == "title" || (w.Scope == "episode" && w.Season != nil && w.Episode != nil && *w.Season == coord.season && *w.Episode == coord.episode) {
			return "withdrawal", nil
		}
	}
	exclusions, err := r.cfg.Store.ListExclusions(ctx, title.TMDBID, false)
	if err != nil {
		return "", err
	}
	for _, exclusion := range exclusions {
		if exclusion.RestoredAt != nil {
			continue
		}
		if (exclusion.Season == nil && exclusion.Episode == nil) || (exclusion.Season != nil && exclusion.Episode != nil && *exclusion.Season == coord.season && *exclusion.Episode == coord.episode) {
			return "exclusion", nil
		}
	}
	return "", nil
}

func episodeAired(episode registry.Episode, now time.Time) bool {
	if episode.AirDate == nil {
		return false
	}
	raw := strings.TrimSpace(*episode.AirDate)
	if len(raw) != 8 {
		return false
	}
	if _, err := time.Parse("20060102", raw); err != nil {
		return false
	}
	return raw <= now.Format("20060102")
}

func jobCoordinateKey(job registry.DownloadJob) string {
	if job.Season != nil && job.Episode != nil {
		return fmt.Sprintf("%s:%d:S%02dE%02d", job.MediaType, job.TMDBID, *job.Season, *job.Episode)
	}
	return fmt.Sprintf("%s:%d:%s", job.MediaType, job.TMDBID, job.TargetQuality)
}

func (r *Runner) localArtifactState(ctx context.Context, title *registry.Title, coord coordinate, publishedPath string) (bool, *registry.Artifact, error) {
	artifacts, err := r.cfg.Store.ListArtifactsFiltered(ctx, store.ArtifactFilter{TMDBID: title.TMDBID})
	if err != nil {
		return false, nil, err
	}
	var missing *registry.Artifact
	for i := range artifacts {
		artifact := &artifacts[i]
		if artifact.Season == nil || artifact.Episode == nil || *artifact.Season != coord.season || *artifact.Episode != coord.episode || artifact.Path == nil {
			continue
		}
		kind := ""
		if artifact.Kind != nil {
			kind = strings.ToLower(strings.TrimSpace(*artifact.Kind))
		}
		if kind == "" || kind == "strm" {
			continue
		}
		if publishedPath != "" && *artifact.Path == publishedPath {
			missing = artifact
			continue
		}
		info, err := os.Lstat(*artifact.Path)
		if err == nil && info.Mode().IsRegular() {
			return true, nil, nil
		}
		if err != nil && !os.IsNotExist(err) {
			return false, nil, fmt.Errorf("download: inspect local artifact %q: %w", *artifact.Path, err)
		}
		if missing == nil {
			missing = artifact
		}
	}
	// Also suppress an unregistered real file at the conventional episode path.
	dir := filepath.Join(r.cfg.MediaRoot, "tv", libraryfile.DirName(libraryfile.DisplayName(title), yearString(title.Year)))
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return false, nil, fmt.Errorf("download: inspect episode directory %q: %w", dir, err)
	}
	prefix := fmt.Sprintf("%s S%02dE%02d.", libraryfile.SafeName(libraryfile.DisplayName(title)), coord.season, coord.episode)
	for _, entry := range entries {
		if filepath.Join(dir, entry.Name()) != publishedPath && strings.HasPrefix(entry.Name(), prefix) && bt.IsVideoPath(entry.Name()) && entry.Type().IsRegular() {
			return true, nil, nil
		}
	}
	return false, missing, nil
}

func yearString(year *int) string {
	if year == nil || *year <= 0 {
		return ""
	}
	return fmt.Sprintf("%d", *year)
}
