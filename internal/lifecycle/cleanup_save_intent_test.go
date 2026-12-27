package lifecycle

// Owner decision 13 at the physical cleanup layer: preview and apply both read
// active save intents, so a protected mp4/strm keeps its bytes and its registry
// row while unprotected neighbours still follow the existing cleanup rules.

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type saveIntentCleanupFixture struct {
	*cleanupFixture
	protectedStrm string
	protectedMP4  string
	neighbourStrm string
	neighbourID   int64
}

func seedSaveIntentCleanupFixture(t *testing.T) *saveIntentCleanupFixture {
	t.Helper()
	base := seedCleanupFixture(t)
	f := &saveIntentCleanupFixture{
		cleanupFixture: base,
		protectedStrm:  base.prunedStrm, // S01E02 of prunedID, a trusted rk strm
		protectedMP4:   base.prunedMP4,  // S01E01 of prunedID, evidence-protected
		neighbourID:    7199,
	}
	// A second Pruned title with a trusted strm is the unprotected neighbour:
	// cleanup must still delete it exactly as before.
	f.env.seedTitle(t, f.neighbourID, registry.StatePruned, "邻剧")
	title := f.env.titleOf(t, f.neighbourID)
	f.env.seedEpisode(t, f.neighbourID, 1, 1, "materialized")
	f.neighbourStrm = expectedStrm(t, f.root, title, 1, 1)
	writeFile(t, f.neighbourStrm, stableStrm(f.neighbourID, 1, 1))
	f.env.seedEpisodeArtifact(t, f.neighbourID, 1, 1, f.neighbourStrm, "strm")
	return f
}

func assertFileBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %q: %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%q changed: got %q, want %q", path, got, want)
	}
}

func actionForPath(report *LibraryCleanupReport, path string) (CleanupAction, bool) {
	for _, action := range report.Actions {
		if action.Path == path {
			return action, true
		}
	}
	return CleanupAction{}, false
}

func TestCleanupSaveIntentProtectsCoveredCoordinates(t *testing.T) {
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
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := seedSaveIntentCleanupFixture(t)
			createTestSaveIntent(t, f.env, f.prunedID, tc.scope, tc.season, tc.episode)
			wantStrm, err := os.ReadFile(f.protectedStrm)
			if err != nil {
				t.Fatalf("read protected strm: %v", err)
			}
			wantMP4, err := os.ReadFile(f.protectedMP4)
			if err != nil {
				t.Fatalf("read protected mp4: %v", err)
			}

			preview, plan := previewCleanup(t, f.engine(t), LibraryCleanupOptions{MediaRoot: f.root})
			if preview.CandidateFiles != 1 || preview.CandidateBytes != int64(len(stableStrm(f.neighbourID, 1, 1))) {
				t.Errorf("cleanup candidates=%d/%d B, want only the unprotected neighbour", preview.CandidateFiles, preview.CandidateBytes)
			}
			action, ok := actionForPath(preview, f.protectedStrm)
			if !ok {
				t.Fatalf("preview has no action for %q: %+v", f.protectedStrm, preview.Actions)
			}
			if action.Action != CleanupActionSkip || action.Reason != ReasonSaveIntentProtected {
				t.Fatalf("protected preview action = %+v, want skip/%s", action, ReasonSaveIntentProtected)
			}
			for _, entry := range plan.Entries {
				if entry.TMDBID == f.prunedID && entry.Season == 1 && entry.Episode == 2 {
					t.Fatalf("plan still approves the protected coordinate: %+v", entry)
				}
			}

			applied := applyCleanup(t, f.engine(t), LibraryCleanupOptions{MediaRoot: f.root}, plan)
			if applied.SkippedOffPlan == 0 {
				t.Fatal("apply did not report the protected entry as off-plan/skipped")
			}
			if _, ok := actionForPath(applied, f.protectedStrm); ok {
				t.Fatalf("protected path still has an apply action: %+v", applied.Actions)
			}
			assertFileBytes(t, f.protectedStrm, wantStrm)
			assertFileBytes(t, f.protectedMP4, wantMP4)
			if _, statErr := os.Stat(f.neighbourStrm); !os.IsNotExist(statErr) {
				t.Fatalf("unprotected neighbour was not deleted: %v", statErr)
			}
			if applied.DeletedFiles != 1 {
				t.Fatalf("deleted_files = %d, want only the unprotected neighbour", applied.DeletedFiles)
			}
		})
	}
}

