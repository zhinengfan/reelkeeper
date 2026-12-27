package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/download"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type downloadOptions struct {
	jobID    int64
	tmdbID   int64
	limit    int
	once     bool
	revision int64
}

// downloadJobStore is the read/CAS seam the download commands need. The
// production implementation is *store.Store; tests use a temporary SQLite DB
// (no external service is ever contacted).
type downloadJobStore interface {
	GetJob(context.Context, int64) (registry.DownloadJob, error)
	NeedsFavoriteSync(context.Context, int64) (bool, error)
	ReconcileFavorites(context.Context, store.FavoriteReader) (store.FavoriteResult, error)
	ListJobs(context.Context, store.JobFilter) ([]registry.DownloadJob, error)
	ListAttempts(context.Context, int64) ([]registry.DownloadAttempt, error)
	ListIngests(context.Context, store.IngestFilter) ([]registry.LibraryIngest, error)
	TransitionJob(context.Context, int64, int64, registry.JobState, registry.JobTransition) (registry.DownloadJob, error)
}

// downloadRuntime bundles the executor and the persistence seam. A nil ops is
// only valid for the read-only commands and retry (which uses CAS on the job
// store directly).
type downloadRuntime struct {
	ops   downloadOps
	jobs  downloadJobStore
	close func()
}

func (rt *downloadRuntime) shutdown() {
	if rt != nil && rt.close != nil {
		rt.close()
	}
}

// downloadResolver is the seam that lets tests execute the real cobra tree
// with a fake executor and a temporary registry.
type downloadResolver func(global *globalOptions, needRunner bool, command string) (*downloadRuntime, error)

const downloadCancelHelp = "Canceling an episode request keeps the torrent and files. For managed selective downloads, ReelKeeper updates the file selection on the shared torrent."

func newDownloadCmd(global *globalOptions) *cobra.Command {
	return newDownloadCmdWithResolver(global, resolveDownloadRuntime)
}

func newDownloadCmdWithResolver(global *globalOptions, resolver downloadResolver) *cobra.Command {
	opts := &downloadOptions{}
	cmd := &cobra.Command{
		Use:   "download",
		Short: "Inspect and manage download jobs",
		Long:  "Use why to inspect episode decisions and retry to restart failed jobs.\n" + downloadCancelHelp + "\nRun one round with run --once or schedule rounds with rk serve --download-interval. Continuous saving also needs a save plan and auto rounds.",
	}
	cmd.AddCommand(
		newDownloadListCmdWithResolver(global, opts, resolver),
		newDownloadShowCmdWithResolver(global, opts, resolver),
		newDownloadWhyCmd(global),
		newDownloadResolveCmd(global),
		newDownloadRetryCmdWithResolver(global, opts, resolver),
		newDownloadCancelCmdWithResolver(global, opts, resolver),
		newDownloadRunCmdWithResolver(global, opts, resolver),
		newDownloadReconcileCmdWithResolver(global, opts, resolver),
	)
	return cmd
}

func downloadDBPath(global *globalOptions) string {
	if global == nil {
		return registryDBPath("")
	}
	return registryDBPath(global.config)
}

func openExistingRegistry(global *globalOptions, command string, open func(string) (*store.Store, error)) (*store.Store, error) {
	dbPath := downloadDBPath(global)
	if _, err := os.Stat(dbPath); err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%s: registry.db not found at %s. "+registryHint,
				command, dbPath)
		}
		return nil, fmt.Errorf("%s: check registry.db %s: %w", command, dbPath, err)
	}
	s, err := open(dbPath)
	if err != nil {
		return nil, fmt.Errorf("%s: open registry %s: %w", command, dbPath, err)
	}
	return s, nil
}

