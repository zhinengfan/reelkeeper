package lifecycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

// streamOnlyRules is the shipped default: no download block at all.
const streamOnlyRules = `match:
  auto_accept_score: 0.85
routing: []
lifecycle:
  prune:
    enabled: false
`

// writeRules replaces rules.yaml in the test data directory. The engine keeps a
// pointer to the directory, so the next step re-reads it — which is exactly the
// "re-check the current rules" behaviour under test.
func (env *testEnv) writeRules(t *testing.T, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(env.dir, rules.RulesFile), []byte(body), 0o644); err != nil {
		t.Fatalf("rewrite rules.yaml: %v", err)
	}
}

func TestLegacyPanPermissionChangesNeverAuthorizeALanding(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, streamOnlyRules)
	env.seedTitle(t, 900, registry.StateSourced, "旧授权")
	env.seedSource(t, 900, "pan", "private-share", 10)
	reports := &fixtureReports{}
	engine := env.newEngine(WithMaterializer(failMaterializer(t)), WithLandingReports(reports))
	for i, tc := range []struct {
		body, reason string
		want         error
	}{
		{streamOnlyRules, ReasonPermission, ErrDownloadNotPermitted},
		{transferPermitRules, ReasonChannelUnsupported, ErrNoLandingReport},
		{streamOnlyRules, ReasonPermission, ErrDownloadNotPermitted},
	} {
		env.writeRules(t, tc.body)
		step, err := engine.Advance(ctx, 900)
		if !errors.Is(err, tc.want) || step.Reason != tc.reason || env.state(t, 900) != registry.StateSourced || reports.count(900) != i+1 {
			t.Fatalf("round %d step=%+v err=%v, want %v", i, step, err, tc.want)
		}
		if strings.Contains(step.Detail, "private-share") || !strings.Contains(step.Detail, "rk episode fetch") ||
			(tc.reason == ReasonPermission && !strings.Contains(step.Detail, "download.auto")) {
			t.Fatalf("missing or unsafe recovery instructions: %s", step.Detail)
		}
		artifacts, err := env.aux.ListArtifactsByTitle(ctx, 900)
		if err != nil || len(artifacts) != 0 {
			t.Fatalf("stale permissions caused a write: rows=%v err=%v", artifacts, err)
		}
	}
}

// TestSourcedQualityFloorBlocksBelowFloorCandidates is the quality disposition:
// candidates existed, the materializer is never called, and the reason is not
// "no candidate".
func TestSourcedQualityFloorBlocksBelowFloorCandidates(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, `match:
  auto_accept_score: 0.85
routing:
  - when: {}
    prefer: [cms]
    min_quality: 1080p
lifecycle:
  prune:
    enabled: false
`)
	env.seedTitle(t, 904, registry.StateSourced, "低清剧")
	quality := "720p"
	if _, err := env.st.UpsertSource(ctx, &registry.Source{
		TMDBID: int64Ptr(904), Season: intPtr(1), Episode: intPtr(1),
		Kind: stringPtr("cms"), Locator: stringPtr("demoalpha|42"),
		Quality: &quality, Alive: boolPtr(true),
	}); err != nil {
		t.Fatalf("UpsertSource: %v", err)
	}

	engine := env.newEngine(WithMaterializer(MaterializerFunc(func(_ context.Context, _ MaterializeRequest) (*MaterializeResult, error) {
		t.Fatal("materializer must not run when every candidate is below min_quality")
		return nil, nil
	})))

	step, err := engine.Advance(ctx, 904)
	if err == nil || !errors.Is(err, ErrQualityBelowFloor) {
		t.Fatalf("Advance error = %v, want ErrQualityBelowFloor", err)
	}
	if step.Reason != ReasonQuality {
		t.Fatalf("step.Reason = %q, want %q (%+v)", step.Reason, ReasonQuality, step)
	}
	// Distinguishable from an empty candidate set: the detail names the floor and
	// the rejected evidence.
	if !strings.Contains(step.Detail, "min_quality=1080p") || !strings.Contains(step.Detail, "720p") {
		t.Fatalf("detail = %s, want the floor and the rejected quality", step.Detail)
	}
	if env.state(t, 904) != registry.StateSourced {
		t.Fatalf("state = %s, want Sourced", env.state(t, 904))
	}
}

