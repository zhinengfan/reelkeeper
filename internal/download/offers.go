package download

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"sync"

	"github.com/zhinengfan/reelkeeper/internal/download/decision"
	"github.com/zhinengfan/reelkeeper/internal/download/pack"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type searchNeed struct {
	localPreview bool
	job          registry.DownloadJob
	auth         jobAuthorization
}
type fileChoice struct {
	candidate Candidate
	file      pack.File
}
type searchPlan struct {
	round decision.Round
	picks map[int]fileChoice
}

func (n searchNeed) packs() bool {
	return n.auth.config.AllowPack.Allows(n.job.Authorization == registry.JobAuthorizationManual)
}

func (r *Runner) recordIndexResult(round *decision.Round, id string, result bt.SearchResult) {
	if r.cfg.ObserveIndex != nil {
		r.cfg.ObserveIndex(id, result)
	}
	if result.Status == bt.SearchFailed || result.Status == bt.SearchPartial {
		round.Partial = true
	}
	for _, status := range result.Sources {
		evidence := decision.Source{Instance: id, IndexerID: status.IndexerID, Stage: status.Stage, Status: string(status.Status), Reason: status.Reason, Returned: status.Returned, Aggregate: status.Aggregate}
		if status.RetryAt != nil {
			evidence.RetryAt = status.RetryAt.Unix()
		}
		round.Sources = append(round.Sources, evidence)
	}
}

// Preview and execution share this plan. Only the latter may persist it.
func (r *Runner) findSources(ctx context.Context, needs []searchNeed, titles []string) (searchPlan, error) {
	first := needs[0]
	job := first.job
	plan := searchPlan{round: decision.Round{TMDBID: job.TMDBID, Season: *job.Season}, picks: make(map[int]fileChoice)}
	round := &plan.round
	for _, n := range needs {
		round.Episodes = append(round.Episodes, decision.Episode{
			Episode: *n.job.Episode, JobID: n.job.ID, Authorization: string(n.job.Authorization),
			IntentID: n.job.IntentID, IntentRevision: n.job.IntentRevision, QualityUpgrade: string(n.auth.quality.Upgrade), UpgradeAllowed: n.job.UpgradeFrom != nil,
			TargetQuality: n.job.TargetQuality, LocalQuality: n.auth.localQuality, MinQuality: n.auth.quality.Minimum,
			MaxEpisodeBytes: n.auth.config.MaxEpisodeBytes(), MaxPackBytes: n.auth.config.MaxPackBytes(), MinSeeders: bt.DefaultMinSeeders,
			Outcome: "incomplete",
		})
	}
	if r.cfg.Indexer == nil {
		return plan, errors.New("no BT indexer configured; import a torrent or enable an indexer")
	}
	searchCtx, cancel := context.WithTimeout(ctx, bt.SearchBudget)
	defer cancel()
	candidates, err := r.cfg.Indexer.Search(searchCtx, SearchQuery{Titles: titles, Attempt: job.AttemptNo, MediaType: job.MediaType, Season: *job.Season, Episode: *job.Episode, TargetQuality: job.TargetQuality, BySeason: first.packs() || len(needs) > 1,
		Receipt: func(id string, result bt.SearchResult) {
			r.recordIndexResult(round, id, result)
		},
		Observe: func(text string, count int, failure error) {
			status := "ok"
			if failure != nil {
				status = "failed"
				if errors.Is(failure, context.DeadlineExceeded) {
					status = "timeout"
				}
				round.Partial = true
			}
			round.Queries = append(round.Queries, decision.Query{Source: r.cfg.AdapterKind, Text: text, Returned: count, Status: status})
		},
	})
	if err != nil {
		round.Partial = true
		for i := range round.Episodes {
			round.Episodes[i].Reason = "search_failed"
		}
		return plan, err
	}
	rejected, err := r.cfg.Store.RejectedDownloads(ctx, job.TMDBID, *job.Season)
	if err != nil {
		return plan, err
	}
	for i := range candidates {
		if first.auth.quality.Priority(candidates[i].Quality) == 0 && len(candidates[i].Title) <= 4096 {
			candidates[i].Quality = bt.ReleaseResolution(candidates[i].Title)
		}
	}
	sortCandidates(candidates, first.auth.quality)
	eligible := plan.filterCandidates(needs, titles, candidates)
	if err := r.assignFiles(searchCtx, &plan, needs, titles, candidates, eligible, rejected); err != nil {
		return plan, err
	}
	plan.conclude(needs)
	return plan, ctx.Err()
}

const (
	maxManifests        = 32
	maxRetainedMetadata = 64 << 20
)

