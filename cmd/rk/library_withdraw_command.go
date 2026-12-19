package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type withdrawFlags struct {
	title, tmdbIDs, mediaType, season, episode string
	mediaRoot, storedRoot, note, plan, planOut string
	apply, list                                bool
}

type withdrawRequest struct {
	command                              string
	mode                                 withdrawMode
	targets                              []withdrawTarget
	mediaRoot, storedRoot, note, planOut string
	saved, batch                         bool
}

type withdrawTarget struct {
	key             registry.WithdrawalKey
	name, mediaType string
	title           *registry.Title
	marker          registry.Withdrawal
	markers         []registry.Withdrawal
	plan            withdrawPlan
}

func newLibraryWithdrawCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "withdraw",
		Short: "Preview withdrawal of titles or a single episode",
		Long: `Preview files, sizes and protections for --title or --tmdb-ids. Use a numeric TMDB ID for ambiguous names.
The default media root is fntv.media_root in sources.yaml. Omit --stored-root when paths already match.

Save a private plan with --plan-out and inspect it with --plan. Plans can contain signed URLs.
--apply executes immediately using the saved targets, notes and roots when a plan is supplied.
The marker blocks future additions. Each approved .strm is checked again before deletion.
MP4 files, favorites and watch progress stay intact. Use rk library restore to lift a marker.

Invalid input rejects the batch (exit 2). Local failures allow other safe targets to proceed.
Root changes or registry failures stop the batch. Failures exit 1 without rollback.`,
		Example: `  rk library withdraw --tmdb-ids 72896,12345
  rk library withdraw --tmdb-ids 72896,12345 --apply
  rk library withdraw --title 72896 --season 1 --episode 3
  rk library withdraw --title 72896 --plan-out withdraw.json
  rk library withdraw --plan withdraw.json
  rk library withdraw --plan withdraw.json --apply
  rk library withdraw --list`,
	}
	f := &withdrawFlags{}
	cmd.Flags().StringVar(&f.note, "note", "", "Withdrawal note")
	cmd.Flags().StringVar(&f.mediaRoot, "media-root", "", "Local media root (defaults to fntv.media_root in sources.yaml)")
	cmd.Flags().StringVar(&f.storedRoot, "stored-root", "", "Replace this registry path prefix with the local media root")
	cmd.Flags().StringVar(&f.planOut, "plan-out", "", "Save a new preview plan (0600, no overwrite)")
	cmd.Flags().StringVar(&f.plan, "plan", "", "Inspect a saved plan or execute it with --apply")
	return newWithdrawCommand(cmd, f)
}

func newLibraryRestoreCmd() *cobra.Command {
	return newWithdrawCommand(&cobra.Command{
		Use:   "restore",
		Short: "Preview lifting withdrawal markers without recreating files",
		Long: `Preview markers to lift and those that would remain. Use --title or --tmdb-ids.
No media root is required. Use a numeric TMDB ID for ambiguous names.

--apply acts immediately and keeps history. Restoring a title preserves episode markers.
A title marker still blocks additions after an episode marker is lifted.

Invalid input rejects the batch (exit 2). Other targets continue after local failures.
Registry failures stop the batch. Failures exit 1 without rollback.`,
		Example: `  rk library restore --title 72896 --season 1 --episode 3
  rk library restore --tmdb-ids 72896,12345 --apply
  rk library restore --list --title 72896`,
	}, &withdrawFlags{})
}

