// Package queue is the consumer side of decision_queue. Three entry points cover the whole loop: Pending / Report list
// unresolved rows, optionally filtered by kind (Report adds the per-kind
// backlog summary that `rk queue pending` shows first); Resolve records an
// action and performs the side effect that kind needs; Prune bulk-closes
// historical junk — dry-run by default, and it only ever touches
// decision_queue. The package deliberately knows nothing about match
// resolution: a match_ambiguous row is rejected with a pointer at `rk match
// confirm`, which already owns the title+alias+correction closure.
// Reimplementing it here would create a second, divergent path.
package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// The literals live in internal/registry: writing the no_match
// literal by hand in two packages is what left it out of validKinds and made
// 2080 production rows unresolvable.
const (
	KindMatchAmbiguous = registry.KindMatchAmbiguous
	KindNoMatch        = registry.KindNoMatch
	KindNoSource       = registry.KindNoSource
	KindScanFailed     = registry.KindScanFailed
	KindDownloadStuck  = registry.KindDownloadStuck
	// KindPlaybackUnhealthy is the playback to-do (one item per scope).
	KindPlaybackUnhealthy = registry.KindPlaybackUnhealthy
)

// Actions understood by Resolve. They are not globally valid: each kind has
// its own subset (actionsByKind).
const (
	ActionRetry   = "retry"
	ActionIgnore  = "ignore"
	ActionAbandon = "abandon"
	// ActionPrune is never accepted by Resolve. It is the action recorded in
	// decision_queue.resolution by the bulk `rk queue prune` path, so a later
	// stats pass can tell "a human decided this one" from "this was backlog".
	ActionPrune = "prune"
)

// validKinds is the closed set of kinds this command accepts. A row with an
// unknown kind is an error, not something to guess about.
var validKinds = []string{
	KindMatchAmbiguous,
	KindNoMatch,
	KindNoSource,
	KindScanFailed,
	KindDownloadStuck,
	KindPlaybackUnhealthy,
}

// actionsByKind is the per-kind action table. iterate in the
// declared order so error messages are stable.
//
// no_match gets ignore only: the row exists because
// the deterministic search+scoring pass found nothing usable, so "retry"
// would reproduce the identical row. The useful decision is either "this is
// noise" (ignore) or "here is the TMDB id" (rk match confirm, which writes
// alias + correction and therefore stops the row from ever coming back).
var actionsByKind = map[string][]string{
	KindMatchAmbiguous: nil, // Refused; rk match confirm owns this kind.
	KindNoMatch:        {ActionIgnore},
	KindNoSource:       {ActionRetry, ActionIgnore},
	KindScanFailed:     {ActionRetry, ActionIgnore},
	KindDownloadStuck:  {ActionRetry, ActionAbandon},
	// Shared outages have no local retry target and require an explicit ignore.
	KindPlaybackUnhealthy: {ActionRetry, ActionIgnore},
}

// Sentinel errors. Callers can use errors.Is while the wrapped message still
// says which item and value were involved.
var (
	ErrUnknownKind     = errors.New("unknown queue kind")
	ErrUnknownAction   = errors.New("unknown queue action")
	ErrAlreadyResolved = store.ErrDecisionAlreadyResolved
	ErrMatchAmbiguous  = errors.New("match_ambiguous is resolved by rk match confirm")
	ErrNoScanTrigger   = errors.New("scan trigger is not configured")
	ErrMissingTMDBID   = errors.New("decision payload has no positive tmdb_id")
	// ErrNoPruneFilter is the safety valve both the dry-run and --apply path
	// enforce; the message says so because a dry-run is the first thing an
	// operator runs.
	ErrNoPruneFilter   = errors.New("needs at least one filter (--kind or --older-than); a dry-run needs one too")
	ErrInvalidDuration = errors.New("--older-than must not be negative")
	ErrPruneFlagClash  = errors.New("--apply and --dry-run cannot be combined")
)

