package lifecycle

// Local repair of registry ↔ disk reconciliation. `rk doctor` moves stale titles,
// `rk library check` only reports; the 2026-11-07 incident (466 hand-deleted strm
// files left 466 registry rows claiming files existed; --apply was refused by the
// empty-root guard) needed the third answer: repair one episode at a time.
// Invariants: audit reuses store.AuditArtifacts / AuditEpisodes and ReconcileArtifacts'
// path rules; title.state is never written; files not provably rk's are never
// moved/deleted/registered; a missing or replaced media root refuses --apply. Apply
// order: registrations first, then previewed rebuilds; marks are corrected only after
// a rebuild's file exists. Every write is guarded by a fresh read immediately
// before it — a concurrent change becomes a reported skip, never a wrong write.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// Library repair action vocabulary. These strings are the JSON contract of
// `rk library reconcile --json`; consumers branch on them instead of parsing
// reasons.
const (
	// LibraryActionRegisterFile: a regular file at the trusted path whose
	// content carries matching stable coordinates has no artifact row →
	// insert one.
	LibraryActionRegisterFile = "register-file"
	// LibraryActionDropMissing: the artifact row's file is confirmed absent →
	// remove the stale registration (the file itself is already gone).
	LibraryActionDropMissing = "drop-missing-registration"
	// LibraryActionResetEpisode: the episode row says materialized but no
	// file/registration exists for it → materialized → missing.
	LibraryActionResetEpisode = "reset-episode"
	// LibraryActionRebuildStrm: rebuild the missing cms strm for exactly this
	// episode through RefreshSourcesManual + MaterializeEpisodes (only with --rebuild).
	LibraryActionRebuildStrm = "rebuild-strm"
	// LibraryActionSkip: reported but not planned, or planned then abandoned
	// because the disk/registry changed.
	LibraryActionSkip = "skip"
)

// libraryScanLimit bounds the unregistered-file scan. The production library of
// of the reconcile incident had 466 strm files; a walk that touches more than this stops
// and reports truncation instead of making a maintenance command slow on a
// pathological mount.
const libraryScanLimit = 20000

// ErrMediaRootChanged marks an apply stopped because media_root was replaced
// between planning and execution. --force never bypasses it. It is the shared
// libraryfile sentinel so the materializer's publish-time refusal and the
// planner's check are one condition.
var ErrMediaRootChanged = libraryfile.ErrRootChanged

// libraryAuditor is the optional store capability this file needs. Kept out of
// the Store interface for the same reason as artifactLister: the interface is
// shared by every lifecycle test fake and this is a read-only audit.
type libraryAuditor interface {
	AuditArtifacts(ctx context.Context, limit int) ([]store.ArtifactAudit, error)
	AuditEpisodes(ctx context.Context, limit int) ([]store.EpisodeAudit, error)
}

// artifactDeleter / episodeStateCorrector are the two corrective writes. They
// are implemented by *store.Store and asserted at run time so a fake without
// them still drives the dry-run planner.
type artifactDeleter interface {
	DeleteArtifactChecked(ctx context.Context, expected registry.Artifact) (bool, error)
}

type episodeStateCorrector interface {
	ResetEpisodeMaterialized(ctx context.Context, tmdbID int64, season, episode int) (bool, error)
}

type artifactPathLister interface {
	ListArtifactsByPath(ctx context.Context, path string) ([]registry.Artifact, error)
}

// episodeLister reads one season's episode rows. store.AuditArtifacts only
// returns rows that *disagree*, so it cannot answer "what is this consistent
// row's episode state?" — which is exactly what the repair plan needs before it
// can decide whether a completion mark is wrong.
type episodeLister interface {
	ListEpisodes(ctx context.Context, tmdbID int64, season, limit int) ([]registry.Episode, error)
}

// LibraryRepairOptions configures one reconciliation/repair pass.
type LibraryRepairOptions struct {
	TMDBID int64
	// MediaRoot is the NAS-local media library root. Required, absolute, and it
	// must already exist: classifying a library against a missing mount is the
	// accident this command exists to avoid.
	MediaRoot string
	// StoredRoot rebases artifact.path values written inside a container, using
	// exactly the same rule as `rk doctor --stored-root`.
	StoredRoot string
	// ServeURL is reported and used by the rebuild path (the materializer owns
	// the actual address). ParseStrmContent does not require a host match: the
	// documentation allows the deployment address to change.
	ServeURL string
	// Apply=false is a reviewable preview: nothing is written.
	Apply bool
	// Force suppresses the empty-root / empty-media guard. It never suppresses
	// the root-replacement check, and every action still re-verifies its own
	// disk/registry facts before writing.
	Force bool
	// Rebuild asks for the previewed missing strm episodes to be rebuilt through
	// the engine's source + materialize callbacks. In apply mode those callbacks
	// must be wired; a preview reports the plan without assembling or calling
	// them.
	Rebuild bool
	// RootGuard optionally pins the media root identity that the caller also
	// hands to the materializer. When nil, ReconcileLibrary creates its own.
	RootGuard *libraryfile.RootGuard
}

// LibraryRepairAction is one planned or applied repair.
type LibraryRepairAction struct {
	Action     string `json:"action"`
	TMDBID     int64  `json:"tmdb_id,omitempty"`
	Season     int    `json:"season,omitempty"`
	Episode    int    `json:"episode,omitempty"`
	ArtifactID int64  `json:"artifact_id,omitempty"`
	// Path is the absolute path that was inspected (after --stored-root
	// rebasing). It is never rewritten by this command.
	Path string `json:"path,omitempty"`
	// RegistryPath is artifact.path exactly as stored. It is the path half of the
	// checked DELETE, so a --stored-root rebase cannot make the predicate miss
	// the actual row.
	RegistryPath string `json:"registry_path,omitempty"`
	Kind         string `json:"kind,omitempty"`
	// Disk is the disk fact behind the action: missing / managed-strm / foreign
	// / not-regular / dangling-link / outside-root / unreadable / empty-path.
	Disk         string `json:"disk,omitempty"`
	EpisodeState string `json:"episode_state,omitempty"`
	Reason       string `json:"reason,omitempty"`
	// Detail is filled during an apply pass: what actually happened (including
	// a concurrent-change skip). Empty in a preview.
	Detail  string `json:"detail,omitempty"`
	Applied bool   `json:"applied"`
}

// LibraryFileNote is a file the command saw and deliberately left alone.
type LibraryFileNote struct {
	Path     string `json:"path"`
	Disk     string `json:"disk"`
	TMDBID   int64  `json:"tmdb_id,omitempty"`
	Season   int    `json:"season,omitempty"`
	Episode  int    `json:"episode,omitempty"`
	Reason   string `json:"reason"`
	Referred string `json:"referred,omitempty"`
}

// LibraryTitleNote reports a title whose state this command did not change, so
// the operator knows where the repair stops.
type LibraryTitleNote struct {
	TMDBID int64  `json:"tmdb_id"`
	Name   string `json:"name,omitempty"`
	State  string `json:"state"`
	Note   string `json:"note"`
}

func (opts LibraryRepairOptions) includes(id int64) bool {
	return opts.TMDBID == 0 || opts.TMDBID == id
}

// LibraryRepairReport is the `rk library reconcile` document, human and --json.
type LibraryRepairReport struct {
	TMDBID     int64  `json:"tmdb_id,omitempty"`
	MediaRoot  string `json:"media_root"`
	StoredRoot string `json:"stored_root,omitempty"`
	ServeURL   string `json:"serve_url,omitempty"`
	DryRun     bool   `json:"dry_run"`
	Rebuild    bool   `json:"rebuild"`
	// Artifact-table disk counts, same vocabulary as rk doctor.
	Checked  int `json:"checked"`
	OK       int `json:"ok"`
	Missing  int `json:"missing"`
	Mismatch int `json:"mismatch"`

	EmptyRootSuspected bool   `json:"empty_root_suspected,omitempty"`
	EmptyRootGuard     string `json:"empty_root_guard,omitempty"`
	Forced             bool   `json:"forced,omitempty"`
	RootAborted        bool   `json:"root_aborted,omitempty"`

	Actions   []LibraryRepairAction `json:"actions,omitempty"`
	Unmanaged []LibraryFileNote     `json:"unmanaged,omitempty"`
	Titles    []LibraryTitleNote    `json:"titles,omitempty"`

	// Apply results.
	ArtifactAuditGaps int `json:"artifact_audit_gaps"`
	EpisodeAuditGaps  int `json:"episode_audit_gaps"`
	Registered        int `json:"registered"`
	Duplicates        int `json:"duplicates"`
	Dropped           int `json:"dropped"`
	EpisodesReset     int `json:"episodes_reset"`
	RebuildTargets    int `json:"rebuild_targets"`
	RebuiltEpisodes   int `json:"rebuilt_episodes"`
	TitlesRebuilt     int `json:"titles_rebuilt"`
	RebuildFailed     int `json:"rebuild_failed"`
	ActionsSkipped    int `json:"actions_skipped"`
	Failed            int `json:"failed"`
	RemainingMissing  int `json:"remaining_missing"`
	RemainingGaps     int `json:"remaining_episode_gaps"`
	// Withdrawn counts coordinates this pass refused to register/rebuild because a
	// persisted withdrawal marker covers them. They are decisions, not
	// remainder failures.
	Withdrawn int `json:"withdrawn,omitempty"`

	ScanTruncated bool     `json:"scan_truncated,omitempty"`
	Notes         []string `json:"notes,omitempty"`
	Warnings      []string `json:"warnings,omitempty"`
}