func newWithdrawCommand(cmd *cobra.Command, f *withdrawFlags) *cobra.Command {
	flags := cmd.Flags()
	flags.StringVar(&f.title, "title", "", "TMDB ID or exact, unique Chinese or English title")
	flags.StringVar(&f.tmdbIDs, "tmdb-ids", "", "Comma-separated positive decimal IDs, processed once each in input order")
	flags.StringVar(&f.mediaType, "media-type", "", "Registered type for --title (tv or movie)")
	flags.StringVar(&f.season, "season", "", "Positive decimal season number (requires --episode)")
	flags.StringVar(&f.episode, "episode", "", "Positive decimal episode number (requires --season)")
	flags.BoolVar(&f.apply, "apply", false, "Apply immediately (default preview)")
	flags.BoolVar(&f.list, "list", false, "List active markers, optionally by --title. For history use rk library show --title <title> --history")
	for _, name := range []string{"title", "tmdb-ids", "media-type", "season", "episode", "apply", "list", "note", "media-root", "stored-root", "plan-out", "plan"} {
		if opt := flags.Lookup(name); opt != nil {
			opt.Value = withdrawFlag{Value: opt.Value, kind: opt.Value.Type(), changed: &opt.Changed}
		}
	}
	// Cobra normally aborts on the first unknown flag, losing a later --json.
	// Parse this leaf's raw arguments once, before the root logging hook.
	cmd.DisableFlagParsing = true
	cmd.Args = parseWithdrawFlags
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if help, _ := flags.GetBool("help"); help {
			return cmd.Help()
		}
		return runWithdrawCommand(cmd, f)
	}
	return cmd
}

type withdrawFlag struct {
	flag.Value
	kind    string
	changed *bool
}

func (f withdrawFlag) Type() string { return f.kind }
func (f withdrawFlag) Set(value string) error {
	if *f.changed {
		return errors.New("Specify each flag only once")
	}
	return f.Value.Set(value)
}

func rejectWithdrawFlags(cmd *cobra.Command, args []string, err error) error {
	var jsonOutput bool
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "--json" {
			jsonOutput = true
		} else if value, ok := strings.CutPrefix(arg, "--json="); ok {
			jsonOutput, _ = strconv.ParseBool(value)
		}
	}
	return new(withdrawRun).finish(cmd, jsonOutput, err, nil)
}

func parseWithdrawFlags(cmd *cobra.Command, args []string) error {
	cmd.InheritedFlags()
	flags := cmd.Flags()
	for i, arg := range args {
		if arg == "--yes" || strings.HasPrefix(arg, "--yes=") {
			return rejectWithdrawFlags(cmd, args, invalidArgument("Unknown flag --yes. Use --apply"))
		}
		if !strings.HasPrefix(arg, "--") || strings.Contains(arg, "=") || i+1 == len(args) {
			continue
		}
		opt := flags.Lookup(arg[2:])
		if opt != nil && opt.NoOptDefVal == "" && (strings.HasPrefix(args[i+1], "--") || args[i+1] == "-h") {
			return rejectWithdrawFlags(cmd, args, invalidArgument("%s requires a value", arg))
		}
	}
	if err := flags.Parse(args); err != nil {
		return rejectWithdrawFlags(cmd, args, invalidArgument("%w", err))
	}
	if err := cobra.NoArgs(cmd, flags.Args()); err != nil {
		return rejectWithdrawFlags(cmd, args, invalidArgument("%w", err))
	}
	return nil
}