// TestSourcedQualityFloorLetsUnknownQualityThrough: source.quality is a hint, not
// a probe. If "not advertised" blocked, the shipped rules.yaml (a KR rule with
// min_quality: 1080p) would stop every Korean drama whose CMS remarks say nothing.
func TestSourcedQualityFloorLetsUnknownQualityThrough(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, `match:
  auto_accept_score: 0.85
routing:
  - when: {}
    prefer: [cms]
    min_quality: 1080p
lifecycle:
  prune:
    enabled: false
`)
	env.seedTitle(t, 905, registry.StateSourced, "未标清剧")
	env.seedSource(t, 905, "cms", "demoalpha|42", 10)

	engine := env.newEngine(WithMaterializer(MaterializerFunc(func(_ context.Context, req MaterializeRequest) (*MaterializeResult, error) {
		if len(req.Sources) != 1 {
			t.Fatalf("materializer sources = %+v, want the unlabelled cms row", req.Sources)
		}
		return &MaterializeResult{Artifacts: []registry.Artifact{{
			Path: stringPtr("/media/tv/未标清剧/S01E01.strm"),
			Kind: stringPtr("strm"),
		}}}, nil
	})))

	if _, err := engine.Advance(ctx, 905); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if env.state(t, 905) != registry.StateMaterialized {
		t.Fatalf("state = %s, want Materialized", env.state(t, 905))
	}
}

func TestMatchedRecordsCMSPolicyExclusion(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 907, registry.StateMatched, "只有网盘")

	engine := env.newEngine(WithSourceFinder(SourceFinderFunc(func(_ context.Context, req SourceRequest) (*SourceResult, error) {
		if req.Route.Allows(rules.SourceKindCMS) {
			t.Fatal("the pan-only rule excluded CMS")
		}
		return &SourceResult{
			Detail: "no streaming site configured",
			Skipped: []SourceSkip{{
				Kind: rules.SourceKindCMS, Reason: SkipPolicy,
				Detail: "CMS excluded",
			}},
		}, nil
	})))

	step, err := engine.Advance(ctx, 907)
	if err == nil || !errors.Is(err, ErrNoSource) {
		t.Fatalf("Advance error = %v, want ErrNoSource", err)
	}
	if step.Reason != ReasonNoCandidate {
		t.Fatalf("step.Reason = %q, want %q (%+v)", step.Reason, ReasonNoCandidate, step)
	}
	if !strings.Contains(step.Detail, "skipped cms=policy") {
		t.Fatalf("detail does not name the skipped channel: %s", step.Detail)
	}

	items, listErr := env.st.PullDecisions(ctx, KindNoSource, 10)
	if listErr != nil {
		t.Fatalf("ListDecisions: %v", listErr)
	}
	if len(items) != 1 {
		t.Fatalf("no_source decisions = %d, want 1", len(items))
	}
	payload := ""
	if items[0].Payload != nil {
		payload = *items[0].Payload
	}
	if !strings.Contains(payload, `"reason":"no_candidate"`) || !strings.Contains(payload, `"skipped"`) {
		t.Fatalf("queue payload does not explain the refusal: %s", payload)
	}
	if env.state(t, 907) != registry.StateMatched {
		t.Fatalf("state = %s, want Matched", env.state(t, 907))
	}
}

func TestMatchedFindSourcesSeesTheResolvedRoute(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 908, registry.StateMatched, "许可可见")
	favorited := true
	env.putUserState(t, 908, &favorited, nil, nil)

	var seen SourceRequest
	engine := env.newEngine(WithSourceFinder(SourceFinderFunc(func(_ context.Context, req SourceRequest) (*SourceResult, error) {
		seen = req
		return &SourceResult{}, nil
	})))

	_, err := engine.Advance(ctx, 908)
	if err == nil || !errors.Is(err, ErrNoSource) {
		t.Fatalf("Advance error = %v, want ErrNoSource", err)
	}
	if !seen.Route.Download || len(seen.Route.DownloadKinds) != 1 || seen.Route.DownloadKinds[0] != rules.SourceKindPan {
		t.Fatalf("finder route = %+v, want download=[pan]", seen.Route)
	}
	if !seen.Favorited {
		t.Fatal("finder did not receive the synced favorited flag")
	}
}

