package download

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/zhinengfan/reelkeeper/internal/download/decision"
	"github.com/zhinengfan/reelkeeper/internal/download/pack"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type searchNeed struct {
	job  registry.DownloadJob
	auth jobAuthorization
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

// Preview and execution share this plan. Only the latter may persist it.
func (r *Runner) findSources(ctx context.Context, needs []searchNeed, titles []string) (searchPlan, error) {
	first := needs[0]
	job := first.job
	plan := searchPlan{round: decision.Round{TMDBID: job.TMDBID, Season: *job.Season}, picks: make(map[int]fileChoice)}
	round := &plan.round
	for _, n := range needs {
		mode := string(n.auth.config.QualityUpgrade)
		if n.job.Authorization == registry.JobAuthorizationManual {
			mode = "manual"
		}
		round.Episodes = append(round.Episodes, decision.Episode{
			Episode: *n.job.Episode, JobID: n.job.ID, Authorization: string(n.job.Authorization),
			IntentID: n.job.IntentID, IntentRevision: n.job.IntentRevision, QualityUpgrade: mode, UpgradeAllowed: n.job.UpgradeFrom != nil,
			TargetQuality: n.job.TargetQuality, LocalQuality: n.auth.localQuality, MinQuality: n.auth.decision.MinQuality,
			MaxEpisodeBytes: n.auth.config.MaxEpisodeBytes(), MaxPackBytes: n.auth.config.MaxPackBytes(), MinSeeders: bt.DefaultMinSeeders,
			Outcome: "incomplete",
		})
	}
	if r.cfg.Indexer == nil {
		return plan, errors.New("no BT indexer configured; import a torrent or enable an indexer")
	}
	ctx, cancel := context.WithTimeout(ctx, bt.SearchBudget)
	defer cancel()
	candidates, err := r.cfg.Indexer.Search(ctx, SearchQuery{Titles: titles, Attempt: job.AttemptNo, MediaType: job.MediaType, Season: *job.Season, Episode: *job.Episode, TargetQuality: job.TargetQuality, BySeason: first.packs() || len(needs) > 1,
		Receipt: func(id string, result bt.SearchResult) {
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
	sortCandidates(candidates)
	eligible := plan.filterCandidates(needs, titles, candidates)
	if err := r.assignFiles(ctx, &plan, needs, candidates, eligible, rejected); err != nil {
		return plan, err
	}
	plan.conclude()
	return plan, nil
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

func (r *Runner) assignFiles(ctx context.Context, p *searchPlan, needs []searchNeed, candidates []Candidate, eligible []int, rejected []store.RejectedDownload) error {
	var offers []pack.Offer
	positions := map[string]int{}
	selectionSupported := sync.OnceValue(func() bool {
		driver, ok := r.cfg.Adapter.(FileSelector)
		if !ok {
			return false
		}
		supported, err := driver.SelectionSupported(ctx)
		if err != nil {
			p.round.Partial = true
		}
		return err == nil && supported
	})
	retained := 0
	for rank, i := range eligible {
		if err := ctx.Err(); err != nil {
			return err
		}
		c := candidates[i]
		d := &p.round.Candidates[i]
		if rank >= maxManifests || retained >= maxRetainedMetadata {
			d.Reason = "search_budget"
			p.round.Partial = true
			continue
		}
		if err := r.cfg.Indexer.Hydrate(ctx, &c); err != nil || normalizeHydratedCandidate(&c) != nil {
			d.Reason = "hash_unknown"
			continue
		}
		if _, seen := positions[c.ExternalID]; seen {
			d.Reason = "duplicate_resource"
			continue
		}
		offer, err := r.manifestOffer(ctx, needs, &c, d, rejected, selectionSupported)
		if err != nil {
			return err
		}
		if len(offer.Files) > 0 {
			retained += len(c.Payload)
			positions[c.ExternalID] = i
			candidates[i] = c
			offers = append(offers, offer)
		}
	}
	p.allocate(offers, positions, candidates)
	return nil
}

func (r *Runner) manifestOffer(ctx context.Context, needs []searchNeed, c *Candidate, d *decision.Candidate, rejected []store.RejectedDownload, selectionSupported func() bool) (pack.Offer, error) {
	var offer pack.Offer
	first := needs[0]
	files, err := bt.TorrentManifest(c.Payload)
	if err != nil {
		d.Reason = "invalid_manifest"
		return offer, nil
	}
	if len(files) != 1 && !first.packs() {
		d.Reason = "not_single_episode"
		return offer, nil
	}
	computed, err := bt.InfoHashV1(c.Payload)
	if err != nil || computed != c.ExternalID {
		d.Reason = "hash_mismatch"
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
	d.Confirmed = make([]int, 0, len(identified))
	for ep := range identified {
		d.Confirmed = append(d.Confirmed, ep)
	}
	slices.Sort(d.Confirmed)
	c.Manifest, c.Selective = true, len(files) > 1
	offer = pack.Offer{Key: c.ExternalID, Files: map[int]pack.File{}, TotalFiles: len(files), Seeders: c.Seeders}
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
		previous := previousRejection(rejected, n.job.ID, ep, c.ExternalID, file.Name)
		switch {
		case !ok && invalid[ep] != "":
			d.Reasons[ep] = invalid[ep]
		case !ok:
			d.Reasons[ep] = "episode_absent_from_manifest"
		case file.Size > n.auth.config.MaxEpisodeBytes():
			d.Reasons[ep] = "size_over_cap"
		case !fileMeetsTarget(file.Name, n.job.TargetQuality):
			d.Reasons[ep] = "below_target_quality"
		case previous != "":
			d.Reasons[ep] = previous
		case c.Selective && !selectionSupported():
			d.Reasons[ep] = "file_selection_unavailable"
		default:
			offer.Files[ep] = file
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
				p.picks[ep] = fileChoice{candidate: candidates[i], file: file}
				d.Selected = append(d.Selected, ep)
			} else {
				d.Reasons[ep] = "covered_by_other_candidate"
			}
		}
		slices.Sort(d.Selected)
	}
}

func (plan *searchPlan) conclude() {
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
			if d.Reason == "hash_unknown" && d.Reasons[e.Episode] == "" {
				e.Reason = "hash_unknown"
				break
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
		return candidateFilterReason(c, titles, a.title.Year, *j.Season, *j.Episode, a.decision.MinQuality, j.TargetQuality, a.config)
	}
	if season, ok := bt.PackSeason(c.Title); !ok || (season != 0 && season != *j.Season) {
		return "wrong_coordinates"
	}
	if !bt.MatchesSeasonReleaseTitle(c.Title, titles, *j.Season) {
		return candidateFilterReason(c, titles, a.title.Year, *j.Season, *j.Episode, a.decision.MinQuality, j.TargetQuality, a.config)
	}
	if reason := candidateYearReason(c, titles, a.title.Year); reason != "" {
		return reason
	}
	return candidatePolicyReason(c, a.decision.MinQuality, j.TargetQuality, a.config.MaxPackBytes())
}

func fileMeetsTarget(name, target string) bool {
	filename := name[strings.LastIndex(name, "/")+1:]
	ok, _ := rules.MeetsQualityFloor(bt.ReleaseResolution(filename), target)
	return ok
}

func previousRejection(rejected []store.RejectedDownload, jobID int64, ep int, hash, name string) string {
	for _, reject := range rejected {
		if (reject.Reason == "invalid_media" || reject.JobID == jobID) && reject.Episode == ep && reject.Hash == hash && (name == "" || reject.Name == name) {
			if reject.Reason == "invalid_media" || reject.Reason == "verification" {
				return "verification_failed"
			}
			return reject.Reason
		}
	}
	return ""
}
