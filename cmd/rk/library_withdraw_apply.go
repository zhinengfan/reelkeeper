package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func (req *withdrawRequest) checkPlans(ctx context.Context, st *store.Store, guard *libraryfile.RootGuard, run *withdrawRun) error {
	device, inode, identified := guard.Identity()
	for i := range req.targets {
		p := &req.targets[i].plan
		if p.MediaRoot != guard.Lexical() || p.RootReal != guard.Real() || p.RootIdentified != identified ||
			identified && (p.RootDevice != device || p.RootInode != inode) {
			return &withdrawUsageError{code: withdrawStatusRootChange, err: errors.New("Media root changed. Preview again")}
		}
	}
	var rejection error
	for i := range req.targets {
		t, r := &req.targets[i], &run.Results[i]
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := guard.Check(); err != nil {
			return &withdrawUsageError{code: withdrawStatusRootChange, err: err}
		}
		if err := t.checkPlan(ctx, st, guard, r); err != nil {
			var problem *withdrawProblem
			if !errors.As(err, &problem) {
				return err
			}
			r.setProblem(notRun, problem)
			if rejection == nil {
				rejection = err
			}
		}
	}
	if rejection != nil {
		return rejection
	}
	if req.mode == withdrawCheck {
		for i := range req.targets {
			run.Results[i].preview(req.targets[i].marker.ID != 0)
		}
	}
	return nil
}

func (t *withdrawTarget) checkPlan(ctx context.Context, st *store.Store, guard *libraryfile.RootGuard, r *withdrawResult) error {
	p := &t.plan
	if p.TitleName != "" && p.TitleName != withdrawalTitleName(t.title) {
		return targetProblem("title_changed", "Title name changed. Preview again")
	}
	var first error
	for i, e := range p.Entries {
		item := &r.Items[i]
		checked, err := t.checkEntry(ctx, st, guard, e)
		if err != nil {
			var problem *withdrawProblem
			if !errors.As(err, &problem) {
				return err
			}
			item.ReasonCode, item.Message = problem.code, problem.Error()
			if first == nil {
				first = err
			}
			continue
		}
		if checked.file == "" && checked.row == nil {
			item.Reason = "File and record already absent"
			item.ReasonCode = withdrawStatusAlreadyGone
		} else if checked.file == "" {
			item.Reason = "File missing, remove stale record only"
		}
	}
	for i, dir := range p.Dirs {
		if _, err := t.checkDir(guard, dir); err != nil {
			item := &r.Items[len(p.Entries)+i]
			item.Message, item.ReasonCode = err.Error(), withdrawStatusPathChange
			if first == nil {
				first = err
			}
		}
	}
	return first
}

type checkedWithdrawal struct {
	file string
	row  *registry.Artifact
}

func (t *withdrawTarget) checkEntry(ctx context.Context, st *store.Store, guard *libraryfile.RootGuard, e withdrawPlanEntry) (checkedWithdrawal, error) {
	var checked checkedWithdrawal
	p := &t.plan
	if err := ctx.Err(); err != nil {
		return checked, err
	}
	if e.ArtifactID != 0 {
		current, err := st.GetArtifact(ctx, e.ArtifactID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			// A completed deletion has neither a row nor a file.
		case err != nil:
			return checked, err
		case !withdrawArtifactMatchesPlan(*current, e):
			return checked, targetProblem(withdrawStatusRegChange, "Registered title, episode, path or type changed")
		default:
			checked.row = current
		}
		local, err := withdrawResolvePath(p.MediaRoot, p.StoredRoot, e.RegistryPath)
		if err != nil || local != e.Path {
			return checked, targetProblem(withdrawStatusPlanMismatch, "Registered path no longer maps to plan target")
		}
	} else {
		expected, err := libraryfile.ExpectedStrmPath(p.MediaRoot, t.title, e.Season, e.Episode)
		if err != nil || t.title.MediaType != "tv" || expected != e.Path {
			return checked, targetProblem(withdrawStatusPlanMismatch, "Unregistered file outside canonical episode path")
		}
	}
	if err := p.checkPathRegistration(ctx, st, e); err != nil {
		return checked, err
	}
	info, err := os.Lstat(e.Path)
	if os.IsNotExist(err) {
		return checked, checkMissingParent(guard, e)
	}
	if err != nil {
		return checked, targetProblem(withdrawStatusPathChange, "Cannot inspect file: "+err.Error())
	}
	if e.Action == withdrawActionRemoveRegistration {
		return checked, targetProblem(withdrawStatusFileReappeared, "Record-only approval, path now occupied. Keep file and record")
	}
	if e.ArtifactID > 0 && checked.row == nil {
		return checked, targetProblem(withdrawStatusRegChange, "Record disappeared. Keep existing file")
	}
	if !info.Mode().IsRegular() || !isWithdrawStrm(e.Path) {
		return checked, targetProblem(withdrawStatusPathChange, "Target is no longer a regular .strm file")
	}
	resolved, err := filepath.EvalSymlinks(e.Path)
	if err != nil || resolved != e.ResolvedPath || !libraryfile.WithinRoot(guard.Real(), resolved) {
		return checked, targetProblem(withdrawStatusPathChange, "Resolved file path changed")
	}
	content, owner, kind, _ := withdrawInspectFile(guard.Lexical(), e.Path)
	if kind != libraryfile.KindManagedStrm {
		return checked, targetProblem(withdrawStatusOwnershipChanged, "File is no longer a trusted .strm")
	}
	if ok, reason := withdrawOwnership(t.title, e.Season, e.Episode, owner); !ok {
		return checked, targetProblem(withdrawStatusOwnershipChanged, reason)
	}
	if content != e.Content || info.Size() != e.Size {
		return checked, targetProblem(withdrawStatusContentChange, "File content differs from approved bytes")
	}
	if err := withdrawCheckParentIdentity(guard, e, resolved); err != nil {
		return checked, targetProblem(withdrawStatusPathChange, err.Error())
	}
	current, err := os.Lstat(resolved)
	if err != nil || !os.SameFile(info, current) || info.Size() != current.Size() || !info.ModTime().Equal(current.ModTime()) {
		return checked, targetProblem(withdrawStatusPathChange, "File changed during read. Preview again")
	}
	checked.file = resolved
	return checked, nil
}