// Kinds returns the accepted kinds in a stable order.
func Kinds() []string {
	return append([]string(nil), validKinds...)
}

// Actions returns the actions accepted for kind. ok is false for an unknown
// kind.
func Actions(kind string) (actions []string, ok bool) {
	actions, ok = actionsByKind[strings.TrimSpace(kind)]
	return append([]string(nil), actions...), ok
}

// Store is the subset of *store.Store used by this package. Tests can pass a
// real *store.Store backed by a temporary SQLite file.
type Store interface {
	PullDecisions(ctx context.Context, kind string, limit int) ([]registry.DecisionQueue, error)
	GetDecision(ctx context.Context, id int64) (*registry.DecisionQueue, error)
	ResolveDecision(ctx context.Context, id int64, resolution string) error
	PendingDecisionPage(ctx context.Context, kind string, limit int) ([]store.DecisionKindSummary, []registry.DecisionQueue, error)
	PruneDecisions(ctx context.Context, opts store.PruneDecisionsOptions) (store.PruneDecisionsResult, error)
	ResolveTitleDecision(ctx context.Context, id, tmdbID int64, target registry.State, encode func(registry.State) (string, error)) error
}

// Item is one line of `rk queue pending --json`. Payload stays raw JSON so
// the original decision body is passed through unchanged.
type Item struct {
	ID        int64           `json:"id"`
	Kind      string          `json:"kind"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt int64           `json:"created_at"`
}

// Pending returns unresolved decisions, oldest first. An empty kind matches
// every kind; limit <= 0 means no limit (the CLI applies its default).
func Pending(ctx context.Context, st Store, kind string, limit int) ([]Item, error) {
	if st == nil {
		return nil, errors.New("queue pending: nil store")
	}
	kind = strings.TrimSpace(kind)
	if err := validateKindFilter(kind); err != nil {
		return nil, fmt.Errorf("queue pending: %w", err)
	}

	decisions, err := st.PullDecisions(ctx, kind, limit)
	if err != nil {
		return nil, fmt.Errorf("queue pending: %w", err)
	}

	return decisionItems(decisions), nil
}

func decisionItems(decisions []registry.DecisionQueue) []Item {
	items := make([]Item, 0, len(decisions))
	for _, decision := range decisions {
		item := Item{ID: decision.ID, Payload: rawPayload(decision.Payload)}
		if decision.Kind != nil {
			item.Kind = strings.TrimSpace(*decision.Kind)
		}
		if decision.CreatedAt != nil {
			item.CreatedAt = *decision.CreatedAt
		}
		items = append(items, item)
	}
	return items
}

// KindSummary is one line of the backlog overview: how many rows of one kind
// are still pending, and how old the oldest / newest of them are. The
// timestamps are epoch seconds and stay 0 when created_at is NULL.
type KindSummary struct {
	Kind     string `json:"kind"`
	Pending  int64  `json:"pending"`
	OldestAt int64  `json:"oldest_at,omitempty"`
	NewestAt int64  `json:"newest_at,omitempty"`
}

// PendingReport is the stable `rk queue pending --json` document. The summary
// and the detail page are deliberately separate keys: an operator asking "is
// the queue healthy" only needs Kinds, while a worker consuming decisions
// needs Items. Originally the document was a bare array, so a 2428-row
// backlog could only be inspected by dumping all of it.
//
// Total counts every pending row in scope; Truncated says whether Items is a
// page of it (limit > 0 and Total > len(Items)).
type PendingReport struct {
	Kind      string        `json:"kind,omitempty"`
	Limit     int           `json:"limit"`
	Total     int64         `json:"total"`
	Truncated bool          `json:"truncated"`
	Kinds     []KindSummary `json:"kinds"`
	Items     []Item        `json:"items"`
}

func kindSummaries(rows []store.DecisionKindSummary) []KindSummary {
	summaries := make([]KindSummary, 0, len(rows))
	for _, row := range rows {
		summaries = append(summaries, KindSummary{
			Kind:     row.Kind,
			Pending:  row.Pending,
			OldestAt: row.OldestAt,
			NewestAt: row.NewestAt,
		})
	}
	return summaries
}

// Report builds the whole `rk queue pending` document: the per-kind summary
// plus one page of details. limit <= 0 means "no page limit" (the CLI still
// defaults to a sane number; a raw 0 is an explicit "everything").
func Report(ctx context.Context, st Store, kind string, limit int) (*PendingReport, error) {
	if st == nil {
		return nil, errors.New("queue pending: nil store")
	}
	kind = strings.TrimSpace(kind)
	if err := validateKindFilter(kind); err != nil {
		return nil, fmt.Errorf("queue pending: %w", err)
	}
	summary, decisions, err := st.PendingDecisionPage(ctx, kind, limit)
	if err != nil {
		return nil, fmt.Errorf("queue pending: %w", err)
	}
	report := &PendingReport{
		Kind:  kind,
		Limit: limit,
		Kinds: kindSummaries(summary),
		Items: decisionItems(decisions),
	}
	for _, row := range summary {
		report.Total += row.Pending
	}
	report.Truncated = report.Total > int64(len(decisions))
	return report, nil
}

// ScanTrigger attempts one 飞牛 scan and returns how many libraries it asked
// to scan. library is empty when the decision does not name one, meaning "all
// libraries" (the same convention as `rk scan trigger --library`).
//
// It is an injected function because the concrete implementation belongs to
// `internal/fntv` + `rk scan trigger`); this package only owns the
// decision side effect.
type ScanTrigger func(ctx context.Context, library string) (libraries int, err error)

// ResolveOptions is one `rk queue resolve` invocation.
type ResolveOptions struct {
	ID     int64
	Action string
	Note   string
	By     string      // rules.AddedByAI | rules.AddedByHuman
	Scan   ScanTrigger // Required only for scan_failed + retry.
	// Playback re-checks one playback_unhealthy scope (title/site). Required only
	// for that kind + retry; nil leaves the item pending with a clear error.
	Playback PlaybackCheck
}

// ResolveResult is the stable `--json` document of `rk queue resolve`.
type ResolveResult struct {
	ID     int64  `json:"id"`
	Kind   string `json:"kind"`
	Action string `json:"action"`
	// PlaybackScope / PlaybackClass describe a playback_unhealthy item; Playback
	// is its decoded scope and PlaybackRetried says whether the re-check ran.
	PlaybackScope    string         `json:"playback_scope,omitempty"`
	PlaybackClass    string         `json:"playback_class,omitempty"`
	Playback         *PlaybackScope `json:"playback,omitempty"`
	PlaybackRetried  bool           `json:"playback_retried,omitempty"`
	PlaybackVerified bool           `json:"playback_verified,omitempty"`
	PlaybackDetail   string         `json:"playback_detail,omitempty"`
	By               string         `json:"by"`
	Note             string         `json:"note,omitempty"`
	TMDBID           int64          `json:"tmdb_id,omitempty"`
	FromState        string         `json:"from_state,omitempty"`
	ToState          string         `json:"to_state,omitempty"`
	ScanTriggered    bool           `json:"scan_triggered,omitempty"`
	Libraries        int            `json:"libraries,omitempty"`
	Resolution       string         `json:"resolution,omitempty"`
}

// resolutionBody is what is stored in decision_queue.resolution. Keeping it
// JSON (instead of a free-form sentence) is what lets a later stats pass count
// ai vs human decisions per kind without parsing prose.
type resolutionBody struct {
	Action        string `json:"action"`
	By            string `json:"by"`
	Kind          string `json:"kind"`
	Note          string `json:"note,omitempty"`
	TMDBID        int64  `json:"tmdb_id,omitempty"`
	FromState     string `json:"from_state,omitempty"`
	ToState       string `json:"to_state,omitempty"`
	ScanTriggered bool   `json:"scan_triggered,omitempty"`
	Libraries     int    `json:"libraries,omitempty"`
}

// Resolve commits local title retries atomically. External checks run before closing the decision.
func Resolve(ctx context.Context, st Store, opts ResolveOptions) (*ResolveResult, error) {
	if st == nil {
		return nil, errors.New("queue resolve: nil store")
	}
	if opts.ID <= 0 {
		return nil, fmt.Errorf("queue resolve: id %d must be a positive integer", opts.ID)
	}

	by := strings.TrimSpace(opts.By)
	if by == "" {
		by = rules.AddedByHuman
	}
	if err := validateBy(by); err != nil {
		return nil, err
	}

	decision, err := st.GetDecision(ctx, opts.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("queue resolve: queue item #%d does not exist: %w", opts.ID, err)
		}
		return nil, fmt.Errorf("queue resolve: load queue item #%d: %w", opts.ID, err)
	}

	kind := ""
	if decision.Kind != nil {
		kind = strings.TrimSpace(*decision.Kind)
	}
	if !isKnownKind(kind) {
		return nil, fmt.Errorf("queue resolve: queue item #%d has %w %q; valid kinds: %s",
			opts.ID, ErrUnknownKind, kind, strings.Join(validKinds, ", "))
	}

	// A match_ambiguous item is rejected before action validation: no action
	// on this command is correct, and the useful next step is always the
	// dedicated command that also writes the alias and correction.
	if kind == KindMatchAmbiguous {
		return nil, fmt.Errorf("queue resolve: queue item #%d is %s: %w (use `rk match confirm %d --tmdb <TMDB_ID>`)",
			opts.ID, kind, ErrMatchAmbiguous, opts.ID)
	}

	if decision.ResolvedAt != nil {
		when := time.Unix(*decision.ResolvedAt, 0).Format(time.RFC3339)
		resolvedWith := ""
		if decision.Resolution != nil {
			resolvedWith = strings.TrimSpace(*decision.Resolution)
		}
		return nil, fmt.Errorf("queue resolve: queue item #%d (kind=%s) was already resolved at %s: %w (resolution=%s)",
			opts.ID, kind, when, ErrAlreadyResolved, resolvedWith)
	}

	action := strings.TrimSpace(opts.Action)
	allowed := actionsByKind[kind]
	if action == "" {
		return nil, fmt.Errorf("queue resolve: --action is required for kind %s; valid actions: %s",
			kind, strings.Join(allowed, ", "))
	}
	if !contains(allowed, action) {
		return nil, fmt.Errorf("queue resolve: %w %q for kind %s; valid actions: %s",
			ErrUnknownAction, action, kind, strings.Join(allowed, ", "))
	}

	result := &ResolveResult{
		ID:     opts.ID,
		Kind:   kind,
		Action: action,
		By:     by,
		Note:   strings.TrimSpace(opts.Note),
	}

	switch kind {
	case KindNoSource, KindDownloadStuck:
		if action == ActionRetry {
			if err := retryTitle(ctx, st, decision, result); err != nil {
				return nil, err
			}
			return result, nil
		}
	case KindScanFailed:
		err = resolveScanFailed(ctx, opts, decision, action, result)
	case KindPlaybackUnhealthy:
		err = resolvePlaybackUnhealthy(ctx, opts, decision, action, result)
	}
	if err != nil {
		return nil, err
	}

	if result.Note == "" {
		switch action {
		case ActionIgnore:
			result.Note = "ignored; no retry will be scheduled"
		case ActionAbandon:
			result.Note = "abandoned; no retry will be scheduled"
		}
	}

	result.Resolution, err = result.encodeResolution()
	if err == nil {
		err = st.ResolveDecision(ctx, opts.ID, result.Resolution)
	}
	if err != nil {
		return nil, fmt.Errorf("queue resolve: item #%d: %w", opts.ID, err)
	}
	return result, nil
}

func (result *ResolveResult) encodeResolution() (string, error) {
	body, err := json.Marshal(resolutionBody{
		Action:        result.Action,
		By:            result.By,
		Kind:          result.Kind,
		Note:          result.Note,
		TMDBID:        result.TMDBID,
		FromState:     result.FromState,
		ToState:       result.ToState,
		ScanTriggered: result.ScanTriggered,
		Libraries:     result.Libraries,
	})
	return string(body), err
}

func retryTitle(ctx context.Context, st Store, decision *registry.DecisionQueue, result *ResolveResult) error {
	var payload struct {
		TMDBID json.RawMessage `json:"tmdb_id"`
	}
	if err := decodeOptionalPayload(decision.Payload, &payload); err != nil {
		return fmt.Errorf("queue resolve: item #%d (kind=%s): %w", result.ID, result.Kind, err)
	}
	idText := string(payload.TMDBID)
	if strings.HasPrefix(idText, "\"") {
		if err := json.Unmarshal(payload.TMDBID, &idText); err != nil {
			return fmt.Errorf("queue resolve: item #%d: decode tmdb_id: %w", result.ID, err)
		}
	}
	id, err := strconv.ParseInt(strings.TrimSpace(idText), 10, 64)
	if err != nil || id <= 0 {
		return fmt.Errorf("queue resolve: item #%d (kind=%s): %w", result.ID, result.Kind, ErrMissingTMDBID)
	}
	target := registry.StateMatched
	if result.Kind == KindDownloadStuck {
		target = registry.StateSourced
	}
	result.TMDBID = id
	result.ToState = target.String()
	err = st.ResolveTitleDecision(ctx, result.ID, id, target, func(from registry.State) (string, error) {
		result.FromState = from.String()
		body, err := result.encodeResolution()
		result.Resolution = body
		return body, err
	})
	if err != nil {
		return fmt.Errorf("queue resolve: item #%d (%s retry): %w", result.ID, result.Kind, err)
	}
	return nil
}

// resolveScanFailed asks 飞牛 to scan the library again. ignore resolves the
// item without touching the external system.
func resolveScanFailed(ctx context.Context, opts ResolveOptions, decision *registry.DecisionQueue, action string, result *ResolveResult) error {
	if action == ActionIgnore {
		return nil
	}
	if opts.Scan == nil {
		return fmt.Errorf("queue resolve: item #%d (scan_failed retry): %w", result.ID, ErrNoScanTrigger)
	}
	var payload struct {
		LibraryGUID string `json:"library_guid"`
		Library     string `json:"library"`
		GUID        string `json:"guid"`
	}
	if err := decodeOptionalPayload(decision.Payload, &payload); err != nil {
		return fmt.Errorf("queue resolve: item #%d (scan_failed retry): %w", result.ID, err)
	}
	library := firstNonEmpty(payload.LibraryGUID, payload.Library, payload.GUID)
	libraries, err := opts.Scan(ctx, library)
	if err != nil {
		return fmt.Errorf("queue resolve: item #%d (scan_failed retry): trigger scan: %w", result.ID, err)
	}
	result.ScanTriggered = true
	result.Libraries = libraries
	return nil
}

// validateBy accepts the two provenance values that may be written into
// decision_queue.resolution. Shared by Resolve and Prune so both commands
// reject the same inputs with the same message shape.
func validateBy(by string) error {
	switch by {
	case rules.AddedByAI, rules.AddedByHuman:
		return nil
	}
	return fmt.Errorf("%w %q must be one of: %s, %s",
		errInvalidBy, by, rules.AddedByAI, rules.AddedByHuman)
}

// errInvalidBy is the sentinel behind validateBy; callers only see the wrapped
// message, tests use errors.Is.
var errInvalidBy = errors.New("invalid --by")

// PruneOptions is one `rk queue prune` invocation. OlderThan 0 means "no age
// filter"; at least one of Kind / OlderThan must be set, because closing the
// entire backlog by accident is exactly the disaster this command is meant to
// prevent.
type PruneOptions struct {
	Kind      string
	OlderThan time.Duration
	Apply     bool
	By        string
	Note      string
}

// PruneResult is the stable `--json` document of `rk queue prune`:
//
//	matched   rows that meet the filter (dry-run: "would close")
//	closed    rows actually stamped resolved by this run (0 unless Apply)
//	remaining rows still pending under the same --kind scope afterwards
//	pending_total  rows still pending across every kind afterwards
//
// OlderThanSeconds / CutoffAt are echoed back so the operator can see exactly
// which window was applied, and the same JSON ends up in resolution for audit.
type PruneResult struct {
	Kind             string `json:"kind,omitempty"`
	OlderThanSeconds int64  `json:"older_than_seconds,omitempty"`
	CutoffAt         *int64 `json:"cutoff_at,omitempty"`
	Apply            bool   `json:"apply"`
	Matched          int64  `json:"matched"`
	Closed           int64  `json:"closed"`
	Remaining        int64  `json:"remaining"`
	PendingTotal     int64  `json:"pending_total"`
	By               string `json:"by,omitempty"`
	Note             string `json:"note,omitempty"`
	Resolution       string `json:"resolution,omitempty"`
}

// pruneResolution is the JSON stored in decision_queue.resolution by a bulk
// prune. It is separate from resolutionBody on purpose: a prune is not a
// per-item decision, and folding it into the resolve document would conflate the
// two "action" vocabularies in stats.
type pruneResolution struct {
	Action           string `json:"action"`
	By               string `json:"by"`
	Kind             string `json:"kind,omitempty"`
	Note             string `json:"note,omitempty"`
	OlderThanSeconds int64  `json:"older_than_seconds,omitempty"`
	CutoffAt         *int64 `json:"cutoff_at,omitempty"`
}

// Prune closes pending decisions in bulk, or only counts them when Apply is
// false (the CLI default). Only decision_queue is touched: the store method it
// calls issues no statement against any other table.
func Prune(ctx context.Context, st Store, opts PruneOptions) (*PruneResult, error) {
	if st == nil {
		return nil, errors.New("queue prune: nil store")
	}

	kind := strings.TrimSpace(opts.Kind)
	if err := validateKindFilter(kind); err != nil {
		return nil, fmt.Errorf("queue prune: %w", err)
	}
	if opts.OlderThan < 0 {
		return nil, fmt.Errorf("queue prune: %w (got %s)", ErrInvalidDuration, opts.OlderThan)
	}
	if kind == "" && opts.OlderThan == 0 {
		return nil, fmt.Errorf("queue prune: %w", ErrNoPruneFilter)
	}

	by := strings.TrimSpace(opts.By)
	if by == "" {
		by = rules.AddedByHuman
	}
	if err := validateBy(by); err != nil {
		return nil, fmt.Errorf("queue prune: %w", err)
	}

	result := &PruneResult{
		Kind:             kind,
		OlderThanSeconds: int64(opts.OlderThan / time.Second),
		Apply:            opts.Apply,
		By:               by,
		Note:             strings.TrimSpace(opts.Note),
	}
	if opts.OlderThan > 0 {
		cutoff := time.Now().Add(-opts.OlderThan).Unix()
		result.CutoffAt = &cutoff
	}

	body, err := json.Marshal(pruneResolution{
		Action:           ActionPrune,
		By:               by,
		Kind:             kind,
		Note:             result.Note,
		OlderThanSeconds: result.OlderThanSeconds,
		CutoffAt:         result.CutoffAt,
	})
	if err != nil {
		return nil, fmt.Errorf("queue prune: marshal resolution: %w", err)
	}

	pruned, err := st.PruneDecisions(ctx, store.PruneDecisionsOptions{
		Kind:       kind,
		Before:     result.CutoffAt,
		Apply:      opts.Apply,
		Resolution: string(body),
	})
	if err != nil {
		return nil, fmt.Errorf("queue prune: %w", err)
	}

	result.Matched = pruned.Matched
	result.Closed = pruned.Closed
	result.Remaining = pruned.PendingInScope
	result.PendingTotal = pruned.PendingTotal
	if opts.Apply {
		result.Resolution = string(body)
	}
	return result, nil
}

func decodeOptionalPayload(raw *string, target any) error {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(*raw), target); err != nil {
		return fmt.Errorf("decode decision payload: %w", err)
	}
	return nil
}

// rawPayload passes a stored JSON body through unchanged. A malformed body is
// encoded as a JSON string so `rk queue pending --json` always stays valid
// JSON; the producer bug is still visible in the value.
func rawPayload(raw *string) json.RawMessage {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return json.RawMessage("null")
	}
	trimmed := strings.TrimSpace(*raw)
	if json.Valid([]byte(trimmed)) {
		return json.RawMessage(trimmed)
	}
	quoted, err := json.Marshal(trimmed)
	if err != nil {
		return json.RawMessage("null")
	}
	return json.RawMessage(quoted)
}

func validateKindFilter(kind string) error {
	if kind == "" || isKnownKind(kind) {
		return nil
	}
	return fmt.Errorf("%w %q; valid kinds: %s", ErrUnknownKind, kind, strings.Join(validKinds, ", "))
}

// isKnownKind reports whether kind is one of the declared kinds.
func isKnownKind(kind string) bool {
	return contains(validKinds, kind)
}

// contains reports whether values contains want.
func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// PlaybackScope describes the playback failure recorded by rk serve.
type PlaybackScope struct {
	// Scope is "title" | "site" | "public".
	Scope string `json:"scope"`
	// ScopeKey is the dedupe key the producer computed.
	ScopeKey string `json:"scope_key"`
	// Class is the play.failed class that created the item.
	Class string `json:"class"`
	// Entry is the playback entry the failure came from; the only producer is the
	// stable /hls?tmdb= entry.
	Entry string `json:"entry,omitempty"`

	TMDBID    int64  `json:"tmdb_id,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	Season    int    `json:"season,omitempty"`
	Episode   int    `json:"episode,omitempty"`
	// Endpoint / Line are the *structured* identity of the failing line, stored
	// next to the scope key rather than parsed back out of it. A site re-check must
	// reproduce exactly this endpoint and line; parsing a rendered key would make
	// the identity a string format instead of data.
	Endpoint string `json:"endpoint,omitempty"`
	Line     string `json:"line,omitempty"`
	// Site is the site when the scope names one (site scope) or the site that
	// reported the failure.
	Site  string `json:"site,omitempty"`
	VodID int64  `json:"vod_id,omitempty"`
	// Sites lists the per-site dispositions of the failed request, so an operator
	// can tell "every site timed out" from "one site served junk".
	Sites []PlaybackSite `json:"sites,omitempty"`
	// At is when the item was created (unix seconds).
	At int64 `json:"at,omitempty"`
}

