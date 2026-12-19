package main

// The round's bounded favorites-first catch-up pass.
//
// A title that already reached Available has no lifecycle transition to make, so
// `AdvanceAll` never revisits it — yet that is exactly the title whose new
// episodes need catching up. Favorites first, non-favorites still moving (one
// slot reserved whenever both groups have work), machinery shared with the
// backfill path, automatic routing still applied, streaming by default. A gone
// registered file is NOT rebuilt here: `rk library reconcile --apply --rebuild`
// owns that repair — rewriting behind the registry's back is how a library
// loses its provenance; the row is reported as needs-repair with its coordinates.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/events"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/pipeline"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// defaultMaintainLimit is the per-round catch-up budget: how many in-library
// titles one round revisits. It is a budget, not a cap on work per title (that
// is limits.max_episodes_per_title). 8 keeps a 15-minute timer cheap while a
// favorite's new episode still lands in the same round it appeared.
const defaultMaintainLimit = 8

// maintainSeason is the only season the pass maintains, matching `rk auto` and
// `rk episode backfill`: one season per round.
const maintainSeason = 1

// maintainOptions is the pass configuration.
type maintainOptions struct {
	// limit is the per-round title budget; 0 disables the pass.
	limit int
	// dryRun reports what would be caught up without writing any file.
	dryRun bool
}

// maintainCandidate is one in-library title plus the fact the scheduler needs.
type maintainCandidate struct {
	title     registry.Title
	favorited bool
}

// maintainer runs one maintenance pass against the wired stack.
type maintainer struct {
	stack *autoStack
	opts  maintainOptions
}

// newMaintainFunc wires the pass into the round. It returns nil when the pass is
// disabled or the stack cannot catch anything up (no media root/engine), so the
// round report then has no maintain section at all.
func newMaintainFunc(stack *autoStack, opts maintainOptions) pipeline.MaintainFunc {
	if stack == nil || stack.engine == nil || stack.store == nil || stack.materializer == nil || opts.limit <= 0 {
		return nil
	}
	runner := &maintainer{stack: stack, opts: opts}
	return runner.run
}

// run selects the window, then catches the titles up in order (favorites first).
func (m *maintainer) run(ctx context.Context) (*pipeline.MaintainReport, error) {
	report := &pipeline.MaintainReport{Limit: m.opts.limit, Season: maintainSeason}

	candidates, err := m.candidates(ctx)
	if err != nil {
		return nil, err
	}
	seed := m.roundSeed(ctx)
	favorites, others, deferred := pickMaintainWindow(candidates, m.opts.limit, seed)
	report.Favorites = len(favorites)
	report.Others = len(others)
	report.Deferred = deferred

	// Favorites first is the whole point; within each group the window already
	// rotated by seed.
	for _, candidate := range append(append([]maintainCandidate(nil), favorites...), others...) {
		row := m.maintainOne(ctx, candidate)
		report.Rows = append(report.Rows, row)
		report.Filled += row.Filled
		switch row.Action {
		case maintainActionApplied, maintainActionDryRun, maintainActionNotTV:
			// Filled is already folded in above; a dry run writes nothing.
		case maintainActionComplete:
			report.AlreadyComplete++
		case maintainActionNoSource:
			report.NoSource++
		case maintainActionNeedsRepair:
			report.NeedsRepair++
		case maintainActionFailed:
			report.Failed++
			if row.Detail != "" {
				// The rendered line keeps the JSON contract; the cause keeps
				// its chain so the round report can classify it (errors.Is).
				text := fmt.Sprintf("%d %s: %s", row.TMDBID, row.Name, row.Detail)
				var cause error
				if row.Cause != nil {
					cause = fmt.Errorf("%d %s: %w", row.TMDBID, row.Name, row.Cause)
				}
				report.RecordFailure(text, cause)
			}
		}
	}
	return report, nil
}

