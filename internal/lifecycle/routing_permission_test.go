package lifecycle

// the routing decision is the single policy of an automated round, and
// a real download needs an explicit permission. These tests are the regression
// wall for the two failure modes that matter:
//
//   - a default deployment must never call a downloader (no external side
//     effect, no BT task, no cloud copy + delete);
//   - the permission must be read from the rules that are on disk *now*, because
//     a title is retried across rounds and `rk serve` runs for weeks.

import (
	"context"
	"errors"
	"fmt"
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

// TestSourcedPanWithoutPermissionNeverCallsDownloader is the default-deployment
// guarantee: a pan source is recorded, visible, and never downloaded.
func TestSourcedPanWithoutPermissionNeverCallsDownloader(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, streamOnlyRules)
	env.seedTitle(t, 900, registry.StateSourced, "默认串流")
	env.seedSource(t, 900, "pan", "/vol02/mount/默认串流", 10)

	calls := 0
	engine := env.newEngine(
		WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
			calls++
			return nil, errors.New("downloader must not be called without permission")
		})),
		WithMaterializer(MaterializerFunc(func(_ context.Context, _ MaterializeRequest) (*MaterializeResult, error) {
			t.Fatal("materializer must not be called for a pan-only title")
			return nil, nil
		})),
	)

	step, err := engine.Advance(ctx, 900)
	if err == nil || !errors.Is(err, ErrDownloadNotPermitted) {
		t.Fatalf("Advance error = %v, want ErrDownloadNotPermitted", err)
	}
	if calls != 0 {
		t.Fatalf("downloader calls = %d, want 0 (default deployment is stream-only)", calls)
	}
	if step.Reason != ReasonPermission {
		t.Fatalf("step.Reason = %q, want %q (%+v)", step.Reason, ReasonPermission, step)
	}
	if !strings.Contains(step.Detail, "download.auto") || !strings.Contains(step.Detail, "rk episode fetch") {
		t.Fatalf("detail does not explain how to permit or bypass the download: %s", step.Detail)
	}
	if env.state(t, 900) != registry.StateSourced {
		t.Fatalf("state = %s, want Sourced", env.state(t, 900))
	}
}

// TestSourcedPanPermissionAppliesOnTheNextRound is the cross-round half: round 1
// denies and does nothing, the operator then writes the permission, round 2
// downloads. It also pins that the decision is re-read per step, not cached in
// the engine.
func TestSourcedPanPermissionAppliesOnTheNextRound(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, streamOnlyRules)
	env.seedTitle(t, 901, registry.StateSourced, "后来许可")
	env.seedSource(t, 901, "pan", "/vol02/mount/后来许可", 10)

	calls := 0
	engine := env.newEngine(
		WithDownloader(DownloaderFunc(func(_ context.Context, req DownloadRequest) (*DownloadResult, error) {
			calls++
			return &DownloadResult{Files: []registry.Artifact{{
				Path:    stringPtr("/media/tv/后来许可 (2020)/后来许可 S01E01.mp4"),
				Kind:    stringPtr("mp4"),
				Season:  intPtr(1),
				Episode: intPtr(1),
			}}}, nil
		})),
	)

	if _, err := engine.Advance(ctx, 901); !errors.Is(err, ErrDownloadNotPermitted) {
		t.Fatalf("round 1 error = %v, want ErrDownloadNotPermitted", err)
	}
	if calls != 0 {
		t.Fatalf("downloader calls after round 1 = %d, want 0", calls)
	}

	env.writeRules(t, transferPermitRules)
	step, err := engine.Advance(ctx, 901)
	if err != nil {
		t.Fatalf("round 2 Advance: %v", err)
	}
	if calls != 1 {
		t.Fatalf("downloader calls after round 2 = %d, want 1", calls)
	}
	if step.To != registry.StateMaterialized {
		t.Fatalf("step = %+v, want Sourced→Materialized", step)
	}
	if !strings.Contains(step.Detail, "download=pan") {
		t.Fatalf("detail does not record the permitting route: %s", step.Detail)
	}
}

// TestSourcedPanPermissionWithdrawnBetweenRounds is the tightening case: a
// download attempt failed, and before the retry the permission was
// removed. The retry must not touch the external service again.
func TestSourcedPanPermissionWithdrawnBetweenRounds(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 902, registry.StateSourced, "撤回许可")
	env.seedSource(t, 902, "pan", "/vol02/mount/撤回许可", 10)

	calls := 0
	engine := env.newEngine(
		WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
			calls++
			return nil, errors.New("mount temporarily unreadable")
		})),
	)

	if _, err := engine.Advance(ctx, 902); err == nil {
		t.Fatal("round 1 must report the download failure")
	}
	if calls != 1 {
		t.Fatalf("downloader calls after round 1 = %d, want 1", calls)
	}
	if env.state(t, 902) != registry.StateSourced {
		t.Fatalf("state after a failed download = %s, want Sourced", env.state(t, 902))
	}

	env.writeRules(t, streamOnlyRules)
	step, err := engine.Advance(ctx, 902)
	if err == nil || !errors.Is(err, ErrDownloadNotPermitted) {
		t.Fatalf("round 2 error = %v, want ErrDownloadNotPermitted", err)
	}
	if calls != 1 {
		t.Fatalf("downloader calls after the permission was withdrawn = %d, want still 1", calls)
	}
	if step.Reason != ReasonPermission {
		t.Fatalf("step.Reason = %q, want %q", step.Reason, ReasonPermission)
	}
}

