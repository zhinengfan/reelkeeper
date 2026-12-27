package download

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download/decision"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// ManualEpisode is the read-only part of a manual authorization: the exact
// registry coordinate, the route decision that authorized it and the trusted
// names the BT adapter may use as search terms.
type ManualEpisode struct {
	TMDBID        int64             `json:"tmdb_id"`
	Season        int               `json:"season"`
	Episode       int               `json:"episode"`
	TargetQuality string            `json:"target_quality"`
	MinQuality    string            `json:"min_quality"`
	Titles        []string          `json:"trusted_titles,omitempty"`
	AliasSources  map[string]string `json:"alias_sources,omitempty"`
}

type ManualRequest struct {
	Source               string
	DriveID              string
	ShareRef             string `json:"-"`
	File                 string `json:"-"`
	LocalPreview         bool
	RestrictedAgent      bool
	Torrent              []byte `json:"-"`
	AcceptUnknownSeeders bool
	TMDBID               int64
	Season               int
	Episodes             []int
	All                  bool
	Upgrade              string
	DryRun               bool
}

type ManualPlan struct {
	ManualEpisode
	LocalQuality string               `json:"local_quality,omitempty"`
	SkipReason   string               `json:"skip_reason,omitempty"`
	Job          registry.DownloadJob `json:"job"`
	Created      bool                 `json:"created"`
}

type CandidateView struct {
	decision.Candidate
	Eligible bool `json:"eligible"`
}

type ManualBatch struct {
	Files      []ImportFile
	Plans      []ManualPlan
	Candidates []CandidateView
	Queries    []string
	Partial    bool
	Warnings   []string
}

// All is a snapshot of registered episodes. It never creates a save intent.
func (r *Runner) PlanEpisodes(ctx context.Context, now time.Time, req ManualRequest) (ManualBatch, error) {
	if err := r.cfg.Store.CheckDispatch(); err != nil {
		return ManualBatch{}, err
	}
	if req.Source != "" && req.Source != rules.SourceKindBT && req.Source != rules.SourceKindPan {
		return ManualBatch{}, ErrUnsupported
	}
	if req.Source != "" {
		local := *r
		local.kinds = []string{req.Source}
		r = &local
	}
	if req.ShareRef != "" {
		if req.Source != rules.SourceKindPan || req.File != "" || req.Torrent != nil || req.AcceptUnknownSeeders {
			return ManualBatch{}, ErrUnsupported
		}
		return r.planShare(ctx, now, req)
	}
	if req.File != "" || req.DriveID != "" {
		if req.Torrent != nil || req.AcceptUnknownSeeders {
			return ManualBatch{}, ErrUnsupported
		}
		return r.planHandoff(ctx, now, req)
	}
	if req.Torrent != nil {
		if req.Source == rules.SourceKindPan {
			return ManualBatch{}, ErrUnsupported
		}
		return r.importTorrent(ctx, now, req)
	}
	if req.AcceptUnknownSeeders {
		return ManualBatch{}, errors.New("download: unknown seeder consent only applies to one provided torrent")
	}
	return r.planManual(ctx, now, req)
}

