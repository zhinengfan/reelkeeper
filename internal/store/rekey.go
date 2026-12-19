package store

// Rekey of a temporary (negative) row. The discovery layer inserts a candidate
// before a TMDB ID exists, so it placeholders with a deterministic negative
// temp id. After a successful match, "insert a new row with the positive id"
// would leave two records of the same title — the negative one stuck at
// Discovered forever, re-run by every auto round — and the event stream would
// record a transition that never happened (the positive row was inserted as
// Matched). The right move: change the temp row's primary key to the positive
// id — no data lost, no orphan left behind, and the event semantics stay
// accurate.

import (
	"context"
	"database/sql"
	"fmt"
)

// RekeyTitle changes a temporary (negative) row's primary key to the positive
// TMDB id.
//
// If the target positive row already exists, the temp row is deleted (the target
// row is the authoritative data); either way the temp row does not survive. The
// whole operation runs in one transaction.
func (s *Store) RekeyTitle(ctx context.Context, from, to int64) error {
	if from >= 0 {
		return fmt.Errorf("rekey title: source %d is not a temporary (negative) id", from)
	}
	if to <= 0 {
		return fmt.Errorf("rekey title: target %d is not a positive id", to)
	}
	return s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var exists int
		err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM title WHERE tmdb_id = ?`, to).Scan(&exists)
		if err != nil {
			return fmt.Errorf("rekey title %d→%d: check target: %w", from, to, err)
		}
		// A retry with an absent source must not retarget a dangling alias.
		if _, err := tx.ExecContext(ctx, `UPDATE alias SET tmdb_id = ?
WHERE tmdb_id = ? AND EXISTS (SELECT 1 FROM title WHERE tmdb_id = ?)`, to, from, from); err != nil {
			return fmt.Errorf("rekey title %d→%d: update aliases: %w", from, to, err)
		}
		if exists > 0 {
			// Target exists: the temp row is duplicate data; drop it.
			if _, err := tx.ExecContext(ctx, `DELETE FROM title WHERE tmdb_id = ?`, from); err != nil {
				return fmt.Errorf("rekey title %d→%d: drop temporary row: %w", from, to, err)
			}
			return nil
		}
		res, err := tx.ExecContext(ctx, `UPDATE title SET tmdb_id = ? WHERE tmdb_id = ?`, to, from)
		if err != nil {
			return fmt.Errorf("rekey title %d→%d: update: %w", from, to, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("rekey title %d→%d: rows: %w", from, to, err)
		}
		if n == 0 {
			return fmt.Errorf("rekey title %d→%d: %w", from, to, ErrNotFound)
		}
		return nil
	})
}