// TestSourcedExistingArtifactsSkipDownload is the "已有任务" answer: an earlier
// round (or a manual fetch) already produced the files, so the round advances
// instead of copying the show again.
func TestSourcedExistingArtifactsSkipDownload(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 903, registry.StateSourced, "已有产物")
	env.seedSource(t, 903, "pan", "/vol02/mount/已有产物", 10)
	// PR5: a registry row alone is not enough. The short-circuit now needs the
	// real local file at the registered path, so seed it in the temp media root.
	path := filepath.Join(env.dir, "media", "已有产物 (2020)", "已有产物 S01E01.mp4")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("already-landed-local-copy"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := env.st.WriteArtifact(ctx, &registry.Artifact{
		TMDBID:  int64Ptr(903),
		Path:    stringPtr(path),
		Kind:    stringPtr("mp4"),
		Season:  intPtr(1),
		Episode: intPtr(1),
	}); err != nil {
		t.Fatalf("WriteArtifact: %v", err)
	}

	calls := 0
	engine := env.newEngine(
		WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
			calls++
			return nil, errors.New("must not be called when the files already exist")
		})),
	)

	step, err := engine.Advance(ctx, 903)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if calls != 0 {
		t.Fatalf("downloader calls = %d, want 0 (existing_task)", calls)
	}
	if step.Reason != ReasonExistingTask {
		t.Fatalf("step.Reason = %q, want %q (%+v)", step.Reason, ReasonExistingTask, step)
	}
	if step.To != registry.StateMaterialized {
		t.Fatalf("step = %+v, want Sourced→Materialized: the files it wants already exist", step)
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

// TestSourcedBTPermittedWithoutAdapterIsDistinct: the permission can be granted,
// but this build has no unattended BT download. That is neither a permission
// refusal nor a materializer error, and it must never reach the pan downloader
// with a magnet URI.
func TestSourcedBTPermittedWithoutAdapterIsDistinct(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, `match:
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
`)
	env.seedTitle(t, 906, registry.StateSourced, "只有 BT")
	env.seedSource(t, 906, "bt", "magnet:?xt=urn:btih:deadbeef", 10)

	engine := env.newEngine(WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
		t.Fatal("the pan downloader must not receive a bt locator")
		return nil, nil
	})))

	step, err := engine.Advance(ctx, 906)
	if err == nil {
		t.Fatal("Advance must report that bt has no unattended adapter")
	}
	if step.Reason != ReasonChannelUnsupported {
		t.Fatalf("step.Reason = %q, want %q (%+v)", step.Reason, ReasonChannelUnsupported, step)
	}
	if !strings.Contains(step.Detail, "rk episode fetch --source bt") {
		t.Fatalf("detail does not name the manual path: %s", step.Detail)
	}
}

// TestMatchedOnlyPanSourceReportsPermission uses a stub finder that skips pan for
// lack of permission, and pins that the round says "permission", not
// "no_candidate", and that the queue payload carries the skipped channel.
func TestMatchedOnlyPanSourceReportsPermission(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, streamOnlyRules)
	env.seedTitle(t, 907, registry.StateMatched, "只有网盘")

	engine := env.newEngine(WithSourceFinder(SourceFinderFunc(func(_ context.Context, req SourceRequest) (*SourceResult, error) {
		if req.Route.Download {
			t.Fatal("the default rules must not grant a download")
		}
		return &SourceResult{
			Detail: "no streaming site configured",
			Skipped: []SourceSkip{{
				Kind: rules.SourceKindPan, Reason: SkipPermission,
				Detail: "download.auto is off",
			}},
		}, nil
	})))

	step, err := engine.Advance(ctx, 907)
	if err == nil || !errors.Is(err, ErrDownloadNotPermitted) {
		t.Fatalf("Advance error = %v, want ErrDownloadNotPermitted", err)
	}
	if step.Reason != ReasonPermission {
		t.Fatalf("step.Reason = %q, want %q (%+v)", step.Reason, ReasonPermission, step)
	}
	if !strings.Contains(step.Detail, "skipped pan=permission") {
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
	if !strings.Contains(payload, `"reason":"permission"`) || !strings.Contains(payload, `"skipped"`) {
		t.Fatalf("queue payload does not explain the refusal: %s", payload)
	}
	if env.state(t, 907) != registry.StateMatched {
		t.Fatalf("state = %s, want Matched", env.state(t, 907))
	}
}

// TestMatchedFindSourcesSeesTheResolvedRoute proves candidate acquisition and
// materialization share the decision object: the finder receives the same
// permission the materialize step will enforce.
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
		t.Error("the manual repair must probe every configured channel")
	}
	if requests[1].Route.Prefer[0] != rules.SourceKindBT {
		t.Errorf("manual route = %+v, want the same decision reported", requests[1].Route)
	}
}

// artifactListerFunc adapts a function to ArtifactStore. The tests use it to act
// inside the window between the step's decision and the pre-copy re-check, which
// is where a human edit of rules.yaml lands.
type artifactListerFunc func(ctx context.Context, tmdbID int64) ([]registry.Artifact, error)

func (f artifactListerFunc) ListArtifactsByTitle(ctx context.Context, tmdbID int64) ([]registry.Artifact, error) {
	return f(ctx, tmdbID)
}

// failingWriteStore keeps every Store behaviour except artifact registration,
// which always fails: the "copied files, registry write failed" case.
type failingWriteStore struct{ Store }

func (failingWriteStore) RegisterMaterialized(context.Context, *registry.Artifact) (bool, error) {
	return false, errors.New("registry disk full")
}

func (failingWriteStore) WriteCopiedArtifacts(context.Context, []registry.Artifact) (int, int, error) {
	return 0, 0, errors.New("registry disk full")
}