func TestCleanupKeepsInFlightEpisode(t *testing.T) {
	for _, tc := range []struct{ name, submission string }{
		{"submitted", registry.SubmissionSubmitted},
		{"unknown receipt", registry.SubmissionUnknown},
		{"pending ingest", registry.SubmissionConfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := seedSaveIntentCleanupFixture(t)
			opts := LibraryCleanupOptions{MediaRoot: f.root}
			_, plan := previewCleanup(t, f.engine(t), opts)

			job, err := f.env.st.CreateJob(ctx, registry.DownloadJob{
				MediaType: "tv", TMDBID: f.prunedID, Season: intPtr(1), Episode: intPtr(2),
				Authorization: registry.JobAuthorizationManual, TargetQuality: "1080p",
			})
			if err != nil {
				t.Fatal(err)
			}
			attempt, err := f.env.st.CreateAttempt(ctx, registry.DownloadAttempt{
				JobID: job.ID, DownloaderKind: "bt", DownloaderInstanceID: "fixture", SubmissionState: tc.submission,
			})
			if err != nil {
				t.Fatal(err)
			}
			if tc.submission == registry.SubmissionConfirmed {
				_, err := f.env.st.PrepareIngest(ctx, registry.LibraryIngest{
					AttemptID: attempt.ID, MediaType: job.MediaType, TMDBID: job.TMDBID, Season: job.Season, Episode: job.Episode,
					StagingPath: filepath.Join(t.TempDir(), "stage.mkv"), StagedDev: 1, StagedIno: 2,
					StagedSHA256: "fixture", StagedBytes: 10, Format: "mkv",
					FinalPath: strings.TrimSuffix(f.protectedStrm, ".strm") + ".mkv",
				})
				if err != nil {
					t.Fatal(err)
				}
			}

			wrapped := struct {
				Store
				artifactLister
			}{f.env.st, f.env.st}
			preview, _ := previewCleanup(t, New(wrapped, f.env.rules), opts)
			action, ok := actionForPath(preview, f.protectedStrm)
			if !ok || action.Action != CleanupActionSkip || action.Reason != ReasonSaveIntentProtected {
				t.Fatalf("in-flight episode in preview: %+v", action)
			}
			report := applyCleanup(t, f.engine(t), opts, plan)
			if report.DeletedFiles != 1 {
				t.Fatalf("expected only the unprotected neighbor deleted: %+v", report)
			}
			assertFileBytes(t, f.protectedStrm, []byte(stableStrm(f.prunedID, 1, 2)))
			if rows, err := f.env.st.ListArtifactsByPath(ctx, f.protectedStrm); err != nil || len(rows) != 1 {
				t.Fatalf("lost registration: rows=%+v err=%v", rows, err)
			}
			if state := f.env.episodeState(t, f.prunedID, 1, 2); state != "materialized" {
				t.Fatalf("in-flight episode state = %q, want materialized", state)
			}
		})
	}
}

