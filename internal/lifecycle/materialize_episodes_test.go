package lifecycle

// Engine layer: MaterializeRequest carries the episode list, existing artifacts
// are not rewritten, and a batch-limited materializer keeps the title in Sourced
// until the season is complete.

import (
	"context"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// seedCMSEpisode records one cms source row for (season, episode). A nil
// season/episode means the legacy row shape (NULL coordinates).
func (env *testEnv) seedCMSEpisode(t *testing.T, tmdbID int64, season, episode *int) {
	t.Helper()
	locator := "demoalpha|42"
	if _, err := env.st.UpsertSource(context.Background(), &registry.Source{
		TMDBID: int64Ptr(tmdbID), Season: season, Episode: episode,
		Kind: stringPtr("cms"), Locator: &locator, Alive: boolPtr(true),
	}); err != nil {
		t.Fatalf("UpsertSource(%d): %v", tmdbID, err)
	}
}

// seedArtifact records an artifact row for one episode.
func (env *testEnv) seedArtifact(t *testing.T, tmdbID int64, season, episode int) {
	t.Helper()
	path := "/srv/reelkeeper/media/tv/测试剧/S01E01.strm"
	if err := env.st.WriteArtifact(context.Background(), &registry.Artifact{
		TMDBID: int64Ptr(tmdbID), Season: intPtr(season), Episode: intPtr(episode),
		Path: &path, Kind: stringPtr("strm"), WrittenAt: int64Ptr(0),
	}); err != nil {
		t.Fatalf("WriteArtifact: %v", err)
	}
}

// TestMaterializeRequestCarriesTheEpisodeList: the materializer is told which
// episodes to write and which ones already
// have a file, instead of guessing "one strm per show".
func TestMaterializeRequestCarriesTheEpisodeList(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 401, registry.StateSourced, "测试剧")
	env.seedCMSEpisode(t, 401, intPtr(1), intPtr(1))
	env.seedCMSEpisode(t, 401, intPtr(1), intPtr(2))
	env.seedCMSEpisode(t, 401, intPtr(1), intPtr(3))
	env.seedArtifact(t, 401, 1, 1) // episode 1 already landed

	var got MaterializeRequest
	engine := env.newEngine(WithMaterializer(MaterializerFunc(func(_ context.Context, req MaterializeRequest) (*MaterializeResult, error) {
		got = req
		return &MaterializeResult{
			Artifacts: []registry.Artifact{{
				Season: intPtr(1), Episode: intPtr(2),
				Path: stringPtr("/srv/reelkeeper/media/tv/测试剧/S01E02.strm"),
				Kind: stringPtr("strm"),
			}},
			// One episode is left in this batch: the caller must not report the
			// season Materialized.
			Remaining: 1,
			Done:      true,
		}, nil
	})))

	step, err := engine.Advance(ctx, 401)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}

	if len(got.Episodes) != 2 || got.Episodes[0].Episode != 2 || got.Episodes[1].Episode != 3 {
		t.Fatalf("req.Episodes = %+v, want S01E02 and S01E03", got.Episodes)
	}
	if len(got.Existing) != 1 || got.Existing[0].Episode != 1 {
		t.Fatalf("req.Existing = %+v, want S01E01", got.Existing)
	}
	if step.To != registry.StateSourced || step.From != registry.StateSourced {
		t.Fatalf("step = %s→%s, want Sourced→Sourced while episodes remain", step.From, step.To)
	}
	if !strings.Contains(step.Detail, "1 episode(s) still pending") {
		t.Errorf("detail = %q, want the remaining-episode note", step.Detail)
	}
	if got := env.state(t, 401); got != registry.StateSourced {
		t.Fatalf("state = %s, want Sourced", got)
	}

	// The next round continues: episode 1 (artifact) and 2 (written above) are
	// skipped, only episode 3 is requested.
	engine = env.newEngine(WithMaterializer(MaterializerFunc(func(_ context.Context, req MaterializeRequest) (*MaterializeResult, error) {
		got = req
		return &MaterializeResult{
			Artifacts: []registry.Artifact{{
				Season: intPtr(1), Episode: intPtr(3),
				Path: stringPtr("/srv/reelkeeper/media/tv/测试剧/S01E03.strm"),
				Kind: stringPtr("strm"),
			}},
			Done: true,
		}, nil
	})))
	step, err = engine.Advance(ctx, 401)
	if err != nil {
		t.Fatalf("second Advance: %v", err)
	}
	if len(got.Episodes) != 1 || got.Episodes[0].Episode != 3 {
		t.Fatalf("second req.Episodes = %+v, want only S01E03", got.Episodes)
	}
	if len(got.Existing) != 2 {
		t.Fatalf("second req.Existing = %+v, want S01E01 and S01E02", got.Existing)
	}
	if step.To != registry.StateMaterialized {
		t.Fatalf("second step to = %s, want Materialized", step.To)
	}
}

// TestMaterializeSkipsEpisodesWithAnArtifactEvenWhenTheMaterializerRepeatsThem:
// defense in depth. The engine already filters, but a materializer that checks
// req.Existing itself must see the truth, and an artifact without an episode
// number (a movie mp4) must not suppress a strm.
func TestMaterializeArtifactWithoutEpisodeIsNotAnEpisode(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 403, registry.StateSourced, "测试剧")
	env.seedCMSEpisode(t, 403, intPtr(1), intPtr(1))
	path := "/srv/reelkeeper/media/tv/测试剧/movie.mp4"
	if err := env.st.WriteArtifact(ctx, &registry.Artifact{
		TMDBID: int64Ptr(403), Path: &path, Kind: stringPtr("mp4"),
	}); err != nil {
		t.Fatalf("WriteArtifact: %v", err)
	}

	var got MaterializeRequest
	engine := env.newEngine(WithMaterializer(MaterializerFunc(func(_ context.Context, req MaterializeRequest) (*MaterializeResult, error) {
		got = req
		return &MaterializeResult{
			Artifacts: []registry.Artifact{{
				Season: intPtr(1), Episode: intPtr(1),
				Path: stringPtr("/srv/reelkeeper/media/tv/测试剧/S01E01.strm"),
				Kind: stringPtr("strm"),
			}},
			Done: true,
		}, nil
	})))
	if _, err := engine.Advance(ctx, 403); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if len(got.Existing) != 0 {
		t.Errorf("req.Existing = %+v, want none (a row without an episode owns no episode)", got.Existing)
	}
	if len(got.Episodes) != 1 || got.Episodes[0].Episode != 1 {
		t.Errorf("req.Episodes = %+v, want S01E01", got.Episodes)
	}
}