func (req *withdrawRequest) parse(cmd *cobra.Command, f *withdrawFlags) error {
	changed := cmd.Flags().Changed
	req.command = cmd.Name()
	switch {
	case f.list && f.apply:
		return invalidArgument("--list cannot be combined with --apply")
	case f.list:
		req.mode = withdrawList
	case f.apply:
		req.mode = withdrawApply
	case changed("plan"):
		req.mode = withdrawCheck
	default:
		req.mode = withdrawPreview
	}
	for _, key := range []string{"title", "media-type", "note", "plan", "plan-out", "media-root", "stored-root"} {
		if changed(key) && strings.TrimSpace(cmd.Flags().Lookup(key).Value.String()) == "" {
			return invalidArgument("--%s cannot be empty", key)
		}
	}
	episode := changed("season") || changed("episode")
	single := changed("title") || changed("media-type") || episode
	settings := changed("media-root") || changed("stored-root") || changed("note") || changed("plan-out")
	if f.list {
		if settings || changed("apply") || changed("plan") || changed("tmdb-ids") || changed("media-type") || episode {
			return invalidArgument("--list accepts only the optional --title filter")
		}
		if !changed("title") {
			return nil
		}
	}
	if changed("plan") {
		if single || settings || changed("tmdb-ids") || changed("list") {
			return invalidArgument("--plan accepts only --apply and global options. Saved settings cannot be overridden")
		}
		req.saved = true
		return req.readPlans(f.plan)
	}
	if changed("plan-out") && changed("apply") {
		return invalidArgument("--plan-out requires preview mode")
	}
	req.mediaRoot, req.storedRoot = f.mediaRoot, f.storedRoot
	req.planOut, req.note = f.planOut, strings.TrimSpace(f.note)
	if req.mediaRoot != "" {
		if !filepath.IsAbs(req.mediaRoot) || filepath.Clean(req.mediaRoot) == string(filepath.Separator) {
			return invalidArgument("--media-root must be an absolute path below the filesystem root")
		}
		req.mediaRoot = filepath.Clean(req.mediaRoot)
	}
	if req.storedRoot != "" {
		if !filepath.IsAbs(req.storedRoot) {
			return invalidArgument("--stored-root must be absolute")
		}
		req.storedRoot = filepath.Clean(req.storedRoot)
	}
	if changed("tmdb-ids") {
		if single {
			return invalidArgument("--tmdb-ids takes whole titles only. Omit --title, --media-type, --season and --episode")
		}
		req.batch = true
		return req.parseIDs(f.tmdbIDs)
	}
	if !changed("title") {
		return invalidArgument("Specify --title or --tmdb-ids, or use --list for markers")
	}
	target := withdrawTarget{name: strings.TrimSpace(f.title), mediaType: strings.TrimSpace(f.mediaType)}
	if target.mediaType != "" && target.mediaType != "tv" && target.mediaType != "movie" {
		return invalidArgument("--media-type must be tv or movie")
	}
	target.key.Scope = registry.WithdrawalScopeTitle
	if episode {
		season, sErr := strconv.ParseUint(f.season, 10, strconv.IntSize-1)
		ep, eErr := strconv.ParseUint(f.episode, 10, strconv.IntSize-1)
		if sErr != nil || eErr != nil || season == 0 || ep == 0 || target.mediaType == "movie" {
			return invalidArgument("TV episodes require both --season and --episode as positive numbers")
		}
		target.key.Scope, target.key.Season, target.key.Episode = registry.WithdrawalScopeEpisode, int(season), int(ep)
	}
	if strings.Trim(strings.TrimLeft(target.name, "+-"), "0123456789") == "" {
		id, err := strconv.ParseUint(target.name, 10, 63)
		if err != nil || id == 0 {
			return invalidArgument("--title requires a positive decimal TMDB ID when numeric")
		}
		target.key.TMDBID, target.name = int64(id), ""
	}
	req.targets = []withdrawTarget{target}
	return nil
}

func (req *withdrawRequest) parseIDs(value string) error {
	var positions []int
	seen := make(map[int64]bool)
	for i, raw := range strings.Split(value, ",") {
		n, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 63)
		if err != nil || n == 0 {
			positions = append(positions, i+1)
			continue
		}
		id := int64(n)
		if !seen[id] {
			seen[id] = true
			req.targets = append(req.targets, withdrawTarget{key: registry.WithdrawalKey{TMDBID: id, Scope: registry.WithdrawalScopeTitle}})
		}
	}
	if len(positions) > 0 {
		req.targets = nil
		return &withdrawUsageError{code: "invalid_argument", err: fmt.Errorf("Invalid --tmdb-ids positions %v", positions), positions: positions}
	}
	return nil
}

func runWithdrawCommand(cmd *cobra.Command, flags *withdrawFlags) error {
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	stopped := make(chan os.Signal, 1)
	go func() {
		sig := <-signals
		if sig != nil {
			cancel()
		}
		stopped <- sig
	}()

	var req withdrawRequest
	err := req.parse(cmd, flags)
	var run withdrawRun
	run.Mode = req.mode
	global := globalFlags(cmd)
	if err == nil {
		err = req.execute(ctx, global, &run)
	}
	// Seal the result after any pending signal. Keep Notify active while
	// writing it so a slow pipe still receives the complete document.
	select {
	case signals <- nil:
	default:
	}
	sig := <-stopped
	if sig != nil && errors.Is(err, context.Canceled) {
		err = nil
	}
	return run.finish(cmd, global.json, err, sig)
}