func TestCleanupIgnoresNonProtectingIntents(t *testing.T) {
	cases := []struct {
		name string
		seed func(*testing.T, *testEnv, int64)
	}{
		{"movie with the same TMDB ID", seedOtherMovieIntent},
		{
			name: "paused",
			seed: func(t *testing.T, env *testEnv, id int64) {
				intent := createTestSaveIntent(t, env, id, registry.SaveScopeTitle, nil, nil)
				if _, err := env.st.PauseSaveIntent(context.Background(), intent.ID, intent.Revision); err != nil {
					t.Fatalf("PauseSaveIntent: %v", err)
				}
			},
		},
		{
			name: "canceled",
			seed: func(t *testing.T, env *testEnv, id int64) {
				intent := createTestSaveIntent(t, env, id, registry.SaveScopeTitle, nil, nil)
				if _, err := env.st.CancelSaveIntent(context.Background(), intent.ID, intent.Revision); err != nil {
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
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := seedSaveIntentCleanupFixture(t)
			tc.seed(t, f.env, f.prunedID)

			preview, plan := previewCleanup(t, f.engine(t), LibraryCleanupOptions{MediaRoot: f.root})
			action, ok := actionForPath(preview, f.protectedStrm)
			if !ok || action.Action != CleanupActionDeleteFile {
				t.Fatalf("preview action = %+v, want the existing delete-file plan", action)
			}
			applied := applyCleanup(t, f.engine(t), LibraryCleanupOptions{MediaRoot: f.root}, plan)
			if _, statErr := os.Stat(f.protectedStrm); !os.IsNotExist(statErr) {
				t.Fatalf("non-protecting intent stopped cleanup: %v", statErr)
			}
			if _, statErr := os.Stat(f.protectedMP4); statErr != nil {
				t.Fatalf("mp4 without write proof must still be protected: %v", statErr)
			}
			ctx := context.Background()
			rows, err := f.env.st.ListArtifactsByPath(ctx, f.protectedStrm)
			if err != nil || len(rows) != 0 {
				t.Fatalf("cleaned registration=%v err=%v", rows, err)
			}
			episode, err := f.env.st.GetEpisode(ctx, f.prunedID, 1, 2)
			if err != nil || episode.State == nil || string(*episode.State) != store.EpisodeStateMissing {
				t.Fatalf("cleaned episode=%v err=%v", episode, err)
			}
			if applied.DeletedFiles != 2 {
				t.Fatalf("deleted_files = %d, want both trusted strms", applied.DeletedFiles)
			}
		})
	}
}

func TestCleanupRestoredExclusionBehaviorUnchanged(t *testing.T) {
	f := seedSaveIntentCleanupFixture(t)
	id, _, err := f.env.st.AddExclusion(context.Background(), registry.LocalSaveExclusion{
		TMDBID: f.prunedID, MediaType: "tv", Season: intPtr(1), Episode: intPtr(2), Reason: "test",
	})
	if err != nil {
		t.Fatalf("AddExclusion: %v", err)
	}
	restored, err := f.env.st.RestoreExclusion(context.Background(), id, 1)
	if err != nil || !restored {
		t.Fatalf("RestoreExclusion = %v, %v; want true, nil", restored, err)
	}
	_, plan := previewCleanup(t, f.engine(t), LibraryCleanupOptions{MediaRoot: f.root})
	applyCleanup(t, f.engine(t), LibraryCleanupOptions{MediaRoot: f.root}, plan)
	if _, statErr := os.Stat(f.protectedStrm); !os.IsNotExist(statErr) {
		t.Fatalf("restored exclusion changed cleanup behaviour: %v", statErr)
	}
}

func TestCleanupIntentCreatedAfterPreviewBlocksApply(t *testing.T) {
	f := seedSaveIntentCleanupFixture(t)
	ctx := context.Background()
	wantStrm, err := os.ReadFile(f.protectedStrm)
	if err != nil {
		t.Fatalf("read protected strm: %v", err)
	}
	_, plan := previewCleanup(t, f.engine(t), LibraryCleanupOptions{MediaRoot: f.root})
	createTestSaveIntent(t, f.env, f.prunedID, registry.SaveScopeEpisode, intPtr(1), intPtr(2))

	applied := applyCleanup(t, f.engine(t), LibraryCleanupOptions{MediaRoot: f.root}, plan)
	action, ok := actionForPath(applied, f.protectedStrm)
	if !ok || action.Reason != ReasonSaveIntentProtected {
		t.Fatalf("apply action after preview = %+v, want %s", action, ReasonSaveIntentProtected)
	}
	assertFileBytes(t, f.protectedStrm, wantStrm)

	artifacts, err := f.env.st.ListArtifacts(ctx, 0)
	if err != nil {
		t.Fatalf("ListArtifacts: %v", err)
	}
	keptRow := false
	for _, artifact := range artifacts {
		if artifact.Path != nil && *artifact.Path == f.protectedStrm {
			keptRow = true
		}
	}
	if !keptRow {
		t.Fatal("protected file's registration was removed")
	}
	if state := f.env.episodeState(t, f.prunedID, 1, 2); state != store.EpisodeStateMaterialized {
		t.Fatalf("episode state = %q, want %q (no reset under protection)", state, store.EpisodeStateMaterialized)
	}
	if _, statErr := os.Stat(f.neighbourStrm); !os.IsNotExist(statErr) {
		t.Fatalf("unprotected neighbour was not deleted: %v", statErr)
	}
}

type cleanupApplier struct {
	name  string
	apply func(*cleanupPlan, context.Context)
}

var cleanupAppliers = []cleanupApplier{
	{"delete-file", (*cleanupPlan).applyDeletes},
	{"remove-registration", (*cleanupPlan).applyRemovals},
	{"reset-episode", (*cleanupPlan).applyResets},
}

func newSaveIntentApplyPlan(t *testing.T, f *saveIntentCleanupFixture, st Store, action CleanupAction) *cleanupPlan {
	t.Helper()
	guard, err := newLibraryRootGuard(f.root)
	if err != nil {
		t.Fatalf("newLibraryRootGuard: %v", err)
	}
	return &cleanupPlan{
		report:    &LibraryCleanupReport{MediaRoot: f.root, Actions: []CleanupAction{action}},
		mediaRoot: f.root,
		guard:     guard,
		store:     st,
		// A remove-registration action only reaches the intent check when its
		// paired delete step is considered successful; the file is deliberately
		// left in place here because protection must stop the mutation first.
		deleteOutcome: map[int64]string{action.ArtifactID: "ok"},
		rowOnly:       make(map[int64]bool),
		resetPlanned:  make(map[libraryEpisodeKey]bool),
		episodeStates: make(map[libraryEpisodeKey]string),
		episodeLoaded: make(map[librarySeasonKey]bool),
	}
}

func saveIntentApplyActions(f *saveIntentCleanupFixture) map[string]CleanupAction {
	base := CleanupAction{
		TMDBID: f.prunedID, Season: 1, Episode: 2, TitleState: registry.StatePruned.String(),
	}
	deleteAction := base
	deleteAction.Action = CleanupActionDeleteFile
	deleteAction.ArtifactID = 1
	deleteAction.Path = f.protectedStrm
	deleteAction.RegistryPath = f.protectedStrm
	deleteAction.Kind = "strm"
	removeAction := deleteAction
	removeAction.Action = CleanupActionRemoveRegistration
	resetAction := base
	resetAction.Action = CleanupActionResetEpisode
	return map[string]CleanupAction{
		"delete-file":         deleteAction,
		"remove-registration": removeAction,
		"reset-episode":       resetAction,
	}
}

// The apply-time re-check is exercised directly: a plan approved before the
// intent existed must still stop at the moment of the physical mutation.
func TestCleanupApplyRechecksSaveIntent(t *testing.T) {
	f := seedSaveIntentCleanupFixture(t)
	ctx := context.Background()
	createTestSaveIntent(t, f.env, f.prunedID, registry.SaveScopeEpisode, intPtr(1), intPtr(2))
	wantStrm, err := os.ReadFile(f.protectedStrm)
	if err != nil {
		t.Fatalf("read protected strm: %v", err)
	}
	actions := saveIntentApplyActions(f)

	for _, tc := range cleanupAppliers {
		t.Run(tc.name, func(t *testing.T) {
			plan := newSaveIntentApplyPlan(t, f, f.env.st, actions[tc.name])
			tc.apply(plan, ctx)
			action := &plan.report.Actions[0]
			if action.Applied || action.Reason != ReasonSaveIntentProtected {
				t.Fatalf("apply action = %+v, want skipped with %s", action, ReasonSaveIntentProtected)
			}
			if plan.report.DeletedFiles != 0 || plan.report.RemovedRows != 0 || plan.report.EpisodesReset != 0 {
				t.Fatalf("apply counters = %+v, want no mutations", plan.report)
			}
		})
	}
	assertFileBytes(t, f.protectedStrm, wantStrm)
}

func TestCleanupApplySaveIntentLookupErrorFailsClosed(t *testing.T) {
	f := seedSaveIntentCleanupFixture(t)
	ctx := context.Background()
	wantStrm, err := os.ReadFile(f.protectedStrm)
	if err != nil {
		t.Fatalf("read protected strm: %v", err)
	}
	actions := saveIntentApplyActions(f)
	failing := &failingSaveIntentStore{Store: f.env.st, err: errors.New("save intent db down")}

	for _, tc := range cleanupAppliers {
		t.Run(tc.name, func(t *testing.T) {
			plan := newSaveIntentApplyPlan(t, f, failing, actions[tc.name])
			tc.apply(plan, ctx)
			action := &plan.report.Actions[0]
			if action.Applied || !strings.Contains(action.Detail, ReasonSaveIntentLookupError) {
				t.Fatalf("apply action = %+v, want a fail-closed %s failure", action, ReasonSaveIntentLookupError)
			}
			if plan.report.Failed != 1 {
				t.Fatalf("failed = %d, want 1", plan.report.Failed)
			}
			if plan.report.DeletedFiles != 0 || plan.report.RemovedRows != 0 || plan.report.EpisodesReset != 0 {
				t.Fatalf("apply counters = %+v, want no mutations", plan.report)
			}
		})
	}
	assertFileBytes(t, f.protectedStrm, wantStrm)
}

func TestCleanupPreviewAndApplySaveIntentLookupErrorFailsClosed(t *testing.T) {
	f := seedSaveIntentCleanupFixture(t)
	ctx := context.Background()
	failure := errors.New("save intent db down")
	engine := f.env.failingEngine(failure)

	if _, err := engine.CleanupLibrary(ctx, LibraryCleanupOptions{MediaRoot: f.root}); !errors.Is(err, failure) {
		t.Fatalf("cleanup preview error = %v, want %v", err, failure)
	}
	_, plan := previewCleanup(t, f.engine(t), LibraryCleanupOptions{MediaRoot: f.root})
	if _, err := engine.CleanupLibrary(ctx, LibraryCleanupOptions{
		MediaRoot: f.root, Apply: true, Plan: plan,
	}); !errors.Is(err, failure) {
		t.Fatalf("cleanup apply error = %v, want %v", err, failure)
	}
	if _, statErr := os.Stat(f.neighbourStrm); statErr != nil {
		t.Fatalf("failed lookup must not delete any file: %v", statErr)
	}
}

func TestCapacityCountsSaveIntentForRegisteredMediaType(t *testing.T) {
	f := seedSaveIntentCleanupFixture(t)
	createTestSaveIntent(t, f.env, f.prunedID, registry.SaveScopeEpisode, intPtr(1), intPtr(2))
	seedOtherMovieIntent(t, f.env, f.neighbourID)
	report, err := f.engine(t).LibraryCapacity(context.Background(), LibraryCapacityOptions{MediaRoot: f.root})
	if err != nil {
		t.Fatal(err)
	}
	protected := report.ProtectedPrunedByReason[ReasonSaveIntentProtected]
	if report.ReclaimablePruned.Files != 1 || protected.Files != 1 || protected.Bytes != f.prunedStrmSize {
		t.Fatalf("reclaimable=%d save-protected=%+v, want 1 reclaimable and 1 protected (%d B)", report.ReclaimablePruned.Files, protected, f.prunedStrmSize)
	}
}
