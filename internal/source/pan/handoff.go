package pan

// Handoff: one share identity → a readable mount directory + strictly-verified cleanup
// of that staging after the library copy is registered.
// Three facts kept apart: *share identity* — the PanSou link `source.locator`
// holds, never overwritten by a transfer; *QAS run* — one-shot inline task, no
// tasklist entry ever added; *mount artifact* — the rclone-mount directory (the
// registry copy is separate). Staging is bound to one landing object — (share,
// tmdb, season) — so identities cannot collide (TransferIdentity). Mount
// visibility is verified, not assumed (ErrMountNotReady). Cleanup is opt-in by
// evidence (AuditStaging): delete only when every staged file is proven
// copied+registered and the mount still proves this identity.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// ErrMountNotReady means the run was accepted but the expected mount directory
// is not readable yet (rclone/飞牛 lag, or a wrong savepath→mount mapping).
// Retrying the same title later is the documented next step; nothing was copied.
var ErrMountNotReady = errors.New("pan: transfer finished but the mount path is not readable yet")

// ErrTransferIncomplete means QAS itself has nothing at the save path after the
// run: the share is banned/empty/needs a password, or the run failed. It is not
// a mount problem, and retrying the mount wait would not help.
var ErrTransferIncomplete = errors.New("pan: transfer produced no files at the save path")

// QASAPI is the part of QASClient the handoff needs: run an inline task and read
// a cloud directory. There is deliberately no delete and no task-list method:
// this build never removes remote content (see the package comment on qas.go and
// AuditStaging).
type QASAPI interface {
	RunTask(ctx context.Context, task QASTask) (QASRunStream, error)
	SavePathDetail(ctx context.Context, savePath string) (QASSavePath, error)
}

// HandoffConfig configures a Handoff.
type HandoffConfig struct {
	// Client is the QAS API (required).
	Client QASAPI
	// SaveRoot is the cloud-side parent directory our runs save into, e.g.
	// "/rk". Required: a handoff must know where its own transfers land.
	SaveRoot string
	// MountRoot is the local rclone mount root, e.g. /mnt/example-drive.
	MountRoot string
	// MountSubdir is the directory inside the mount that mirrors SaveRoot
	// (e.g. "rk" for SaveRoot "/rk"). Empty means "the mount root mirrors the
	// drive root". This is the one mapping ReelKeeper cannot discover; the
	// handoff verifies it by reading the mount and reports a mismatch instead of
	// trusting it.
	MountSubdir string
	// TaskPrefix namespaces the directory names this adapter creates ("rk"
	// default). It is part of the identity hash, not a task-list namespace.
	TaskPrefix string
	// Pattern is the QAS file filter/rename regex. Default ".*" = save every file
	// unchanged, which keeps the share's own SxxExx naming for the library copy.
	Pattern string
	// RunTimeout bounds one transfer run (QAS's own default TASK_TIMEOUT is
	// 1800s). Default 20 minutes.
	RunTimeout time.Duration
	// MountTimeout bounds the wait for the mount to show the transferred files.
	// Default 2 minutes; rclone/飞牛 usually refreshes in seconds.
	MountTimeout time.Duration
	// PollInterval is the mount poll cadence (default 2s).
	PollInterval time.Duration
	// Wait is a test seam for the poll sleep; nil means a timer.
	Wait func(ctx context.Context, d time.Duration) error
	// ReadMedia is a test seam for "this file is readable non-empty media"; nil
	// means readMountMedia.
	ReadMedia func(path string) (bool, error)
	// Now is a test seam for timing; nil means time.Now.
	Now func() time.Time
}

// Handoff performs share → direct run → mount handoff and the verified cleanup of
// that staging. It holds no registry state: the staging identity is recomputed
// from (share, tmdb, season) every time, which is what makes a re-run idempotent
// without a database row or a QAS task.
type Handoff struct {
	client       QASAPI
	saveRoot     string
	mountRoot    string
	mountSubdir  string
	taskPrefix   string
	pattern      string
	runTimeout   time.Duration
	mountTimeout time.Duration
	pollInterval time.Duration
	wait         func(ctx context.Context, d time.Duration) error
	readMedia    func(path string) (bool, error)
	now          func() time.Time
}