func (req *withdrawRequest) execute(ctx context.Context, global *globalOptions, run *withdrawRun) error {
	if req.mode != withdrawList {
		run.Results = make([]withdrawResult, len(req.targets))
		for i := range req.targets {
			t := &req.targets[i]
			r := &run.Results[i]
			r.Title, r.Scope, r.Season, r.Episode = t.name, t.key.Scope, t.key.Season, t.key.Episode
			if t.key.TMDBID > 0 {
				r.TMDBID = &t.key.TMDBID
			}
			r.Outcome, r.Items = notRun, []withdrawItem{}
			if req.command == "withdraw" {
				r.WithdrawalTotals = &WithdrawalTotals{}
				if req.saved {
					r.loadItems(i, t.plan, nil)
				}
			}
		}
	}
	dir := resolveDataDir(global)
	dbPath := filepath.Join(dir, "registry.db")
	st, err := store.OpenReadOnly(dbPath)
	if err != nil {
		return registryReadError(err)
	}
	guard, err := req.preflight(ctx, global, st, run)
	closeErr := st.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if req.mode != withdrawApply {
		if req.planOut != "" {
			if err := ctx.Err(); err != nil {
				return err
			}
			return req.writePlans()
		}
		return nil
	}

	lock, err := rules.LockDirContext(ctx, dir)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	writer, err := store.OpenExisting(ctx, dbPath)
	if err != nil {
		return err
	}
	defer writer.Close()
	if err := req.checkRegistry(ctx, writer, run, true); err != nil {
		return err
	}
	if req.command == "withdraw" {
		if err := req.checkPlans(ctx, writer, guard, run); err != nil {
			return err
		}
	}
	for i := range req.targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		if guard != nil {
			if err := guard.Check(); err != nil {
				return err
			}
		}
		t, r := &req.targets[i], &run.Results[i]
		err = t.resolve(ctx, writer)
		if err == nil {
			if req.command == "restore" {
				err = t.restore(ctx, writer, r)
			} else {
				err = t.apply(ctx, writer, guard, r)
			}
		}
		var problem *withdrawProblem
		if errors.As(err, &problem) {
			r.setProblem(failed, problem)
		} else if err != nil {
			r.Outcome, r.ReasonCode = failed, "batch_stopped"
			return err
		}
	}
	return nil
}

func (req *withdrawRequest) preflight(ctx context.Context, global *globalOptions, st *store.Store, run *withdrawRun) (*libraryfile.RootGuard, error) {
	if req.mode == withdrawList {
		return nil, req.list(ctx, st, run)
	}
	if err := req.checkRegistry(ctx, st, run, false); err != nil {
		return nil, err
	}
	if req.command == "restore" {
		if req.mode == withdrawPreview {
			for i := range req.targets {
				t, r := &req.targets[i], &run.Results[i]
				r.Outcome, r.ReasonCode, r.Message = planned, "ok", "Would lift this marker without recreating files"
				if t.marker.ID == 0 {
					r.Outcome, r.ReasonCode, r.Message = unchanged, withdrawStatusRemoveMissing, "No marker in this scope"
				}
				r.showRemaining(t.title, t.markers, t.marker.ID, true)
			}
		}
		return nil, nil
	}
	if req.mediaRoot == "" {
		sources, err := config.LoadSources(resolveSourcesPath(global, ""))
		if err != nil {
			return nil, fmt.Errorf("Cannot read media root configuration. Check sources.yaml or set --media-root: %w", err)
		}
		req.mediaRoot = strings.TrimSpace(sources.FNTv.MediaRoot)
		if req.mediaRoot == "" {
			return nil, errors.New("Set --media-root or fntv.media_root")
		}
	}
	guard, err := libraryfile.NewRootGuard(req.mediaRoot)
	if err != nil {
		if req.saved && !errors.Is(err, os.ErrPermission) {
			return nil, &withdrawUsageError{code: withdrawStatusRootChange, err: err}
		}
		return nil, err
	}
	if req.saved {
		return guard, req.checkPlans(ctx, st, guard, run)
	}
	for i := range req.targets {
		t, r := &req.targets[i], &run.Results[i]
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := guard.Check(); err != nil {
			return nil, err
		}
		items, warnings, err := t.scan(ctx, st, guard, req.storedRoot, req.note)
		if err != nil {
			return nil, err
		}
		run.warnings = append(run.warnings, warnings...)
		r.loadItems(i, t.plan, items)
		if req.mode == withdrawPreview {
			r.preview(t.marker.ID != 0)
		}
	}
	return guard, guard.Check()
}

