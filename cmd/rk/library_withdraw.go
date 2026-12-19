package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// withdrawPlanVersion is the JSON schema understood by this build (3 adds the
// per-entry parent-directory identity and structured plan dirs to the v2 intent
// fields/actions).
const withdrawPlanVersion = 3

// withdrawAction is the per-entry authority, the same contract as the cleanup
// plan: a "remove-registration" approval never authorizes deleting a file that
// reappeared after the preview.
const (
	withdrawActionDeleteFile         = "delete-file"
	withdrawActionRemoveRegistration = "remove-registration"
)

const (
	withdrawStatusRowOnly          = "registration_removed" // apply/preview: file already gone, remove row
	withdrawStatusDeleted          = "deleted"              // apply: file + registration removed
	withdrawStatusDeletedOnly      = "deleted_unregistered" // apply: trusted file had no row
	withdrawStatusAlreadyGone      = "already_gone"         // apply: file and row already gone
	withdrawStatusAlreadyMarked    = "already_withdrawn"    // marker existed at preview time
	withdrawStatusMP4              = "mp4_preserved"        // kind=mp4: never deleted
	withdrawStatusForeign          = "foreign_preserved"    // not an rk strm: never deleted
	withdrawStatusOutsideRoot      = "outside_root"         // path escapes media_root: never touched
	withdrawStatusContentChange    = "content_changed"      // file no longer holds the previewed bytes
	withdrawStatusRegChange        = "registration_changed" // row moved/vanished since the preview
	withdrawStatusPathChange       = "path_changed"         // symlink target/dir changed since the preview
	withdrawStatusPlanMismatch     = "plan_mismatch"        // plan does not belong to this world
	withdrawStatusRootChange       = "root_changed"         // media_root identity changed since the preview
	withdrawStatusDeleteFailed     = "delete_failed"        // os.Remove failed
	withdrawStatusUntrusted        = "untrusted"            // content cannot prove these coordinates
	withdrawStatusDirRemoved       = "directory_removed"
	withdrawStatusDirKept          = "directory_kept"
	withdrawStatusFileReappeared   = "file_reappeared"   // row-only approval, but a file now occupies the path
	withdrawStatusOwnershipChanged = "ownership_changed" // bytes no longer prove this plan's coordinates/locator
	withdrawStatusIntentRestored   = "intent_restored"   // old plan whose withdrawal was restored
	withdrawStatusIntentConflict   = "intent_conflict"   // another active intent owns the scope
	withdrawStatusRemoveMissing    = "marker_missing"    // restore: nothing to remove
	withdrawStatusRemoved          = "marker_removed"
	withdrawStatusRemoveFailed     = "marker_not_removed"
)

// withdrawPlan is the operator's reviewed list. Apply re-checks every fact; it
// never trusts the plan's paths or bytes as authorization on their own.
type withdrawPlan struct {
	Version   int   `json:"version"`
	CreatedAt int64 `json:"created_at"`
	// IntentID is this plan's persistent intent. It is written into the marker so
	// a rerun can resume, while a plan whose intent was restored can be refused
	// (withdraw → restore → refill → old plan must not withdraw again).
	IntentID string `json:"intent_id"`
	// ApprovedActiveID is the active marker that existed when the plan was
	// previewed (0 = none). A cleanup plan under an existing withdrawal is
	// authorized by this id; if that marker is later restored the plan is stale.
	ApprovedActiveID int64 `json:"approved_active_id,omitempty"`
	// ApprovedRestoredID is the highest restored-history row id at preview time
	// (0 = no history). If a restore happened after the plan, the history version
	// no longer matches and the old plan is refused.
	ApprovedRestoredID int64  `json:"approved_restored_id,omitempty"`
	MediaRoot          string `json:"media_root"`
	RootReal           string `json:"root_real"`
	// RootDevice/RootInode pin the media root that was previewed. The same rules
	// as the cleanup plans: on a machine with inode identity the plan
	// must carry the previewed identity (editing RootIdentified=false cannot opt
	// out), and a plan claiming an identity this machine cannot verify is refused.
	RootDevice     uint64              `json:"root_device,omitempty"`
	RootInode      uint64              `json:"root_inode,omitempty"`
	RootIdentified bool                `json:"root_identified,omitempty"`
	StoredRoot     string              `json:"stored_root,omitempty"`
	TMDBID         int64               `json:"tmdb_id"`
	MediaType      string              `json:"media_type,omitempty"`
	TitleName      string              `json:"title_name,omitempty"`
	Scope          string              `json:"scope"`
	Season         int                 `json:"season,omitempty"`
	Episode        int                 `json:"episode,omitempty"`
	Note           string              `json:"note,omitempty"`
	Entries        []withdrawPlanEntry `json:"entries"`
	// Dirs are the per-title directories this withdrawal may empty. Apply removes
	// one only when this run actually deleted a file in it, it is still the
	// expected title directory, its full resolved path and identity match the
	// preview, and it is empty; media_root and its tv/ level are never removed.
	Dirs []withdrawPlanDir `json:"dirs,omitempty"`
}

