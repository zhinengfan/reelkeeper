package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// IncrementCorrectionHit records one hit of a corrections.yaml pattern.
//
// The counter lives in SQLite, never in the YAML: rules stay human-editable and
// git-stable, while "which rule is actually useful" remains queryable
// A pattern is a stable key because rules.Validate rejects
// duplicate patterns.
func (s *Store) IncrementCorrectionHit(ctx context.Context, pattern string) error {
	if pattern == "" {
		return errors.New("increment correction hit: empty pattern")
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO correction_stat (pattern, hits, last_hit_at)
VALUES (?, 1, ?)
ON CONFLICT(pattern) DO UPDATE SET
  hits = correction_stat.hits + 1,
  last_hit_at = excluded.last_hit_at`,
		pattern, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("increment correction hit %q: %w", pattern, err)
	}
	return nil
}

// CorrectionHitCount returns the hits of one pattern; an unseen pattern is 0.
func (s *Store) CorrectionHitCount(ctx context.Context, pattern string) (int64, error) {
	var hits int64
	err := s.db.QueryRowContext(ctx, `
SELECT hits FROM correction_stat WHERE pattern = ?`, pattern).Scan(&hits)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("correction hit count %q: %w", pattern, err)
	}
	return hits, nil
}

// CorrectionHitCounts returns every recorded pattern and its hit count.
func (s *Store) CorrectionHitCounts(ctx context.Context) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT pattern, hits FROM correction_stat ORDER BY pattern`)
	if err != nil {
		return nil, fmt.Errorf("correction hit counts: %w", err)
	}
	defer rows.Close()

	counts := make(map[string]int64)
	for rows.Next() {
		var pattern string
		var hits int64
		if err := rows.Scan(&pattern, &hits); err != nil {
			return nil, fmt.Errorf("correction hit counts: scan row: %w", err)
		}
		counts[pattern] = hits
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("correction hit counts: %w", err)
	}
	return counts, nil
}