// TestSourcedPreferExclusionIsNotAPermissionProblem keeps the two refusals apart:
// a rule that asks for another channel is a policy choice (no_candidate), while a
// refused landing channel is an actionable permission answer. Both look like
// "nothing was materialized", and an operator fixes them in different places.
func TestSourcedPreferExclusionIsNotAPermissionProblem(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, `match:
  auto_accept_score: 0.85
routing:
  - when: {}
    prefer: [pan]
lifecycle:
  prune:
    enabled: false
`)
	env.seedTitle(t, 909, registry.StateSourced, "只要网盘的规则")
	env.seedSource(t, 909, "cms", "demoalpha|42", 10)

	engine := env.newEngine(WithMaterializer(MaterializerFunc(func(_ context.Context, _ MaterializeRequest) (*MaterializeResult, error) {
		t.Fatal("materializer must not run for a kind the rule's prefer list excludes")
		return nil, nil
	})))

	step, err := engine.Advance(ctx, 909)
	if err == nil {
		t.Fatal("Advance must be blocked")
	}
	if step.Reason != ReasonNoCandidate {
		t.Fatalf("step.Reason = %q, want %q (%+v)", step.Reason, ReasonNoCandidate, step)
	}
	if errors.Is(err, ErrDownloadNotPermitted) {
		t.Fatalf("a prefer exclusion must not be reported as a missing download permission: %v", err)
	}
	if !strings.Contains(step.Detail, "prefer") {
		t.Fatalf("detail does not name the prefer list: %s", step.Detail)
	}
}

// TestRefreshSourcesManualBypassesTheChannelPolicy pins the manual-repair escape
// hatch: an automated round is policy-bound, `rk episode backfill` is not. The
// rest of the request (title, decision, favorited) is identical, so the repair
// still writes through the one shared path.
func TestRefreshSourcesManualBypassesTheChannelPolicy(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, `match:
  auto_accept_score: 0.85
routing:
  - when: {}
    prefer: [bt]
lifecycle:
  prune:
    enabled: false
`)
	env.seedTitle(t, 910, registry.StateAvailable, "需要补集")

	var requests []SourceRequest
	engine := env.newEngine(WithSourceFinder(SourceFinderFunc(func(_ context.Context, req SourceRequest) (*SourceResult, error) {
		requests = append(requests, req)
		return &SourceResult{}, nil
	})))

	if _, err := engine.RefreshSources(ctx, &registry.Title{TMDBID: 910, MediaType: "tv"}); err != nil {
		t.Fatalf("RefreshSources: %v", err)
	}
	if _, err := engine.RefreshSourcesManual(ctx, &registry.Title{TMDBID: 910, MediaType: "tv"}); err != nil {
		t.Fatalf("RefreshSourcesManual: %v", err)
	}
	if len(requests) != 2 {
		t.Fatalf("finder calls = %d, want 2", len(requests))
	}
	if requests[0].Unrestricted {
		t.Error("the automated source step must be policy-bound")
	}
	if !requests[1].Unrestricted {
		t.Error("the manual repair must be able to probe CMS sites")
	}
	if requests[1].Route.Prefer[0] != rules.SourceKindBT {
		t.Errorf("manual route = %+v, want the same decision reported", requests[1].Route)
	}
}

