// Package pipeline is the orchestrator of registry.ValidTransition: one call strings discovery, matching,
// source lookup, materialization and the optimistic Available step together. Design rules inherited from
// the architecture: the state machine lives in internal/lifecycle — the pipeline never moves a title
// itself, it only decides which round calls AdvanceAll and when the round is done; one failure never
// aborts the round (a title whose match or source lookup fails is counted in RunReport.Failed and the
// rest keeps going — §5.3: the platform runs with no AI and with a half-broken source table); events
// are written exactly once, by store.TransitionTitle, and the runner adds only the two things the store
// cannot know: title.discovered for rows a discovery round just inserted, and automation.run closing
// the round.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/events"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// Options controls one round of `rk auto`.
type Options struct {
	// Discover runs one discovery round before advancing. The round still runs
	// when discovery fails; the failure is reported.
	Discover bool
	// MatchLimit caps how many titles may be matched in this round. 0 = no cap.
	// Once it is reached the round stops opening new passes; titles already in
	// Matched keep flowing towards Available in the same passes.
	MatchLimit int
	// AdvanceLimit caps how many state transitions one round may perform. 0 = no
	// cap. It is checked between passes, so the pass that crosses the cap still
	// completes: stopping mid-pass would leave a title in Sourced with its strm
	// already written.
	AdvanceLimit int
	// DryRun reports what would happen and writes nothing at all: no discovery
	// rows, no transitions, no events.
	DryRun bool
}

// DiscoveredTitle is one title a discovery round inserted, as the runner needs
// it to write the title.discovered event.
type DiscoveredTitle struct {
	TMDBID int64
	Name   string
	Source string
}

// Discovery is one discovery round's result.
type Discovery struct {
	// New is how many title rows were inserted.
	New int
	// Added describes those rows so the runner can emit title.discovered. It may
	// be shorter than New; a missing entry only means a missing event.
	Added []DiscoveredTitle
	// Failures carries one message per candidate whose fact rows could not be
	// written this round. The discoverer isolates them per candidate so one bad
	// row never aborts the round; the runner puts each message into the round's
	// report (RunReport.Errors and the automation.run payload). A fact that only
	// reaches the discoverer's log is a fact the JSON round report never sees.
	Failures []string
}

// DiscoverFunc pulls one round of candidates. A failure is collected in
// RunReport.Errors and the round continues, so adapters must not return an error
// for a single bad source: internal/discover already isolates per-source
// failures in its RunResult.
type DiscoverFunc func(ctx context.Context) (Discovery, error)

// Store is the registry surface the runner needs. *store.Store satisfies it.
type Store interface {
	ListTitlesByState(ctx context.Context, state registry.State, limit int) ([]registry.Title, error)
	AppendEvent(ctx context.Context, topic string, payload any) error
}

// Config wires the runner. The capability callbacks (matcher, source finder,
// materializer) live in the lifecycle.Engine, not here: `rk auto` and the serve
// timer must build exactly the same engine.
type Config struct {
	Store    Store
	Engine   *lifecycle.Engine
	Discover DiscoverFunc
	// Maintain runs the round's bounded maintenance pass after
	// the advance passes: the favorites-first catch-up over titles that are
	// already in the library. It is wired by `rk auto` (which owns the budget and
	// the catch-up machinery), so internal/pipeline never learns how episodes are
	// fetched or written. nil = this build/round has no maintenance pass, and the
	// round behaves exactly as it did before.
	Maintain MaintainFunc
	// Now is injectable for tests; nil means time.Now.
	Now func() time.Time
}

// MaintainFunc is one maintenance pass. A nil report with a nil error means
// "nothing to do" and is reported as no maintain section.
type MaintainFunc func(ctx context.Context) (*MaintainReport, error)

