package lifecycle

// Owner decision 13: an explicit active save intent protects its files from
// automatic prune and physical cleanup. All fixtures live in temp dirs; no real
// registry, media root or external service is touched.

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func saveIntentRow(tmdbID int64, scope string, season, episode *int, mode, state string, canceledAt *int64) registry.LocalSaveIntent {
	return registry.LocalSaveIntent{
		TMDBID: tmdbID, MediaType: "tv", Scope: scope,
		Season: season, Episode: episode, Mode: mode, State: state,
		TargetQuality: "720p", Revision: 1, CreatedAt: 1, UpdatedAt: 1,
		CanceledAt: canceledAt,
	}
}

func createTestSaveIntent(t *testing.T, env *testEnv, tmdbID int64, scope string, season, episode *int) registry.LocalSaveIntent {
	t.Helper()
	intent, err := env.st.CreateSaveIntent(context.Background(),
		saveIntentRow(tmdbID, scope, season, episode, registry.SaveModeOn, registry.SaveIntentActive, nil))
	if err != nil {
		t.Fatalf("CreateSaveIntent(tmdb=%d scope=%s): %v", tmdbID, scope, err)
	}
	return intent
}

// insertRawSaveIntent writes a row the CLI refuses to create (follow_favorite /
// off / a hand-edited canceled_at) so the coverage gate is tested on the read
// side too, not only through the store's create validation.
func insertRawSaveIntent(t *testing.T, env *testEnv, row registry.LocalSaveIntent) {
	t.Helper()
	db, err := sql.Open("sqlite", registryDSN(filepath.Join(env.dir, "registry.db")))
	if err != nil {
		t.Fatalf("open raw registry: %v", err)
	}
	defer db.Close()
	_, err = db.Exec(`
INSERT INTO local_save_intent
 (tmdb_id, media_type, scope, season, episode, mode, target_quality, state, revision, created_at, updated_at, canceled_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.TMDBID, row.MediaType, row.Scope, row.Season, row.Episode, row.Mode,
		row.TargetQuality, row.State, row.Revision, row.CreatedAt, row.UpdatedAt, row.CanceledAt)
	if err != nil {
		t.Fatalf("insert raw save intent: %v", err)
	}
}

// failingSaveIntentStore makes the narrow capability return an error while all
// other store methods still work. The engine must never treat that as "no
// intent".
type failingSaveIntentStore struct {
	Store
	err error
}

func (s *failingSaveIntentStore) ListTitleSaveIntents(context.Context, int64) ([]registry.LocalSaveIntent, error) {
	return nil, s.err
}

// Keep the other optional cleanup capabilities available so a test reaches the
// intent check instead of stopping at a missing store method.
func (s *failingSaveIntentStore) DeleteArtifactChecked(ctx context.Context, expected registry.Artifact) (bool, error) {
	return s.Store.(artifactDeleter).DeleteArtifactChecked(ctx, expected)
}

func (s *failingSaveIntentStore) ResetEpisodeMaterialized(ctx context.Context, tmdbID int64, season, episode int) (bool, error) {
	return s.Store.(episodeStateCorrector).ResetEpisodeMaterialized(ctx, tmdbID, season, episode)
}

func (env *testEnv) failingEngine(err error) *Engine {
	return New(&failingSaveIntentStore{Store: env.st, err: err}, env.rules,
		WithUserStates(env.aux), WithArtifacts(env.aux), WithSourceRows(env.aux))
}

func seedStaleSaveIntentTitle(t *testing.T, env *testEnv, id int64) string {
	t.Helper()
	env.seedTitle(t, id, registry.StateStale, "保存意图剧")
	path := filepath.Join(t.TempDir(), "tv", "保存意图剧 (2020)", "保存意图剧 S01E02.mp4")
	env.writeArtifact(t, id, path, "mp4", 1)
	env.putUserState(t, id, boolPtr(false), nil, nil)
	return path
}

func TestStalePruneBlockedByActiveSaveIntent(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		scope   string
		season  *int
		episode *int
	}{
		{"title scope", registry.SaveScopeTitle, nil, nil},
		{"season scope", registry.SaveScopeSeason, intPtr(1), nil},
		{"episode scope", registry.SaveScopeEpisode, intPtr(1), intPtr(2)},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, enabledPruneRules)
			id := int64(8300 + i)
			seedStaleSaveIntentTitle(t, env, id)
			createTestSaveIntent(t, env, id, tc.scope, tc.season, tc.episode)

			report, err := env.newEngine().PruneStale(ctx)
			if err != nil {
				t.Fatalf("PruneStale: %v", err)
			}
			if len(report.Marked) != 0 {
				t.Fatalf("marked = %+v, want no Stale→Pruned transition", report.Marked)
			}
			if len(report.Skipped) != 1 || report.Skipped[0].Reason != ReasonSaveIntentProtected {
				t.Fatalf("skipped = %+v, want one %q skip", report.Skipped, ReasonSaveIntentProtected)
			}
			if state := env.state(t, id); state != registry.StateStale {
				t.Fatalf("title %d state = %s, want Stale", id, state)
			}

			// rk auto uses the same predicate: it must reach the same verdict.
			step, err := env.newEngine().Advance(ctx, id)
			if err != nil {
				t.Fatalf("Advance: %v", err)
			}
			if step.Action != ActionNoop || step.To != registry.StateStale ||
				!strings.Contains(step.Detail, ReasonSaveIntentProtected) {
				t.Fatalf("auto step = %+v, want noop with %q reason", step, ReasonSaveIntentProtected)
			}
			if state := env.state(t, id); state != registry.StateStale {
				t.Fatalf("auto left title %d as %s, want Stale", id, state)
			}
		})
	}
}

func seedOtherMovieIntent(t *testing.T, env *testEnv, id int64) {
	t.Helper()
	_, err := env.st.CreateSaveIntent(context.Background(), registry.LocalSaveIntent{
		TMDBID: id, MediaType: "movie", Scope: registry.SaveScopeTitle, Mode: registry.SaveModeOn,
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestStalePruneIgnoresNonProtectingIntents(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		seed func(*testing.T, *testEnv, int64)
	}{
		{"movie with the same TMDB ID", seedOtherMovieIntent},
		{
			name: "paused",
			seed: func(t *testing.T, env *testEnv, id int64) {
				intent := createTestSaveIntent(t, env, id, registry.SaveScopeTitle, nil, nil)
				if _, err := env.st.PauseSaveIntent(ctx, intent.ID, intent.Revision); err != nil {
					t.Fatalf("PauseSaveIntent: %v", err)
				}
			},
		},
		{
			name: "canceled",
			seed: func(t *testing.T, env *testEnv, id int64) {
				intent := createTestSaveIntent(t, env, id, registry.SaveScopeTitle, nil, nil)
				if _, err := env.st.CancelSaveIntent(ctx, intent.ID, intent.Revision); err != nil {
					t.Fatalf("CancelSaveIntent: %v", err)
				}
			},
		},
		{
			name: "follow_favorite",
			seed: func(t *testing.T, env *testEnv, id int64) {
				insertRawSaveIntent(t, env, saveIntentRow(id, registry.SaveScopeTitle, nil, nil,
					registry.SaveModeFollowFavorite, registry.SaveIntentActive, nil))
			},
		},
		{
			name: "off mode",
			seed: func(t *testing.T, env *testEnv, id int64) {
				insertRawSaveIntent(t, env, saveIntentRow(id, registry.SaveScopeTitle, nil, nil,
					registry.SaveModeOff, registry.SaveIntentActive, nil))
			},
		},
		{
			name: "canceled_at history",
			seed: func(t *testing.T, env *testEnv, id int64) {
				now := int64(1700000000)
				insertRawSaveIntent(t, env, saveIntentRow(id, registry.SaveScopeTitle, nil, nil,
					registry.SaveModeOn, registry.SaveIntentActive, &now))
			},
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, enabledPruneRules)
			id := int64(8400 + i)
			seedStaleSaveIntentTitle(t, env, id)
			tc.seed(t, env, id)

			report, err := env.newEngine().PruneStale(ctx)
			if err != nil {
				t.Fatalf("PruneStale: %v", err)
			}
			if len(report.Marked) != 1 || report.Marked[0].TMDBID != id {
				t.Fatalf("marked = %+v, want the non-protected title %d", report.Marked, id)
			}
			if state := env.state(t, id); state != registry.StatePruned {
				t.Fatalf("title %d state = %s, want Pruned", id, state)
			}
		})
	}
}

func TestStalePruneSaveIntentLookupErrorFailsClosed(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, enabledPruneRules)
	id := int64(8501)
	seedStaleSaveIntentTitle(t, env, id)
	engine := env.failingEngine(errors.New("registry read failed"))

	if _, err := engine.PruneStale(ctx); err == nil {
		t.Fatal("PruneStale swallowed a save intent lookup error")
	}
	if state := env.state(t, id); state != registry.StateStale {
		t.Fatalf("title %d state = %s after lookup error, want Stale", id, state)
	}

	step, err := engine.Advance(ctx, id)
	if step == nil || step.Action != ActionBlocked || step.Err == nil {
		t.Fatalf("auto step = %+v (err %v), want a blocked step", step, err)
	}
	if err == nil {
		t.Fatal("Advance swallowed a save intent lookup error")
	}
	if state := env.state(t, id); state != registry.StateStale {
		t.Fatalf("auto marked title %d as %s after lookup error", id, state)
	}
}