// TestSourcedPanUnverifiableRulesCloseLanding is the fail-closed guarantee for
// the reported risk: the process holds a snapshot that grants `download: true`,
// the file on disk is then removed or truncated, and the next step must not act
// on the grant it can no longer verify. Streaming may keep using the snapshot;
// a copy that can delete the cloud source may not.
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
			calls := 0
			engine := env.newEngine(WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
				calls++
				return nil, errors.New("a landing copy must not start on an unverifiable permission")
			})))

			tc.corrupt(t, env)

			step, err := engine.Advance(ctx, tmdbID)
			if err == nil || !errors.Is(err, ErrRulesUnverified) {
				t.Fatalf("Advance error = %v, want ErrRulesUnverified", err)
			}
			if calls != 0 {
				t.Fatalf("downloader calls = %d, want 0 (the grant could not be verified)", calls)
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

// TestSourcedPanRecheckClosesLandingWhenRulesBreakBeforeTheCopy is the second
// read: the step resolves a valid permission, then the file
// becomes unparsable while the step is reading stores. The copy must not start.
func TestSourcedPanRecheckClosesLandingWhenRulesBreakBeforeTheCopy(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 921, registry.StateSourced, "读源时规则坏了")
	env.seedSource(t, 921, "pan", "/vol02/mount/读源时规则坏了", 10)

	calls := 0
	engine := env.newEngine(
		WithArtifacts(artifactListerFunc(func(ctx context.Context, tmdbID int64) ([]registry.Artifact, error) {
			env.writeRules(t, "routing: [\n  - when: {}\n    action: down\n")
			return env.aux.ListArtifactsByTitle(ctx, tmdbID)
		})),
		WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
			calls++
			return nil, errors.New("the copy must not start after the re-check failed")
		})),
	)

	step, err := engine.Advance(ctx, 921)
	if err == nil || !errors.Is(err, ErrRulesUnverified) {
		t.Fatalf("Advance error = %v, want ErrRulesUnverified", err)
	}
	if calls != 0 {
		t.Fatalf("downloader calls = %d, want 0", calls)
	}
	if step.Reason != ReasonRulesUnverified {
		t.Fatalf("step.Reason = %q, want %q (%+v)", step.Reason, ReasonRulesUnverified, step)
	}
}

// TestSourcedPanRecheckHonoursTighterRulesBeforeTheCopy is the same window, with
// a file that still parses: the operator withdrew the permission mid-step. The
// re-check resolves the decision again instead of reusing the step's.
func TestSourcedPanRecheckHonoursTighterRulesBeforeTheCopy(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 922, registry.StateSourced, "读源时收紧")
	env.seedSource(t, 922, "pan", "/vol02/mount/读源时收紧", 10)

	calls := 0
	engine := env.newEngine(
		WithArtifacts(artifactListerFunc(func(ctx context.Context, tmdbID int64) ([]registry.Artifact, error) {
			env.writeRules(t, streamOnlyRules)
			return env.aux.ListArtifactsByTitle(ctx, tmdbID)
		})),
		WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
			calls++
			return nil, errors.New("the copy must not start after the permission was withdrawn")
		})),
	)

	step, err := engine.Advance(ctx, 922)
	if err == nil || !errors.Is(err, ErrDownloadNotPermitted) {
		t.Fatalf("Advance error = %v, want ErrDownloadNotPermitted", err)
	}
	if calls != 0 {
		t.Fatalf("downloader calls = %d, want 0", calls)
	}
	if step.Reason != ReasonPermission {
		t.Fatalf("step.Reason = %q, want %q (%+v)", step.Reason, ReasonPermission, step)
	}
}

// TestSourcedPanRegistrationFailureKeepsTheCloudSource is the pre-registry
// deletion risk: the copy succeeded, the artifact row did not. The downloader was
// never asked to delete, so the cloud source is still there for the retry, and
// the step says so instead of claiming a completed transfer.
func TestSourcedPanRegistrationFailureKeepsTheCloudSource(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 923, registry.StateSourced, "登记失败")
	env.seedSource(t, 923, "pan", "/vol02/mount/登记失败", 10)

	var got DownloadRequest
	calls, deleted := 0, 0
	engine := New(failingWriteStore{Store: env.st}, env.rules,
		WithUserStates(env.aux),
		WithArtifacts(env.aux),
		WithSourceRows(env.aux),
		WithDownloader(DownloaderFunc(func(_ context.Context, req DownloadRequest) (*DownloadResult, error) {
			calls++
			got = req
			// A downloader that honours the request deletes only when asked.
			if req.DeleteAfterCopy {
				deleted = 12
			}
			return &DownloadResult{
				Files: []registry.Artifact{{
					Path:    stringPtr("/media/tv/登记失败/S01E01.mp4"),
					Kind:    stringPtr("mp4"),
					Season:  intPtr(1),
					Episode: intPtr(1),
				}},
				Bytes:   1 << 30,
				Deleted: deleted,
			}, nil
		})),
	)

	step, err := engine.Advance(ctx, 923)
	if err == nil {
		t.Fatal("Advance must report the failed registration")
	}
	if calls != 1 {
		t.Fatalf("downloader calls = %d, want 1", calls)
	}
	if got.DeleteAfterCopy {
		t.Fatal("the downloader must not be allowed to delete the source before the artifact rows exist")
	}
	if deleted != 0 {
		t.Fatalf("deleted = %d, want 0 (nothing may be cleaned before registration)", deleted)
	}
	if step.Reason != ReasonFailed {
		t.Fatalf("step.Reason = %q, want %q (%+v)", step.Reason, ReasonFailed, step)
	}
	failure := err.Error()
	if !strings.Contains(failure, "staging retained") || !strings.Contains(failure, "source not deleted") {
		t.Fatalf("error does not report the retained staging copy: %s", failure)
	}
	if strings.Contains(step.Detail, "staging retained") || strings.Contains(failure, "deleted=") {
		t.Fatalf("a failed registration must not claim a completed copy or a cleanup: detail=%s err=%s", step.Detail, failure)
	}
	rows, listErr := env.aux.ListArtifactsByTitle(ctx, 923)
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(rows) != 0 {
		t.Fatalf("artifacts = %+v, want none", rows)
	}
	if env.state(t, 923) != registry.StateSourced {
		t.Fatalf("state = %s, want Sourced (a retry must still find the cloud source)", env.state(t, 923))
	}
}