// Action strings of one maintenance row (stable: --json consumers branch on them).
const (
	maintainActionApplied     = backfillActionApplied
	maintainActionDryRun      = backfillActionDryRun
	maintainActionComplete    = backfillActionComplete
	maintainActionNoSource    = backfillActionNoSource
	maintainActionFailed      = backfillActionFailed
	maintainActionNotTV       = backfillActionNotTV
	maintainActionNeedsRepair = "needs-repair"
	// maintainActionDownloadRequired means the effective routing decision only
	// permits a landing channel; the catch-up reports it instead of downloading.
	maintainActionDownloadRequired = "download-required"
	// maintainActionBlocked means the routing decision left nothing to stream
	// (permission / quality floor / no candidate). The reason is in Detail.
	maintainActionBlocked = "blocked"
)

// candidates lists the in-library titles the pass may maintain: the same states
// `rk episode backfill` scans, because they are the ones that can be past
// Sourced with an incomplete season. Movies are dropped here (no episode
// coordinate; the backfill report still names them if a caller asks for one).
func (m *maintainer) candidates(ctx context.Context) ([]maintainCandidate, error) {
	favorites, err := m.stack.aux.FavoriteTitleIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("read favorites: %w", err)
	}
	seen := make(map[int64]struct{}, 64)
	candidates := make([]maintainCandidate, 0, len(favorites)+16)
	for _, state := range backfillStates {
		titles, listErr := m.stack.store.ListTitlesByState(ctx, state, 0)
		if listErr != nil {
			return nil, fmt.Errorf("list %s titles: %w", state, listErr)
		}
		for i := range titles {
			title := titles[i]
			if !strings.EqualFold(strings.TrimSpace(title.MediaType), "tv") {
				continue
			}
			if _, dup := seen[title.TMDBID]; dup {
				continue
			}
			seen[title.TMDBID] = struct{}{}
			_, favorited := favorites[title.TMDBID]
			candidates = append(candidates, maintainCandidate{title: title, favorited: favorited})
		}
	}
	return candidates, nil
}

// roundSeed is the rotation position: how many rounds this registry has already
// run. Same signal lifecycle uses (advanceRoundSeedValue), so the window moves
// on every round even when the head title never finishes.
func (m *maintainer) roundSeed(ctx context.Context) int {
	if m.stack.store == nil {
		return 0
	}
	rounds, err := m.stack.store.CountEventsByTopic(ctx, events.TopicAutomationRun)
	if err != nil || rounds < 0 {
		return 0
	}
	return rounds
}

// pickMaintainWindow splits candidates into the favorite and non-favorite parts
// of one budget, each rotated by seed.
//
// Bounded priority with a floor: favorites take as much of the budget as they
// have work for, except that one slot is left for a non-favorite when both groups
// exist and the budget is at least 2. A budget of 1 cannot give both, and the
// favorite wins — that is the documented priority.
func pickMaintainWindow(candidates []maintainCandidate, limit, seed int) (favorites, others []maintainCandidate, deferred int) {
	if limit <= 0 {
		return nil, nil, len(candidates)
	}
	favs := make([]maintainCandidate, 0, len(candidates))
	rest := make([]maintainCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.favorited {
			favs = append(favs, candidate)
		} else {
			rest = append(rest, candidate)
		}
	}
	// A budget of one with both groups present: alternate by round, favoring the
	// favorites 2:1 (favorite, favorite, non-favorite). The single slot cannot be
	// "favorite until nothing is left" — the starvation this pass must not
	// have — and pure alternation would not express the priority. Each
	// group's rotation advances by the number of rounds that group already had, so
	// a group's own head keeps moving without leaving gaps.
	if limit == 1 && len(favs) > 0 && len(rest) > 0 {
		othersBefore := seed / 3
		favoritesBefore := seed - othersBefore
		if seed%3 == 2 {
			if others := rotateSlice(rest, othersBefore, 1); len(others) == 1 {
				return nil, others, len(candidates) - 1
			}
		}
		if favorites := rotateSlice(favs, favoritesBefore, 1); len(favorites) == 1 {
			return favorites, nil, len(candidates) - 1
		}
	}

	favoriteQuota := len(favs)
	if favoriteQuota > limit {
		favoriteQuota = limit
	}
	if len(rest) > 0 && limit > 1 && favoriteQuota >= limit {
		favoriteQuota = limit - 1
	}
	if favoriteQuota > 0 {
		favorites = rotateSlice(favs, seed, favoriteQuota)
	}
	otherQuota := limit - len(favorites)
	if otherQuota > 0 && len(rest) > 0 {
		others = rotateSlice(rest, seed, otherQuota)
	}
	deferred = len(candidates) - len(favorites) - len(others)
	return favorites, others, deferred
}