// withdrawPlanDir binds the previewed per-title directory: lexical path, resolved
// target, and device/inode when the platform exposes it. A symlinked ancestor or
// a same-path directory swap fails the comparison.
type withdrawPlanDir struct {
	Path       string `json:"path"`
	Real       string `json:"real,omitempty"`
	Device     uint64 `json:"device,omitempty"`
	Inode      uint64 `json:"inode,omitempty"`
	Identified bool   `json:"identified,omitempty"`
}

// withdrawPlanEntry is one reviewed file. ArtifactID=0 means a trustworthy rk
// strm at the expected path with no registration (a previous interrupted write
// or an external copy); it can be deleted, but there is no row to remove.
type withdrawPlanEntry struct {
	ArtifactID int64  `json:"artifact_id,omitempty"`
	TMDBID     int64  `json:"tmdb_id"`
	Season     int    `json:"season,omitempty"`
	Episode    int    `json:"episode,omitempty"`
	Kind       string `json:"kind,omitempty"`
	// Path is the local absolute path the deletion targets (after --stored-root
	// rebasing). RegistryPath is artifact.path as stored, used only for the
	// conditional registration delete; with --stored-root they differ.
	Path         string `json:"path"`
	RegistryPath string `json:"registry_path,omitempty"`
	ResolvedPath string `json:"resolved_path"`
	ResolvedDir  string `json:"resolved_dir"`
	// Action is delete-file or remove-registration. A row-only preview (the file
	// was already gone) has no Content: apply only removes the registration, and a
	// file that reappears at the path keeps both the file and the row.
	Action string `json:"action"`
	// Content is the exact bytes the preview judged (required for delete-file).
	// Apply reads the file once, compares these bytes and re-proves ownership from
	// the same read; it never re-reads and accepts a different address.
	Content string `json:"content,omitempty"`
	Size    int64  `json:"size,omitempty"`
	Reason  string `json:"reason,omitempty"`

	// Parent directory identity at preview time (delete-file entries). os.Remove
	// is re-checked against it immediately before the unlink, so a directory
	// swapped during the run cannot redirect the deletion.
	DirDevice     uint64 `json:"dir_device,omitempty"`
	DirInode      uint64 `json:"dir_inode,omitempty"`
	DirIdentified bool   `json:"dir_identified,omitempty"`
}

func (t *withdrawTarget) scan(ctx context.Context, st *store.Store, guard *libraryfile.RootGuard, storedRoot, note string) ([]withdrawItem, []string, error) {
	p := &t.plan
	p.Version, p.CreatedAt = withdrawPlanVersion, time.Now().Unix()
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, nil, err
	}
	p.IntentID = hex.EncodeToString(raw[:])
	p.MediaRoot, p.StoredRoot, p.RootReal = guard.Lexical(), storedRoot, guard.Real()
	p.RootDevice, p.RootInode, p.RootIdentified = guard.Identity()
	p.TMDBID, p.MediaType, p.TitleName = t.key.TMDBID, t.title.MediaType, withdrawalTitleName(t.title)
	p.Scope, p.Season, p.Episode, p.Note = t.key.Scope, t.key.Season, t.key.Episode, note
	entries, items, warnings, err := t.classifyWithdrawScope(ctx, st, guard)
	if err != nil {
		return nil, nil, err
	}
	p.Entries = entries
	if t.title.MediaType == "tv" {
		titleDir := withdrawTitleDir(p.MediaRoot, t.title)
		for _, entry := range entries {
			if filepath.Dir(entry.Path) == titleDir {
				p.Dirs = append(p.Dirs, withdrawPlanDirOf(titleDir))
				break
			}
		}
	}
	return items, warnings, ctx.Err()
}

