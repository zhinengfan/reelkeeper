package lifecycle

import (
	"context"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// Legacy rules with both global and per-title download permissions enabled.
const transferPermitRules = `match:
  auto_accept_score: 0.85
routing:
  - when: {}
    action: download
    prefer: [pan]
download:
  auto: true
  kinds: [pan]
lifecycle:
  prune:
    enabled: false
`

// seedSource records one source row for the lifecycle tests.
func (env *testEnv) seedSource(t *testing.T, tmdbID int64, kind, locator string, priority int) {
	t.Helper()
	source := &registry.Source{
		TMDBID: int64Ptr(tmdbID), Kind: stringPtr(kind), Locator: stringPtr(locator),
		Alive: boolPtr(true), Priority: intPtr(priority),
	}
	if _, err := env.st.UpsertSource(context.Background(), source); err != nil {
		t.Fatalf("UpsertSource(%s): %v", kind, err)
	}
}

func TestSourcedCMSPathUnchanged(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 805, registry.StateSourced, "CMS剧")
	env.seedSource(t, 805, "cms", "demoalpha|42", 10)

	reports := &fixtureReports{}
	engine := env.newEngine(
		WithLandingReports(reports),
		WithMaterializer(MaterializerFunc(func(_ context.Context, req MaterializeRequest) (*MaterializeResult, error) {
			if len(req.Sources) != 1 || req.Sources[0].Kind == nil || *req.Sources[0].Kind != "cms" {
				t.Fatalf("materializer sources = %+v, want the cms row", req.Sources)
			}
			return &MaterializeResult{Artifacts: []registry.Artifact{{
				Path: stringPtr("/srv/reelkeeper/media/tv/CMS剧/S01E01.strm"),
				Kind: stringPtr("strm"),
			}}}, nil
		})),
	)

	if _, err := engine.Advance(ctx, 805); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if len(reports.calls) != 0 {
		t.Fatal("CMS playback consulted save reports")
	}
	artifacts, err := env.aux.ListArtifactsByTitle(ctx, 805)
	if err != nil {
		t.Fatal(err)
	}
	if len(artifacts) != 1 || artifacts[0].Kind == nil || *artifacts[0].Kind != "strm" {
		t.Fatalf("artifacts = %+v, want the unchanged cms strm row", artifacts)
	}
}

func TestRefreshSourcesRecordsOnlyCMS(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 806, registry.StateMatched, "混合来源")
	candidates := []SourceCandidate{
		{Kind: "pan", Locator: "private-share", Alive: boolPtr(true)},
		{Kind: "bt", Locator: "private-magnet", Alive: boolPtr(true)},
	}
	engine := env.newEngine(WithSourceFinder(SourceFinderFunc(func(context.Context, SourceRequest) (*SourceResult, error) {
		return &SourceResult{Sources: candidates}, nil
	})))
	title := env.titleOf(t, 806)
	result, err := engine.RefreshSources(ctx, title)
	if err != nil || len(result.Recorded) != 0 || len(result.Result.Sources) != 0 || result.Alive != 0 {
		t.Fatalf("non-CMS candidates entered playback: %+v err=%v", result, err)
	}
	candidates = append(candidates, SourceCandidate{Kind: "cms", Locator: "demo|1", Alive: boolPtr(true)})
	result, err = engine.RefreshSourcesManual(ctx, title)
	if err != nil || len(result.Recorded) != 1 || len(result.Result.Sources) != 1 || result.Result.Sources[0].Kind != "cms" || result.Alive != 1 {
		t.Fatalf("manual playback repair got unexpected sources: %+v err=%v", result, err)
	}
	rows, err := env.aux.ListSourcesByTitle(ctx, 806)
	if err != nil || len(rows) != 1 || sourceKind(rows[0]) != "cms" || rows[0].Locator == nil || *rows[0].Locator != "demo|1" {
		t.Fatalf("stored rows=%+v err=%v", rows, err)
	}
}
