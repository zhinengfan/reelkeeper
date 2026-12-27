package lifecycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

const btPermitRules = `match:
  auto_accept_score: 0.85
routing:
  - when: {}
    action: download
    prefer: [bt]
download:
  auto: true
  kinds: [bt]
lifecycle:
  prune:
    enabled: false
`

type fixtureReports struct {
	reports map[int64]download.PlanReport
	errs    map[int64]error
	calls   []int64
}

func (p *fixtureReports) ReportForTitle(tmdbID int64) (download.PlanReport, error) {
	p.calls = append(p.calls, tmdbID)
	if err := p.errs[tmdbID]; err != nil {
		return download.PlanReport{}, err
	}
	if report, ok := p.reports[tmdbID]; ok {
		return report, nil
	}
	return download.PlanReport{}, nil
}

func (p *fixtureReports) count(tmdbID int64) int {
	count := 0
	for _, id := range p.calls {
		if id == tmdbID {
			count++
		}
	}
	return count
}

func queuedReport(tmdbID int64) download.PlanReport {
	return download.PlanReport{
		Considered: 1,
		Created: []registry.DownloadJob{{
			TMDBID: tmdbID, MediaType: "tv", Season: intPtr(1), Episode: intPtr(1),
			State: registry.JobRequested,
		}},
	}
}

// intentAwarePlanner stands in for the planner's save-mode gate: only an
// explicit "on" intent is allowed to create a job. Favorite-only, off,
// follow_favorite, paused and canceled all return an empty report.
type intentAwarePlanner struct {
	allowed map[int64]bool
	calls   []int64
}

func (p *intentAwarePlanner) ReportForTitle(tmdbID int64) (download.PlanReport, error) {
	p.calls = append(p.calls, tmdbID)
	if p.allowed[tmdbID] {
		return queuedReport(tmdbID), nil
	}
	return download.PlanReport{}, nil
}

func (p *intentAwarePlanner) count(tmdbID int64) int {
	count := 0
	for _, id := range p.calls {
		if id == tmdbID {
			count++
		}
	}
	return count
}

func failMaterializer(t *testing.T) Materializer {
	t.Helper()
	return MaterializerFunc(func(context.Context, MaterializeRequest) (*MaterializeResult, error) {
		t.Fatal("the materializer must not be called for a BT landing decision")
		return nil, nil
	})
}

func seedBTSource(t *testing.T, env *testEnv, tmdbID int64, season, episode int) {
	t.Helper()
	locator := "magnet:?xt=urn:btih:" + strings.Repeat("a", 40)
	if _, err := env.st.UpsertSource(context.Background(), &registry.Source{
		TMDBID: int64Ptr(tmdbID), Season: intPtr(season), Episode: intPtr(episode),
		Kind: stringPtr("bt"), Locator: &locator, Alive: boolPtr(true),
	}); err != nil {
		t.Fatal(err)
	}
}

func writeRealArtifact(t *testing.T, env *testEnv, tmdbID int64, season, episode int, path, kind string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("real local episode"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := env.st.WriteArtifact(context.Background(), &registry.Artifact{
		TMDBID: int64Ptr(tmdbID), Season: intPtr(season), Episode: intPtr(episode),
		Path: stringPtr(path), Kind: stringPtr(kind),
	}); err != nil {
		t.Fatal(err)
	}
}

func TestBTSourcedWithPlannerQueuesAndStaysSourced(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, btPermitRules)
	env.seedTitle(t, 700, registry.StateSourced, "BT剧")
	seedBTSource(t, env, 700, 1, 1)

	planner := &fixtureReports{reports: map[int64]download.PlanReport{700: queuedReport(700)}}
	engine := env.newEngine(WithLandingReports(planner))

	step, err := engine.Advance(ctx, 700)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if step.Action != ActionNoop || step.To != registry.StateSourced || step.Reason != ReasonDownloadQueued {
		t.Fatalf("step = %+v, want same-state download_queued", step)
	}
	if !strings.Contains(step.Detail, "download queued=1 waiting=0") {
		t.Fatalf("detail = %q, want the queued/waiting counts", step.Detail)
	}
	if got := env.state(t, 700); got != registry.StateSourced {
		t.Fatalf("state = %s, want Sourced", got)
	}
	if planner.count(700) != 1 {
		t.Fatalf("planner calls = %d, want 1", planner.count(700))
	}

	// The next round sees the active job: no second job, and still Sourced.
	planner.reports[700] = download.PlanReport{
		Considered: 1,
		Skipped:    []download.PlanSkip{{TMDBID: 700, Season: 1, Episode: 1, Reason: "active_job"}},
	}
	step, err = engine.Advance(ctx, 700)
	if err != nil {
		t.Fatalf("second Advance: %v", err)
	}
	if step.To != registry.StateSourced || step.Reason != ReasonExistingTask {
		t.Fatalf("second step = %+v, want same-state existing_task", step)
	}
	if got := env.state(t, 700); got != registry.StateSourced {
		t.Fatalf("state = %s, want Sourced while a job is active", got)
	}
	t.Logf("fake planner calls for title 700: %d (one per Advance)", planner.count(700))
	if planner.count(700) != 2 {
		t.Fatalf("planner calls = %d, want 2 (once per round)", planner.count(700))
	}
}

