package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// WriteArtifact records a file written into the media library. It returns
// ErrExists when the path is already registered. scanned is stored exactly as
// given: nil means "unknown", which ListPendingScan does not report.
//
// verified_at is stored exactly as given too: a non-NULL value is
// the time the write-time structural check passed, NULL means "never verified".
// The materializer sets it at insert time, so a row and its proof of
// playability are one write, never two writes that a crash can separate.
func (s *Store) WriteArtifact(ctx context.Context, artifact *registry.Artifact) error {
	return writeArtifact(ctx, s.db, artifact)
}

func writeArtifact(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, artifact *registry.Artifact) error {
	_, err := writeArtifactRow(ctx, db, artifact)
	return err
}

func writeArtifactRow(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, artifact *registry.Artifact) (int64, error) {
	if artifact == nil {
		return 0, errors.New("write artifact: nil artifact")
	}
	// a withdrawal marker is the persisted decision that this coordinate
	// must not be in the library. The guard is part of the INSERT, not a separate
	// check-then-write, so a marker written between a caller's preview and this
	// statement still refuses the row (no time-of-check/time-of-use gap inside the
	// database). Title scope covers every coordinate; episode scope matches the
	// exact (season, episode). Rows without tmdb_id cannot match a marker.
	result, err := db.ExecContext(ctx, `
INSERT INTO artifact (
  tmdb_id, season, episode, path, kind, written_at, scanned, verified_at,
  task_id, format, bytes
)
SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
WHERE NOT EXISTS (
  SELECT 1 FROM withdrawal w
  WHERE w.tmdb_id = ?
    AND w.restored_at IS NULL
    AND (w.scope = 'title'
      OR (w.scope = 'episode' AND w.season IS ? AND w.episode IS ?))
)`,
		artifact.TMDBID,
		artifact.Season,
		artifact.Episode,
		artifact.Path,
		artifact.Kind,
		artifact.WrittenAt,
		artifact.Scanned,
		artifact.VerifiedAt,
		artifact.TaskID,
		artifact.Format,
		artifact.Bytes,
		artifact.TMDBID,
		artifact.Season,
		artifact.Episode,
	)
	if err != nil {
		if isConstraintViolation(err) {
			return 0, fmt.Errorf("write artifact %q: %w", derefString(artifact.Path), ErrExists)
		}
		return 0, fmt.Errorf("write artifact %q: %w", derefString(artifact.Path), err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("write artifact %q: rows affected: %w", derefString(artifact.Path), err)
	}
	if affected == 0 {
		return 0, fmt.Errorf("write artifact %q (tmdb=%d S%02dE%02d): %w: withdrawal mark forbids registration",
			derefString(artifact.Path), derefInt64(artifact.TMDBID),
			derefInt(artifact.Season), derefInt(artifact.Episode), ErrWithdrawn)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("write artifact %q: last insert id: %w", derefString(artifact.Path), err)
	}
	return id, nil
}

// WriteCopiedArtifacts registers one completed download as a unit. Retrying a
// committed copy accepts the same registrations. A conflicting path rolls back
// the whole batch, so a partially registered set cannot look like a finished copy.
func (s *Store) WriteCopiedArtifacts(ctx context.Context, artifacts []registry.Artifact) (written, existing int, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	for i := range artifacts {
		duplicate, err := registerArtifact(ctx, tx, &artifacts[i])
		if err != nil {
			return 0, 0, err
		}
		if duplicate {
			existing++
		} else {
			written++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return written, existing, nil
}

func registerArtifact(ctx context.Context, tx *sql.Tx, row *registry.Artifact) (bool, error) {
	err := writeArtifact(ctx, tx, row)
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, ErrExists) {
		return false, err
	}
	var same bool
	err = tx.QueryRowContext(ctx, `
SELECT EXISTS (
  SELECT 1 FROM artifact WHERE path = ?
    AND tmdb_id IS ? AND season IS ? AND episode IS ?
    AND lower(trim(kind)) IS lower(trim(?))
)`, row.Path, row.TMDBID, row.Season, row.Episode, row.Kind).Scan(&same)
	if err != nil {
		return false, fmt.Errorf("check existing artifact %q: %w", derefString(row.Path), err)
	}
	if !same {
		return false, fmt.Errorf("write artifact %q: %w", derefString(row.Path), ErrArtifactConflict)
	}
	return true, nil
}

var ErrMaterializedState = errors.New("cannot update episode state")

func (s *Store) RegisterMaterialized(ctx context.Context, row *registry.Artifact) (bool, error) {
	if row == nil || row.TMDBID == nil {
		return false, errors.New("artifact registration requires a title ID")
	}
	var duplicate bool
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		duplicate, err = registerArtifact(ctx, tx, row)
		if err != nil || row.Season == nil || row.Episode == nil {
			return err
		}
		err = advanceEpisodeState(ctx, tx, *row.TMDBID, *row.Season, *row.Episode, EpisodeStateMaterialized)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: %w", ErrMaterializedState, err)
		}
		return nil
	})
	return duplicate, err
}