// classifyWithdrawScope builds the actionable plan entries and the report rows
// for everything protected. It never writes.
func (t *withdrawTarget) classifyWithdrawScope(ctx context.Context, st *store.Store, guard *libraryfile.RootGuard) ([]withdrawPlanEntry, []withdrawItem, []string, error) {
	var items []withdrawItem
	p, title := &t.plan, t.title
	artifacts, err := st.ListArtifactsFiltered(ctx, store.ArtifactFilter{TMDBID: title.TMDBID})
	if err != nil {
		return nil, nil, nil, err
	}
	entries := []withdrawPlanEntry{}
	seenPaths := make(map[string]struct{}, len(artifacts))
	for _, artifact := range artifacts {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		path := derefString(artifact.Path)
		seenPaths[filepath.Clean(path)] = struct{}{}
		kind := strings.ToLower(strings.TrimSpace(registryString(artifact.Kind)))
		item := withdrawItem{ArtifactID: artifact.ID, Path: path}
		if artifact.Season != nil {
			item.Season = *artifact.Season
		}
		if artifact.Episode != nil {
			item.Episode = *artifact.Episode
		}
		resolved, resolveErr := withdrawResolvePath(p.MediaRoot, p.StoredRoot, path)
		if resolveErr == nil {
			seenPaths[resolved] = struct{}{}
		}
		if !withdrawInScope(p.Scope, p.Season, p.Episode, item.Season, item.Episode) {
			continue
		}
		if kind != "strm" || !isWithdrawStrm(path) {
			item.ReasonCode = withdrawStatusForeign
			if kind == "mp4" || strings.EqualFold(filepath.Ext(path), ".mp4") {
				item.ReasonCode = withdrawStatusMP4
			}
			item.Message = "kind=" + firstNonEmptyString(kind, "unknown") + " kept (withdrawal only removes .strm files)"
			items = append(items, item)
			continue
		}
		if resolveErr != nil {
			item.ReasonCode = withdrawStatusOutsideRoot
			item.Message = resolveErr.Error()
			items = append(items, item)
			continue
		}
		content, ownership, fileKind, fileReason := withdrawInspectFile(p.MediaRoot, resolved)
		switch fileKind {
		case libraryfile.KindMissing:
			// The file is already gone (an interrupted earlier run, or the operator
			// removed it). This is an explicit row-only approval, exactly like the
			// remove-registration action: no Content, and a file that reappears at the
			// path later keeps both the file and the registration.
			entries = append(entries, withdrawPlanEntry{
				ArtifactID: artifact.ID, TMDBID: title.TMDBID, Season: item.Season, Episode: item.Episode,
				Kind: "strm", Path: resolved, RegistryPath: path, ResolvedPath: resolved, ResolvedDir: filepath.Dir(resolved),
				Action: withdrawActionRemoveRegistration,
				Reason: "File missing, remove the stale record only",
			})
			continue
		case libraryfile.KindOutsideRoot, libraryfile.KindDanglingLink, libraryfile.KindUnreadable, libraryfile.KindNotRegular:
			item.ReasonCode = withdrawStatusOutsideRoot
			item.Message = fmt.Sprintf("%s: %s", fileKind, fileReason)
			items = append(items, item)
			continue
		case libraryfile.KindManagedStrm:
		default:
			item.ReasonCode = withdrawStatusForeign
			item.Message = fmt.Sprintf("%s: %s (untrusted .strm kept)", fileKind, fileReason)
			items = append(items, item)
			continue
		}
		ok, reason := withdrawOwnership(title, item.Season, item.Episode, ownership)
		if !ok {
			item.ReasonCode = withdrawStatusUntrusted
			item.Message = reason
			items = append(items, item)
			continue
		}
		size := int64(len(content))
		realPath := resolved
		if evaluated, evalErr := filepath.EvalSymlinks(resolved); evalErr == nil {
			realPath = evaluated
		}
		parentDevice, parentInode, parentIdentified := libraryfile.DirectoryIdentity(filepath.Dir(realPath))
		entries = append(entries, withdrawPlanEntry{
			ArtifactID: artifact.ID, TMDBID: title.TMDBID, Season: item.Season, Episode: item.Episode,
			Kind: "strm", Path: resolved, RegistryPath: path, ResolvedPath: realPath, ResolvedDir: filepath.Dir(realPath),
			Action: withdrawActionDeleteFile, Content: content, Size: size,
			DirDevice: parentDevice, DirInode: parentInode, DirIdentified: parentIdentified,
			Reason: "Delete trusted .strm and remove its record",
		})
	}

	orphans, orphanItems, warnings := t.classifyWithdrawOrphans(ctx, guard, seenPaths)
	items = append(items, orphanItems...)
	for _, entry := range orphans {
		err := p.checkPathRegistration(ctx, st, entry)
		var problem *withdrawProblem
		if errors.As(err, &problem) {
			items = append(items, withdrawItem{Path: entry.Path, Season: entry.Season, Episode: entry.Episode, ReasonCode: problem.code, Message: problem.Error()})
		} else if err != nil {
			return nil, nil, nil, err
		} else {
			entries = append(entries, entry)
		}
	}
	return entries, items, warnings, nil
}