func TestBTSourcedWithoutPlannerKeepsChannelUnsupported(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, btPermitRules)
	env.seedTitle(t, 701, registry.StateSourced, "无 planner 的 BT")
	seedBTSource(t, env, 701, 1, 1)

	engine := env.newEngine(WithMaterializer(failMaterializer(t)))
	step, err := engine.Advance(ctx, 701)
	if err == nil || !errors.Is(err, ErrNoLandingReport) {
		t.Fatalf("Advance error = %v, want ErrNoLandingReport", err)
	}
	if step.Reason != ReasonChannelUnsupported {
		t.Fatalf("step = %+v, want channel_unsupported", step)
	}
	if got := env.state(t, 701); got != registry.StateSourced {
		t.Fatalf("state = %s, want Sourced", got)
	}
}

func TestBTSourcedWithoutSaveIntentKeepsChannelUnsupported(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, btPermitRules)
	env.seedTitle(t, 702, registry.StateSourced, "无保存意图")
	seedBTSource(t, env, 702, 1, 1)

	planner := &fixtureReports{}
	engine := env.newEngine(WithMaterializer(failMaterializer(t)), WithLandingReports(planner))
	step, err := engine.Advance(ctx, 702)
	if err == nil || !errors.Is(err, ErrNoLandingReport) {
		t.Fatalf("Advance error = %v, want ErrNoLandingReport", err)
	}
	if step.Reason != ReasonChannelUnsupported {
		t.Fatalf("step = %+v, want channel_unsupported when no intent covers the title", step)
	}
	if planner.count(702) != 1 {
		t.Fatalf("planner calls = %d, want 1", planner.count(702))
	}
}

func TestBTSourcedMaterializesWhenEveryEpisodeHasALocalFile(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, btPermitRules)
	env.seedTitle(t, 703, registry.StateSourced, "已落地BT")
	seedBTSource(t, env, 703, 1, 1)
	path := filepath.Join(env.dir, "media", "已落地BT (2020)", "已落地BT S01E01.mkv")
	writeRealArtifact(t, env, 703, 1, 1, path, "mp4")

	planner := &fixtureReports{}
	engine := env.newEngine(WithMaterializer(failMaterializer(t)), WithLandingReports(planner))
	step, err := engine.Advance(ctx, 703)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if step.To != registry.StateMaterialized || step.Action != ActionMaterialize {
		t.Fatalf("step = %+v, want Sourced→Materialized", step)
	}
	if !strings.Contains(step.Detail, "registered local file") {
		t.Fatalf("detail = %q, want the local-file evidence", step.Detail)
	}
	if got := env.state(t, 703); got != registry.StateMaterialized {
		t.Fatalf("state = %s, want Materialized", got)
	}
}

