package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// backfillStates are the lifecycle states whose titles may be stuck on a single
// episode. Watching is included on purpose: the show the user is actually
// following is the one that most needs its remaining episodes. Sourced /
// Materialized are included because a batch-limited round (--episode-batch) can
// leave a title there with only part of the season on disk.
var backfillStates = []registry.State{
	registry.StateAvailable,
	registry.StateWatching,
	registry.StateMaterialized,
	registry.StateSourced,
}

// Actions reported for one title. They are stable strings because --json
// consumers branch on them.
const (
	backfillActionDryRun   = "dry-run"          // preview only: nothing written
	backfillActionApplied  = "applied"          // the missing episodes were written
	backfillActionComplete = "already-complete" // every known episode has a file
	backfillActionNoSource = "no-source"        // no usable source (or no source for the gap)
	backfillActionFailed   = "failed"           // a real failure (registry / materializer)
	backfillActionNotTV    = "skipped-not-tv"   // movies have no season
)

// episodeBackfillOptions holds the flags of "rk episode backfill".
type episodeBackfillOptions struct {
	title       string
	retry       bool
	verbose     bool
	dryRun      bool
	apply       bool
	limit       int
	season      int
	sourcesPath string
	mediaRoot   string
	serveURL    string
	tmdbBase    string
}

