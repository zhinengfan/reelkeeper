package lifecycle

// Engine-layer regression: the backfill command must be able to run the source step
// and the write step of a round without the state transition, and it must never
// delete or download anything.
//
// These tests pin the two exported entry points the command uses
// (RefreshSources / MaterializeMissing) so a future refactor of advanceMatched or
// advanceSourced cannot quietly change what backfill does.

import (
	"context"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// titleOf loads a title row for the calls that take *registry.Title.
func (env *testEnv) titleOf(t *testing.T, tmdbID int64) *registry.Title {
	t.Helper()
	title, err := env.st.GetTitle(context.Background(), tmdbID)
	if err != nil {
		t.Fatalf("GetTitle(%d): %v", tmdbID, err)
	}
	return title
}

// TestRefreshSourcesRecordsRowsWithoutMovingTheTitle: the source step persists the
// finder's candidates (that is what the materialize step reads back) but leaves an
// Available title Available. Available → Sourced is not a legal edge of
// registry.ValidTransition, and backfill must not invent one.
func TestRefreshSourcesRecordsRowsWithoutMovingTheTitle(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 411, registry.StateAvailable, "测试剧")

	engine := env.newEngine(WithSourceFinder(SourceFinderFunc(func(_ context.Context, _ SourceRequest) (*SourceResult, error) {
		return &SourceResult{
			Detail: "cms 逐集选源：2/2 集",
			TargetEpisodes: []EpisodeRef{
				{Season: 1, Episode: 1},
				{Season: 1, Episode: 2},
			},
			Sources: []SourceCandidate{
				{Kind: "cms", Locator: "siteA|7788", Season: intPtr(1), Episode: intPtr(2), Alive: boolPtr(true)},
			},
		}, nil
	})))

	outcome, err := engine.RefreshSources(ctx, env.titleOf(t, 411))
	if err != nil {
		t.Fatalf("RefreshSources: %v", err)
	}
	if outcome.Alive != 1 || len(outcome.Recorded) != 1 || outcome.Recorded[0] != "cms" {
		t.Fatalf("outcome = %+v, want 1 alive cms row", outcome)
	}
	if got := env.state(t, 411); got != registry.StateAvailable {
		t.Fatalf("state = %s, want Available (RefreshSources must not transition)", got)
	}
	if counts := env.topicCounts(t); len(counts) != 0 {
		t.Fatalf("transitions = %v, want none", counts)
	}
	rows, err := env.aux.ListSourcesByTitle(ctx, 411)
	if err != nil {
		t.Fatalf("ListSourcesByTitle: %v", err)
	}
	if len(rows) != 1 || rows[0].Episode == nil || *rows[0].Episode != 2 {
		t.Fatalf("source rows = %+v, want one S01E02 row", rows)
	}
}

// TestMaterializeMissingFillsGapsWithoutMovingTheTitle is the engine half of
// –5: only the episodes without an artifact are requested, the
// title keeps its state, no transition event is emitted, and a second call is a
// no-op that does not even call the materializer.
func TestMaterializeMissingFillsGapsWithoutMovingTheTitle(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 412, registry.StateAvailable, "测试剧")
	env.seedCMSEpisode(t, 412, intPtr(1), intPtr(1))
	env.seedCMSEpisode(t, 412, intPtr(1), intPtr(2))
	env.seedArtifact(t, 412, 1, 1) // episode 1 landed before task 040

	var got MaterializeRequest
	engine := env.newEngine(WithMaterializer(MaterializerFunc(func(_ context.Context, req MaterializeRequest) (*MaterializeResult, error) {
		got = req
		return &MaterializeResult{
			Artifacts: []registry.Artifact{{
				Season: intPtr(1), Episode: intPtr(2),
				Path: stringPtr("/tmp/media/tv/测试剧/S01E02.strm"),
				Kind: stringPtr("strm"),
			}},
			Done: true,
		}, nil
	})))

	outcome, err := engine.MaterializeMissing(ctx, env.titleOf(t, 412))
	if err != nil {
		t.Fatalf("MaterializeMissing: %v", err)
	}
	if len(got.Episodes) != 1 || got.Episodes[0].Episode != 2 {
		t.Fatalf("req.Episodes = %+v, want only S01E02", got.Episodes)
	}
	if len(got.Existing) != 1 || got.Existing[0].Episode != 1 {
		t.Fatalf("req.Existing = %+v, want S01E01", got.Existing)
	}
	if outcome.Written != 1 || len(outcome.Artifacts) != 1 || outcome.Remaining != 0 {
		t.Fatalf("outcome = %+v, want 1 written artifact", outcome)
	}
	if got := env.state(t, 412); got != registry.StateAvailable {
		t.Fatalf("state = %s, want Available (backfill must not migrate the title)", got)
	}
	if counts := env.topicCounts(t); len(counts) != 0 {
		t.Fatalf("transitions = %v, want none", counts)
	}

	// Second call: episode 2 now has an artifact, so nothing is pending and the
	// materializer is not called at all. This is the "run it again, not a single
	// episode written" property.
	called := false
	engine = env.newEngine(WithMaterializer(MaterializerFunc(func(_ context.Context, _ MaterializeRequest) (*MaterializeResult, error) {
		called = true
		return &MaterializeResult{Done: true}, nil
	})))
	outcome, err = engine.MaterializeMissing(ctx, env.titleOf(t, 412))
	if err != nil {
		t.Fatalf("second MaterializeMissing: %v", err)
	}
	if called {
		t.Fatal("materializer was called although every episode already has an artifact")
	}
	if outcome.Written != 0 || len(outcome.Pending) != 0 {
		t.Fatalf("second outcome = %+v, want nothing pending", outcome)
	}
	if !strings.Contains(outcome.Detail, "nothing to write") {
		t.Fatalf("detail = %q, want the nothing-to-write note", outcome.Detail)
	}
	if got := env.state(t, 412); got != registry.StateAvailable {
		t.Fatalf("state after second call = %s, want Available", got)
	}
}

// TestMaterializeMissingNeverDownloadsAPanTitle: backfill only adds strm files.
// A title whose only source is a pan link must be left exactly as it is — no
// download, no delete, no artifact row (a repair never deletes any file).
func TestMaterializeMissingNeverDownloadsAPanTitle(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 413, registry.StateAvailable, "网盘剧")
	locator := "/mnt/pan/网盘剧"
	if _, err := env.st.UpsertSource(ctx, &registry.Source{
		TMDBID: int64Ptr(413), Kind: stringPtr("pan"), Locator: &locator, Alive: boolPtr(true),
	}); err != nil {
		t.Fatalf("UpsertSource(pan): %v", err)
	}

	engine := env.newEngine(
		WithMaterializer(MaterializerFunc(func(_ context.Context, _ MaterializeRequest) (*MaterializeResult, error) {
			t.Fatal("materializer must not be called for a pan-only title")
			return nil, nil
		})),
		WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
			t.Fatal("downloader must not be called by a backfill")
			return nil, nil
		})),
	)

	outcome, err := engine.MaterializeMissing(ctx, env.titleOf(t, 413))
	if err != nil {
		t.Fatalf("MaterializeMissing: %v", err)
	}
	if outcome.Written != 0 || len(outcome.Artifacts) != 0 {
		t.Fatalf("outcome = %+v, want nothing written", outcome)
	}
	if !strings.Contains(outcome.Detail, "nothing to write") {
		t.Fatalf("detail = %q, want the nothing-to-write note", outcome.Detail)
	}
	if got := env.state(t, 413); got != registry.StateAvailable {
		t.Fatalf("state = %s, want Available", got)
	}
}
