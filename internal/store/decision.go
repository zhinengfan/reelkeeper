package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// ErrDecisionAlreadyResolved means another resolution already won for this row.
var ErrDecisionAlreadyResolved = errors.New("queue item is already resolved")

// PushDecision enqueues a pending decision of kind with payload stored as
// JSON, and returns the row id.
//
// The insert is deduplicated: when an unresolved row of the same kind with the
// same business identity already exists, that row's id is returned and nothing
// is written. This is what stopped the production queue from growing by one row
// per `rk match run` of the same title (2425 → 2428 in three runs).
//
// Two mechanisms, both required:
//
//  1. dedupe_key is computed in Go for every row (see decisionBusinessKey) and
//     the partial unique index ux_decision_queue_pending_dedupe refuses a
//     second pending row with the same (kind, dedupe_key). SQLite is therefore
//     the arbiter, not this function: `rk serve`'s timer and a hand-run
//     `rk auto` may write at the same time.
//  2. The lookup below is only an optimisation: it avoids taking the write lock
//     when the row is already there and reports the existing id without going
//     through an error path. When it misses and the INSERT then loses the race,
//     the constraint error is turned back into "the other writer's row won" by
//     re-reading the key. Any other INSERT failure is still a real error.
//
// Business identity per kind is documented at decisionBusinessKey. Rows that are
// already resolved never block a new insertion, otherwise one `ignore` would
// permanently silence that subject. Payloads whose identity cannot be derived
// get a key that is unique per row, so they are never deduplicated and never
// deleted by the migration (a producer bug must stay visible).
func (s *Store) PushDecision(ctx context.Context, kind string, payload any) (int64, error) {
	body, err := marshalPayload(payload)
	if err != nil {
		return 0, fmt.Errorf("push decision %q: %w", kind, err)
	}
	kind = strings.TrimSpace(kind)
	key, dedupable := decisionDedupeKey(kind, body)
	if dedupable {
		existing, found, lookupErr := s.pendingDecisionID(ctx, kind, key)
		if lookupErr != nil {
			return 0, fmt.Errorf("push decision %q: %w", kind, lookupErr)
		}
		if found {
			return existing, nil
		}
	}
	result, err := s.db.ExecContext(ctx, `
INSERT INTO decision_queue (kind, payload, created_at, `+decisionDedupeColumn+`)
VALUES (?, ?, ?, ?)`, kind, body, time.Now().Unix(), key)
	if err != nil {
		// The INSERT can only fail on (kind, dedupe_key) when another writer
		// committed the same pending subject between the lookup and here: the
		// partial unique index just refused the duplicate. The winner's row is
		// committed by definition (the constraint was checked against it), so one
		// re-read is enough — there is no retry loop and no sleep.
		if dedupable {
			if existing, found, lookupErr := s.pendingDecisionID(ctx, kind, key); lookupErr == nil && found {
				return existing, nil
			}
		}
		return 0, fmt.Errorf("push decision %q: %w", kind, err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("push decision %q: last insert id: %w", kind, err)
	}
	return id, nil
}

// pendingDecisionID finds the oldest unresolved row of kind with exactly this
// dedupe_key. It is an index lookup on ux_decision_queue_pending_dedupe: at most
// one pending row can carry a key, so the scan is O(1) instead of a linear walk
// over the payload JSON of the whole backlog (2080 rows before dedupe).
func (s *Store) pendingDecisionID(ctx context.Context, kind, key string) (int64, bool, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `
SELECT id
FROM decision_queue
WHERE kind = ? AND `+decisionDedupeColumn+` = ? AND resolved_at IS NULL
ORDER BY id
LIMIT 1`, kind, key).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("look up pending %s decision: %w", kind, err)
	}
	return id, true, nil
}

// decisionDedupeKey returns the dedupe_key to store for a new row of kind with
// this payload. dedupable reports whether the key identifies a business subject:
// false means the key is unique per row by construction, so the caller can skip
// the lookup entirely.
func decisionDedupeKey(kind string, body *string) (key string, dedupable bool) {
	if businessKey, keyed := decisionBusinessKey(kind, body); keyed {
		return businessKey, true
	}
	return newUnkeyedDecisionKey(), false
}

// unkeyedDecisionKeyPrefix marks a dedupe_key that names no business subject.
// Two of these can never be equal, which is exactly the "unique per id"
// requirement: an unrecognizable payload keeps its own row and
// the migration never folds or deletes it.
const unkeyedDecisionKeyPrefix = "rowunique:"