func (rt *downloadRuntime) refreshFavorites(ctx context.Context, global *globalOptions, retryID int64) error {
	if rt.jobs == nil {
		return nil
	}
	needed, err := rt.jobs.NeedsFavoriteSync(ctx, retryID)
	if err != nil || !needed {
		return err
	}
	path := resolveSourcesPath(global, "")
	doc, err := config.LoadSources(path)
	if err != nil {
		return err
	}
	if doc.Automation.FavoriteRef == setup.FollowDisabled {
		return nil
	}
	sync := roundSyncForSources(doc, path, nil)
	if !sync.enabled || sync.skipReason != "" {
		return nil
	}
	_, err = rt.jobs.ReconcileFavorites(ctx, sync.client.FetchFavoriteSnapshot)
	if store.IsFavoriteReadError(err) {
		return nil
	}
	return err
}

func resolveDownloadRuntime(global *globalOptions, needRunner bool, command string) (*downloadRuntime, error) {
	var s *store.Store
	var err error
	if needRunner {
		s, err = store.Open(downloadDBPath(global))
		if err != nil {
			return nil, fmt.Errorf("%s: open registry %s: %w", command, downloadDBPath(global), err)
		}
	} else {
		open := store.Open
		if command != "download retry" {
			open = func(path string) (*store.Store, error) {
				return store.OpenReadOnly(path, "download_job", "download_attempt", "library_ingest")
			}
		}
		s, err = openExistingRegistry(global, command, open)
		if err != nil {
			return nil, err
		}
	}
	rt := &downloadRuntime{jobs: s, close: func() { _ = s.Close() }}
	if !needRunner {
		return rt, nil
	}

	dir := resolveDataDir(global)
	ruleEngine, err := rules.Load(dir)
	if err != nil {
		rt.shutdown()
		return nil, invalidArgument("%s: read %s/rules.yaml: %w (required for downloads)",
			command, dir, err)
	}
	runner, _, err := buildDownloadRunner(downloadWiringDeps{
		DataDir:     dir,
		Policy:      ruleEngine,
		Store:       s,
		SourcesPath: resolveSourcesPath(global, ""),
	})
	if err != nil {
		rt.shutdown()
		if errors.Is(err, errNoBTSource) {
			return nil, invalidArgument("%s: no BT source configured or drive available. Configure a downloader or drive, then run rk source check", command)
		}
		return nil, fmt.Errorf("%s: %w", command, err)
	}
	rt.ops = runner
	return rt, nil
}

func newDownloadListCmdWithResolver(global *globalOptions, opts *downloadOptions, resolver downloadResolver) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List download jobs and their status",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDownloadList(cmd, global, opts, resolver)
		},
	}
	cmd.Flags().Int64Var(&opts.tmdbID, "tmdb", 0, "Filter by TMDB ID (0 for all)")
	cmd.Flags().IntVar(&opts.limit, "limit", 50, "Maximum results (0 for all)")
	return cmd
}

func runDownloadList(cmd *cobra.Command, global *globalOptions, opts *downloadOptions, resolver downloadResolver) error {
	if opts.limit < 0 {
		return invalidArgument("download list: --limit must be >= 0")
	}
	rt, err := resolver(global, false, "download list")
	if err != nil {
		return err
	}
	defer rt.shutdown()
	return executeDownloadList(cmd, rt, global, opts)
}

func executeDownloadList(cmd *cobra.Command, rt *downloadRuntime, global *globalOptions, opts *downloadOptions) error {
	ctx := cmd.Context()
	jobs, err := rt.jobs.ListJobs(ctx, store.JobFilter{TMDBID: opts.tmdbID, Limit: opts.limit})
	if err != nil {
		return fmt.Errorf("download list: %w", err)
	}
	views := make([]downloadJobView, 0, len(jobs))
	for _, job := range jobs {
		view, err := buildJobView(ctx, rt, job)
		if err != nil {
			return fmt.Errorf("download list: job %d: %w", job.ID, err)
		}
		views = append(views, view)
	}
	if global != nil && global.json {
		return encodeJSON(cmd.OutOrStdout(), struct {
			Jobs []downloadJobView `json:"jobs"`
		}{Jobs: views})
	}
	out := cmd.OutOrStdout()
	if len(views) == 0 {
		fmt.Fprintln(out, "No download jobs.")
		return nil
	}
	fmt.Fprintln(out, "download list: id tmdb scope state version error attempts ingests updated")
	for _, view := range views {
		fmt.Fprintf(out, "  %d %d %s %s %d %s %d %d %s\n",
			view.ID, view.TMDBID, jobScope(view.Season, view.Episode), view.State, view.Version,
			jobError(view), len(view.Attempts), len(view.Ingests), formatUnix(view.UpdatedAt))
	}
	return nil
}