type libraryEpisodeKey struct {
	tmdbID  int64
	season  int
	episode int
}

type librarySeasonKey struct {
	tmdbID int64
	season int
}

// libraryRootGuard is the shared media-root identity (libraryfile.RootGuard).
// It is created once for the command/plan and handed to the materializer, so the
// slow L1 check and the actual publish re-check the same root and directory.
type libraryRootGuard = libraryfile.RootGuard

func newLibraryRootGuard(mediaRoot string) (*libraryRootGuard, error) {
	return libraryfile.NewRootGuard(mediaRoot)
}

// libraryRepairPlanner is one pass over an already-loaded audit. It keeps the
// intermediate maps out of the public report.
type libraryRepairPlanner struct {
	engine       *Engine
	report       *LibraryRepairReport
	mediaRoot    string
	opts         LibraryRepairOptions
	guard        *libraryfile.RootGuard
	checks       []ArtifactCheck
	episodeOK    map[libraryEpisodeKey]bool
	foreignPaths map[string]bool
	registered   map[string]struct{}
	titles       map[int64]*registry.Title
	titleErr     map[int64]error
	planned      map[string]struct{} // register paths already planned
	handled      map[libraryEpisodeKey]bool
	noted        map[string]struct{} // unmanaged notes already reported (path+disk)

	episodeStates map[libraryEpisodeKey]string
	episodeLoaded map[librarySeasonKey]bool
	// withdrawals is the one read-only marker index for this pass.
	withdrawals *withdrawalIndex
}

// ReconcileLibrary audits the registry against the media library and, with
// Apply=true, performs the local repairs described in the file comment. It never
// writes title.state. The returned report is complete even when a guard refuses the
// apply or the root changed (the caller can print the plan and the refusal together).
func (e *Engine) ReconcileLibrary(ctx context.Context, opts LibraryRepairOptions) (*LibraryRepairReport, error) {
	mediaRoot, err := cleanReconcileRoot(opts.MediaRoot, "--media-root")
	if err != nil {
		return nil, fmt.Errorf("library reconcile: %w", err)
	}
	guard := opts.RootGuard
	if guard == nil {
		guard, err = libraryfile.NewRootGuard(mediaRoot)
		if err != nil {
			return nil, fmt.Errorf("library reconcile: %w (refusing to reconcile a whole library against a missing/replaced mount)", err)
		}
	} else {
		if filepath.Clean(guard.Lexical()) != mediaRoot {
			return nil, fmt.Errorf("library reconcile: root guard is for %q but media_root is %q", guard.Lexical(), mediaRoot)
		}
		if err := guard.Check(); err != nil {
			return nil, fmt.Errorf("library reconcile: %w", err)
		}
	}
	report := &LibraryRepairReport{
		TMDBID:    opts.TMDBID,
		MediaRoot: mediaRoot,
		ServeURL:  strings.TrimSpace(opts.ServeURL),
		DryRun:    !opts.Apply,
		Rebuild:   opts.Rebuild,
	}
	if e == nil || e.store == nil {
		return nil, ErrNoStore
	}
	lister, ok := e.store.(artifactLister)
	if !ok {
		return nil, fmt.Errorf("library reconcile: store cannot list artifacts: %w", ErrNoArtifactStore)
	}
	auditor, ok := e.store.(libraryAuditor)
	if !ok {
		return nil, fmt.Errorf("library reconcile: store cannot audit artifact/episode consistency: %w", ErrNoStore)
	}

	artifacts, err := lister.ListArtifacts(ctx, 0)
	if err != nil {
		return nil, fmt.Errorf("library reconcile: %w", err)
	}
	artifactAudits, err := auditor.AuditArtifacts(ctx, 0)
	if err != nil {
		return nil, fmt.Errorf("library reconcile: %w", err)
	}
	episodeAudits, err := auditor.AuditEpisodes(ctx, 0)
	if err != nil {
		return nil, fmt.Errorf("library reconcile: %w", err)
	}
	if strings.TrimSpace(opts.StoredRoot) != "" {
		storedRoot, rootErr := cleanReconcileRoot(opts.StoredRoot, "--stored-root")
		if rootErr != nil {
			return nil, fmt.Errorf("library reconcile: %w", rootErr)
		}
		report.StoredRoot = storedRoot
	}

	withdrawals, withdrawErr := e.loadWithdrawals(ctx, opts.TMDBID)
	if withdrawErr != nil {
		return nil, fmt.Errorf("library reconcile: %w", withdrawErr)
	}

	planner := &libraryRepairPlanner{
		engine:       e,
		withdrawals:  withdrawals,
		report:       report,
		mediaRoot:    mediaRoot,
		opts:         opts,
		guard:        guard,
		episodeOK:    make(map[libraryEpisodeKey]bool),
		foreignPaths: make(map[string]bool),
		registered:   make(map[string]struct{}, len(artifacts)),
		titles:       make(map[int64]*registry.Title),
		titleErr:     make(map[int64]error),
		planned:      make(map[string]struct{}),
		handled:      make(map[libraryEpisodeKey]bool),
		noted:        make(map[string]struct{}),

		episodeStates: make(map[libraryEpisodeKey]string),
		episodeLoaded: make(map[librarySeasonKey]bool),
	}

	var missing, mismatch int
	planner.checks = make([]ArtifactCheck, 0, len(artifacts))
	for _, artifact := range artifacts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		check := checkArtifactOnDisk(artifact, mediaRoot, guard.Real(), report.StoredRoot)
		localPath := planner.localPath(check.Resolved)
		for _, candidate := range []string{localPath, check.Resolved, cleanPathString(check.Path)} {
			if candidate != "" {
				planner.registered[candidate] = struct{}{}
			}
		}
		switch check.Verdict {
		case ArtifactVerdictMissing:
			missing++
		case ArtifactVerdictMismatch:
			mismatch++
		}
		if !opts.includes(derefInt64(artifact.TMDBID)) {
			if check.Resolved != "" {
				planner.foreignPaths[localPath] = true
			}
			continue
		}
		planner.checks = append(planner.checks, check)
		switch check.Verdict {
		case ArtifactVerdictOK:
			report.OK++
		case ArtifactVerdictMissing:
			report.Missing++
		case ArtifactVerdictMismatch:
			report.Mismatch++
		}
		if key, ok := checkEpisodeKey(check); ok && check.Verdict == ArtifactVerdictOK {
			planner.episodeOK[key] = true
		}
	}
	report.Checked = len(planner.checks)
	// The registry-side audit is reused as evidence, not re-implemented: these
	// are the same numbers `rk library check` prints. They are reported so the
	// operator can see how many disagreements the episode-level plan addresses.
	for _, gap := range artifactAudits {
		if opts.includes(derefInt64(gap.Artifact.TMDBID)) {
			report.ArtifactAuditGaps++
		}
	}
	globalGaps := len(episodeAudits)
	scoped := episodeAudits[:0]
	for _, gap := range episodeAudits {
		if opts.includes(gap.TMDBID) {
			scoped = append(scoped, gap)
		}
	}
	report.EpisodeAuditGaps = len(scoped)

	// Mount / root guard. The old checked>=3 threshold missed the dangerous
	// small cases: one or two rows on an unmounted root look exactly like a
	// two-file library, and a registry whose artifact table is empty but whose
	// episodes claim files is the other half of the same accident.
	if guardReason := libraryRootGuardReason(mediaRoot, len(artifacts), missing, mismatch, globalGaps); guardReason != "" {
		report.EmptyRootSuspected = true
		report.EmptyRootGuard = guardReason
		switch {
		case opts.Apply && !opts.Force:
			report.Warnings = append(report.Warnings, "--apply refused: "+report.EmptyRootGuard)
			planner.plan(ctx, scoped)
			return report, fmt.Errorf("%w: %s", ErrSuspiciousEmptyMediaRoot, report.EmptyRootGuard)
		case opts.Force:
			report.Forced = true
			report.Warnings = append(report.Warnings,
				report.EmptyRootGuard+" (--force still requires confirming each missing episode)")
		default:
			report.Warnings = append(report.Warnings,
				report.EmptyRootGuard+" (dry run, no writes. --apply requires --force for this data)")
		}
	}

	planner.plan(ctx, scoped)

	if !opts.Apply {
		report.Notes = append(report.Notes,
			"Dry run only, no writes or external requests. Use --apply to repair registrations and episode status, add --rebuild to recreate strm files")
		return report, nil
	}

	// The plan was made against one mount. If the root was replaced while the
	// preview ran (a remount, a directory swap), no planned action is safe.
	if err := guard.Check(); err != nil {
		planner.abortAll(err)
		return report, err
	}
	planner.apply(ctx)
	planner.recount(ctx, lister, auditor, guard.Real())
	return report, nil
}