// MaintainReport is the maintenance pass of one round (the `maintain` object of
// the run report and of `rk auto --json`). It is deliberately separate from the
// lifecycle counters: maintenance never writes title.state, it fills missing
// episodes of titles that are already Available/Watching.
type MaintainReport struct {
	// Limit is the title budget. Metadata checks have a separate budget.
	Limit int `json:"limit"`
	// Season is omitted when rows cover more than one season.
	Season int `json:"season,omitempty"`
	// Favorites and Others are how many titles of each group this pass picked;
	// Deferred is how many candidates the budget did not reach.
	Favorites       int              `json:"favorites"`
	Others          int              `json:"others"`
	Deferred        int              `json:"deferred"`
	MetadataChecked int              `json:"metadata_checked,omitempty"`
	Cooling         int              `json:"cooling,omitempty"`
	Reasons         map[string]int   `json:"reasons,omitempty"`
	Sources         []MaintainSource `json:"sources,omitempty"`
	// Filled is the number of episodes written (streams, not downloads).
	Filled int `json:"filled"`
	// AlreadyComplete counts titles whose known episodes all have a file (no
	// source lookup was spent on them).
	AlreadyComplete int `json:"already_complete"`
	// NoSource counts titles whose gap nobody currently serves.
	NoSource int `json:"no_source"`
	// NeedsRepair counts titles whose registered file is gone: the catch-up does
	// NOT rewrite those (that is `rk library reconcile`), it reports
	// them so the operator can run the explicit repair.
	NeedsRepair int `json:"needs_repair"`
	Failed      int `json:"failed"`
	// Rows is one entry per title the pass touched, in the order it ran them
	// (favorites first).
	Rows []MaintainRow `json:"titles,omitempty"`
	// Errors are per-title failures; one bad title never stops the pass.
	Errors []string `json:"errors,omitempty"`
	// Failures carries the same per-title failures as Errors with their error
	// chains intact, so a caller can classify them with errors.Is. Entry i pairs
	// with Errors[i]; a nil entry means the pass only had prose for that title.
	// Not serialized: the JSON contract keeps Errors' string shape.
	Failures []error `json:"-"`
}

// RecordFailure appends one per-title failure: the rendered line goes to Errors
// (the JSON contract), the cause — when the pass had one — goes to Failures
// with its chain intact. The two slices stay index-aligned, so a nil Failures
// entry means the pass only had prose for that title.
func (r *MaintainReport) RecordFailure(text string, cause error) {
	r.Errors = append(r.Errors, text)
	r.Failures = append(r.Failures, cause)
}

// MaintainSource summarizes a source once per pass, including recovery.
type MaintainSource struct {
	Source      string     `json:"source"`
	Reason      string     `json:"reason,omitempty"`
	Failures    int        `json:"consecutive_failures"`
	LastAttempt time.Time  `json:"last_attempt"`
	RetryAt     *time.Time `json:"next_attempt_at,omitempty"`
	RecoveredAt *time.Time `json:"recovered_at,omitempty"`
}

// MaintainRow is one season of a title in the maintenance pass.
type MaintainRow struct {
	Season    int        `json:"season,omitempty"`
	Stage     string     `json:"stage,omitempty"`
	Reason    string     `json:"reason,omitempty"`
	RetryAt   *time.Time `json:"next_attempt_at,omitempty"`
	Next      string     `json:"next_action,omitempty"`
	TMDBID    int64      `json:"tmdb_id"`
	Name      string     `json:"name"`
	State     string     `json:"state,omitempty"`
	Favorited bool       `json:"favorited,omitempty"`
	// Action is one of: applied | dry-run | already-complete | no-source |
	// needs-repair | download-required | blocked | failed.
	Action          string `json:"action"`
	Missing         int    `json:"missing,omitempty"`
	Filled          int    `json:"filled"`
	StillMissing    int    `json:"still_missing"`
	MissingEpisodes []int  `json:"missing_episodes,omitempty"`
	FilledEpisodes  []int  `json:"filled_episodes,omitempty"`
	Unverified      []int  `json:"unverified,omitempty"`
	RefusedEpisodes []int  `json:"refused_episodes,omitempty"`
	FailedEpisode   int    `json:"failed_episode,omitempty"`
	Unregistered    []int  `json:"published_unregistered,omitempty"`
	// RepairEpisodes lists the coordinates whose registered file is missing
	// (reconcile repair input).
	RepairEpisodes []int  `json:"repair_episodes,omitempty"`
	Detail         string `json:"detail,omitempty"`
	// Cause is the structured error behind a failed row's Detail; nil when the
	// failure is prose only. It carries the chain so the round report can
	// classify the failure with errors.Is. Not serialized.
	Cause error `json:"-"`
}

// Runner executes `rk auto` rounds.
type Runner struct {
	cfg Config
}

