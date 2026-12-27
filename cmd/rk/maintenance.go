package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/events"
	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/pipeline"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
	"github.com/zhinengfan/reelkeeper/internal/tmdb"
)

const (
	defaultMaintainLimit = 8

	maintainMetadataLimit    = 2
	maintainMetadataInterval = time.Hour
)

type maintainOptions struct {
	limit  int
	dryRun bool
}

type maintainCandidate struct {
	title     registry.Title
	favorited bool
	season    int
	plan      *backfillPlan
	missing   []int
	last      int
}

func (c maintainCandidate) key() seasonKey {
	return seasonKey{c.title.TMDBID, c.season}
}

func (c *maintainCandidate) findGaps(cap int) {
	c.missing = nil
	for _, n := range sortedEpisodeNumbers(c.plan.episodes) {
		if (cap <= 0 || n <= cap) && c.plan.skip(n) == "" {
			c.missing = append(c.missing, n)
		}
	}
}

type maintainer struct {
	stack *autoStack
	opts  maintainOptions
	state *maintenanceState
}

func newMaintainFunc(stack *autoStack, opts maintainOptions) pipeline.MaintainFunc {
	if stack == nil || stack.engine == nil || stack.store == nil || stack.materializer == nil || opts.limit <= 0 {
		return nil
	}
	state := &stack.maintenance
	if opts.dryRun {
		state = &maintenanceState{now: state.now, dir: state.dir}
	}
	runner := &maintainer{stack: stack, opts: opts, state: state}
	return runner.run
}

func (m *maintainer) run(ctx context.Context) (*pipeline.MaintainReport, error) {
	report := &pipeline.MaintainReport{Limit: m.opts.limit, Reasons: map[string]int{}}
	seed := m.roundSeed(ctx)
	m.state.begin(seed)
	// A due metadata check does not end search backoff unless it changes the gaps.
	cooling := make(map[seasonKey]seasonHistory)
	pending, metadata, err := m.candidates(ctx, report, cooling)
	if err != nil {
		return nil, err
	}
	var checks []pipeline.MaintainRow
	for _, c := range oldestWindow(metadata, seed, maintainMetadataLimit) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		report.MetadataChecked++
		before := m.state.history[c.key()]
		idx := slices.IndexFunc(pending, func(p maintainCandidate) bool { return p.key() == c.key() })
		row := m.inspect(ctx, &c)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if row.Action == "" {
			if idx >= 0 {
				pending[idx] = c
				continue
			}
			if before.waiting(c, m.state.now(), m.state.recovered) {
				cooling[c.key()] = before
				continue
			}
			delete(cooling, c.key())
			pending = append(pending, c)
			continue
		}
		if len(c.missing) == 0 {
			delete(cooling, c.key())
			if idx >= 0 {
				pending = slices.Delete(pending, idx, idx+1)
			}
			m.repairs(ctx, c, &row, nil)
			m.record(c, &row)
		} else {
			// A failed metadata refresh must not replace the retry time
			// of an already known gap.
			before.metadataDue = m.state.now().Add(maintainMetadataInterval)
			m.state.remember(c.key(), before)
			row.RetryAt = &before.metadataDue
		}
		checks = append(checks, row)
	}
	for _, h := range cooling {
		recordCooling(report, 1, h.reason, h.retryAt, h.failed)
	}
	favorites, others, deferred := pickMaintainWindow(pending, m.opts.limit, seed)
	report.Deferred = deferred
	selected := append(favorites, others...)
	for i, c := range selected {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if blocker := m.sourceBlocker(); blocker != nil {
			left := len(selected) - i + report.Deferred
			recordCooling(report, left, blocker.Reason, blocker.RetryAt, true)
			report.Deferred = 0
			break
		}
		if c.favorited {
			report.Favorites++
		} else {
			report.Others++
		}
		row := m.maintainOne(ctx, c)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		m.record(c, &row)
		addMaintainRow(report, row)
	}
	for _, row := range checks {
		addMaintainRow(report, row)
	}
	for key, status := range m.state.sources {
		report.Sources = append(report.Sources, status)
		if status.RecoveredAt != nil {
			delete(m.state.sources, key)
		}
	}
	slices.SortFunc(report.Sources, func(a, b pipeline.MaintainSource) int { return strings.Compare(a.Source, b.Source) })
	return report, nil
}

