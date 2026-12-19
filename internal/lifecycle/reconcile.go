package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/events"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// Artifact verdicts printed by `rk doctor`. They are also the JSON vocabulary,
// so consumers can group by verdict without parsing reason strings.
const (
	ArtifactVerdictOK       = "ok"
	ArtifactVerdictMissing  = "missing"
	ArtifactVerdictMismatch = "mismatch"
	// ArtifactVerdictWithdrawn marks a missing artifact whose coordinates carry a
	// persisted withdrawal marker: the file is intentionally absent, so this is neither
	// a mount problem nor a reason to move the title to Stale. The row is normally
	// already removed by `rk library withdraw --apply`; this covers an interrupted run.
	ArtifactVerdictWithdrawn = "withdrawn"
)

// emptyRootGuardMinChecked is the smallest artifact table that can be judged
// "the whole library" rather than "one or two rows". Below it a missing file is
// a legitimate reconciliation, not a broken mount.
const emptyRootGuardMinChecked = 3

// ErrSuspiciousEmptyMediaRoot marks a refused --apply: the media root exists but
// every artifact is missing, which is exactly what an unmounted container bind
// mount or a failed rclone mount looks like. The wrapped error text carries the
// counts and the actual path, so the refusal is actionable instead of silent.
var ErrSuspiciousEmptyMediaRoot = errors.New("lifecycle: media root looks unmounted or empty")

// artifactLister is the optional capability of store.Store the reconciliation needs.
// It is asserted at run time instead of added to the Store interface: every existing
// fake in this package would otherwise have to grow a method it never calls.
type artifactLister interface {
	ListArtifacts(ctx context.Context, limit int) ([]registry.Artifact, error)
}

// eventAppender is the optional capability used to record the *reason* of a
// reconciliation transition. store.TransitionTitle already writes title.stale
// inside the state transaction, but its payload is fixed to {tmdb_id, from,
// to}; artifact.missing carries the artifact id and path.
type eventAppender interface {
	AppendEvent(ctx context.Context, topic string, payload any) error
}

// ArtifactCheck is the verdict for one artifact row.
type ArtifactCheck struct {
	downloadOwned bool
	ArtifactID    int64  `json:"artifact_id"`
	TMDBID        *int64 `json:"tmdb_id,omitempty"`
	// Season/Episode are the artifact's coordinates, copied verbatim. They are
	// additive: nothing in the disk check depends on them, but the
	// repair plan has to say which episode a row belongs to.
	Season  *int   `json:"season,omitempty"`
	Episode *int   `json:"episode,omitempty"`
	Kind    string `json:"kind,omitempty"`
	// Path is the registry value, byte for byte. Nothing here rewrites it.
	Path string `json:"path"`
	// Resolved is the absolute path that was actually inspected, after
	// --stored-root rebasing and --media-root joining. It stays empty when the
	// path escapes the media root: such a path is never stat'ed.
	Resolved string `json:"resolved,omitempty"`
	Verdict  string `json:"verdict"`
	// Reason explains missing/mismatch; empty for ok.
	Reason string `json:"reason,omitempty"`
}

// ReconcileAction is one title state change caused (or planned) by a missing
// artifact. Applied=false in a dry run.
type ReconcileAction struct {
	TMDBID     int64          `json:"tmdb_id"`
	ArtifactID int64          `json:"artifact_id"`
	Path       string         `json:"path"`
	From       registry.State `json:"from"`
	To         registry.State `json:"to"`
	Applied    bool           `json:"applied"`
	// EventTopic is the transition event written by store.TransitionTitle
	// (title.stale); ReasonTopic is the extra artifact.missing row.
	EventTopic  string `json:"event_topic,omitempty"`
	ReasonTopic string `json:"reason_topic,omitempty"`
}

// ReconcileSkip records a missing artifact whose title was intentionally left
// alone, with the reason. Skips are the interesting half of an apply run.
type ReconcileSkip struct {
	ArtifactID int64  `json:"artifact_id"`
	TMDBID     *int64 `json:"tmdb_id,omitempty"`
	Path       string `json:"path"`
	State      string `json:"state,omitempty"`
	Reason     string `json:"reason"`
}