func newDownloadShowCmdWithResolver(global *globalOptions, opts *downloadOptions, resolver downloadResolver) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "show",
		Short: "Show a download job and its history",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDownloadShow(cmd, global, opts, resolver)
		},
	}
	cmd.Flags().Int64Var(&opts.jobID, "job-id", 0, "Job ID (required)")
	return cmd
}

func runDownloadShow(cmd *cobra.Command, global *globalOptions, opts *downloadOptions, resolver downloadResolver) error {
	if opts.jobID <= 0 {
		return invalidArgument("download show: --job-id must be positive. See rk download list")
	}
	rt, err := resolver(global, false, "download show")
	if err != nil {
		return err
	}
	defer rt.shutdown()
	return executeDownloadShow(cmd, rt, global, opts)
}

func executeDownloadShow(cmd *cobra.Command, rt *downloadRuntime, global *globalOptions, opts *downloadOptions) error {
	ctx := cmd.Context()
	job, err := rt.jobs.GetJob(ctx, opts.jobID)
	if err != nil {
		return fmt.Errorf("download show: %w", err)
	}
	view, err := buildJobView(ctx, rt, job)
	if err != nil {
		return fmt.Errorf("download show: %w", err)
	}
	if global != nil && global.json {
		return encodeJSON(cmd.OutOrStdout(), view)
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "download show: id=%d tmdb=%d media=%s scope=%s quality=%s state=%s version=%d\n",
		view.ID, view.TMDBID, view.MediaType, jobScope(view.Season, view.Episode),
		view.TargetQuality, view.State, view.Version)
	fmt.Fprintf(out, "  intent=%s revision=%s attempt_no=%d next_attempt_at=%s\n",
		formatInt64Ptr(view.IntentID), formatInt64Ptr(view.IntentRevision), view.AttemptNo, formatUnixPtr(view.NextAttemptAt))
	if view.WaitReason != nil {
		fmt.Fprintf(out, "  wait_reason=%s step_failures=%d\n", *view.WaitReason, view.StepFailures)
	}
	fmt.Fprintf(out, "  error_class=%s error_detail=%s\n", valueOrDash(view.ErrorClass), valueOrDash(view.ErrorDetail))
	fmt.Fprintf(out, "  created=%s updated=%s finished=%s\n",
		formatUnix(view.CreatedAt), formatUnix(view.UpdatedAt), formatUnixPtr(view.FinishedAt))
	for _, attempt := range view.Attempts {
		fmt.Fprintf(out, "  attempt %d gen=%d submission=%s external=%s state=%s failure=%s\n",
			attempt.ID, attempt.Generation, attempt.SubmissionState, valueOrDash(attempt.ExternalID),
			valueOrDash(attempt.ExternalState), valueOrDash(attempt.FailureClass))
		fmt.Fprintf(out, "    instance=%s submitted=%s checks=%d\n", attempt.Instance, formatUnixPtr(attempt.SubmittedAt), attempt.Rechecks)
	}
	for _, ingest := range view.Ingests {
		fmt.Fprintf(out, "  ingest %d attempt=%d state=%s version=%d final=%s sha256=%s\n",
			ingest.ID, ingest.AttemptID, ingest.State, ingest.Version,
			ingest.FinalPath, ingest.StagedSHA256)
	}
	return nil
}