// defaultPasses is how many AdvanceAll passes one round may run. The longest
// chain a round can walk is Discovered→Matched→Sourced→Materialized→Available
// (4 moves), so 6 leaves headroom for Watching without letting a pathological
// registry spin forever.
const defaultPasses = 6

// Sentinel errors for structural misconfiguration. Everything that can happen to
// a single title is reported in RunReport instead.
var (
	ErrNoEngine     = errors.New("pipeline: lifecycle engine is not configured")
	ErrNoStore      = errors.New("pipeline: store is not configured")
	ErrNoDiscoverer = errors.New("pipeline: discovery requested but no discoverer is configured")
)

// RunReport is the outcome of one round.
type RunReport struct {
	Discovered   int   `json:"discovered"`
	Matched      int   `json:"matched"`
	Sourced      int   `json:"sourced"`
	Materialized int   `json:"materialized"`
	Available    int   `json:"available"`
	Failed       int   `json:"failed"`
	Passes       int   `json:"passes"`
	DurationMS   int64 `json:"duration_ms"`
	DryRun       bool  `json:"dry_run,omitempty"`

	// Skipped counts distinct titles whose step was a deliberate skip (the
	// matcher cache remembered a transient failure from earlier in this round),
	// not a failure. A title that failed earlier in the round and was skipped in
	// a later pass appears in both Failed and Skipped: it did fail, and the skip
	// is what saved the retry.
	Skipped int `json:"skipped"`
	// Deferred counts titles that existed but the per-round budget did not reach
	// in the last AdvanceAll pass; they wait for the cursor to come around in a
	// later round. It is a snapshot of the last pass, not a sum over passes.
	Deferred int `json:"deferred"`
	// Maintain is the round's favorites-first catch-up pass. Absent when the
	// build/round has no maintenance pass wired.
	Maintain *MaintainReport `json:"maintain,omitempty"`

	// Reasons counts blocked/annotated titles by their machine-readable
	// disposition (lifecycle.ReasonPermission / ReasonRulesUnverified / ReasonQuality /
	// ReasonQualityUnproven / ReasonNoCandidate / ReasonFailed / ReasonExistingTask /
	// ReasonChannelUnsupported / ReasonTransferPending). Each title is
	// counted once per round, like Failed. It answers "why did nothing happen"
	// without parsing step prose: a permission block is a rules.yaml edit, an empty
	// candidate set needs different sources.
	Reasons map[string]int `json:"reasons,omitempty"`
	// Visited is how many distinct titles Advance touched in this round. A round
	// with a backlog and a small --advance-limit reports a small Visited on
	// purpose, so "nothing happened" is no longer indistinguishable from "the
	// same seven rows were retried again".
	Visited int `json:"visited"`
	// Advance is the per-state rotation detail of the last pass: total/picked/
	// deferred/cursor explain why these rows and not others were sampled.
	Advance *lifecycle.AdvanceStats `json:"advance,omitempty"`

	// Steps is the full log of what Advance reported, in execution order. A
	// title that failed in several passes appears once per pass.
	Steps []lifecycle.Step `json:"steps"`
	// Errors holds one error per failed title (plus discovery/recording
	// failures), never an aggregate that hides which title broke.
	Errors []error `json:"-"`
	// ErrorMessages is the JSON form of Errors; the slice above cannot be
	// marshalled usefully (error is an interface).
	ErrorMessages []string `json:"errors,omitempty"`
}

// addError records one failure and keeps the JSON view in sync.
func (r *RunReport) addError(err error) {
	if err == nil {
		return
	}
	r.Errors = append(r.Errors, err)
	r.ErrorMessages = append(r.ErrorMessages, err.Error())
}

// DiscoveredEvent is the payload of title.discovered. The field names match
// store's transition payload so consumers can parse the whole chain with one
// shape; tmdb_id is the temporary negative id that discovery assigned.
type DiscoveredEvent struct {
	TMDBID int64  `json:"tmdb_id"`
	From   string `json:"from"`
	To     string `json:"to"`
	Source string `json:"source,omitempty"`
	Name   string `json:"name,omitempty"`
}