// ScanVisibility makes the 飞牛 scan-receipt gap observable.
// It deliberately changes nothing: artifact.scanned is only read.
type ScanVisibility struct {
	// ScannedUnknown counts scanned IS NULL, ScannedFalse 0, ScannedTrue 1.
	ScannedUnknown int `json:"scanned_unknown"`
	ScannedFalse   int `json:"scanned_false"`
	ScannedTrue    int `json:"scanned_true"`
	// TokenConfigured is FNTV_TOKEN, filled by the CLI — the layer that knows
	// about the environment.
	TokenConfigured bool   `json:"token_configured"`
	Note            string `json:"note,omitempty"`
}

// VerifyVisibility answers the read-only question: how many artifacts have no
// verification inside the TTL? `verified_at` only becomes a fact with an expiry when
// something can age it: a NULL verified_at is aged from written_at ("never verified"
// must not look fresh forever), and a row with neither timestamp counts as stale
// (freshness unproven). Nothing here re-verifies — the number is the operator's input
// for deciding to.
type VerifyVisibility struct {
	TTLDays int `json:"ttl_days"`
	Total   int `json:"total"`
	// VerifiedFresh counts verified_at within the TTL.
	VerifiedFresh int `json:"verified_fresh"`
	// NeverVerified counts rows whose verified_at is NULL, whatever their age.
	NeverVerified int `json:"never_verified"`
	// Stale counts rows whose last evidence (verified_at, else written_at) is
	// older than the TTL, or that carry no timestamp at all.
	Stale int    `json:"stale"`
	Note  string `json:"note,omitempty"`
}

// PruneVisibility answers "is Stale→Pruned reachable right now, and why not?".
// Enabled is read from rules.yaml; a missing rules file is reported as
// disabled, never as a reason to open it.
type PruneVisibility struct {
	Enabled     bool   `json:"enabled"`
	StaleTitles int    `json:"stale_titles"`
	Note        string `json:"note"`
	// Ran is true when --prune was requested. In a dry run nothing was written.
	Ran bool `json:"ran"`
	// WatchingToStale / StaleToPruned are counts of applied transitions.
	WatchingToStale int      `json:"watching_to_stale,omitempty"`
	StaleToPruned   int      `json:"stale_to_pruned,omitempty"`
	Steps           []Step   `json:"steps,omitempty"`
	Notes           []string `json:"notes,omitempty"`
}

// ReconcileReport is the `rk doctor` document: both the human report and the
// --json payload.
type ReconcileReport struct {
	MediaRoot  string `json:"media_root"`
	StoredRoot string `json:"stored_root,omitempty"`
	DryRun     bool   `json:"dry_run"`
	Checked    int    `json:"checked"`
	OK         int    `json:"ok"`
	Missing    int    `json:"missing"`
	Mismatch   int    `json:"mismatch"`
	// Withdrawn counts missing rows whose coordinates are withdrawn.
	// They are reported apart from Missing so a withdrawal is never read as an
	// accidental deletion.
	Withdrawn int `json:"withdrawn,omitempty"`
	// EmptyRootSuspected is true when checked>=3, ok==0 and something is missing:
	// the library looks unmounted rather than partially broken. EmptyRootGuard
	// carries the operator-facing explanation (the same text is the refusal error).
	EmptyRootSuspected bool   `json:"empty_root_suspected,omitempty"`
	EmptyRootGuard     string `json:"empty_root_guard,omitempty"`
	// Forced is true when --force suppressed the empty-root guard.
	Forced bool            `json:"forced,omitempty"`
	Items  []ArtifactCheck `json:"items"`
	// Actions holds planned (dry run) and applied transitions.
	Actions  []ReconcileAction `json:"actions,omitempty"`
	Skipped  []ReconcileSkip   `json:"skipped,omitempty"`
	Scan     ScanVisibility    `json:"scan"`
	Verify   VerifyVisibility  `json:"verify"`
	Prune    PruneVisibility   `json:"prune"`
	Warnings []string          `json:"warnings,omitempty"`
}

// ReconcileOptions configures one reconciliation pass.
type ReconcileOptions struct {
	// MediaRoot is the NAS-local media library root. Required, absolute.
	MediaRoot string
	// StoredRoot is the root artifact.path values were written with when rk ran
	// in a container (e.g. /data/media). When set, paths under it are rebased
	// onto MediaRoot before verification. Empty means "paths are already
	// MediaRoot-absolute", which is what the current materializers write.
	StoredRoot string
	// Apply=false is a dry run: nothing is written. Apply=true performs the
	// Available→Stale transitions and appends artifact.missing reasons.
	Apply bool
	// Force suppresses the empty-root guard. Without it an --apply pass whose
	// whole table is missing is refused: that is a mount problem, not 11 dead
	// files, and registry.ValidTransition has no Stale→Available edge to undo the damage.
	Force bool
	// VerifyTTLDays is how long artifact.verified_at stays fresh for the
	// read-only staleness count. <= 0 means the documented
	// default (7 days); nothing here re-verifies anything.
	VerifyTTLDays int
}