// classifyWithdrawOrphans finds unregistered rk strms the withdrawal may delete.
//
// Episode scope: only the canonical expected path. Title scope (tv): the expected
// per-title directory, one level. A file that is not an rk address cannot name the
// work there, so it is preserved and reported; movies have no directory convention,
// so their unregistered files are never guessed at.
func (t *withdrawTarget) classifyWithdrawOrphans(ctx context.Context, guard *libraryfile.RootGuard, registered map[string]struct{}) ([]withdrawPlanEntry, []withdrawItem, []string) {
	if t.title.MediaType == "movie" {
		return nil, nil, []string{"Keep unregistered movie .strm files without a canonical directory"}
	}
	var entries []withdrawPlanEntry
	var items []withdrawItem
	var warnings []string
	mediaRoot, title := guard.Lexical(), t.title
	scope, season, episode := t.key.Scope, t.key.Season, t.key.Episode

	checkPath := func(path string) {
		clean := filepath.Clean(path)
		if _, done := registered[clean]; done {
			return
		}
		// One bounded read supplies both the ownership decision and the approved
		// bytes. The old Inspect-then-ReadFile pair could judge one file and record
		// another after a swap between the two calls.
		content, ownership, fileKind, fileReason := withdrawInspectFile(mediaRoot, clean)
		item := withdrawItem{Path: clean}
		switch fileKind {
		case libraryfile.KindMissing:
			return
		case libraryfile.KindManagedStrm:
		default:
			item.ReasonCode = withdrawStatusForeign
			item.Message = "Keep external file (" + fileReason + ")"
			items = append(items, item)
			return
		}
		if ownership.Shape != libraryfile.ShapeStable || ownership.TMDBID != title.TMDBID {
			item.ReasonCode = withdrawStatusForeign
			item.Message = "Keep unregistered .strm pointing to another title"
			items = append(items, item)
			return
		}
		item.Season, item.Episode = ownership.Season, ownership.Episode
		if !withdrawInScope(scope, season, episode, item.Season, item.Episode) {
			item.ReasonCode = withdrawStatusUntrusted
			item.Message = "Keep unregistered .strm outside the selected episodes"
			items = append(items, item)
			return
		}
		// An unregistered file has no registration identity to bind to; the
		// canonical expected path is the other half of the proof, and apply enforces
		// the same rule. A renamed copy inside the title directory is preserved.
		expected, pathErr := libraryfile.ExpectedStrmPath(mediaRoot, title, item.Season, item.Episode)
		if pathErr != nil {
			item.ReasonCode = withdrawStatusUntrusted
			item.Message = "Cannot determine canonical .strm path: " + pathErr.Error()
			items = append(items, item)
			return
		}
		if filepath.Clean(expected) != clean {
			item.ReasonCode = withdrawStatusUntrusted
			item.Message = "Unregistered .strm outside canonical path " + expected + " (kept)"
			items = append(items, item)
			return
		}
		info, statErr := os.Lstat(clean)
		if statErr != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			item.ReasonCode = withdrawStatusUntrusted
			item.Message = "Keep non-regular file"
			items = append(items, item)
			return
		}
		realPath := clean
		if evaluated, evalErr := filepath.EvalSymlinks(clean); evalErr == nil {
			realPath = evaluated
		}
		parentDevice, parentInode, parentIdentified := libraryfile.DirectoryIdentity(filepath.Dir(realPath))
		entries = append(entries, withdrawPlanEntry{
			ArtifactID: 0, TMDBID: title.TMDBID, Season: item.Season, Episode: item.Episode,
			Kind: "strm", Path: clean, ResolvedPath: realPath, ResolvedDir: filepath.Dir(realPath),
			Action: withdrawActionDeleteFile, Content: content, Size: int64(len(content)),
			DirDevice: parentDevice, DirInode: parentInode, DirIdentified: parentIdentified,
			Reason: "Delete unregistered .strm with trusted content and canonical path",
		})
	}

	if scope == registry.WithdrawalScopeEpisode {
		expected, err := libraryfile.ExpectedStrmPath(mediaRoot, title, season, episode)
		if err != nil {
			warnings = append(warnings, "Cannot determine episode path: "+err.Error())
			return entries, items, warnings
		}
		checkPath(expected)
		return entries, items, warnings
	}

	titleDir := withdrawTitleDir(mediaRoot, title)
	if info, err := os.Stat(titleDir); err == nil {
		if err := guard.CheckDir(titleDir, info); err != nil {
			return nil, nil, []string{err.Error()}
		}
	}
	entriesDirs, statErr := os.ReadDir(titleDir)
	if statErr != nil {
		if !os.IsNotExist(statErr) {
			warnings = append(warnings, fmt.Sprintf("Read title directory %q: %v", titleDir, statErr))
		}
		return entries, items, warnings
	}
	for _, entry := range entriesDirs {
		if ctx.Err() != nil {
			break
		}
		if entry.IsDir() {
			continue
		}
		if !strings.EqualFold(filepath.Ext(entry.Name()), ".strm") {
			continue
		}
		checkPath(filepath.Join(titleDir, entry.Name()))
	}
	return entries, items, warnings
}