// A stale authorization cannot override a failed rules reload.
func TestSourcedPanUnverifiableRulesCloseLanding(t *testing.T) {
	cases := []struct {
		name    string
		corrupt func(t *testing.T, env *testEnv)
	}{
		{"truncated", func(t *testing.T, env *testEnv) {
			t.Helper()
			// A half-written file: the list opens and never closes.
			env.writeRules(t, "routing: [\n  - when: {}\n")
		}},
		{"removed", func(t *testing.T, env *testEnv) {
			t.Helper()
			if err := os.Remove(filepath.Join(env.dir, rules.RulesFile)); err != nil {
				t.Fatalf("remove rules.yaml: %v", err)
			}
		}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			env := newTestEnv(t, transferPermitRules)
			tmdbID := int64(911 + i)
			env.seedTitle(t, tmdbID, registry.StateSourced, "规则读不出")
			env.seedSource(t, tmdbID, "pan", "/vol02/mount/规则读不出", 10)

			// The engine is built while the file is still valid, so its snapshot
			// grants the download. That is exactly the stale grant under test.
			engine := env.newEngine(WithMaterializer(failMaterializer(t)))

			tc.corrupt(t, env)

			step, err := engine.Advance(ctx, tmdbID)
			if err == nil || !errors.Is(err, ErrRulesUnverified) {
				t.Fatalf("Advance error = %v, want ErrRulesUnverified", err)
			}

			if step.Reason != ReasonRulesUnverified {
				t.Fatalf("step.Reason = %q, want %q (%+v)", step.Reason, ReasonRulesUnverified, step)
			}
			if !strings.Contains(step.Detail, "rules reload failed") || !strings.Contains(step.Detail, "landing stays closed") {
				t.Fatalf("detail does not explain the degraded snapshot: %s", step.Detail)
			}
			if errors.Is(err, ErrDownloadNotPermitted) {
				t.Fatalf("an unverifiable rule file must not be reported as a permission choice: %v", err)
			}
			if env.state(t, tmdbID) != registry.StateSourced {
				t.Fatalf("state = %s, want Sourced", env.state(t, tmdbID))
			}
		})
	}
}

// TestSourcedCMSStillStreamsWhenRulesAreUnverifiable pins the other half of that
// rule: the previous snapshot stays usable for streaming, because writing a strm
// does not touch anything outside ReelKeeper.
func TestSourcedCMSStillStreamsWhenRulesAreUnverifiable(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, defaultRules)
	env.seedTitle(t, 920, registry.StateSourced, "串流降级")
	env.seedSource(t, 920, "cms", "demoalpha|42", 10)

	materialized := 0
	engine := env.newEngine(WithMaterializer(MaterializerFunc(func(_ context.Context, _ MaterializeRequest) (*MaterializeResult, error) {
		materialized++
		return &MaterializeResult{Artifacts: []registry.Artifact{{
			Path: stringPtr("/media/tv/串流降级/S01E01.strm"),
			Kind: stringPtr("strm"),
		}}}, nil
	})))

	// A half-written file: the step reads it while the editor has saved only part.
	env.writeRules(t, "routing: [\n  - when: {}\n")

	step, err := engine.Advance(ctx, 920)
	if err != nil {
		t.Fatalf("Advance: %v (streaming must survive an unverifiable rule file)", err)
	}
	if materialized != 1 {
		t.Fatalf("materializer calls = %d, want 1", materialized)
	}
	if !strings.Contains(step.Detail, "rules reload failed") || !strings.Contains(step.Detail, "streams only") {
		t.Fatalf("detail does not record the degraded snapshot: %s", step.Detail)
	}
	if env.state(t, 920) != registry.StateMaterialized {
		t.Fatalf("state = %s, want Materialized", env.state(t, 920))
	}
}

func TestMatchedUnverifiableRulesReportRulesUnverified(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 926, registry.StateMatched, "规则读不出的取源")

	var seen SourceRequest
	engine := env.newEngine(WithSourceFinder(SourceFinderFunc(func(_ context.Context, req SourceRequest) (*SourceResult, error) {
		seen = req
		return &SourceResult{
			Detail: "no streaming site configured",
			Skipped: []SourceSkip{{
				Kind: rules.SourceKindCMS, Reason: SkipPolicy,
				Detail: "rules could not be re-read",
			}},
		}, nil
	})))

	// The file breaks after the engine was built, so the snapshot still grants the
	// download; the step must not act on it.
	env.writeRules(t, "routing: [\n  - when: {}\n    action: download\n")

	step, err := engine.Advance(ctx, 926)
	if err == nil || !errors.Is(err, ErrRulesUnverified) {
		t.Fatalf("Advance error = %v, want ErrRulesUnverified", err)
	}
	if seen.Route.Download || seen.Route.Denial != rules.DenialUnverified {
		t.Fatalf("finder route = %+v, want the grant withdrawn for streaming only", seen.Route)
	}
	if step.Reason != ReasonRulesUnverified {
		t.Fatalf("step.Reason = %q, want %q (%+v)", step.Reason, ReasonRulesUnverified, step)
	}
	items, listErr := env.st.PullDecisions(ctx, KindNoSource, 10)
	if listErr != nil {
		t.Fatalf("PullDecisions: %v", listErr)
	}
	if len(items) != 1 {
		t.Fatalf("no_source decisions = %d, want 1", len(items))
	}
	payload := ""
	if items[0].Payload != nil {
		payload = *items[0].Payload
	}
	if !strings.Contains(payload, `"reason":"rules_unverified"`) {
		t.Fatalf("queue payload does not carry the unverified reason: %s", payload)
	}
}