// GetArtifact returns one artifact row by id. It is the read side of the
// checked deletes (`DeleteArtifactChecked` needs the full row identity, and a
// plan only carries the id).
func (s *Store) GetArtifact(ctx context.Context, id int64) (*registry.Artifact, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT id, tmdb_id, season, episode, path, kind, written_at, scanned, verified_at,
       task_id, format, bytes
FROM artifact
WHERE id = ?`, id)
	var artifact registry.Artifact
	err := row.Scan(&artifact.ID, &artifact.TMDBID, &artifact.Season, &artifact.Episode,
		&artifact.Path, &artifact.Kind, &artifact.WrittenAt, &artifact.Scanned, &artifact.VerifiedAt,
		&artifact.TaskID, &artifact.Format, &artifact.Bytes)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("artifact %d: %w", id, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("get artifact %d: %w", id, err)
	}
	return &artifact, nil
}

// MarkArtifactScanned records that 飞牛 has indexed the artifact at path.
// It returns ErrNotFound when no artifact has that path.
func (s *Store) MarkArtifactScanned(ctx context.Context, path string) error {
	result, err := s.db.ExecContext(ctx, `
UPDATE artifact
SET scanned = 1
WHERE path = ?`, path)
	if err != nil {
		return fmt.Errorf("mark artifact %q scanned: %w", path, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("mark artifact %q scanned: %w", path, err)
	}
	if affected == 0 {
		return fmt.Errorf("mark artifact %q scanned: %w", path, ErrNotFound)
	}
	return nil
}

// ListArtifacts returns every artifact row, oldest first. A limit <= 0 means
// "no limit".
//
// It exists for the disk reconciliation: `rk doctor` has to look at
// the whole table, not one title, because a title can own several artifacts and
// an orphaned artifact may point at no title at all. The query is read-only.
func (s *Store) ListArtifacts(ctx context.Context, limit int) ([]registry.Artifact, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, tmdb_id, season, episode, path, kind, written_at, scanned, verified_at,
       task_id, format, bytes
FROM artifact
ORDER BY id
LIMIT ?`, normalizeLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("list artifacts: %w", err)
	}
	defer rows.Close()

	var artifacts []registry.Artifact
	for rows.Next() {
		var artifact registry.Artifact
		if err := rows.Scan(
			&artifact.ID,
			&artifact.TMDBID,
			&artifact.Season,
			&artifact.Episode,
			&artifact.Path,
			&artifact.Kind,
			&artifact.WrittenAt,
			&artifact.Scanned,
			&artifact.VerifiedAt,
			&artifact.TaskID,
			&artifact.Format,
			&artifact.Bytes,
		); err != nil {
			return nil, fmt.Errorf("list artifacts: scan row: %w", err)
		}
		artifacts = append(artifacts, artifact)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list artifacts: %w", err)
	}
	return artifacts, nil
}