func newDownloadRetryCmdWithResolver(global *globalOptions, opts *downloadOptions, resolver downloadResolver) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "retry",
		Short: "Retry a failure or resume a step after review",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDownloadRetry(cmd, global, opts, resolver)
		},
	}
	cmd.Flags().Int64Var(&opts.jobID, "job-id", 0, "Job ID (required)")
	return cmd
}

func runDownloadRetry(cmd *cobra.Command, global *globalOptions, opts *downloadOptions, resolver downloadResolver) error {
	if opts.jobID <= 0 {
		return invalidArgument("download retry: --job-id must be positive")
	}
	rt, err := resolver(global, false, "download retry")
	if err != nil {
		return err
	}
	defer rt.shutdown()
	return executeDownloadRetry(cmd, rt, global, opts)
}

func executeDownloadRetry(cmd *cobra.Command, rt *downloadRuntime, global *globalOptions, opts *downloadOptions) error {
	ctx := cmd.Context()
	job, err := rt.jobs.GetJob(ctx, opts.jobID)
	if err != nil {
		return fmt.Errorf("download retry: %w", err)
	}
	to := registry.JobRequested
	if job.Paused() && *job.WaitReason != registry.PausedByAgent {
		to = registry.JobState(*job.ResumeState)
	} else if job.State != registry.JobFailed {
		return fmt.Errorf("download retry: job %d is %s. Only failed jobs or steps awaiting review can be retried", job.ID, job.State)
	}
	if err := rt.refreshFavorites(ctx, global, job.ID); err != nil {
		return fmt.Errorf("download retry: refresh favorites: %w", err)
	}
	out, err := rt.jobs.TransitionJob(ctx, job.ID, job.Version, to, registry.JobTransition{})
	if err != nil {
		return fmt.Errorf("download retry: job %d version %d CAS: %w", job.ID, job.Version, err)
	}
	result := struct {
		ID      int64             `json:"id"`
		From    registry.JobState `json:"from"`
		To      registry.JobState `json:"to"`
		Version int64             `json:"version"`
	}{ID: out.ID, From: job.State, To: out.State, Version: out.Version}
	if global != nil && global.json {
		return encodeJSON(cmd.OutOrStdout(), result)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "download retry: job=%d %s → %s version=%d\n",
		result.ID, result.From, result.To, result.Version)
	return nil
}

func newDownloadCancelCmdWithResolver(global *globalOptions, opts *downloadOptions, resolver downloadResolver) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cancel",
		Short: "Cancel an episode request and keep the torrent and files",
		Long:  downloadCancelHelp,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDownloadCancel(cmd, global, opts, resolver)
		},
	}
	cmd.Flags().Int64Var(&opts.jobID, "job-id", 0, "Job ID (required)")
	cmd.Flags().Int64Var(&opts.revision, "revision", 0, "Expected job version (0 uses the current version)")
	return cmd
}

func runDownloadCancel(cmd *cobra.Command, global *globalOptions, opts *downloadOptions, resolver downloadResolver) error {
	if opts.jobID <= 0 {
		return invalidArgument("download cancel: --job-id must be positive")
	}
	rt, err := resolver(global, true, "download cancel")
	if err != nil {
		return err
	}
	defer rt.shutdown()
	return executeDownloadCancel(cmd, rt, global, opts)
}