// libraryRootGuardReason returns a non-empty operator-facing refusal when the
// registry/disk picture looks like a missing mount rather than a partly broken
// library. It deliberately does not depend on a row count.
func libraryRootGuardReason(mediaRoot string, checked, missing, mismatch, gaps int) string {
	if checked > 0 && missing+mismatch == checked {
		return fmt.Sprintf("media_root %q: checked=%d, no registered files found (missing=%d mismatch=%d). "+
			"media_root may be empty, unmounted or misconfigured via --media-root or --stored-root. --apply removes missing registrations in scope and resets episode status. "+
			"verify the mount and root before using --force",
			mediaRoot, checked, missing, mismatch)
	}
	if checked == 0 && gaps > 0 && rootHasNoRegularFiles(mediaRoot) {
		return fmt.Sprintf("no artifacts registered but %d episodes marked materialized and media_root %q is empty. "+
			"mount or directory may be empty. --apply marks affected episodes missing. Verify the mount before using --force",
			gaps, mediaRoot)
	}
	return ""
}

// Walk the configured root even when it is a mount alias. Entries below it
// retain their configured paths and directory symlinks are not traversed.
func walkMediaRoot(mediaRoot string, visit fs.WalkDirFunc) error {
	return fs.WalkDir(os.DirFS(mediaRoot), ".", func(rel string, entry fs.DirEntry, err error) error {
		return visit(filepath.Join(mediaRoot, filepath.FromSlash(rel)), entry, err)
	})
}

// rootHasNoRegularFiles walks the media root (skipping hidden directories such
// as the registry's own .rk) and stops at the first regular file.
func rootHasNoRegularFiles(mediaRoot string) bool {
	sawFile := false
	_ = walkMediaRoot(mediaRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			if path != mediaRoot && strings.HasPrefix(entry.Name(), ".") {
				return fs.SkipDir
			}
			return nil
		}
		sawFile = true
		return fs.SkipAll
	})
	return !sawFile
}

// abortAll marks every unapplied action as not executed. It is used when the
// media root identity changed: executing any of them against the new directory
// would be a guess.
func (p *libraryRepairPlanner) abortAll(cause error) {
	p.report.RootAborted = true
	reason := "skipped: " + cause.Error()
	p.report.Warnings = append(p.report.Warnings, reason)
	for i := range p.report.Actions {
		action := &p.report.Actions[i]
		if action.Action == LibraryActionSkip || action.Applied {
			continue
		}
		action.Detail = reason
		p.report.Failed++
	}
}

// plan fills Actions / Unmanaged / Titles. It is pure: no writes, no stat of an
// escaping path (checkArtifactOnDisk already refused those).
func (p *libraryRepairPlanner) plan(ctx context.Context, episodeAudits []store.EpisodeAudit) {
	for _, check := range p.checks {
		if err := ctx.Err(); err != nil {
			return
		}
		switch check.Verdict {
		case ArtifactVerdictMismatch:
			p.report.Actions = append(p.report.Actions, LibraryRepairAction{
				Action:     LibraryActionSkip,
				TMDBID:     derefInt64(check.TMDBID),
				Season:     derefInt(check.Season),
				Episode:    derefInt(check.Episode),
				ArtifactID: check.ArtifactID,
				Path:       check.Path,
				Kind:       check.Kind,
				Disk:       "mismatch",
				Reason:     "path outside root or unresolved (" + check.Reason + "), skipped stat and left registration and file unchanged",
			})
		case ArtifactVerdictMissing:
			p.planMissingArtifact(ctx, check)
		}
	}
	for _, gap := range episodeAudits {
		if err := ctx.Err(); err != nil {
			return
		}
		p.planEpisodeGap(gap)
	}
	p.planUnregisteredScan()
	p.planTitleNotes()
}

// planMissingArtifact turns one confirmed-missing artifact row into the repair plan.
// The row is dropped (a registration of a nonexistent file is the error being
// corrected) unless a rebuild of that episode is planned or fails; the episode mark
// is corrected only when the same episode has no other valid artifact.
func (p *libraryRepairPlanner) planMissingArtifact(ctx context.Context, check ArtifactCheck) {
	key, ok := checkEpisodeKey(check)
	if !ok {
		p.report.Actions = append(p.report.Actions, LibraryRepairAction{
			Action:     LibraryActionSkip,
			TMDBID:     derefInt64(check.TMDBID),
			ArtifactID: check.ArtifactID,
			Path:       check.Path,
			Kind:       check.Kind,
			Disk:       string(libraryfile.KindMissing),
			Reason:     "registration lacks season and episode (movie or title file), episode repair does not apply. Use rk doctor --apply for title-level Stale checks",
		})
		return
	}
	if check.TMDBID == nil || *check.TMDBID == 0 {
		p.report.Actions = append(p.report.Actions, LibraryRepairAction{
			Action:     LibraryActionSkip,
			TMDBID:     0,
			ArtifactID: check.ArtifactID,
			Path:       check.Path,
			Kind:       check.Kind,
			Disk:       string(libraryfile.KindMissing),
			Reason:     "registration lacks tmdb_id, ownership unknown. Kept row and file",
		})
		return
	}
	if p.withdrawals.blocks(key.tmdbID, key.season, key.episode) {
		p.report.Withdrawn++
		p.report.Actions = append(p.report.Actions, LibraryRepairAction{
			Action:     LibraryActionSkip,
			TMDBID:     key.tmdbID,
			Season:     key.season,
			Episode:    key.episode,
			ArtifactID: check.ArtifactID,
			Path:       missingActionPath(check),
			Kind:       check.Kind,
			Disk:       string(libraryfile.KindMissing),
			Reason: "withdrawn, absence expected. Skipping reset and rebuild. " +
				"use rk library withdraw --apply to clear stale registrations or rk library restore --apply to restore",
		})
		return
	}
	if title, titleErr := p.title(key.tmdbID); titleErr == nil && title.State == registry.StatePruned {
		p.report.Actions = append(p.report.Actions, LibraryRepairAction{
			Action:     LibraryActionSkip,
			TMDBID:     key.tmdbID,
			Season:     key.season,
			Episode:    key.episode,
			ArtifactID: check.ArtifactID,
			Path:       missingActionPath(check),
			Kind:       check.Kind,
			Disk:       string(libraryfile.KindMissing),
			Reason:     "Pruned title is terminal, leaving registration and episode unchanged for later cleanup",
		})
		return
	}

	if repairKeepsLocalEvidence(check.Kind) {
		protected, err := saveIntentProtects(ctx, p.engine.store, key.tmdbID, key.season, key.episode)
		if check.downloadOwned || protected || err != nil {
			detail := "keep missing local file registration for download repair"
			if err != nil {
				detail += ": " + err.Error()
			}
			p.report.Actions = append(p.report.Actions, LibraryRepairAction{
				Action: LibraryActionSkip, TMDBID: key.tmdbID, Season: key.season, Episode: key.episode,
				ArtifactID: check.ArtifactID, Path: missingActionPath(check), Kind: check.Kind,
				Disk: string(libraryfile.KindMissing), Reason: detail,
			})
			return
		}
	}

	reason := "file confirmed absent, remove only its registration"
	if p.episodeOK[key] {
		reason += ". Another valid artifact remains, keeping episode status"
	}
	p.report.Actions = append(p.report.Actions, LibraryRepairAction{
		Action:       LibraryActionDropMissing,
		TMDBID:       key.tmdbID,
		Season:       key.season,
		Episode:      key.episode,
		ArtifactID:   check.ArtifactID,
		Path:         missingActionPath(check),
		RegistryPath: check.Path,
		Kind:         check.Kind,
		Disk:         string(libraryfile.KindMissing),
		Reason:       reason,
	})

	episodeState, stateErr := p.episodeState(ctx, key)
	if stateErr != nil {
		p.report.Actions = append(p.report.Actions, LibraryRepairAction{
			Action:     LibraryActionSkip,
			TMDBID:     key.tmdbID,
			Season:     key.season,
			Episode:    key.episode,
			ArtifactID: check.ArtifactID,
			Path:       missingActionPath(check),
			Kind:       check.Kind,
			Disk:       string(libraryfile.KindMissing),
			Reason:     "cannot read episode state to check whether a reset is needed: " + stateErr.Error(),
		})
		return
	}
	if p.episodeOK[key] {
		return
	}
	if p.handled[key] {
		p.report.Actions = append(p.report.Actions, LibraryRepairAction{
			Action:       LibraryActionSkip,
			TMDBID:       key.tmdbID,
			Season:       key.season,
			Episode:      key.episode,
			ArtifactID:   check.ArtifactID,
			Path:         missingActionPath(check),
			Kind:         check.Kind,
			Disk:         string(libraryfile.KindMissing),
			EpisodeState: episodeState,
			Reason:       "episode already handled in this run, remove only this registration",
		})
		return
	}
	p.handled[key] = true

	switch {
	case episodeState == "":
		p.report.Actions = append(p.report.Actions, LibraryRepairAction{
			Action:     LibraryActionSkip,
			TMDBID:     key.tmdbID,
			Season:     key.season,
			Episode:    key.episode,
			ArtifactID: check.ArtifactID,
			Path:       missingActionPath(check),
			Kind:       check.Kind,
			Disk:       string(libraryfile.KindMissing),
			Reason:     "no episode row, remove registration only",
		})
	case episodeState != store.EpisodeStateMaterialized:
		p.report.Actions = append(p.report.Actions, LibraryRepairAction{
			Action:       LibraryActionSkip,
			TMDBID:       key.tmdbID,
			Season:       key.season,
			Episode:      key.episode,
			ArtifactID:   check.ArtifactID,
			Path:         missingActionPath(check),
			Kind:         check.Kind,
			Disk:         string(libraryfile.KindMissing),
			EpisodeState: episodeState,
			Reason:       fmt.Sprintf("episode.state=%s is not materialized, no reset needed", episodeState),
		})
	default:
		p.report.Actions = append(p.report.Actions, LibraryRepairAction{
			Action:       LibraryActionResetEpisode,
			TMDBID:       key.tmdbID,
			Season:       key.season,
			Episode:      key.episode,
			ArtifactID:   check.ArtifactID,
			Path:         missingActionPath(check),
			Kind:         check.Kind,
			Disk:         string(libraryfile.KindMissing),
			EpisodeState: episodeState,
			Reason: "materialized episode has no file or other valid artifact. Reset to missing. " +
				"watch progress, favorites and sources stay unchanged",
		})
	}
	// The materializer writes the canonical path for the episode, not whatever
	// old path a missing row happened to store. Pre-check and write must agree, or
	// an occupied canonical path would only be discovered mid-materialization.
	buildPath := missingActionPath(check)
	if title, titleErr := p.title(key.tmdbID); titleErr == nil {
		if expected, expectedErr := libraryfile.ExpectedStrmPath(p.mediaRoot, title, key.season, key.episode); expectedErr == nil {
			buildPath = expected
		}
	}
	p.planRebuild(check.Kind, key, buildPath)
}