func (p *withdrawPlan) checkPathRegistration(ctx context.Context, st *store.Store, e withdrawPlanEntry) error {
	rel, err := filepath.Rel(p.MediaRoot, e.Path)
	if err != nil {
		return targetProblem(withdrawStatusPlanMismatch, "Cannot verify registered path")
	}
	paths := map[string]bool{e.Path: true, rel: true, e.ResolvedPath: true}
	if p.StoredRoot != "" {
		paths[filepath.Join(p.StoredRoot, rel)] = true
	}
	if e.RegistryPath != "" {
		paths[e.RegistryPath] = true
	}
	for path := range paths {
		rows, err := st.ListArtifactsByPath(ctx, path)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.ID != e.ArtifactID || !withdrawArtifactMatchesPlan(row, e) {
				return targetProblem(withdrawStatusRegChange, "Another record owns the planned path")
			}
		}
	}
	return nil
}

// Missing files may have missing parents. Check the closest existing ancestor
// so a dangling or redirected link cannot be mistaken for a missing directory.
func checkMissingParent(guard *libraryfile.RootGuard, e withdrawPlanEntry) error {
	parent := filepath.Dir(e.Path)
	for dir := parent; libraryfile.WithinRoot(guard.Lexical(), dir); dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return targetProblem(withdrawStatusPathChange, "Cannot verify parent of missing file")
		}
		if info.Mode()&os.ModeSymlink != 0 {
			info, err = os.Stat(dir)
		}
		if err != nil || !info.IsDir() || guard.CheckDir(dir, info) != nil {
			return targetProblem(withdrawStatusPathChange, "Parent of missing file outside media root")
		}
		if dir == parent && e.Action == withdrawActionDeleteFile {
			real, err := filepath.EvalSymlinks(dir)
			if err != nil || real != e.ResolvedDir {
				return targetProblem(withdrawStatusPathChange, "Resolved parent of missing file changed")
			}
			if err := withdrawCheckParentIdentity(guard, e, e.ResolvedPath); err != nil {
				return targetProblem(withdrawStatusPathChange, err.Error())
			}
		}
		return nil
	}
	return targetProblem(withdrawStatusPathChange, "Cannot verify missing file path")
}

var withdrawBeforeEntry = func() {}
var withdrawBeforeDirCleanup = func() {}