func (m *maintainer) maintainOne(ctx context.Context, candidate maintainCandidate) pipeline.MaintainRow {
	title := candidate.title
	row := pipeline.MaintainRow{
		TMDBID:    title.TMDBID,
		Name:      autoDisplayName(&title),
		State:     string(title.State),
		Favorited: candidate.favorited,
	}

	// The reconcile owns a registered-but-missing file. Rewriting it here would be
	// the "blind rewrite" that loses provenance, so the pass reports the
	// coordinates and leaves the repair to `rk library reconcile --apply --rebuild`.
	repair, repairErr := missingArtifactEpisodes(ctx, m.stack, title.TMDBID)
	if repairErr != nil {
		row.Action = maintainActionFailed
		row.Detail = repairErr.Error()
		row.Cause = repairErr
		return row
	}
	if len(repair) > 0 {
		row.Action = maintainActionNeedsRepair
		row.RepairEpisodes = repair
		row.Detail = "registered file missing, use rk library reconcile --apply --rebuild"
		return row
	}

	// 2. Metadata half: what does the season have *now*? This is the round's own
	// implementation (TMDB list + episode table + per-title cap), so the catch-up
	// neither guesses nor keeps a second episode list.
	pending, metadataDetail, metadataVerified := m.refreshMetadata(ctx, &title)
	// Re-read: the metadata step registers new episodes (discovered) and refreshes
	// names, so the plan must see the post-refresh table.
	episodes, err := m.stack.store.ListEpisodes(ctx, title.TMDBID, maintainSeason, 0)
	if err != nil {
		row.Action = maintainActionFailed
		row.Detail = err.Error()
		row.Cause = err
		return row
	}

	artifacts, err := m.stack.store.ListArtifactsFiltered(ctx, store.ArtifactFilter{TMDBID: title.TMDBID})
	if err != nil {
		row.Action = maintainActionFailed
		row.Detail = err.Error()
		row.Cause = err
		return row
	}
	for _, e := range episodes {
		if e.Episode > 0 {
			pending[e.Episode] = true
		}
	}
	for _, a := range artifacts {
		if a.TMDBID != nil && *a.TMDBID == title.TMDBID && a.Season != nil && *a.Season == maintainSeason && a.Episode != nil {
			delete(pending, *a.Episode)
		}
	}
	missing := sortedEpisodeNumbers(pending)
	if !maintainNeedsWork(episodes, missing, m.stack.finder) {
		if !metadataVerified {
			row.Action = maintainActionFailed
			row.Detail = joinMaintainDetail("season list unavailable from TMDB, new episodes unknown", metadataDetail)
			return row
		}
		row.Action = maintainActionComplete
		row.Filled = 0
		row.StillMissing = 0
		row.Detail = joinMaintainDetail("all known episodes present", metadataDetail)
		return row
	}
	row.Missing = len(missing)
	row.MissingEpisodes = missing

	if m.opts.dryRun {
		row.Action = maintainActionDryRun
		row.StillMissing = len(missing)
		row.Detail = joinMaintainDetail(fmt.Sprintf("dry-run: %d missing files require source lookup", len(missing)), metadataDetail)
		return row
	}

	// 4. Source step: automatic (routing-aware), not RefreshSourcesManual.
	if _, sourceErr := m.stack.engine.RefreshSources(ctx, &title); sourceErr != nil {
		if errors.Is(sourceErr, lifecycle.ErrSourceLookup) {
			row.Action = maintainActionNoSource
			row.StillMissing = len(missing)
			row.Detail = joinMaintainDetail(sourceErr.Error(), metadataDetail)
			return row
		}
		row.Action = maintainActionFailed
		row.Detail = sourceErr.Error()
		row.Cause = sourceErr
		return row
	}

	// 5. Write step: decision-aware, create-only, never a download.
	outcome, reason, materializeErr := m.stack.engine.MaterializeMissingAuto(ctx, &title)
	if errors.Is(materializeErr, lifecycle.ErrMaintainDownloadRequired) {
		row.Action = maintainActionDownloadRequired
		row.StillMissing = len(missing)
		row.Detail = joinMaintainDetail("download-only route, use a regular round or manual command", metadataDetail)
		return row
	}
	if outcome != nil {
		if outcome.Failed != nil {
			row.FailedEpisode = outcome.Failed.Episode
		}
		if outcome.Unregistered != nil {
			row.Unregistered = []int{outcome.Unregistered.Episode}
		}
		row.Filled = len(outcome.Artifacts)
		row.FilledEpisodes = artifactEpisodeNumbers(outcome.Artifacts, maintainSeason)
		for _, refusal := range outcome.Refused {
			if refusal.Episode.Season == maintainSeason {
				row.RefusedEpisodes = append(row.RefusedEpisodes, refusal.Episode.Episode)
			}
		}
	}
	row.StillMissing = max(0, len(missing)-row.Filled)
	if len(row.RefusedEpisodes) > 0 && (materializeErr == nil || errors.Is(materializeErr, errStrmPathsOccupied)) {
		row.Action = maintainActionFailed
		row.Cause = &strmFailure{
			code:   "path_conflict",
			reason: fmt.Sprintf("episodes %s occupied, no overwrite", formatEpisodeNumbers(row.RefusedEpisodes)),
			next:   fmt.Sprintf("Preview rk library reconcile --title %d", title.TMDBID),
			cause:  store.ErrArtifactConflict,
		}
		row.Detail = row.Cause.Error()
		return row
	}
	if materializeErr != nil {
		row.Action = maintainActionFailed
		failure := describeStrmFailure(materializeErr, len(row.Unregistered) > 0)
		if row.FailedEpisode > 0 {
			failure.reason = outcome.Failed.String() + " " + failure.reason
		}
		if len(row.Unregistered) > 0 {
			failure.next = fmt.Sprintf("Check the registry and preview rk library reconcile --title %d", title.TMDBID)
		}
		row.Cause = failure
		row.Detail = failure.Error()
		return row
	}
	if reason != "" {
		row.Action = maintainActionBlocked
		row.StillMissing = len(missing)
		row.Detail = joinMaintainDetail("route disallows streaming (reason="+reason+"): "+outcome.Detail, metadataDetail)
		return row
	}
	row.Action = maintainActionApplied
	row.Detail = joinMaintainDetail(outcome.Detail, metadataDetail)
	if len(outcome.Artifacts) == 0 && len(outcome.Withdrawn) > 0 {
		// The gap is intentional, not "nobody carries it". Reporting
		// no-source here would send the operator to the wrong place.
		row.Action = maintainActionBlocked
		row.StillMissing = len(missing)
		row.Detail = joinMaintainDetail(fmt.Sprintf(
			"%d withdrawn episodes skipped, use rk library restore --apply to restore", len(outcome.Withdrawn)), metadataDetail)
		return row
	}
	if len(outcome.Artifacts) == 0 {
		// Nothing was written although work was planned: the remaining episodes have
		// no usable source row (nobody carries them right now). Say so instead of
		// reporting a silent success.
		row.Action = maintainActionNoSource
		row.Detail = joinMaintainDetail("no source for missing episodes"+nothingToWriteSuffix(outcome.Detail), metadataDetail)
	}
	return row
}