// PlaybackSite is one site's disposition inside a playback failure.
type PlaybackSite struct {
	Site  string `json:"site"`
	Stage string `json:"stage,omitempty"`
	Class string `json:"class,omitempty"`
	// Endpoint / VodID / Line identify the *line* the failure was pinned to. The
	// stable entry reports these per site (its top-level site/vod are empty), and a
	// site item is scoped by them: a healthy sibling mirror or another work's
	// success must not close it.
	Endpoint string `json:"endpoint,omitempty"`
	VodID    int64  `json:"vod_id,omitempty"`
	Line     string `json:"line,omitempty"`
}

// PlaybackCheck re-checks one playback scope once.
//
// A non-nil error means the re-check could not run (missing capability, upstream
// error); a nil error with Verified=false means it ran and did not prove media.
// Both keep the item pending — only Verified=true closes it, because "the playlist
// parses" is L1 evidence, not playback evidence.
type PlaybackCheck func(ctx context.Context, scope PlaybackScope) (PlaybackOutcome, error)

// PlaybackOutcome is what one re-check observed.
type PlaybackOutcome struct {
	// Verified is true when the first segment was fetched and recognized as media.
	Verified bool
	// Detail is the redacted human explanation (what was sampled, why it failed).
	Detail string
}

// ErrNoPlaybackCheck means the caller did not wire the playback re-check.
var ErrNoPlaybackCheck = errors.New("playback re-check is not configured")