// planEpisodeGap handles the 2026-10-28 shape: episode.state says materialized
// while the artifact table has no row for it. Either the file is really there
// (register it) or it is gone (correct the mark / rebuild).
func (p *libraryRepairPlanner) planEpisodeGap(gap store.EpisodeAudit) {
	if gap.Reason == "title_missing" {
		p.noteUnmanaged(LibraryFileNote{
			Disk:   "registry",
			TMDBID: gap.TMDBID,
			Season: gap.Season, Episode: gap.Episode,
			Reason: "episode references an unknown title, ownership uncertain. No changes",
		})
		return
	}
	key := libraryEpisodeKey{tmdbID: gap.TMDBID, season: gap.Season, episode: gap.Episode}
	if p.withdrawals.blocks(key.tmdbID, key.season, key.episode) {
		// AuditEpisodes excludes withdrawn coordinates; this is a race/defense path
		// (a marker written between the audit and planning).
		p.report.Withdrawn++
		p.report.Actions = append(p.report.Actions, LibraryRepairAction{
			Action:  LibraryActionSkip,
			TMDBID:  key.tmdbID,
			Season:  key.season,
			Episode: key.episode,
			Disk:    "registry",
			Reason:  "withdrawn, skipping registration, reset and rebuild. Use rk library restore --apply to restore",
		})
		return
	}
	title, err := p.title(key.tmdbID)
	if err == nil && title.State == registry.StatePruned {
		p.report.Actions = append(p.report.Actions, LibraryRepairAction{
			Action:  LibraryActionSkip,
			TMDBID:  key.tmdbID,
			Season:  key.season,
			Episode: key.episode,
			Disk:    "registry",
			Reason:  "Pruned title is terminal, leaving episode status unchanged",
		})
		return
	}
	if err != nil {
		p.report.Actions = append(p.report.Actions, LibraryRepairAction{
			Action:  LibraryActionSkip,
			TMDBID:  key.tmdbID,
			Season:  key.season,
			Episode: key.episode,
			Disk:    "registry",
			Reason:  "cannot read title: " + err.Error(),
		})
		return
	}
	expected, pathErr := libraryfile.ExpectedStrmPath(p.mediaRoot, title, key.season, key.episode)
	if pathErr != nil {
		p.report.Actions = append(p.report.Actions, LibraryRepairAction{
			Action:       LibraryActionSkip,
			TMDBID:       key.tmdbID,
			Season:       key.season,
			Episode:      key.episode,
			EpisodeState: gap.State,
			Disk:         "registry",
			Reason:       "cannot derive expected path from trusted title IDs: " + pathErr.Error(),
		})
		return
	}
	if p.foreignPath(expected, key) {
		return
	}
	inspection := libraryfile.Inspect(p.mediaRoot, expected)
	p.planRegistrationCandidate(inspection, key, title,
		"episode marked materialized without an artifact row")
}

// planUnregisteredScan reports .strm files in the library that no artifact row
// knows about, and registers the ones whose content proves ownership.
func (p *libraryRepairPlanner) planUnregisteredScan() {
	paths, truncated, err := scanUnregisteredStrm(p.mediaRoot, p.registered)
	if err != nil {
		p.report.Warnings = append(p.report.Warnings, "cannot scan for unregistered library files: "+err.Error())
		return
	}
	p.report.ScanTruncated = truncated
	if truncated {
		p.report.Warnings = append(p.report.Warnings,
			fmt.Sprintf("library exceeds scan limit %d, unregistered file list truncated. Rerun or narrow the scope", libraryScanLimit))
	}
	for _, path := range paths {
		inspection := libraryfile.Inspect(p.mediaRoot, path)
		if !p.opts.includes(inspection.Ownership.TMDBID) {
			continue
		}
		switch inspection.Kind {
		case libraryfile.KindManagedStrm:
			ownership := inspection.Ownership
			title, titleErr := p.title(ownership.TMDBID)
			if titleErr != nil {
				p.noteUnmanaged(LibraryFileNote{
					Path: path, Disk: string(inspection.Kind),
					TMDBID: ownership.TMDBID, Season: ownership.Season, Episode: ownership.Episode,
					Reason: "strm tmdb_id absent from registry, ownership unknown. Skipped registration",
				})
				continue
			}
			key := libraryEpisodeKey{tmdbID: ownership.TMDBID, season: ownership.Season, episode: ownership.Episode}
			expected, pathErr := libraryfile.ExpectedStrmPath(p.mediaRoot, title, key.season, key.episode)
			if pathErr == nil && filepath.Clean(expected) != filepath.Clean(path) {
				p.noteUnmanaged(LibraryFileNote{
					Path: path, Disk: string(inspection.Kind),
					TMDBID: key.tmdbID, Season: key.season, Episode: key.episode,
					Reason:   "expected strm path " + expected + " differs from actual path, ownership unconfirmed. Skipped registration",
					Referred: expected,
				})
				continue
			}
			if pathErr != nil {
				p.noteUnmanaged(LibraryFileNote{
					Path: path, Disk: string(inspection.Kind),
					TMDBID: key.tmdbID, Season: key.season, Episode: key.episode,
					Reason: "cannot derive trusted strm path: " + pathErr.Error(),
				})
				continue
			}
			if p.withdrawals.blocks(key.tmdbID, key.season, key.episode) {
				p.report.Withdrawn++
				p.noteUnmanaged(LibraryFileNote{
					Path: path, Disk: string(inspection.Kind),
					TMDBID: key.tmdbID, Season: key.season, Episode: key.episode,
					Reason: "withdrawn, skipping registration and rewrite. Use rk library restore --apply before reconciling",
				})
				continue
			}
			p.planRegister(key, title, inspection,
				"unregistered rk strm matches trusted path")
		case libraryfile.KindForeign, libraryfile.KindNotRegular, libraryfile.KindDanglingLink:
			p.noteUnmanaged(LibraryFileNote{
				Path:   path,
				Disk:   string(inspection.Kind),
				Reason: "external file (" + inspection.Reason + ") is not an rk strm, left unregistered and unchanged",
			})
		case libraryfile.KindOutsideRoot, libraryfile.KindUnreadable:
			p.noteUnmanaged(LibraryFileNote{
				Path:   path,
				Disk:   string(inspection.Kind),
				Reason: inspection.Reason,
			})
		}
	}
}