// refreshMetadata runs the round's metadata half for one title and returns the
// expected episode list.
//
// It is the finder's own expectedEpisodes step (TMDB season list → episode table
// → per-title cap), i.e. the same code a round uses; the catch-up only decides
// *when* it runs. A dry round uses a copy of the finder without the episode-table
// writer, exactly like `rk episode backfill --dry-run`.
func (m *maintainer) refreshMetadata(ctx context.Context, title *registry.Title) (map[int]bool, string, bool) {
	targets := map[int]bool{}
	if m.stack.finder == nil {
		return targets, "", false
	}
	finder := *m.stack.finder
	if m.opts.dryRun {
		finder.episodeRows = nil
	}
	var problems, notes []string
	episodes, verified := finder.expectedEpisodes(ctx, title, maintainSeason, &problems, &notes)
	for _, episode := range episodes {
		if episode.Number <= 0 {
			continue
		}
		targets[episode.Number] = true
	}
	detail := strings.Join(append(append([]string(nil), notes...), problems...), "; ")
	return targets, detail, verified
}

// maintainNeedsWork answers "is there something to fill?" from the registry view
// (post metadata refresh) plus the plan.
//
// A `missing` or `unverified` episode is NOT complete — upstream may
// carry it now, and a write-time failure may be transient — so those trigger a
// re-source. The only rows excluded are the ones the per-title cap deliberately
// marked missing (episode number beyond limits.max_episodes_per_title): they are a
// policy statement, not a content gap.
func maintainNeedsWork(episodes []registry.Episode, missing []int, finder *autoSourceFinder) bool {
	cap := 0
	if finder != nil {
		cap = finder.maxEpisodes
	}
	if len(episodes) == 0 {
		return true
	}
	for _, episode := range episodes {
		if cap > 0 && episode.Episode > cap {
			continue
		}
		if episode.State != nil && string(*episode.State) == store.EpisodeStateMaterialized {
			continue
		}
		// discovered / sourced / missing / unverified / NULL all count as work.
		return true
	}
	// The plan can know episodes the table does not (a metadata row that failed to
	// persist); trust it too.
	return len(missing) > 0
}