func TestSavePlansQueuedJobsPreserveAvailableAndWatching(t *testing.T) {
	ctx := context.Background()

	t.Run("Available stays Available", func(t *testing.T) {
		env := newTestEnv(t, defaultRules)
		env.seedTitle(t, 710, registry.StateAvailable, "可播剧")
		env.putUserState(t, 710, boolPtr(true), intPtr(1), int64Ptr(time.Now().Unix()))
		planner := &fixtureReports{reports: map[int64]download.PlanReport{710: queuedReport(710)}}
		engine := env.newEngine(WithLandingReports(planner))

		step, err := engine.Advance(ctx, 710)
		if err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if step.To != registry.StateAvailable || step.Reason != ReasonDownloadQueued {
			t.Fatalf("step = %+v, want same-state download_queued", step)
		}
		if !strings.Contains(step.Detail, "download queued=1 waiting=0") {
			t.Fatalf("detail = %q, want queued counts", step.Detail)
		}
		if got := env.state(t, 710); got != registry.StateAvailable {
			t.Fatalf("state = %s, want Available", got)
		}
		t.Logf("fake planner calls for Available title 710: %d", planner.count(710))
	})

	t.Run("Watching stays Watching even with a complete watched count", func(t *testing.T) {
		env := newTestEnv(t, defaultRules)
		env.seedTitle(t, 711, registry.StateWatching, "观看剧")
		env.putUserState(t, 711, boolPtr(true), intPtr(8), int64Ptr(time.Now().Unix()))
		planner := &fixtureReports{reports: map[int64]download.PlanReport{711: queuedReport(711)}}
		engine := env.newEngine(
			WithEpisodeTotal(func(context.Context, *registry.Title) (int, error) { return 8, nil }),
			WithLandingReports(planner),
		)

		step, err := engine.Advance(ctx, 711)
		if err != nil {
			t.Fatalf("Advance: %v", err)
		}
		if step.To != registry.StateWatching || step.Reason != ReasonDownloadQueued {
			t.Fatalf("step = %+v, want same-state download_queued", step)
		}
		if got := env.state(t, 711); got != registry.StateWatching {
			t.Fatalf("state = %s, want Watching", got)
		}
		t.Logf("fake planner calls for Watching title 711: %d", planner.count(711))
	})
}

func TestSavePlanErrorsSurfaceWithoutChangingStateDecision(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 720, registry.StateAvailable, "规划出错")
	env.putUserState(t, 720, boolPtr(true), intPtr(2), int64Ptr(time.Now().Unix()))
	planner := &fixtureReports{errs: map[int64]error{720: errors.New("planner boom")}}
	engine := env.newEngine(WithLandingReports(planner))

	step, err := engine.Advance(ctx, 720)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if step.To != registry.StateWatching || step.Action != ActionWatch {
		t.Fatalf("step = %+v, want the original Available→Watching decision", step)
	}
	if !strings.Contains(step.Detail, "planner boom") {
		t.Fatalf("detail = %q, want the planning error", step.Detail)
	}
	if got := env.state(t, 720); got != registry.StateWatching {
		t.Fatalf("state = %s, want Watching", got)
	}
	t.Logf("fake planner calls for error title 720: %d", planner.count(720))
}

func TestSavePlansOnlyForExplicitOnIntent(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		tmdbID  int64
		label   string
		allowed bool
	}{
		{730, "on", true},
		{731, "off", false},
		{732, "follow_favorite", false},
		{733, "paused", false},
		{734, "canceled", false},
	}
	planner := &intentAwarePlanner{allowed: map[int64]bool{}}
	for _, tc := range cases {
		planner.allowed[tc.tmdbID] = tc.allowed
		env := newTestEnv(t, defaultRules)
		env.seedTitle(t, tc.tmdbID, registry.StateAvailable, "意图"+tc.label)
		env.putUserState(t, tc.tmdbID, boolPtr(true), nil, nil)
		engine := env.newEngine(WithLandingReports(planner))
		step, err := engine.Advance(ctx, tc.tmdbID)
		if err != nil {
			t.Fatalf("%s Advance: %v", tc.label, err)
		}
		queued := step.Reason == ReasonDownloadQueued
		if queued != tc.allowed {
			t.Fatalf("%s: queued=%t, want %t (step %+v)", tc.label, queued, tc.allowed, step)
		}
		if got := env.state(t, tc.tmdbID); got != registry.StateAvailable {
			t.Fatalf("%s state = %s, want Available", tc.label, got)
		}
		t.Logf("fake planner calls for %s title %d: %d", tc.label, tc.tmdbID, planner.count(tc.tmdbID))
		if planner.count(tc.tmdbID) != 1 {
			t.Fatalf("%s planner calls = %d, want 1", tc.label, planner.count(tc.tmdbID))
		}
	}
}