// planRegistrationCandidate decides what to do with the expected path of an
// episode that has no artifact row.
func (p *libraryRepairPlanner) planRegistrationCandidate(inspection libraryfile.Inspection, key libraryEpisodeKey, title *registry.Title, basis string) {
	if p.withdrawals.blocks(key.tmdbID, key.season, key.episode) {
		p.report.Withdrawn++
		p.report.Actions = append(p.report.Actions, LibraryRepairAction{
			Action:  LibraryActionSkip,
			TMDBID:  key.tmdbID,
			Season:  key.season,
			Episode: key.episode,
			Path:    inspection.Path,
			Disk:    string(inspection.Kind),
			Reason:  "withdrawn, skipping registration and rebuild. Use rk library restore --apply to restore",
		})
		return
	}
	switch inspection.Kind {
	case libraryfile.KindMissing:
		p.report.Actions = append(p.report.Actions, LibraryRepairAction{
			Action:       LibraryActionResetEpisode,
			TMDBID:       key.tmdbID,
			Season:       key.season,
			Episode:      key.episode,
			Path:         inspection.Path,
			Disk:         string(inspection.Kind),
			EpisodeState: store.EpisodeStateMaterialized,
			Reason:       basis + ", expected file also absent. Reset materialized → missing",
		})
		p.planRebuild("strm", key, inspection.Path)
	case libraryfile.KindManagedStrm:
		if !inspection.Ownership.MatchesCoordinates(key.tmdbID, key.season, key.episode) {
			p.noteUnmanaged(LibraryFileNote{
				Path: inspection.Path, Disk: string(inspection.Kind),
				TMDBID: key.tmdbID, Season: key.season, Episode: key.episode,
				Reason: "rk strm IDs differ from trusted episode, ownership unconfirmed. Skipped registration",
			})
			return
		}
		p.planRegister(key, title, inspection, basis+". File IDs match the trusted path")
	case libraryfile.KindForeign, libraryfile.KindNotRegular, libraryfile.KindDanglingLink:
		p.noteUnmanaged(LibraryFileNote{
			Path: inspection.Path, Disk: string(inspection.Kind),
			TMDBID: key.tmdbID, Season: key.season, Episode: key.episode,
			Reason: "expected path contains an existing non-rk file (" + inspection.Reason + "), skipping registration, overwrite and deletion",
		})
	case libraryfile.KindOutsideRoot, libraryfile.KindUnreadable:
		p.report.Actions = append(p.report.Actions, LibraryRepairAction{
			Action:       LibraryActionSkip,
			TMDBID:       key.tmdbID,
			Season:       key.season,
			Episode:      key.episode,
			Path:         inspection.Path,
			Disk:         string(inspection.Kind),
			EpisodeState: store.EpisodeStateMaterialized,
			Reason:       "cannot verify expected path (" + inspection.Reason + "), unchanged",
		})
	}
}

// noteUnmanaged records a file or registry row the command deliberately left
// alone. The episode-audit path and the unregistered-file scan can see the same
// path, so notes are deduped by path+disk fact instead of being printed twice.
func (p *libraryRepairPlanner) noteUnmanaged(note LibraryFileNote) {
	if note.Path != "" {
		pathKey := note.Path + "|" + note.Disk
		if _, duplicate := p.noted[pathKey]; duplicate {
			return
		}
		p.noted[pathKey] = struct{}{}
	}
	p.report.Unmanaged = append(p.report.Unmanaged, note)
}

func (p *libraryRepairPlanner) planRegister(key libraryEpisodeKey, title *registry.Title, inspection libraryfile.Inspection, reason string) {
	cleaned := filepath.Clean(inspection.Path)
	if _, duplicate := p.planned[cleaned]; duplicate {
		return
	}
	p.planned[cleaned] = struct{}{}
	p.report.Actions = append(p.report.Actions, LibraryRepairAction{
		Action:  LibraryActionRegisterFile,
		TMDBID:  key.tmdbID,
		Season:  key.season,
		Episode: key.episode,
		Path:    cleaned,
		Kind:    "strm",
		Disk:    string(inspection.Kind),
		Reason:  reason,
	})
	_ = title // kept for symmetry with the other planners; the path is the proof.
}

func (p *libraryRepairPlanner) localPath(path string) string {
	if rel := relativeKey(p.guard.Real(), path); rel != "" {
		return filepath.Join(p.mediaRoot, rel)
	}
	return path
}

func (p *libraryRepairPlanner) foreignPath(path string, key libraryEpisodeKey) bool {
	if !p.foreignPaths[path] {
		return false
	}
	p.report.Actions = append(p.report.Actions, LibraryRepairAction{
		Action: LibraryActionSkip, TMDBID: key.tmdbID, Season: key.season, Episode: key.episode, Path: path, Reason: "path registered to another title, skipping write",
	})
	return true
}

// planRebuild adds the rebuild step for a missing cms strm. The decision that
// the materializer/source finder are wired belongs to apply time: a preview with
// --rebuild shows the exact episode list without assembling or calling them.
func (p *libraryRepairPlanner) planRebuild(kind string, key libraryEpisodeKey, path string) {
	if !p.opts.Rebuild || p.foreignPath(path, key) {
		return
	}
	if !strings.EqualFold(strings.TrimSpace(kind), "strm") {
		reason := "kind=" + kind + ": rebuild supports CMS strm only. Download mp4 files separately"
		if strings.TrimSpace(kind) == "" {
			reason = "empty artifact.kind, cannot confirm strm. Skipping rebuild but checking registration"
		}
		p.report.Actions = append(p.report.Actions, LibraryRepairAction{
			Action:  LibraryActionSkip,
			TMDBID:  key.tmdbID,
			Season:  key.season,
			Episode: key.episode,
			Path:    path,
			Kind:    kind,
			Disk:    string(libraryfile.KindMissing),
			Reason:  reason,
		})
		return
	}
	p.report.RebuildTargets++
	p.report.Actions = append(p.report.Actions, LibraryRepairAction{
		Action:  LibraryActionRebuildStrm,
		TMDBID:  key.tmdbID,
		Season:  key.season,
		Episode: key.episode,
		Path:    path,
		Kind:    "strm",
		Disk:    string(libraryfile.KindMissing),
		Reason:  "missing in preview. --apply refreshes sources and rebuilds only this episode",
	})
}

// planTitleNotes reports where the repair stops. title.state is never written
// here: the title machine has no Stale→Available edge, so a title already moved
// to Stale by an earlier doctor run stays Stale even after its files are fixed.
func (p *libraryRepairPlanner) planTitleNotes() {
	affected := make(map[int64]struct{})
	for _, action := range p.report.Actions {
		if action.TMDBID != 0 && action.Action != LibraryActionSkip {
			affected[action.TMDBID] = struct{}{}
		}
	}
	ids := make([]int64, 0, len(affected))
	for id := range affected {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		title, err := p.title(id)
		if err != nil {
			continue
		}
		note := LibraryTitleNote{
			TMDBID: id,
			Name:   libraryfile.DisplayName(title),
			State:  title.State.String(),
		}
		switch title.State {
		case registry.StateStale:
			note.Note = "title is Stale and cannot transition back to Available. " +
				"repair covers files, registrations and episodes only. Title remains Stale until the state machine supports reversal"
		case registry.StatePruned:
			note.Note = "Pruned title is terminal, skipping repair and rebuild"
		default:
			note.Note = "title.state stays unchanged. Use rk doctor --apply for Available to Stale transitions. " +
				"episode repair leaves title state unchanged"
		}
		p.report.Titles = append(p.report.Titles, note)
	}
}

// apply executes the plan in an order a crash can always re-converge from:
// registrations first, then the previewed rebuilds, and only afterwards the removal/reset
// of coordinates whose rebuild did not succeed — keeping those until the rebuild proves
// itself is what preserves retry evidence across an interrupted run.
func (p *libraryRepairPlanner) apply(ctx context.Context) {
	deleter, _ := p.engine.store.(artifactDeleter)
	corrector, _ := p.engine.store.(episodeStateCorrector)

	p.applyRegistrations(ctx)
	keepEvidence := p.applyRebuilds(ctx)
	p.applyDrops(ctx, deleter, keepEvidence)
	p.applyResets(ctx, corrector, keepEvidence)
}

func (p *libraryRepairPlanner) applyRegistrations(ctx context.Context) {
	for i := range p.report.Actions {
		action := &p.report.Actions[i]
		if action.Action != LibraryActionRegisterFile || action.Applied {
			continue
		}
		if err := ctx.Err(); err != nil {
			return
		}
		p.applyRegister(ctx, action)
	}
}