func (req *withdrawRequest) checkRegistry(ctx context.Context, st *store.Store, run *withdrawRun, locked bool) error {
	var rejection error
	for i := range req.targets {
		t, r := &req.targets[i], &run.Results[i]
		if err := ctx.Err(); err != nil {
			return err
		}
		err := t.resolve(ctx, st)
		if t.key.TMDBID > 0 {
			r.TMDBID = &t.key.TMDBID
		}
		if err == nil {
			r.Title, r.MediaType = withdrawalTitleName(t.title), t.title.MediaType
			err = req.checkIntent(ctx, st, t, locked)
		}
		if err == nil {
			continue
		}
		var problem *withdrawProblem
		if !errors.As(err, &problem) {
			return err
		}
		r.setProblem(notRun, problem)
		if rejection == nil {
			rejection = err
		}
	}
	return rejection
}

func (t *withdrawTarget) resolve(ctx context.Context, st *store.Store) error {
	var title *registry.Title
	if t.name != "" {
		matches, err := st.ListTitlesMatching(ctx, []string{t.name}, 0)
		if err != nil {
			return err
		}
		for i := range matches {
			m := &matches[i]
			if m.TMDBID <= 0 || (!strings.EqualFold(derefString(m.NameZH), t.name) && !strings.EqualFold(derefString(m.NameEN), t.name)) {
				continue
			}
			if title != nil {
				return targetProblem("title_ambiguous", "Ambiguous title. Use a TMDB ID")
			}
			title = m
		}
		if title == nil {
			return targetProblem("title_not_found", fmt.Sprintf("No registered title named %q", t.name))
		}
		if t.key.TMDBID != 0 && title.TMDBID != t.key.TMDBID {
			return targetProblem("title_changed", "Title match changed. Preview again")
		}
		t.key.TMDBID = title.TMDBID
	} else {
		var err error
		title, err = st.GetTitle(ctx, t.key.TMDBID)
		if errors.Is(err, store.ErrNotFound) {
			return &withdrawProblem{"title_not_found", fmt.Errorf("Unregistered tmdb_id=%d: %w", t.key.TMDBID, err)}
		}
		if err != nil {
			return err
		}
	}
	if t.mediaType != "" && t.mediaType != title.MediaType {
		return targetProblem("media_type_mismatch", "Media type differs from registry")
	}
	if title.MediaType != "tv" && title.MediaType != "movie" || t.key.Scope == registry.WithdrawalScopeEpisode && title.MediaType != "tv" {
		return targetProblem("invalid_scope", "Invalid registered type or unsupported episode operation")
	}
	if t.title != nil && (t.title.MediaType != title.MediaType || withdrawalTitleName(t.title) != withdrawalTitleName(title)) {
		return targetProblem("title_changed", "Title record changed. Preview again")
	}
	t.title = title
	return nil
}

func (req *withdrawRequest) checkIntent(ctx context.Context, st *store.Store, t *withdrawTarget, locked bool) error {
	if req.command == "withdraw" && (req.saved || locked) {
		p := &t.plan
		id, err := st.CheckWithdrawalIntent(ctx, t.key, p.IntentID, p.ApprovedActiveID, p.ApprovedRestoredID)
		t.marker.ID = id
		return intentProblem(err)
	}
	markers, err := st.ListWithdrawals(ctx, t.key.TMDBID)
	if err != nil {
		return err
	}
	var current registry.Withdrawal
	for i := range markers {
		if markers[i].Key() == t.key {
			current = markers[i]
			break
		}
	}
	if locked && current.ID != t.marker.ID {
		return targetProblem(withdrawStatusIntentConflict, "Withdrawal marker changed. Preview again")
	}
	t.marker = current
	if req.command == "withdraw" {
		t.plan.ApprovedActiveID = current.ID
		t.plan.ApprovedRestoredID, err = st.LatestRestoredWithdrawalID(ctx, t.key.TMDBID, t.key.Scope, t.key.Season, t.key.Episode)
		return err
	}
	t.markers = markers
	return nil
}