func TestLandingRequiresRegisteredLocalVideoKindForMKV(t *testing.T) {
	const id = 799
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, id, registry.StateSourced, "本地视频")
	env.seedCoordSource(t, id, "bt", "fixture", 1, 1, 10)
	reports := &fixtureReports{reports: map[int64]download.PlanReport{id: {Considered: 1}}}
	engine := env.newEngine(WithLandingReports(reports))

	row := registry.Artifact{
		TMDBID: int64Ptr(id), Season: intPtr(1), Episode: intPtr(1),
		Path: stringPtr(filepath.Join(env.dir, "unknown.mkv")), Format: stringPtr("mkv"),
	}
	writeFile(t, *row.Path, "fixture")
	if err := env.st.WriteArtifact(ctx, &row); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(env.dir, "S01E01.mkv")
	writeFile(t, path, "fixture")
	if step, err := engine.Advance(ctx, id); err != nil || step.Reason != ReasonDownloadWaiting || env.state(t, id) != registry.StateSourced {
		t.Fatalf("missing kind or unregistered file counted as landed: step=%+v err=%v", step, err)
	}

	row.Path, row.Kind = &path, stringPtr(" Mp4 ")
	if err := env.st.WriteArtifact(ctx, &row); err != nil {
		t.Fatal(err)
	}
	if step, err := engine.Advance(ctx, id); err != nil || step.To != registry.StateMaterialized || env.state(t, id) != registry.StateMaterialized {
		t.Fatalf("registered MKV did not land: step=%+v err=%v", step, err)
	}
}

func TestLandingRequiresVerifiedEpisodeFile(t *testing.T) {
	for _, kind := range []string{"pan", "bt"} {
		for _, tc := range []struct {
			name, ext, artifactKind string
			unscoped                bool
			change                  func(string) error
		}{
			{"title-level source", ".mkv", "mp4", true, nil},
			{"stream", ".strm", "strm", false, nil},
			{"mislabeled stream", ".strm", "mp4", false, nil},
			{"stream with video extension", ".mp4", "strm", false, nil},
			{"unknown registered kind", ".mkv", "other", false, nil},
			{"missing file", ".mp4", "mp4", false, os.Remove},
			{"empty file", ".mp4", "mp4", false, func(path string) error { return os.Truncate(path, 0) }},
			{"directory", ".mp4", "mp4", false, func(path string) error {
				if err := os.Remove(path); err != nil {
					return err
				}
				return os.Mkdir(path, 0o700)
			}},
			{"symlink", ".mp4", "mp4", false, func(path string) error {
				if err := os.Rename(path, path+".target"); err != nil {
					return err
				}
				return os.Symlink(path+".target", path)
			}},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				const id = 800
				env := newTestEnv(t, defaultRules)
				env.seedTitle(t, id, registry.StateSourced, "核对文件")
				if tc.unscoped {
					env.seedSource(t, id, kind, "private", 10)
				} else {
					env.seedCoordSource(t, id, kind, "private", 1, 1, 10)
				}
				path := filepath.Join(env.dir, "S01E01"+tc.ext)
				writeRealArtifact(t, env, id, 1, 1, path, tc.artifactKind)
				if tc.change != nil {
					if err := tc.change(path); err != nil {
						t.Fatal(err)
					}
				}
				writeRealArtifact(t, env, id, 1, 2, filepath.Join(env.dir, "S01E02.mkv"), "mp4")
				reports := &fixtureReports{reports: map[int64]download.PlanReport{id: {Considered: 1}}}
				engine := env.newEngine(WithLandingReports(reports), WithMaterializer(failMaterializer(t)))
				step, err := engine.Advance(ctx, id)
				if err != nil || step.Reason != ReasonDownloadWaiting || step.To != registry.StateSourced || env.state(t, id) != registry.StateSourced {
					t.Fatalf("unverified file counted as landed: step=%+v err=%v", step, err)
				}
				rows, err := env.aux.ListArtifactsByTitle(ctx, id)
				if err != nil || len(rows) != 2 {
					t.Fatalf("expected both original artifacts to remain, got %v err=%v", rows, err)
				}
			})
		}
	}
}