// ReconcileArtifacts compares every artifact row with the disk: mismatch (stored path
// escapes media_root, is empty, or is not a regular file — escaping paths are never
// stat'ed, so a `..` cannot probe outside the library), missing (resolved path does not
// exist, parent included), ok (regular file at the resolved path).
//
// With Apply=true each missing artifact whose title is Available moves to Stale through
// store.TransitionTitle (the only state writer); an artifact.missing event records the
// reason. Files, artifact rows and stored paths are untouched. Materialized→Stale is not
// a legal edge of registry.ValidTransition, so such titles are reported as skipped.
func (e *Engine) ReconcileArtifacts(ctx context.Context, opts ReconcileOptions) (*ReconcileReport, error) {
	mediaRoot, err := cleanReconcileRoot(opts.MediaRoot, "--media-root")
	if err != nil {
		return nil, fmt.Errorf("reconcile artifacts: %w", err)
	}
	// A missing mount would make every artifact look missing; --apply would then
	// mark the whole library Stale. Refuse instead of guessing, in dry runs too.
	if info, statErr := os.Stat(mediaRoot); statErr != nil || !info.IsDir() {
		if statErr == nil {
			statErr = fmt.Errorf("not a directory")
		}
		return nil, fmt.Errorf("reconcile artifacts: media_root %q is not an existing directory: %w "+
			"(refusing to classify a whole library against a missing mount)", mediaRoot, statErr)
	}
	// Symbolic links are followed by os.Stat below, so containment has to be
	// checked against the resolved root as well.
	realMediaRoot := mediaRoot
	if resolvedRoot, resolveErr := filepath.EvalSymlinks(mediaRoot); resolveErr == nil {
		realMediaRoot = resolvedRoot
	}
	report := &ReconcileReport{DryRun: !opts.Apply, MediaRoot: mediaRoot}
	if strings.TrimSpace(opts.StoredRoot) != "" {
		storedRoot, err := cleanReconcileRoot(opts.StoredRoot, "--stored-root")
		if err != nil {
			return nil, fmt.Errorf("reconcile artifacts: %w", err)
		}
		report.StoredRoot = storedRoot
	}
	if e == nil || e.store == nil {
		return nil, ErrNoStore
	}
	lister, ok := e.store.(artifactLister)
	if !ok {
		return nil, fmt.Errorf("reconcile artifacts: store cannot list artifacts: %w", ErrNoArtifactStore)
	}
	artifacts, err := lister.ListArtifacts(ctx, 0)
	if err != nil {
		return nil, fmt.Errorf("reconcile artifacts: %w", err)
	}

	report.Scan = reconcileScanVisibility(artifacts)
	report.Verify = reconcileVerifyVisibility(artifacts, opts.VerifyTTLDays, e.now().Unix())
	report.Prune = e.pruneVisibility(ctx)
	withdrawals, err := e.loadWithdrawals(ctx, 0)
	if err != nil {
		return nil, fmt.Errorf("reconcile artifacts: %w", err)
	}
	report.Items = make([]ArtifactCheck, 0, len(artifacts))
	for _, artifact := range artifacts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		check := checkArtifactOnDisk(artifact, mediaRoot, realMediaRoot, report.StoredRoot)
		// Only a *missing* file is reclassified: if something still occupies the
		// path, the ordinary ok/mismatch verdict is the honest description.
		if check.Verdict == ArtifactVerdictMissing && artifact.TMDBID != nil &&
			withdrawals.blocks(*artifact.TMDBID, derefInt(check.Season), derefInt(check.Episode)) {
			check.Verdict = ArtifactVerdictWithdrawn
			check.Reason = "withdrawn, absence expected. Title state unchanged. Use rk library withdraw --apply to clear stale registrations"
		}
		report.Items = append(report.Items, check)
	}
	for _, item := range report.Items {
		switch item.Verdict {
		case ArtifactVerdictOK:
			report.OK++
		case ArtifactVerdictMissing:
			report.Missing++
		case ArtifactVerdictMismatch:
			report.Mismatch++
		case ArtifactVerdictWithdrawn:
			report.Withdrawn++
		}
	}
	report.Checked = len(report.Items)

	// An empty-looking media root is a mount problem, not a library problem: the
	// incident this guard exists for was checked=11 ok=0 with --apply moving all 11
	// Available titles to Stale — and registry.ValidTransition has no Stale→Available edge. missing > 0
	// keeps an all-mismatch report (usually a wrong --stored-root) out of the guard.
	if report.Checked >= emptyRootGuardMinChecked && report.OK == 0 && report.Missing > 0 {
		report.EmptyRootSuspected = true
		report.EmptyRootGuard = emptyRootGuardMessage(report)
		switch {
		case opts.Apply && !opts.Force:
			report.Warnings = append(report.Warnings, "--apply refused: "+report.EmptyRootGuard)
			// Return the report so the caller can still print every verdict and
			// the counts; no state was written.
			return report, fmt.Errorf("%w: %s", ErrSuspiciousEmptyMediaRoot, report.EmptyRootGuard)
		case opts.Force:
			report.Forced = true
			report.Warnings = append(report.Warnings,
				report.EmptyRootGuard+" (--force supplied, proceeding)")
		default:
			report.Warnings = append(report.Warnings,
				report.EmptyRootGuard+" (dry run, no writes. --apply requires --force for this data)")
		}
	}

	e.migrateMissingArtifacts(ctx, report, opts.Apply)
	return report, nil
}