// TestSourcedPanUnlabelledQualityCannotProveTheFloor pins the landing half of
// min_quality: a stream may trust the hint, a copy may not. The pan source row
// carries no resolution at all, so there is no evidence it meets 1080p.
func TestSourcedPanUnlabelledQualityCannotProveTheFloor(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, `match:
  auto_accept_score: 0.85
routing:
  - when: {}
    action: download
    prefer: [pan]
    min_quality: 1080p
download:
  auto: true
  kinds: [pan]
lifecycle:
  prune:
    enabled: false
`)
	env.seedTitle(t, 924, registry.StateSourced, "未标网盘剧")
	env.seedSource(t, 924, "pan", "/vol02/mount/未标网盘剧", 10)

	calls := 0
	engine := env.newEngine(WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
		calls++
		return nil, errors.New("an unlabelled landing candidate cannot prove min_quality")
	})))

	step, err := engine.Advance(ctx, 924)
	if err == nil || !errors.Is(err, ErrQualityUnknown) {
		t.Fatalf("Advance error = %v, want ErrQualityUnknown", err)
	}
	if calls != 0 {
		t.Fatalf("downloader calls = %d, want 0", calls)
	}
	if step.Reason != ReasonQualityUnproven {
		t.Fatalf("step.Reason = %q, want %q (%+v)", step.Reason, ReasonQualityUnproven, step)
	}
	if !strings.Contains(step.Detail, "min_quality=1080p") || !strings.Contains(step.Detail, "no resolution") {
		t.Fatalf("detail does not name the floor and the missing evidence: %s", step.Detail)
	}
	if errors.Is(err, ErrQualityBelowFloor) {
		t.Fatalf("unproven quality must not be reported as a measured miss: %v", err)
	}
}

// TestSourcedPanLabelledQualityMeetsTheFloorAndLands is the control for the test
// above: with advertised evidence the same rule lands the copy.
func TestSourcedPanLabelledQualityMeetsTheFloorAndLands(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, `match:
  auto_accept_score: 0.85
routing:
  - when: {}
    action: download
    prefer: [pan]
    min_quality: 1080p
download:
  auto: true
  kinds: [pan]
lifecycle:
  prune:
    enabled: false
`)
	env.seedTitle(t, 925, registry.StateSourced, "有标网盘剧")
	quality := "1080p"
	if _, err := env.st.UpsertSource(ctx, &registry.Source{
		TMDBID: int64Ptr(925), Kind: stringPtr("pan"), Locator: stringPtr("/vol02/mount/有标网盘剧"),
		Quality: &quality, Alive: boolPtr(true), Priority: intPtr(10),
	}); err != nil {
		t.Fatalf("UpsertSource: %v", err)
	}

	calls := 0
	engine := env.newEngine(WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
		calls++
		return &DownloadResult{Files: []registry.Artifact{{
			Path:    stringPtr("/media/tv/有标网盘剧/S01E01.mp4"),
			Kind:    stringPtr("mp4"),
			Season:  intPtr(1),
			Episode: intPtr(1),
		}}}, nil
	})))

	if _, err := engine.Advance(ctx, 925); err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if calls != 1 {
		t.Fatalf("downloader calls = %d, want 1", calls)
	}
	if env.state(t, 925) != registry.StateMaterialized {
		t.Fatalf("state = %s, want Materialized", env.state(t, 925))
	}
}

// TestMatchedUnverifiableRulesReportRulesUnverified keeps the source-step answer
// distinct too: with an unreadable rule file the finder skips pan (it cannot
// verify a landing permission), and the round must say "unverified", not
// "permission off" — the operator's fix is the file, not download.auto.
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
				Kind: rules.SourceKindPan, Reason: SkipPermission,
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