// withdrawInspectFile is libraryfile.Inspect plus the one shape Inspect
// deliberately keeps foreign: the stable *movie* address. The reconcile
// works at episode granularity and refuses movie strms; a title-level withdrawal
// must be able to delete its own registered movie strm, so it accepts that shape
// only after the same URL parser (ParseStrmIdentity) proves it.
func withdrawInspectFile(mediaRoot, path string) (string, libraryfile.Ownership, libraryfile.FileKind, string) {
	// All withdrawal paths refuse to delete or replace a symbolic link: removing the
	// resolved target through a link is not the file the registration names. The
	// check is on the path itself, before Inspect follows anything.
	if info, lstatErr := os.Lstat(filepath.Clean(path)); lstatErr == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", libraryfile.Ownership{}, libraryfile.KindNotRegular, "Keep symlink and its target"
	}
	// One bounded read produces both the ownership decision and the bytes recorded
	// in the plan. Inspect-then-ReadFile would pair one file's coordinates with a
	// second file's content if the path is swapped in between.
	inspection, content := libraryfile.InspectWithContent(mediaRoot, path)
	switch inspection.Kind {
	case libraryfile.KindManagedStrm:
		return content, inspection.Ownership, inspection.Kind, ""
	case libraryfile.KindForeign:
		ownership := libraryfile.ParseStrmIdentity(content)
		if ownership.Shape == libraryfile.ShapeStable && ownership.MediaType == "movie" {
			return content, ownership, libraryfile.KindManagedStrm, ""
		}
		return "", ownership, libraryfile.KindForeign, inspection.Reason
	default:
		return "", inspection.Ownership, inspection.Kind, inspection.Reason
	}
}