// emptyRootGuardMessage is the operator-facing explanation shared by the
// refusal error, the dry-run warning and the JSON report.
func emptyRootGuardMessage(report *ReconcileReport) string {
	return fmt.Sprintf("media_root %q: checked=%d ok=0 missing=%d mismatch=%d. Root may be empty or unmounted"+
		" (guard: checked>=%d and ok==0). --apply marks the whole library Stale with no transition back to Available. "+
		"verify the NAS or rclone mount and confirm the library is empty before using --force",
		report.MediaRoot, report.Checked, report.Missing, report.Mismatch, emptyRootGuardMinChecked)
}

// defaultVerifyTTLDays mirrors config.DefaultVerifiedTTLDays. It is duplicated
// as a literal on purpose: internal/lifecycle must not depend on internal/config
// (the config layer already imports rules, and the lifecycle engine is used by
// tests with hand-built artifacts). reconcileVerifyVisibility is the only reader.
const defaultVerifyTTLDays = 7

// reconcileVerifyVisibility computes the TTL semantics in Go. It is pure: the
// artifact rows are already loaded for the disk check, so this costs nothing extra
// and needs no second table scan or SQL aggregate.
func reconcileVerifyVisibility(artifacts []registry.Artifact, ttlDays int, now int64) VerifyVisibility {
	if ttlDays <= 0 {
		ttlDays = defaultVerifyTTLDays
	}
	cutoff := now - int64(ttlDays)*86400
	visibility := VerifyVisibility{
		TTLDays: ttlDays,
		Total:   len(artifacts),
		Note: "artifact.verified_at records the last successful pre-write L1 structure check. " +
			"NULL means never verified, so TTL starts at written_at. This command reports counts without rechecking.",
	}
	for _, artifact := range artifacts {
		if artifact.VerifiedAt == nil {
			visibility.NeverVerified++
		}
		reference, known := int64(0), false
		switch {
		case artifact.VerifiedAt != nil:
			reference, known = *artifact.VerifiedAt, true
		case artifact.WrittenAt != nil:
			reference, known = *artifact.WrittenAt, true
		}
		if known && reference >= cutoff {
			if artifact.VerifiedAt != nil {
				visibility.VerifiedFresh++
			}
			continue
		}
		visibility.Stale++
	}
	return visibility
}