// TestMaterializeEpisodesIgnoresLandingChannels is the repair-vs-landing contract: an
// explicit stream repair reuses the round's materialization, but it must not
// inherit the round's landing permission. The automatic rule here prefers pan and
// `download:` permits it, so a repaired title that also has a pan row is exactly
// the case where "just copy it" would be wrong.
func TestMaterializeEpisodesIgnoresLandingChannels(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 930, registry.StateAvailable, "重建剧")
	env.seedSource(t, 930, "pan", "/vol02/mount/重建剧", 10)
	env.seedCoordSource(t, 930, "cms", "demoalpha|42", 1, 1, 20)
	env.seedCoordSource(t, 930, "cms", "demoalpha|43", 1, 2, 20)

	downloads := 0
	var got MaterializeRequest
	engine := env.newEngine(
		WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
			downloads++
			return nil, errors.New("an explicit repair must never download")
		})),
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
	if downloads != 0 {
		t.Fatalf("downloader calls = %d, want 0 (a rebuild is a stream repair)", downloads)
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

	downloads := 0
	engine := env.newEngine(
		WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
			downloads++
			return nil, errors.New("an explicit repair must never download")
		})),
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
	if downloads != 0 {
		t.Fatalf("downloader calls = %d, want 0", downloads)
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

	downloads := 0
	var got MaterializeRequest
	engine := env.newEngine(
		WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
			downloads++
			return nil, errors.New("backfill must never download")
		})),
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
	if downloads != 0 {
		t.Fatalf("downloader calls = %d, want 0", downloads)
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

// --- Pan handoff: permission → transfer → copy → register → cleanup ---

const testShareURL = "https://drive.example/s/abc123"

// handoffLog records the order of the external/materialization effects, so a test can
// assert that registration happened before cleanup.
type handoffLog struct {
	events []string
}

func (l *handoffLog) add(event string) { l.events = append(l.events, event) }

func (l *handoffLog) index(event string) int {
	for i, got := range l.events {
		if got == event {
			return i
		}
	}
	return -1
}

// TestSourcedShareWithoutPermissionNeverStartsATransfer is the wiring premise:
// the routing permission is checked *before* any handoff, so a default deployment
// never asks QAS to transfer anything.
func TestSourcedShareWithoutPermissionNeverStartsATransfer(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, streamOnlyRules)
	env.seedTitle(t, 940, registry.StateSourced, "分享剧")
	env.seedSource(t, 940, "pan", testShareURL, 10)

	prepares := 0
	engine := env.newEngine(
		WithTransferPreparer(TransferPreparerFunc(func(_ context.Context, _ PrepareRequest) (*PrepareResult, error) {
			prepares++
			return &PrepareResult{MountPath: "/mnt/rclone/rk/x"}, nil
		})),
		WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
			t.Fatal("downloader must not run without a landing permission")
			return nil, nil
		})),
	)

	step, err := engine.Advance(ctx, 940)
	if err == nil || !errors.Is(err, ErrDownloadNotPermitted) {
		t.Fatalf("Advance error = %v, want ErrDownloadNotPermitted", err)
	}
	if prepares != 0 {
		t.Fatalf("transfer prepares = %d, want 0 (no permission, no external task)", prepares)
	}
	if step.Reason != ReasonPermission {
		t.Fatalf("step.Reason = %q, want %q", step.Reason, ReasonPermission)
	}
}

// TestSourcedShareTransferRequiresAnAdapter: a share locator cannot be copied as
// if it were a mount path. Without a handoff the step says so instead of failing
// with a confusing "path is outside the mount root".
func TestSourcedShareTransferRequiresAnAdapter(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 941, registry.StateSourced, "分享剧")
	env.seedSource(t, 941, "pan", testShareURL, 10)

	engine := env.newEngine(WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
		t.Fatal("the copy step must not receive a share URL")
		return nil, nil
	})))

	step, err := engine.Advance(ctx, 941)
	if err == nil || !errors.Is(err, ErrNoTransferAdapter) {
		t.Fatalf("Advance error = %v, want ErrNoTransferAdapter", err)
	}
	if step.Reason != ReasonChannelUnsupported {
		t.Fatalf("step.Reason = %q, want %q (%+v)", step.Reason, ReasonChannelUnsupported, step)
	}
	if !strings.Contains(step.Detail, "share link") {
		t.Fatalf("detail does not explain the share/mount distinction: %s", step.Detail)
	}
}

// TestSourcedShareHandoffRegistersBeforeCleanup is the ordering contract:
// transfer → copy → artifact rows → cleanup. Cleanup must never come earlier, and
// the step must report the transfer facts separately from the copy facts.
func TestSourcedShareHandoffRegistersBeforeCleanup(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 942, registry.StateSourced, "分享剧")
	env.seedCoordSource(t, 942, "pan", testShareURL, 1, 1, 10)

	log := &handoffLog{}
	var preparedMount string
	engine := env.newEngine(
		WithTransferPreparer(TransferPreparerFunc(func(_ context.Context, req PrepareRequest) (*PrepareResult, error) {
			log.add("prepare")
			if req.ShareURL != testShareURL {
				t.Fatalf("prepare share = %q, want the source locator", req.ShareURL)
			}
			if !req.Route.Download {
				t.Fatal("prepare ran without the landing permission")
			}
			preparedMount = "/mnt/rclone/rk/task-1"
			return &PrepareResult{
				ShareURL: req.ShareURL, MountPath: preparedMount,
				TaskName: "rk-task-1", SavePath: "/rk/rk-task-1", PriorMount: true, MediaFiles: 2,
				Detail: "transfer prior_mount=true",
			}, nil
		})),
		WithDownloader(DownloaderFunc(func(_ context.Context, req DownloadRequest) (*DownloadResult, error) {
			log.add("copy")
			if req.MountPath != preparedMount {
				t.Fatalf("copy mount = %q, want the prepared mount path %q", req.MountPath, preparedMount)
			}
			if req.DeleteAfterCopy {
				t.Fatal("the copy step asked for a pre-registration delete")
			}
			return &DownloadResult{
				Files: []registry.Artifact{{
					Path:    stringPtr("/media/tv/分享剧/S01E01.mp4"),
					Kind:    stringPtr("mp4"),
					Season:  intPtr(1),
					Episode: intPtr(1),
				}},
				SourceFiles: []string{"/mnt/rclone/rk/task-1/S01E01.mp4"},
				Bytes:       1024,
			}, nil
		})),
		WithStagingAuditor(StagingAuditorFunc(func(_ context.Context, req AuditStagingRequest) (StagingAudit, error) {
			log.add("audit")
			if req.TaskName != "rk-task-1" || req.SavePath != "/rk/rk-task-1" || req.ShareURL != testShareURL {
				t.Fatalf("audit request = %+v, want the prepared transfer identity", req)
			}
			if req.TMDBID != 942 || req.Season != 1 {
				t.Fatalf("audit identity = tmdb %d season %d, want 942/1", req.TMDBID, req.Season)
			}
			if len(req.RegisteredPaths) != 1 || req.RegisteredPaths[0] != "/mnt/rclone/rk/task-1/S01E01.mp4" {
				t.Fatalf("audit registered paths = %v, want the staging files the copy read", req.RegisteredPaths)
			}
			return StagingAudit{Retained: true, Eligible: true, Detail: "eligible=true"}, nil
		})),
	)

	step, err := engine.Advance(ctx, 942)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	prepareAt, copyAt, auditAt := log.index("prepare"), log.index("copy"), log.index("audit")
	if prepareAt < 0 || copyAt < 0 || auditAt < 0 {
		t.Fatalf("effects = %v, want prepare, copy and audit", log.events)
	}
	if !(prepareAt < copyAt && copyAt < auditAt) {
		t.Fatalf("effect order = %v, want prepare < copy < audit", log.events)
	}
	// The artifact must exist before the cleanup could be observed: the row is the
	// registration evidence the ordering is about.
	rows, listErr := env.aux.ListArtifactsByTitle(ctx, 942)
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(rows) != 1 {
		t.Fatalf("artifacts = %+v, want the one registered copy", rows)
	}
	if !strings.Contains(step.Detail, "transfer staging=rk-task-1") || !strings.Contains(step.Detail, "prior_mount=true") {
		t.Fatalf("detail does not report the transfer facts: %s", step.Detail)
	}
	if !strings.Contains(step.Detail, "staging retained: local registration complete") {
		t.Fatalf("detail does not report the retained staging: %s", step.Detail)
	}
	if strings.Contains(step.Detail, "staging cleaned") {
		t.Fatalf("detail claims a cleanup this build must never perform: %s", step.Detail)
	}
	if env.state(t, 942) != registry.StateMaterialized {
		t.Fatalf("state = %s, want Materialized", env.state(t, 942))
	}
}