// AutomationRun is the payload of automation.run.
type AutomationRun struct {
	At           int64    `json:"at"`
	DurationMS   int64    `json:"duration_ms"`
	Discovered   int      `json:"discovered"`
	Matched      int      `json:"matched"`
	Sourced      int      `json:"sourced"`
	Materialized int      `json:"materialized"`
	Available    int      `json:"available"`
	Failed       int      `json:"failed"`
	Passes       int      `json:"passes"`
	Errors       []string `json:"errors,omitempty"`
	// Reasons mirrors RunReport.Reasons: the round's blocked dispositions by
	// machine-readable reason (lifecycle.Reason*). Additive to the payload.
	Reasons map[string]int `json:"reasons,omitempty"`
}

// New builds a Runner. A nil engine makes RunOnce return ErrNoEngine; it does
// not panic, because the serve timer is built from configuration that may be
// incomplete.
func New(cfg Config) *Runner {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Runner{cfg: cfg}
}

// RunOnce executes exactly one round:
//
//  1. optional discovery (one pipeline run, per-source failures isolated there);
//  2. title.discovered for every newly inserted row;
//  3. AdvanceAll passes until nothing moves, a cap is reached or the context
//     ends — each pass moves every title at most one step;
//  4. the optional maintenance pass: favorites first, bounded,
//     filling missing episodes of titles that are already in the library;
//  5. automation.run, recording duration and counts.
//
// A returned error means the round could not run at all (no engine). Every
// per-title failure is in the report instead, so a caller can log and exit 0.
func (r *Runner) RunOnce(ctx context.Context, opts Options) (*RunReport, error) {
	if r == nil || r.cfg.Engine == nil {
		return nil, ErrNoEngine
	}
	// One round gets one id: every structured line the round writes (lifecycle
	// steps, the maintenance pass) carries it, so a round is reconstructable
	// from the log alone. A caller that stamped the round first (the `rk auto`
	// entry point, so its executor advance shares the id) keeps its id.
	ctx, _ = rklog.EnsureRound(ctx)
	started := r.cfg.Now()
	report := &RunReport{Steps: make([]lifecycle.Step, 0), DryRun: opts.DryRun}

	if opts.Discover {
		r.discover(ctx, opts, report)
	}

	if opts.DryRun {
		if err := r.plan(ctx, report); err != nil {
			report.addError(err)
		}
	} else {
		r.advance(ctx, opts, report)
	}
	// The maintenance pass runs in both modes: its own dry-run flag decides
	// whether it writes, and a dry round still answers "what would be caught up".
	r.maintain(ctx, report)
	if !opts.DryRun {
		r.recordAutomation(ctx, report, started)
	}

	report.DurationMS = r.cfg.Now().Sub(started).Milliseconds()
	return report, nil
}

// discover runs one discovery round and records title.discovered for the rows it
// inserted. A discovery failure is data, not a fatal error.
func (r *Runner) discover(ctx context.Context, opts Options, report *RunReport) {
	if r.cfg.Discover == nil {
		report.addError(ErrNoDiscoverer)
		return
	}
	result, err := r.cfg.Discover(ctx)
	report.Discovered = result.New
	if err != nil {
		report.addError(fmt.Errorf("discover: %w", err))
	}
	// Candidate-level write failures were isolated so the round could continue;
	// they are data too and belong in the report (and in the automation.run
	// payload built from ErrorMessages), not only in the discoverer's log.
	for _, message := range result.Failures {
		report.addError(errors.New(message))
	}
	if opts.DryRun || r.cfg.Store == nil {
		return
	}
	for _, added := range result.Added {
		payload := DiscoveredEvent{
			TMDBID: added.TMDBID,
			From:   "",
			To:     registry.StateDiscovered.String(),
			Source: added.Source,
			Name:   added.Name,
		}
		if err := r.cfg.Store.AppendEvent(ctx, events.TopicTitleDiscovered, payload); err != nil {
			report.addError(fmt.Errorf("record %s for title %d: %w",
				events.TopicTitleDiscovered, added.TMDBID, err))
		}
	}
}