func (t *withdrawTarget) apply(ctx context.Context, st *store.Store, guard *libraryfile.RootGuard, r *withdrawResult) error {
	p := &t.plan
	now := time.Now().Unix()
	w := registry.Withdrawal{
		TMDBID: p.TMDBID, MediaType: &t.title.MediaType, Scope: p.Scope,
		CreatedAt: now, UpdatedAt: now,
	}
	if p.Note != "" {
		w.Note = &p.Note
	}
	if p.Scope == registry.WithdrawalScopeEpisode {
		w.Season, w.Episode = &p.Season, &p.Episode
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := guard.Check(); err != nil {
		return err
	}
	id, status, err := st.EnsureWithdrawalIntent(context.WithoutCancel(ctx), w, p.IntentID, p.ApprovedActiveID, p.ApprovedRestoredID)
	if err != nil {
		if store.IsWithdrawalWriteRefused(err) {
			return targetProblem("marker_not_created", "Cannot write withdrawal marker: "+err.Error())
		}
		return intentProblem(err)
	}
	r.Outcome, r.ReasonCode, r.Changed = succeeded, "ok", status == store.WithdrawalIntentCreated
	if r.Changed {
		r.Message = "Added withdrawal marker"
	} else {
		r.Message = "Kept existing withdrawal marker"
	}
	for i, e := range p.Entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		item := &r.Items[i]
		withdrawBeforeEntry()
		if err := t.applyEntry(ctx, st, guard, id, e, item); err != nil {
			if stop := item.recordFailure(err); stop != nil {
				return stop
			}
		}
	}
	if len(p.Dirs) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		withdrawBeforeDirCleanup()
	}
	for i, dir := range p.Dirs {
		item := &r.Items[len(p.Entries)+i]
		if err := t.cleanupDir(ctx, st, guard, id, dir, r.Items[:len(p.Entries)], item); err != nil {
			if stop := item.recordFailure(err); stop != nil {
				return stop
			}
		}
	}
	return nil
}

func (item *withdrawItem) recordFailure(err error) error {
	var problem *withdrawProblem
	if !errors.As(err, &problem) {
		if !errors.Is(err, context.Canceled) || item.FileDeleted {
			item.Outcome, item.ReasonCode = failed, "batch_stopped"
		}
		return err
	}
	item.Outcome, item.ReasonCode, item.Message = failed, problem.code, problem.Error()
	if problem.code == withdrawStatusIntentRestored || problem.code == withdrawStatusIntentConflict {
		return problem
	}
	return nil
}

func (t *withdrawTarget) checkActive(ctx context.Context, st *store.Store, guard *libraryfile.RootGuard, id int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := guard.Check(); err != nil {
		return err
	}
	if err := st.CheckActiveWithdrawal(ctx, t.key, id); err != nil {
		return intentProblem(err)
	}
	return ctx.Err()
}

func (t *withdrawTarget) applyEntry(ctx context.Context, st *store.Store, guard *libraryfile.RootGuard, id int64, e withdrawPlanEntry, item *withdrawItem) error {
	if err := t.checkActive(ctx, st, guard, id); err != nil {
		return err
	}
	checked, err := t.checkEntry(ctx, st, guard, e)
	if err != nil {
		if rootErr := guard.Check(); rootErr != nil {
			return rootErr
		}
		return err
	}
	if checked.file != "" {
		if err := t.checkActive(ctx, st, guard, id); err != nil {
			return err
		}
		if err := os.Remove(checked.file); err != nil {
			return targetProblem(withdrawStatusDeleteFailed, "Cannot delete file: "+err.Error())
		}
		item.FileDeleted = true
	}
	if checked.row != nil {
		if err := t.checkActive(ctx, st, guard, id); err != nil {
			return err
		}
		if _, err := os.Lstat(e.Path); err == nil {
			return targetProblem(withdrawStatusFileReappeared, "Path occupied again. Kept record")
		} else if !os.IsNotExist(err) {
			return targetProblem(withdrawStatusPathChange, "Cannot confirm file absence. Kept record")
		}
		if err := checkMissingParent(guard, e); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		removed, err := st.DeleteArtifactChecked(context.WithoutCancel(ctx), *checked.row)
		if err != nil {
			if !store.IsWithdrawalWriteRefused(err) {
				return err
			}
			return targetProblem(withdrawStatusDeleteFailed, "Record cleanup incomplete: "+err.Error())
		}
		if !removed {
			return targetProblem(withdrawStatusRegChange, "Record changed during cleanup")
		}
		item.RowRemoved = true
	}
	item.Outcome = succeeded
	switch {
	case item.FileDeleted && item.RowRemoved:
		item.ReasonCode, item.Message = withdrawStatusDeleted, "Deleted file and removed record"
	case item.FileDeleted:
		item.ReasonCode, item.Message = withdrawStatusDeletedOnly, "Deleted unregistered file"
	case item.RowRemoved:
		item.ReasonCode, item.Message = withdrawStatusRowOnly, "Removed stale record"
	default:
		item.Outcome, item.ReasonCode, item.Message = unchanged, withdrawStatusAlreadyGone, "File and record already absent"
	}
	return nil
}

