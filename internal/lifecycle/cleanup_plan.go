package lifecycle

// preview→apply binding.
//
// The first cleanup design re-planned the whole library at --apply time, so a title marked
// Pruned between preview and apply could be deleted unseen. --apply now requires a plan
// written by a dry-run: only those artifact identities/paths are considered, each re-verified
// against the current registry row and file before anything is unlinked. A plan is not a global
// override — a changed file, a moved row, or an artifact not in the plan is left alone.

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
)

// CleanupPlanVersion is the JSON schema version understood by this build: v2 = approved action
// + resolved paths, v3 adds approved episode-level resets (so a plan whose registration cleanup
// finished but whose episode mark did not can finish on a rerun), v4 records the media-root
// identity. Older plans require a fresh preview.
const CleanupPlanVersion = 4

// Approved action vocabulary of one plan entry.
const (
	// CleanupPlanActionDeleteFile approves deleting the registered file, then
	// removing the registration.
	CleanupPlanActionDeleteFile = CleanupActionDeleteFile
	// CleanupPlanActionRemoveRegistration approves removing a registration whose
	// file was already missing at preview time. It never authorizes a deletion.
	CleanupPlanActionRemoveRegistration = CleanupActionRemoveRegistration
)

// ErrCleanupPlanRequired marks --apply without a previewed plan.
var ErrCleanupPlanRequired = errors.New("lifecycle: cleanup --apply requires a previewed plan")

// ErrCleanupPlanInvalid marks a plan that does not belong to this library/version.
var ErrCleanupPlanInvalid = errors.New("lifecycle: cleanup plan does not match this library")

// CleanupPlan is the exact set of Pruned artifacts an operator previewed.
type CleanupPlan struct {
	Version    int                `json:"version"`
	MediaRoot  string             `json:"media_root"`
	RootReal   string             `json:"root_real"`
	RootID     bool               `json:"root_id_available"`
	RootDevice uint64             `json:"root_device,omitempty"`
	RootInode  uint64             `json:"root_inode,omitempty"`
	StoredRoot string             `json:"stored_root,omitempty"`
	Entries    []CleanupPlanEntry `json:"entries"`
	// Resets are the episode completion marks the preview approved correcting
	// (materialized → missing) for coordinates that already had no artifact row.
	// They are the only way a plan-bound apply can finish an interrupted run
	// whose registration is already gone.
	Resets []CleanupPlanReset `json:"resets,omitempty"`
}

// CleanupPlanReset is one approved episode-level correction.
type CleanupPlanReset struct {
	TMDBID  int64 `json:"tmdb_id"`
	Season  int   `json:"season"`
	Episode int   `json:"episode"`
}

// CleanupPlanEntry identifies one artifact and the action the operator approved
// at preview time. Apply re-reads the row and file; it never trusts size/mtime
// as ownership evidence, and it never upgrades a row-only approval into a
// deletion.
type CleanupPlanEntry struct {
	ArtifactID int64 `json:"artifact_id"`
	TMDBID     int64 `json:"tmdb_id"`
	Season     int   `json:"season,omitempty"`
	Episode    int   `json:"episode,omitempty"`
	// Action is CleanupPlanActionDeleteFile or
	// CleanupPlanActionRemoveRegistration (row-only). Required: an entry without
	// an approved action authorizes nothing.
	Action string `json:"action"`
	// Path is the path that was inspected at preview time (media-root spelling).
	Path string `json:"path"`
	// ResolvedPath is the symlink-resolved file path at preview time. Apply
	// requires the same resolved file before deleting, so a media root whose
	// symlink now points at another disk cannot be cleaned through this plan.
	ResolvedPath string `json:"resolved_path,omitempty"`
	// ResolvedDir is the symlink-resolved parent directory at preview time. It is
	// checked even when the file is gone, so a retargeted media root cannot turn
	// into a row-only removal of a registration whose file still exists
	// elsewhere.
	ResolvedDir  string `json:"resolved_dir,omitempty"`
	RegistryPath string `json:"registry_path"`
	Kind         string `json:"kind"`
	SizeBytes    int64  `json:"size_bytes,omitempty"`
}