func addMaintainRow(report *pipeline.MaintainReport, row pipeline.MaintainRow) {
	if len(report.Rows) == 0 {
		report.Season = row.Season
	} else if report.Season != row.Season {
		report.Season = 0
	}
	report.Rows = append(report.Rows, row)
	report.Filled += row.Filled
	if row.Reason != "" {
		report.Reasons[row.Reason]++
	}
	if len(row.RepairEpisodes) > 0 {
		report.NeedsRepair++
	}
	switch row.Action {
	case maintainActionComplete:
		report.AlreadyComplete++
	case maintainActionNoSource:
		report.NoSource++
	case maintainActionFailed:
		report.Failed++
		text := fmt.Sprintf("%d %s S%02d: %s", row.TMDBID, row.Name, row.Season, row.Detail)
		var cause error
		if row.Cause != nil {
			cause = fmt.Errorf("%d %s S%02d: %w", row.TMDBID, row.Name, row.Season, row.Cause)
		}
		report.RecordFailure(text, cause)
	}
}

// Inventory reads episodes, artifacts, favorites and active withdrawals in
// one transaction. Each title offers its least recently visited pending season.
func (m *maintainer) candidates(ctx context.Context, report *pipeline.MaintainReport, cooling map[seasonKey]seasonHistory) (pending, metadata []maintainCandidate, err error) {
	items, err := m.stack.store.Inventory(ctx, "", false)
	if err != nil {
		return nil, nil, fmt.Errorf("read maintenance inventory: %w", err)
	}
	planner := backfillRun{stack: m.stack, retry: true}
	now := m.state.now()
	for _, item := range items {
		inLibrary := item.State == registry.StateFinished || slices.Contains(backfillStates, item.State)
		if !inLibrary || item.TMDBID <= 0 || !strings.EqualFold(strings.TrimSpace(item.MediaType), "tv") {
			continue
		}
		if slices.ContainsFunc(item.Markers, func(w registry.Withdrawal) bool { return w.Scope == registry.WithdrawalScopeTitle }) {
			report.Reasons["withdrawn"]++
			continue
		}
		seasons := map[int]bool{}
		for _, e := range item.Episodes {
			if e.Season > 0 {
				seasons[e.Season] = true
			}
		}
		for _, a := range item.Artifacts {
			if a.Season != nil && *a.Season > 0 {
				seasons[*a.Season] = true
			}
		}
		if len(seasons) == 0 {
			seasons[1] = true
		}
		var active, due []maintainCandidate
		lastVisit := 0
		for _, season := range sortedEpisodeNumbers(seasons) {
			p := planner.plan(item, season)
			p.now = now
			c := maintainCandidate{
				title:  registry.Title{TMDBID: item.TMDBID, MediaType: item.MediaType, State: item.State, NameZH: item.NameZH, NameEN: item.NameEN, Year: item.Year},
				season: season, plan: p, favorited: item.Favorited != nil && *item.Favorited,
			}
			c.findGaps(m.stack.materializer.maxEpisodes)
			h := m.state.history[c.key()]
			c.last = h.last
			lastVisit = max(lastVisit, h.last)
			if h.waiting(c, now, m.state.recovered) {
				if h.recheckMetadata(now) {
					cooling[c.key()] = h
					due = append(due, c)
					continue
				}
				recordCooling(report, 1, h.reason, h.retryAt, h.failed)
				continue
			}
			if len(c.missing) > 0 {
				active = append(active, c)
			} else if !now.Before(h.metadataDue) {
				due = append(due, c)
			}
		}
		if len(active) > 0 {
			next := oldestWindow(active, m.state.round-1, 1)[0]
			next.last = lastVisit
			pending = append(pending, next)
			if m.state.history[next.key()].recheckMetadata(now) {
				metadata = append(metadata, next)
			}
		} else if len(due) > 0 {
			metadata = append(metadata, oldestWindow(due, m.state.round-1, 1)...)
		}
	}
	return pending, metadata, nil
}