// TestSourcedShareRegistrationFailureKeepsTheStaging: the copy landed but the
// artifact row did not. Cleanup must not run, so the cloud copy and the task
// survive for the retry.
func TestSourcedShareRegistrationFailureKeepsTheStaging(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 943, registry.StateSourced, "登记失败")
	env.seedSource(t, 943, "pan", testShareURL, 10)

	audits := 0
	engine := New(failingWriteStore{Store: env.st}, env.rules,
		WithUserStates(env.aux),
		WithArtifacts(env.aux),
		WithSourceRows(env.aux),
		WithTransferPreparer(TransferPreparerFunc(func(_ context.Context, req PrepareRequest) (*PrepareResult, error) {
			return &PrepareResult{
				ShareURL: req.ShareURL, MountPath: "/mnt/rclone/rk/task-2",
				TaskName: "rk-task-2", SavePath: "/rk/rk-task-2",
			}, nil
		})),
		WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
			return &DownloadResult{Files: []registry.Artifact{{
				Path: stringPtr("/media/tv/登记失败/S01E01.mp4"),
				Kind: stringPtr("mp4"),
			}}}, nil
		})),
		WithStagingAuditor(StagingAuditorFunc(func(_ context.Context, _ AuditStagingRequest) (StagingAudit, error) {
			audits++
			return StagingAudit{Retained: true, Eligible: true}, nil
		})),
	)

	step, err := engine.Advance(ctx, 943)
	if err == nil {
		t.Fatal("Advance must report the failed registration")
	}
	if audits != 0 {
		t.Fatalf("staging audits = %d, want 0 (registration failed, staging must survive)", audits)
	}
	if !strings.Contains(err.Error(), "staging retained") {
		t.Fatalf("error does not report the retained staging: %v", err)
	}
	if step.Reason != ReasonFailed {
		t.Fatalf("step.Reason = %q, want %q", step.Reason, ReasonFailed)
	}
	if env.state(t, 943) != registry.StateSourced {
		t.Fatalf("state = %s, want Sourced (retry next round)", env.state(t, 943))
	}
}

// TestSourcedShareTransferPendingIsRetryable: a transfer accepted but not visible
// under the mount is a retryable external state with its own reason, and it never
// copies or cleans anything.
func TestSourcedShareTransferPendingIsRetryable(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 944, registry.StateSourced, "转存中")
	env.seedSource(t, 944, "pan", testShareURL, 10)

	copies, audits := 0, 0
	engine := env.newEngine(
		WithTransferPreparer(TransferPreparerFunc(func(_ context.Context, _ PrepareRequest) (*PrepareResult, error) {
			return nil, fmt.Errorf("%w: mount path not readable yet", ErrTransferPending)
		})),
		WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
			copies++
			return nil, errors.New("must not copy before the mount is readable")
		})),
		WithStagingAuditor(StagingAuditorFunc(func(_ context.Context, _ AuditStagingRequest) (StagingAudit, error) {
			audits++
			return StagingAudit{Retained: true}, nil
		})),
	)

	step, err := engine.Advance(ctx, 944)
	if err == nil || !errors.Is(err, ErrTransferPending) {
		t.Fatalf("Advance error = %v, want ErrTransferPending", err)
	}
	if step.Reason != ReasonTransferPending {
		t.Fatalf("step.Reason = %q, want %q (%+v)", step.Reason, ReasonTransferPending, step)
	}
	if copies != 0 || audits != 0 {
		t.Fatalf("copies=%d audits=%d, want no copy and no staging audit while the transfer is pending", copies, audits)
	}
}

// TestSourcedShareCancellationIsRetryableAndClean: a shutdown during the transfer
// is reported as retryable and takes no destructive action.
func TestSourcedShareCancellationIsRetryableAndClean(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 945, registry.StateSourced, "取消")
	env.seedSource(t, 945, "pan", testShareURL, 10)

	audits := 0
	engine := env.newEngine(
		WithTransferPreparer(TransferPreparerFunc(func(_ context.Context, _ PrepareRequest) (*PrepareResult, error) {
			return nil, fmt.Errorf("transfer interrupted: %w", context.Canceled)
		})),
		WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
			t.Fatal("cancelled transfer must not copy")
			return nil, nil
		})),
		WithStagingAuditor(StagingAuditorFunc(func(_ context.Context, _ AuditStagingRequest) (StagingAudit, error) {
			audits++
			return StagingAudit{Retained: true}, nil
		})),
	)

	step, err := engine.Advance(ctx, 945)
	if err == nil {
		t.Fatal("Advance must report the cancelled transfer")
	}
	if step.Reason != ReasonTransferPending {
		t.Fatalf("step.Reason = %q, want %q (%+v)", step.Reason, ReasonTransferPending, step)
	}
	if audits != 0 {
		t.Fatalf("staging audits = %d, want 0", audits)
	}
}

