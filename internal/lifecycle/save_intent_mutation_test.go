package lifecycle

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// Schedule the other command once at a real DB-call boundary. All reads and
// writes still go to the fixture's SQLite database.
type saveDuringProtectedMutation struct {
	*store.Store
	path string
	save func()
}

func (s *saveDuringProtectedMutation) ListArtifactsByPath(ctx context.Context, path string) ([]registry.Artifact, error) {
	if path == s.path && s.save != nil {
		save := s.save
		s.save = nil
		save()
	}
	return s.Store.ListArtifactsByPath(ctx, path)
}

func (s *saveDuringProtectedMutation) TransitionTitleWithEvent(ctx context.Context, id int64, to registry.State) (int64, error) {
	if to == registry.StatePruned && s.save != nil {
		save := s.save
		s.save = nil
		save()
	}
	return s.Store.TransitionTitleWithEvent(ctx, id, to)
}

func TestCleanupSerializesIntentWithUnlink(t *testing.T) {
	f := seedSaveIntentCleanupFixture(t)
	ctx := context.Background()
	opts := LibraryCleanupOptions{MediaRoot: f.root}
	_, plan := previewCleanup(t, f.engine(t), opts)
	var intent registry.LocalSaveIntent
	s := &saveDuringProtectedMutation{Store: f.env.st, path: f.protectedStrm, save: func() {
		intent = createTestSaveIntent(t, f.env, f.prunedID, registry.SaveScopeEpisode, intPtr(1), intPtr(2))
	}}
	e := New(s, f.env.rules, WithUserStates(f.env.aux), WithArtifacts(f.env.aux), WithSourceRows(f.env.aux))
	applyCleanup(t, e, opts, plan)
	if intent.State != registry.SaveIntentActive {
		t.Fatalf("save did not run: %+v", intent)
	}
	rows, err := f.env.st.ListArtifactsByPath(ctx, f.protectedStrm)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.protectedStrm); os.IsNotExist(err) {
		t.Fatalf("enable committed before unlink: intent=%s retained_rows=%d file_missing=true", intent.State, len(rows))
	} else if err != nil {
		t.Fatal(err)
	}
}

func TestPruneSerializesIntentWithStateTransition(t *testing.T) {
	env := newTestEnv(t, enabledPruneRules)
	const id = 8503
	seedStaleSaveIntentTitle(t, env, id)
	var intent registry.LocalSaveIntent
	s := &saveDuringProtectedMutation{Store: env.st, save: func() {
		intent = createTestSaveIntent(t, env, id, registry.SaveScopeEpisode, intPtr(1), intPtr(2))
	}}
	e := New(s, env.rules, WithUserStates(env.aux), WithArtifacts(env.aux), WithSourceRows(env.aux))
	if _, err := e.PruneStale(context.Background()); err != nil {
		t.Fatal(err)
	}
	if intent.State != registry.SaveIntentActive {
		t.Fatalf("save did not run: %+v", intent)
	}
	if state := env.state(t, id); state != registry.StateStale {
		t.Fatalf("enable committed before state transition: intent=%s title=%s", intent.State, state)
	}
}

type planOnlyBTAdapter struct{ download.BTDownloader }

func (planOnlyBTAdapter) Capabilities() download.Capabilities {
	return download.Capabilities{Submit: true, Inspect: true, ListFiles: true}
}

type sufficientTestSpace struct{}

func (sufficientTestSpace) Check(context.Context, string, download.CapacityPolicy) (download.CapacityResult, error) {
	return download.CapacityResult{Sufficient: true}, nil
}

func newRepairTestPlanner(t *testing.T, env *testEnv, root string) *download.Runner {
	t.Helper()
	r, err := download.New(download.Config{Policy: env.rules, Store: env.st, Adapter: planOnlyBTAdapter{}, Capacity: sufficientTestSpace{}, AdapterKind: "bt", AdapterInstanceID: "review", MediaRoot: root, PrivateDir: t.TempDir(), StagingDir: t.TempDir(), LockDir: t.TempDir(), SavePath: t.TempDir(), Category: "review"})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestLibraryReconcileKeepsDisabledRepairEvidence(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "routing:\n  - action: download\n    prefer: [bt]\n    target_quality: 1080p\ndownload:\n  auto: true\n  kinds: [bt]\n  repair: {auto_redownload: false}\n")
	root := t.TempDir()
	const id = 8504
	env.seedTitle(t, id, registry.StateAvailable, "Review")
	title := env.titleOf(t, id)
	env.seedEpisode(t, id, 1, 1, "materialized")
	episode, err := env.st.GetEpisode(ctx, id, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	episode.AirDate = stringPtr("20200101")
	if err := env.st.UpsertEpisode(ctx, &episode); err != nil {
		t.Fatal(err)
	}
	createTestSaveIntent(t, env, id, registry.SaveScopeEpisode, intPtr(1), intPtr(1))
	strm := expectedStrm(t, root, title, 1, 1)
	writeFile(t, strm, stableStrm(id, 1, 1))
	env.seedEpisodeArtifact(t, id, 1, 1, strm, "strm")
	env.seedEpisodeArtifact(t, id, 1, 1, filepath.Join(filepath.Dir(strm), "Review S01E01.1080p.mkv"), "mp4")
	r := newRepairTestPlanner(t, env, root)
	before, err := r.PlanTitle(ctx, time.Now(), id)
	if err != nil || len(before.Created) != 0 || len(before.Skipped) != 1 || before.Skipped[0].Reason != "repair_disabled" {
		t.Fatalf("control=%+v err=%v", before, err)
	}
	if _, err = env.newEngine().ReconcileLibrary(ctx, LibraryRepairOptions{Apply: true, MediaRoot: root}); err != nil {
		t.Fatal(err)
	}
	after, err := r.PlanTitle(ctx, time.Now(), id)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Created) > 0 {
		t.Fatalf("unchanged auto_redownload=false; pre_reconcile=%s post_reconcile_created=%d", before.Skipped[0].Reason, len(after.Created))
	}
}

func TestDownloadPlanUsesSyncedFavoriteWithExplicitIntent(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "routing:\n  - when: {favorited: true}\n    action: download\n    prefer: [bt]\n    target_quality: 1080p\ndownload:\n  auto: true\n  kinds: [bt]\n")
	const id = 8505
	env.seedTitle(t, id, registry.StateAvailable, "Favorite")
	env.seedEpisode(t, id, 1, 1, "sourced")
	episode, err := env.st.GetEpisode(ctx, id, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	episode.AirDate = stringPtr("20200101")
	if err := env.st.UpsertEpisode(ctx, &episode); err != nil {
		t.Fatal(err)
	}
	env.putUserState(t, id, boolPtr(true), nil, nil)
	createTestSaveIntent(t, env, id, registry.SaveScopeEpisode, intPtr(1), intPtr(1))
	us, found, err := env.aux.GetUserState(ctx, id)
	if err != nil || !found || us.Favorited == nil || !env.rules.RouteFor(env.titleOf(t, id), *us.Favorited, rules.RouteAuto).Download {
		t.Fatalf("expected route with synced favorite to permit download")
	}
	plan, err := newRepairTestPlanner(t, env, t.TempDir()).PlanTitle(ctx, time.Now(), id)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Created) != 1 {
		t.Fatalf("explicit intent, synced favorite and matching route; created=%d skipped=%+v errors=%v", len(plan.Created), plan.Skipped, plan.Errors)
	}
}