// A fresh one-shot process rotates by the persisted round count. A running
// server also favors work that has waited longer as the backlog changes.
func oldestWindow(items []maintainCandidate, seed, quota int) []maintainCandidate {
	if len(items) <= quota {
		return items
	}
	start := rotationStart(len(items), seed, quota)
	ordered := append(slices.Clone(items[start:]), items[:start]...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].last < ordered[j].last })
	return ordered[:quota]
}

// Action strings of one maintenance row (stable: --json consumers branch on them).
const (
	maintainActionApplied     = backfillActionApplied
	maintainActionDryRun      = backfillActionDryRun
	maintainActionComplete    = backfillActionComplete
	maintainActionNoSource    = backfillActionNoSource
	maintainActionFailed      = backfillActionFailed
	maintainActionNeedsRepair = "needs-repair"
	// maintainActionDownloadRequired means the effective routing decision only
	// permits a landing channel; the catch-up reports it instead of downloading.
	maintainActionDownloadRequired = "download-required"
	// maintainActionBlocked means the routing decision left nothing to stream
	// (permission / quality floor / no candidate). The reason is in Detail.
	maintainActionBlocked = "blocked"
)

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
// exist and the budget is at least 2. A single slot alternates 2:1.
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
	if limit == 1 && len(favs) > 0 && len(rest) > 0 {
		othersBefore := seed / 3
		if seed%3 == 2 {
			return nil, oldestWindow(rest, othersBefore, 1), len(candidates) - 1
		}
		return oldestWindow(favs, seed-othersBefore, 1), nil, len(candidates) - 1
	}

	favoriteQuota := min(len(favs), limit)
	if len(rest) > 0 && limit > 1 && favoriteQuota >= limit {
		favoriteQuota = limit - 1
	}
	if favoriteQuota > 0 {
		favorites = oldestWindow(favs, seed, favoriteQuota)
	}
	otherQuota := limit - len(favorites)
	if otherQuota > 0 && len(rest) > 0 {
		others = oldestWindow(rest, seed, otherQuota)
	}
	deferred = len(candidates) - len(favorites) - len(others)
	return favorites, others, deferred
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

func (c maintainCandidate) row() pipeline.MaintainRow {
	return pipeline.MaintainRow{
		TMDBID: c.title.TMDBID, Name: autoDisplayName(&c.title), State: string(c.title.State),
		Season: c.season, Favorited: c.favorited, MissingEpisodes: c.missing, Missing: len(c.missing), StillMissing: len(c.missing),
	}
}

func failMaintain(row *pipeline.MaintainRow, stage, reason, detail, next string, err error) {
	row.Stage, row.Reason, row.Next = stage, reason, next
	row.Action = maintainActionFailed
	row.Cause = &strmFailure{code: reason, reason: detail, next: next, cause: err}
	row.Detail = row.Cause.Error()
}