func withdrawOwnership(title *registry.Title, season, episode int, owner libraryfile.Ownership) (bool, string) {
	switch {
	case owner.Shape != libraryfile.ShapeStable:
		return false, "Content is not a stable rk playback URL"
	case owner.TMDBID != title.TMDBID:
		return false, "Playback URL has a different TMDB ID"
	case (title.MediaType == "movie") != (owner.MediaType == "movie"):
		return false, "Playback URL has a different media type"
	case title.MediaType == "tv" && (season <= 0 || episode <= 0 || owner.Season != season || owner.Episode != episode):
		return false, "Playback URL has a different season or episode"
	default:
		return true, ""
	}
}

// withdrawInScope reports whether a row's coordinates fall in the marker scope.
func withdrawInScope(scope string, season, episode, rowSeason, rowEpisode int) bool {
	if scope == registry.WithdrawalScopeTitle {
		return true
	}
	return rowSeason == season && rowEpisode == episode
}

// withdrawResolvePath maps a registry path onto the local media root, supporting
// the container spelling (`--stored-root /data/media`) and relative paths.
func withdrawResolvePath(mediaRoot, storedRoot, registryPath string) (string, error) {
	if strings.TrimSpace(registryPath) == "" {
		return "", errors.New("Record has no path")
	}
	var candidate string
	if storedRoot != "" {
		rel, err := filepath.Rel(storedRoot, filepath.Clean(registryPath))
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return "", fmt.Errorf("Registered path %q is outside stored_root %q", registryPath, storedRoot)
		}
		candidate = filepath.Join(mediaRoot, rel)
	} else if filepath.IsAbs(registryPath) {
		candidate = registryPath
	} else {
		candidate = filepath.Join(mediaRoot, registryPath)
	}
	candidate = filepath.Clean(candidate)
	if !libraryfile.WithinRoot(mediaRoot, candidate) {
		return "", fmt.Errorf("Path %q escapes media_root %q", candidate, mediaRoot)
	}
	return candidate, nil
}

// withdrawTitleDir is the canonical per-title directory the materializer writes
// for a tv work. It is also the only directory a withdrawal may remove when it
// becomes empty.
func withdrawTitleDir(mediaRoot string, title *registry.Title) string {
	name := libraryfile.DisplayName(title)
	year := ""
	if title != nil && title.Year != nil && *title.Year > 0 {
		year = strconv.Itoa(*title.Year)
	}
	return filepath.Join(mediaRoot, "tv", libraryfile.DirName(name, year))
}

// withdrawPlanDirOf binds one directory for the plan: resolved path + identity.
func withdrawPlanDirOf(dir string) withdrawPlanDir {
	planned := withdrawPlanDir{Path: dir}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		planned.Real = resolved
	}
	device, inode, ok := libraryfile.DirectoryIdentity(dir)
	planned.Device, planned.Inode, planned.Identified = device, inode, ok
	return planned
}

func withdrawalTitleName(title *registry.Title) string {
	if name := libraryfile.DisplayName(title); name != "" {
		return name
	}
	return fmt.Sprintf("tmdb %d", title.TMDBID)
}

func isWithdrawStrm(path string) bool {
	return strings.EqualFold(filepath.Ext(strings.TrimSpace(path)), ".strm")
}

func (req *withdrawRequest) writePlans() error {
	plans := make([]withdrawPlan, len(req.targets))
	for i := range req.targets {
		plans[i] = req.targets[i].plan
	}
	var value any = plans
	if !req.batch {
		value = plans[0]
	}
	body, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return libraryfile.CreateFileExclusiveMode(req.planOut, append(body, '\n'), 0o600)
}