// validate checks the plan belongs to this library and returns its entries by
// artifact ID. Duplicate IDs are rejected: one plan entry must identify one row.
func (p *CleanupPlan) validate(root *libraryfile.RootGuard, storedRoot string) (map[int64]CleanupPlanEntry, map[libraryEpisodeKey]bool, error) {
	if p == nil {
		return nil, nil, fmt.Errorf("%w: nil plan", ErrCleanupPlanInvalid)
	}
	if p.Version != CleanupPlanVersion {
		return nil, nil, fmt.Errorf("%w: version=%d, want %d", ErrCleanupPlanInvalid, p.Version, CleanupPlanVersion)
	}
	if filepath.Clean(p.MediaRoot) != root.Lexical() || p.RootReal != root.Real() {
		return nil, nil, fmt.Errorf("%w: media root or resolved target does not match the plan; preview again", ErrCleanupPlanInvalid)
	}
	device, inode, hasID := root.Identity()
	if hasID != p.RootID || (hasID && (device != p.RootDevice || inode != p.RootInode)) {
		return nil, nil, fmt.Errorf("%w: media root device or inode does not match the plan; preview again", ErrCleanupPlanInvalid)
	}
	if filepath.Clean(p.StoredRoot) != filepath.Clean(storedRoot) {
		return nil, nil, fmt.Errorf("%w: plan stored_root=%q, current=%q", ErrCleanupPlanInvalid, p.StoredRoot, storedRoot)
	}
	entries := make(map[int64]CleanupPlanEntry, len(p.Entries))
	for _, entry := range p.Entries {
		if entry.ArtifactID == 0 || entry.Path == "" || entry.RegistryPath == "" {
			return nil, nil, fmt.Errorf("%w: entry %+v is missing artifact id/path", ErrCleanupPlanInvalid, entry)
		}
		switch entry.Action {
		case CleanupPlanActionDeleteFile, CleanupPlanActionRemoveRegistration:
		default:
			return nil, nil, fmt.Errorf("%w: entry %d has no approved action (got %q)",
				ErrCleanupPlanInvalid, entry.ArtifactID, entry.Action)
		}
		if _, duplicate := entries[entry.ArtifactID]; duplicate {
			return nil, nil, fmt.Errorf("%w: duplicate artifact_id %d", ErrCleanupPlanInvalid, entry.ArtifactID)
		}
		entries[entry.ArtifactID] = entry
	}
	resets := make(map[libraryEpisodeKey]bool, len(p.Resets))
	for _, reset := range p.Resets {
		if reset.TMDBID == 0 || reset.Season <= 0 || reset.Episode <= 0 {
			return nil, nil, fmt.Errorf("%w: reset %+v is missing coordinates", ErrCleanupPlanInvalid, reset)
		}
		resets[libraryEpisodeKey{reset.TMDBID, reset.Season, reset.Episode}] = true
	}
	return entries, resets, nil
}

// cleanupPlanFromReport builds the persisted plan from a dry-run report.
// delete-file and remove-registration actions approve file/registration work;
// reset-episode actions approve only the episode-level correction of a
// coordinate that already had no artifact row. Skips approve nothing.
func cleanupPlanFromReport(report *LibraryCleanupReport, root *libraryfile.RootGuard) *CleanupPlan {
	plan := &CleanupPlan{
		Version:    CleanupPlanVersion,
		MediaRoot:  report.MediaRoot,
		RootReal:   root.Real(),
		StoredRoot: report.StoredRoot,
	}
	plan.RootDevice, plan.RootInode, plan.RootID = root.Identity()
	seen := make(map[int64]struct{})
	for _, action := range report.Actions {
		if action.ArtifactID == 0 {
			continue
		}
		switch action.Action {
		case CleanupActionDeleteFile, CleanupActionRemoveRegistration:
		default:
			continue
		}
		if _, duplicate := seen[action.ArtifactID]; duplicate {
			continue
		}
		seen[action.ArtifactID] = struct{}{}
		entry := CleanupPlanEntry{
			ArtifactID:   action.ArtifactID,
			TMDBID:       action.TMDBID,
			Season:       action.Season,
			Episode:      action.Episode,
			Action:       action.Action,
			Path:         action.Path,
			RegistryPath: action.RegistryPath,
			Kind:         action.Kind,
			SizeBytes:    action.SizeBytes,
		}
		if action.Action == CleanupPlanActionDeleteFile {
			entry.ResolvedPath = resolveRealPath(action.Path)
			entry.ResolvedDir = resolveRealDir(action.Path)
		} else {
			// A row-only approval still records the directory identity so a
			// retargeted media root cannot hide a reappearing file.
			entry.ResolvedDir = resolveRealDir(action.Path)
		}
		plan.Entries = append(plan.Entries, entry)
	}
	seenReset := make(map[libraryEpisodeKey]bool)
	for _, action := range report.Actions {
		if action.Action != CleanupActionResetEpisode {
			continue
		}
		if action.Season <= 0 || action.Episode <= 0 {
			continue
		}
		key := libraryEpisodeKey{action.TMDBID, action.Season, action.Episode}
		if seenReset[key] {
			continue
		}
		seenReset[key] = true
		plan.Resets = append(plan.Resets, CleanupPlanReset{
			TMDBID: action.TMDBID, Season: action.Season, Episode: action.Episode,
		})
	}
	return plan
}

// resolveRealPath returns the symlink-resolved file path, or "" when it cannot
// be resolved (the caller then treats the entry as unverifiable).
func resolveRealPath(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return ""
	}
	return resolved
}

// resolveRealDir returns the symlink-resolved parent directory, or "" when the
// directory does not resolve (missing parent).
func resolveRealDir(path string) string {
	resolved, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return ""
	}
	return resolved
}

// cleanupPlanEntryMatchesArtifact is the row-identity half of plan binding.
func cleanupPlanEntryMatchesArtifact(entry CleanupPlanEntry, artifactID int64, tmdbID int64, season, episode int, registryPath, kind string) bool {
	if entry.ArtifactID != artifactID || entry.TMDBID != tmdbID {
		return false
	}
	if entry.Season != season || entry.Episode != episode {
		return false
	}
	if filepath.Clean(entry.RegistryPath) != filepath.Clean(registryPath) {
		return false
	}
	return entry.Kind == kind
}
