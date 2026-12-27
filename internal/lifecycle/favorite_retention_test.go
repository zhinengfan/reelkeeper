package lifecycle

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// Register using the real ingest transaction so a retained file cannot
// depend on a later sync finding the job before the user removes a favorite.
func registerFollowedFile(t *testing.T, env *testEnv, id int64, path string) (int64, int64) {
	t.Helper()
	ctx := context.Background()
	followSeason(t, env, 1)
	syncFavorites := func(entries ...registry.FavoriteEntry) {
		t.Helper()
		if _, err := env.st.ReconcileFavorites(ctx, func(context.Context) (registry.FavoriteSnapshot, error) {
			return registry.FavoriteSnapshot{Account: registry.FavoriteAccount{ServerID: "screen", SubjectID: "viewer"}, Complete: true, Entries: entries, Total: len(entries)}, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	syncFavorites()
	syncFavorites(registry.FavoriteEntry{EntryID: "show", MediaType: "tv", TMDBID: id})
	d, err := env.st.DecideEpisodeSave(ctx, registry.EpisodeKey{MediaType: "tv", TMDBID: id, Season: 1, Episode: 1})
	if err != nil || !d.AllowsKind("bt") {
		t.Fatalf("decision=%+v %v", d, err)
	}
	job, err := env.st.CreateJob(ctx, registry.DownloadJob{MediaType: "tv", TMDBID: id, Season: intPtr(1), Episode: intPtr(1),
		TargetQuality: "1080p", Authorization: d.Authorization, IntentID: &d.Intent.ID, IntentRevision: &d.Intent.Revision})
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := env.st.CreateAttempt(ctx, registry.DownloadAttempt{JobID: job.ID, DownloaderKind: "bt", DownloaderInstanceID: "fixture", SubmissionState: registry.SubmissionConfirmed})
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []registry.JobState{registry.JobSearching, registry.JobQueued, registry.JobDownloading, registry.JobVerifying, registry.JobIngesting} {
		job, err = env.st.TransitionJob(ctx, job.ID, job.Version, state, registry.JobTransition{AttemptNo: &attempt.Generation})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := env.st.UpsertAttemptEpisode(ctx, registry.DownloadAttemptEpisode{AttemptID: attempt.ID, Season: 1, Episode: 1,
		State: registry.AttemptEpisodePublished, LibraryPath: &path, Bytes: int64Ptr(1000), SHA256: stringPtr("fixture")}); err != nil {
		t.Fatal(err)
	}
	ingest, err := env.st.PrepareIngest(ctx, registry.LibraryIngest{AttemptID: attempt.ID, MediaType: "tv", TMDBID: id, Season: intPtr(1), Episode: intPtr(1),
		StagingPath: filepath.Join(t.TempDir(), "staging"), StagedDev: 1, StagedIno: 2, StagedSHA256: "fixture", StagedBytes: 1000, Format: "mp4", FinalPath: path})
	if err != nil {
		t.Fatal(err)
	}
	published, err := env.st.TransitionIngest(ctx, ingest.ID, ingest.Version, registry.IngestPublished, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.CommitDownloadIngest(ctx, published.ID, published.Version); err != nil {
		t.Fatal(err)
	}
	artifacts, err := env.st.ListArtifactsByPath(ctx, path)
	if err != nil || len(artifacts) != 1 {
		t.Fatalf("registered files=%+v err=%v", artifacts, err)
	}
	artifactID := artifacts[0].ID
	syncFavorites()
	retention, err := env.st.FavoriteRetention(ctx, artifactID)
	if err != nil || retention.IntentID != d.Intent.ID {
		t.Fatalf("retention after removal=%+v err=%v", retention, err)
	}
	if x, err := env.st.CheckJobSaveGrant(ctx, job, "bt"); err != nil || x.AllowsKind("bt") {
		t.Fatalf("continued grant=%+v err=%v", x, err)
	}
	return artifactID, job.ID
}

func TestFavoriteRemovalStillProtectsStaleTitle(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, enabledPruneRules)
	const id = 9123
	env.seedTitle(t, id, registry.StateStale, "Example")
	env.seedEpisode(t, id, 1, 1, "sourced")
	path := filepath.Join(t.TempDir(), "example.mp4")
	registerID, taskID := registerFollowedFile(t, env, id, path)
	report, err := env.newEngine().PruneStale(ctx)
	if err != nil || len(report.Marked) != 0 || len(report.Skipped) != 1 || report.Skipped[0].Reason != ReasonSaveIntentProtected {
		t.Fatalf("pruned retained title: %+v %v", report, err)
	}
	engine := New(struct{ Store }{env.st}, env.rules, WithUserStates(env.aux), WithArtifacts(env.aux))
	step, err := engine.Advance(ctx, id)
	if err != nil || step.Action != ActionNoop || step.To != registry.StateStale || !strings.Contains(step.Detail, ReasonSaveIntentProtected) {
		t.Fatalf("auto prune missed retained file after favorite removal: step=%+v err=%v", step, err)
	}
	if err := env.st.TransitionTitle(ctx, id, registry.StatePruned); !errors.Is(err, store.ErrSaveIntentProtected) {
		t.Fatalf("unprotected transition: %v", err)
	}
	if err := env.st.ReleaseFavoriteRetention(ctx, registerID, taskID+1); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("released another task: %v", err)
	}
	if err := env.st.WithUnprotectedSaveCoordinate(ctx, id, 1, 1, func() error { t.Fatal("removed retained file"); return nil }); !errors.Is(err, store.ErrSaveIntentProtected) {
		t.Fatalf("unguarded cleanup: %v", err)
	}
	if err := env.st.ReleaseFavoriteRetention(ctx, registerID, taskID); err != nil {
		t.Fatal(err)
	}
	if err := env.st.TransitionTitle(ctx, id, registry.StatePruned); err != nil {
		t.Fatalf("release still blocked normal transition: %v", err)
	}
}

func TestFavoriteRemovalKeepsVideoAndLinkDuringPhysicalCleanup(t *testing.T) {
	f := seedCleanupFixture(t)
	engine := f.engine(t)
	link := expectedStrm(t, f.root, f.env.titleOf(t, f.prunedID), 1, 1)
	body := stableStrm(f.prunedID, 1, 1)
	writeFile(t, link, body)
	f.env.seedEpisodeArtifact(t, f.prunedID, 1, 1, link, "strm")
	_, oldPlan := previewCleanup(t, engine, LibraryCleanupOptions{MediaRoot: f.root})
	artifactID, _ := registerFollowedFile(t, f.env, f.prunedID, f.prunedMP4)
	preview, _ := previewCleanup(t, engine, LibraryCleanupOptions{MediaRoot: f.root})
	if action, found := actionForPath(preview, link); !found || action.Action != CleanupActionSkip || action.Reason != ReasonSaveIntentProtected {
		t.Fatalf("retained coordinate in preview: %+v", action)
	}
	report := applyCleanup(t, engine, LibraryCleanupOptions{MediaRoot: f.root}, oldPlan)
	if report.DeletedFiles != 1 {
		t.Fatalf("expected only unprotected neighbor deleted: %+v", report)
	}
	assertFileBytes(t, link, []byte(body))
	if a, err := f.env.st.GetArtifact(context.Background(), artifactID); err != nil || *a.Path != f.prunedMP4 {
		t.Fatalf("lost registered video: %+v %v", a, err)
	}
	assertFileBytes(t, f.prunedMP4, []byte(strings.Repeat("m", 1000)))
}