func (req *withdrawRequest) readPlans(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("Cannot read withdrawal plan: %w", err)
	}
	if !info.Mode().IsRegular() {
		return invalidPlan("Plan must be a regular file")
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("Cannot read withdrawal plan: %w", err)
	}
	var plans []withdrawPlan
	req.batch = bytes.HasPrefix(bytes.TrimSpace(body), []byte("["))
	if req.batch {
		err = json.Unmarshal(body, &plans)
	} else {
		plans = make([]withdrawPlan, 1)
		err = json.Unmarshal(body, &plans[0])
	}
	if err != nil || len(plans) == 0 {
		return invalidPlan("Empty plan or invalid JSON")
	}
	req.mediaRoot, req.storedRoot = plans[0].MediaRoot, plans[0].StoredRoot
	ids, intents := map[int64]bool{}, map[string]bool{}
	for i, plan := range plans {
		if err := plan.validate(); err != nil {
			return invalidPlan("Invalid plan %d: %v", i+1, err)
		}
		if ids[plan.TMDBID] || intents[plan.IntentID] {
			return invalidPlan("Plan %d repeats a target or intent_id", i+1)
		}
		if req.batch && plan.Scope != registry.WithdrawalScopeTitle {
			return invalidPlan("Batch plans require whole titles")
		}
		if plan.MediaRoot != req.mediaRoot || plan.StoredRoot != req.storedRoot {
			return invalidPlan("Plan roots differ")
		}
		ids[plan.TMDBID], intents[plan.IntentID] = true, true
		req.targets = append(req.targets, withdrawTarget{
			key:       registry.WithdrawalKey{TMDBID: plan.TMDBID, Scope: plan.Scope, Season: plan.Season, Episode: plan.Episode},
			mediaType: plan.MediaType, plan: plan,
		})
	}
	return nil
}

func invalidPlan(format string, args ...any) error {
	return &withdrawUsageError{code: "invalid_plan", err: fmt.Errorf(format, args...)}
}

func (p *withdrawPlan) validate() error {
	if p.Version != withdrawPlanVersion || p.TMDBID <= 0 || p.Entries == nil ||
		strings.TrimSpace(p.IntentID) == "" || p.ApprovedActiveID < 0 || p.ApprovedRestoredID < 0 {
		return errors.New("Expected a v3 plan with a valid target, entries and marker identity")
	}
	if p.MediaType != "tv" && p.MediaType != "movie" {
		return errors.New("Invalid media type")
	}
	if !(p.Scope == registry.WithdrawalScopeTitle && p.Season == 0 && p.Episode == 0 ||
		p.Scope == registry.WithdrawalScopeEpisode && p.Season > 0 && p.Episode > 0 && p.MediaType == "tv") {
		return errors.New("Invalid withdrawal scope")
	}
	if !filepath.IsAbs(p.MediaRoot) || filepath.Clean(p.MediaRoot) != p.MediaRoot || p.MediaRoot == string(filepath.Separator) ||
		!filepath.IsAbs(p.RootReal) || (p.StoredRoot != "" && !filepath.IsAbs(p.StoredRoot)) {
		return errors.New("Invalid media root or stored root")
	}
	rows, paths := map[int64]bool{}, map[string]bool{}
	for i, entry := range p.Entries {
		if entry.TMDBID != p.TMDBID || !withdrawInScope(p.Scope, p.Season, p.Episode, entry.Season, entry.Episode) ||
			entry.ArtifactID < 0 || entry.Kind != "strm" || entry.Season < 0 || entry.Episode < 0 ||
			(entry.ArtifactID > 0) != (strings.TrimSpace(entry.RegistryPath) != "") {
			return fmt.Errorf("Entry %d has an invalid record or scope", i+1)
		}
		if paths[entry.Path] || entry.ArtifactID > 0 && rows[entry.ArtifactID] {
			return fmt.Errorf("Entry %d repeats a path or record", i+1)
		}
		paths[entry.Path], rows[entry.ArtifactID] = true, true
		if !isWithdrawStrm(entry.Path) || filepath.Clean(entry.Path) != entry.Path || !libraryfile.WithinRoot(p.MediaRoot, entry.Path) ||
			entry.ResolvedDir != filepath.Dir(entry.ResolvedPath) || filepath.Clean(entry.ResolvedPath) != entry.ResolvedPath ||
			(!libraryfile.WithinRoot(p.RootReal, entry.ResolvedPath) && !libraryfile.WithinRoot(p.MediaRoot, entry.ResolvedPath)) {
			return fmt.Errorf("Entry %d has an invalid path or directory", i+1)
		}
		switch entry.Action {
		case withdrawActionDeleteFile:
			if entry.Content == "" || entry.Size != int64(len(entry.Content)) {
				return fmt.Errorf("Entry %d lacks approved content matching the file size", i+1)
			}
		case withdrawActionRemoveRegistration:
			if entry.ArtifactID == 0 || entry.Content != "" || entry.Size != 0 || entry.ResolvedPath != entry.Path {
				return fmt.Errorf("Entry %d has invalid approval for record removal", i+1)
			}
		default:
			return fmt.Errorf("Entry %d has no valid action", i+1)
		}
	}
	for _, dir := range p.Dirs {
		if len(p.Dirs) > 1 || p.MediaType != "tv" || filepath.Clean(dir.Path) != dir.Path || !libraryfile.WithinRoot(p.MediaRoot, dir.Path) ||
			dir.Path == p.MediaRoot || filepath.Dir(dir.Path) == p.MediaRoot ||
			(dir.Real != "" && !libraryfile.WithinRoot(p.RootReal, dir.Real)) || dir.Identified && dir.Inode == 0 {
			return errors.New("Invalid directory cleanup scope")
		}
	}
	return nil
}