// seedCoordSource records one source row with explicit (season, episode), which
// is the shape CMS episodes and the rebuild work with.
func (env *testEnv) seedCoordSource(t *testing.T, tmdbID int64, kind, locator string, season, episode, priority int) {
	t.Helper()
	if _, err := env.st.UpsertSource(context.Background(), &registry.Source{
		TMDBID: int64Ptr(tmdbID), Kind: stringPtr(kind), Locator: stringPtr(locator),
		Season: intPtr(season), Episode: intPtr(episode),
		Alive: boolPtr(true), Priority: intPtr(priority),
	}); err != nil {
		t.Fatalf("UpsertSource(%s S%02dE%02d): %v", kind, season, episode, err)
	}
}

// Manual repairs stay on CMS even when the configured rule prefers a drive.
func TestMaterializeEpisodesIgnoresLandingChannels(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 930, registry.StateAvailable, "重建剧")
	env.seedSource(t, 930, "pan", "/vol02/mount/重建剧", 10)
	env.seedCoordSource(t, 930, "cms", "demoalpha|42", 1, 1, 20)
	env.seedCoordSource(t, 930, "cms", "demoalpha|43", 1, 2, 20)

	reports := &fixtureReports{}
	var got MaterializeRequest
	engine := env.newEngine(
		WithLandingReports(reports),
		WithMaterializer(MaterializerFunc(func(_ context.Context, req MaterializeRequest) (*MaterializeResult, error) {
			got = req
			return &MaterializeResult{Artifacts: []registry.Artifact{{
				Path:    stringPtr("/media/tv/重建剧/重建剧 S01E02.strm"),
				Kind:    stringPtr("strm"),
				Season:  intPtr(1),
				Episode: intPtr(2),
			}}}, nil
		})),
	)

	title, err := env.st.GetTitle(ctx, 930)
	if err != nil {
		t.Fatalf("GetTitle: %v", err)
	}
	outcome, err := engine.MaterializeEpisodes(ctx, title, []EpisodeRef{{Season: 1, Episode: 2}})
	if err != nil {
		t.Fatalf("MaterializeEpisodes: %v", err)
	}
	if len(reports.calls) != 0 {
		t.Fatal("manual repair consulted save reports")
	}
	if outcome.Written != 1 {
		t.Fatalf("written = %d, want 1", outcome.Written)
	}
	// Exact episode coordinates survive: the operator previewed S01E02 only.
	if len(got.Episodes) != 1 || got.Episodes[0].Season != 1 || got.Episodes[0].Episode != 2 {
		t.Fatalf("materializer episodes = %+v, want exactly S01E02", got.Episodes)
	}
	// Only streaming rows reach the materializer, and the decision says so.
	if len(got.Sources) != 2 {
		t.Fatalf("materializer sources = %+v, want the two cms rows", got.Sources)
	}
	for _, source := range got.Sources {
		if source.Kind == nil || *source.Kind != rules.SourceKindCMS {
			t.Fatalf("materializer source kind = %v, want only cms", source.Kind)
		}
	}
	if got.Route.Download || len(got.Route.DownloadKinds) != 0 {
		t.Fatalf("repair route = %+v, want no landing permission", got.Route)
	}
	if got.Route.Action != rules.ActionStream || got.Route.Denial != rules.DenialManualRepair {
		t.Fatalf("repair route = %+v, want a stream-only manual_repair decision", got.Route)
	}
}