func (m *maintainer) inspect(ctx context.Context, c *maintainCandidate) pipeline.MaintainRow {
	row := c.row()
	if m.stack.finder == nil || m.stack.finder.episodeList == nil {
		failMaintain(&row, "metadata", "disabled", "no source finder configured", "Configure an enabled CMS source", lifecycle.ErrNoSourceFinder)
		return row
	}
	finder := *m.stack.finder
	finder.backfill = c.plan
	finder.warnf = nil
	if m.opts.dryRun {
		finder.episodeRows = nil
	}
	episodes, err := finder.episodeList.EpisodesOfSeason(ctx, row.TMDBID, c.season)
	if tmdb.RequiresAuthorization(err) {
		row.Action, row.Stage, row.Reason = maintainActionBlocked, "metadata", "access_denied"
		row.Detail = "TMDB metadata requires authorization"
		row.Next = "Check TMDB credentials and reload the configuration"
		return row
	}
	if err != nil || len(episodes) == 0 {
		reason := "metadata_missing"
		if errors.Is(err, context.DeadlineExceeded) {
			reason = "metadata_timeout"
		} else if err != nil {
			reason = "metadata_unavailable"
		}
		failMaintain(&row, "metadata", reason, "season list unavailable from TMDB, new episodes unknown", "Check the season metadata and TMDB access", err)
		return row
	}
	var notes, problems []string
	finder.registerEpisodes(ctx, &c.title, c.season, episodes, &problems, &notes)
	if len(problems) > 0 {
		failMaintain(&row, "metadata", "registry", "could not register episode metadata", "Check registry access", nil)
		return row
	}
	h := m.state.history[c.key()]
	h.metadataDue = m.state.now().Add(maintainMetadataInterval)
	m.state.remember(c.key(), h)
	c.findGaps(finder.maxEpisodes)
	if len(c.missing) == 0 {
		row = c.row()
		row.Action, row.Detail = maintainActionComplete, "no eligible gaps after metadata refresh"
	}
	return row
}

func (m *maintainer) repairs(ctx context.Context, c maintainCandidate, row *pipeline.MaintainRow, outcome *lifecycle.MaterializationOutcome) {
	if len(c.plan.have) == 0 {
		return
	}
	missing := map[int]bool{}
	if outcome != nil && (len(outcome.Pending) > 0 || len(outcome.Conflicts) > 0) {
		// The publication guard already checked the registered paths.
		for _, conflict := range outcome.Conflicts {
			ref := conflict.Episode
			if ref.Season == c.season && !c.plan.withdrawn[ref.Episode] {
				missing[ref.Episode] = true
			}
		}
	} else {
		artifacts, err := m.stack.aux.ListArtifactsByTitle(ctx, row.TMDBID)
		if err != nil {
			failMaintain(row, "inventory", "registry", "cannot read registered files", "Check registry access", err)
			return
		}
		for _, a := range artifacts {
			if a.Season == nil || *a.Season != c.season || a.Episode == nil || *a.Episode <= 0 || c.plan.withdrawn[*a.Episode] {
				continue
			}
			if a.Path != nil {
				if info, err := os.Lstat(*a.Path); err == nil && info.Mode().IsRegular() {
					continue
				}
			}
			missing[*a.Episode] = true
		}
	}
	if len(missing) == 0 {
		return
	}
	row.RepairEpisodes = sortedEpisodeNumbers(missing)
	if row.Action == maintainActionComplete || (row.Action == maintainActionApplied && row.Reason == "") {
		row.Action = maintainActionNeedsRepair
		row.Stage, row.Reason = "inventory", "needs_repair"
		row.Next = "Preview rk library reconcile before any rebuild"
	}
	row.Detail += ". Registered file missing. Preview rk library reconcile before any rebuild"
}