// ErrPlaybackNoLocalTarget means the item's scope cannot be re-checked locally
// (a shared outage). The item stays pending; only an explicit ignore closes it.
var ErrPlaybackNoLocalTarget = errors.New("playback item has no locally re-checkable target")

// ErrPlaybackNoTarget means the item's stored identity is not complete enough to
// reproduce the failing line (the failure names no line, or the row
// predates the structured endpoint/line fields). The item stays pending: the only
// honest outcomes are a real playback or an explicit ignore.
var ErrPlaybackNoTarget = errors.New("playback item has no reproducible line target")

// ErrPlaybackUnproven means the re-check ran but produced no playback-strength
// evidence (the playlist parsed, the first segment was not verified as media). The
// item stays pending: an unproven retry is not a fix.
var ErrPlaybackUnproven = errors.New("playback re-check produced no verified segment evidence")

// decodePlaybackScope parses and validates a playback_unhealthy payload.
func decodePlaybackScope(decision *registry.DecisionQueue) (PlaybackScope, error) {
	var scope PlaybackScope
	if decision == nil || decision.Payload == nil || strings.TrimSpace(*decision.Payload) == "" {
		return scope, errors.New("playback_unhealthy payload is empty")
	}
	if err := json.Unmarshal([]byte(*decision.Payload), &scope); err != nil {
		return scope, fmt.Errorf("decode playback_unhealthy payload: %w", err)
	}
	if strings.TrimSpace(scope.Scope) == "" {
		return scope, errors.New("playback_unhealthy payload has no scope")
	}
	return scope, nil
}