// NewHandoff validates the configuration.
func NewHandoff(cfg HandoffConfig) (*Handoff, error) {
	if cfg.Client == nil {
		return nil, errors.New("pan handoff: QAS client is not configured")
	}
	saveRoot := strings.TrimSpace(cfg.SaveRoot)
	if saveRoot == "" {
		return nil, errors.New("pan handoff: save root is empty")
	}
	if !strings.HasPrefix(saveRoot, "/") {
		return nil, fmt.Errorf("pan handoff: save root %q must be an absolute cloud path", saveRoot)
	}
	mountRoot := strings.TrimSpace(cfg.MountRoot)
	if mountRoot == "" {
		return nil, errors.New("pan handoff: mount root is empty")
	}
	if !filepath.IsAbs(mountRoot) {
		return nil, fmt.Errorf("pan handoff: mount root %q must be an absolute local path", mountRoot)
	}
	prefix := strings.TrimSpace(cfg.TaskPrefix)
	if prefix == "" {
		prefix = DefaultTaskPrefix
	}
	pattern := strings.TrimSpace(cfg.Pattern)
	if pattern == "" {
		pattern = ".*"
	}
	runTimeout := cfg.RunTimeout
	if runTimeout <= 0 {
		runTimeout = defaultRunTimeout
	}
	mountTimeout := cfg.MountTimeout
	if mountTimeout <= 0 {
		mountTimeout = defaultMountTimeout
	}
	poll := cfg.PollInterval
	if poll <= 0 {
		poll = defaultPollInterval
	}
	wait := cfg.Wait
	if wait == nil {
		wait = waitContext
	}
	readMedia := cfg.ReadMedia
	if readMedia == nil {
		readMedia = readMountMedia
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Handoff{
		client:       cfg.Client,
		saveRoot:     path.Clean(saveRoot),
		mountRoot:    filepath.Clean(mountRoot),
		mountSubdir:  filepath.Clean("/" + strings.TrimSpace(cfg.MountSubdir))[1:],
		taskPrefix:   prefix,
		pattern:      pattern,
		runTimeout:   runTimeout,
		mountTimeout: mountTimeout,
		pollInterval: poll,
		wait:         wait,
		readMedia:    readMedia,
		now:          now,
	}, nil
}

const (
	// DefaultTaskPrefix is the namespace of every staging directory this adapter
	// creates. It is part of the directory identity, not a task-list namespace.
	DefaultTaskPrefix   = "rk"
	defaultRunTimeout   = 20 * time.Minute
	defaultMountTimeout = 2 * time.Minute
	defaultPollInterval = 2 * time.Second
)

// TransferIdentity binds one external staging to exactly one landing object.
//
// The share alone is not enough: one share can carry several works, and one
// title can be attempted in several seasons. Hashing (share, tmdb, season) into
// the staging name is what turns "the directory that belongs to this transfer"
// from a guess into a derived fact — for the mount wait and for cleanup.
type TransferIdentity struct {
	ShareURL string `json:"share_url"`
	TMDBID   int64  `json:"tmdb_id"`
	Season   int    `json:"season,omitempty"`
}

// Validate checks the parts the identity needs to be usable.
func (id TransferIdentity) Validate() error {
	if err := ValidateShareURL(id.ShareURL); err != nil {
		return err
	}
	if id.TMDBID <= 0 {
		return fmt.Errorf("pan handoff: identity has no tmdb id (%d)", id.TMDBID)
	}
	if id.Season < 0 {
		return fmt.Errorf("pan handoff: identity season %d is negative", id.Season)
	}
	return nil
}

// key is the hashed identity (stable across processes and releases).
func (id TransferIdentity) key() string {
	return strings.TrimSpace(id.ShareURL) + "|" + fmt.Sprint(id.TMDBID) + "|" + fmt.Sprint(id.Season)
}

// TaskNameFor derives the deterministic staging name of one identity.
//
// Deterministic (not random) is the whole idempotency mechanism: the same landing
// object always maps to the same directory, so a retry finds its own staging and
// a re-run never creates a second one. The hash keeps the name short and
// path-safe for a cloud directory.
func TaskNameFor(prefix string, id TransferIdentity) string {
	trimmedPrefix := strings.TrimSpace(prefix)
	if trimmedPrefix == "" {
		trimmedPrefix = DefaultTaskPrefix
	}
	sum := sha256.Sum256([]byte(id.key()))
	return trimmedPrefix + "-" + hex.EncodeToString(sum[:8])
}

// TransferRequest is one share → mount handoff.
type TransferRequest struct {
	// Identity binds the staging to one landing object.
	Identity TransferIdentity
	// Title is only used for the QAS task's display name; it may be nil.
	Title *registry.Title
}

// TransferResult reports the staging facts of a handoff.
type TransferResult struct {
	ShareURL  string `json:"share_url"`
	TaskName  string `json:"task_name"`
	SavePath  string `json:"save_path"`
	MountPath string `json:"mount_path"`
	// PriorMount is true when the mount was already readable and no run was
	// issued: a retry after a failed registration does not ask QAS again.
	PriorMount bool `json:"prior_mount,omitempty"`
	// MountWaited is how long the mount took to show readable media (0 when it
	// was already there).
	MountWaited time.Duration `json:"mount_waited"`
	// RunDone reports whether the QAS stream ended with its documented [DONE].
	RunDone bool `json:"run_done,omitempty"`
	// RunLines is a bounded tail of QAS's run log, for diagnostics.
	RunLines []string `json:"run_lines,omitempty"`
	// MediaFiles are the readable, non-empty media files that proved the mount is
	// ready (absolute paths inside MountPath).
	MediaFiles []string `json:"media_files,omitempty"`
}

// EnsureMounted makes the identity's files readable under the mount.
//
// A direct run is used instead of a saved QAS task: the official `/run_script_now`
// handler only forwards the inline tasklist to the CLI as TASKLIST and writes no
// configuration (app/run.py), so nothing is added to, or rewritten in, the
// operator's tasklist. Re-running is therefore safe by construction: QAS skips
// files it already saved, and a retry that already sees a readable mount does not
// even issue a run.
//
// It never copies or deletes anything.
func (h *Handoff) EnsureMounted(ctx context.Context, req TransferRequest) (*TransferResult, error) {
	if h == nil {
		return nil, errors.New("pan handoff: handoff is nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, ctx.Err()
	}
	if err := req.Identity.Validate(); err != nil {
		return nil, err
	}
	taskName := TaskNameFor(h.taskPrefix, req.Identity)
	task := QASTask{
		TaskName: taskName,
		ShareURL: strings.TrimSpace(req.Identity.ShareURL),
		SavePath: path.Join(h.saveRoot, taskName),
		Pattern:  h.pattern,
	}
	mountPath := h.mountPathFor(taskName)
	result := &TransferResult{
		ShareURL:  task.ShareURL,
		TaskName:  task.TaskName,
		SavePath:  task.SavePath,
		MountPath: mountPath,
	}

	// Fast path: a previous attempt already transferred this exact staging (for
	// example it failed at registration). Do not talk to QAS at all.
	if media, ready := h.mountMedia(mountPath); ready {
		result.PriorMount = true
		result.MediaFiles = media
		return result, nil
	}

	runCtx, cancel := context.WithTimeout(ctx, h.runTimeout)
	stream, runErr := h.client.RunTask(runCtx, task)
	cancel()
	result.RunDone = stream.Done
	result.RunLines = stream.Lines
	if runErr != nil {
		return result, fmt.Errorf("pan handoff: run QAS transfer %s: %w", task.TaskName, runErr)
	}
	if err := ctx.Err(); err != nil {
		// The caller cancelled while QAS was running. Nothing is cleaned up; the
		// staging (if any) stays and the next attempt reuses it.
		return result, err
	}

	started := h.now()
	if err := h.waitForMount(ctx, mountPath, result); err != nil {
		return result, h.mountFailure(ctx, result, started, err)
	}
	result.MountWaited = h.now().Sub(started)
	return result, nil
}

// waitForMount polls the mount path until it holds readable, non-empty media or
// the timeout expires. Cancellation returns ctx.Err() immediately.
func (h *Handoff) waitForMount(ctx context.Context, mountPath string, result *TransferResult) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if media, ready := h.mountMedia(mountPath); ready {
		result.MediaFiles = media
		return nil
	}
	deadline := h.now().Add(h.mountTimeout)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		remaining := deadline.Sub(h.now())
		if remaining <= 0 {
			return ErrMountNotReady
		}
		if err := h.wait(ctx, min(h.pollInterval, remaining)); err != nil {
			return err
		}
		if media, ready := h.mountMedia(mountPath); ready {
			result.MediaFiles = media
			return nil
		}
	}
}