func (p *libraryRepairPlanner) applyRegister(ctx context.Context, action *LibraryRepairAction) {
	if err := p.requireRoot(); err != nil {
		p.failAction(action, err.Error())
		return
	}
	inspection := libraryfile.Inspect(p.mediaRoot, action.Path)
	if inspection.Kind != libraryfile.KindManagedStrm {
		p.skipAction(action, "file changed after preview (now "+string(inspection.Kind)+
			"), skipped registration. Rerun reconciliation")
		return
	}
	if inspection.Ownership.Shape != libraryfile.ShapeStable ||
		!inspection.Ownership.MatchesCoordinates(action.TMDBID, action.Season, action.Episode) {
		p.skipAction(action, "file IDs changed after preview, skipping registration. Rerun reconciliation")
		return
	}
	info, err := os.Stat(action.Path)
	if err != nil {
		p.skipAction(action, "stat before registration failed: "+err.Error())
		return
	}
	writtenAt := info.ModTime().Unix()
	if writtenAt <= 0 {
		writtenAt = p.engine.now().Unix()
	}
	tmdbID, season, episode := action.TMDBID, action.Season, action.Episode
	path := action.Path
	if p.opts.TMDBID != 0 {
		other, owner, err := p.pathOwnedByOtherCoordinates(ctx, path, libraryEpisodeKey{tmdbID, season, episode})
		if err != nil {
			p.failAction(action, "cannot check path before registration: "+err.Error())
			return
		}
		if other {
			p.failAction(action, "path registered with different IDs: "+owner)
			return
		}
	}
	kind := "strm"
	// verified_at stays NULL: this command did not prove the address plays, and
	// a later `rk artifact verify` is what may claim that. scanned stays NULL
	// (unknown) for the same reason.
	artifact := registry.Artifact{
		TMDBID:    &tmdbID,
		Season:    &season,
		Episode:   &episode,
		Path:      &path,
		Kind:      &kind,
		WrittenAt: &writtenAt,
	}
	duplicate, err := p.engine.registerMaterialized(ctx, &artifact)
	if err != nil {
		if errors.Is(err, store.ErrArtifactConflict) {
			p.failAction(action, "artifact.path registered with different IDs or kind, no overwrite")
			return
		}
		if errors.Is(err, store.ErrMaterializedState) {
			p.failAction(action, "episode update failed, rolled back registration")
			return
		}
		if errors.Is(err, store.ErrWithdrawn) {
			// A marker landed between planning and this INSERT. The file is someone
			// else's (the registration was refused, so rk did not write it); leave it
			// and report the decision instead of failing the pass.
			p.report.Withdrawn++
			p.skipAction(action, "withdrawn before registration, kept file unregistered for withdrawal preview")
			return
		}
		p.failAction(action, "cannot register file: "+err.Error())
		return
	}
	action.Applied = true
	if duplicate {
		p.report.Duplicates++
		action.Detail = "matching path, IDs and kind already registered, checked episode status without inserting a row"
		return
	}
	p.report.Registered++
	action.Detail = "registered strm artifact and synced existing episode state, verified_at and scanned remain NULL"
}

func (p *libraryRepairPlanner) applyDrops(ctx context.Context, deleter artifactDeleter, keepEvidence map[libraryEpisodeKey]string) {
	for i := range p.report.Actions {
		action := &p.report.Actions[i]
		if action.Action != LibraryActionDropMissing || action.Applied {
			continue
		}
		if err := ctx.Err(); err != nil {
			return
		}
		if reason := keepEvidence[libraryEpisodeKey{action.TMDBID, action.Season, action.Episode}]; reason != "" {
			p.skipAction(action, reason)
			continue
		}
		if deleter == nil {
			p.skipAction(action, "store cannot remove registrations (DeleteArtifactChecked missing)")
			continue
		}
		p.applyDrop(ctx, action, deleter)
	}
}

func repairKeepsLocalEvidence(kind string) bool {
	kind = strings.ToLower(strings.TrimSpace(kind))
	return kind != "" && kind != "strm"
}

func (p *libraryRepairPlanner) applyDrop(ctx context.Context, action *LibraryRepairAction, deleter artifactDeleter) {
	if err := p.requireRoot(); err != nil {
		p.failAction(action, err.Error())
		return
	}
	// Re-check the disk immediately before removing the registration: the file
	// may have come back (a remount, a concurrent materialization, the operator
	// restoring it). A reappeared file must keep its registration.
	inspection := libraryfile.Inspect(p.mediaRoot, action.Path)
	if inspection.Kind != libraryfile.KindMissing {
		p.skipAction(action, "file reappeared after preview (now "+string(inspection.Kind)+
			"), kept registration. Rerun reconciliation")
		return
	}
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
		registryPath := action.RegistryPath
		expected.Path = &registryPath
	}
	if action.Kind != "" {
		kind := action.Kind
		expected.Kind = &kind
	}
	// The DELETE is conditional on the inspected row identity, so a concurrent
	// re-registration of the same id/path with other coordinates is not removed.
	deleteChecked := deleter.DeleteArtifactChecked
	if repairKeepsLocalEvidence(action.Kind) {
		if guard, ok := p.engine.store.(interface {
			DeleteUnprotectedArtifactChecked(context.Context, registry.Artifact) (bool, error)
		}); ok {
			deleteChecked = guard.DeleteUnprotectedArtifactChecked
		}
	}
	removed, err := deleteChecked(ctx, expected)
	if errors.Is(err, store.ErrSaveIntentProtected) {
		p.skipAction(action, "keep missing local file registration for download repair")
		return
	}
	if err != nil {
		p.failAction(action, "cannot remove missing file registration: "+err.Error())
		return
	}
	if !removed {
		p.skipAction(action, "registration removed or IDs or path changed concurrently, nothing deleted. Rerun reconciliation")
		return
	}
	p.report.Dropped++
	action.Applied = true
	action.Detail = "removed missing file registration, left files, paths, source and user_state unchanged"
}

func (p *libraryRepairPlanner) applyResets(ctx context.Context, corrector episodeStateCorrector, keepEvidence map[libraryEpisodeKey]string) {
	for i := range p.report.Actions {
		action := &p.report.Actions[i]
		if action.Action != LibraryActionResetEpisode || action.Applied {
			continue
		}
		if err := ctx.Err(); err != nil {
			return
		}
		if reason := keepEvidence[libraryEpisodeKey{action.TMDBID, action.Season, action.Episode}]; reason != "" {
			p.skipAction(action, reason)
			continue
		}
		if corrector == nil {
			p.skipAction(action, "store cannot reset episode status (ResetEpisodeMaterialized)")
			continue
		}
		p.applyReset(ctx, action, corrector)
	}
}

func (p *libraryRepairPlanner) applyReset(ctx context.Context, action *LibraryRepairAction, corrector episodeStateCorrector) {
	if err := p.requireRoot(); err != nil {
		p.failAction(action, err.Error())
		return
	}
	// Same re-check as applyDrop: a file that came back after the plan must keep the
	// episode completed, even if another path already removed the row. The canonical
	// path is checked too when it differs: a concurrent writer may have put the file
	// back at the name the materializer uses.
	if inspection := libraryfile.Inspect(p.mediaRoot, action.Path); inspection.Kind != libraryfile.KindMissing {
		p.skipAction(action, "expected file appeared after preview (now "+string(inspection.Kind)+
			"), kept episode status. Rerun reconciliation")
		return
	}
	if title, titleErr := p.title(action.TMDBID); titleErr == nil {
		if expected, expectedErr := libraryfile.ExpectedStrmPath(p.mediaRoot, title, action.Season, action.Episode); expectedErr == nil &&
			filepath.Clean(expected) != filepath.Clean(action.Path) {
			if inspection := libraryfile.Inspect(p.mediaRoot, expected); inspection.Kind != libraryfile.KindMissing {
				p.skipAction(action, "canonical episode path appeared after preview ("+string(inspection.Kind)+"), kept episode status. Rerun reconciliation")
				return
			}
		}
	}
	changed, err := corrector.ResetEpisodeMaterialized(ctx, action.TMDBID, action.Season, action.Episode)
	if err != nil {
		p.failAction(action, "cannot reset episode status: "+err.Error())
		return
	}
	if !changed {
		p.skipAction(action, "episode no longer materialized or artifact now registered, unchanged")
		return
	}
	p.report.EpisodesReset++
	action.Applied = true
	action.Detail = "reset episode.state from materialized to missing, kept watch progress, favorites and sources"
}