// checkArtifactOnDisk classifies one row without writing anything.
func checkArtifactOnDisk(artifact registry.Artifact, mediaRoot, realMediaRoot, storedRoot string) ArtifactCheck {
	check := ArtifactCheck{
		downloadOwned: artifact.TaskID != nil && *artifact.TaskID > 0,
		ArtifactID:    artifact.ID,
		TMDBID:        artifact.TMDBID,
		Season:        artifact.Season,
		Episode:       artifact.Episode,
		Kind:          reconcileStringValue(artifact.Kind),
		Path:          reconcileStringValue(artifact.Path),
	}
	resolved, reason := ResolveArtifactPath(check.Path, mediaRoot, realMediaRoot, storedRoot)
	if reason != "" {
		check.Verdict = ArtifactVerdictMismatch
		check.Reason = reason
		return check
	}
	check.Resolved = resolved

	info, err := os.Stat(resolved)
	if err != nil {
		if os.IsNotExist(err) {
			check.Verdict = ArtifactVerdictMissing
			check.Reason = "no such file or directory (parent directory may be missing too)"
			return check
		}
		// Unreadable is not "missing": we could not decide. Report it as a
		// mismatch so nobody prunes on an unverified artifact.
		check.Verdict = ArtifactVerdictMismatch
		check.Reason = "cannot stat: " + err.Error()
		return check
	}
	if !info.Mode().IsRegular() {
		check.Verdict = ArtifactVerdictMismatch
		check.Reason = fmt.Sprintf("exists but is not a regular file (mode %s)", info.Mode().String())
		return check
	}
	// os.Stat followed any symbolic link on the way here, so the string
	// containment check above is not enough: a link inside the library can point
	// outside it and still stat as a regular file. Resolve and re-check.
	realPath, evalErr := filepath.EvalSymlinks(resolved)
	if evalErr != nil {
		check.Verdict = ArtifactVerdictMismatch
		check.Reason = "cannot resolve symbolic links: " + evalErr.Error()
		return check
	}
	if !pathWithinRoot(realMediaRoot, realPath) {
		check.Verdict = ArtifactVerdictMismatch
		check.Reason = fmt.Sprintf("symbolic link target %q escapes media_root %q (link %q)",
			realPath, mediaRoot, resolved)
		return check
	}
	check.Verdict = ArtifactVerdictOK
	return check
}

// ResolveArtifactPath turns a registry path into the absolute path to inspect. It
// returns a non-empty reason instead of a path when the result would escape the media
// root; the caller must not stat in that case.
//
// mediaRoot may itself be a symlink (a mount alias), so a file is accepted under either
// the configured spelling or its resolved target; only a path outside both forms is
// missing/escaping.
func ResolveArtifactPath(stored, mediaRoot, realMediaRoot, storedRoot string) (string, string) {
	if strings.TrimSpace(stored) == "" {
		return "", "artifact.path is empty"
	}

	var candidate string
	if cleaned := cleanPathString(stored); cleaned != "" {
		switch {
		case pathWithinRoot(mediaRoot, cleaned) || pathWithinRoot(realMediaRoot, cleaned):
			// Rows written by the current materializers already carry the NAS
			// path, even when --stored-root is set for older rows.
			candidate = cleaned
		case storedRoot != "" && pathWithinRoot(storedRoot, cleaned):
			rel, err := filepath.Rel(storedRoot, cleaned)
			if err != nil {
				return "", fmt.Sprintf("cannot rebase %q from %q: %v", cleaned, storedRoot, err)
			}
			candidate = filepath.Join(mediaRoot, rel)
		default:
			return "", fmt.Sprintf("stored path %q is outside media_root %q (set --stored-root if it was written inside a container)",
				cleaned, mediaRoot)
		}
	} else {
		candidate = filepath.Join(mediaRoot, stored)
	}

	candidate = filepath.Clean(candidate)
	if !pathWithinRoot(mediaRoot, candidate) && !pathWithinRoot(realMediaRoot, candidate) {
		return "", fmt.Sprintf("resolved path %q escapes media_root %q", candidate, mediaRoot)
	}
	return candidate, ""
}

// pathWithinRoot reports whether candidate is root or below it. A plain string
// prefix check would accept /vol2/media2 for root /vol2/media, so Rel is used.
func pathWithinRoot(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

// cleanReconcileRoot normalises a root flag. The filesystem root is rejected:
// it would make the containment check meaningless.
func cleanReconcileRoot(raw, flag string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%s is empty (pass it or set fntv.media_root in sources.yaml)", flag)
	}
	if !filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("%s %q must be an absolute path", flag, trimmed)
	}
	cleaned := filepath.Clean(trimmed)
	if cleaned == string(filepath.Separator) {
		return "", fmt.Errorf("%s must not be the filesystem root", flag)
	}
	return cleaned, nil
}

