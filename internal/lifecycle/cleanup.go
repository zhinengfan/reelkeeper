package lifecycle

// physical cleanup. Cleanup executes the *physical* half of an existing decision
// (title.state == Pruned, from `rk doctor --prune --apply` + lifecycle.prune
// rules): it never decides which title goes away, never writes title.state, and
// deletes only registered files of Pruned titles before correcting the stale
// registry rows/episode marks through checked primitives. Safety: default
// dry-run; only kind=strm managed content or kind=mp4 regular unchanged files
// are deletable; unowned/external files, symlinks, escaping paths and unknown
// kinds are never touched; --force never bypasses the root-identity guard;
// delete order file → registration → episode mark leaves retry evidence, so a
// rerun converges.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// Cleanup action vocabulary (stable JSON strings).
const (
	CleanupActionDeleteFile         = "delete-file"
	CleanupActionRemoveRegistration = "remove-registration"
	CleanupActionResetEpisode       = "reset-episode"
	CleanupActionSkip               = "skip"
)

// LibraryCleanupOptions configures one cleanup preview/apply.
type LibraryCleanupOptions struct {
	MediaRoot  string
	StoredRoot string
	// Apply=false is the default reviewable preview: nothing is deleted or written.
	Apply bool
	// Force suppresses the suspicious-empty-root refusal. It never bypasses the
	// root identity check or a per-file verification.
	Force bool
	// Plan is the previewed artifact set. Required with Apply=true; when set,
	// only these artifact identities are considered (new Pruned titles between
	// preview and apply are not deleted).
	Plan *CleanupPlan
}

// CleanupAction is one planned or applied cleanup step.
type CleanupAction struct {
	Action     string `json:"action"`
	TMDBID     int64  `json:"tmdb_id,omitempty"`
	Season     int    `json:"season,omitempty"`
	Episode    int    `json:"episode,omitempty"`
	ArtifactID int64  `json:"artifact_id,omitempty"`
	Path       string `json:"path,omitempty"`
	// RegistryPath is artifact.path byte for byte (the checked DELETE predicate).
	RegistryPath string `json:"registry_path,omitempty"`
	Kind         string `json:"kind,omitempty"`
	TitleState   string `json:"title_state,omitempty"`
	SizeBytes    int64  `json:"size_bytes,omitempty"`
	Reason       string `json:"reason,omitempty"`
	Detail       string `json:"detail,omitempty"`
	Applied      bool   `json:"applied"`
}

// CleanupProtected is one file cleanup will not touch.
type CleanupProtected struct {
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes,omitempty"`
	Reason string `json:"reason"`
}