func executeDownloadCancel(cmd *cobra.Command, rt *downloadRuntime, global *globalOptions, opts *downloadOptions) error {
	if rt.ops == nil {
		return errors.New("download cancel: executor unavailable. Check bt[] in sources.yaml and rules.yaml")
	}
	ctx := cmd.Context()
	version := opts.revision
	if version == 0 {
		job, err := rt.jobs.GetJob(ctx, opts.jobID)
		if err != nil {
			return fmt.Errorf("download cancel: %w", err)
		}
		version = job.Version
	}
	job, err := rt.ops.Cancel(ctx, opts.jobID, version)
	pending := errors.Is(err, download.ErrSelectionPending)
	if err != nil && !pending {
		return fmt.Errorf("download cancel: job %d version %d: %w", opts.jobID, version, err)
	}
	result := struct {
		ID               int64             `json:"id"`
		State            registry.JobState `json:"state"`
		Version          int64             `json:"version"`
		SelectionPending bool              `json:"selection_pending"`
	}{ID: job.ID, State: job.State, Version: job.Version, SelectionPending: pending}
	if global != nil && global.json {
		return encodeJSON(cmd.OutOrStdout(), result)
	}
	if pending {
		fmt.Fprintln(cmd.ErrOrStderr(), "warn: Canceled locally. Check file selection on the original downloader and review rk download why")
	}
	fmt.Fprintf(cmd.OutOrStdout(), "download cancel: job=%d state=%s version=%d (torrent and files retained)\n",
		result.ID, result.State, result.Version)
	return nil
}

func newDownloadRunCmdWithResolver(global *globalOptions, opts *downloadOptions, resolver downloadResolver) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Advance download jobs once",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDownloadOnce(cmd, global, opts, resolver)
		},
	}
	cmd.Flags().BoolVar(&opts.once, "once", false, "Run a single round (required)")
	cmd.Flags().IntVar(&opts.limit, "limit", 1, "Maximum jobs, capped by max_tasks_per_round in rules.yaml")
	return cmd
}

func runDownloadOnce(cmd *cobra.Command, global *globalOptions, opts *downloadOptions, resolver downloadResolver) error {
	if !opts.once {
		return invalidArgument("download run: --once is required. For recurring runs use rk serve --download-interval")
	}
	if opts.limit <= 0 {
		return invalidArgument("download run: --limit must be positive")
	}
	rt, err := resolver(global, true, "download run")
	if err != nil {
		return err
	}
	defer rt.shutdown()
	return executeDownloadRun(cmd, rt, global, opts)
}

func executeDownloadRun(cmd *cobra.Command, rt *downloadRuntime, global *globalOptions, opts *downloadOptions) error {
	if rt.ops == nil {
		return errors.New("download run: executor unavailable")
	}
	ctx := cmd.Context()
	if err := rt.refreshFavorites(ctx, global, 0); err != nil {
		return fmt.Errorf("download run: refresh favorites: %w", err)
	}
	report, err := rt.ops.RunDue(ctx, opts.limit)
	return renderRunReport(cmd, global, report, err)
}

func newDownloadReconcileCmdWithResolver(global *globalOptions, opts *downloadOptions, resolver downloadResolver) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "reconcile",
		Short: "Recover interrupted imports and reconcile active jobs once",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDownloadReconcile(cmd, global, opts, resolver)
		},
	}
	return cmd
}

func runDownloadReconcile(cmd *cobra.Command, global *globalOptions, opts *downloadOptions, resolver downloadResolver) error {
	rt, err := resolver(global, true, "download reconcile")
	if err != nil {
		return err
	}
	defer rt.shutdown()
	return executeDownloadReconcile(cmd, rt, global, opts)
}