// migrateMissingArtifacts performs (or plans) the Available→Stale moves of a
// reconciliation pass. One title can own several missing artifacts; it is moved
// at most once and every extra artifact is recorded as skipped.
func (e *Engine) migrateMissingArtifacts(ctx context.Context, report *ReconcileReport, apply bool) {
	handled := make(map[int64]bool)
	for _, item := range report.Items {
		if item.Verdict != ArtifactVerdictMissing {
			continue
		}
		if item.TMDBID == nil || *item.TMDBID == 0 {
			report.Skipped = append(report.Skipped, ReconcileSkip{
				ArtifactID: item.ArtifactID,
				TMDBID:     item.TMDBID,
				Path:       item.Path,
				Reason:     "artifact has no tmdb_id; the title cannot be resolved (row and file left untouched)",
			})
			continue
		}
		tmdbID := *item.TMDBID
		if handled[tmdbID] {
			report.Skipped = append(report.Skipped, ReconcileSkip{
				ArtifactID: item.ArtifactID,
				TMDBID:     item.TMDBID,
				Path:       item.Path,
				Reason:     "title was already handled by an earlier missing artifact in this run",
			})
			continue
		}
		handled[tmdbID] = true

		title, err := e.store.GetTitle(ctx, tmdbID)
		if err != nil {
			report.Skipped = append(report.Skipped, ReconcileSkip{
				ArtifactID: item.ArtifactID,
				TMDBID:     item.TMDBID,
				Path:       item.Path,
				Reason:     "title not found in registry: " + err.Error(),
			})
			continue
		}

		switch title.State {
		case registry.StateAvailable:
			// Available→Stale is a legal edge and the case from the incident.
		case registry.StateMaterialized:
			report.Skipped = append(report.Skipped, ReconcileSkip{
				ArtifactID: item.ArtifactID,
				TMDBID:     item.TMDBID,
				Path:       item.Path,
				State:      title.State.String(),
				Reason: "Materialized→Stale is not an edge of registry.ValidTransition " +
					"(only Materialized→Available and Available→Stale); refusing a fake two-step move",
			})
			continue
		default:
			report.Skipped = append(report.Skipped, ReconcileSkip{
				ArtifactID: item.ArtifactID,
				TMDBID:     item.TMDBID,
				Path:       item.Path,
				State:      title.State.String(),
				Reason:     fmt.Sprintf("state=%s: only Available→Stale is migrated", title.State),
			})
			continue
		}

		detail := fmt.Sprintf("artifact %d is missing on disk: %s (state mark only; file and row kept)",
			item.ArtifactID, item.Path)
		// Capture the pre-transition state: e.transition writes title.State in
		// place, so reading it afterwards records {from:Stale,to:Stale}.
		from := title.State
		action := ReconcileAction{
			TMDBID:     tmdbID,
			ArtifactID: item.ArtifactID,
			Path:       item.Path,
			From:       from,
			To:         registry.StateStale,
		}
		if !apply {
			report.Actions = append(report.Actions, action)
			continue
		}

		step := e.transition(ctx, title, registry.StateStale, ActionPrune, detail)
		if step.Err != nil {
			report.Skipped = append(report.Skipped, ReconcileSkip{
				ArtifactID: item.ArtifactID,
				TMDBID:     item.TMDBID,
				Path:       item.Path,
				State:      title.State.String(),
				Reason:     step.Err.Error(),
			})
			continue
		}
		action.Applied = true
		action.EventTopic = registry.StateStale.TitleTopic()
		if err := e.appendArtifactMissingEvent(ctx, item, from, detail); err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf(
				"title %d moved to Stale but the artifact.missing event could not be written: %v", tmdbID, err))
		} else {
			action.ReasonTopic = events.TopicArtifactMissing
		}
		report.Actions = append(report.Actions, action)
	}
}

// artifactMissingPayload is the artifact.missing JSON body. The transition
// event title.stale keeps its documented {tmdb_id, from, to} shape; this row
// adds the artifact coordinates and the human-readable reason.
type artifactMissingPayload struct {
	TMDBID     int64  `json:"tmdb_id"`
	ArtifactID int64  `json:"artifact_id"`
	Path       string `json:"path"`
	From       string `json:"from"`
	To         string `json:"to"`
	Reason     string `json:"reason"`
}

