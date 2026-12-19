package lifecycle

// Capacity accounting.
//
// `rk library capacity` answers "what is using the media library, and how much would cleanup
// reclaim?" without writing anything. Two numbers must stay separate: the filesystem's total/free
// space (Statfs) covers the whole volume including non-media files and snapshots; the media tree
// is the sum of files under media_root (registered artifact files + regular files no artifact row
// names).
//
// Unowned files are protected: reported for capacity accounting, never deleted by cleanup. Sizes
// are raw os.Stat sizes; sparse files, compression and hard links are not adjusted.

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// LibraryCapacityOptions configures one read-only capacity pass.
type LibraryCapacityOptions struct {
	MediaRoot  string
	StoredRoot string
}

// CapacityBucket is a file count and byte total.
type CapacityBucket struct {
	Files int   `json:"files"`
	Bytes int64 `json:"bytes"`
}

// FileSystemCapacity is the volume holding media_root. It is not the media
// library size: other directories on the same filesystem are included.
type FileSystemCapacity struct {
	TotalBytes int64  `json:"total_bytes"`
	FreeBytes  int64  `json:"free_bytes"`
	UsedBytes  int64  `json:"used_bytes"`
	Err        string `json:"error,omitempty"`
}

// LibraryFileSample is one protected/unowned file in the report.
type LibraryFileSample struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// LibraryCapacityReport is the `rk library capacity` document.
type LibraryCapacityReport struct {
	MediaRoot  string             `json:"media_root"`
	StoredRoot string             `json:"stored_root,omitempty"`
	FileSystem FileSystemCapacity `json:"filesystem"`

	RegistryRows int `json:"registry_rows"`
	// Present is registry rows whose file is a regular file under media_root.
	Present CapacityBucket `json:"present"`
	// Missing/Mismatch are registry-side counts; their bytes are not on disk.
	Missing  CapacityBucket `json:"missing"`
	Mismatch CapacityBucket `json:"mismatch"`
	// Withdrawn is the part of the registry whose coordinates are withdrawn and
	// whose file is absent. It is not missing: the marker explains the
	// absence, and capacity must not make a deliberate withdrawal look like lost
	// data.
	Withdrawn CapacityBucket `json:"withdrawn"`
	// MediaTree is present + unowned regular files under media_root.
	MediaTree CapacityBucket `json:"media_tree"`
	// Unowned regular files have no artifact row and are never deleted by cleanup.
	Unowned        CapacityBucket      `json:"unowned"`
	UnownedSamples []LibraryFileSample `json:"unowned_samples,omitempty"`
	Symlinks       int                 `json:"symlinks"`
	// SymlinkArtifacts are registry rows whose path is a symlink. They are not
	// counted in Present/MediaTree (their target may be an unowned file; counting
	// both would double-count the bytes) and cleanup never deletes them.
	SymlinkArtifacts int `json:"symlink_artifacts"`

	ManagedByKind       map[string]CapacityBucket `json:"managed_by_kind,omitempty"`
	ManagedByTitleState map[string]CapacityBucket `json:"managed_by_title_state,omitempty"`
	// ReclaimablePruned counts trusted Pruned files that cleanup can delete.
	ReclaimablePruned CapacityBucket `json:"reclaimable_pruned"`
	// ProtectedPruned is Pruned present bytes cleanup must keep: mp4 has no
	// write-time content/ownership proof, foreign strm has no verified work identity,
	// and foreign/symlink paths are protected. Reported separately so capacity is
	// not read as "this much can be reclaimed".
	ProtectedPruned         CapacityBucket            `json:"protected_pruned"`
	ProtectedPrunedByReason map[string]CapacityBucket `json:"protected_pruned_by_reason,omitempty"`

	ScanTruncated bool     `json:"scan_truncated,omitempty"`
	Notes         []string `json:"notes,omitempty"`
	Warnings      []string `json:"warnings,omitempty"`
}