func resolvePlaybackUnhealthy(ctx context.Context, opts ResolveOptions, decision *registry.DecisionQueue, action string, result *ResolveResult) error {
	scope, err := decodePlaybackScope(decision)
	if err != nil {
		if action == ActionIgnore {
			return nil
		}
		return fmt.Errorf("queue resolve: item #%d: %w", result.ID, err)
	}
	result.Playback = &scope
	result.PlaybackScope = scope.Scope
	result.PlaybackClass = scope.Class
	switch action {
	case ActionIgnore:
		return nil
	case ActionRetry:
		if scope.Scope == "public" {
			// A shared network outage has no local target to re-check, and a single
			// success is not evidence about every site's path. Closing the item here
			// would claim a retry that never happened; the operator decides with
			// `ignore` (or waits for the evidence the note asks for).
			return fmt.Errorf("queue resolve: item #%d (playback retry): %w. Public outages have no local retry target. Check rk events recent --topic play.failed and use --action ignore after recovery",
				result.ID, ErrPlaybackNoLocalTarget)
		}
		if opts.Playback == nil {
			return fmt.Errorf("queue resolve: item #%d (playback retry): %w", result.ID, ErrNoPlaybackCheck)
		}
		outcome, checkErr := opts.Playback(ctx, scope)
		if checkErr != nil {
			return fmt.Errorf("queue resolve: item #%d (playback retry): %w", result.ID, checkErr)
		}
		result.PlaybackRetried = true
		result.PlaybackVerified = outcome.Verified
		result.PlaybackDetail = outcome.Detail
		if !outcome.Verified {
			// The re-check ran but did not prove media: keep the item pending and say
			// what was actually observed (a playlist that parses is L1, not playback).
			return fmt.Errorf("queue resolve: item #%d (playback retry): %w: %s",
				result.ID, ErrPlaybackUnproven, firstNonEmpty(outcome.Detail, "first segment unverified"))
		}
		if strings.TrimSpace(result.Note) == "" {
			result.Note = firstNonEmpty(outcome.Detail, "first segment verified")
		}
		return nil
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