// TestMaterializeEpisodesRefusesLandingOnlyTitle: a title whose only row is a
// cloud/drive source cannot be rebuilt. It is a clear "no cms row" answer, and
// nothing downloads.
func TestMaterializeEpisodesRefusesLandingOnlyTitle(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 931, registry.StateAvailable, "只有网盘的重建剧")
	env.seedSource(t, 931, "pan", "/vol02/mount/只有网盘的重建剧", 10)

	reports := &fixtureReports{}
	engine := env.newEngine(
		WithLandingReports(reports),
		WithMaterializer(MaterializerFunc(func(_ context.Context, _ MaterializeRequest) (*MaterializeResult, error) {
			t.Fatal("materializer must not run without a streaming source row")
			return nil, nil
		})),
	)

	title, err := env.st.GetTitle(ctx, 931)
	if err != nil {
		t.Fatalf("GetTitle: %v", err)
	}
	_, err = engine.MaterializeEpisodes(ctx, title, []EpisodeRef{{Season: 1, Episode: 1}})
	if err == nil || !errors.Is(err, ErrNoSource) {
		t.Fatalf("MaterializeEpisodes error = %v, want ErrNoSource", err)
	}
	if len(reports.calls) != 0 {
		t.Fatal("manual repair consulted save reports")
	}
	if !strings.Contains(err.Error(), "never downloads") {
		t.Fatalf("error does not explain the stream-only repair: %v", err)
	}
}

// TestMaterializeMissingNeverLandsEvenWhenRulesPreferDisk is the backfill half of
// the same contract: the manual repair writes strm from streaming rows under the
// manual-repair decision, while the automatic rule for this title prefers pan.
func TestMaterializeMissingNeverLandsEvenWhenRulesPreferDisk(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 932, registry.StateAvailable, "补集剧")
	env.seedSource(t, 932, "pan", "/vol02/mount/补集剧", 10)
	env.seedCoordSource(t, 932, "cms", "demoalpha|42", 1, 1, 20)

	reports := &fixtureReports{}
	var got MaterializeRequest
	engine := env.newEngine(
		WithLandingReports(reports),
		WithMaterializer(MaterializerFunc(func(_ context.Context, req MaterializeRequest) (*MaterializeResult, error) {
			got = req
			return &MaterializeResult{Artifacts: []registry.Artifact{{
				Path:    stringPtr("/media/tv/补集剧/补集剧 S01E01.strm"),
				Kind:    stringPtr("strm"),
				Season:  intPtr(1),
				Episode: intPtr(1),
			}}}, nil
		})),
	)

	title, err := env.st.GetTitle(ctx, 932)
	if err != nil {
		t.Fatalf("GetTitle: %v", err)
	}
	if _, err := engine.MaterializeMissing(ctx, title); err != nil {
		t.Fatalf("MaterializeMissing: %v", err)
	}
	if len(reports.calls) != 0 {
		t.Fatal("manual repair consulted save reports")
	}
	if len(got.Episodes) != 1 || got.Episodes[0].Episode != 1 {
		t.Fatalf("materializer episodes = %+v, want S01E01 from the cms row", got.Episodes)
	}
	for _, source := range got.Sources {
		if source.Kind == nil || *source.Kind != rules.SourceKindCMS {
			t.Fatalf("materializer source kind = %v, want only cms", source.Kind)
		}
	}
	if got.Route.Download || got.Route.Denial != rules.DenialManualRepair {
		t.Fatalf("backfill route = %+v, want a stream-only manual_repair decision", got.Route)
	}
}

// TestWriteArtifactsCountsAnExactDuplicate: the same path registered for the same
// coordinates and kind is the idempotent retry, not a new write.
func TestWriteArtifactsCountsAnExactDuplicate(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, streamOnlyRules)
	env.seedTitle(t, 950, registry.StateAvailable, "重复登记")
	engine := env.newEngine()

	row := registry.Artifact{
		TMDBID: int64Ptr(950), Season: intPtr(1), Episode: intPtr(1),
		Path: stringPtr("/media/tv/重复登记/S01E01.mp4"), Kind: stringPtr("mp4"),
	}
	if written, existing, err := engine.writeArtifacts(ctx, &registry.Title{TMDBID: 950}, []registry.Artifact{row}, 1); err != nil || written != 1 || existing != 0 {
		t.Fatalf("first write = (%d, %d, %v), want (1, 0, nil)", written, existing, err)
	}
	written, existing, err := engine.writeArtifacts(ctx, &registry.Title{TMDBID: 950}, []registry.Artifact{row}, 2)
	if err != nil {
		t.Fatalf("duplicate write: %v", err)
	}
	if written != 0 || existing != 1 {
		t.Fatalf("duplicate write = (%d, %d), want (0, 1)", written, existing)
	}
}