// TestSourcedMountPathLocatorSkipsTheHandoff keeps the older deployment working:
// a locator that already names a mount directory never goes through a transfer,
// and it is not treated as a staging this round may report.
func TestSourcedMountPathLocatorSkipsTheHandoff(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 946, registry.StateSourced, "挂载路径")
	env.seedSource(t, 946, "pan", "/mnt/example-drive/挂载路径", 10)

	prepares, audits := 0, 0
	engine := env.newEngine(
		WithTransferPreparer(TransferPreparerFunc(func(_ context.Context, _ PrepareRequest) (*PrepareResult, error) {
			prepares++
			return &PrepareResult{MountPath: "/mnt/rclone/x"}, nil
		})),
		WithDownloader(DownloaderFunc(func(_ context.Context, req DownloadRequest) (*DownloadResult, error) {
			if req.MountPath != "/mnt/example-drive/挂载路径" {
				t.Fatalf("copy path = %q, want the mount locator unchanged", req.MountPath)
			}
			return &DownloadResult{Files: []registry.Artifact{{
				Path: stringPtr("/media/tv/挂载路径/S01E01.mp4"),
				Kind: stringPtr("mp4"),
			}}}, nil
		})),
		WithStagingAuditor(StagingAuditorFunc(func(_ context.Context, _ AuditStagingRequest) (StagingAudit, error) {
			audits++
			return StagingAudit{Retained: true}, nil
		})),
	)

	step, err := engine.Advance(ctx, 946)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if prepares != 0 {
		t.Fatalf("transfer prepares = %d, want 0 for a mount-path locator", prepares)
	}
	if audits != 0 {
		t.Fatalf("staging audits = %d, want 0 (nothing was staged by this round)", audits)
	}
	if !strings.Contains(step.Detail, "locator was a mount path") {
		t.Fatalf("detail does not explain why nothing was cleaned: %s", step.Detail)
	}
}

// TestSourcedSharePermissionWithdrawnDuringTransfer is the long-transfer hazard:
// the permission was valid when the transfer started, the operator tightened the
// rules while QAS was running, and the copy must not start. The staging stays (no
// copy, no cleanup) so the retry after re-granting finds the files again.
func TestSourcedSharePermissionWithdrawnDuringTransfer(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 947, registry.StateSourced, "转存期间收紧")
	env.seedSource(t, 947, "pan", testShareURL, 10)

	copies, audits := 0, 0
	engine := env.newEngine(
		WithTransferPreparer(TransferPreparerFunc(func(_ context.Context, req PrepareRequest) (*PrepareResult, error) {
			// The transfer ran long enough for the operator to withdraw the landing
			// permission.
			env.writeRules(t, streamOnlyRules)
			return &PrepareResult{
				ShareURL: req.ShareURL, MountPath: "/mnt/rclone/rk/task-3",
				TaskName: "rk-task-3", SavePath: "/rk/rk-task-3", MediaFiles: 1,
			}, nil
		})),
		WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
			copies++
			return nil, errors.New("the copy must not start after the permission was withdrawn")
		})),
		WithStagingAuditor(StagingAuditorFunc(func(_ context.Context, _ AuditStagingRequest) (StagingAudit, error) {
			audits++
			return StagingAudit{Retained: true, Eligible: true}, nil
		})),
	)

	step, err := engine.Advance(ctx, 947)
	if err == nil || !errors.Is(err, ErrDownloadNotPermitted) {
		t.Fatalf("Advance error = %v, want ErrDownloadNotPermitted", err)
	}
	if copies != 0 || audits != 0 {
		t.Fatalf("copies=%d audits=%d, want neither after the withdrawal", copies, audits)
	}
	if step.Reason != ReasonPermission {
		t.Fatalf("step.Reason = %q, want %q (%+v)", step.Reason, ReasonPermission, step)
	}
	if !strings.Contains(step.Detail, "staging kept") {
		t.Fatalf("detail does not say the staging was kept: %s", step.Detail)
	}
}

func TestSourcedShareQualityFloorTightenedDuringTransfer(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 949, registry.StateSourced, "转存期间提高画质下限")
	env.seedSource(t, 949, "pan", testShareURL, 10)

	copies := 0
	engine := env.newEngine(
		WithTransferPreparer(TransferPreparerFunc(func(_ context.Context, req PrepareRequest) (*PrepareResult, error) {
			env.writeRules(t, strings.Replace(transferPermitRules, "action: download",
				"action: download\n    min_quality: 2160p", 1))
			return &PrepareResult{
				ShareURL: req.ShareURL, MountPath: "/mnt/rclone/rk/task",
				TaskName: "rk-task", SavePath: "/rk/rk-task", MediaFiles: 1,
			}, nil
		})),
		WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
			copies++
			return nil, errors.New("copy must obey the current quality floor")
		})),
	)
	step, err := engine.Advance(ctx, 949)
	if err == nil || copies != 0 || (step.Reason != ReasonQuality && step.Reason != ReasonQualityUnproven) {
		t.Fatalf("advance = %+v, %v, copies=%d, want quality refusal before copy", step, err, copies)
	}
	if !strings.Contains(step.Detail, "staging kept") {
		t.Fatalf("detail = %s, want retained staging", step.Detail)
	}
}