func (r *withdrawResult) loadItems(index int, plan withdrawPlan, kept []withdrawItem) {
	for i, e := range plan.Entries {
		item := withdrawItem{
			ItemID: fmt.Sprintf("%d.%d", index+1, i+1), Action: e.Action, Outcome: notRun,
			ArtifactID: e.ArtifactID, Season: e.Season, Episode: e.Episode, Path: e.Path, Bytes: e.Size,
		}
		switch {
		case e.Action == withdrawActionRemoveRegistration:
			item.Reason = "File missing, remove stale record only"
		case e.ArtifactID == 0:
			item.Reason = "Trusted unregistered .strm matches canonical path"
		default:
			item.Reason = "Trusted .strm matches its record"
		}
		r.Items = append(r.Items, item)
	}
	for i, d := range plan.Dirs {
		r.Items = append(r.Items, withdrawItem{
			ItemID: fmt.Sprintf("%d.d%d", index+1, i+1), Action: "remove-directory", Outcome: notRun,
			Path: d.Path, Reason: "Remove directory only if these deletions leave it empty",
		})
	}
	for i, item := range kept {
		item.ItemID, item.Action, item.Outcome = fmt.Sprintf("%d.p%d", index+1, i+1), "preserve", protected
		r.Items = append(r.Items, item)
	}
}

func (r *withdrawResult) preview(active bool) {
	r.Outcome, r.ReasonCode, r.Message = planned, "ok", "Would add withdrawal marker"
	if active {
		r.Outcome, r.ReasonCode, r.Message = unchanged, withdrawStatusAlreadyMarked, "Already withdrawn"
	}
	for i := range r.Items {
		item := &r.Items[i]
		if item.Outcome != notRun {
			continue
		}
		if item.ReasonCode == withdrawStatusAlreadyGone {
			item.Outcome = unchanged
			continue
		}
		if item.Action == "remove-directory" {
			if r.Outcome == unchanged {
				item.Outcome, item.ReasonCode = unchanged, withdrawStatusDirKept
				continue
			}
		} else {
			r.Outcome, r.ReasonCode = planned, "ok"
		}
		item.Outcome, item.ReasonCode = planned, "ok"
	}
}