// mountFailure turns "the mount never showed up" into the right error, using the
// save path as evidence:
//   - save path empty  → the transfer produced nothing (share banned, wrong
//     password, run failed): ErrTransferIncomplete;
//   - save path has files → the transfer worked and the mount is lagging or the
//     savepath→mount mapping is wrong: ErrMountNotReady.
//
// A cancellation is returned as-is and produces no extra QAS call.
func (h *Handoff) mountFailure(ctx context.Context, result *TransferResult, started time.Time, waitErr error) error {
	if errors.Is(waitErr, context.Canceled) || errors.Is(waitErr, context.DeadlineExceeded) {
		return waitErr
	}
	detail, err := h.client.SavePathDetail(ctx, result.SavePath)
	if err != nil {
		// The wait failed and the evidence call failed too. Report the mount
		// failure (that is what the copy needs) and keep the evidence problem in
		// the message instead of hiding either one.
		return fmt.Errorf("%w: %q not readable after %s (save-path check also failed: %v)",
			ErrMountNotReady, result.MountPath, h.now().Sub(started).Round(time.Second), err)
	}
	if detail.Count() == 0 {
		return fmt.Errorf("%w: %q has no files (%s); the share may be banned/empty or need a password",
			ErrTransferIncomplete, result.SavePath, result.TaskName)
	}
	return fmt.Errorf("%w: %d file(s) at %q but %q has no readable media after %s; "+
		"check that mount_subdir mirrors save_root and that the rclone mount is visible to rk",
		ErrMountNotReady, detail.Count(), result.SavePath, result.MountPath,
		h.now().Sub(started).Round(time.Second))
}