var unsafeReleaseTitle = regexp.MustCompile(`(?i)[\p{Cc}\p{Cf}]|://|magnet\s*:|urn:btih:|\bbearer\s+|(?:authorization|key|pass(?:word|wd)|token|cookie|secret|signature|session(?:[_-]?id)?|auth|pwd)\s*[:=]`)

func (p *searchPlan) filterCandidates(needs []searchNeed, titles []string, candidates []Candidate) []int {
	var eligible []int
	for i, c := range candidates {
		d := decision.Candidate{ID: fmt.Sprintf("C%d", i+1), Title: c.Title, Indexer: c.Indexer, Quality: c.Quality, Size: c.Size, Seeders: c.Seeders, Reasons: map[int]string{}}
		if len(c.Title) > 4096 || unsafeReleaseTitle.MatchString(c.Title) {
			d.Reason = "unsafe_title"
			p.round.Candidates = append(p.round.Candidates, d)
			continue
		}
		for _, n := range needs {
			if reason := releaseReason(c, titles, n); reason != "" {
				d.Reasons[*n.job.Episode] = reason
			}
		}
		if len(d.Reasons) < len(needs) {
			if c.PayloadKind != "torrent" {
				d.Reason = "manifest_unavailable"
			} else {
				eligible = append(eligible, i)
			}
		}
		p.round.Candidates = append(p.round.Candidates, d)
	}
	// Retry a different window so the most popular packs cannot hide a gap forever.
	if len(eligible) > 1 {
		stride := 1
		if len(eligible) > maxManifests {
			stride = maxManifests
		}
		start := needs[0].job.AttemptNo * stride % len(eligible)
		eligible = append(eligible[start:], eligible[:start]...)
	}
	return eligible
}

type manifestChecks struct {
	titles             []string
	selectionSupported func() bool
	firstSeasonOnly    func() (bool, error)
}

func (r *Runner) assignFiles(ctx context.Context, p *searchPlan, needs []searchNeed, titles []string, candidates []Candidate, eligible []int, rejected []store.RejectedDownload) error {
	var offers []pack.Offer
	positions := map[string]int{}
	manifests := map[string][]pack.File{}
	checks := manifestChecks{titles: titles}
	checks.firstSeasonOnly = sync.OnceValues(func() (bool, error) {
		episodes, err := r.cfg.Store.ListAllEpisodes(ctx, needs[0].job.TMDBID, 0)
		return len(episodes) > 0 && !slices.ContainsFunc(episodes, func(e registry.Episode) bool {
			return e.Season != 1
		}), err
	})
	checks.selectionSupported = sync.OnceValue(func() bool {
		driver, ok := r.cfg.Adapter.(FileSelector)
		if !ok {
			return false
		}
		// An inbox preview only checks the local manifest. Execution checks
		// the downloader's protocol version before submitting the pack.
		if needs[0].localPreview {
			return r.canUseBT()
		}
		supported, err := driver.SelectionSupported(ctx)
		if err != nil {
			p.round.Partial = true
		}
		return err == nil && supported
	})
	retained := 0
	for rank, i := range eligible {
		c := candidates[i]
		d := &p.round.Candidates[i]
		if ctx.Err() != nil || rank >= maxManifests || retained >= maxRetainedMetadata {
			d.Reason = "search_budget"
			p.round.Partial = true
			continue
		}
		err := r.cfg.Indexer.Hydrate(ctx, &c)
		if err != nil && !errors.Is(err, ErrUnknownHash) {
			d.Reason = "search_failed"
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, bt.ErrTimeout) {
				d.Reason = "timeout"
			}
			r.recordIndexResult(&p.round, c.Provider, bt.SearchResult{
				Status:  bt.SearchPartial,
				Sources: []bt.SourceStatus{{Stage: "torrent", Status: bt.SearchFailed, Reason: d.Reason}},
			})
			continue
		}
		if err != nil || normalizeHydratedCandidate(&c) != nil {
			d.Reason = "hash_unknown"
			continue
		}
		files, err := bt.TorrentManifest(c.Payload)
		if err != nil {
			d.Reason = "invalid_manifest"
			continue
		}
		hash, err := bt.InfoHashV1(c.Payload)
		if err != nil || hash != c.ExternalID {
			d.Reason = "hash_mismatch"
			continue
		}
		if prior, seen := positions[hash]; seen {
			if slices.Equal(manifests[hash], files) {
				d.Reason = "duplicate_resource"
			} else {
				d.Reason = "manifest_conflict"
				p.round.Candidates[prior].Reason = d.Reason
				manifests[hash] = nil
				offers = slices.DeleteFunc(offers, func(o pack.Offer) bool { return o.Key == hash })
			}
			continue
		}
		offer, err := r.manifestOffer(ctx, needs, &c, files, d, rejected, checks)
		if errors.Is(err, context.DeadlineExceeded) {
			d.Reason = "search_budget"
			p.round.Partial = true
			continue
		}
		if err != nil {
			return err
		}
		if len(offer.Files) > 0 {
			retained += len(c.Payload)
			positions[c.ExternalID] = i
			manifests[c.ExternalID] = files
			candidates[i] = c
			offers = append(offers, offer)
		}
	}
	p.allocate(offers, positions, candidates)
	return nil
}