// applyRebuilds writes exactly the episodes the preview listed, one title at a
// time. It returns the coordinates that must keep their registration / episode
// mark as retry evidence (rebuild failed, or the target is protected).
func (p *libraryRepairPlanner) applyRebuilds(ctx context.Context) map[libraryEpisodeKey]string {
	keep := make(map[libraryEpisodeKey]string)
	if !p.opts.Rebuild {
		return keep
	}
	targetsByTitle := make(map[int64][]*LibraryRepairAction)
	for i := range p.report.Actions {
		action := &p.report.Actions[i]
		if action.Action != LibraryActionRebuildStrm || action.Applied {
			continue
		}
		targetsByTitle[action.TMDBID] = append(targetsByTitle[action.TMDBID], action)
	}
	titleIDs := make([]int64, 0, len(targetsByTitle))
	for id := range targetsByTitle {
		titleIDs = append(titleIDs, id)
	}
	sort.Slice(titleIDs, func(i, j int) bool { return titleIDs[i] < titleIDs[j] })

	for _, id := range titleIDs {
		if err := ctx.Err(); err != nil {
			return keep
		}
		title, err := p.title(id)
		if err != nil {
			for _, action := range targetsByTitle[id] {
				p.failRebuild(keep, action, "cannot read title: "+err.Error())
			}
			continue
		}
		if title.State == registry.StatePruned {
			for _, action := range targetsByTitle[id] {
				p.skipAction(action, "Pruned title is terminal, skipping rebuild")
			}
			continue
		}
		if p.withdrawals.activeFor(id) {
			keptActions := targetsByTitle[id][:0]
			for _, action := range targetsByTitle[id] {
				if p.withdrawals.blocks(id, action.Season, action.Episode) {
					p.report.Withdrawn++
					p.skipAction(action, "withdrawn, skipping rebuild. Use rk library restore --apply to restore")
					continue
				}
				keptActions = append(keptActions, action)
			}
			targetsByTitle[id] = keptActions
			if len(keptActions) == 0 {
				continue
			}
		}
		if p.engine.sources == nil || p.engine.materializer == nil {
			for _, action := range targetsByTitle[id] {
				p.failRebuild(keep, action, "rebuild callbacks unavailable, kept evidence for retry with --apply")
			}
			continue
		}
		if err := p.requireRoot(); err != nil {
			for _, action := range targetsByTitle[id] {
				p.failRebuild(keep, action, err.Error())
			}
			continue
		}

		// Re-verify every previewed coordinate against the current registry and disk before
		// any network request: a concurrently restored file or newly registered row must not
		// be rewritten. The planned row itself may exist — it is the evidence this rebuild
		// was planned from — but a *present* row (file on disk) is a completed episode.
		eligible := make([]*LibraryRepairAction, 0, len(targetsByTitle[id]))
		for _, action := range targetsByTitle[id] {
			key := libraryEpisodeKey{action.TMDBID, action.Season, action.Episode}
			present, uncertain, artifactErr := p.episodeArtifactState(ctx, key)
			if artifactErr != nil {
				p.failRebuild(keep, action, "cannot verify registration before rebuild: "+artifactErr.Error())
				continue
			}
			if present {
				p.skipAction(action, "usable artifact already registered, skipping rebuild")
				continue
			}
			if uncertain != "" {
				p.failRebuild(keep, action, "cannot verify episode registration, refusing rebuild: "+uncertain)
				continue
			}
			if !p.rebuildPathFree(ctx, keep, action, key) {
				continue
			}
			inspection := libraryfile.Inspect(p.mediaRoot, action.Path)
			switch inspection.Kind {
			case libraryfile.KindMissing:
				eligible = append(eligible, action)
			case libraryfile.KindManagedStrm:
				if inspection.Ownership.Shape == libraryfile.ShapeStable &&
					inspection.Ownership.MatchesCoordinates(key.tmdbID, key.season, key.episode) {
					p.skipAction(action, "matching rk strm already at expected path, left intact for registration on next reconciliation")
					continue
				}
				p.failRebuild(keep, action, "expected path contains an rk strm with different IDs: "+inspection.Reason)
			default:
				p.failRebuild(keep, action, "unsafe to write expected path ("+string(inspection.Kind)+"): "+inspection.Reason)
			}
		}
		if len(eligible) == 0 {
			continue
		}

		if err := p.requireRoot(); err != nil {
			for _, action := range eligible {
				p.failRebuild(keep, action, err.Error())
			}
			continue
		}
		// RefreshSourcesManual, not RefreshSources: the repair is a stream repair and must find
		// the cms row even when the automatic rule prefers a landing channel (prefer: [pan]).
		// It does not download — MaterializeEpisodes drops landing rows and runs under the
		// manual-repair decision, so "rules prefer pan" can never turn this into a cloud copy.
		if _, sourceErr := p.engine.RefreshSourcesManual(ctx, title); sourceErr != nil {
			for _, action := range eligible {
				p.failRebuild(keep, action, "source lookup failed, skipped rebuild: "+sourceErr.Error())
			}
			continue
		}

		// The source step wrote rows but does not touch files. Re-check the two
		// facts that made a target eligible; a change since the first check is a
		// concurrent update, not permission to write.
		refs := make([]EpisodeRef, 0, len(eligible))
		final := make([]*LibraryRepairAction, 0, len(eligible))
		for _, action := range eligible {
			key := libraryEpisodeKey{action.TMDBID, action.Season, action.Episode}
			present, uncertain, artifactErr := p.episodeArtifactState(ctx, key)
			if artifactErr != nil {
				p.failRebuild(keep, action, "cannot verify registration before rebuild: "+artifactErr.Error())
				continue
			}
			if present {
				p.skipAction(action, "usable artifact registered during source lookup, skipping rebuild")
				continue
			}
			if uncertain != "" {
				p.failRebuild(keep, action, "cannot verify episode registration after source lookup, refusing rebuild: "+uncertain)
				continue
			}
			if !p.rebuildPathFree(ctx, keep, action, key) {
				continue
			}
			inspection := libraryfile.Inspect(p.mediaRoot, action.Path)
			if inspection.Kind != libraryfile.KindMissing {
				p.skipAction(action, "expected path became occupied during source lookup ("+string(inspection.Kind)+"), no overwrite")
				continue
			}
			refs = append(refs, EpisodeRef{Season: key.season, Episode: key.episode})
			final = append(final, action)
		}
		if len(refs) == 0 {
			continue
		}
		if err := p.requireRoot(); err != nil {
			for _, action := range final {
				p.failRebuild(keep, action, err.Error())
			}
			continue
		}
		outcome, materializeErr := p.engine.MaterializeEpisodes(ctx, title, refs)
		if outcome == nil {
			outcome = &MaterializationOutcome{}
		}
		written := make(map[libraryEpisodeKey]bool, len(outcome.Artifacts))
		for _, artifact := range outcome.Artifacts {
			if artifact.Season == nil || artifact.Episode == nil {
				continue
			}
			written[libraryEpisodeKey{id, *artifact.Season, *artifact.Episode}] = true
		}
		refused := make(map[libraryEpisodeKey]string, len(outcome.Refused))
		for _, refusal := range outcome.Refused {
			refused[libraryEpisodeKey{id, refusal.Episode.Season, refusal.Episode.Episode}] = refusal.Reason
		}
		titleRebuilt := false
		for _, action := range final {
			key := libraryEpisodeKey{action.TMDBID, action.Season, action.Episode}
			if written[key] {
				p.report.RebuiltEpisodes++
				action.Applied = true
				action.Detail = fmt.Sprintf("rebuilt %s and ensured registration, episode remains materialized",
					keyLabel(key))
				titleRebuilt = true
				continue
			}
			reason := "rebuild result did not include this episode"
			if materializeErr != nil {
				reason = "rebuild interrupted before attempting this episode"
				if outcome.Failed == nil || outcome.Failed.Season == key.season && outcome.Failed.Episode == key.episode {
					reason = "rebuild failed: " + materializeErr.Error()
				}
			}
			if refusal := refused[key]; refusal != "" {
				reason = "rebuild refused to protect existing files: " + refusal
			}
			p.failRebuild(keep, action, reason)
		}
		if titleRebuilt {
			p.report.TitlesRebuilt++
		}
	}
	return keep
}

func (p *libraryRepairPlanner) rebuildPathFree(ctx context.Context, keep map[libraryEpisodeKey]string, action *LibraryRepairAction, key libraryEpisodeKey) bool {
	other, owner, conflictErr := p.pathOwnedByOtherCoordinates(ctx, action.Path, key)
	if conflictErr != nil {
		p.failRebuild(keep, action, "cannot verify path registration before rebuild: "+conflictErr.Error())
		return false
	}
	if other {
		p.failRebuild(keep, action, "target path registered with different IDs ("+owner+"), skipping write and overwrite")
		return false
	}
	return true
}

func (p *libraryRepairPlanner) failRebuild(keep map[libraryEpisodeKey]string, action *LibraryRepairAction, detail string) {
	p.failAction(action, detail)
	p.report.RebuildFailed++
	keep[libraryEpisodeKey{action.TMDBID, action.Season, action.Episode}] =
		"rebuild incomplete, kept missing registration and episode status. Rerun --apply --rebuild to retry this episode"
}