func joinMaintainDetail(parts ...string) string {
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			kept = append(kept, trimmed)
		}
	}
	return strings.Join(kept, "; ")
}

func nothingToWriteSuffix(detail string) string {
	if strings.TrimSpace(detail) == "" {
		return ""
	}
	return "(" + detail + ")"
}

func artifactEpisodeNumbers(artifacts []registry.Artifact, season int) []int {
	out := make([]int, 0, len(artifacts))
	for _, artifact := range artifacts {
		if artifact.Season == nil || artifact.Episode == nil {
			continue
		}
		if *artifact.Season != season || *artifact.Episode <= 0 {
			continue
		}
		out = append(out, *artifact.Episode)
	}
	sort.Ints(out)
	return out
}

// missingArtifactEpisodes returns the episode numbers whose artifact row exists
// but whose file cannot be read. An artifact without a path cannot be judged and
// is skipped (the registry audit reports those separately).
//
// Any stat failure counts: a missing file, a permission error and an unmounted
// root all mean "the registry claims a file this process cannot see", and none of
// them may be answered by rewriting the file here.
func missingArtifactEpisodes(ctx context.Context, stack *autoStack, tmdbID int64) ([]int, error) {
	artifacts, err := stack.aux.ListArtifactsByTitle(ctx, tmdbID)
	if err != nil {
		return nil, fmt.Errorf("read artifacts: %w", err)
	}
	missing := make([]int, 0, 2)
	for _, artifact := range artifacts {
		if artifact.Season == nil || artifact.Episode == nil {
			continue
		}
		if *artifact.Season != maintainSeason || *artifact.Episode <= 0 {
			continue
		}
		if artifact.Path == nil || strings.TrimSpace(*artifact.Path) == "" {
			continue
		}
		if _, statErr := os.Stat(strings.TrimSpace(*artifact.Path)); statErr != nil {
			missing = append(missing, *artifact.Episode)
		}
	}
	sort.Ints(missing)
	return missing, nil
}