func executeDownloadReconcile(cmd *cobra.Command, rt *downloadRuntime, global *globalOptions, _ *downloadOptions) error {
	if rt.ops == nil {
		return errors.New("download reconcile: executor unavailable")
	}
	ctx := cmd.Context()
	// One reconcile invocation is one round: the recover pass and the due pass
	// below share the id (Recover and RunDue only fill in a missing id, and the
	// derived context never reaches back here).
	ctx, _ = rklog.EnsureRound(ctx)
	if err := rt.refreshFavorites(ctx, global, 0); err != nil {
		return fmt.Errorf("download reconcile: refresh favorites: %w", err)
	}
	recovery, err := rt.ops.Recover(ctx)
	if err != nil {
		return fmt.Errorf("download reconcile: Recover: %w", err)
	}
	run, runErr := rt.ops.RunDue(ctx, 0)
	payload := struct {
		Recovery download.RecoveryReport `json:"recovery"`
		Run      download.RunReport      `json:"run"`
	}{Recovery: recovery, Run: run}
	if global != nil && global.json {
		if runErr != nil {
			return fmt.Errorf("download reconcile: RunDue: %w", runErr)
		}
		return encodeJSON(cmd.OutOrStdout(), payload)
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "download reconcile: recovered=%d reconciled=%d recovery_errors=%d\n",
		recovery.Ingests, recovery.Reconciled, len(recovery.Errors))
	fmt.Fprintf(out, "download reconcile: advanced=%d run_errors=%d\n", run.Advanced, len(run.Errors))
	for _, message := range recovery.Errors {
		fmt.Fprintf(cmd.ErrOrStderr(), "warn: recovery: %s\n", message)
	}
	for _, message := range run.Errors {
		fmt.Fprintf(cmd.ErrOrStderr(), "warn: run: %s\n", message)
	}
	if runErr != nil {
		return fmt.Errorf("download reconcile: RunDue: %w", runErr)
	}
	if len(recovery.Errors)+len(run.Errors) > 0 {
		return reportedError{errors.New("download reconcile: partial failure")}
	}
	return nil
}

func renderRunReport(cmd *cobra.Command, global *globalOptions, report download.RunReport, err error) error {
	if err != nil {
		return fmt.Errorf("download run: RunDue: %w", err)
	}
	if global != nil && global.json {
		return encodeJSON(cmd.OutOrStdout(), report)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "download run: advanced=%d errors=%d\n", report.Advanced, len(report.Errors))
	for _, message := range report.Errors {
		fmt.Fprintf(cmd.ErrOrStderr(), "warn: %s\n", message)
	}
	if len(report.Errors) > 0 {
		return reportedError{errors.New("download run: partial failure")}
	}
	return nil
}

type downloadAttemptView struct {
	Instance        string  `json:"instance"`
	Rechecks        int     `json:"rechecks"`
	SubmittedAt     *int64  `json:"submitted_at,omitempty"`
	ID              int64   `json:"id"`
	JobID           int64   `json:"job_id"`
	Generation      int     `json:"generation"`
	SubmissionState string  `json:"submission_state"`
	ExternalID      *string `json:"external_id,omitempty"`
	ExternalState   *string `json:"external_state,omitempty"`
	SavePath        *string `json:"save_path,omitempty"`
	Category        *string `json:"category,omitempty"`
	FailureClass    *string `json:"failure_class,omitempty"`
	SubmitCount     int     `json:"submit_count"`
	LastSeenAt      *int64  `json:"last_seen_at,omitempty"`
	CreatedAt       int64   `json:"created_at"`
	UpdatedAt       int64   `json:"updated_at"`
}

type downloadIngestView struct {
	ID           int64  `json:"id"`
	AttemptID    int64  `json:"attempt_id"`
	State        string `json:"state"`
	Version      int64  `json:"version"`
	FinalPath    string `json:"final_path"`
	StagedSHA256 string `json:"staged_sha256,omitempty"`
	CreatedAt    int64  `json:"created_at"`
	UpdatedAt    int64  `json:"updated_at"`
}

type downloadJobView struct {
	StepFailures   int                   `json:"step_failures,omitempty"`
	ID             int64                 `json:"id"`
	TMDBID         int64                 `json:"tmdb_id"`
	MediaType      string                `json:"media_type"`
	Season         *int                  `json:"season,omitempty"`
	Episode        *int                  `json:"episode,omitempty"`
	TargetQuality  string                `json:"target_quality"`
	State          registry.JobState     `json:"state"`
	Version        int64                 `json:"version"`
	IntentID       *int64                `json:"intent_id,omitempty"`
	IntentRevision *int64                `json:"intent_revision,omitempty"`
	AttemptNo      int                   `json:"attempt_no"`
	NextAttemptAt  *int64                `json:"next_attempt_at,omitempty"`
	ResumeState    *string               `json:"resume_state,omitempty"`
	WaitReason     *string               `json:"wait_reason,omitempty"`
	ErrorClass     *string               `json:"error_class,omitempty"`
	ErrorDetail    *string               `json:"error_detail,omitempty"`
	Attempts       []downloadAttemptView `json:"attempts"`
	Ingests        []downloadIngestView  `json:"ingests"`
	CreatedAt      int64                 `json:"created_at"`
	UpdatedAt      int64                 `json:"updated_at"`
	FinishedAt     *int64                `json:"finished_at,omitempty"`
}