// episodeArtifactState asks whether the coordinate already has a *present*
// artifact (a row whose file is on disk), or a row whose disk fact cannot be
// judged. The planned missing row does not count as present: it is the evidence
// the rebuild is based on and is removed after a successful write.
func (p *libraryRepairPlanner) episodeArtifactState(ctx context.Context, key libraryEpisodeKey) (present bool, uncertain string, err error) {
	rows, err := p.artifactsForTitle(ctx, key.tmdbID)
	if err != nil {
		return false, "", err
	}
	for _, row := range rows {
		if row.Season == nil || row.Episode == nil {
			continue
		}
		if *row.Season != key.season || *row.Episode != key.episode {
			continue
		}
		check := checkArtifactOnDisk(row, p.mediaRoot, p.guard.Real(), p.report.StoredRoot)
		switch check.Verdict {
		case ArtifactVerdictOK:
			return true, "", nil
		case ArtifactVerdictMismatch:
			return false, check.Reason, nil
		}
	}
	return false, "", nil
}

// artifactsForTitle reads one title's artifact rows. The aux store is preferred
// when wired, but the primary store is the fallback: a rebuild must not silently
// believe "no rows" just because an embedding caller forgot WithArtifacts.
func (p *libraryRepairPlanner) artifactsForTitle(ctx context.Context, tmdbID int64) ([]registry.Artifact, error) {
	if p.engine.artifacts != nil {
		return p.engine.artifacts.ListArtifactsByTitle(ctx, tmdbID)
	}
	lister, ok := p.engine.store.(artifactLister)
	if !ok {
		return nil, fmt.Errorf("store cannot list artifacts: %w", ErrNoArtifactStore)
	}
	all, err := lister.ListArtifacts(ctx, 0)
	if err != nil {
		return nil, err
	}
	rows := make([]registry.Artifact, 0, 4)
	for _, row := range all {
		if row.TMDBID != nil && *row.TMDBID == tmdbID {
			rows = append(rows, row)
		}
	}
	return rows, nil
}

// pathOwnedByOtherCoordinates reports whether an artifact row already claims the
// target path under different coordinates. Writing there would make the
// materializer's INSERT collide with that row (or, worse, make a file appear for
// an episode it does not belong to).
func (p *libraryRepairPlanner) pathOwnedByOtherCoordinates(ctx context.Context, path string, key libraryEpisodeKey) (bool, string, error) {
	lister, ok := p.engine.store.(artifactPathLister)
	if !ok {
		return false, "", nil
	}
	paths := []string{path}
	if rel := relativeKey(p.mediaRoot, path); rel != "" {
		paths = append(paths, rel)
		for _, root := range []string{p.guard.Real(), p.report.StoredRoot} {
			if root != "" && root != p.mediaRoot {
				paths = append(paths, filepath.Join(root, rel))
			}
		}
	}
	for _, candidate := range paths {
		rows, err := lister.ListArtifactsByPath(ctx, candidate)
		if err != nil {
			return false, "", err
		}
		for _, row := range rows {
			if row.TMDBID != nil && *row.TMDBID == key.tmdbID &&
				row.Season != nil && *row.Season == key.season &&
				row.Episode != nil && *row.Episode == key.episode {
				continue
			}
			return true, describeArtifactCoordinates(row), nil
		}
	}
	return false, "", nil
}

func (p *libraryRepairPlanner) requireRoot() error {
	if err := p.guard.Check(); err != nil {
		return fmt.Errorf("media_root guard: %w", err)
	}
	return nil
}

func (p *libraryRepairPlanner) skipAction(action *LibraryRepairAction, detail string) {
	action.Detail = detail
	p.report.ActionsSkipped++
}

func (p *libraryRepairPlanner) failAction(action *LibraryRepairAction, detail string) {
	action.Detail = detail
	p.report.Failed++
}

// recount recomputes the two library-wide numbers the report can vouch for after
// an apply: artifact rows still missing on disk, and episode rows that still
// claim materialized with no artifact row. They make "run it again" a verifiable
// convergence statement instead of a promise.
func (p *libraryRepairPlanner) recount(ctx context.Context, lister artifactLister, auditor libraryAuditor, realMediaRoot string) {
	artifacts, err := lister.ListArtifacts(ctx, 0)
	if err != nil {
		p.report.Warnings = append(p.report.Warnings, "cannot reread artifacts after apply: "+err.Error())
		return
	}
	for _, artifact := range artifacts {
		if !p.opts.includes(derefInt64(artifact.TMDBID)) {
			continue
		}
		check := checkArtifactOnDisk(artifact, p.mediaRoot, realMediaRoot, p.report.StoredRoot)
		if check.Verdict == ArtifactVerdictMissing {
			p.report.RemainingMissing++
		}
	}
	episodes, err := auditor.AuditEpisodes(ctx, 0)
	if err != nil {
		p.report.Warnings = append(p.report.Warnings, "cannot audit episodes after apply: "+err.Error())
		return
	}
	for _, gap := range episodes {
		if p.opts.includes(gap.TMDBID) && gap.Reason == "artifact_missing" {
			p.report.RemainingGaps++
		}
	}
}

// episodeState answers "what does the episode row say for this coordinate?".
// The whole season is loaded once; "" means no row.
func (p *libraryRepairPlanner) episodeState(ctx context.Context, key libraryEpisodeKey) (string, error) {
	if state, ok := p.episodeStates[key]; ok {
		return state, nil
	}
	seasonKey := librarySeasonKey{tmdbID: key.tmdbID, season: key.season}
	if !p.episodeLoaded[seasonKey] {
		lister, ok := p.engine.store.(episodeLister)
		if !ok {
			// No lister: report "no row" instead of guessing. *store.Store always
			// implements it; this only keeps a hand-built test fake runnable.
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
			p.episodeStates[libraryEpisodeKey{tmdbID: row.TMDBID, season: row.Season, episode: row.Episode}] = state
		}
		p.episodeLoaded[seasonKey] = true
	}
	return p.episodeStates[key], nil
}

// title loads and caches one title row.
func (p *libraryRepairPlanner) title(tmdbID int64) (*registry.Title, error) {
	if title, ok := p.titles[tmdbID]; ok {
		return title, nil
	}
	if err, ok := p.titleErr[tmdbID]; ok {
		return nil, err
	}
	title, err := p.engine.store.GetTitle(context.Background(), tmdbID)
	if err != nil {
		p.titleErr[tmdbID] = err
		return nil, err
	}
	p.titles[tmdbID] = title
	return title, nil
}

// scanUnregisteredStrm walks the media root for .strm files that no artifact row
// names. It never follows directory symlinks (WalkDir does not) and skips hidden
// directories such as the registry's own .rk.
func scanUnregisteredStrm(mediaRoot string, registered map[string]struct{}) ([]string, bool, error) {
	var out []string
	seen := 0
	truncated := false
	err := walkMediaRoot(mediaRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			// An unreadable subtree is not a library-wide fact; skip it and let
			// the caller keep working on the parts that are readable.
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
			truncated = true
			return fs.SkipAll
		}
		if !strings.EqualFold(filepath.Ext(path), ".strm") {
			return nil
		}
		cleaned := filepath.Clean(path)
		if _, ok := registered[cleaned]; ok {
			return nil
		}
		out = append(out, cleaned)
		return nil
	})
	if err != nil {
		return nil, truncated, err
	}
	sort.Strings(out)
	return out, truncated, nil
}

// checkEpisodeKey derives the (tmdb, season, episode) a check can be repaired
// at. A row without all three has no episode to repair.
func checkEpisodeKey(check ArtifactCheck) (libraryEpisodeKey, bool) {
	if check.TMDBID == nil || *check.TMDBID == 0 {
		return libraryEpisodeKey{}, false
	}
	if check.Season == nil || check.Episode == nil || *check.Season <= 0 || *check.Episode <= 0 {
		return libraryEpisodeKey{}, false
	}
	return libraryEpisodeKey{tmdbID: *check.TMDBID, season: *check.Season, episode: *check.Episode}, true
}

// missingActionPath is the absolute path that was actually inspected. For a
// rebased row this is the media-root path, which is what the apply pass must
// re-stat.
func missingActionPath(check ArtifactCheck) string {
	if strings.TrimSpace(check.Resolved) != "" {
		return check.Resolved
	}
	return check.Path
}

func cleanPathString(path string) string {
	if !filepath.IsAbs(path) {
		return ""
	}
	return filepath.Clean(path)
}

func describeArtifactCoordinates(row registry.Artifact) string {
	tmdb := "tmdb=?"
	if row.TMDBID != nil {
		tmdb = fmt.Sprintf("tmdb=%d", *row.TMDBID)
	}
	season, episode := 0, 0
	if row.Season != nil {
		season = *row.Season
	}
	if row.Episode != nil {
		episode = *row.Episode
	}
	return fmt.Sprintf("%s S%02dE%02d kind=%s", tmdb, season, episode, firstNonEmpty(derefString(row.Kind), "-"))
}

func keyLabel(key libraryEpisodeKey) string {
	return fmt.Sprintf("tmdb=%d S%02dE%02d", key.tmdbID, key.season, key.episode)
}

func derefInt64(value *int64) int64 {
	if value == nil {
		return 0
	}
	return *value
}