// unkeyedDecisionSeq only matters if crypto/rand ever fails.
var unkeyedDecisionSeq atomic.Uint64

// newUnkeyedDecisionKey builds a fresh "no business subject" key.
func newUnkeyedDecisionKey() string {
	var token [12]byte
	if _, err := rand.Read(token[:]); err == nil {
		return unkeyedDecisionKeyPrefix + hex.EncodeToString(token[:])
	}
	// crypto/rand does not fail on any supported platform, but a key collision
	// would silently merge two rows, so there is a fallback that cannot collide
	// inside one process either.
	return unkeyedDecisionKeyPrefix + "t" + strconv.FormatInt(time.Now().UnixNano(), 10) +
		"-" + strconv.FormatUint(unkeyedDecisionSeq.Add(1), 10)
}

// decisionBusinessKey is the "business subject" of one decision, as used by
// PushDecision dedup and by `rk queue prune` documentation. Field choice per
// kind:
//
//   - match_ambiguous / no_match: the normalized raw title plus media_type
//     plus year. Same title in different years is two different works (黑暗荣耀
//     2022 vs 2024), so year is part of the subject: two
//     works must never be folded into one pending row. Candidates
//     may differ between attempts, the subject does not. Fallback order for the
//     title is normalized → raw_title → name, because `rk match confirm`
//     fixtures and lifecycle-produced rows do not always carry "normalized".
//     A missing year is the literal bucket year=0, never a wildcard — the same
//     convention as internal/discover's TitleKey (`<normalized>|<year>`).
//   - no_source: tmdb_id. The state machine always knows the canonical title,
//     and two no_source rows for one title are the same question.
//   - scan_failed: the library the scan was aimed at (library_guid → library →
//     guid → path). A second failed scan of the same library adds nothing.
//   - download_stuck: tmdb_id, plus season/episode when the payload names them
//     (the same title stuck on a different episode is a different subject).
//   - anything else: no business key. A kind this package does not know, or a
//     payload missing the identity fields above, keeps its own row so a
//     producer bug stays visible instead of being folded away: the caller stores
//     a "rowunique:" key, which is unique per row (per id in the migration), so
//     such rows can neither be deduplicated nor deleted.
//
// The key is case-folded so "Signal" and "signal " are the same subject.
func decisionBusinessKey(kind string, body *string) (string, bool) {
	fields, err := decodeDecisionPayload(body)
	if err != nil || len(fields) == 0 {
		return "", false
	}
	switch kind {
	case registry.KindMatchAmbiguous, registry.KindNoMatch:
		title := firstStringField(fields, "normalized", "raw_title", "name")
		if title == "" {
			return "", false
		}
		return "title=" + foldKey(title) +
			"|media_type=" + foldKey(firstStringField(fields, "media_type")) +
			"|year=" + strconv.FormatInt(intField(fields, "year"), 10), true
	case registry.KindNoSource:
		tmdbID := intField(fields, "tmdb_id")
		if tmdbID <= 0 {
			return "", false
		}
		return fmt.Sprintf("tmdb_id=%d", tmdbID), true
	case registry.KindScanFailed:
		library := firstStringField(fields, "library_guid", "library", "guid", "path")
		if library == "" {
			return "", false
		}
		return "library=" + foldKey(library), true
	case registry.KindPlaybackUnhealthy:
		// The producer owns the scope semantics (title / site / shared outage); the
		// store only makes sure one pending item exists per scope key.
		key := firstStringField(fields, "scope_key")
		if key == "" {
			return "", false
		}
		return "scope=" + foldKey(key), true
	case registry.KindDownloadStuck:
		tmdbID := intField(fields, "tmdb_id")
		if tmdbID <= 0 {
			return "", false
		}
		key := fmt.Sprintf("tmdb_id=%d", tmdbID)
		if season := intField(fields, "season"); season > 0 {
			key += fmt.Sprintf("|season=%d", season)
		}
		if episode := intField(fields, "episode"); episode > 0 {
			key += fmt.Sprintf("|episode=%d", episode)
		}
		return key, true
	}
	return "", false
}