func (r *Runner) manifestOffer(ctx context.Context, needs []searchNeed, c *Candidate, files []pack.File, d *decision.Candidate, rejected []store.RejectedDownload, checks manifestChecks) (pack.Offer, error) {
	var offer pack.Offer
	first := needs[0]
	if len(files) != 1 && !first.packs() {
		d.Reason = "not_single_episode"
		return offer, nil
	}
	total, _ := bt.ValidateManifest(files)
	c.Size, d.Size = total, total
	if total > first.auth.config.MaxPackBytes() {
		d.Reason = "size_over_cap"
		return offer, nil
	}
	identified, invalid, err := pack.Identify(*first.job.Season, files)
	if err != nil {
		d.Reason = "invalid_manifest"
		return offer, nil
	}
	// A short release number alone cannot establish the file's work or season.
	if len(files) == 1 && bt.ExpandEpisodeNumbers(c.Title) != c.Title {
		name := path.Base(files[0].Name)
		if reason := candidateTitleFilterReason(Candidate{Title: name}, checks.titles, first.auth.title.Year); reason != "" {
			d.Reason = reason
			return offer, nil
		}
		_, ep, _ := bt.ReleaseCoordinates(c.Title)
		if *first.job.Season == 1 && invalid[ep] == "missing_season" && bt.ExpandEpisodeNumbers(name) != name {
			only, err := checks.firstSeasonOnly()
			if err != nil {
				return offer, err
			}
			if only {
				identified[ep] = files[0]
				delete(invalid, ep)
			}
		}
	}
	d.Confirmed = make([]int, 0, len(identified))
	for ep := range identified {
		d.Confirmed = append(d.Confirmed, ep)
	}
	slices.Sort(d.Confirmed)
	c.Manifest, c.Selective = true, len(files) > 1
	offer = pack.Offer{Key: c.ExternalID, Files: map[int]pack.File{}, Priority: map[int]int{}, TotalFiles: len(files), Seeders: c.Seeders}
	d.FileQualities = map[int]string{}
	fallback := c.Quality
	if c.Selective {
		for _, file := range identified {
			if bt.ReleaseResolution(path.Base(file.Name)) != "" {
				fallback = ""
				break
			}
		}
	}
	if err := r.cfg.Store.CheckTorrentInstance(ctx, r.cfg.AdapterInstanceID, c.ExternalID); err != nil {
		if errors.Is(err, store.ErrExists) {
			d.Reason = "external_conflict"
			return offer, nil
		}
		return offer, err
	}
	torrent, err := r.cfg.Store.GetDownloadTorrentByIdentity(ctx, r.cfg.AdapterKind, r.cfg.AdapterInstanceID, c.ExternalID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return offer, err
	}
	if err == nil {
		if torrent.Ownership == registry.TorrentOwnershipExternal || (torrent.SelectionState != "") != c.Selective {
			d.Reason = "external_conflict"
			return offer, nil
		}
		offer.Managed = torrent.Ownership == registry.TorrentOwnershipManaged
	}
	for _, n := range needs {
		ep := *n.job.Episode
		if d.Reasons[ep] != "" {
			continue
		}
		file, ok := identified[ep]
		label := bt.ReleaseResolution(path.Base(file.Name))
		if label == "" {
			label = fallback
		}
		if ok {
			d.FileQualities[ep] = label
		}
		reason := n.auth.quality.Rejection(label)
		previous := n.previousRejection(rejected, c, file)
		switch {
		case !ok && invalid[ep] != "":
			d.Reasons[ep] = invalid[ep]
		case !ok:
			d.Reasons[ep] = "episode_absent_from_manifest"
		case file.Size > n.auth.config.MaxEpisodeBytes():
			d.Reasons[ep] = "size_over_cap"
		case reason != "":
			d.Reasons[ep] = reason
		case previous != "":
			d.Reasons[ep] = previous
		case c.Selective && !checks.selectionSupported():
			d.Reasons[ep] = "file_selection_unavailable"
		default:
			offer.Files[ep] = file
			offer.Priority[ep] = n.auth.quality.Priority(label)
		}
	}
	return offer, nil
}