// StagingAuditRequest describes the staging of one completed transfer and the
// local files that were copied from it.
type StagingAuditRequest struct {
	// Identity is the landing object this staging belongs to.
	Identity TransferIdentity
	// TaskName / SavePath / MountPath are what EnsureMounted reported. They are
	// re-derived from Identity and must match; a mismatch is a configuration
	// error, not evidence about another directory.
	TaskName  string
	SavePath  string
	MountPath string
	// RegisteredPaths are the absolute staging files this copy read and whose
	// artifact rows are in the registry (the engine audits only after
	// writeArtifacts succeeded).
	RegisteredPaths []string
}

// StagingAudit is the reviewable evidence about one staging.
//
// This build never deletes remote content. RemoteDeletion is always false, and
// the type has no field that would make a caller believe a cleanup happened:
// removing the cloud copy needs two facts this build cannot obtain atomically —
// the exact remote object list at delete time, and the guarantee that nobody
// added anything between that listing and the recursive `/delete_file` (QAS has
// no conditional delete). The audit therefore reports the local evidence an
// operator (or a future task with a safe remote contract) would need.
type StagingAudit struct {
	IdentityOK      bool   `json:"identity_ok"`
	PathsOK         bool   `json:"paths_ok"`
	MountStaging    string `json:"mount_staging,omitempty"`
	LocalMedia      int    `json:"local_media"`
	RegisteredMedia int    `json:"registered_media"`
	// Eligible means the local evidence is sufficient to identify this staging
	// as exactly this copy's media. It is not permission to delete: remote
	// deletion is not implemented.
	Eligible bool     `json:"eligible"`
	Problems []string `json:"problems,omitempty"`
	// RemoteDeletion stays false: the field exists so a report cannot be read as
	// "the cloud copy was removed".
	RemoteDeletion bool `json:"remote_deletion"`
}