// LibraryCapacity computes the capacity report. It never writes: the readonly
// registry handle and the media root are only read.
func (e *Engine) LibraryCapacity(ctx context.Context, opts LibraryCapacityOptions) (*LibraryCapacityReport, error) {
	mediaRoot, err := cleanReconcileRoot(opts.MediaRoot, "--media-root")
	if err != nil {
		return nil, fmt.Errorf("library capacity: %w", err)
	}
	guard, err := newLibraryRootGuard(mediaRoot)
	if err != nil {
		return nil, fmt.Errorf("library capacity: %w", err)
	}
	report := &LibraryCapacityReport{
		MediaRoot:               mediaRoot,
		ManagedByKind:           make(map[string]CapacityBucket),
		ManagedByTitleState:     make(map[string]CapacityBucket),
		ProtectedPrunedByReason: make(map[string]CapacityBucket),
	}
	if strings.TrimSpace(opts.StoredRoot) != "" {
		storedRoot, rootErr := cleanReconcileRoot(opts.StoredRoot, "--stored-root")
		if rootErr != nil {
			return nil, fmt.Errorf("library capacity: %w", rootErr)
		}
		report.StoredRoot = storedRoot
	}
	if e == nil || e.store == nil {
		return nil, ErrNoStore
	}
	lister, ok := e.store.(artifactLister)
	if !ok {
		return nil, fmt.Errorf("library capacity: store cannot list artifacts: %w", ErrNoArtifactStore)
	}
	artifacts, err := lister.ListArtifacts(ctx, 0)
	if err != nil {
		return nil, fmt.Errorf("library capacity: %w", err)
	}
	withdrawals, err := e.loadWithdrawals(ctx, 0)
	if err != nil {
		return nil, fmt.Errorf("library capacity: %w", err)
	}
	report.RegistryRows = len(artifacts)
	if total, free, used, fsErr := filesystemUsage(mediaRoot); fsErr != nil {
		report.FileSystem.Err = fsErr.Error()
	} else {
		report.FileSystem = FileSystemCapacity{TotalBytes: total, FreeBytes: free, UsedBytes: used}
	}

	titles := newTitleStateCache(e)
	registeredRel := make(map[string]struct{}, len(artifacts))
	for _, artifact := range artifacts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		check := checkArtifactOnDisk(artifact, mediaRoot, guard.Real(), report.StoredRoot)
		switch check.Verdict {
		case ArtifactVerdictOK:
			lstat, lstatErr := os.Lstat(check.Resolved)
			if lstatErr != nil {
				report.Warnings = append(report.Warnings,
					fmt.Sprintf("capacity: lstat %q failed after the disk check: %v", check.Resolved, lstatErr))
				continue
			}
			if lstat.Mode()&os.ModeSymlink != 0 {
				// The final component is a symlink. The target may be an unowned
				// file under the same root; counting both would double-count it.
				report.SymlinkArtifacts++
				continue
			}
			info, statErr := os.Stat(check.Resolved)
			if statErr != nil {
				report.Warnings = append(report.Warnings,
					fmt.Sprintf("capacity: stat %q failed after the disk check: %v", check.Resolved, statErr))
				continue
			}
			size := info.Size()
			report.Present.Files++
			report.Present.Bytes += size
			kind := strings.TrimSpace(check.Kind)
			if kind == "" {
				kind = "unknown"
			}
			addBucket(report.ManagedByKind, kind, size)
			state := titles.state(ctx, derefInt64(check.TMDBID))
			if state == "" {
				state = "unknown"
			}
			addBucket(report.ManagedByTitleState, state, size)
			if state == registry.StatePruned.String() {
				facts := prunedFileFacts{
					TMDBID: derefInt64(check.TMDBID), Season: derefInt(check.Season),
					Episode: derefInt(check.Episode), Kind: kind, Path: check.Resolved,
				}
				evidence := prunedDeletionEvidence(facts)
				if evidence.Eligible {
					protected, err := saveIntentProtects(ctx, e.store, facts.TMDBID, facts.Season, facts.Episode)
					if err != nil {
						return nil, fmt.Errorf("library capacity: %s: %w", ReasonSaveIntentLookupError, err)
					}
					if protected {
						evidence = prunedEvidence{Category: ReasonSaveIntentProtected}
					}
				}

				if evidence.Eligible {
					report.ReclaimablePruned.Files++
					report.ReclaimablePruned.Bytes += size
				} else {
					report.ProtectedPruned.Files++
					report.ProtectedPruned.Bytes += size
					addBucket(report.ProtectedPrunedByReason, evidence.Category, size)
				}
			}
			addRegisteredRel(registeredRel, mediaRoot, guard.Real(), check.Resolved)
		case ArtifactVerdictMissing:
			if check.TMDBID != nil && withdrawals.blocks(*check.TMDBID, derefInt(check.Season), derefInt(check.Episode)) {
				report.Withdrawn.Files++
				continue
			}
			report.Missing.Files++
		case ArtifactVerdictMismatch:
			report.Mismatch.Files++
		}
	}
	for _, warning := range titles.warnings() {
		report.Warnings = append(report.Warnings, warning)
	}

	unowned, err := scanUnownedFiles(mediaRoot, registeredRel, 10)
	if err != nil {
		return nil, fmt.Errorf("library capacity: %w", err)
	}
	report.Unowned = CapacityBucket{Files: unowned.files, Bytes: unowned.bytes}
	report.UnownedSamples = unowned.samples
	report.Symlinks = unowned.symlinks
	report.ScanTruncated = unowned.truncated
	report.MediaTree = CapacityBucket{
		Files: report.Present.Files + report.Unowned.Files,
		Bytes: report.Present.Bytes + report.Unowned.Bytes,
	}
	for _, warning := range unowned.warnings {
		report.Warnings = append(report.Warnings, warning)
	}
	report.Notes = []string{
		"filesystem reports Statfs totals for the media_root volume, including snapshots and non-media files.",
		"present counts registered regular files under media_root. Missing, mismatched and withdrawn entries contribute no bytes. Withdrawn files are intentionally absent.",
		"media_tree = present + unowned (unregistered regular files under media_root, excluding symlinks and hidden paths).",
		"reclaimable_pruned counts present Pruned files without active save intent whose stable rk strm URL matches the registered TMDB ID, season and episode. Cleanup rechecks before deletion.",
		"protected_pruned groups bytes by reason: active save intent, missing mp4 or strm ownership evidence, mismatched IDs, symlinks or external files.",
		"Symlinks are excluded from present and media_tree and never deleted. Their targets may count as unowned.",
		"Cleanup deletes only registered files of Pruned titles. Unowned and external files stay untouched.",
		"Sizes use os.Stat bytes without adjustments for sparse files, compression or hard links.",
	}
	return report, nil
}