func (p *searchPlan) allocate(offers []pack.Offer, positions map[string]int, candidates []Candidate) {
	episodes := make([]int, 0, len(p.round.Episodes))
	for _, e := range p.round.Episodes {
		episodes = append(episodes, e.Episode)
	}
	allocated := pack.Allocate(episodes, offers)
	for _, offer := range offers {
		i := positions[offer.Key]
		d := &p.round.Candidates[i]
		for ep, file := range offer.Files {
			if allocated[ep] == offer.Key {
				candidate := candidates[i]
				candidate.Quality = d.FileQualities[ep]
				p.picks[ep] = fileChoice{candidate: candidate, file: file}
				d.Selected = append(d.Selected, ep)
			} else {
				d.Reasons[ep] = "covered_by_other_candidate"
			}
		}
		slices.Sort(d.Selected)
	}
}

func (plan *searchPlan) conclude(needs []searchNeed) {
	round := &plan.round
	for i := range round.Episodes {
		e := &round.Episodes[i]
		if _, ok := plan.picks[e.Episode]; ok {
			e.Outcome = "selected"
			continue
		}
		e.Reason = "no_candidate"
		switch {
		case round.Partial:
			e.Outcome = "incomplete"
		case len(round.Candidates) == 0:
			e.Outcome = "no_results"
		default:
			e.Outcome = "no_eligible"
		}
		for _, d := range round.Candidates {
			if d.Reasons[e.Episode] == "" {
				switch d.Reason {
				case "hash_unknown", "search_failed", "timeout", "external_conflict":
					e.Reason = d.Reason
				}
			}
			if d.Reasons[e.Episode] == "below_min_quality" || d.Reasons[e.Episode] == "below_target_quality" {
				label, ok := d.FileQualities[e.Episode]
				if !ok {
					label = d.Quality
				}
				if jobQuality(needs[i].job).Rejection(label) == "" {
					e.Reason = "quality_policy_changed"
					break
				}
			}
		}
	}
}

func releaseReason(c Candidate, titles []string, n searchNeed) string {
	j, a := n.job, n.auth
	if c.Imported && j.Authorization != registry.JobAuthorizationManual {
		return "unauthorized_import"
	}
	if !n.packs() {
		return candidateFilterReason(c, titles, a.title.Year, *j.Season, *j.Episode, a.quality, a.config)
	}
	if season, ok := bt.PackSeason(c.Title); !ok || (season != 0 && season != *j.Season) {
		return "wrong_coordinates"
	}
	if !bt.MatchesSeasonReleaseTitle(c.Title, titles, *j.Season) && !bt.MatchesBatchReleaseTitle(c.Title, titles) {
		return candidateFilterReason(c, titles, a.title.Year, *j.Season, *j.Episode, a.quality, a.config)
	}
	if reason := candidateYearReason(c, titles, a.title.Year); reason != "" {
		return reason
	}
	if _, episode, _ := bt.ReleaseCoordinates(c.Title); episode != 0 && bt.ReleaseEpisodeCount(c.Title) == 1 {
		if reason := a.quality.Rejection(c.Quality); reason != "" {
			return reason
		}
	}
	return candidatePolicyReason(c, a.config.MaxPackBytes())
}

func (n searchNeed) previousRejection(rejected []store.RejectedDownload, c *Candidate, file pack.File) string {
	for _, prior := range rejected {
		if prior.Episode != *n.job.Episode || prior.Hash != c.ExternalID || prior.Name != file.Name {
			continue
		}
		duration, timed := rejectedDuration(prior.Reason)
		if prior.JobID != n.job.ID || timed {
			// Some downloaders omit the index for a single file.
			bound := prior.Index != nil && (*prior.Index >= 0 || *prior.Index == -1 && !c.Selective)
			// An explicit import can recheck the same torrent in a new job.
			if c.Imported && prior.JobID != n.job.ID || !bound || prior.Bytes != file.Size {
				continue
			}
			q := n.auth.quality
			below := (prior.Reason == "verification" || timed) && prior.MeasuredWidth > 0 && prior.MeasuredHeight > 0 &&
				(prior.MeasuredWidth < q.MinWidth || prior.MeasuredHeight < q.MinHeight)
			if timed {
				policy := verifyPolicy(n.auth.config.Verify, q, registry.Episode{RuntimeMinutes: prior.RuntimeMinutes}, file.Size, "")
				if below || outsideRuntime(duration, policy) {
					return "verification_failed"
				}
				continue
			}
			if prior.Reason != "invalid_media" && !below {
				continue
			}
		}
		if prior.Reason == "invalid_media" || prior.Reason == "verification" {
			return "verification_failed"
		}
		return prior.Reason
	}
	return ""
}