// maintain runs the round's bounded maintenance pass.
//
// It is deliberately outside the state machine: a title that is already
// Available/Watching has no transition to make, yet it is exactly the title
// whose new episodes need catching up. A failure is recorded in
// the report and never stops the round; a canceled context skips the pass.
func (r *Runner) maintain(ctx context.Context, report *RunReport) {
	if r.cfg.Maintain == nil {
		return
	}
	if err := ctx.Err(); err != nil {
		return
	}
	maintained, err := r.cfg.Maintain(ctx)
	if err != nil {
		report.addError(fmt.Errorf("maintain: %w", err))
		r.logMaintain(ctx, nil, fmt.Errorf("maintain: %w", err))
		return
	}
	report.Maintain = maintained
	if maintained != nil {
		for i, message := range maintained.Errors {
			// A structured cause keeps its chain (errors.Is works on the round
			// report); prose-only failures enter as data.
			if i < len(maintained.Failures) && maintained.Failures[i] != nil {
				report.addError(maintained.Failures[i])
				continue
			}
			report.addError(errors.New(message))
		}
	}
	r.logMaintain(ctx, maintained, nil)
}

// logMaintain writes one structured line per maintenance pass: the round's
// catch-up budget and its disposition counts, so a round is reconstructable
// from the log alone without the JSON report. The pass failing, or any title
// failing inside it — a per-title error counts even when the Failed counter
// itself stayed 0 — is a warn.
func (r *Runner) logMaintain(ctx context.Context, maintained *MaintainReport, err error) {
	fields := map[string]any{}
	if round := rklog.RoundFrom(ctx); round != "" {
		fields["round"] = round
	}
	if maintained != nil {
		fields["limit"] = maintained.Limit
		fields["favorites"] = maintained.Favorites
		fields["others"] = maintained.Others
		fields["deferred"] = maintained.Deferred
		fields["filled"] = maintained.Filled
		fields["already_complete"] = maintained.AlreadyComplete
		fields["no_source"] = maintained.NoSource
		fields["needs_repair"] = maintained.NeedsRepair
		fields["metadata_checked"] = maintained.MetadataChecked
		fields["cooling"] = maintained.Cooling
		if len(maintained.Reasons) > 0 {
			fields["reasons"] = maintained.Reasons
		}
		if len(maintained.Sources) > 0 {
			fields["sources"] = maintained.Sources
		}
		fields["failed"] = maintained.Failed
	}
	if err != nil {
		fields["error"] = rklog.Redact(err.Error())
		rklog.Default().Warn("pipeline.maintain", fields)
		return
	}
	if maintained != nil && (maintained.Failed > 0 || len(maintained.Errors) > 0) {
		rklog.Default().Warn("pipeline.maintain", fields)
		return
	}
	rklog.Default().Info("pipeline.maintain", fields)
}