func buildJobView(ctx context.Context, rt *downloadRuntime, job registry.DownloadJob) (downloadJobView, error) {
	view := downloadJobView{
		StepFailures: job.StepFailures,
		ID:           job.ID, TMDBID: job.TMDBID, MediaType: job.MediaType, Season: job.Season,
		Episode: job.Episode, TargetQuality: job.TargetQuality, State: job.State,
		Version: job.Version, IntentID: job.IntentID, IntentRevision: job.IntentRevision,
		AttemptNo: job.AttemptNo, NextAttemptAt: job.NextAttemptAt, ResumeState: job.ResumeState,
		WaitReason: job.WaitReason, ErrorClass: job.ErrorClass, ErrorDetail: job.ErrorDetail,
		Attempts: []downloadAttemptView{}, Ingests: []downloadIngestView{},
		CreatedAt: job.CreatedAt, UpdatedAt: job.UpdatedAt, FinishedAt: job.FinishedAt,
	}
	attempts, err := rt.jobs.ListAttempts(ctx, job.ID)
	if err != nil {
		return view, err
	}
	for _, attempt := range attempts {
		view.Attempts = append(view.Attempts, downloadAttemptView{
			Instance: attempt.DownloaderInstanceID, Rechecks: attempt.Rechecks, SubmittedAt: attempt.SubmittedAt,
			ID: attempt.ID, JobID: attempt.JobID, Generation: attempt.Generation,
			SubmissionState: attempt.SubmissionState, ExternalID: attempt.ExternalID,
			ExternalState: attempt.ExternalState, SavePath: attempt.SavePath,
			Category: attempt.Category, FailureClass: attempt.FailureClass,
			SubmitCount: attempt.SubmitCount, LastSeenAt: attempt.LastSeenAt,
			CreatedAt: attempt.CreatedAt, UpdatedAt: attempt.UpdatedAt,
		})
		ingests, err := rt.jobs.ListIngests(ctx, store.IngestFilter{AttemptID: attempt.ID})
		if err != nil {
			return view, err
		}
		for _, ingest := range ingests {
			view.Ingests = append(view.Ingests, downloadIngestView{
				ID: ingest.ID, AttemptID: ingest.AttemptID, State: string(ingest.State),
				Version: ingest.Version, FinalPath: ingest.FinalPath,
				StagedSHA256: ingest.StagedSHA256, CreatedAt: ingest.CreatedAt, UpdatedAt: ingest.UpdatedAt,
			})
		}
	}
	return view, nil
}

func jobScope(season, episode *int) string {
	if season == nil {
		return "title"
	}
	if episode == nil {
		return fmt.Sprintf("S%02d", *season)
	}
	return fmt.Sprintf("S%02dE%02d", *season, *episode)
}

func jobError(view downloadJobView) string {
	if view.ErrorClass != nil {
		return *view.ErrorClass
	}
	if view.ErrorDetail != nil {
		return *view.ErrorDetail
	}
	return "-"
}

func valueOrDash(value *string) string {
	if value == nil || strings.TrimSpace(*value) == "" {
		return "-"
	}
	return *value
}

func formatUnix(value int64) string {
	if value <= 0 {
		return "-"
	}
	return time.Unix(value, 0).UTC().Format(time.RFC3339)
}

func formatUnixPtr(value *int64) string {
	if value == nil {
		return "-"
	}
	return formatUnix(*value)
}
