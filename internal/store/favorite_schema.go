package store

import (
	"context"
	"database/sql"
)

// migrateFavorites runs inside the registry upgrade transaction, after v3.
func migrateFavorites(ctx context.Context, tx *sql.Tx) error {
	// Some registries need the legacy download-job repair but already
	// have these tables. Only accept the complete favorite schema.
	var installed bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='favorite_sync')").Scan(&installed); err != nil {
		return err
	}
	if installed {
		if _, err := tx.ExecContext(ctx, `SELECT f.generation,f.server_id,f.subject_id,f.policy,f.revision,f.completed,f.reason,
 f.last_attempt,f.last_success,f.closed_at,m.generation,m.entry_id,m.media_type,m.tmdb_id,m.name,m.matched_id,
 m.disposition,m.initial_seasons,m.reason,r.artifact_id,r.intent_id,i.favorite_generation,i.allowed_seasons,i.min_quality,i.end_reason
 FROM favorite_sync f, favorite_member m, artifact_retention r, local_save_intent i LIMIT 0`); err != nil {
			return ErrSchemaIncompatible
		}
		return nil
	}
	_, err := tx.ExecContext(ctx, `
CREATE TABLE favorite_sync (
  generation   INTEGER PRIMARY KEY AUTOINCREMENT,
  server_id    TEXT NOT NULL,
  subject_id   TEXT NOT NULL,
  policy       TEXT NOT NULL,
  revision     INTEGER NOT NULL DEFAULT 0,
  completed    INTEGER NOT NULL DEFAULT 0,
  reason       TEXT NOT NULL,
  last_attempt INTEGER NOT NULL DEFAULT 0,
  last_success INTEGER NOT NULL DEFAULT 0,
  closed_at    INTEGER,
  CHECK (revision >= completed AND completed >= 0)
);
CREATE UNIQUE INDEX ux_favorite_current ON favorite_sync((1)) WHERE closed_at IS NULL;
CREATE TABLE favorite_member (
  generation      INTEGER NOT NULL REFERENCES favorite_sync(generation),
  entry_id        TEXT NOT NULL,
  media_type      TEXT NOT NULL,
  tmdb_id         INTEGER NOT NULL,
  name            TEXT NOT NULL,
  matched_id      INTEGER NOT NULL,
  disposition     TEXT NOT NULL CHECK (disposition IN ('ignored','authorized','manual')),
  initial_seasons TEXT NOT NULL,
  reason          TEXT NOT NULL,
  PRIMARY KEY (generation, entry_id)
);
CREATE INDEX ix_favorite_match ON favorite_member(generation, matched_id, disposition);
ALTER TABLE local_save_intent ADD COLUMN favorite_generation INTEGER REFERENCES favorite_sync(generation);
ALTER TABLE local_save_intent ADD COLUMN allowed_seasons TEXT NOT NULL DEFAULT '[]';
ALTER TABLE local_save_intent ADD COLUMN min_quality TEXT NOT NULL DEFAULT '';
ALTER TABLE local_save_intent ADD COLUMN end_reason TEXT NOT NULL DEFAULT '';
UPDATE local_save_intent SET state='canceled', revision=revision+1, canceled_at=unixepoch(),
  updated_at=unixepoch(), end_reason='legacy_unverified'
WHERE mode='follow_favorite' AND state='active';

CREATE TABLE artifact_retention (
  artifact_id INTEGER PRIMARY KEY REFERENCES artifact(id) ON DELETE CASCADE,
  intent_id   INTEGER NOT NULL REFERENCES local_save_intent(id)
);
CREATE INDEX ix_ingest_coordinate ON library_ingest(tmdb_id, season, episode)
WHERE state IN ('prepared','published','rolling_back');
`)
	return err
}

// Read-only previews and OpenExisting can still see a v2 or v3 database.
func hasFavoriteSchema(ctx context.Context, q queryer) (bool, error) {
	var version int
	err := q.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)
	return version >= 4, err
}