func (r *Runner) planManual(ctx context.Context, now time.Time, req ManualRequest) (ManualBatch, error) {
	var batch ManualBatch
	if req.TMDBID <= 0 || req.Season <= 0 || (req.All == (len(req.Episodes) > 0)) {
		return batch, fmt.Errorf("%w: require a title, season and explicit episode selection", ErrUnsupported)
	}
	req.Upgrade = strings.ToLower(strings.TrimSpace(req.Upgrade))
	if req.Upgrade != "" {
		if _, ok := rules.QualityRank(req.Upgrade); !ok || req.All || len(req.Episodes) != 1 {
			return batch, fmt.Errorf("%w: an upgrade requires one episode and a known quality", ErrUnsupported)
		}
	}
	if now.IsZero() {
		now = r.now()
	}
	if !req.DryRun {
		unlock, err := r.cfg.Locks.LockScheduler(ctx)
		if err != nil {
			return batch, err
		}
		defer unlock()
	}
	title, err := r.cfg.Store.GetTitle(ctx, req.TMDBID)
	if err != nil {
		return batch, err
	}
	if title.MediaType != "tv" {
		return batch, fmt.Errorf("%w: manual fetch accepts TV episodes only", ErrUnsupported)
	}
	episodes := slices.Clone(req.Episodes)
	if req.All {
		rows, err := r.cfg.Store.ListEpisodes(ctx, req.TMDBID, req.Season, 0)
		if err != nil {
			return batch, err
		}
		for _, row := range rows {
			if row.Episode > 0 {
				episodes = append(episodes, row.Episode)
			}
		}
		if len(episodes) == 0 {
			return batch, fmt.Errorf("%w: no registered episodes in this season", ErrUnsupported)
		}
	}
	slices.Sort(episodes)
	episodes = slices.Compact(episodes)
	if episodes[0] < 1 || episodes[len(episodes)-1] > 999 {
		return batch, fmt.Errorf("%w: episode outside 1..999", ErrUnsupported)
	}

	policy, err := r.cfg.Policy.CurrentPolicy()
	if err != nil {
		return batch, err
	}
	auth, err := r.route(ctx, policy, title, AuthGrant{Kind: registry.JobAuthorizationManual, ExplicitUpgrade: req.Upgrade})
	if err != nil {
		return batch, err
	}
	route := auth.decision
	blocked := false
	jobs, err := r.cfg.Store.ListJobs(ctx, store.JobFilter{ReservingOnly: true, TMDBID: req.TMDBID})
	if err != nil {
		return batch, err
	}
	active := activeByEpisode(jobs, req.Season)
	titles, sources, err := r.trustedTitles(ctx, title)
	if err != nil {
		return batch, err
	}
	var intents []registry.LocalSaveIntent
	if req.RestrictedAgent {
		intents, err = r.cfg.Store.ListSaveIntents(ctx, req.TMDBID, false)
		if err != nil {
			return batch, err
		}
	}
	var needs []searchNeed
	var skipped []decision.Episode
	for _, ep := range episodes {
		gate, err := r.evaluateGate(ctx, auth, gateInput{coord: coordinate{req.Season, ep}, now: now})
		if err != nil {
			return batch, err
		}
		quality := gate.quality.Preferred
		blocked = gate.blocked
		item := ManualPlan{ManualEpisode: ManualEpisode{TMDBID: req.TMDBID, Season: req.Season, Episode: ep, TargetQuality: quality, MinQuality: gate.quality.Minimum, Titles: titles, AliasSources: sources}, LocalQuality: gate.localQuality, SkipReason: gate.skip}
		if req.RestrictedAgent && registry.BlocksAgentRequest(intents, req.TMDBID, req.Season, ep) {
			item.SkipReason = "intent_not_active_on"
		}
		if item.SkipReason == "" {
			job := registry.DownloadJob{
				MediaType: "tv", TMDBID: req.TMDBID, Season: intPtr(req.Season), Episode: intPtr(ep),
				UpgradeFrom: gate.upgrade, State: registry.JobRequested,
				Route: r.snapshot(route), Authorization: auth.grant.Kind, CreatedAt: now.Unix(), UpdatedAt: now.Unix(),
			}
			snapshotQuality(&job, gate.quality)
			if err := r.manualEpisode(ctx, req, job, &item, active[ep]); err != nil {
				return batch, err
			}
		}
		if item.SkipReason != "" {
			skipped = append(skipped, decision.Episode{Episode: ep, TargetQuality: quality, MinQuality: gate.quality.Minimum, LocalQuality: item.LocalQuality, Authorization: "manual", QualityUpgrade: "manual", UpgradeAllowed: gate.upgradeAllowed, Outcome: "not_searched", Reason: item.SkipReason})
		} else if req.DryRun {
			auth.localQuality = item.LocalQuality
			auth.quality = auth.currentQuality(item.Job, nil)
			item.MinQuality = auth.quality.Minimum
			needs = append(needs, searchNeed{job: item.Job, auth: auth, localPreview: req.RestrictedAgent})
			item.Job = registry.DownloadJob{}
		}
		batch.Plans = append(batch.Plans, item)
	}
	if !req.DryRun && len(skipped) > 0 {
		if err := r.recordSkipped(ctx, req.TMDBID, req.Season, skipped); err != nil {
			batch.Warnings = append(batch.Warnings, "could not record all skip reasons. Created jobs remain valid")
		}
	}
	if blocked || (!req.All && len(episodes) == 1 && len(skipped) > 0) {
		reason := batch.Plans[0].SkipReason
		switch reason {
		case "route_permission":
			return batch, fmt.Errorf("%w: route permission denied (%s)", ErrAuthorization, route.Denial)
		case "local_present":
			return batch, fmt.Errorf("%w: local media is already present", ErrAuthorization)
		case "episode_unregistered", "episode_unaired_or_unknown":
			return batch, fmt.Errorf("%w: %s", ErrUnsupported, reason)
		default:
			return batch, fmt.Errorf("%w: %s", ErrAuthorization, reason)
		}
	}
	if len(needs) > 0 && !req.LocalPreview && len(r.availableKinds(route.DownloadKinds)) > 0 && r.availableKinds(route.DownloadKinds)[0] == rules.SourceKindBT {
		plan, err := r.findSources(ctx, needs, titles)
		batch.Partial = plan.round.Partial || err != nil
		for _, q := range plan.round.Queries {
			batch.Queries = append(batch.Queries, decision.DisplayName(q.Text))
		}
		if err != nil {
			if ctx.Err() != nil {
				return batch, ctx.Err()
			}
			return batch, errors.New("download: incomplete BT preview. Check search sources and the local registry")
		}
		for _, c := range plan.round.Candidates {
			c.Title, c.Indexer = decision.DisplayName(c.Title), decision.DisplayName(c.Indexer)
			if len(needs) == 1 && c.Reasons[*needs[0].job.Episode] != "" {
				c.Reason = c.Reasons[*needs[0].job.Episode]
			}
			batch.Candidates = append(batch.Candidates, CandidateView{Candidate: c, Eligible: c.Reason == "" && len(c.Reasons) < len(needs)})
		}
	}
	return batch, nil
}