func (m *maintainer) maintainOne(ctx context.Context, c maintainCandidate) pipeline.MaintainRow {
	row := c.row()
	if m.opts.dryRun {
		row.Action = maintainActionDryRun
		row.Detail = fmt.Sprintf("dry-run: %d missing files require source lookup", row.Missing)
		m.repairs(ctx, c, &row, nil)
		return row
	}
	if m.stack.finder == nil || len(m.stack.finder.sites) == 0 {
		row.Action, row.Stage, row.Reason = maintainActionBlocked, "search", "disabled"
		row.Detail = "stream search has no enabled CMS source"
		row.Next = "Configure an enabled CMS source"
		return row
	}
	title, err := m.stack.store.GetTitle(ctx, row.TMDBID)
	if err != nil {
		failMaintain(&row, "inventory", "registry", "cannot read title for routing", "Check registry access", err)
		return row
	}
	row.Name = autoDisplayName(title)
	if row.Name == "" {
		failMaintain(&row, "metadata", "metadata_missing", "title has no searchable name", "Check the title metadata", nil)
		return row
	}
	finder := lifecycle.SourceFinderFunc(func(ctx context.Context, req lifecycle.SourceRequest) (*lifecycle.SourceResult, error) {
		return m.lookup(ctx, c, req, &row)
	})
	outcome, reason, err := m.stack.engine.RefreshMissingAuto(ctx, title, finder)
	if outcome != nil {
		if outcome.Failed != nil {
			row.FailedEpisode = outcome.Failed.Episode
		}
		if outcome.Unregistered != nil {
			row.Unregistered = []int{outcome.Unregistered.Episode}
		}
		row.FilledEpisodes = artifactEpisodeNumbers(outcome.Artifacts, c.season)
		row.Filled = len(row.FilledEpisodes)
		row.StillMissing = max(0, row.Missing-row.Filled)
		for _, ref := range outcome.Unverified {
			if ref.Season == c.season {
				row.Unverified = append(row.Unverified, ref.Episode)
			}
		}
		slices.Sort(row.Unverified)
		for _, refusal := range outcome.Refused {
			if refusal.Episode.Season == c.season {
				row.RefusedEpisodes = append(row.RefusedEpisodes, refusal.Episode.Episode)
			}
		}
	}
	switch {
	case errors.Is(err, lifecycle.ErrSourceLookup):
		next := "Check source health and retry time"
		if row.Reason == "access_denied" {
			next = "Check source credentials and reload the configuration"
		}
		failMaintain(&row, "search", row.Reason, "no CMS source completed the search", next, err)
	case errors.Is(err, lifecycle.ErrMaintainDownloadRequired):
		row.Action, row.Stage, row.Reason = maintainActionDownloadRequired, "route", "permission"
		row.Detail = "download-only route, automatic catch-up only writes streams"
		row.Next = "Check the effective streaming rule"
	case len(row.RefusedEpisodes) > 0 && (err == nil || errors.Is(err, errStrmPathsOccupied)):
		failMaintain(&row, "publish", "path_conflict", fmt.Sprintf("episodes %s occupied, no overwrite", formatEpisodeNumbers(row.RefusedEpisodes)), fmt.Sprintf("Preview rk library reconcile --title %d", row.TMDBID), store.ErrArtifactConflict)
	case err != nil:
		maintainFailure(&row, err)
	case reason == lifecycle.ReasonNoCandidate:
		if row.Reason != "" {
			row.Action = maintainActionBlocked
			row.Detail = "no eligible CMS result from the responding sources"
			row.Next = "Check source health and episode selection"
			break
		}
		row.Action, row.Stage, row.Reason = maintainActionNoSource, "search", "no_result"
		row.Detail = "no eligible CMS result for missing episodes"
		row.Next = "Wait for the next search or check source coverage"
	case reason != "":
		row.Action, row.Stage, row.Reason = maintainActionBlocked, "route", reason
		row.Detail = outcome.Detail
		row.Next = "Check the effective streaming rule"
	case row.Filled == 0 && len(outcome.Withdrawn) > 0:
		row.Action, row.Stage, row.Reason = maintainActionBlocked, "publish", "withdrawn"
		row.Detail = "withdrawn before publication"
	case row.Filled == 0:
		row.Action, row.Stage, row.Reason = maintainActionComplete, "inventory", ""
		row.Detail = "already registered before publication"
		row.StillMissing = 0
	default:
		row.Action = maintainActionApplied
		row.Detail = fmt.Sprintf("created %d streaming files", row.Filled)
		switch {
		case len(row.Unverified) > 0:
			row.Stage, row.Reason = "verify", "verification"
			row.Detail += ". Playback verification failed for episodes " + formatEpisodeNumbers(row.Unverified)
			row.Next = "Check episode mapping and playlist availability"
		case outcome.Remaining > 0:
			row.Stage, row.Reason = "publish", "episode_budget"
			row.Next = "Remaining episodes will be considered in a later round"
		case row.StillMissing > 0 && row.Reason == "":
			row.Stage, row.Reason = "search", "partial_no_result"
			row.Next = "Check source coverage for the remaining episodes"
		}
	}
	m.repairs(ctx, c, &row, outcome)
	return row
}