func (t *withdrawTarget) restore(ctx context.Context, st *store.Store, r *withdrawResult) error {
	if t.marker.ID == 0 {
		r.Outcome, r.ReasonCode, r.Message = unchanged, withdrawStatusRemoveMissing, "No marker in this scope"
	} else {
		if err := ctx.Err(); err != nil {
			return err
		}
		removed, err := st.RestoreWithdrawalChecked(context.WithoutCancel(ctx), t.marker, time.Now().Unix())
		switch {
		case err != nil && !store.IsWithdrawalWriteRefused(err):
			return err
		case err != nil:
			r.setProblem(failed, targetProblem(withdrawStatusRemoveFailed, "Cannot lift marker: "+err.Error()))
		case !removed:
			r.setProblem(failed, targetProblem(withdrawStatusRemoveFailed, "Marker changed and remains in place. Preview again"))
			r.NextAction = "repreview"
		default:
			r.Outcome, r.ReasonCode, r.Message, r.Changed = succeeded, withdrawStatusRemoved, "Lifted marker without recreating files", true
		}
	}
	markers, err := st.ListWithdrawals(context.WithoutCancel(ctx), t.key.TMDBID)
	if err != nil {
		return err
	}
	for i := range markers {
		if markers[i].Key() == t.key && r.Outcome != failed {
			r.setProblem(failed, targetProblem(withdrawStatusRemoveFailed, "Scope still has an active marker. Preview again"))
			r.NextAction = "repreview"
		}
	}
	r.showRemaining(t.title, markers, 0, false)
	return nil
}

func (r *withdrawResult) showRemaining(title *registry.Title, markers []registry.Withdrawal, skipID int64, preview bool) {
	remaining := []withdrawalView{}
	for i := range markers {
		m := &markers[i]
		if m.ID == skipID {
			continue
		}
		remaining = append(remaining, withdrawalViewOf(m, title))
		if r.Scope == registry.WithdrawalScopeEpisode && m.Scope == registry.WithdrawalScopeTitle {
			r.Message += ". The title marker still blocks this episode"
		}
	}
	if r.Scope == registry.WithdrawalScopeTitle && len(remaining) > 0 {
		r.Message += ". Remaining markers still block their scopes"
	}
	if preview {
		r.WouldRemain = &remaining
	} else {
		r.Remaining = &remaining
	}
}

func (req *withdrawRequest) list(ctx context.Context, st *store.Store, run *withdrawRun) error {
	var id int64
	titles := map[int64]*registry.Title{}
	if len(req.targets) > 0 {
		t := &req.targets[0]
		err := t.resolve(ctx, st)
		var problem *withdrawProblem
		if errors.As(err, &problem) {
			return &withdrawUsageError{code: problem.code, err: problem}
		}
		if err != nil {
			return err
		}
		id = t.key.TMDBID
		titles[id] = t.title
	}
	markers, err := st.ListWithdrawals(ctx, id)
	if err != nil {
		return err
	}
	for i := range markers {
		m := &markers[i]
		title, ok := titles[m.TMDBID]
		if !ok {
			title, err = st.GetTitle(ctx, m.TMDBID)
			if errors.Is(err, store.ErrNotFound) {
				run.warnings = append(run.warnings, fmt.Sprintf("Marker has no title record for tmdb_id=%d", m.TMDBID))
				title = &registry.Title{TMDBID: m.TMDBID}
			} else if err != nil {
				return err
			}
			titles[m.TMDBID] = title
		}
		run.markers = append(run.markers, withdrawalViewOf(m, title))
	}
	return nil
}

func withdrawalViewOf(w *registry.Withdrawal, title *registry.Title) withdrawalView {
	key := w.Key()
	return withdrawalView{
		TMDBID: key.TMDBID, MediaType: firstNonEmptyString(derefString(w.MediaType), title.MediaType),
		Scope: key.Scope, Season: key.Season, Episode: key.Episode, Label: withdrawalTitleName(title),
		CreatedAt: w.CreatedAt, Note: derefString(w.Note),
	}
}