func TestMaterializeScopeLocalFirstAndConflicts(t *testing.T) {
	ctx := context.Background()

	t.Run("registered local file suppresses a strm", func(t *testing.T) {
		env := newTestEnv(t, defaultRules)
		env.seedTitle(t, 810, registry.StateSourced, "本地优先")
		sources := []registry.Source{{Kind: stringPtr("cms"), Season: intPtr(1), Episode: intPtr(1)}}
		path := filepath.Join(env.dir, "media", "本地优先 S01E01.mkv")
		writeRealArtifact(t, env, 810, 1, 1, path, "mp4")

		title, err := env.st.GetTitle(ctx, 810)
		if err != nil {
			t.Fatal(err)
		}
		pending, existing, withdrawn, conflicts, err := env.newEngine().materializeScope(ctx, title, sources)
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) != 0 || len(withdrawn) != 0 || len(conflicts) != 0 {
			t.Fatalf("pending=%+v withdrawn=%+v conflicts=%+v, want all empty", pending, withdrawn, conflicts)
		}
		if len(existing) != 1 || existing[0] != (EpisodeRef{Season: 1, Episode: 1}) {
			t.Fatalf("existing = %+v, want S01E01", existing)
		}
	})

	t.Run("missing artifact file is reported as a conflict", func(t *testing.T) {
		env := newTestEnv(t, defaultRules)
		env.seedTitle(t, 811, registry.StateSourced, "文件缺失")
		sources := []registry.Source{{Kind: stringPtr("cms"), Season: intPtr(1), Episode: intPtr(1)}}
		missing := filepath.Join(env.dir, "media", "文件缺失 S01E01.mkv")
		if err := env.st.WriteArtifact(ctx, &registry.Artifact{
			TMDBID: int64Ptr(811), Season: intPtr(1), Episode: intPtr(1),
			Path: stringPtr(missing), Kind: stringPtr("mp4"),
		}); err != nil {
			t.Fatal(err)
		}

		title, err := env.st.GetTitle(ctx, 811)
		if err != nil {
			t.Fatal(err)
		}
		pending, existing, _, conflicts, err := env.newEngine().materializeScope(ctx, title, sources)
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) != 0 || len(existing) != 0 {
			t.Fatalf("pending=%+v existing=%+v, want neither: no duplicate strm over the registered path", pending, existing)
		}
		if len(conflicts) != 1 || conflicts[0].Episode != (EpisodeRef{Season: 1, Episode: 1}) ||
			conflicts[0].Reason != "artifact_file_missing" || conflicts[0].Path != missing {
			t.Fatalf("conflicts = %+v, want the missing S01E01 artifact", conflicts)
		}
		if !strings.Contains(conflictSummary(conflicts), missing) {
			t.Fatalf("conflict summary = %q, want the path to be queryable", conflictSummary(conflicts))
		}
	})

	t.Run("CMS requires explicit coordinates", func(t *testing.T) {
		env := newTestEnv(t, defaultRules)
		env.seedTitle(t, 812, registry.StateSourced, "旧坐标")
		sources := []registry.Source{{Kind: stringPtr("cms")}}
		title, err := env.st.GetTitle(ctx, 812)
		if err != nil {
			t.Fatal(err)
		}
		pending, _, _, _, err := env.newEngine().materializeScope(ctx, title, sources)
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) != 0 {
			t.Fatalf("pending = %+v, want none without coordinates", pending)
		}
	})

	t.Run("withdrawal split is unchanged", func(t *testing.T) {
		env := newTestEnv(t, defaultRules)
		env.seedTitle(t, 813, registry.StateSourced, "撤下集")
		sources := []registry.Source{
			{Kind: stringPtr("cms"), Season: intPtr(1), Episode: intPtr(1)},
			{Kind: stringPtr("cms"), Season: intPtr(1), Episode: intPtr(2)},
		}
		now := time.Now().Unix()
		note := "撤下一集"
		if _, _, err := env.st.AddWithdrawal(ctx, registry.Withdrawal{
			TMDBID: 813, Scope: registry.WithdrawalScopeEpisode, Season: intPtr(1), Episode: intPtr(1),
			Note: &note, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		title, err := env.st.GetTitle(ctx, 813)
		if err != nil {
			t.Fatal(err)
		}
		pending, _, withdrawn, _, err := env.newEngine().materializeScope(ctx, title, sources)
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) != 1 || pending[0].Episode != 2 {
			t.Fatalf("pending = %+v, want only E02", pending)
		}
		if len(withdrawn) != 1 || withdrawn[0].Episode != 1 {
			t.Fatalf("withdrawn = %+v, want only E01", withdrawn)
		}
	})
}