func (m *maintainer) lookup(ctx context.Context, c maintainCandidate, req lifecycle.SourceRequest, row *pipeline.MaintainRow) (*lifecycle.SourceResult, error) {
	result := &lifecycle.SourceResult{}
	if !req.Route.Allows(rules.SourceKindCMS) {
		return result, nil
	}
	finder := *m.stack.finder
	finder.backfill = c.plan
	var hits []cmsSearchHit
	var failures []error
	for _, probe := range finder.searchCMS(ctx, row.Name, c.season) {
		hits = append(hits, probe.hits...)
		if probe.err != nil {
			failures = append(failures, probe.err)
			if row.Reason == "" || probe.reason == "timeout" {
				row.Stage, row.Reason = "search", probe.reason
			}
		}
	}
	if len(failures) == len(finder.sites) {
		return nil, errors.Join(failures...)
	}
	if len(failures) > 0 {
		row.Reason = "partial_" + row.Reason
	}
	if len(hits) == 0 {
		return result, nil
	}
	episodes := make([]tmdb.Episode, 0, len(c.missing))
	for _, n := range c.missing {
		ep := tmdb.Episode{Number: n}
		if date := c.plan.episodes[n].AirDate; date != nil {
			ep.AirDate = *date
		}
		episodes = append(episodes, ep)
	}
	var notes, problems []string
	result.Sources = finder.cmsEpisodeSources(ctx, req, hits, episodes, c.season, m.state.now().Unix(), &notes, &problems)
	if len(result.Sources) == 0 && len(problems) > 0 && row.Reason == "" {
		row.Stage, row.Reason = "search", "selection_rejected"
	}
	return result, nil
}

func maintainFailure(row *pipeline.MaintainRow, err error) {
	switch {
	case errors.Is(err, libraryfile.ErrRootChanged), errors.Is(err, errStrmRoot) && !strmPermissionDenied(err):
		failMaintain(row, "publish", "media_root", "cannot access media root", "Check the media directory and mount", err)
	case len(row.Unregistered) > 0 || errors.Is(err, errStrmPublish) || strmPermissionDenied(err) || errors.Is(err, store.ErrArtifactConflict):
		failure := describeStrmFailure(err, len(row.Unregistered) > 0)
		row.Stage = "publish"
		if len(row.Unregistered) > 0 {
			row.Stage = "register"
			failure.next = fmt.Sprintf("Check the registry and preview rk library reconcile --title %d", row.TMDBID)
		}
		if row.FailedEpisode > 0 {
			ref := lifecycle.EpisodeRef{Season: row.Season, Episode: row.FailedEpisode}
			failure.reason = ref.String() + " " + failure.reason
		}
		row.Action, row.Reason, row.Cause, row.Next, row.Detail = maintainActionFailed, failure.code, failure, failure.next, failure.Error()
	case errors.Is(err, errStrmPreflight):
		failMaintain(row, "verify", "preflight", "L0 preflight failed", "Check the playback URL and title identity", err)
	case errors.Is(err, errStrmVerification), errors.Is(err, errStrmValidation):
		failMaintain(row, "verify", "verification", "playback verification failed", "Check episode mapping and playlist availability", err)
	case errors.Is(err, errStrmNoSource), errors.Is(err, lifecycle.ErrNoArtifacts):
		failMaintain(row, "search", "no_usable_source", "no playable CMS source", "Check the episode and source selection", err)
	case errors.Is(err, context.DeadlineExceeded):
		failMaintain(row, "maintenance", "timeout", "maintenance timed out", "Check availability and retry", err)
	default:
		failMaintain(row, "register", "registry", "cannot read or update the registry", "Check registry access and episode records", err)
	}
}