// TestSourcedShareCleanupRefusalIsReportedAsRetained: a cleaner that refuses for
// lack of evidence must not be reported as a successful cleanup.
func TestSourcedShareCleanupRefusalIsReportedAsRetained(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 948, registry.StateSourced, "暂存有疑")
	env.seedSource(t, 948, "pan", testShareURL, 10)

	engine := env.newEngine(
		WithTransferPreparer(TransferPreparerFunc(func(_ context.Context, req PrepareRequest) (*PrepareResult, error) {
			return &PrepareResult{
				ShareURL: req.ShareURL, MountPath: "/mnt/rclone/rk/task-4",
				TaskName: "rk-task-4", SavePath: "/rk/rk-task-4", MediaFiles: 1,
			}, nil
		})),
		WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
			return &DownloadResult{Files: []registry.Artifact{{
				Path:    stringPtr("/media/tv/暂存有疑/S01E01.mp4"),
				Kind:    stringPtr("mp4"),
				Season:  intPtr(1),
				Episode: intPtr(1),
			}}}, nil
		})),
		WithStagingAuditor(StagingAuditorFunc(func(_ context.Context, _ AuditStagingRequest) (StagingAudit, error) {
			return StagingAudit{Retained: true, Eligible: false, Reason: "staging media is not a registered file of this copy", Detail: "local_media=2 registered_media=1 eligible=false"}, nil
		})),
	)

	step, err := engine.Advance(ctx, 948)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if !strings.Contains(step.Detail, "staging retained: local registration complete; staging media is not a registered file of this copy") {
		t.Fatalf("detail does not report the retained staging with its reason: %s", step.Detail)
	}
	if strings.Contains(step.Detail, "staging cleaned") {
		t.Fatalf("a refused cleanup was reported as cleaned: %s", step.Detail)
	}
	// The title still advances: the library copy is registered; only the staging
	// housekeeping was refused.
	if env.state(t, 948) != registry.StateMaterialized {
		t.Fatalf("state = %s, want Materialized", env.state(t, 948))
	}
}

// --- duplicate vs conflicting artifact registration ---------------------------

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

func TestSourcedPanPartialRegistrationCannotSkipRetry(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 957, registry.StateSourced, "登记重试")
	env.seedSource(t, 957, "pan", "/fixture/share", 10)
	first, second := "/fixture/library/E01.mp4", "/fixture/library/E02.mp4"
	if err := env.st.WriteArtifact(ctx, &registry.Artifact{
		TMDBID: int64Ptr(558), Path: &second, Kind: stringPtr("mp4"),
	}); err != nil {
		t.Fatal(err)
	}
	copies := 0
	engine := env.newEngine(WithDownloader(DownloaderFunc(func(context.Context, DownloadRequest) (*DownloadResult, error) {
		copies++
		return &DownloadResult{Files: []registry.Artifact{
			{Path: &first, Season: intPtr(1), Episode: intPtr(1), Kind: stringPtr("mp4")},
			{Path: &second, Season: intPtr(1), Episode: intPtr(2), Kind: stringPtr("mp4")},
		}}, nil
	})))
	for i := 0; i < 2; i++ {
		step, err := engine.Advance(ctx, 957)
		if !errors.Is(err, ErrArtifactConflict) || step.To != registry.StateSourced {
			t.Fatalf("attempt %d = %+v, %v, want collision and Sourced", i+1, step, err)
		}
	}
	rows, err := env.aux.ListArtifactsByTitle(ctx, 957)
	if err != nil || len(rows) != 0 || copies != 2 {
		t.Fatalf("rows = %+v, err = %v, copies = %d, want rollback and retry", rows, err, copies)
	}
}

// TestSourcedPanArtifactCollisionBlocksTheStagingAudit is the end-to-end version:
// the copy reports a destination already registered to another work, so the round
// fails at registration and never reaches the staging audit.
func TestSourcedPanArtifactCollisionBlocksTheStagingAudit(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, transferPermitRules)
	env.seedTitle(t, 953, registry.StateSourced, "碰撞")
	env.seedSource(t, 953, "pan", "/vol02/mount/碰撞", 10)

	const path = "/media/tv/碰撞/S01E01.mp4"
	if err := env.st.WriteArtifact(ctx, &registry.Artifact{
		TMDBID: int64Ptr(999), Season: intPtr(3), Episode: intPtr(1),
		Path: stringPtr(path), Kind: stringPtr("mp4"),
	}); err != nil {
		t.Fatalf("seed conflicting artifact: %v", err)
	}
	audits := 0
	engine := env.newEngine(
		WithDownloader(DownloaderFunc(func(_ context.Context, _ DownloadRequest) (*DownloadResult, error) {
			return &DownloadResult{
				Files:       []registry.Artifact{{Path: stringPtr(path), Kind: stringPtr("mp4"), Season: intPtr(1), Episode: intPtr(1)}},
				SourceFiles: []string{"/vol02/mount/碰撞/S01E01.mp4"},
			}, nil
		})),
		WithStagingAuditor(StagingAuditorFunc(func(_ context.Context, _ AuditStagingRequest) (StagingAudit, error) {
			audits++
			return StagingAudit{Retained: true, Eligible: true}, nil
		})),
	)

	_, err := engine.Advance(ctx, 953)
	if err == nil || !errors.Is(err, ErrArtifactConflict) {
		t.Fatalf("Advance error = %v, want ErrArtifactConflict", err)
	}
	if audits != 0 {
		t.Fatalf("staging audits = %d, want 0 after a registration collision", audits)
	}
	if env.state(t, 953) != registry.StateSourced {
		t.Fatalf("state = %s, want Sourced", env.state(t, 953))
	}
}
