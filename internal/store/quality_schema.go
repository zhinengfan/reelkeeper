package store

import (
	"context"
	"database/sql"
)

// A v3 target was a search requirement. Its probe tolerance comes from the
// legacy rules, so do not invent pixel measurements or a policy revision.
func migrateQualityV4(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
ALTER TABLE download_job ADD COLUMN min_quality TEXT NOT NULL DEFAULT '';
ALTER TABLE download_job ADD COLUMN quality_upgrade TEXT NOT NULL DEFAULT 'manual' CHECK (quality_upgrade IN ('auto','manual'));
ALTER TABLE download_job ADD COLUMN quality_revision TEXT NOT NULL DEFAULT '';
ALTER TABLE download_job ADD COLUMN min_width INTEGER NOT NULL DEFAULT 0 CHECK (min_width >= 0);
ALTER TABLE download_job ADD COLUMN min_height INTEGER NOT NULL DEFAULT 0 CHECK (min_height >= 0);
ALTER TABLE download_job ADD COLUMN legacy_quality INTEGER NOT NULL DEFAULT 1 CHECK (legacy_quality IN (0,1));
ALTER TABLE download_attempt_episode ADD COLUMN measured_width INTEGER NOT NULL DEFAULT 0 CHECK (measured_width >= 0);
ALTER TABLE download_attempt_episode ADD COLUMN measured_height INTEGER NOT NULL DEFAULT 0 CHECK (measured_height >= 0);
UPDATE download_job SET min_quality=target_quality, quality_upgrade=`+legacyUpgrade+`;
CREATE TRIGGER download_job_quality_immutable BEFORE UPDATE ON download_job
WHEN OLD.target_quality IS NOT NEW.target_quality OR OLD.min_quality IS NOT NEW.min_quality
  OR OLD.quality_upgrade IS NOT NEW.quality_upgrade OR OLD.quality_revision IS NOT NEW.quality_revision
  OR OLD.min_width IS NOT NEW.min_width OR OLD.min_height IS NOT NEW.min_height
  OR OLD.legacy_quality IS NOT NEW.legacy_quality
BEGIN SELECT RAISE(ABORT, 'immutable download quality'); END;`)
	return err
}

const legacyUpgrade = `CASE WHEN authorization='intent' AND upgrade_from IS NOT NULL THEN 'auto' ELSE 'manual' END`

// Preflight reads v2/v3 without writing the database.
const jobQualityColumns = `min_quality, quality_upgrade, quality_revision, min_width, min_height, legacy_quality`

func (s *Store) jobQualityColumns() string {
	if s.legacyDownload {
		return `target_quality, ` + legacyUpgrade + `, '', 0, 0, 1`
	}
	return jobQualityColumns
}

const currentJobColumns = "route, pan_cursor, step_failures, " + jobQualityColumns

func (s *Store) jobColumns() string {
	if s.legacyDownload {
		return "'', '', 0, " + s.jobQualityColumns()
	}
	return currentJobColumns
}

func (s *Store) measuredDimensions() string {
	if s.legacyDownload {
		return "0, 0"
	}
	return "COALESCE(measured_width, 0), COALESCE(measured_height, 0)"
}