// newEpisodeBackfillCmd builds "rk episode backfill".
func newEpisodeBackfillCmd(global *globalOptions) *cobra.Command {
	opts := &episodeBackfillOptions{dryRun: true, season: 1}
	cmd := &cobra.Command{
		Use:   "backfill",
		Args:  cobra.NoArgs,
		Short: "Preview missing season 1 episodes using CMS",
		Long: `Check Available, Watching, Materialized and Sourced titles without changing title state.
Skip registered, withdrawn and unaired episodes. Try unknown air dates.
By default, search untracked titles and pending episodes.
--title or --retry-missing also retries missing, unverified and unregistered materialized episodes.
Preview searches CMS online without writing files or records. Use --apply to verify and publish.
Existing files are preserved. Preview mismatches with rk library reconcile.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runEpisodeBackfill(cmd, global, opts)
		},
	}
	cmd.Flags().StringVar(&opts.title, "title", "", "Exact Chinese or English title or positive TMDB ID, including retries")
	cmd.Flags().BoolVarP(&opts.verbose, "verbose", "v", false, "Show every title and episode")
	cmd.Flags().BoolVar(&opts.retry, "retry-missing", false, "Retry missing, unverified and unregistered materialized episodes")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", true, "Preview without writing")
	cmd.Flags().BoolVar(&opts.apply, "apply", false, "Verify and publish missing episodes")
	cmd.Flags().IntVar(&opts.limit, "limit", 0, "Title limit excluding complete shows (0 for unlimited)")
	cmd.Flags().IntVar(&opts.season, "season", 1, "Season number (only season 1 is supported)")
	cmd.Flags().StringVar(&opts.sourcesPath, "sources", "",
		sourcesHelp)
	cmd.Flags().StringVar(&opts.mediaRoot, "media-root", "",
		"NAS-local absolute media root (default fntv.media_root)")
	cmd.Flags().StringVar(&opts.serveURL, "serve-url", "", serveURLHelp+". A sample from the registry is for reference only and is never probed or adopted")
	cmd.Flags().StringVar(&opts.tmdbBase, "tmdb-base", "", "TMDB API base URL")
	return cmd
}

// runEpisodeBackfill executes the command and renders its report.
func runEpisodeBackfill(cmd *cobra.Command, global *globalOptions, opts *episodeBackfillOptions) error {
	if opts.apply && cmd.Flags().Changed("dry-run") && opts.dryRun {
		return invalidArgument("episode backfill: choose either --apply or --dry-run")
	}
	if opts.limit < 0 {
		return invalidArgument("episode backfill: --limit %d cannot be negative", opts.limit)
	}
	if opts.season != 1 {
		return invalidArgument("episode backfill: only --season 1 is supported")
	}
	opts.title = strings.TrimSpace(opts.title)
	if cmd.Flags().Changed("title") && opts.title == "" {
		return invalidArgument("--title cannot be empty")
	}
	ctx := cmd.Context()
	apply := opts.apply

	stack, err := newAutoStack(global, autoBuildOptions{
		sourcesPath:     opts.sourcesPath,
		mediaRoot:       opts.mediaRoot,
		serveURL:        opts.serveURL,
		backfill:        true,
		exclusiveCreate: true,
		dryRun:          !apply,
		tmdbBase:        opts.tmdbBase,
		timeout:         autoSourceTimeout,
		warnf: func(format string, args ...any) {
			fmt.Fprintf(cmd.ErrOrStderr(), "warn: "+format+"\n", args...)
		},
		infof: func(string, ...any) {},
	})
	if err != nil {
		return fmt.Errorf("episode backfill: %w", err)
	}
	defer stack.Close()

	if stack.materializer == nil {
		return invalidArgument("episode backfill: set --media-root or fntv.media_root")
	}
	if stack.finder == nil {
		return invalidArgument("episode backfill: no usable CMS sites in sources.yaml")
	}

	stack.materializer.rootGuard, err = libraryfile.NewRootGuard(stack.materializer.mediaRoot)
	if err != nil {
		if strmPermissionDenied(err) {
			return fmt.Errorf("media root permission denied. %s", strmPermissionHint)
		}
		return fmt.Errorf("media root unavailable: %w", err)
	}
	items, err := stack.store.Inventory(ctx, opts.title, false)
	if err != nil {
		return fmt.Errorf("episode backfill: %w", err)
	}
	runner := backfillRun{stack: stack, apply: apply, limit: opts.limit, retry: opts.retry || opts.title != ""}
	report := runner.run(ctx, items)
	if opts.title != "" && report.Matched == 0 {
		return invalidArgument("--title did not match an eligible title (positive ID, states %s)", backfillStateNames())
	}
	if !apply && !stack.materializer.serveURL.Valid {
		m := stack.materializer
		report.Warnings = append(report.Warnings, "--apply will fail: "+m.serveURL.rejection("episode backfill")+m.serveURL.sampleHint(ctx, stack.store, m.mediaRoot, ""))
	}
	if global != nil && global.json {
		err = encodeJSON(cmd.OutOrStdout(), report)
	} else {
		err = renderEpisodeBackfillReport(cmd.OutOrStdout(), cmd.ErrOrStderr(), report, opts.verbose)
	}
	if err == nil && apply && report.Failed > 0 {
		return fmt.Errorf("backfill failed for %d titles, see episode details", report.Failed)
	}
	return err
}

func backfillStateNames() []string {
	names := make([]string, 0, len(backfillStates))
	for _, state := range backfillStates {
		names = append(names, string(state))
	}
	return names
}

type backfillRun struct {
	stack        *autoStack
	apply, retry bool
	limit        int
}

type backfillEpisode struct {
	Code    string `json:"error_code,omitempty"`
	Next    string `json:"next_action,omitempty"`
	Episode int    `json:"episode"`
	Status  string `json:"status"`
	Reason  string `json:"reason"`
}

type backfillPlan struct {
	store           *store.Store
	id              int64
	episodes        map[int]registry.Episode
	have, withdrawn map[int]bool
	blocked, retry  bool
	now             time.Time
	results         map[int]backfillEpisode
}

func (r *backfillRun) plan(item store.InventoryItem, season int) *backfillPlan {
	p := &backfillPlan{
		store: r.stack.store, id: item.TMDBID, retry: r.retry, now: time.Now(),
		episodes: map[int]registry.Episode{}, have: map[int]bool{},
		withdrawn: map[int]bool{}, results: map[int]backfillEpisode{},
	}
	for _, m := range item.Markers {
		k := m.Key()
		if k.Scope == registry.WithdrawalScopeTitle {
			p.blocked = true
		} else if k.Season == season {
			p.withdrawn[k.Episode] = true
		}
	}
	for _, g := range item.Artifacts {
		if g.Season != nil && *g.Season == season && g.Episode != nil && *g.Episode > 0 {
			p.have[*g.Episode] = true
		}
	}
	for _, e := range item.Episodes {
		if e.Season == season && e.Episode > 0 {
			p.episodes[e.Episode] = e
		}
	}
	return p
}

func (p *backfillPlan) availability(n int) string {
	return store.AssessEpisode(p.episodes[n], p.have[n], p.blocked || p.withdrawn[n], p.now).Availability
}

func (p *backfillPlan) skip(n int) string {
	e := p.episodes[n]
	switch p.availability(n) {
	case "withdrawn":
		return "withdrawn"
	case "registered":
		return "already registered"
	case "unaired":
		return "unaired"
	}
	if !p.retry && e.State != nil {
		switch *e.State {
		case store.EpisodeStateMissing, store.EpisodeStateUnverified, store.EpisodeStateMaterialized:
			return string(*e.State) + " without a registered file, use --retry-missing"
		}
	}
	return ""
}

func (p *backfillPlan) pathConflict(ctx context.Context, path string) (bool, error) {
	rows, err := p.store.ListArtifactsByPath(ctx, path)
	if err != nil || len(rows) > 0 {
		return len(rows) > 0, err
	}
	_, err = os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}

const strmPermissionHint = "Check process permissions and ACLs. Run rk library check-write with the same configuration and --subdir for an existing directory"

func strmPermissionDenied(err error) bool {
	return errors.Is(err, libraryfile.ErrStrmPermission) || errors.Is(err, os.ErrPermission)
}

type strmFailure struct {
	code, reason, next string
	cause              error
}

func (e *strmFailure) Error() string { return e.reason + ". " + e.next }
func (e *strmFailure) Unwrap() error { return e.cause }

func describeStrmFailure(err error, published bool) *strmFailure {
	e := &strmFailure{code: "write", reason: "write failed", next: "Check the media directory and registry before retrying", cause: err}
	switch {
	case published:
		e.code = "registration"
		e.reason = "published but registration failed"
		if errors.Is(err, store.ErrMaterializedState) {
			e.code = "episode_state"
			e.reason = "published but episode update failed, registration rolled back"
		}
		e.next = "Check the registry and preview rk library reconcile"
	case strmPermissionDenied(err):
		e.code = "permission"
		e.reason = "permission denied"
		e.next = strmPermissionHint
	case errors.Is(err, store.ErrArtifactConflict):
		e.code = "path_conflict"
		e.reason = "path conflict, no overwrite. Check rk library reconcile"
		e.next = "rk library reconcile"
	}
	if detail := libraryfile.StrmDiagnostics(err); detail != "" {
		e.reason += ". " + detail
	}
	return e
}

func (p *backfillPlan) fail(n int, err error, published bool) {
	failure := describeStrmFailure(err, published)
	status := "failed"
	if published {
		status = "published-unregistered"
	} else if failure.code == "path_conflict" {
		status = "refused"
	}
	p.results[n] = backfillEpisode{Episode: n, Status: status, Code: failure.code, Reason: failure.reason, Next: failure.next}
}

func (p *backfillPlan) recheck(ctx context.Context, n int) (string, error) {
	e, err := p.store.GetEpisode(ctx, p.id, 1, n)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	has, err := p.store.HasEpisodeArtifact(ctx, p.id, 1, n)
	if err != nil {
		return "", err
	}
	p.episodes[n] = e
	p.have[n] = has
	return p.skip(n), nil
}

func (p *backfillPlan) needsWork() bool {
	if p.blocked {
		return false
	}
	for n := range p.episodes {
		if p.skip(n) == "" {
			return true
		}
	}
	return len(p.episodes) == 0
}

func (p *backfillPlan) record(n int, status, reason string) {
	p.results[n] = backfillEpisode{Episode: n, Status: status, Reason: reason}
}

func (r *backfillRun) run(ctx context.Context, items []store.InventoryItem) *episodeBackfillReport {
	report := &episodeBackfillReport{DryRun: !r.apply, Season: 1, States: backfillStateNames(), Limit: r.limit, Rows: []episodeBackfillTitle{}}
	for _, item := range items {
		if item.TMDBID <= 0 || !slices.Contains(backfillStates, item.State) {
			continue
		}
		report.Matched++
		title := registry.Title{
			TMDBID: item.TMDBID, MediaType: item.MediaType, NameZH: item.NameZH, NameEN: item.NameEN,
			Origin: item.Origin, Year: item.Year, State: item.State,
		}
		row := newBackfillRow(title)
		if title.MediaType != "tv" {
			row.Action = backfillActionNotTV
			row.Detail = "backfill supports TV only"
			report.extend(row)
			report.Skipped++
			continue
		}
		p := r.plan(item, 1)
		var result *lifecycle.SourceResult
		var err error
		if p.needsWork() {
			if r.limit > 0 && report.Processed >= r.limit {
				report.Remaining++
				continue
			}
			report.Processed++
			r.stack.finder.backfill = p
			result, row.Detail, err = r.sourceStep(ctx, &title)
		} else {
			report.Skipped++
		}
		only := p.selectEpisodes(ctx, &row, result, &title, r.stack.materializer)
		if err == nil && len(only) > 0 && r.apply {
			r.stack.materializer.backfill = p
			var outcome *lifecycle.MaterializationOutcome
			outcome, err = r.stack.engine.MaterializeMissing(ctx, &title, only...)
			if outcome != nil {
				if outcome.Failed != nil {
					p.fail(outcome.Failed.Episode, err, outcome.Unregistered != nil)
					row.FailedEpisode = outcome.Failed.Episode
				}
				for _, c := range outcome.Conflicts {
					if c.Episode.Season == 1 && p.results[c.Episode.Episode].Status == "planned" {
						p.fail(c.Episode.Episode, store.ErrArtifactConflict, false)
					}
				}
				for _, a := range outcome.Artifacts {
					p.record(*a.Episode, "filled", "published strm")
				}
				for _, ref := range outcome.Withdrawn {
					p.withdrawn[ref.Episode] = true
					p.record(ref.Episode, "skipped", "withdrawn before write")
				}
				for _, ref := range outcome.Existing {
					if ref.Season == 1 && p.results[ref.Episode].Status == "planned" {
						p.have[ref.Episode] = true
						p.record(ref.Episode, "skipped", "registered before write")
					}
				}
			}
		}
		p.finish(&row, err, r.apply)
		report.extend(row)

	}
	return report
}

func sortedEpisodeNumbers[T any](set map[int]T) []int {
	numbers := make([]int, 0, len(set))
	for n := range set {
		numbers = append(numbers, n)
	}
	sort.Ints(numbers)
	return numbers
}

func quotePath(path string) string {
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

func (p *backfillPlan) selectEpisodes(ctx context.Context, row *episodeBackfillTitle, result *lifecycle.SourceResult, title *registry.Title, m *autoMaterializer) []lifecycle.EpisodeRef {
	sourced := map[int]bool{}
	if result != nil {
		for _, c := range result.Sources {
			if c.Kind == "cms" && c.Season != nil && *c.Season == 1 && c.Episode != nil && *c.Episode > 0 && (c.Alive == nil || *c.Alive) {
				sourced[*c.Episode] = true
			}
		}
	}
	targets := map[int]bool{}
	for n := range p.have {
		targets[n] = true
	}
	for n := range p.episodes {
		targets[n] = true
	}
	for n := range sourced {
		targets[n] = true
	}
	numbers := sortedEpisodeNumbers(targets)
	row.Target = len(numbers)
	row.Have = len(p.have)
	var only []lifecycle.EpisodeRef
	for _, n := range numbers {
		reason := p.skip(n)
		if p.availability(n) == "missing" {
			row.MissingEpisodes = append(row.MissingEpisodes, n)
		}
		switch {
		case reason != "":
			p.record(n, "skipped", reason)
		case result == nil:
			p.record(n, "failed", "source search incomplete")
		case !sourced[n]:
			p.record(n, "no-source", "no CMS source this round")
			row.NoSourceEpisodes = append(row.NoSourceEpisodes, n)
		default:
			path, err := libraryfile.ExpectedStrmPath(m.mediaRoot, title, 1, n)
			if err != nil {
				p.record(n, "failed", "cannot determine path, check the media root and title")
				continue
			}
			parent, err := m.strmPolicy.Preflight(m.rootGuard, filepath.Dir(path))
			if err != nil {
				failure := describeStrmFailure(err, false)
				if failure.code == "write" {
					failure.reason = "unsafe or unavailable parent directory"
					failure.next = "Check the media root, directory type and symlink targets"
				}
				if rel, e := filepath.Rel(m.rootGuard.Real(), parent); failure.code == "permission" && e == nil && filepath.IsLocal(rel) && rel != "." {
					failure.next = fmt.Sprintf("rk library check-write --media-root %s --subdir %s", quotePath(m.mediaRoot), quotePath(rel))
				}
				p.results[n] = backfillEpisode{Episode: n, Status: "blocked", Code: failure.code, Reason: failure.reason, Next: failure.next}
				continue
			}
			conflict, err := p.pathConflict(ctx, path)
			if err != nil {
				p.fail(n, err, false)
				continue
			}
			if conflict {
				p.fail(n, store.ErrArtifactConflict, false)
				continue
			}
			row.PlannedEpisodes = append(row.PlannedEpisodes, n)
			p.record(n, "planned", "CMS source found, pending verification")
			only = append(only, lifecycle.EpisodeRef{Season: 1, Episode: n})
		}
	}
	row.Missing = len(row.MissingEpisodes)
	row.Fillable = len(only)
	row.NoSource = len(row.NoSourceEpisodes)
	return only
}

func (p *backfillPlan) finish(row *episodeBackfillTitle, err error, apply bool) {
	numbers := sortedEpisodeNumbers(p.results)
	for _, n := range numbers {
		e := p.results[n]
		if e.Status == "planned" && apply {
			e.Status = "not-attempted"
			e.Reason = "write not attempted"
			row.NotAttempted = append(row.NotAttempted, n)
			row.Action = backfillActionFailed
		}
		switch p.availability(n) {
		case "unaired":
			row.Unaired = append(row.Unaired, n)
		case "withdrawn":
			row.Withdrawn = append(row.Withdrawn, n)
		}
		switch e.Status {
		case "filled":
			row.FilledEpisodes = append(row.FilledEpisodes, n)
		case "refused":
			row.Refused = append(row.Refused, e)
		case "unverified":
			e.Code = "verification"
			e.Next = "Check CMS sources and playback URL before retrying"
			row.Unverified = append(row.Unverified, e)
		case "published-unregistered":
			row.Unregistered = append(row.Unregistered, n)
			row.Action = backfillActionFailed
		case "failed", "blocked":
			row.Action = backfillActionFailed
		}
		row.Episodes = append(row.Episodes, e)
	}
	row.Filled = len(row.FilledEpisodes)
	for _, n := range row.MissingEpisodes {
		if p.results[n].Status != "filled" && p.availability(n) == "missing" {
			row.StillMissing++
			row.RemainingEpisodes = append(row.RemainingEpisodes, n)
		}
	}
	switch {
	case err != nil || row.Action == backfillActionFailed || len(row.Refused)+len(row.Unverified) > 0:
		row.Action = backfillActionFailed
		row.Detail = "incomplete, see episode details"
		if row.FailedEpisode != 0 {
			row.Detail += fmt.Sprintf(", stopped at S01E%02d", row.FailedEpisode)
		} else if err != nil && len(row.Unverified) == 0 {
			row.Detail += ", check sources, registry and media directory"
		}
	case row.Filled > 0:
		row.Action = backfillActionApplied
	case row.Fillable > 0 && !apply:
		row.Action = backfillActionDryRun
	case row.NoSource > 0 || !p.blocked && len(p.episodes) == 0 && row.Fillable == 0:
		if len(p.episodes) == 0 {
			row.Detail = "Season 1 list unavailable, completeness unknown. " + row.Detail
		}
		row.Action = backfillActionNoSource
	case p.blocked:
		row.Action = "skipped"
		row.Detail = "title withdrawn"
	case row.Target == row.Have && len(p.episodes) > 0 && len(p.withdrawn) == 0:
		row.Action = backfillActionComplete
		row.Detail = "all known episodes registered"
	default:
		row.Action = "skipped"
		row.Detail = "no eligible episodes"
	}
}

func (r *episodeBackfillReport) extend(row episodeBackfillTitle) {
	r.Rows = append(r.Rows, row)
	r.Planned += row.Fillable
	r.Filled += row.Filled
	r.StillMissing += row.StillMissing
	if row.Action == backfillActionFailed {
		r.Failed++
		r.Errors = append(r.Errors, fmt.Sprintf("%d %s: %s", row.TMDBID, row.Name, row.Detail))
	}
}

// sourceStep runs the source planner for one title.
//
// Apply mode goes through Engine.RefreshSourcesManual — the source step of a
// round (finder + source rows), minus the state transition and minus the routing
// rule's channel policy: a manual repair asks "what can serve the missing
// episodes", and a `prefer: [bt]` rule must not make it find nothing. Dry-run calls the
// same finder with its episode-table writer removed: instance state (what TMDB
// says, which site serves which episode) is computed by the same code, but the
// preview writes neither the episode table nor any file.
func (r *backfillRun) sourceStep(ctx context.Context, title *registry.Title) (*lifecycle.SourceResult, string, error) {
	if r.apply {
		outcome, err := r.stack.engine.RefreshSourcesManual(ctx, title)
		if err != nil {
			if errors.Is(err, lifecycle.ErrSourceLookup) {
				return &lifecycle.SourceResult{}, "no usable CMS source this round", nil
			}
			return nil, "", err
		}
		result := outcome.Result
		if result == nil {
			result = &lifecycle.SourceResult{}
		}
		return result, "", nil
	}

	finder := *r.stack.finder
	finder.episodeRows = nil
	result, err := finder.FindSources(ctx, lifecycle.SourceRequest{
		Title: title, Year: autoTitleYear(title), Unrestricted: true,
	})
	if err != nil {
		return &lifecycle.SourceResult{}, "source search failed, check CMS settings and network", nil
	}
	if result == nil {
		result = &lifecycle.SourceResult{}
	}
	return result, "", nil
}

// newBackfillRow seeds the identity fields of one report row.
func newBackfillRow(title registry.Title) episodeBackfillTitle {
	return episodeBackfillTitle{
		TMDBID: title.TMDBID,
		Name:   autoDisplayName(&title),
		Year:   autoTitleYear(&title),
		State:  string(title.State),
	}
}

// episodeBackfillTitle is one show in the report. The five numbers are
// Target / Have / Missing / Filled / StillMissing; the episode lists are the
// evidence behind them.
type episodeBackfillTitle struct {
	PlannedEpisodes   []int             `json:"planned_episodes,omitempty"`
	Unaired           []int             `json:"unaired_episodes,omitempty"`
	Withdrawn         []int             `json:"withdrawn_episodes,omitempty"`
	FailedEpisode     int               `json:"failed_episode,omitempty"`
	Unregistered      []int             `json:"published_unregistered,omitempty"`
	NotAttempted      []int             `json:"not_attempted,omitempty"`
	RemainingEpisodes []int             `json:"remaining_episodes,omitempty"`
	Episodes          []backfillEpisode `json:"episodes,omitempty"`
	Refused           []backfillEpisode `json:"refused,omitempty"`
	Unverified        []backfillEpisode `json:"unverified,omitempty"`
	TMDBID            int64             `json:"tmdb_id"`
	Name              string            `json:"name"`
	Year              int               `json:"year,omitempty"`
	State             string            `json:"state"`
	Action            string            `json:"action"`
	Target            int               `json:"target"`
	Have              int               `json:"have"`
	Missing           int               `json:"missing"`
	Filled            int               `json:"filled"`
	StillMissing      int               `json:"still_missing"`
	Fillable          int               `json:"fillable"`
	NoSource          int               `json:"no_source"`
	MissingEpisodes   []int             `json:"missing_episodes,omitempty"`
	FilledEpisodes    []int             `json:"filled_episodes,omitempty"`
	NoSourceEpisodes  []int             `json:"no_source_episodes,omitempty"`
	Detail            string            `json:"detail,omitempty"`
}

// episodeBackfillReport is the --json document (and the source of the human
// table). TitlesRemaining is the answer to "how much is left for the next run?"
// when --limit split the work.
type episodeBackfillReport struct {
	Planned      int                    `json:"episodes_planned"`
	Warnings     []string               `json:"warnings,omitempty"`
	DryRun       bool                   `json:"dry_run"`
	Season       int                    `json:"season"`
	States       []string               `json:"states"`
	Limit        int                    `json:"limit"`
	Matched      int                    `json:"titles_matched"`
	Processed    int                    `json:"titles_processed"`
	Skipped      int                    `json:"titles_skipped"`
	Remaining    int                    `json:"titles_remaining"`
	Failed       int                    `json:"titles_failed"`
	Filled       int                    `json:"episodes_filled"`
	StillMissing int                    `json:"episodes_still_missing"`
	Rows         []episodeBackfillTitle `json:"titles"`
	Errors       []string               `json:"errors,omitempty"`
}

func renderEpisodeBackfillReport(out, diagnostics io.Writer, report *episodeBackfillReport, verbose bool) error {
	for _, warning := range report.Warnings {
		fmt.Fprintln(diagnostics, "warn:", warning)
	}
	mode := fmt.Sprintf("dry-run planned=%d", report.Planned)
	if !report.DryRun {
		mode = fmt.Sprintf("apply planned=%d written=%d remaining-episodes=%d", report.Planned, report.Filled, report.StillMissing)
	}
	fmt.Fprintf(out, "backfill: %s matched=%d processed=%d skipped=%d deferred=%d failed=%d\n", mode, report.Matched, report.Processed, report.Skipped, report.Remaining, report.Failed)
	for _, row := range report.Rows {
		if !verbose && (row.Action == "skipped" || row.Action == backfillActionComplete || row.Action == backfillActionNotTV) {
			continue
		}
		line := fmt.Sprintf("  %d %s (%d) %s registered=%d/%d", row.TMDBID, row.Name, row.Year, row.Action, row.Have, row.Target)
		add := func(label string, nums []int) {
			if len(nums) > 0 {
				line += "  " + label + "=" + formatEpisodeNumbers(nums)
			}
		}
		add("plan", row.PlannedEpisodes)
		if !report.DryRun {
			add("written", row.FilledEpisodes)
			add("remaining", row.RemainingEpisodes)
			add("published-unregistered", row.Unregistered)
			add("not-attempted", row.NotAttempted)
		}
		add("unaired", row.Unaired)
		add("no-source", row.NoSourceEpisodes)
		add("withdrawn", row.Withdrawn)
		fmt.Fprintln(out, line)
		lastHint := ""
		for _, e := range row.Episodes {
			switch e.Status {
			case "skipped", "planned", "filled", "no-source":
				if !verbose {
					continue
				}
			}
			fmt.Fprintf(out, "    S01E%02d %s %s\n", e.Episode, e.Status, e.Reason)
			if e.Next != "" && e.Next != lastHint && !strings.Contains(e.Reason, e.Next) {
				lastHint = e.Next
				fmt.Fprintln(diagnostics, "hint:", e.Next)
			}
		}
		if row.Detail != "" && (verbose || row.FailedEpisode != 0 || row.Action == backfillActionNoSource || len(row.Episodes) == 0) {
			fmt.Fprintln(out, "   ", row.Detail)
		}
	}
	if report.DryRun && report.Planned > 0 {
		fmt.Fprintln(diagnostics, "hint: use --apply to publish")
	}
	return nil
}