func TestLandingReportForEachSaveChannel(t *testing.T) {
	for _, kind := range []string{"pan", "bt"} {
		t.Run(kind, func(t *testing.T) {
			const id = 771
			ctx := context.Background()
			env := newTestEnv(t, `routing:
  - purpose: save
    grant: intent
    when: {}
    action: download
    prefer: [pan, bt]
  - purpose: play
    when: {}
    prefer: [cms]
download:
  auto: true
  kinds: [pan, bt]
`)
			env.seedTitle(t, id, registry.StateSourced, "两集")
			for _, episode := range []int{1, 2} {
				env.seedCoordSource(t, id, kind, "private-source", 2, episode, 10)
			}
			reports := &fixtureReports{reports: map[int64]download.PlanReport{}, errs: map[int64]error{}}
			engine := env.newEngine(WithLandingReports(reports), WithMaterializer(failMaterializer(t)))
			advance := func(report download.PlanReport, wantState registry.State, reason, contains string, failed bool) {
				t.Helper()
				reports.reports[id] = report
				before := reports.count(id)
				step, err := engine.Advance(ctx, id)
				if (err != nil) != failed || step.To != wantState || env.state(t, id) != wantState ||
					step.Reason != reason || !strings.Contains(step.Detail, contains) || strings.Contains(step.Detail, "private-source") {
					t.Fatalf("step=%+v err=%v, want %s %q containing %q", step, err, wantState, reason, contains)
				}
				if reports.count(id) != before+1 {
					t.Fatal("expected one lookup of the shared report")
				}
			}
			advance(queuedReport(id), registry.StateSourced, ReasonDownloadQueued, "queued=1", false)
			advance(download.PlanReport{Waiting: []download.PlanWait{{TMDBID: id, Season: 2, Episode: 2, Reason: "capacity", JobID: 42}}}, registry.StateSourced, ReasonDownloadQueued, "capacity", false)
			reports.errs[id] = errors.New("report offline")
			advance(download.PlanReport{}, registry.StateSourced, ReasonFailed, "report offline", true)
			delete(reports.errs, id)
			advance(download.PlanReport{Errors: []string{"executor unavailable"}}, registry.StateSourced, ReasonFailed, "executor unavailable", true)
			writeRealArtifact(t, env, id, 2, 1, filepath.Join(env.dir, "S02E01.mkv"), "mp4")
			writeRealArtifact(t, env, id, 1, 2, filepath.Join(env.dir, "S01E02.mkv"), "mp4")
			writeRealArtifact(t, env, id, 2, 2, filepath.Join(env.dir, "S02E02.strm"), "strm")
			waiting := download.PlanReport{Considered: 2, Skipped: []download.PlanSkip{
				{TMDBID: id, Season: 2, Episode: 1, Reason: "local_present"},
				{TMDBID: id, Season: 2, Episode: 2, Reason: "episode_dates_missing"},
			}}
			advance(waiting, registry.StateSourced, ReasonDownloadWaiting, "episode_dates_missing", false)
			advance(waiting, registry.StateSourced, ReasonDownloadWaiting, "S02E02", false)
			writeRealArtifact(t, env, id, 2, 2, filepath.Join(env.dir, "S02E02.mp4"), "mp4")
			advance(download.PlanReport{Skipped: []download.PlanSkip{{TMDBID: id, Reason: "active_job"}}},
				registry.StateSourced, ReasonExistingTask, "active", false)
			advance(download.PlanReport{}, registry.StateMaterialized, "", "registered local file", false)
		})
	}
}