func (r *Runner) manualEpisode(ctx context.Context, req ManualRequest, job registry.DownloadJob, item *ManualPlan, existing []registry.DownloadJob) error {
	if len(existing) > 1 {
		item.SkipReason = "episode_conflict"
		return nil
	}
	from := job.UpgradeFrom
	if len(existing) == 1 {
		active := existing[0]
		if active.State.ClosesCoordinate() {
			item.SkipReason = "active_job"
			return nil
		}
		if ((req.Torrent != nil || req.File != "" || req.Source != "") && !req.DryRun && active.Route != job.Route) || !active.ValidGrant() || active.Authorization != registry.JobAuthorizationManual || !strings.EqualFold(active.TargetQuality, item.TargetQuality) ||
			(active.UpgradeFrom == nil) != (from == nil) || from != nil && *from != *active.UpgradeFrom {
			item.SkipReason = "active_job"
			return nil
		}
		item.Job = active
		return nil
	}
	job.IdemKey = "manual:" + jobCoordinateKey(job)
	if req.DryRun {
		item.Job = job
		return nil
	}
	create := r.cfg.Store.CreateJob
	if req.RestrictedAgent {
		create = r.cfg.Store.CreateAgentJob
	}
	var err error
	item.Job, err = create(ctx, job)
	if errors.Is(err, store.ErrExists) {
		item.SkipReason = "active_job"
		return nil
	}
	item.Created = err == nil
	return err
}

// trustedTitles returns the registry names (name_en, name_zh) and the human-
// confirmed aliases that may be used as search terms. Discovery keys and other
// external aliases are identifiers, not titles, and are excluded here.
func (r *Runner) trustedTitles(ctx context.Context, title *registry.Title) ([]string, map[string]string, error) {
	var titles []string
	sources := map[string]string{}
	add := func(name, source string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		for _, existing := range titles {
			if strings.EqualFold(existing, name) {
				return
			}
		}
		titles = append(titles, name)
		sources[name] = source
	}
	if title.NameEN != nil {
		add(*title.NameEN, "registry:name_en")
	}
	if title.NameZH != nil {
		add(*title.NameZH, "registry:name_zh")
	}
	aliases, err := r.cfg.Store.ListAliasesByTitle(ctx, title.TMDBID)
	if err != nil {
		return nil, nil, err
	}
	for _, alias := range aliases {
		if alias.Kind != store.AliasKindExternal {
			add(alias.Raw, "registry:alias:"+string(alias.Kind))
		}
	}
	return titles, sources, nil
}

// AdvanceJob limits joint searches to the command's own jobs.
func (r *Runner) AdvanceJob(ctx context.Context, jobID int64, batch ...int64) (registry.DownloadJob, JobStep, error) {
	if err := r.cfg.Store.CheckDispatch(); err != nil {
		return registry.DownloadJob{}, JobStep{}, err
	}
	if len(batch) == 0 {
		batch = []int64{jobID}
	}
	job, err := r.cfg.Store.GetJob(ctx, jobID)
	if err != nil {
		return registry.DownloadJob{}, JobStep{}, err
	}
	return r.stepJob(ctx, job, batch)
}