func (e *Engine) appendArtifactMissingEvent(ctx context.Context, item ArtifactCheck, from registry.State, reason string) error {
	appender, ok := e.store.(eventAppender)
	if !ok {
		return fmt.Errorf("store cannot append events: %w", ErrNoStore)
	}
	return appender.AppendEvent(ctx, events.TopicArtifactMissing, artifactMissingPayload{
		TMDBID:     *item.TMDBID,
		ArtifactID: item.ArtifactID,
		Path:       item.Path,
		From:       from.String(),
		To:         registry.StateStale.String(),
		Reason:     reason,
	})
}

// reconcileScanVisibility counts the three scanned states without changing any.
func reconcileScanVisibility(artifacts []registry.Artifact) ScanVisibility {
	var visibility ScanVisibility
	for _, artifact := range artifacts {
		switch {
		case artifact.Scanned == nil:
			visibility.ScannedUnknown++
		case *artifact.Scanned:
			visibility.ScannedTrue++
		default:
			visibility.ScannedFalse++
		}
	}
	visibility.Note = "artifact.scanned has three states: NULL=unknown, 0=pending, 1=indexed. " +
		"FNTV scan receipts require a token. Without one, scanned stays NULL and " +
		"scan status remains unknown. State transition rules are unchanged."
	return visibility
}

// pruneVisibility reports whether Stale→Pruned is reachable and why.
func (e *Engine) pruneVisibility(ctx context.Context) PruneVisibility {
	visibility := PruneVisibility{Enabled: e.pruneEnabled()}
	if e != nil && e.store != nil && ctx != nil {
		if stale, err := e.store.ListTitlesByState(ctx, registry.StateStale, 0); err != nil {
			visibility.Notes = append(visibility.Notes, "cannot count Stale titles: "+err.Error())
		} else {
			visibility.StaleTitles = len(stale)
		}
	}
	if visibility.Enabled {
		visibility.Note = "lifecycle.prune.enabled=true: Stale to Pruned transitions require --prune --apply"
	} else {
		visibility.Note = "lifecycle.prune.enabled=false: Stale to Pruned transitions disabled by configuration"
	}
	return visibility
}

// StalePruneOptions configures one Stale→Pruned pass.
//
// SkipFreshStale names titles an earlier phase of the same command just moved into
// Stale: Pruned is the only state with no outgoing edge, so one command must not produce
// it from a state it created itself. The reason text is printed verbatim.
type StalePruneOptions struct {
	SkipFreshStale map[int64]string
}

// StalePruneReport is the outcome of one Stale→Pruned pass.
type StalePruneReport struct {
	Enabled bool        `json:"enabled"`
	Scanned int         `json:"scanned"`
	Marked  []Step      `json:"marked,omitempty"`
	Skipped []PruneSkip `json:"skipped,omitempty"`
	Note    string      `json:"note,omitempty"`
}

// PruneStale advances Stale titles to Pruned when pruning is enabled — the missing half
// of lifecycle.Prune (Prune only turns Watching into Stale; Stale→Pruned lived solely
// inside AdvanceAll, which no real command called). Like Prune it marks state and never
// deletes a file.
//
// It is not a "Stale ⇒ delete" sweep: a title is only marked Pruned when a lifecycle.prune
// rule asks to prune a kind=mp4 artifact of that title — the same predicate as
// lifecycle.Prune (keep-rule favorites and strm artifacts are skipped with
// a reason). Pruned is terminal, so guessing is unrecoverable. With pruning disabled it
// changes nothing and says so: Stale→Pruned is unreachable by design.
func (e *Engine) PruneStale(ctx context.Context) (*StalePruneReport, error) {
	return e.PruneStaleWith(ctx, StalePruneOptions{})
}