// decodeDecisionPayload parses a stored payload. Producers may store any JSON
// object; only the fields decisionBusinessKey names are read.
func decodeDecisionPayload(body *string) (map[string]any, error) {
	if body == nil || strings.TrimSpace(*body) == "" {
		return nil, nil
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(*body), &fields); err != nil {
		return nil, fmt.Errorf("decode decision payload: %w", err)
	}
	return fields, nil
}

// firstStringField returns the first non-empty string field, trimmed.
func firstStringField(fields map[string]any, names ...string) string {
	for _, name := range names {
		if value, ok := fields[name].(string); ok {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

// intField reads an integer field regardless of how JSON or a Go struct
// literal encoded it (number, json.Number, or numeric string). Anything else
// reads as 0, which callers treat as "identity field absent".
func intField(fields map[string]any, name string) int64 {
	switch value := fields[name].(type) {
	case float64:
		return int64(value)
	case int:
		return int64(value)
	case int64:
		return value
	case json.Number:
		parsed, err := value.Int64()
		if err != nil {
			return 0
		}
		return parsed
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil {
			return 0
		}
		return parsed
	}
	return 0
}

// foldKey makes a business key component case- and whitespace-insensitive.
func foldKey(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

// PullDecisions returns the still-pending decisions (resolved_at IS NULL),
// oldest first. An empty kind matches every kind. A limit <= 0 means
// "no limit".
func (s *Store) PullDecisions(ctx context.Context, kind string, limit int) ([]registry.DecisionQueue, error) {
	return pullDecisions(ctx, s.db, kind, limit)
}

func pullDecisions(ctx context.Context, db queryer, kind string, limit int) ([]registry.DecisionQueue, error) {
	rows, err := db.QueryContext(ctx, `
SELECT id, kind, payload, created_at, resolved_at, resolution
FROM decision_queue
WHERE resolved_at IS NULL AND (? = '' OR kind = ?)
ORDER BY id
LIMIT ?`, kind, kind, normalizeLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("pull decisions of kind %q: %w", kind, err)
	}
	defer rows.Close()

	var decisions []registry.DecisionQueue
	for rows.Next() {
		var decision registry.DecisionQueue
		if err := rows.Scan(
			&decision.ID,
			&decision.Kind,
			&decision.Payload,
			&decision.CreatedAt,
			&decision.ResolvedAt,
			&decision.Resolution,
		); err != nil {
			return nil, fmt.Errorf("pull decisions of kind %q: scan row: %w", kind, err)
		}
		decisions = append(decisions, decision)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pull decisions of kind %q: %w", kind, err)
	}
	return decisions, nil
}

// DecisionDedupeKeyFor returns the dedupe key PushDecision would store for this
// (kind, payload).
//
// A producer that later wants to close its own pending row by *scope* (playback
// recovery) must use the same normalisation PushDecision applied; recomputing it
// by hand is how a recovery silently matches nothing.
func DecisionDedupeKeyFor(kind string, payload any) (string, bool) {
	body, err := marshalPayload(payload)
	if err != nil {
		return "", false
	}
	return decisionBusinessKey(strings.TrimSpace(kind), body)
}

// ResolvePendingByKey resolves every still-pending row of one kind whose dedupe
// key matches. It is the convergence half of a deduplicated producer (the playback
// queue): the producer knows the scope, not the row id, and a recovery
// must close exactly that scope without touching other pending work.
func (s *Store) ResolvePendingByKey(ctx context.Context, kind, key, resolution string) (int, error) {
	kind = strings.TrimSpace(kind)
	key = strings.TrimSpace(key)
	if kind == "" || key == "" {
		return 0, nil
	}
	result, err := s.db.ExecContext(ctx, `
UPDATE decision_queue
SET resolved_at = ?, resolution = ?
WHERE kind = ? AND `+decisionDedupeColumn+` = ? AND resolved_at IS NULL`,
		time.Now().Unix(), resolution, kind, key)
	if err != nil {
		return 0, fmt.Errorf("resolve pending %s decision %q: %w", kind, key, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("resolve pending %s decision %q: %w", kind, key, err)
	}
	return int(affected), nil
}

// ResolveDecision stamps a decision as resolved and stores the resolution.
// It returns ErrNotFound for an unknown id.
func (s *Store) ResolveDecision(ctx context.Context, id int64, resolution string) error {
	return resolveDecision(ctx, s.db, id, resolution)
}

// ResolveTitleDecision commits a local retry and its transition event together.
// encode builds the audit record from the state read under the write lock.
func (s *Store) ResolveTitleDecision(ctx context.Context, id, tmdbID int64, target registry.State, encode func(registry.State) (string, error)) error {
	_, err := s.transitionTitleWithEvent(ctx, tmdbID, target, func(tx *sql.Tx, from registry.State) error {
		resolution, err := encode(from)
		if err != nil {
			return err
		}
		return resolveDecision(ctx, tx, id, resolution)
	})
	return err
}

func resolveDecision(ctx context.Context, db queryer, id int64, resolution string) error {
	result, err := db.ExecContext(ctx, `
UPDATE decision_queue
SET resolved_at = ?, resolution = ?
WHERE id = ? AND resolved_at IS NULL`, time.Now().Unix(), resolution, id)
	if err != nil {
		return fmt.Errorf("resolve decision %d: %w", id, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("resolve decision %d: %w", id, err)
	}
	if affected != 0 {
		return nil
	}
	var resolved bool
	if err := db.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM decision_queue WHERE id = ? AND resolved_at IS NOT NULL)`, id).Scan(&resolved); err != nil {
		return fmt.Errorf("resolve decision %d: %w", id, err)
	}
	if resolved {
		return fmt.Errorf("resolve decision %d: %w", id, ErrDecisionAlreadyResolved)
	}
	return fmt.Errorf("resolve decision %d: %w", id, ErrNotFound)
}

// GetDecision loads one queue row by id, resolved or not. match confirm needs
// the original payload (raw title / year / candidates) before it can update the
// title, write the alias and append the correction. Unknown ids return
// ErrNotFound.
func (s *Store) GetDecision(ctx context.Context, id int64) (*registry.DecisionQueue, error) {
	var decision registry.DecisionQueue
	err := s.db.QueryRowContext(ctx, `
SELECT id, kind, payload, created_at, resolved_at, resolution
FROM decision_queue
WHERE id = ?`, id).Scan(
		&decision.ID,
		&decision.Kind,
		&decision.Payload,
		&decision.CreatedAt,
		&decision.ResolvedAt,
		&decision.Resolution,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("get decision %d: %w", id, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("get decision %d: %w", id, err)
	}
	return &decision, nil
}

// DecisionKindSummary is one row of the `rk queue pending` kind summary: how
// many rows of one kind are still pending and how old the backlog is.
// OldestAt / NewestAt are epoch seconds and stay 0 when created_at is NULL
// (older producers could leave it unset).
//
// It lives in store rather than queue because it is a query result, and queue
// must stay the layer that turns query results into CLI/JSON documents.
type DecisionKindSummary struct {
	Kind     string
	Pending  int64
	OldestAt int64
	NewestAt int64
}

func summarizeDecisions(ctx context.Context, db queryer, kind string) ([]DecisionKindSummary, error) {
	rows, err := db.QueryContext(ctx, `
SELECT COALESCE(kind, ''), COUNT(*),
       COALESCE(MIN(created_at), 0), COALESCE(MAX(created_at), 0)
FROM decision_queue
WHERE resolved_at IS NULL AND (? = '' OR kind = ?)
GROUP BY COALESCE(kind, '')
ORDER BY COUNT(*) DESC, COALESCE(kind, '')`, kind, kind)
	if err != nil {
		return nil, fmt.Errorf("summarize decisions of kind %q: %w", kind, err)
	}
	defer rows.Close()

	var summaries []DecisionKindSummary
	for rows.Next() {
		var summary DecisionKindSummary
		if err := rows.Scan(&summary.Kind, &summary.Pending, &summary.OldestAt, &summary.NewestAt); err != nil {
			return nil, fmt.Errorf("summarize decisions of kind %q: scan row: %w", kind, err)
		}
		summaries = append(summaries, summary)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("summarize decisions of kind %q: %w", kind, err)
	}
	return summaries, nil
}

// PendingDecisionPage reads the summary and detail page in one SQLite snapshot.
func (s *Store) PendingDecisionPage(ctx context.Context, kind string, limit int) ([]DecisionKindSummary, []registry.DecisionQueue, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, fmt.Errorf("begin pending decision report: %w", err)
	}
	defer tx.Rollback()

	summary, err := summarizeDecisions(ctx, tx, kind)
	if err != nil {
		return nil, nil, err
	}
	items, err := pullDecisions(ctx, tx, kind, limit)
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("finish pending decision report: %w", err)
	}
	return summary, items, nil
}

// PruneDecisionsOptions selects pending rows by kind and exclusive Unix-second cutoff.
// A nil cutoff includes all ages, including rows without a creation time.
type PruneDecisionsOptions struct {
	Kind       string
	Before     *int64
	Apply      bool
	Resolution string
}

// PruneDecisionsResult reports what a prune run saw and did.
type PruneDecisionsResult struct {
	Matched        int64 // rows meeting the filter before the run ("would close")
	Closed         int64 // rows stamped resolved by this run (0 unless Apply)
	PendingInScope int64 // same kind filter, still pending afterwards
	PendingTotal   int64 // every kind, still pending afterwards
}

// PruneDecisions closes (or, by default, only counts) pending decisions that
// meet the filter. It runs in one transaction so "matched" and "remaining"
// describe the same snapshot.
func (s *Store) PruneDecisions(ctx context.Context, opts PruneDecisionsOptions) (PruneDecisionsResult, error) {
	var result PruneDecisionsResult

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return result, fmt.Errorf("prune decisions: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	scope := `resolved_at IS NULL AND (? = '' OR kind = ?)`
	filter := scope + ` AND (? IS NULL OR created_at < ?)`
	filterArgs := []any{opts.Kind, opts.Kind, opts.Before, opts.Before}

	if err := tx.QueryRowContext(ctx, `
SELECT COUNT(*) FROM decision_queue WHERE `+filter, filterArgs...).Scan(&result.Matched); err != nil {
		return result, fmt.Errorf("prune decisions: count matched: %w", err)
	}

	if opts.Apply && result.Matched > 0 {
		updateArgs := append([]any{time.Now().Unix(), opts.Resolution}, filterArgs...)
		update, err := tx.ExecContext(ctx, `
UPDATE decision_queue
SET resolved_at = ?, resolution = ?
WHERE `+filter, updateArgs...)
		if err != nil {
			return result, fmt.Errorf("prune decisions: apply: %w", err)
		}
		closed, err := update.RowsAffected()
		if err != nil {
			return result, fmt.Errorf("prune decisions: apply: rows affected: %w", err)
		}
		result.Closed = closed
	}

	if err := tx.QueryRowContext(ctx, `
SELECT COUNT(*) FROM decision_queue WHERE `+scope,
		opts.Kind, opts.Kind).Scan(&result.PendingInScope); err != nil {
		return result, fmt.Errorf("prune decisions: count remaining of kind %q: %w", opts.Kind, err)
	}
	if err := tx.QueryRowContext(ctx, `
SELECT COUNT(*) FROM decision_queue WHERE resolved_at IS NULL`).Scan(&result.PendingTotal); err != nil {
		return result, fmt.Errorf("prune decisions: count remaining total: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("prune decisions: commit: %w", err)
	}
	return result, nil
}

// ResolvePendingByKeyPrefix resolves every still-pending row of one kind whose
// dedupe key starts with prefix, and reports how many rows changed.
//
// It is the bounded form of "close the items this evidence covers": a playback
// recovery knows the site/endpoint/vod/line it proved, not the failure class of
// every pending item. A positive limit caps how many of the oldest matches close.
func (s *Store) ResolvePendingByKeyPrefix(ctx context.Context, kind, prefix, resolution string, limit int) (int, error) {
	kind = strings.TrimSpace(kind)
	prefix = strings.TrimSpace(prefix)
	if kind == "" || prefix == "" {
		return 0, nil
	}
	result, err := s.db.ExecContext(ctx, `
UPDATE decision_queue
SET resolved_at = ?, resolution = ?
WHERE id IN (
  SELECT id FROM decision_queue
  WHERE kind = ? AND resolved_at IS NULL AND `+decisionDedupeColumn+` LIKE ? ESCAPE '\'
  ORDER BY id LIMIT ?
)`, time.Now().Unix(), resolution, kind, likePrefix(prefix), normalizeLimit(limit))
	if err != nil {
		return 0, fmt.Errorf("resolve pending %s decisions by prefix %q: %w", kind, prefix, err)
	}
	count, err := result.RowsAffected()
	return int(count), err
}

// likePrefix escapes the LIKE metacharacters in prefix and appends '%', so a key
// containing '_' or '%' cannot widen the match.
func likePrefix(prefix string) string {
	escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(prefix)
	return escaped + "%"
}