// advance runs AdvanceAll passes until the registry stops moving.
//
// Counting rules:
//   - Matched/Sourced/Materialized/Available count each (title, target state)
//     once per round, so a title that a later pass merely re-reports (the
//     matcher already moved it in an earlier pass) is not counted twice.
//   - Failed counts each title once per round, though its blocked step is logged
//     on every pass.
func (r *Runner) advance(ctx context.Context, opts Options, report *RunReport) {
	counted := make(map[string]struct{})
	failed := make(map[int64]struct{})
	skipped := make(map[int64]struct{})
	visited := make(map[int64]struct{})
	reasoned := make(map[int64]struct{})
	transitions := 0

	for pass := 0; pass < defaultPasses; pass++ {
		if err := ctx.Err(); err != nil {
			report.addError(err)
			break
		}
		remaining := 0
		if opts.AdvanceLimit > 0 {
			remaining = opts.AdvanceLimit - transitions
		}
		remainingMatches := 0
		if opts.MatchLimit > 0 {
			remainingMatches = opts.MatchLimit - report.Matched
		}
		steps, stats, err := r.cfg.Engine.AdvanceAllWithMatchLimit(rklog.WithPass(ctx, pass), remaining, remainingMatches)
		if err == nil || len(steps) > 0 {
			report.Passes++
			report.Deferred = stats.Deferred
			report.Advance = &stats
		}
		progressed := 0
		for _, step := range steps {
			report.Steps = append(report.Steps, step)
			visited[step.TMDBID] = struct{}{}
			// A committed transition whose delivery failed: the move stands (it is
			// not a title failure and must not count as one), but the report has to
			// carry the loss instead of letting it vanish with the sink's error.
			if step.DeliveryError != "" {
				report.addError(fmt.Errorf("title %d: %s", step.TMDBID, step.DeliveryError))
			}
			// Reasons are counted once per title, like Failed, and including steps
			// that later resolved: a title that was blocked for permission in pass 1
			// and materialized in pass 2 still had that disposition this round.
			if step.Reason != "" {
				if _, seen := reasoned[step.TMDBID]; !seen {
					reasoned[step.TMDBID] = struct{}{}
					if report.Reasons == nil {
						report.Reasons = make(map[string]int)
					}
					report.Reasons[step.Reason]++
				}
			}
			// A skipped step is a cached transient failure, not a real failure:
			// it must not feed Failed or Errors.
			if step.Skipped {
				if _, seen := skipped[step.TMDBID]; !seen {
					skipped[step.TMDBID] = struct{}{}
					report.Skipped++
				}
				continue
			}
			if step.Err != nil || step.Action == lifecycle.ActionBlocked {
				if _, seen := failed[step.TMDBID]; seen {
					continue
				}
				failed[step.TMDBID] = struct{}{}
				report.Failed++
				report.addError(step.Err)
				continue
			}
			if step.To == step.From {
				continue
			}
			// Progress means a transition this round has not seen yet. A matcher
			// that re-resolves a temporary row to an already-Matched title keeps
			// reporting the same move; counting that as progress would make every
			// round run all passes and re-probe every source.
			key := fmt.Sprintf("%d|%s", step.TMDBID, step.To)
			if _, seen := counted[key]; seen {
				continue
			}
			progressed++
			counted[key] = struct{}{}
			switch step.To {
			case registry.StateMatched:
				report.Matched++
			case registry.StateSourced:
				report.Sourced++
			case registry.StateMaterialized:
				report.Materialized++
			case registry.StateAvailable:
				report.Available++
			}
		}
		transitions += progressed
		if err != nil {
			report.addError(fmt.Errorf("advance all: %w", err))
			break
		}
		if opts.MatchLimit > 0 && report.Matched >= opts.MatchLimit {
			break
		}
		if opts.AdvanceLimit > 0 && transitions >= opts.AdvanceLimit {
			break
		}
		if progressed == 0 {
			break
		}
	}
	report.Visited = len(visited)
}

// planStates is the lifecycle order used by the dry-run planner: the states one
// round would visit, in the same order AdvanceAll visits them.
func planStates() []registry.State {
	return []registry.State{
		registry.StateDiscovered,
		registry.StateMatched,
		registry.StateSourced,
		registry.StateMaterialized,
		registry.StateAvailable,
		registry.StateWatching,
		registry.StateStale,
	}
}

// plan reports what a real round would touch without writing anything. Counts
// stay 0: nothing was done, and pretending otherwise is how a --dry-run turns
// into a lie.
func (r *Runner) plan(ctx context.Context, report *RunReport) error {
	if r.cfg.Store == nil {
		return ErrNoStore
	}
	for _, state := range planStates() {
		titles, err := r.cfg.Store.ListTitlesByState(ctx, state, 0)
		if err != nil {
			return fmt.Errorf("plan: list %s titles: %w", state, err)
		}
		for _, title := range titles {
			report.Steps = append(report.Steps, lifecycle.Step{
				TMDBID: title.TMDBID,
				From:   state,
				To:     state,
				Action: lifecycle.ActionDryRun,
				Detail: "dry-run: would advance from " + state.String(),
			})
		}
	}
	return nil
}

// recordAutomation closes the round in the event stream. A failure to record it
// must not fail an otherwise successful round, so it is appended to Errors.
func (r *Runner) recordAutomation(ctx context.Context, report *RunReport, started time.Time) {
	if r.cfg.Store == nil {
		return
	}
	payload := AutomationRun{
		At:           started.Unix(),
		DurationMS:   r.cfg.Now().Sub(started).Milliseconds(),
		Discovered:   report.Discovered,
		Matched:      report.Matched,
		Sourced:      report.Sourced,
		Materialized: report.Materialized,
		Available:    report.Available,
		Failed:       report.Failed,
		Passes:       report.Passes,
		Errors:       report.ErrorMessages,
		Reasons:      report.Reasons,
	}
	if err := r.cfg.Store.AppendEvent(ctx, events.TopicAutomationRun, payload); err != nil {
		report.addError(fmt.Errorf("record %s: %w", events.TopicAutomationRun, err))
	}
}