// ListPendingScan returns the artifacts with scanned = 0, oldest first. Rows
// whose scanned value is NULL are "unknown", not pending, and are skipped.
// A limit <= 0 means "no limit".
func (s *Store) ListPendingScan(ctx context.Context, limit int) ([]registry.Artifact, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, tmdb_id, season, episode, path, kind, written_at, scanned, verified_at,
       task_id, format, bytes
FROM artifact
WHERE scanned = 0
ORDER BY id
LIMIT ?`, normalizeLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("list pending scan: %w", err)
	}
	defer rows.Close()

	var artifacts []registry.Artifact
	for rows.Next() {
		var artifact registry.Artifact
		if err := rows.Scan(
			&artifact.ID,
			&artifact.TMDBID,
			&artifact.Season,
			&artifact.Episode,
			&artifact.Path,
			&artifact.Kind,
			&artifact.WrittenAt,
			&artifact.Scanned,
			&artifact.VerifiedAt,
			&artifact.TaskID,
			&artifact.Format,
			&artifact.Bytes,
		); err != nil {
			return nil, fmt.Errorf("list pending scan: scan row: %w", err)
		}
		artifacts = append(artifacts, artifact)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list pending scan: %w", err)
	}
	return artifacts, nil
}

// ArtifactFilter narrows ListArtifactsFiltered. The zero value means "every
// row", which is what `rk artifact verify` walks by default.
//
// Kind matches artifact.kind exactly ("strm" / "mp4"); an empty Kind keeps
// every kind, including NULL. TMDBID filters one title; 0 keeps every title.
// Limit caps the result after filtering; <= 0 means no cap.
type ArtifactFilter struct {
	Season   int
	Episodes []EpisodeRange
	Kind     string
	TMDBID   int64
	Limit    int
	// Order selects the row order. Empty is ArtifactOrderID (id ascending, the
	// historical order). ArtifactOrderVerifyDue puts the rows with the oldest
	// verification evidence first (never-verified rows before those, then
	// verified_at ascending, then id) so a bounded spot check walks the whole
	// library across runs instead of re-checking the first N every time.
	Order string
	// AfterID resumes a walk strictly after this artifact id. It is the
	// continuation point a bounded pass reports.
	//
	// The cursor is the immutable id, not the verify_due sort key: a row that keeps
	// failing never advances verified_at, so a `--limit N` pass would otherwise
	// examine the same failing head forever; and a row that *was* verified moves to
	// a new sort position, which would make a key-based cursor skip or repeat rows.
	// Within the remaining id range the due order still applies, so a pass always
	// starts from the least recently verified of what it is allowed to look at.
	AfterID int64
}

type EpisodeRange struct{ First, Last int }

// Artifact row orders accepted by ListArtifactsFiltered.
const (
	ArtifactOrderID        = ""
	ArtifactOrderVerifyDue = "verify_due"
)

// artifactOrderClause maps an ArtifactFilter.Order onto its ORDER BY body. It is
// a closed table, not string interpolation: an unknown value falls back to id.
func artifactOrderClause(order string) string {
	if order == ArtifactOrderVerifyDue {
		// NULL verified_at first (never verified), then the oldest evidence.
		return "CASE WHEN verified_at IS NULL THEN 0 ELSE 1 END, verified_at, id"
	}
	return "id"
}

// ListArtifactsFiltered returns the artifacts matching filter, oldest first.
//
// It is the read side of `rk artifact verify`: the command must be able to walk
// the whole table (the M2 denominator), one kind, or one title without loading
// and discarding rows itself, and --limit has to cap the *selected* rows, not
// the whole table.
func (s *Store) ListArtifactsFiltered(ctx context.Context, filter ArtifactFilter) ([]registry.Artifact, error) {
	// The order clause comes from the closed table above, never from the caller's
	// string, so this stays a parameterised query with one dynamic ORDER BY.
	query := `
SELECT id, tmdb_id, season, episode, path, kind, written_at, scanned, verified_at,
       task_id, format, bytes
FROM artifact
WHERE (? = '' OR kind = ?)
  AND (? = 0 OR tmdb_id = ?)`
	args := []any{filter.Kind, filter.Kind, filter.TMDBID, filter.TMDBID}
	if filter.Season > 0 {
		query += " AND season = ?"
		args = append(args, filter.Season)
	}
	if len(filter.Episodes) > 0 {
		ranges, err := json.Marshal(filter.Episodes)
		if err != nil {
			return nil, fmt.Errorf("encode episode ranges: %w", err)
		}
		query += `
  AND EXISTS (
    SELECT 1 FROM json_each(?) AS span
    WHERE artifact.episode BETWEEN json_extract(span.value, '$.First') AND json_extract(span.value, '$.Last')
  )`
		args = append(args, string(ranges))
	}
	if filter.AfterID > 0 {
		// Strictly after the reported continuation point, keyed on the immutable id
		// (see ArtifactFilter.AfterID for why the sort key is not the cursor).
		query += `
  AND id > ?`
		args = append(args, filter.AfterID)
	}
	query += `
ORDER BY ` + artifactOrderClause(filter.Order) + `
LIMIT ?`
	args = append(args, normalizeLimit(filter.Limit))
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list artifacts (kind=%q tmdb=%d): %w", filter.Kind, filter.TMDBID, err)
	}
	defer rows.Close()

	var artifacts []registry.Artifact
	for rows.Next() {
		var artifact registry.Artifact
		if err := rows.Scan(
			&artifact.ID,
			&artifact.TMDBID,
			&artifact.Season,
			&artifact.Episode,
			&artifact.Path,
			&artifact.Kind,
			&artifact.WrittenAt,
			&artifact.Scanned,
			&artifact.VerifiedAt,
			&artifact.TaskID,
			&artifact.Format,
			&artifact.Bytes,
		); err != nil {
			return nil, fmt.Errorf("list artifacts (kind=%q tmdb=%d): scan row: %w", filter.Kind, filter.TMDBID, err)
		}
		artifacts = append(artifacts, artifact)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list artifacts (kind=%q tmdb=%d): %w", filter.Kind, filter.TMDBID, err)
	}
	return artifacts, nil
}

// MarkArtifactVerified records a successful re-verification: the
// artifact's URL answered with a playlist whose first tag is #EXTM3U, so
// verified_at advances to at.
//
// Only verified_at is written. path, kind and the title coordinates are never
// part of this statement, and no title state is touched — store.TransitionTitle
// stays the only state writer. It returns ErrNotFound when no artifact has id.
func (s *Store) MarkArtifactVerified(ctx context.Context, id int64, at time.Time) error {
	result, err := s.db.ExecContext(ctx, `
UPDATE artifact
SET verified_at = ?
WHERE id = ?`, at.Unix(), id)
	if err != nil {
		return fmt.Errorf("mark artifact %d verified: %w", id, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("mark artifact %d verified: %w", id, err)
	}
	if affected == 0 {
		return fmt.Errorf("mark artifact %d verified: %w", id, ErrNotFound)
	}
	return nil
}

// MarkArtifactVerifiedChecked is MarkArtifactVerified guarded by the registration
// the verifier actually examined: id + coordinates + path + kind must still match
// (NULL-safe IS). It returns false when the row changed or vanished between the
// probe and the write, so "the URL I proved works" can never be stored on a row
// that meanwhile points at another work.
//
// Like MarkArtifactVerified it writes verified_at and nothing else.
func (s *Store) MarkArtifactVerifiedChecked(ctx context.Context, expected registry.Artifact, at time.Time) (bool, error) {
	result, err := s.db.ExecContext(ctx, `
UPDATE artifact
SET verified_at = ?
WHERE id = ?
  AND tmdb_id IS ?
  AND season IS ?
  AND episode IS ?
  AND path IS ?
  AND kind IS ?`,
		at.Unix(), expected.ID, expected.TMDBID, expected.Season, expected.Episode,
		expected.Path, expected.Kind)
	if err != nil {
		return false, fmt.Errorf("mark artifact %d verified (checked): %w", expected.ID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("mark artifact %d verified (checked): %w", expected.ID, err)
	}
	return affected > 0, nil
}

// DeleteArtifactChecked removes one artifact row only when it still matches the
// row the caller inspected. It returns false when no row matched, so a caller
// can distinguish "removed" from "the registration changed or was already gone".
//
// The predicate is the row identity (id + coordinates + path +
// kind), compared with NULL-safe IS. Deleting by id alone was not enough:
// between the preview and the apply another process could have re-registered
// the same id with a path that now exists, and an unconditional DELETE would
// remove a valid registration. The comparison and the DELETE are one statement,
// so the check cannot be raced.
//
// This is not a general-purpose delete: `rk doctor` deliberately keeps rows for
// missing files (they are the record of what was lost). Reconcile uses it only
// for the opposite direction — a registration whose file is confirmed absent.
// The artifact table has no foreign key to episode, so nothing else is cascaded.
func (s *Store) DeleteArtifactChecked(ctx context.Context, expected registry.Artifact) (bool, error) {
	return deleteArtifactChecked(ctx, s.db, expected)
}

func (s *Store) DeleteUnprotectedArtifactChecked(ctx context.Context, expected registry.Artifact) (bool, error) {
	var removed bool
	err := s.withUnprotectedSaveCoordinate(ctx, derefInt64(expected.TMDBID), derefInt(expected.Season), derefInt(expected.Episode), func(tx *sql.Tx) error {
		var err error
		removed, err = deleteArtifactChecked(ctx, tx, expected)
		return err
	})
	return removed, err
}

func deleteArtifactChecked(ctx context.Context, db queryer, expected registry.Artifact) (bool, error) {
	if expected.ID == 0 {
		return false, errors.New("delete artifact: id is zero")
	}
	result, err := db.ExecContext(ctx, `
DELETE FROM artifact
WHERE id = ?
  AND tmdb_id IS ? AND season IS ? AND episode IS ?
  AND path IS ? AND kind IS ?`,
		expected.ID, expected.TMDBID, expected.Season, expected.Episode, expected.Path, expected.Kind)
	if err != nil {
		return false, fmt.Errorf("delete artifact %d: %w", expected.ID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("delete artifact %d: %w", expected.ID, err)
	}
	return affected > 0, nil
}

// ListArtifactsByPath returns the rows registered for one path, oldest first.
// artifact.path is UNIQUE, so normally there is at most one; the slice form lets
// a caller report a pre-existing row instead of treating ErrExists as success
// without checking whose coordinates it carries.
func (s *Store) ListArtifactsByPath(ctx context.Context, path string) ([]registry.Artifact, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, tmdb_id, season, episode, path, kind, written_at, scanned, verified_at,
       task_id, format, bytes
FROM artifact
WHERE path = ?
ORDER BY id`, path)
	if err != nil {
		return nil, fmt.Errorf("list artifacts by path %q: %w", path, err)
	}
	defer rows.Close()

	var artifacts []registry.Artifact
	for rows.Next() {
		var artifact registry.Artifact
		if err := rows.Scan(
			&artifact.ID,
			&artifact.TMDBID,
			&artifact.Season,
			&artifact.Episode,
			&artifact.Path,
			&artifact.Kind,
			&artifact.WrittenAt,
			&artifact.Scanned,
			&artifact.VerifiedAt,
			&artifact.TaskID,
			&artifact.Format,
			&artifact.Bytes,
		); err != nil {
			return nil, fmt.Errorf("list artifacts by path %q: scan row: %w", path, err)
		}
		artifacts = append(artifacts, artifact)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list artifacts by path %q: %w", path, err)
	}
	return artifacts, nil
}

// derefInt / derefInt64 render nullable coordinates for messages. They are not
// ownership checks; the guarded INSERT above compares with NULL-safe IS.
func derefInt(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}

func derefInt64(value *int64) int64 {
	if value == nil {
		return 0
	}
	return *value
}

// derefString is only used to make error messages readable for nullable paths.
func derefString(value *string) string {
	if value == nil {
		return "<nil>"
	}
	return *value
}

func (s *Store) HasEpisodeArtifact(ctx context.Context, tmdbID int64, season, episode int) (bool, error) {
	var found bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM artifact WHERE tmdb_id=? AND season=? AND episode=?)", tmdbID, season, episode).Scan(&found)
	return found, err
}
