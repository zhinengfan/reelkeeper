package registry

import (
	"errors"
	"fmt"
	"strings"
)

// Ingest states. The invariant is that every publish credential (staging
// dev/ino/sha, final path, old strm identity and rollback path) is persisted in
// prepared before the file becomes visible in the library.
type IngestState string

const (
	IngestPrepared    IngestState = "prepared"
	IngestPublished   IngestState = "published"
	IngestCommitted   IngestState = "committed"
	IngestRollingBack IngestState = "rolling_back"
	IngestRolledBack  IngestState = "rolled_back"
)

var knownIngestStates = map[IngestState]struct{}{
	IngestPrepared:    {},
	IngestPublished:   {},
	IngestCommitted:   {},
	IngestRollingBack: {},
	IngestRolledBack:  {},
}

// ingestTransitions is the legal ingest graph. A direct rollback from a
// prepared/published/committed row is allowed because a single compensation
// step may be the only safe action; rolling_back remains available when the
// caller wants to persist the intent before touching files.
var ingestTransitions = map[IngestState][]IngestState{
	IngestPrepared:    {IngestPublished, IngestRollingBack, IngestRolledBack},
	IngestPublished:   {IngestCommitted, IngestRollingBack, IngestRolledBack},
	IngestCommitted:   {IngestRollingBack, IngestRolledBack},
	IngestRollingBack: {IngestRolledBack},
}

// Terminal reports a state with no outgoing edge.
func (s IngestState) Terminal() bool {
	return s == IngestRolledBack
}

// ValidIngestTransition reports whether from -> to is a legal ingest move.
func ValidIngestTransition(from, to IngestState) bool {
	if _, ok := knownIngestStates[from]; !ok {
		return false
	}
	if _, ok := knownIngestStates[to]; !ok {
		return false
	}
	if from == to || from.Terminal() {
		return false
	}
	for _, next := range ingestTransitions[from] {
		if next == to {
			return true
		}
	}
	return false
}

// LibraryIngest is the persisted evidence of one publish/rollback. Version is
// the optimistic CAS counter; PreparedVersion and CommittedVersion are the
// provenance values a crash-recovery reader compares.
type LibraryIngest struct {
	ID                  int64       `db:"id"`
	AttemptID           int64       `db:"attempt_id"`
	MediaType           string      `db:"media_type"`
	TMDBID              int64       `db:"tmdb_id"`
	Season              *int        `db:"season"`
	Episode             *int        `db:"episode"`
	State               IngestState `db:"state"`
	MediaRootID         *string     `db:"media_root_id"`
	StagingPath         string      `db:"staging_path"`
	StagedDev           int64       `db:"staged_dev"`
	StagedIno           int64       `db:"staged_ino"`
	StagedSHA256        string      `db:"staged_sha256"`
	StagedBytes         int64       `db:"staged_bytes"`
	Format              string      `db:"format"`
	FinalPath           string      `db:"final_path"`
	OldStrmArtifactID   *int64      `db:"old_strm_artifact_id"`
	OldStrmPath         *string     `db:"old_strm_path"`
	OldStrmSHA256       *string     `db:"old_strm_sha256"`
	RollbackArchivePath *string     `db:"rollback_archive_path"`
	Version             int64       `db:"version"`
	PreparedVersion     int64       `db:"prepared_version"`
	CommittedVersion    *int64      `db:"committed_version"`
	RollbackReason      *string     `db:"rollback_reason"`
	CleanedAt           *int64      `db:"cleaned_at"`
	ScanNotifiedAt      *int64      `db:"scan_notified_at"`
	CreatedAt           int64       `db:"created_at"`
	UpdatedAt           int64       `db:"updated_at"`
	FinishedAt          *int64      `db:"finished_at"`
}

// ValidLibraryIngest checks the coordinate shape and the prepared evidence that
// must exist before publish. A zero dev/ino cannot identify the staged file and
// is therefore rejected rather than recorded as unknown evidence.
func ValidLibraryIngest(i *LibraryIngest) error {
	if i == nil {
		return errors.New("library ingest: nil row")
	}
	if i.AttemptID <= 0 {
		return fmt.Errorf("library ingest: attempt_id must be > 0, got %d", i.AttemptID)
	}
	if i.TMDBID <= 0 {
		return fmt.Errorf("library ingest: tmdb_id must be > 0, got %d", i.TMDBID)
	}
	if err := validMediaType(i.MediaType); err != nil {
		return fmt.Errorf("library ingest: %w", err)
	}
	switch i.MediaType {
	case "tv":
		if i.Season == nil || i.Episode == nil || *i.Season <= 0 || *i.Episode <= 0 {
			return errors.New("library ingest: a tv ingest requires season/episode > 0")
		}
	case "movie":
		if i.Season != nil || i.Episode != nil {
			return errors.New("library ingest: a movie ingest must not carry season/episode")
		}
	}
	if _, ok := knownIngestStates[i.State]; !ok {
		return fmt.Errorf("library ingest: unknown state %q", i.State)
	}
	if strings.TrimSpace(i.StagingPath) == "" {
		return errors.New("library ingest: staging_path is required")
	}
	if i.StagedDev <= 0 || i.StagedIno <= 0 {
		return errors.New("library ingest: staged_dev and staged_ino must be > 0")
	}
	if strings.TrimSpace(i.StagedSHA256) == "" {
		return errors.New("library ingest: staged_sha256 is required")
	}
	if strings.TrimSpace(i.FinalPath) == "" {
		return errors.New("library ingest: final_path is required")
	}
	hasOldStrm := i.OldStrmArtifactID != nil || i.OldStrmPath != nil || i.OldStrmSHA256 != nil
	if hasOldStrm && (i.OldStrmArtifactID == nil || *i.OldStrmArtifactID <= 0 ||
		i.OldStrmPath == nil || strings.TrimSpace(*i.OldStrmPath) == "" ||
		i.OldStrmSHA256 == nil || strings.TrimSpace(*i.OldStrmSHA256) == "") {
		return errors.New("library ingest: old strm artifact id, path and sha256 must be recorded together")
	}
	if i.Version < 0 {
		return fmt.Errorf("library ingest: version must not be negative, got %d", i.Version)
	}
	return nil
}