func (t *withdrawTarget) checkDir(guard *libraryfile.RootGuard, d withdrawPlanDir) (os.FileInfo, error) {
	if t.title.MediaType != "tv" || d.Path != withdrawTitleDir(guard.Lexical(), t.title) {
		return nil, targetProblem(withdrawStatusPlanMismatch, "Planned directory does not belong to this title")
	}
	info, err := os.Lstat(d.Path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil || !info.IsDir() || guard.CheckDir(d.Path, info) != nil || withdrawPlanDirOf(d.Path) != d {
		return nil, targetProblem(withdrawStatusPathChange, "Title directory identity or resolved path changed")
	}
	return info, nil
}

func (t *withdrawTarget) cleanupDir(ctx context.Context, st *store.Store, guard *libraryfile.RootGuard, id int64, d withdrawPlanDir, entries []withdrawItem, item *withdrawItem) error {
	if err := t.checkActive(ctx, st, guard, id); err != nil {
		return err
	}
	deleted := false
	for _, entry := range entries {
		if !entry.FileDeleted || filepath.Dir(entry.Path) != d.Path {
			continue
		}
		if entry.Outcome != succeeded {
			item.ReasonCode, item.Message = "registration_pending", "Record cleanup incomplete. Kept directory"
			return nil
		}
		deleted = true
	}
	if !deleted {
		item.Outcome, item.ReasonCode, item.Message = protected, withdrawStatusDirKept, "No files deleted here. Kept directory"
		return nil
	}
	info, err := t.checkDir(guard, d)
	if err != nil {
		return err
	}
	if info == nil {
		item.Outcome, item.ReasonCode = unchanged, withdrawStatusAlreadyGone
		return nil
	}
	contents, err := os.ReadDir(d.Path)
	if err != nil {
		return targetProblem(withdrawStatusDeleteFailed, "Cannot inspect directory: "+err.Error())
	}
	if len(contents) != 0 {
		item.Outcome, item.ReasonCode, item.Message = protected, withdrawStatusDirKept, "Keep nonempty directory"
		return nil
	}
	if err := t.checkActive(ctx, st, guard, id); err != nil {
		return err
	}
	if err := guard.CheckDir(d.Path, info); err != nil {
		if rootErr := guard.Check(); rootErr != nil {
			return rootErr
		}
		return targetProblem(withdrawStatusPathChange, "Directory changed before removal. Kept directory")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Remove(d.Path); err != nil {
		if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
			item.Outcome, item.ReasonCode, item.Message = protected, withdrawStatusDirKept, "Keep nonempty directory"
			return nil
		}
		return targetProblem(withdrawStatusDeleteFailed, "Cannot remove empty directory: "+err.Error())
	}
	item.Outcome, item.ReasonCode, item.Message = succeeded, withdrawStatusDirRemoved, "Removed directory emptied by this run"
	return nil
}

// withdrawCheckParentIdentity re-checks the parent directory immediately before
// the unlink: same previewed resolved directory, still inside media_root with the
// same device/inode. RootGuard.CheckDir supplies the root + full ancestor
// resolution; the stored identity catches a same-path directory swap inside root.
func withdrawCheckParentIdentity(guard *libraryfile.RootGuard, entry withdrawPlanEntry, resolved string) error {
	parent := filepath.Dir(resolved)
	if entry.ResolvedDir != "" && filepath.Clean(parent) != filepath.Clean(entry.ResolvedDir) {
		return fmt.Errorf("Target parent %q differs from preview %q", parent, entry.ResolvedDir)
	}
	info, err := os.Stat(parent)
	if err != nil || !info.IsDir() {
		if err == nil {
			err = fmt.Errorf("not a directory")
		}
		return fmt.Errorf("Target parent %q unavailable: %w", parent, err)
	}
	if err := guard.CheckDir(parent, info); err != nil {
		return err
	}
	device, inode, identified := libraryfile.DirectoryIdentity(parent)
	if entry.DirIdentified != identified {
		return fmt.Errorf("Parent identity availability differs from preview")
	}
	if identified && (device != entry.DirDevice || inode != entry.DirInode) {
		return fmt.Errorf("Parent device or inode differs from preview")
	}
	return nil
}

// withdrawArtifactMatchesPlan compares the current row with the reviewed identity
// using NULL-safe equality, exactly like DeleteArtifactChecked will.
func withdrawArtifactMatchesPlan(row registry.Artifact, entry withdrawPlanEntry) bool {
	if row.ID != entry.ArtifactID || row.TMDBID == nil || *row.TMDBID != entry.TMDBID {
		return false
	}
	rowSeason, rowEpisode := 0, 0
	if row.Season != nil {
		rowSeason = *row.Season
	}
	if row.Episode != nil {
		rowEpisode = *row.Episode
	}
	if rowSeason != entry.Season || rowEpisode != entry.Episode {
		return false
	}
	if entry.RegistryPath == "" || derefString(row.Path) != entry.RegistryPath {
		return false
	}
	if entry.Kind != "" && !strings.EqualFold(registryString(row.Kind), entry.Kind) {
		return false
	}
	return true
}