// TestWriteArtifactsRefusesAPathOwnedByOtherCoordinates is the collision that must
// not be counted as success: the path exists, but it registers a different fact.
func TestWriteArtifactsRefusesAPathOwnedByOtherCoordinates(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, streamOnlyRules)
	env.seedTitle(t, 951, registry.StateAvailable, "路径冲突")
	engine := env.newEngine()

	const path = "/media/tv/路径冲突/S01E01.mp4"
	if err := env.st.WriteArtifact(ctx, &registry.Artifact{
		TMDBID: int64Ptr(999), Season: intPtr(2), Episode: intPtr(5),
		Path: stringPtr(path), Kind: stringPtr("mp4"),
	}); err != nil {
		t.Fatalf("seed existing artifact: %v", err)
	}
	_, _, err := engine.writeArtifacts(ctx, &registry.Title{TMDBID: 951}, []registry.Artifact{{
		TMDBID: int64Ptr(951), Season: intPtr(1), Episode: intPtr(1),
		Path: stringPtr(path), Kind: stringPtr("mp4"),
	}}, 1)
	if err == nil || !errors.Is(err, ErrArtifactConflict) {
		t.Fatalf("writeArtifacts = %v, want ErrArtifactConflict", err)
	}
	rows, listErr := env.st.ListArtifactsByPath(ctx, path)
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(rows) != 1 || rows[0].TMDBID == nil || *rows[0].TMDBID != 999 {
		t.Fatalf("the existing row was changed: %+v", rows)
	}
}

type failingWriteStore struct{ Store }

func (failingWriteStore) RegisterMaterialized(context.Context, *registry.Artifact) (bool, error) {
	return false, errors.New("registry disk full")
}

func TestWriteArtifactsFailsClosedWhenTheStoreCannotVerify(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, streamOnlyRules)
	env.seedTitle(t, 952, registry.StateAvailable, "无法核对")
	engine := New(failingWriteStore{Store: env.st}, env.rules,
		WithUserStates(env.aux), WithArtifacts(env.aux), WithSourceRows(env.aux))

	row := registry.Artifact{
		TMDBID: int64Ptr(952), Season: intPtr(1), Episode: intPtr(1),
		Path: stringPtr("/media/tv/无法核对/S01E01.mp4"), Kind: stringPtr("mp4"),
	}
	// The failing store refuses every write, so this exercises the "write failed"
	// path; the lookup-capability check is exercised separately below.
	if _, _, err := engine.writeArtifacts(ctx, &registry.Title{TMDBID: 952}, []registry.Artifact{row}, 1); err == nil {
		t.Fatal("writeArtifacts accepted a failing store")
	}

	if err := env.st.WriteArtifact(ctx, &registry.Artifact{
		TMDBID: int64Ptr(952), Season: intPtr(1), Episode: intPtr(1),
		Path: row.Path, Kind: stringPtr("mp4"),
	}); err != nil {
		t.Fatalf("seed artifact: %v", err)
	}
	noLookup := New(writeOnlyStore{Store: env.st}, env.rules,
		WithUserStates(env.aux), WithArtifacts(env.aux), WithSourceRows(env.aux))
	if _, _, err := noLookup.writeArtifacts(ctx, &registry.Title{TMDBID: 952}, []registry.Artifact{row}, 2); err == nil {
		t.Fatal("writeArtifacts counted a duplicate without being able to verify its coordinates")
	} else if !errors.Is(err, ErrArtifactConflict) {
		t.Fatalf("writeArtifacts = %v, want ErrArtifactConflict", err)
	}
}

type writeOnlyStore struct{ Store }