// LibraryCleanupReport is the `rk library cleanup` document.
type LibraryCleanupReport struct {
	MediaRoot  string `json:"media_root"`
	StoredRoot string `json:"stored_root,omitempty"`
	DryRun     bool   `json:"dry_run"`

	PrunedTitles   int   `json:"pruned_titles"`
	CandidateFiles int   `json:"candidate_files"`
	CandidateBytes int64 `json:"candidate_bytes"`
	RowOnly        int   `json:"row_only"`

	Actions          []CleanupAction    `json:"actions,omitempty"`
	ProtectedSamples []CleanupProtected `json:"protected_samples,omitempty"`
	UnownedFiles     int                `json:"unowned_files"`
	UnownedBytes     int64              `json:"unowned_bytes"`
	Symlinks         int                `json:"symlinks"`

	// Plan is the dry-run preview's apply permission; empty unless the caller
	// serializes it with --plan-out. PlanBound marks an apply that followed one.
	Plan      *CleanupPlan `json:"plan,omitempty"`
	PlanBound bool         `json:"plan_bound,omitempty"`
	// SkippedOffPlan counts currently-Prune-eligible artifacts not present in the
	// plan. They are deliberately not touched.
	SkippedOffPlan int `json:"skipped_off_plan,omitempty"`
	PlanEntries    int `json:"plan_entries,omitempty"`
	// PlanResets counts approved episode-level resets in the plan;
	// PlanResetsSkipped counts those that no longer applied at apply time.
	PlanResets        int `json:"plan_resets,omitempty"`
	PlanResetsSkipped int `json:"plan_resets_skipped,omitempty"`

	EmptyRootSuspected bool   `json:"empty_root_suspected,omitempty"`
	EmptyRootGuard     string `json:"empty_root_guard,omitempty"`
	Forced             bool   `json:"forced,omitempty"`
	RootAborted        bool   `json:"root_aborted,omitempty"`

	DeletedFiles   int   `json:"deleted_files"`
	DeletedBytes   int64 `json:"deleted_bytes"`
	RemovedRows    int   `json:"removed_rows"`
	EpisodesReset  int   `json:"episodes_reset"`
	ActionsSkipped int   `json:"actions_skipped"`
	Failed         int   `json:"failed"`
	RemainingFiles int   `json:"remaining_pruned_files"`
	RemainingRows  int   `json:"remaining_pruned_rows"`
	RemainingGaps  int   `json:"remaining_episode_gaps"`

	Notes    []string `json:"notes,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

type cleanupPlan struct {
	report        *LibraryCleanupReport
	mediaRoot     string
	guard         *libraryfile.RootGuard
	store         Store
	opts          LibraryCleanupOptions
	checks        []ArtifactCheck
	rowOnly       map[int64]bool
	deleteOutcome map[int64]string
	resetPlanned  map[libraryEpisodeKey]bool
	episodeStates map[libraryEpisodeKey]string
	episodeLoaded map[librarySeasonKey]bool
}

// CleanupLibrary plans and (with Apply) executes physical cleanup of Pruned
// titles. It never changes title.state and never deletes an unregistered file.
func (e *Engine) CleanupLibrary(ctx context.Context, opts LibraryCleanupOptions) (*LibraryCleanupReport, error) {
	mediaRoot, err := cleanReconcileRoot(opts.MediaRoot, "--media-root")
	if err != nil {
		return nil, fmt.Errorf("library cleanup: %w", err)
	}
	guard, err := newLibraryRootGuard(mediaRoot)
	if err != nil {
		return nil, fmt.Errorf("library cleanup: %w", err)
	}
	report := &LibraryCleanupReport{MediaRoot: mediaRoot, DryRun: !opts.Apply}
	if strings.TrimSpace(opts.StoredRoot) != "" {
		storedRoot, rootErr := cleanReconcileRoot(opts.StoredRoot, "--stored-root")
		if rootErr != nil {
			return nil, fmt.Errorf("library cleanup: %w", rootErr)
		}
		report.StoredRoot = storedRoot
	}
	if opts.Apply && opts.Plan == nil {
		return nil, ErrCleanupPlanRequired
	}
	var (
		approved       map[int64]CleanupPlanEntry
		approvedResets map[libraryEpisodeKey]bool
	)
	if opts.Plan != nil {
		validated, resets, planErr := opts.Plan.validate(guard, report.StoredRoot)
		if planErr != nil {
			return nil, planErr
		}
		approved = validated
		approvedResets = resets
		report.PlanBound = true
		report.PlanEntries = len(approved)
		report.PlanResets = len(resets)
	}
	if e == nil || e.store == nil {
		return nil, ErrNoStore
	}
	lister, ok := e.store.(artifactLister)
	if !ok {
		return nil, fmt.Errorf("library cleanup: store cannot list artifacts: %w", ErrNoArtifactStore)
	}
	artifacts, err := lister.ListArtifacts(ctx, 0)
	if err != nil {
		return nil, fmt.Errorf("library cleanup: %w", err)
	}

	plan := &cleanupPlan{
		report:        report,
		mediaRoot:     mediaRoot,
		guard:         guard,
		opts:          opts,
		rowOnly:       make(map[int64]bool),
		deleteOutcome: make(map[int64]string),
		resetPlanned:  make(map[libraryEpisodeKey]bool),
		episodeStates: make(map[libraryEpisodeKey]string),
		episodeLoaded: make(map[librarySeasonKey]bool),
	}
	plan.store = e.store
	titles := newTitleStateCache(e)
	prunedTitles := make(map[int64]struct{})
	registeredRel := make(map[string]struct{}, len(artifacts))
	reportOK, reportMissing, reportMismatch := 0, 0, 0
	plan.checks = make([]ArtifactCheck, 0, len(artifacts))
	for _, artifact := range artifacts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		check := checkArtifactOnDisk(artifact, mediaRoot, guard.Real(), report.StoredRoot)
		plan.checks = append(plan.checks, check)
		switch check.Verdict {
		case ArtifactVerdictOK:
			reportOK++
			addRegisteredRel(registeredRel, mediaRoot, guard.Real(), check.Resolved)
		case ArtifactVerdictMissing:
			reportMissing++
		case ArtifactVerdictMismatch:
			reportMismatch++
		}
		state := titles.state(ctx, derefInt64(check.TMDBID))
		if state == registry.StatePruned.String() {
			if check.TMDBID != nil {
				prunedTitles[*check.TMDBID] = struct{}{}
			}
		}
		if state != registry.StatePruned.String() {
			continue
		}
		if approved != nil {
			entry, inPlan := approved[check.ArtifactID]
			if !inPlan {
				report.SkippedOffPlan++
				continue
			}
			if !cleanupPlanEntryMatchesArtifact(entry, check.ArtifactID, derefInt64(check.TMDBID),
				derefInt(check.Season), derefInt(check.Episode), check.Path, check.Kind) {
				report.SkippedOffPlan++
				continue
			}
			planApprovedArtifact(ctx, plan, artifact, check, state, entry)
			continue
		}
		planArtifact(ctx, plan, artifact, check, state)
	}
	report.PrunedTitles = len(prunedTitles)

	// Coordinates that this run actually accepted (delete-file or row-only), not
	// merely approved at preview: a plan entry skipped because its file changed
	// must not get its episode mark corrected either.
	acceptedKeys := make(map[libraryEpisodeKey]bool)
	for _, action := range report.Actions {
		if action.Action != CleanupActionDeleteFile && action.Action != CleanupActionRemoveRegistration {
			continue
		}
		if action.Season > 0 && action.Episode > 0 {
			acceptedKeys[libraryEpisodeKey{action.TMDBID, action.Season, action.Episode}] = true
		}
	}

	// Registered-but-no-artifact episode rows of Pruned titles are leftovers of
	// an interrupted row cleanup; plan their mark correction too. In a
	// plan-bound apply only coordinates the operator previewed are corrected.
	gapsByKey := make(map[libraryEpisodeKey]store.EpisodeAudit)
	if auditor, ok := e.store.(libraryAuditor); ok {
		gaps, gapErr := auditor.AuditEpisodes(ctx, 0)
		if gapErr != nil {
			return nil, fmt.Errorf("library cleanup: %w", gapErr)
		}
		for _, gap := range gaps {
			if gap.Reason != "artifact_missing" {
				continue
			}
			if titles.state(ctx, gap.TMDBID) != registry.StatePruned.String() {
				continue
			}
			gapsByKey[libraryEpisodeKey{gap.TMDBID, gap.Season, gap.Episode}] = gap
		}
	}

	// A plan may explicitly approve an episode reset. It is honored only when the
	// coordinate is still a Pruned-title gap with no artifact row right now: a
	// protected or newly registered file must never be bypassed by a reset plan.
	if approvedResets != nil {
		resetKeys := make([]libraryEpisodeKey, 0, len(approvedResets))
		for key := range approvedResets {
			resetKeys = append(resetKeys, key)
		}
		sort.Slice(resetKeys, func(i, j int) bool {
			if resetKeys[i].tmdbID != resetKeys[j].tmdbID {
				return resetKeys[i].tmdbID < resetKeys[j].tmdbID
			}
			if resetKeys[i].season != resetKeys[j].season {
				return resetKeys[i].season < resetKeys[j].season
			}
			return resetKeys[i].episode < resetKeys[j].episode
		})
		for _, key := range resetKeys {
			if _, isGap := gapsByKey[key]; !isGap {
				report.Warnings = append(report.Warnings, fmt.Sprintf(
					"planned reset %s no longer applies (artifacts remain or title is no longer Pruned), unchanged. Preview again",
					keyLabel(key)))
				report.PlanResetsSkipped++
				continue
			}
			acceptedKeys[key] = true
		}
	}

	for key := range gapsByKey {
		if approved != nil && !acceptedKeys[key] {
			continue
		}
		plan.planReset(ctx, key, "Pruned episode marked materialized without artifacts, reset to missing")
	}
	for _, warning := range titles.warnings() {
		report.Warnings = append(report.Warnings, warning)
	}

	unowned, scanErr := scanUnownedFiles(mediaRoot, registeredRel, 5)
	if scanErr != nil {
		return nil, fmt.Errorf("library cleanup: %w", scanErr)
	}
	report.UnownedFiles = unowned.files
	report.UnownedBytes = unowned.bytes
	report.Symlinks = unowned.symlinks
	for _, warning := range unowned.warnings {
		report.Warnings = append(report.Warnings, warning)
	}
	for _, sample := range unowned.samples {
		report.ProtectedSamples = append(report.ProtectedSamples, CleanupProtected{
			Path: sample.Path, Bytes: sample.Bytes,
			Reason: "cleanup never deletes unregistered or external files",
		})
	}

	// Owner decision 13: an active save intent covering a coordinate turns every
	// planned deletion/registration removal/episode reset for that coordinate
	// into a skip, before a plan is written. Apply re-checks the intents again
	// (see applyDeletes/applyRemovals/applyResets) so an intent created after
	// preview still prevents the physical delete.
	if err := protectActionsBySaveIntent(ctx, e.store, report); err != nil {
		return nil, err
	}
	sortCleanupActions(report.Actions)
	for _, action := range report.Actions {
		switch action.Action {
		case CleanupActionDeleteFile:
			report.CandidateFiles++
			report.CandidateBytes += action.SizeBytes
		case CleanupActionRemoveRegistration:
			if plan.rowOnly[action.ArtifactID] {
				report.RowOnly++
			}
		}
	}

	// The same mount guard as reconcile, applied to the whole artifact table: all rows
	// missing is a mount problem, not cleanup work. --force only lifts this
	// confirmation; root identity and per-file checks remain.
	if reportOK == 0 && reportMissing > 0 && len(artifacts) > 0 && len(report.Actions) > 0 {
		report.EmptyRootSuspected = true
		report.EmptyRootGuard = fmt.Sprintf(
			"media_root %q: none of %d registered files found (missing=%d mismatch=%d). "+
				"media_root may be empty or unmounted. --apply deletes Pruned files and removes registrations. Verify the mount before using --force",
			mediaRoot, len(artifacts), reportMissing, reportMismatch)
		switch {
		case opts.Apply && !opts.Force:
			report.Warnings = append(report.Warnings, "--apply refused: "+report.EmptyRootGuard)
			return report, fmt.Errorf("%w: %s", ErrSuspiciousEmptyMediaRoot, report.EmptyRootGuard)
		case opts.Force:
			report.Forced = true
			report.Warnings = append(report.Warnings,
				report.EmptyRootGuard+" (--force still checks each file for existence, ownership and permissions)")
		default:
			report.Warnings = append(report.Warnings,
				report.EmptyRootGuard+" (dry run, no writes. --apply requires --force for this data)")
		}
	}

	report.Notes = []string{
		"Only registered files of Pruned titles qualify. rk doctor --prune --apply and lifecycle.prune rules determine title.state. Cleanup leaves it unchanged.",
		"Only artifacts previewed in --plan can be deleted. New Pruned entries are skipped.",
		"Stable strm URLs must match the registered TMDB ID, season and episode. External strm and mp4 files without write-time ownership evidence are kept and counted separately.",
		"Cleanup deletes the file, removes its registration, then resets episode status. Rerun after interruption to clear stale registrations.",
		"Cleanup skips unregistered or external files, symlinks, paths outside the root and unknown kinds. --force only bypasses the empty mount check.",
		"Only planned strm files with matching stable rk URLs can be deleted. External strm and mp4 files without ownership evidence count as protected_pruned.",
		"The plan binds each action. A reappearing file cannot be deleted under a registration-only action. Preview again if the media root target changes.",
		"Active save intents protect matching titles, seasons or episodes at preview and apply. save_intent_protected leaves files, registrations and episodes unchanged. Read failures block cleanup.",
	}
	if report.PlanBound && report.SkippedOffPlan > 0 {
		report.Notes = append(report.Notes, fmt.Sprintf(
			"skipped %d Pruned entries added or changed since preview", report.SkippedOffPlan))
	}
	if !opts.Apply {
		report.Notes = append(report.Notes, "Dry run only. Use --plan-out to save the plan required by --apply.")
		if approved == nil {
			report.Plan = cleanupPlanFromReport(report, guard)
		}
		return report, nil
	}

	if err := guard.Check(); err != nil {
		plan.abortAll(err)
		return report, err
	}
	plan.apply(ctx)
	plan.recount(ctx, lister, mediaRoot, guard.Real())
	return report, nil
}

// protectActionsBySaveIntent converts every planned mutation covered by an
// active save intent into a skip. Skips approve nothing, so they are excluded
// from the persisted plan as well as from apply. A lookup error aborts the
// preview/apply before anything can be unlinked or reset.
func protectActionsBySaveIntent(ctx context.Context, st Store, report *LibraryCleanupReport) error {
	for i := range report.Actions {
		action := &report.Actions[i]
		switch action.Action {
		case CleanupActionDeleteFile, CleanupActionRemoveRegistration, CleanupActionResetEpisode:
		default:
			continue
		}
		protected, err := saveIntentProtects(ctx, st, action.TMDBID, action.Season, action.Episode)
		if err != nil {
			return fmt.Errorf("library cleanup: %s: %w", ReasonSaveIntentLookupError, err)
		}
		if !protected {
			continue
		}
		action.Action = CleanupActionSkip
		action.Reason = ReasonSaveIntentProtected
		action.Detail = "active save intent covers this coordinate (title/season/episode): keep file, registration and episode mark"
	}
	return nil
}

// planArtifact turns one artifact of a Pruned title into cleanup actions.
func planArtifact(ctx context.Context, plan *cleanupPlan, artifact registry.Artifact, check ArtifactCheck, titleState string) {
	key, hasCoords := checkEpisodeKey(check)
	switch check.Verdict {
	case ArtifactVerdictMismatch:
		plan.addSkip(check, titleState, "path outside root or unresolved ("+check.Reason+"), kept file and registration", 0)
		return
	case ArtifactVerdictOK:
		info, err := os.Lstat(check.Resolved)
		if err != nil {
			plan.addSkip(check, titleState, "stat before deletion failed: "+err.Error(), 0)
			return
		}
		if info.Mode()&os.ModeSymlink != 0 {
			plan.addSkip(check, titleState, "cleanup never deletes symlinks or their targets", info.Size())
			return
		}
		if !info.Mode().IsRegular() {
			plan.addSkip(check, titleState, fmt.Sprintf("path is not a regular file (mode %s), skipping deletion", info.Mode()), 0)
			return
		}
		kind := strings.TrimSpace(check.Kind)
		evidence := prunedDeletionEvidence(prunedFileFacts{
			TMDBID: derefInt64(check.TMDBID), Season: derefInt(check.Season),
			Episode: derefInt(check.Episode), Kind: kind, Path: check.Resolved,
		})
		if !evidence.Eligible {
			plan.addSkip(check, titleState, evidence.Reason, info.Size())
			return
		}

		action := CleanupAction{
			Action:       CleanupActionDeleteFile,
			TMDBID:       derefInt64(check.TMDBID),
			ArtifactID:   check.ArtifactID,
			Path:         check.Resolved,
			RegistryPath: check.Path,
			Kind:         kind,
			TitleState:   titleState,
			SizeBytes:    info.Size(),
			Reason:       "Pruned title: delete registered file and keep watch progress, favorites and sources",
		}
		if hasCoords {
			action.Season, action.Episode = key.season, key.episode
		}
		plan.report.Actions = append(plan.report.Actions, action)

		plan.addRemove(action, check, "remove registration after successful file deletion")

	case ArtifactVerdictMissing:
		planRowOnlyRemoval(plan, check, titleState)
	}
	if hasCoords {
		plan.planReset(ctx, key, "reset episode status if no artifacts remain after cleanup")
	}
}

// planRowOnlyRemoval plans the removal of a registration whose file is already
// gone. It never plans a deletion.
func planRowOnlyRemoval(plan *cleanupPlan, check ArtifactCheck, titleState string) {
	action := CleanupAction{
		Action:       CleanupActionRemoveRegistration,
		TMDBID:       derefInt64(check.TMDBID),
		ArtifactID:   check.ArtifactID,
		Path:         missingActionPath(check),
		RegistryPath: check.Path,
		Kind:         check.Kind,
		TitleState:   titleState,
		Reason:       "Pruned file already absent, remove only the stale registration",
	}
	if key, ok := checkEpisodeKey(check); ok {
		action.Season, action.Episode = key.season, key.episode
	}
	plan.report.Actions = append(plan.report.Actions, action)
	plan.rowOnly[action.ArtifactID] = true
}

// planApprovedArtifact applies one plan entry to the current disk/registry facts.
//
// The approval is per action: a row-only approval (file was already missing) can
// never become a deletion, even if a file with the same coordinates reappeared.
// A delete approval still converges to row-only when the approved file is really
// gone, which is how an interrupted run finishes with the same plan.
func planApprovedArtifact(ctx context.Context, plan *cleanupPlan, artifact registry.Artifact, check ArtifactCheck, titleState string, entry CleanupPlanEntry) {
	key, hasCoords := checkEpisodeKey(check)

	// Row-only approvals never authorize a deletion: a file that reappeared at
	// the path (whatever its coordinates) keeps both the file and the row and
	// needs a fresh preview.
	if entry.Action == CleanupPlanActionRemoveRegistration {
		if check.Verdict != ArtifactVerdictMissing {
			plan.addSkip(check, titleState,
				"plan only permits removing a missing file registration, but the file exists or cannot be checked. Kept both. Preview again", 0)
			return
		}
		if reason := cleanupDirMismatch(entry, check); reason != "" {
			plan.addSkip(check, titleState, reason, 0)
			return
		}
		planRowOnlyRemoval(plan, check, titleState)
		if hasCoords {
			plan.planReset(ctx, key, "planned registration removal still applies, reset episode status if no artifacts remain")
		}
		return
	}

	if entry.Action != CleanupPlanActionDeleteFile {
		plan.addSkip(check, titleState, "plan entry lacks an approved action. Preview again", 0)
		return
	}

	// A delete approval is bound to the disk it was previewed on. Check the
	// resolved directory even when the file is gone, so a retargeted media root
	// cannot turn the approval into a row-only removal of a registration whose
	// file still exists on the original disk.
	if reason := cleanupDirMismatch(entry, check); reason != "" {
		plan.addSkip(check, titleState, reason, 0)
		return
	}
	switch check.Verdict {
	case ArtifactVerdictOK:
		currentReal := resolveRealPath(check.Resolved)
		if entry.ResolvedPath == "" || currentReal != entry.ResolvedPath {
			plan.addSkip(check, titleState, fmt.Sprintf(
				"file target changed (planned %q, now %q). Preview again", entry.ResolvedPath, currentReal), 0)
			return
		}
		planArtifact(ctx, plan, artifact, check, titleState)
	case ArtifactVerdictMissing:
		// The approved deletion already happened (or the file vanished): finish
		// the registration half with the same plan.
		planRowOnlyRemoval(plan, check, titleState)
		if hasCoords {
			plan.planReset(ctx, key, "planned deletion complete, reset episode status if no artifacts remain")
		}
	default:
		plan.addSkip(check, titleState, "path outside root or unresolved ("+check.Reason+"). Preview again", 0)
	}
}

// cleanupDirMismatch reports why the current resolved directory is not the one
// the plan was approved on ("" means it still matches).
func cleanupDirMismatch(entry CleanupPlanEntry, check ArtifactCheck) string {
	plannedDir := entry.ResolvedDir
	currentDir := resolveRealDir(check.Resolved)
	switch {
	case plannedDir == "" && currentDir != "":
		return "target directory appeared after preview, mount or root may have changed. Preview again"
	case plannedDir != "" && currentDir != plannedDir:
		return fmt.Sprintf("media root or directory target changed (planned %q, now %q). Preview again", plannedDir, currentDir)
	}
	return ""

}

func (p *cleanupPlan) addRemove(deleteAction CleanupAction, check ArtifactCheck, reason string) {
	action := CleanupAction{
		Action:       CleanupActionRemoveRegistration,
		TMDBID:       deleteAction.TMDBID,
		Season:       deleteAction.Season,
		Episode:      deleteAction.Episode,
		ArtifactID:   deleteAction.ArtifactID,
		Path:         deleteAction.Path,
		RegistryPath: deleteAction.RegistryPath,
		Kind:         deleteAction.Kind,
		TitleState:   deleteAction.TitleState,
		Reason:       reason,
	}
	p.report.Actions = append(p.report.Actions, action)
}

func (p *cleanupPlan) addSkip(check ArtifactCheck, titleState, reason string, size int64) {
	action := CleanupAction{
		Action:     CleanupActionSkip,
		TMDBID:     derefInt64(check.TMDBID),
		ArtifactID: check.ArtifactID,
		Path:       check.Path,
		Kind:       check.Kind,
		TitleState: titleState,
		SizeBytes:  size,
		Reason:     reason,
	}
	if key, ok := checkEpisodeKey(check); ok {
		action.Season, action.Episode = key.season, key.episode
	}
	p.report.Actions = append(p.report.Actions, action)
}

func (p *cleanupPlan) planReset(ctx context.Context, key libraryEpisodeKey, reason string) {
	if p.resetPlanned[key] || key.episode <= 0 {
		return
	}
	state, err := p.episodeState(ctx, key)
	if err != nil {
		p.report.Warnings = append(p.report.Warnings, "cannot read episode state: "+err.Error())
		return
	}
	if state != store.EpisodeStateMaterialized {
		return
	}
	p.resetPlanned[key] = true
	p.report.Actions = append(p.report.Actions, CleanupAction{
		Action:     CleanupActionResetEpisode,
		TMDBID:     key.tmdbID,
		Season:     key.season,
		Episode:    key.episode,
		TitleState: registry.StatePruned.String(),
		Reason:     reason + " (materialized to missing)",
	})
}

func (p *cleanupPlan) episodeState(ctx context.Context, key libraryEpisodeKey) (string, error) {
	if state, ok := p.episodeStates[key]; ok {
		return state, nil
	}
	seasonKey := librarySeasonKey{tmdbID: key.tmdbID, season: key.season}
	if !p.episodeLoaded[seasonKey] {
		lister, ok := p.store.(episodeLister)
		if !ok {
			p.episodeLoaded[seasonKey] = true
			return "", nil
		}
		rows, err := lister.ListEpisodes(ctx, key.tmdbID, key.season, 0)
		if err != nil {
			return "", err
		}
		for _, row := range rows {
			state := ""
			if row.State != nil {
				state = strings.TrimSpace(string(*row.State))
			}
			p.episodeStates[libraryEpisodeKey{row.TMDBID, row.Season, row.Episode}] = state
		}
		p.episodeLoaded[seasonKey] = true
	}
	return p.episodeStates[key], nil
}

func (p *cleanupPlan) requireRoot() error {
	if err := p.guard.Check(); err != nil {
		return fmt.Errorf("media_root guard: %w", err)
	}
	return nil
}

func (p *cleanupPlan) freshTitleState(ctx context.Context, tmdbID int64) (string, error) {
	if tmdbID == 0 {
		return "", nil
	}
	title, err := p.store.GetTitle(ctx, tmdbID)
	if err != nil {
		return "", err
	}
	return title.State.String(), nil
}

func (p *cleanupPlan) abortAll(cause error) {
	p.report.RootAborted = true
	reason := "skipped: " + cause.Error()
	p.report.Warnings = append(p.report.Warnings, reason)
	for i := range p.report.Actions {
		action := &p.report.Actions[i]
		if action.Action == CleanupActionSkip || action.Applied {
			continue
		}
		action.Detail = reason
		p.report.Failed++
	}
}

// apply runs file deletion, then registration removal, then episode correction.
// That order is the interruption contract: a crash after the unlink leaves a
// missing registration, which the next run plans as a row-only cleanup.
func (p *cleanupPlan) apply(ctx context.Context) {
	p.applyDeletes(ctx)
	p.applyRemovals(ctx)
	p.applyResets(ctx)
}

func (p *cleanupPlan) applyDeletes(ctx context.Context) {
	for i := range p.report.Actions {
		action := &p.report.Actions[i]
		if action.Action != CleanupActionDeleteFile || action.Applied {
			continue
		}
		if err := ctx.Err(); err != nil {
			return
		}
		if err := p.requireRoot(); err != nil {
			p.failAction(action, err.Error())
			p.deleteOutcome[action.ArtifactID] = "failed"
			continue
		}
		state, err := p.freshTitleState(ctx, action.TMDBID)
		if err != nil {
			p.failAction(action, "cannot read title state: "+err.Error())
			p.deleteOutcome[action.ArtifactID] = "failed"
			continue
		}
		if state != registry.StatePruned.String() {
			p.skipAction(action, "title no longer Pruned (now "+orUnknown(state)+"), skipping deletion")
			p.deleteOutcome[action.ArtifactID] = "skipped"
			continue
		}
		// Re-read at apply time: an intent created after preview must stop the
		// delete; a failed read must never be treated as "no intent".
		intentProtected, intentErr := saveIntentProtects(ctx, p.store, action.TMDBID, action.Season, action.Episode)
		if intentErr != nil {
			p.failAction(action, ReasonSaveIntentLookupError+": "+intentErr.Error())
			p.deleteOutcome[action.ArtifactID] = "failed"
			continue
		}
		if intentProtected {
			action.Reason = ReasonSaveIntentProtected
			p.skipAction(action, ReasonSaveIntentProtected+": active save intent covers this coordinate at apply time")
			p.deleteOutcome[action.ArtifactID] = "skipped"
			continue
		}
		matches, matchErr := p.artifactRowStillMatches(ctx, *action)
		if matchErr != nil {
			p.failAction(action, "cannot check registration before deletion: "+matchErr.Error())
			p.deleteOutcome[action.ArtifactID] = "failed"
			continue
		}
		if !matches {
			p.skipAction(action, "registration changed or disappeared after preview, file ownership uncertain. Kept file")
			p.deleteOutcome[action.ArtifactID] = "skipped"
			continue
		}
		parent := filepath.Dir(action.Path)
		if err := p.guard.CheckDir(parent, nil); err != nil {
			p.failAction(action, err.Error())
			p.deleteOutcome[action.ArtifactID] = "failed"
			continue
		}
		info, statErr := os.Lstat(action.Path)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				// The file is already gone (another cleanup or an operator). The
				// registration cleanup below still has to run, so this is success
				// for the delete step, not a failure.
				action.Applied = true
				action.Detail = "file already absent, skipping deletion and removing stale registration"
				p.deleteOutcome[action.ArtifactID] = "ok"
				continue
			}
			p.failAction(action, "stat before deletion failed: "+statErr.Error())
			p.deleteOutcome[action.ArtifactID] = "failed"
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			p.skipAction(action, "path no longer a regular file, skipping deletion")
			p.deleteOutcome[action.ArtifactID] = "skipped"
			continue
		}
		evidence := prunedDeletionEvidence(prunedFileFacts{
			TMDBID: action.TMDBID, Season: action.Season, Episode: action.Episode,
			Kind: action.Kind, Path: action.Path,
		})
		if !evidence.Eligible {
			p.skipAction(action, evidence.Reason)
			p.deleteOutcome[action.ArtifactID] = "skipped"
			continue
		}
		remove := func() error {
			if err := p.guard.CheckDir(parent, nil); err != nil {
				return err
			}
			current, err := os.Lstat(action.Path)
			if err != nil {
				return err
			}
			if !os.SameFile(info, current) || !current.Mode().IsRegular() {
				return fmt.Errorf("path was replaced before removal")
			}
			return os.Remove(action.Path)
		}
		var removeErr error
		if guard, ok := p.store.(interface {
			WithUnprotectedSaveCoordinate(context.Context, int64, int, int, func() error) error
		}); ok {
			removeErr = guard.WithUnprotectedSaveCoordinate(ctx, action.TMDBID, action.Season, action.Episode, remove)
		} else {
			removeErr = remove()
		}
		if errors.Is(removeErr, store.ErrSaveIntentProtected) {
			action.Reason = ReasonSaveIntentProtected
			p.skipAction(action, ReasonSaveIntentProtected+": active save intent covers this coordinate at apply time")
			p.deleteOutcome[action.ArtifactID] = "skipped"
			continue
		}
		if removeErr != nil {
			p.failAction(action, "cannot delete file: "+removeErr.Error())
			p.deleteOutcome[action.ArtifactID] = "failed"
			continue
		}
		p.report.DeletedFiles++
		p.report.DeletedBytes += info.Size()
		action.Applied = true
		action.Detail = "deleted Pruned file, left user_state, source and title.state unchanged"
		p.deleteOutcome[action.ArtifactID] = "ok"
	}
}

func (p *cleanupPlan) applyRemovals(ctx context.Context) {
	deleter, ok := p.store.(artifactDeleter)
	for i := range p.report.Actions {
		action := &p.report.Actions[i]
		if action.Action != CleanupActionRemoveRegistration || action.Applied {
			continue
		}
		if err := ctx.Err(); err != nil {
			return
		}
		if err := p.requireRoot(); err != nil {
			p.failAction(action, err.Error())
			continue
		}
		if !p.rowOnly[action.ArtifactID] {
			switch p.deleteOutcome[action.ArtifactID] {
			case "ok":
			case "skipped":
				p.skipAction(action, "file protected or changed, kept registration")
				continue
			default:
				p.skipAction(action, "file deletion failed, kept registration for retry")
				continue
			}
		}
		state, err := p.freshTitleState(ctx, action.TMDBID)
		if err != nil {
			p.failAction(action, "cannot read title state: "+err.Error())
			continue
		}
		if state != registry.StatePruned.String() {
			p.skipAction(action, "title no longer Pruned (now "+orUnknown(state)+"), kept registration")
			continue
		}
		intentProtected, intentErr := saveIntentProtects(ctx, p.store, action.TMDBID, action.Season, action.Episode)
		if intentErr != nil {
			p.failAction(action, ReasonSaveIntentLookupError+": "+intentErr.Error())
			continue
		}
		if intentProtected {
			action.Reason = ReasonSaveIntentProtected
			p.skipAction(action, ReasonSaveIntentProtected+": active save intent covers this coordinate at apply time")
			continue
		}
		inspection := libraryfile.Inspect(p.mediaRoot, action.Path)
		if inspection.Kind != libraryfile.KindMissing {
			p.skipAction(action, "file appeared or path became occupied after preview ("+string(inspection.Kind)+"), kept registration. Retry")
			continue
		}
		if !ok {
			p.failAction(action, "store lacks conditional deletion (DeleteArtifactChecked)")
			continue
		}
		expected := cleanupExpectedArtifact(*action)
		deleteChecked := deleter.DeleteArtifactChecked
		if guard, ok := p.store.(interface {
			DeleteUnprotectedArtifactChecked(context.Context, registry.Artifact) (bool, error)
		}); ok {
			deleteChecked = guard.DeleteUnprotectedArtifactChecked
		}
		removed, deleteErr := deleteChecked(ctx, expected)
		if errors.Is(deleteErr, store.ErrSaveIntentProtected) {
			action.Reason = ReasonSaveIntentProtected
			p.skipAction(action, ReasonSaveIntentProtected+": active save intent covers this coordinate at apply time")
			continue
		}
		if deleteErr != nil {
			p.failAction(action, "cannot remove registration: "+deleteErr.Error())
			continue
		}
		if !removed {
			p.skipAction(action, "registration changed or disappeared concurrently, nothing removed. Retry")
			continue
		}
		p.report.RemovedRows++
		action.Applied = true
		action.Detail = "removed stale Pruned registration, left files, paths, source and user_state unchanged"
	}
}

func (p *cleanupPlan) applyResets(ctx context.Context) {
	corrector, ok := p.store.(episodeStateCorrector)
	for i := range p.report.Actions {
		action := &p.report.Actions[i]
		if action.Action != CleanupActionResetEpisode || action.Applied {
			continue
		}
		if err := ctx.Err(); err != nil {
			return
		}
		if !ok {
			p.failAction(action, "store cannot reset episode status (ResetEpisodeMaterialized)")
			continue
		}
		intentProtected, intentErr := saveIntentProtects(ctx, p.store, action.TMDBID, action.Season, action.Episode)
		if intentErr != nil {
			p.failAction(action, ReasonSaveIntentLookupError+": "+intentErr.Error())
			continue
		}
		if intentProtected {
			action.Reason = ReasonSaveIntentProtected
			p.skipAction(action, ReasonSaveIntentProtected+": active save intent covers this coordinate at apply time")
			continue
		}
		reset := corrector.ResetEpisodeMaterialized
		if guard, ok := p.store.(interface {
			ResetUnprotectedEpisodeMaterialized(context.Context, int64, int, int) (bool, error)
		}); ok {
			reset = guard.ResetUnprotectedEpisodeMaterialized
		}
		changed, err := reset(ctx, action.TMDBID, action.Season, action.Episode)
		if errors.Is(err, store.ErrSaveIntentProtected) {
			action.Reason = ReasonSaveIntentProtected
			p.skipAction(action, ReasonSaveIntentProtected+": active save intent covers this coordinate at apply time")
			continue
		}
		if err != nil {
			p.failAction(action, "cannot reset episode status: "+err.Error())
			continue
		}
		if !changed {
			p.skipAction(action, "episode no longer materialized or still has artifacts, unchanged")
			continue
		}
		p.report.EpisodesReset++
		action.Applied = true
		action.Detail = "reset episode.state from materialized to missing only"
	}
}

// artifactRowStillMatches re-reads the row before unlinking the file. A row that
// was removed or rewritten after the preview must not authorize deleting a file
// it no longer names.
func (p *cleanupPlan) artifactRowStillMatches(ctx context.Context, action CleanupAction) (bool, error) {
	lister, ok := p.store.(artifactPathLister)
	if !ok {
		return false, fmt.Errorf("store cannot list artifacts by path")
	}
	rows, err := lister.ListArtifactsByPath(ctx, action.RegistryPath)
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		if row.ID != action.ArtifactID {
			continue
		}
		if row.TMDBID == nil || *row.TMDBID != action.TMDBID {
			continue
		}
		if action.Season == 0 {
			if row.Season != nil {
				continue
			}
		} else if row.Season == nil || *row.Season != action.Season {
			continue
		}
		if action.Episode == 0 {
			if row.Episode != nil {
				continue
			}
		} else if row.Episode == nil || *row.Episode != action.Episode {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(derefString(row.Kind)), strings.TrimSpace(action.Kind)) {
			continue
		}
		return true, nil
	}
	return false, nil
}

func cleanupExpectedArtifact(action CleanupAction) registry.Artifact {
	expected := registry.Artifact{ID: action.ArtifactID}
	if action.TMDBID != 0 {
		tmdbID := action.TMDBID
		expected.TMDBID = &tmdbID
	}
	if action.Season > 0 {
		season := action.Season
		expected.Season = &season
	}
	if action.Episode > 0 {
		episode := action.Episode
		expected.Episode = &episode
	}
	if action.RegistryPath != "" {
		path := action.RegistryPath
		expected.Path = &path
	}
	if action.Kind != "" {
		kind := action.Kind
		expected.Kind = &kind
	}
	return expected
}

func (p *cleanupPlan) skipAction(action *CleanupAction, detail string) {
	action.Detail = detail
	p.report.ActionsSkipped++
}

func (p *cleanupPlan) failAction(action *CleanupAction, detail string) {
	action.Detail = detail
	p.report.Failed++
}

// recount makes a rerun verifiable: how many Pruned-title files/registrations
// and episode gaps are still left.
func (p *cleanupPlan) recount(ctx context.Context, lister artifactLister, mediaRoot, realRoot string) {
	artifacts, err := lister.ListArtifacts(ctx, 0)
	if err != nil {
		p.report.Warnings = append(p.report.Warnings, "cannot reread artifacts after cleanup: "+err.Error())
		return
	}
	titles := newTitleStateCache(&Engine{store: p.store})
	for _, artifact := range artifacts {
		state := titles.state(ctx, derefInt64(artifact.TMDBID))
		if state != registry.StatePruned.String() {
			continue
		}
		check := checkArtifactOnDisk(artifact, mediaRoot, realRoot, p.report.StoredRoot)
		if check.Verdict == ArtifactVerdictMissing {
			p.report.RemainingRows++
		} else {
			p.report.RemainingFiles++
		}
	}
	for _, warning := range titles.warnings() {
		p.report.Warnings = append(p.report.Warnings, warning)
	}
	if auditor, ok := p.store.(libraryAuditor); ok {
		gaps, gapErr := auditor.AuditEpisodes(ctx, 0)
		if gapErr != nil {
			p.report.Warnings = append(p.report.Warnings, "cannot audit episodes after cleanup: "+gapErr.Error())
			return
		}
		for _, gap := range gaps {
			if gap.Reason != "artifact_missing" {
				continue
			}
			title, titleErr := p.store.GetTitle(ctx, gap.TMDBID)
			if titleErr == nil && title.State == registry.StatePruned {
				p.report.RemainingGaps++
			}
		}
	}
}

func sortCleanupActions(actions []CleanupAction) {
	order := map[string]int{
		CleanupActionDeleteFile:         0,
		CleanupActionRemoveRegistration: 1,
		CleanupActionResetEpisode:       2,
		CleanupActionSkip:               3,
	}
	sort.SliceStable(actions, func(i, j int) bool {
		left, right := &actions[i], &actions[j]
		if order[left.Action] != order[right.Action] {
			return order[left.Action] < order[right.Action]
		}
		if left.TMDBID != right.TMDBID {
			return left.TMDBID < right.TMDBID
		}
		if left.Season != right.Season {
			return left.Season < right.Season
		}
		if left.Episode != right.Episode {
			return left.Episode < right.Episode
		}
		return left.ArtifactID < right.ArtifactID
	})
}

func orUnknown(value string) string {
	if strings.TrimSpace(value) == "" {
		return "unknown"
	}
	return value
}
