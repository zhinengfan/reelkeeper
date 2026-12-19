package lifecycle

// Engine-level regressions: a persisted withdrawal marker must stop the automatic
// round before any request/file/copy, cover future episodes at title scope, affect
// only the marked episode at episode scope, and stop blocking after a restore. The
// real store + real rules engine are used so the guard is exercised through the
// production interfaces (not a fake list).

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// withdrawEngineFixture wires the production store and registry adapters.
type withdrawEngineFixture struct {
	dir   string
	db    string
	st    *store.Store
	aux   *RegistryStore
	rules *rules.Engine
}

func newWithdrawEngineFixture(t *testing.T, rulesBody string) *withdrawEngineFixture {
	t.Helper()
	dir := t.TempDir()
	if rulesBody != "" {
		if err := os.WriteFile(filepath.Join(dir, rules.RulesFile), []byte(rulesBody), 0o600); err != nil {
			t.Fatalf("write rules.yaml: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, rules.CorrectionsFile), []byte("corrections: []\n"), 0o600); err != nil {
			t.Fatalf("write corrections.yaml: %v", err)
		}
	}
	db := filepath.Join(dir, "registry.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	aux, err := OpenRegistry(db)
	if err != nil {
		st.Close()
		t.Fatalf("OpenRegistry: %v", err)
	}
	var ruleEngine *rules.Engine
	if rulesBody != "" {
		ruleEngine, err = rules.Load(dir)
		if err != nil {
			aux.Close()
			st.Close()
			t.Fatalf("rules.Load: %v", err)
		}
	}
	fixture := &withdrawEngineFixture{dir: dir, db: db, st: st, aux: aux, rules: ruleEngine}
	t.Cleanup(func() {
		fixture.aux.Close()
		fixture.st.Close()
	})
	return fixture
}

func (f *withdrawEngineFixture) seedTV(t *testing.T, tmdbID int64, name string) {
	t.Helper()
	now := time.Now().Unix()
	if err := f.st.CreateTitle(context.Background(), &registry.Title{
		TMDBID: tmdbID, MediaType: "tv", NameZH: &name,
		State: registry.StateSourced, UpdatedAt: &now,
	}); err != nil {
		t.Fatalf("CreateTitle: %v", err)
	}
}

func (f *withdrawEngineFixture) seedSource(t *testing.T, tmdbID int64, kind, locator string, season, episode int) {
	t.Helper()
	s, ep := season, episode
	priority := 10
	if _, err := f.st.UpsertSource(context.Background(), &registry.Source{
		TMDBID: &tmdbID, Season: &s, Episode: &ep, Kind: &kind, Locator: &locator, Priority: &priority,
	}); err != nil {
		t.Fatalf("UpsertSource: %v", err)
	}
}

func (f *withdrawEngineFixture) mark(t *testing.T, tmdbID int64, scope string, season, episode int, note string) {
	t.Helper()
	now := time.Now().Unix()
	w := registry.Withdrawal{TMDBID: tmdbID, Scope: scope, Note: &note, CreatedAt: now, UpdatedAt: now}
	if scope == registry.WithdrawalScopeEpisode {
		w.Season, w.Episode = &season, &episode
	}
	if _, _, err := f.st.AddWithdrawal(context.Background(), w); err != nil {
		t.Fatalf("AddWithdrawal: %v", err)
	}
}

func (f *withdrawEngineFixture) restore(t *testing.T, tmdbID int64, scope string, season, episode int) {
	t.Helper()
	rows, err := f.st.ListWithdrawals(context.Background(), tmdbID)
	if err != nil {
		t.Fatalf("ListWithdrawals: %v", err)
	}
	for i := range rows {
		w := rows[i]
		if w.Scope != scope {
			continue
		}
		if scope == registry.WithdrawalScopeEpisode &&
			(w.Season == nil || w.Episode == nil || *w.Season != season || *w.Episode != episode) {
			continue
		}
		ok, err := f.st.RestoreWithdrawalChecked(context.Background(), w, time.Now().Unix())
		if err != nil || !ok {
			t.Fatalf("RestoreWithdrawalChecked: ok=%v err=%v", ok, err)
		}
	}
}

// recordingMaterializer records every request and returns one artifact per
// requested episode without touching the disk (the engine only persists rows).
type recordingMaterializer struct {
	calls     int
	requested []EpisodeRef
}

func (m *recordingMaterializer) Materialize(_ context.Context, req MaterializeRequest) (*MaterializeResult, error) {
	m.calls++
	result := &MaterializeResult{}
	refs := req.Episodes
	if len(refs) == 0 {
		// The legacy contract: mirror the sources' coordinates.
		for _, source := range req.Sources {
			refs = append(refs, sourceEpisode(source))
		}
	}
	seen := map[EpisodeRef]struct{}{}
	for _, ref := range refs {
		if _, duplicate := seen[ref]; duplicate {
			continue
		}
		seen[ref] = struct{}{}
		m.requested = append(m.requested, ref)
		tmdb, season, episode := req.Title.TMDBID, ref.Season, ref.Episode
		path := filepath.Join("/tmp/rk-withdraw-test", req.Title.MediaType,
			fmt.Sprintf("%d", req.Title.TMDBID), ref.String()+".strm")
		kind := "strm"
		result.Artifacts = append(result.Artifacts, registry.Artifact{
			TMDBID: &tmdb, Season: &season, Episode: &episode, Path: &path, Kind: &kind,
		})
	}
	result.Done = len(result.Artifacts) == 0
	return result, nil
}

// TestEngineTitleWithdrawalBlocksMaterializeAndFutureEpisodes pins the work-level
// scope: existing and future episodes are not written, and restoring allows the
// next round to fill again.
func TestEngineTitleWithdrawalBlocksMaterializeAndFutureEpisodes(t *testing.T) {
	fixture := newWithdrawEngineFixture(t, "")
	fixture.seedTV(t, 72896, "我家的熊孩子")
	fixture.seedSource(t, 72896, "cms", "demoalpha|145126", 1, 1)
	fixture.mark(t, 72896, registry.WithdrawalScopeTitle, 0, 0, "owner asked to keep it out")

	materializer := &recordingMaterializer{}
	engine := New(fixture.st, nil,
		WithMaterializer(materializer),
		WithArtifacts(fixture.aux),
		WithSourceRows(fixture.aux),
		WithUserStates(fixture.aux),
	)
	ctx := context.Background()
	step, err := engine.Advance(ctx, 72896)
	if err != nil {
		t.Fatalf("Advance with title marker: %v (%+v)", err, step)
	}
	if step.Reason != ReasonWithdrawn {
		t.Fatalf("step reason = %q, want %q (detail %q)", step.Reason, ReasonWithdrawn, step.Detail)
	}
	if materializer.calls != 0 {
		t.Fatalf("materializer called %d times for a withdrawn title", materializer.calls)
	}
	if rows, _ := fixture.st.ListArtifacts(context.Background(), 0); len(rows) != 0 {
		t.Fatalf("artifacts written for a withdrawn title: %d", len(rows))
	}

	// The favourites catch-up pass (MaterializeMissingAuto) is the same guard: it
	// must not write the withdrawn title either.
	titleRow, titleErr := fixture.st.GetTitle(ctx, 72896)
	if titleErr != nil {
		t.Fatalf("GetTitle: %v", titleErr)
	}
	autoOutcome, autoReason, autoErr := engine.MaterializeMissingAuto(ctx, titleRow)
	if autoErr != nil {
		t.Fatalf("MaterializeMissingAuto: %v", autoErr)
	}
	if materializer.calls != 0 {
		t.Fatalf("catch-up pass called the materializer for a withdrawn title: %d", materializer.calls)
	}
	if len(autoOutcome.Withdrawn) != 1 {
		t.Fatalf("catch-up withdrawn = %v, want S01E01 (reason %q)", autoOutcome.Withdrawn, autoReason)
	}

	// A future episode (a new source row) is covered by the same marker.
	fixture.seedSource(t, 72896, "cms", "demoalpha|145127", 3, 1)
	step, err = engine.Advance(ctx, 72896)
	if err != nil {
		t.Fatalf("Advance future episode: %v", err)
	}
	if step.Reason != ReasonWithdrawn || materializer.calls != 0 {
		t.Fatalf("future episode not blocked: reason=%q calls=%d", step.Reason, materializer.calls)
	}

	// Restore: the next round writes both episodes.
	fixture.restore(t, 72896, registry.WithdrawalScopeTitle, 0, 0)
	step, err = engine.Advance(ctx, 72896)
	if err != nil {
		t.Fatalf("Advance after restore: %v", err)
	}
	if materializer.calls == 0 {
		t.Fatalf("materializer not called after restore: %+v", step)
	}
	if len(materializer.requested) != 2 {
		t.Fatalf("requested episodes after restore = %v, want both S01E01 and S03E01", materializer.requested)
	}
	if step.To != registry.StateMaterialized {
		t.Fatalf("state after restore = %s, want Materialized", step.To)
	}
}

// TestEngineEpisodeWithdrawalOnlyBlocksThatEpisode pins the episode scope.
func TestEngineEpisodeWithdrawalOnlyBlocksThatEpisode(t *testing.T) {
	fixture := newWithdrawEngineFixture(t, "")
	fixture.seedTV(t, 70672, "认识的哥哥")
	fixture.seedSource(t, 70672, "cms", "demoalpha|777", 1, 1)
	fixture.seedSource(t, 70672, "cms", "demoalpha|777", 1, 2)
	fixture.mark(t, 70672, registry.WithdrawalScopeEpisode, 1, 1, "one episode only")

	materializer := &recordingMaterializer{}
	engine := New(fixture.st, nil,
		WithMaterializer(materializer),
		WithArtifacts(fixture.aux),
		WithSourceRows(fixture.aux),
		WithUserStates(fixture.aux),
	)
	step, err := engine.Advance(context.Background(), 70672)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if materializer.calls != 1 {
		t.Fatalf("materializer calls = %d, want 1 (E02 only)", materializer.calls)
	}
	if len(materializer.requested) != 1 || materializer.requested[0] != (EpisodeRef{Season: 1, Episode: 2}) {
		t.Fatalf("requested = %v, want only S01E02", materializer.requested)
	}
	if step.To != registry.StateMaterialized {
		t.Fatalf("state = %s, want Materialized (E02 completed; E01 remains withdrawn)", step.To)
	}

	if !strings.Contains(step.Detail, "1 source row(s) withdrawn") {
		t.Errorf("partial advance lost the withdrawn count: %s", step.Detail)
	}
	// Backfill must not write the marked episode while S01E02 stays intact.
	title, err := fixture.st.GetTitle(context.Background(), 70672)
	if err != nil {
		t.Fatalf("GetTitle: %v", err)
	}
	outcome, err := engine.MaterializeMissing(context.Background(), title)
	if err != nil {
		t.Fatalf("MaterializeMissing: %v", err)
	}
	if materializer.calls != 1 {
		t.Fatalf("backfill called the materializer for a fully withdrawn pending set: %d calls", materializer.calls)
	}
	if len(outcome.Withdrawn) != 1 || outcome.Withdrawn[0] != (EpisodeRef{Season: 1, Episode: 1}) {
		t.Fatalf("backfill outcome withdrawn = %v, want S01E01", outcome.Withdrawn)
	}

	// The reconcile rebuild entry (MaterializeEpisodes with an explicit ref) must
	// also report the withdrawal instead of writing.
	explicit, explicitErr := engine.MaterializeEpisodes(context.Background(), title,
		[]EpisodeRef{{Season: 1, Episode: 1}})
	if explicitErr != nil {
		t.Fatalf("MaterializeEpisodes: %v", explicitErr)
	}
	if len(explicit.Withdrawn) != 1 || len(explicit.Artifacts) != 0 || materializer.calls != 1 {
		t.Fatalf("explicit rebuild of a withdrawn episode: withdrawn=%v artifacts=%d calls=%d",
			explicit.Withdrawn, len(explicit.Artifacts), materializer.calls)
	}

	// Restore the episode marker: the next backfill writes E01.
	fixture.restore(t, 70672, registry.WithdrawalScopeEpisode, 1, 1)
	outcome, err = engine.MaterializeMissing(context.Background(), title)
	if err != nil {
		t.Fatalf("MaterializeMissing after restore: %v", err)
	}
	if materializer.calls != 2 {
		t.Fatalf("materializer calls after restore = %d, want 2", materializer.calls)
	}
	if outcome.Written != 1 {
		t.Fatalf("written after restore = %d, want 1 (S01E01)", outcome.Written)
	}
}

// recordingDownloader counts the pan copy calls.
type recordingDownloader struct {
	calls int
}

func (d *recordingDownloader) Download(_ context.Context, req DownloadRequest) (*DownloadResult, error) {
	d.calls++
	tmdb, season, episode := req.Title.TMDBID, 1, 1
	path := filepath.Join("/tmp/rk-withdraw-download", fmt.Sprintf("%d", tmdb), "show S01E01.mp4")
	kind := "mp4"
	return &DownloadResult{Files: []registry.Artifact{{
		TMDBID: &tmdb, Season: &season, Episode: &episode, Path: &path, Kind: &kind,
	}}, Bytes: 1}, nil
}

// TestEngineTitleWithdrawalBlocksLandingCopy pins the download guard: a pan copy
// is not started for a withdrawn title, and the landing permission path is not
// reached before the marker.
func TestEngineTitleWithdrawalBlocksLandingCopy(t *testing.T) {
	fixture := newWithdrawEngineFixture(t, `routing:
  - when: {}
    action: download
    prefer: [pan]
download:
  auto: true
  kinds: [pan]
`)
	fixture.seedTV(t, 90001, "落盘剧")
	fixture.seedSource(t, 90001, "pan", "/mnt/pan/落盘剧", 1, 1)
	downloader := &recordingDownloader{}
	engine := New(fixture.st, fixture.rules,
		WithDownloader(downloader),
		WithArtifacts(fixture.aux),
		WithSourceRows(fixture.aux),
		WithUserStates(fixture.aux),
	)
	// Sanity: without a marker the same fixture starts the copy.
	step, err := engine.Advance(context.Background(), 90001)
	if err != nil {
		t.Fatalf("Advance (no marker): %v (%+v)", err, step)
	}
	if downloader.calls != 1 {
		t.Fatalf("downloader calls without a marker = %d, want 1", downloader.calls)
	}
	// Seed a second title with the same shape and a marker.
	fixture.seedTV(t, 90002, "撤下剧")
	fixture.seedSource(t, 90002, "pan", "/mnt/pan/撤下剧", 1, 1)
	fixture.mark(t, 90002, registry.WithdrawalScopeTitle, 0, 0, "")
	before := downloader.calls
	step, err = engine.Advance(context.Background(), 90002)
	if err != nil {
		t.Fatalf("Advance (marker): %v (%+v)", err, step)
	}
	if step.Reason != ReasonWithdrawn {
		t.Fatalf("step reason = %q, want %q", step.Reason, ReasonWithdrawn)
	}
	if downloader.calls != before {
		t.Fatalf("downloader called for a withdrawn title: %d -> %d", before, downloader.calls)
	}
	// Restore allows the copy again.
	fixture.restore(t, 90002, registry.WithdrawalScopeTitle, 0, 0)
	if _, err := engine.Advance(context.Background(), 90002); err != nil {
		t.Fatalf("Advance after restore: %v", err)
	}
	if downloader.calls != before+1 {
		t.Fatalf("downloader calls after restore = %d, want %d", downloader.calls, before+1)
	}
}

// TestStoreArtifactInsertGuardAndErrorIdentity double-checks that the guard is the
// atomic INSERT predicate (not a caller-side pre-check) and that the error remains
// matchable through wrapping.
func TestStoreArtifactInsertGuardAndErrorIdentity(t *testing.T) {
	fixture := newWithdrawEngineFixture(t, "")
	fixture.mark(t, 70001, registry.WithdrawalScopeEpisode, 2, 3, "")
	tmdb, kind := int64(70001), "strm"
	for _, tc := range []struct {
		season, episode int
		blocked         bool
	}{
		{2, 3, true},
		{2, 4, false},
		{1, 3, false},
	} {
		path := filepath.Join("/tmp/rk-withdraw-store", fmt.Sprintf("S%02dE%02d.strm", tc.season, tc.episode))
		artifact := registry.Artifact{TMDBID: &tmdb, Season: &tc.season, Episode: &tc.episode, Path: &path, Kind: &kind}
		err := fixture.st.WriteArtifact(context.Background(), &artifact)
		if tc.blocked {
			if !errors.Is(err, store.ErrWithdrawn) {
				t.Fatalf("S%02dE%02d error = %v, want ErrWithdrawn", tc.season, tc.episode, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("S%02dE%02d not withdrawn but refused: %v", tc.season, tc.episode, err)
		}
	}
}

// TestEngineRestoreAllowsAutoAndManualRefill pins the recovery promise: after
// restore, an original `materialized` episode with no artifact is written again by
// both the favourites catch-up (MaterializeMissingAuto) and the manual backfill
// path (MaterializeMissing). Title/episode rows themselves are never changed by
// withdraw/restore.
func TestEngineRestoreAllowsAutoAndManualRefill(t *testing.T) {
	fixture := newWithdrawEngineFixture(t, "")
	fixture.seedTV(t, 81001, "自动补集")
	fixture.seedSource(t, 81001, "cms", "demoalpha|a1", 1, 1)
	fixture.seedTV(t, 81002, "手动补集")
	fixture.seedSource(t, 81002, "cms", "demoalpha|a2", 1, 1)
	materialized := registry.State(store.EpisodeStateMaterialized)
	for _, id := range []int64{81001, 81002} {
		if err := fixture.st.UpsertEpisode(context.Background(), &registry.Episode{
			TMDBID: id, Season: 1, Episode: 1, State: &materialized,
		}); err != nil {
			t.Fatalf("UpsertEpisode(%d): %v", id, err)
		}
	}
	for _, id := range []int64{81001, 81002} {
		fixture.mark(t, id, registry.WithdrawalScopeEpisode, 1, 1, "")
	}
	materializer := &recordingMaterializer{}
	engine := New(fixture.st, nil,
		WithMaterializer(materializer),
		WithArtifacts(fixture.aux),
		WithSourceRows(fixture.aux),
		WithUserStates(fixture.aux),
	)
	ctx := context.Background()
	for _, id := range []int64{81001, 81002} {
		if step, err := engine.Advance(ctx, id); err != nil || materializer.calls != 0 || step.Reason != ReasonWithdrawn {
			t.Fatalf("Advance(%d) with marker: reason=%q calls=%d err=%v", id, step.Reason, materializer.calls, err)
		}
	}
	for _, id := range []int64{81001, 81002} {
		fixture.restore(t, id, registry.WithdrawalScopeEpisode, 1, 1)
	}
	// Automatic catch-up path.
	autoTitle, err := fixture.st.GetTitle(ctx, 81001)
	if err != nil {
		t.Fatalf("GetTitle(auto): %v", err)
	}
	autoOutcome, _, err := engine.MaterializeMissingAuto(ctx, autoTitle)
	if err != nil {
		t.Fatalf("MaterializeMissingAuto after restore: %v", err)
	}
	if autoOutcome.Written != 1 || materializer.calls != 1 {
		t.Fatalf("auto refill written=%d calls=%d, want 1/1", autoOutcome.Written, materializer.calls)
	}
	// Manual backfill path.
	manualTitle, err := fixture.st.GetTitle(ctx, 81002)
	if err != nil {
		t.Fatalf("GetTitle(manual): %v", err)
	}
	manualOutcome, err := engine.MaterializeMissing(ctx, manualTitle)
	if err != nil {
		t.Fatalf("MaterializeMissing after restore: %v", err)
	}
	if manualOutcome.Written != 1 || materializer.calls != 2 {
		t.Fatalf("manual refill written=%d calls=%d, want 1/2", manualOutcome.Written, materializer.calls)
	}
	rows, err := fixture.st.ListArtifacts(ctx, 0)
	if err != nil || len(rows) != 2 {
		t.Fatalf("artifacts after refill = %d err=%v, want 2", len(rows), err)
	}
	// The original materialized episode rows are never changed by the marker.
	for _, id := range []int64{81001, 81002} {
		episodes, err := fixture.st.ListEpisodes(ctx, id, 1, 0)
		if err != nil || len(episodes) != 1 || episodes[0].State == nil || string(*episodes[0].State) != store.EpisodeStateMaterialized {
			t.Fatalf("episode row %d after refill = %+v err=%v, want unchanged materialized", id, episodes, err)
		}
	}
}

func TestRepairReportsPartiallyWithdrawnEpisodes(t *testing.T) {
	for _, mode := range []string{"backfill", "automatic", "rebuild"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			f := newWithdrawEngineFixture(t, "")
			const id = 81003
			f.seedTV(t, id, "Partial")
			f.seedSource(t, id, "cms", "site|1", 1, 1)
			f.seedSource(t, id, "cms", "site|1", 1, 2)
			f.mark(t, id, registry.WithdrawalScopeEpisode, 1, 1, "")
			m := &recordingMaterializer{}
			engine := New(f.st, f.rules, WithMaterializer(m), WithSourceRows(f.aux), WithArtifacts(f.aux))
			title, err := f.st.GetTitle(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			first, second := EpisodeRef{Season: 1, Episode: 1}, EpisodeRef{Season: 1, Episode: 2}
			var out *MaterializationOutcome
			switch mode {
			case "backfill":
				out, err = engine.MaterializeMissing(ctx, title)
			case "automatic":
				out, _, err = engine.MaterializeMissingAuto(ctx, title)
			case "rebuild":
				out, err = engine.MaterializeEpisodes(ctx, title, []EpisodeRef{first, second})
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(m.requested) != 1 || m.requested[0] != second || len(out.Withdrawn) != 1 || out.Withdrawn[0] != first {
				t.Fatalf("requested=%v withdrawn=%v, want [S01E02] and [S01E01]", m.requested, out.Withdrawn)
			}
		})
	}
}

func TestPanWithdrawalDuringSharePreparation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		exact bool
		scope string
	}{
		{"title", true, registry.WithdrawalScopeTitle},
		{"episode on unscoped share", false, registry.WithdrawalScopeEpisode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = 81004
			ctx := context.Background()
			f := newWithdrawEngineFixture(t, transferPermitRules)
			f.seedTV(t, id, "Transfer")
			source := registry.Source{TMDBID: int64Ptr(id), Kind: stringPtr("pan"), Locator: stringPtr(testShareURL)}
			if tc.exact {
				source.Season, source.Episode = intPtr(1), intPtr(1)
			}
			if _, err := f.st.UpsertSource(ctx, &source); err != nil {
				t.Fatal(err)
			}
			d := &recordingDownloader{}
			e := New(f.st, f.rules, WithSourceRows(f.aux), WithDownloader(d),
				WithTransferPreparer(TransferPreparerFunc(func(context.Context, PrepareRequest) (*PrepareResult, error) {
					f.mark(t, id, tc.scope, 1, 2, "")
					return &PrepareResult{MountPath: f.dir}, nil
				})))
			step, err := e.Advance(ctx, id)
			if d.calls != 0 || err != nil || step.To != registry.StateSourced || step.Reason != ReasonWithdrawn {
				t.Fatalf("copies=%d state=%s reason=%q err=%v, want 0/Sourced/withdrawn", d.calls, step.To, step.Reason, err)
			}
		})
	}
}