// PruneStaleWith is PruneStale with the two-phase exclusions of one command run.
func (e *Engine) PruneStaleWith(ctx context.Context, opts StalePruneOptions) (*StalePruneReport, error) {
	report := &StalePruneReport{Enabled: e.pruneEnabled()}
	if !report.Enabled {
		report.Note = "lifecycle.prune.enabled=false: Stale to Pruned transitions disabled by configuration"
		return report, nil
	}
	if e == nil || e.store == nil {
		return report, ErrNoStore
	}
	titles, err := e.store.ListTitlesByState(ctx, registry.StateStale, 0)
	if err != nil {
		return report, fmt.Errorf("prune stale: list Stale titles: %w", err)
	}
	for i := range titles {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		report.Scanned++
		title := titles[i]
		if reason, skip := opts.SkipFreshStale[title.TMDBID]; skip {
			report.Skipped = append(report.Skipped, PruneSkip{
				TMDBID: title.TMDBID, State: title.State, Reason: reason,
			})
			continue
		}
		eligible, reason, eligibleErr := e.stalePruneEligibility(ctx, &title)
		if eligibleErr != nil {
			return report, fmt.Errorf("prune stale: title %d: %w", title.TMDBID, eligibleErr)
		}
		if !eligible {
			report.Skipped = append(report.Skipped, PruneSkip{
				TMDBID: title.TMDBID, State: title.State, Reason: reason,
			})
			continue
		}
		step := e.transition(ctx, &title, registry.StatePruned, ActionPrune,
			"prune: Stale→Pruned after "+reason+" (state mark only; no file was deleted)")
		if errors.Is(step.Err, store.ErrSaveIntentProtected) {
			report.Skipped = append(report.Skipped, PruneSkip{TMDBID: title.TMDBID, State: title.State, Reason: ReasonSaveIntentProtected})
			continue
		}
		if step.Err != nil {
			report.Note = appendReconcileNote(report.Note,
				fmt.Sprintf("title %d stayed Stale: %v", title.TMDBID, step.Err))
			continue
		}
		report.Marked = append(report.Marked, *step)
	}
	report.Note = appendReconcileNote(report.Note, fmt.Sprintf(
		"scanned=%d pruned=%d skipped=%d; only Stale titles with a lifecycle.prune rule matching a kind=mp4 artifact are marked "+
			"(favorite keep rules and strm excluded). Pruned marks state only, no file deleted",
		report.Scanned, len(report.Marked), len(report.Skipped)))
	return report, nil
}

// stalePruneEligibility applies the same rules as lifecycle.Prune to one Stale title: a
// synced user_state, then a lifecycle.prune rule that says prune for a kind=mp4 artifact.
// Missing user_state is treated as "may be a favorite we do not know about" and kept.
//
// An explicit active save intent at any scope keeps the whole title out of this terminal
// transition; a failed intent read fails closed and is returned to the caller, never
// treated as "no intent".
func (e *Engine) stalePruneEligibility(ctx context.Context, title *registry.Title) (bool, string, error) {
	protected, intentErr := saveIntentProtectsTitle(ctx, e.store, title.TMDBID)
	if intentErr != nil {
		return false, "", fmt.Errorf("save intent protection check: %w", intentErr)
	}
	if protected {
		return false, ReasonSaveIntentProtected, nil
	}
	if e.rules == nil {
		return false, "rules.yaml unavailable, keeping title because lifecycle.prune.rules cannot be evaluated", nil
	}
	user, found, userErr := e.loadUserState(ctx, title.TMDBID)
	if userErr != nil {
		return false, "", fmt.Errorf("read user_state: %w", userErr)
	}
	if !found {
		return false, "no synced user_state: conservatively kept (a favorite/progress may be unknown)", nil
	}
	if user.Favorited == nil && user.WatchedTo == nil && user.LastSeen == nil {
		return false, "synced user_state has no usable fields: conservatively kept", nil
	}
	if e.artifacts == nil {
		return false, "", ErrNoArtifactStore
	}
	artifacts, artifactsErr := e.artifacts.ListArtifactsByTitle(ctx, title.TMDBID)
	if artifactsErr != nil {
		return false, "", fmt.Errorf("list artifacts: %w", artifactsErr)
	}
	mp4 := 0
	for i := range artifacts {
		artifact := artifacts[i]
		if artifact.Kind == nil || !strings.EqualFold(strings.TrimSpace(*artifact.Kind), "mp4") {
			continue
		}
		mp4++
		// ShouldPrune also enforces applies_to; the kind filter keeps the skip
		// reason accurate and matches lifecycle.PruneReport's wording.
		if e.rules.ShouldPrune(&artifact, &user) {
			return true, fmt.Sprintf("lifecycle.prune rule matched mp4 artifact %s", derefString(artifact.Path)), nil
		}
	}
	if mp4 == 0 {
		return false, "no mp4 artifact (only local mp4 files qualify, excluding strm and cloud mounts)", nil
	}
	return false, "mp4 artifact exists but no lifecycle.prune rule asked to prune it (a keep rule matched or no rule matched)", nil
}

func appendReconcileNote(existing, addition string) string {
	if strings.TrimSpace(existing) == "" {
		return addition
	}
	return existing + "; " + addition
}

// reconcileStringValue dereferences a nullable registry string for a report.
func reconcileStringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