func TestCMSPlaybackSurvivesHigherPrioritySaveRows(t *testing.T) {
	for _, kind := range []string{"pan", "bt"} {
		t.Run(kind, func(t *testing.T) {
			const id = 772
			env := newTestEnv(t, `routing:
  - when: {}
    action: download
    prefer: [pan, bt, cms]
download:
  auto: true
  kinds: [pan, bt]
`)
			env.seedTitle(t, id, registry.StateSourced, "混合来源")
			env.seedCoordSource(t, id, kind, "private", 1, 1, 100)
			env.seedCoordSource(t, id, "cms", "demo|12", 1, 1, 10)
			reports := &fixtureReports{errs: map[int64]error{id: errors.New("save failed")}}
			engine := env.newEngine(WithLandingReports(reports), WithMaterializer(MaterializerFunc(func(ctx context.Context, req MaterializeRequest) (*MaterializeResult, error) {
				if len(req.Sources) != 1 || sourceKind(req.Sources[0]) != "cms" || len(req.Episodes) != 1 {
					t.Fatal("playback got non-CMS inputs")
				}
				return &MaterializeResult{Artifacts: []registry.Artifact{{
					Season: intPtr(1), Episode: intPtr(1), Path: stringPtr(filepath.Join(env.dir, "play.strm")), Kind: stringPtr("strm"),
				}}}, nil
			})))
			step, err := engine.Advance(context.Background(), id)
			if err != nil || step.To != registry.StateMaterialized || env.state(t, id) != registry.StateMaterialized {
				t.Fatalf("download blocked playback: %+v err=%v", step, err)
			}
			if reports.count(id) != 0 {
				t.Fatal("CMS playback consulted a save report")
			}
		})
	}
}

type unavailableArtifacts struct{ err error }

func (s unavailableArtifacts) ListArtifactsByTitle(context.Context, int64) ([]registry.Artifact, error) {
	return nil, s.err
}

func TestSaveEvidenceFailureIsVisibleAndRetryable(t *testing.T) {
	const id = 773
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, id, registry.StateSourced, "已有任务")
	env.seedCoordSource(t, id, "bt", "private", 1, 1, 20)
	env.seedCoordSource(t, id, "pan", "private", 1, 1, 30)
	reports := &fixtureReports{reports: map[int64]download.PlanReport{id: {Considered: 1}}}
	failure := errors.New("artifact lookup unavailable")
	engine := env.newEngine(WithLandingReports(reports), WithArtifacts(unavailableArtifacts{failure}))
	step, err := engine.Advance(ctx, id)
	if !errors.Is(err, failure) || step.Reason != ReasonFailed || !strings.Contains(step.Detail, failure.Error()) || env.state(t, id) != registry.StateSourced {
		t.Fatalf("artifact failure was hidden: step=%+v err=%v", step, err)
	}
	reports.reports[id] = download.PlanReport{Skipped: []download.PlanSkip{{TMDBID: id, Reason: "active_job"}}}
	step, err = engine.Advance(ctx, id)
	if err != nil || step.Reason != ReasonExistingTask || step.To != registry.StateSourced {
		t.Fatalf("active job did not suppress local checks: step=%+v err=%v", step, err)
	}
	reports.reports[id] = download.PlanReport{Skipped: []download.PlanSkip{{TMDBID: id, Season: 1, Episode: 1, Reason: "local_present"}}}
	writeRealArtifact(t, env, id, 1, 1, filepath.Join(env.dir, "S01E01.mkv"), "mp4")
	step, err = env.newEngine(WithLandingReports(reports)).Advance(ctx, id)
	if err != nil || step.To != registry.StateMaterialized || reports.count(id) != 3 {
		t.Fatalf("rechecking one episode with two historical sources failed: step=%+v err=%v", step, err)
	}
}

func TestSaveSkipDoesNotHideWatchProgress(t *testing.T) {
	const id = 774
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, id, registry.StateAvailable, "继续观看")
	env.putUserState(t, id, boolPtr(true), intPtr(2), int64Ptr(time.Now().Unix()))
	reports := &fixtureReports{reports: map[int64]download.PlanReport{id: {Skipped: []download.PlanSkip{{TMDBID: id, Reason: "route_permission"}}}}}
	step, err := env.newEngine(WithLandingReports(reports)).Advance(context.Background(), id)
	if err != nil || step.To != registry.StateWatching || !strings.Contains(step.Detail, "route_permission") {
		t.Fatalf("watch progress or save reason lost: step=%+v err=%v", step, err)
	}
}