func addBucket(m map[string]CapacityBucket, key string, size int64) {
	bucket := m[key]
	bucket.Files++
	bucket.Bytes += size
	m[key] = bucket
}

// addRegisteredRel records a file as registered under both the configured root
// spelling and its resolved target, so an unowned scan through either spelling
// does not report it.
func addRegisteredRel(set map[string]struct{}, mediaRoot, realRoot, path string) {
	if rel := relativeKey(mediaRoot, path); rel != "" {
		set[rel] = struct{}{}
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		if rel := relativeKey(realRoot, resolved); rel != "" {
			set[rel] = struct{}{}
		}
	}
}

func relativeKey(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	return filepath.Clean(rel)
}

type unownedScan struct {
	files     int
	bytes     int64
	symlinks  int
	samples   []LibraryFileSample
	truncated bool
	warnings  []string
}

// scanUnownedFiles walks media_root (never following symlinks, skipping hidden
// paths such as the registry's .rk) and sums regular files whose relative path
// is not registered. WalkDir uses the configured spelling; registeredRel holds
// both spellings.
func scanUnownedFiles(mediaRoot string, registeredRel map[string]struct{}, sampleLimit int) (unownedScan, error) {
	var out unownedScan
	seen := 0
	err := walkMediaRoot(mediaRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			out.warnings = append(out.warnings, fmt.Sprintf("capacity: skip unreadable path %q: %v", path, walkErr))
			return nil
		}
		if entry.IsDir() {
			if path != mediaRoot && strings.HasPrefix(entry.Name(), ".") {
				return fs.SkipDir
			}
			return nil
		}
		seen++
		if seen > libraryScanLimit {
			out.truncated = true
			return fs.SkipAll
		}
		if strings.HasPrefix(entry.Name(), ".") {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			out.symlinks++
			return nil
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			out.warnings = append(out.warnings, fmt.Sprintf("capacity: stat %q: %v", path, infoErr))
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if _, ok := registeredRel[relativeKey(mediaRoot, path)]; ok {
			return nil
		}
		out.files++
		out.bytes += info.Size()
		if len(out.samples) < sampleLimit {
			out.samples = append(out.samples, LibraryFileSample{Path: path, Bytes: info.Size()})
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	sort.Slice(out.samples, func(i, j int) bool { return out.samples[i].Path < out.samples[j].Path })
	return out, nil
}

// titleStateCache loads title.state once per TMDB ID. A missing title is
// reported as "" (unknown), never guessed.
type titleStateCache struct {
	engine *Engine
	states map[int64]string
	errs   map[int64]error
}

func newTitleStateCache(engine *Engine) *titleStateCache {
	return &titleStateCache{engine: engine, states: make(map[int64]string), errs: make(map[int64]error)}
}

func (c *titleStateCache) state(ctx context.Context, tmdbID int64) string {
	if tmdbID == 0 {
		return ""
	}
	if state, ok := c.states[tmdbID]; ok {
		return state
	}
	if _, ok := c.errs[tmdbID]; ok {
		return ""
	}
	title, err := c.engine.store.GetTitle(ctx, tmdbID)
	if err != nil {
		c.errs[tmdbID] = err
		return ""
	}
	state := title.State.String()
	c.states[tmdbID] = state
	return state
}

// warnings lists title lookup failures so a report can show "unknown" states
// instead of aborting the whole pass on one orphan row.
func (c *titleStateCache) warnings() []string {
	keys := make([]int64, 0, len(c.errs))
	for id := range c.errs {
		keys = append(keys, id)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	out := make([]string, 0, len(keys))
	for _, id := range keys {
		out = append(out, fmt.Sprintf("cannot read title %d, treating state as unknown for capacity and cleanup: %v", id, c.errs[id]))
	}
	return out
}