// AuditStaging reports whether the staging can be identified as exactly this
// copy's media, without touching the network or the filesystem beyond reads.
//
// The checks, in order (each failure is a Problem and keeps Eligible=false):
//   - the identity validates;
//   - the task/staging name, save path and mount path are exactly the ones the
//     identity implies (a different share, another work with the same prefix, a
//     misconfigured save_root/mount_subdir all fail here);
//   - the staging is a real directory inside the resolved mount root (not a
//     symlink, not a path that escapes);
//   - the caller reports at least one registered staging file, each a regular
//     media file inside the staging;
//   - the staging's media files and the registered files are exactly the same
//     set (no leftover of another work, no old staging, no partially registered
//     copy).
//
// Even when Eligible is true nothing is deleted: the caller must report "local
// registration complete, staging retained" and keep the cloud copy.
func (h *Handoff) AuditStaging(ctx context.Context, req StagingAuditRequest) (StagingAudit, error) {
	audit := StagingAudit{RemoteDeletion: false}
	if h == nil {
		return audit, errors.New("pan handoff: handoff is nil")
	}
	if err := ctx.Err(); err != nil {
		return audit, ctx.Err()
	}
	if err := req.Identity.Validate(); err != nil {
		audit.Problems = append(audit.Problems, err.Error())
		return audit, nil
	}
	audit.IdentityOK = true

	taskName := TaskNameFor(h.taskPrefix, req.Identity)
	savePath := path.Join(h.saveRoot, taskName)
	mountPath := h.mountPathFor(taskName)
	audit.PathsOK = true
	if got := strings.TrimSpace(req.TaskName); got != taskName {
		audit.PathsOK = false
		audit.Problems = append(audit.Problems, fmt.Sprintf("staging name %q does not belong to this identity (expected %q)", got, taskName))
	}
	if got := strings.TrimSpace(req.SavePath); got != savePath {
		audit.PathsOK = false
		audit.Problems = append(audit.Problems, fmt.Sprintf("save path %q is not this identity's staging (expected %q)", got, savePath))
	}
	if got := strings.TrimSpace(req.MountPath); got != mountPath {
		audit.PathsOK = false
		audit.Problems = append(audit.Problems, fmt.Sprintf("mount path %q is not this identity's staging (expected %q)", got, mountPath))
	}
	if !audit.PathsOK {
		return audit, nil
	}

	staging, err := h.stagingDir(taskName)
	if err != nil {
		audit.Problems = append(audit.Problems, err.Error())
		return audit, nil
	}
	audit.MountStaging = staging

	media, err := h.listMountMedia(staging)
	if err != nil {
		audit.Problems = append(audit.Problems, fmt.Sprintf("staging %q is not readable: %v", staging, err))
		return audit, nil
	}
	audit.LocalMedia = len(media)

	registered, problems := registeredStagingMedia(staging, req.RegisteredPaths)
	audit.RegisteredMedia = len(registered)
	audit.Problems = append(audit.Problems, problems...)
	if len(problems) > 0 {
		return audit, nil
	}
	if len(media) == 0 {
		audit.Problems = append(audit.Problems, fmt.Sprintf("staging %q holds no media file", staging))
		return audit, nil
	}
	if problems := compareMediaSets(media, registered, staging); len(problems) > 0 {
		audit.Problems = append(audit.Problems, problems...)
		return audit, nil
	}
	audit.Eligible = true
	return audit, nil
}

// stagingDir returns the staging directory after proving it is a real directory
// inside the resolved mount root.
//
// The mount root itself may legitimately be reached through a symlink (the
// configured /vol02/… can be one), so the root is resolved once. The staging
// directory below it must NOT be a symlink: a symlinked staging can point at any
// other directory (another work's staging, a replaced mount, a user's folder),
// and prior_mount would then accept files that were never transferred for this
// identity. A missing staging is simply "not ready".
func (h *Handoff) stagingDir(taskName string) (string, error) {
	root, err := filepath.EvalSymlinks(h.mountRoot)
	if err != nil {
		return "", fmt.Errorf("mount root %q is not readable: %w", h.mountRoot, err)
	}
	expected := h.mountPathFor(taskName)
	if rel, relErr := filepath.Rel(h.mountRoot, expected); relErr == nil && rel != "." {
		expected = filepath.Join(root, rel)
	} else {
		expected = filepath.Join(root, filepath.Base(expected))
	}
	rel, err := filepath.Rel(root, expected)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("staging %q escapes the mount root %q", expected, root)
	}
	info, err := os.Lstat(expected)
	if err != nil {
		return "", fmt.Errorf("staging %q is not readable: %w", expected, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("staging %q is a symlink; refusing to treat it as this transfer's directory", expected)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("staging %q is not a directory (mode %s)", expected, info.Mode())
	}
	return expected, nil
}

// registeredStagingMedia validates the caller's registered paths against the
// (resolved) staging directory: absolute, present, regular (not a symlink),
// media files, and inside the staging. Problems are returned, never a delete.
func registeredStagingMedia(staging string, paths []string) ([]string, []string) {
	if len(paths) == 0 {
		return nil, []string{"no registered media file of this copy: nothing proves the staging is complete"}
	}
	var problems []string
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, raw := range paths {
		cleaned := filepath.Clean(strings.TrimSpace(raw))
		if !filepath.IsAbs(cleaned) {
			problems = append(problems, fmt.Sprintf("registered path %q is not absolute", raw))
			continue
		}
		if !libraryfile.IsVideoExt(cleaned, libraryfile.MediaExtPan) {
			problems = append(problems, fmt.Sprintf("registered path %q is not a media file", raw))
			continue
		}
		info, err := os.Lstat(cleaned)
		if err != nil {
			problems = append(problems, fmt.Sprintf("registered path %q is not readable: %v", raw, err))
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			problems = append(problems, fmt.Sprintf("registered path %q is not a regular file (mode %s)", raw, info.Mode()))
			continue
		}
		resolved, err := filepath.EvalSymlinks(cleaned)
		if err != nil {
			problems = append(problems, fmt.Sprintf("registered path %q cannot be resolved: %v", raw, err))
			continue
		}
		if !libraryfile.WithinRoot(staging, resolved) {
			problems = append(problems, fmt.Sprintf("registered path %q is outside the staging %q", raw, staging))
			continue
		}
		if _, duplicate := seen[resolved]; duplicate {
			problems = append(problems, fmt.Sprintf("registered path %q is listed twice", raw))
			continue
		}
		seen[resolved] = struct{}{}
		out = append(out, resolved)
	}
	sort.Strings(out)
	return out, problems
}

// compareMediaSets requires the staging's media files and the registered media to
// be exactly the same set: a leftover from another work, an old staging, a
// partially registered copy or a replaced directory all make the staging
// ineligible.
func compareMediaSets(media, registered []string, staging string) []string {
	var problems []string
	registeredSet := make(map[string]struct{}, len(registered))
	for _, file := range registered {
		registeredSet[file] = struct{}{}
	}
	mediaSet := make(map[string]struct{}, len(media))
	for _, file := range media {
		mediaSet[file] = struct{}{}
		if _, ok := registeredSet[file]; !ok {
			problems = append(problems, fmt.Sprintf("staging media %q is not a registered file of this copy", file))
		}
	}
	for _, file := range registered {
		if _, ok := mediaSet[file]; !ok {
			problems = append(problems, fmt.Sprintf("registered file %q is missing from the staging %q (copy may be partial)", file, staging))
		}
	}
	return problems
}

// mountPathFor maps a staging name onto the mount. The mapping is configuration
// (SaveRoot ↔ MountSubdir); this function only joins it.
func (h *Handoff) mountPathFor(taskName string) string {
	if h.mountSubdir == "" || h.mountSubdir == "." {
		return filepath.Join(h.mountRoot, taskName)
	}
	return filepath.Join(h.mountRoot, h.mountSubdir, taskName)
}

// mountMedia returns the readable, non-empty media files under dir (empty when
// the directory is missing, unreadable, a symlink or outside the mount root).
func (h *Handoff) mountMedia(dir string) ([]string, bool) {
	staging, err := h.stagingDir(filepath.Base(dir))
	if err != nil {
		return nil, false
	}
	media, err := h.listMountMedia(staging)
	if err != nil || len(media) == 0 {
		return nil, false
	}
	readable := make([]string, 0, len(media))
	for _, file := range media {
		ok, err := h.readMedia(file)
		if err != nil || !ok {
			continue
		}
		readable = append(readable, file)
	}
	if len(readable) == 0 {
		return nil, false
	}
	sort.Strings(readable)
	return readable, true
}

// listMountMedia lists media files under dir, without following symlinks and
// without leaving dir. dir must already be verified by stagingDir (a real
// directory inside the mount root); this function does not re-resolve it, so a
// symlink swapped in after the check is not followed anyway (only entries are
// examined, and symlinked entries are skipped). Empty files are still listed
// (they must be accounted for) but never prove readiness (see readMountMedia).
func (h *Handoff) listMountMedia(dir string) ([]string, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%q is a symlink", dir)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%q is not a directory", dir)
	}
	media := make([]string, 0, 8)
	err = filepath.WalkDir(dir, func(current string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			// A symlink is not our staging content: it may dangle or point outside
			// the mount, so it is never evidence and never deleted by name.
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		if !libraryfile.IsVideoExt(entry.Name(), libraryfile.MediaExtPan) {
			return nil
		}
		media = append(media, current)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(media)
	return media, nil
}

// readMountMedia is the readiness evidence for one media file: a regular,
// non-symlink, non-empty file that can actually be opened and read. A zero-byte
// placeholder or a dangling entry is not "the mount is ready".
func readMountMedia(file string) (bool, error) {
	info, err := os.Lstat(file)
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return false, nil
	}
	handle, err := os.Open(file)
	if err != nil {
		return false, err
	}
	defer handle.Close()
	buffer := make([]byte, 1)
	if _, err := io.ReadFull(handle, buffer); err != nil {
		return false, err
	}
	return true, nil
}

// waitContext is the default poll sleep that still honours cancellation.
func waitContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
