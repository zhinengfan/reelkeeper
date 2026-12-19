package store_test

// Persistence regressions: the marker table, the guarded artifact INSERT,
// the read-only preview surface and the audit exclusion.

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func withdrawalRow(tmdbID int64, scope string, season, episode int) registry.Withdrawal {
	now := time.Now().Unix()
	row := registry.Withdrawal{TMDBID: tmdbID, Scope: scope, CreatedAt: now, UpdatedAt: now}
	if scope == registry.WithdrawalScopeEpisode {
		s, e := season, episode
		row.Season, row.Episode = &s, &e
	}
	return row
}

func TestWithdrawalUpsertAndRestoreAreExact(t *testing.T) {
	s, ctx := newStore(t)
	title := withdrawalRow(72896, registry.WithdrawalScopeTitle, 0, 0)
	id, created, err := s.AddWithdrawal(ctx, title)
	if err != nil || !created {
		t.Fatalf("AddWithdrawal(title) id=%d created=%v err=%v", id, created, err)
	}
	// Re-adding the same scope converges on the same row (interrupted apply rerun).
	id2, created2, err := s.AddWithdrawal(ctx, title)
	if err != nil || created2 || id2 != id {
		t.Fatalf("re-add id=%d created=%v err=%v, want id=%d created=false", id2, created2, err, id)
	}
	episode := withdrawalRow(72896, registry.WithdrawalScopeEpisode, 3, 4)
	if _, _, err := s.AddWithdrawal(ctx, episode); err != nil {
		t.Fatalf("AddWithdrawal(episode): %v", err)
	}
	rows, err := s.ListWithdrawals(ctx, 72896)
	if err != nil || len(rows) != 2 {
		t.Fatalf("ListWithdrawals = %d rows, err=%v, want 2", len(rows), err)
	}
	if blocked, _ := s.WithdrawalBlocks(ctx, 72896, 9, 9); !blocked {
		t.Fatal("title marker does not block an arbitrary episode")
	}
	if blocked, _ := s.WithdrawalBlocks(ctx, 99999, 3, 4); blocked {
		t.Fatal("marker blocks another work")
	}

	// Restore must remove exactly the episode marker: the title marker remains and
	// still blocks that episode.
	var episodeRow registry.Withdrawal
	for _, row := range rows {
		if row.Scope == registry.WithdrawalScopeEpisode {
			episodeRow = row
		}
	}
	wrongSeason := 2
	wrong := episodeRow
	wrong.Season = &wrongSeason
	if ok, err := s.RestoreWithdrawalChecked(ctx, wrong, time.Now().Unix()); err != nil || ok {
		t.Fatalf("wrong-coordinate restore = %v, %v; want false, nil", ok, err)
	}
	if ok, err := s.RestoreWithdrawalChecked(ctx, episodeRow, time.Now().Unix()); err != nil || !ok {
		t.Fatalf("exact episode restore = %v, %v; want true, nil", ok, err)
	}
	blocked, err := s.WithdrawalBlocks(ctx, 72896, 3, 4)
	if err != nil || !blocked {
		t.Fatalf("after episode restore blocked=%v err=%v, want true (title marker remains)", blocked, err)
	}
	// Replaying the same restore is the idempotent "already restored" answer.
	if ok, err := s.RestoreWithdrawalChecked(ctx, episodeRow, time.Now().Unix()); err != nil || ok {
		t.Fatalf("replayed restore = %v, %v; want false, nil", ok, err)
	}
	// Restore keeps history: ListWithdrawals shows only the active title marker.
	active, err := s.ListWithdrawals(ctx, 72896)
	if err != nil || len(active) != 1 || active[0].ID != id {
		t.Fatalf("active after episode restore = %+v err=%v, want only the title marker", active, err)
	}
	history, err := s.ListWithdrawalHistory(ctx, 72896)
	if err != nil || len(history) != 2 {
		t.Fatalf("history = %d rows, err=%v, want active + restored", len(history), err)
	}
	titleRow := title
	titleRow.ID = id
	if ok, err := s.RestoreWithdrawalChecked(ctx, titleRow, time.Now().Unix()); err != nil || !ok {
		t.Fatalf("title restore = %v, %v", ok, err)
	}
	if blocked, _ := s.WithdrawalBlocks(ctx, 72896, 3, 4); blocked {
		t.Fatal("title marker still blocks after exact restore")
	}
}

func TestWriteArtifactRefusesWithdrawnCoordinatesAtomically(t *testing.T) {
	s, ctx := newStore(t)
	seedTitle(t, s, ctx)
	if _, _, err := s.AddWithdrawal(ctx, withdrawalRow(85552, registry.WithdrawalScopeEpisode, 1, 1)); err != nil {
		t.Fatalf("AddWithdrawal: %v", err)
	}
	kind := "strm"
	blocked := registry.Artifact{TMDBID: p(int64(85552)), Season: p(1), Episode: p(1),
		Path: p(filepath.Join(t.TempDir(), "S01E01.strm")), Kind: &kind}
	if err := s.WriteArtifact(ctx, &blocked); !errors.Is(err, store.ErrWithdrawn) {
		t.Fatalf("WriteArtifact(withdrawn) = %v, want ErrWithdrawn", err)
	}
	allowed := registry.Artifact{TMDBID: p(int64(85552)), Season: p(1), Episode: p(2),
		Path: p(filepath.Join(t.TempDir(), "S01E02.strm")), Kind: &kind}
	if err := s.WriteArtifact(ctx, &allowed); err != nil {
		t.Fatalf("WriteArtifact(other episode): %v", err)
	}

	// A copied batch with one withdrawn coordinate registers nothing: the guard is
	// part of the INSERT and the batch transaction rolls back.
	batch := []registry.Artifact{
		{TMDBID: p(int64(85552)), Season: p(2), Episode: p(1), Path: p(filepath.Join(t.TempDir(), "S02E01.mp4")), Kind: p("mp4")},
		{TMDBID: p(int64(85552)), Season: p(1), Episode: p(1), Path: p(filepath.Join(t.TempDir(), "S02E02.mp4")), Kind: p("mp4")},
	}
	// Make the second row withdrawn by adding a matching marker first.
	if _, _, err := s.AddWithdrawal(ctx, withdrawalRow(85552, registry.WithdrawalScopeEpisode, 1, 1)); err != nil {
		t.Fatalf("AddWithdrawal E01: %v", err)
	}
	if _, _, err := s.WriteCopiedArtifacts(ctx, batch); !errors.Is(err, store.ErrWithdrawn) {
		t.Fatalf("WriteCopiedArtifacts with a withdrawn row = %v, want ErrWithdrawn", err)
	}
	rows, err := s.ListArtifactsByPath(ctx, *batch[0].Path)
	if err != nil || len(rows) != 0 {
		t.Fatalf("batch partially registered: %d rows, err=%v", len(rows), err)
	}
}

func TestAuditEpisodesExcludesWithdrawnCoordinates(t *testing.T) {
	s, ctx := newStore(t)
	seedTitle(t, s, ctx)
	materialized := registry.State(store.EpisodeStateMaterialized)
	for _, episode := range []int{1, 2} {
		if err := s.UpsertEpisode(ctx, &registry.Episode{TMDBID: 85552, Season: 1, Episode: episode, State: &materialized}); err != nil {
			t.Fatalf("UpsertEpisode E%d: %v", episode, err)
		}
	}
	audits, err := s.AuditEpisodes(ctx, 0)
	if err != nil {
		t.Fatalf("AuditEpisodes: %v", err)
	}
	if len(audits) != 2 {
		t.Fatalf("audits = %d, want both materialized-without-file rows", len(audits))
	}
	if _, _, err := s.AddWithdrawal(ctx, withdrawalRow(85552, registry.WithdrawalScopeEpisode, 1, 1)); err != nil {
		t.Fatalf("AddWithdrawal: %v", err)
	}
	audits, err = s.AuditEpisodes(ctx, 0)
	if err != nil {
		t.Fatalf("AuditEpisodes after withdrawal: %v", err)
	}
	if len(audits) != 1 || audits[0].Episode != 2 {
		t.Fatalf("audits after withdrawal = %+v, want only S01E02", audits)
	}
	if _, _, err := s.AddWithdrawal(ctx, withdrawalRow(85552, registry.WithdrawalScopeTitle, 0, 0)); err != nil {
		t.Fatalf("AddWithdrawal title: %v", err)
	}
	audits, err = s.AuditEpisodes(ctx, 0)
	if err != nil || len(audits) != 0 {
		t.Fatalf("title marker did not exclude the remaining episode: %d rows, err=%v", len(audits), err)
	}
}

func TestReadOnlyStoreListsWithdrawals(t *testing.T) {
	s, ctx, path := newStoreAt(t)
	if _, _, err := s.AddWithdrawal(ctx, withdrawalRow(1, registry.WithdrawalScopeTitle, 0, 0)); err != nil {
		t.Fatalf("AddWithdrawal: %v", err)
	}
	s.Close()

	readOnly, err := store.OpenReadOnly(path)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer readOnly.Close()
	rows, err := readOnly.ListWithdrawals(ctx, 0)
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListWithdrawals on read-only = %d rows, err=%v", len(rows), err)
	}
	if _, _, err := readOnly.AddWithdrawal(ctx, withdrawalRow(2, registry.WithdrawalScopeTitle, 0, 0)); err == nil {
		t.Fatal("read-only store accepted AddWithdrawal")
	}
	if _, err := readOnly.RestoreWithdrawalChecked(ctx, rows[0], time.Now().Unix()); err == nil {
		t.Fatal("read-only store accepted RestoreWithdrawalChecked")
	}
	if blocked, err := readOnly.WithdrawalBlocks(ctx, 1, 0, 0); err != nil || !blocked {
		t.Fatalf("WithdrawalBlocks on read-only = %v, %v", blocked, err)
	}
}

// TestWithdrawalIntentCreatedResumedAndRestored pins the plan-intent state: a
// rerun resumes its own intent, a different intent conflicts, and after restore
// the same intent is stale (the withdraw → restore → refill → old-plan counterexample).
func TestWithdrawalIntentCreatedResumedAndRestored(t *testing.T) {
	s, ctx := newStore(t)
	row := withdrawalRow(72896, registry.WithdrawalScopeTitle, 0, 0)
	const intent = "intent-a"
	id, status, err := s.EnsureWithdrawalIntent(ctx, row, intent, 0, 0)
	if err != nil || status != store.WithdrawalIntentCreated || id == 0 {
		t.Fatalf("create: id=%d status=%q err=%v", id, status, err)
	}
	id2, status, err := s.EnsureWithdrawalIntent(ctx, row, intent, 0, 0)
	if err != nil || status != store.WithdrawalIntentResumed || id2 != id {
		t.Fatalf("resume: id=%d status=%q err=%v, want id=%d resumed", id2, status, err, id)
	}
	// A different plan may not take over the active scope.
	if _, _, err := s.EnsureWithdrawalIntent(ctx, row, "intent-b", 0, 0); !errors.Is(err, store.ErrWithdrawalConflict) {
		t.Fatalf("different intent error = %v, want ErrWithdrawalConflict", err)
	}
	// But a cleanup plan previewed under this active marker is authorized by its id.
	if _, status, err := s.EnsureWithdrawalIntent(ctx, row, "intent-cleanup", id, 0); err != nil || status != store.WithdrawalIntentResumed {
		t.Fatalf("approved-active resume: status=%q err=%v", status, err)
	}
	active, _ := s.ListWithdrawals(ctx, 72896)
	if len(active) != 1 {
		t.Fatalf("active rows = %d, want 1", len(active))
	}
	if ok, err := s.RestoreWithdrawalChecked(ctx, active[0], time.Now().Unix()); err != nil || !ok {
		t.Fatalf("restore: %v %v", ok, err)
	}
	if _, _, err := s.EnsureWithdrawalIntent(ctx, row, intent, 0, 0); !errors.Is(err, store.ErrWithdrawalRestored) {
		t.Fatalf("old plan after restore = %v, want ErrWithdrawalRestored", err)
	}
	// A cleanup plan previewed under the now-restored marker is stale too.
	if _, _, err := s.EnsureWithdrawalIntent(ctx, row, "intent-cleanup-2", id, 1); !errors.Is(err, store.ErrWithdrawalRestored) {
		t.Fatalf("cleanup plan under restored marker = %v, want ErrWithdrawalRestored", err)
	}
	if blocked, _ := s.WithdrawalBlocks(ctx, 72896, 1, 1); blocked {
		t.Fatal("restored marker still blocks writes")
	}
	// A different plan previewed *before* the restore (approved history id 0) is
	// stale too, even though its own intent was never used.
	if _, _, err := s.EnsureWithdrawalIntent(ctx, row, "intent-before-restore", 0, 0); !errors.Is(err, store.ErrWithdrawalRestored) {
		t.Fatalf("plan previewed before the restore = %v, want ErrWithdrawalRestored", err)
	}
	// A preview taken after the restore carries the new history id and may act.
	newID, status, err := s.EnsureWithdrawalIntent(ctx, row, "intent-new", 0, 1)
	if err != nil || status != store.WithdrawalIntentCreated || newID == id {
		t.Fatalf("new intent after restore: id=%d status=%q err=%v (want new active row)", newID, status, err)
	}
	if blocked, _ := s.WithdrawalBlocks(ctx, 72896, 1, 1); !blocked {
		t.Fatal("new active marker does not block")
	}
}

func TestMovieEpisodeWithdrawalCannotEnterSchema(t *testing.T) {
	s, ctx, path := newStoreAt(t)
	episode := withdrawalRow(42, registry.WithdrawalScopeEpisode, 1, 1)
	episode.MediaType = p("movie")
	if _, created, err := s.AddWithdrawal(ctx, episode); err == nil || created {
		t.Errorf("movie episode created=%v err=%v", created, err)
	}
	episode.TMDBID = 45
	if _, status, err := s.EnsureWithdrawalIntent(ctx, episode, "movie-episode", 0, 0); err == nil {
		t.Errorf("movie episode intent status=%q err=nil", status)
	}

	if err := s.CreateTitle(ctx, &registry.Title{TMDBID: 43, MediaType: "movie", State: registry.StateMatched}); err != nil {
		t.Fatal(err)
	}
	episode.TMDBID, episode.MediaType = 43, nil
	if _, _, err := s.AddWithdrawal(ctx, episode); err == nil {
		t.Error("registered movie accepted an episode withdrawal without a media type")
	}
	title := withdrawalRow(43, registry.WithdrawalScopeTitle, 0, 0)
	title.MediaType = p("movie")
	if _, created, err := s.AddWithdrawal(ctx, title); err != nil || !created {
		t.Fatalf("movie title created=%v err=%v", created, err)
	}

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	// The schema CHECK is the last line of defence:
	// a hand-written movie+episode row cannot enter the table at all.
	if _, err := raw.Exec(`INSERT INTO withdrawal (tmdb_id, media_type, scope, season, episode, created_at, updated_at) VALUES (44, 'movie', 'episode', 1, 1, 1, 1)`); err == nil {
		t.Fatal("raw movie+episode insert succeeded, want the CHECK to refuse it")
	}
	// A row written directly into the table without an intent still restores and
	// keeps its history.
	if _, err := raw.Exec(`INSERT INTO withdrawal (tmdb_id, media_type, scope, season, episode, created_at, updated_at) VALUES (46, 'tv', 'episode', 1, 1, 1, 1)`); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ListWithdrawals(ctx, 46)
	if err != nil || len(rows) != 1 {
		t.Fatalf("markers=%v err=%v", rows, err)
	}
	if ok, err := s.RestoreWithdrawalChecked(ctx, rows[0], 123); err != nil || !ok {
		t.Fatalf("restore raw marker=%v err=%v", ok, err)
	}
	history, err := s.ListWithdrawalHistory(ctx, 46)
	if err != nil || len(history) != 1 || history[0].RestoredAt == nil || *history[0].RestoredAt != 123 {
		t.Fatalf("restored history=%v err=%v", history, err)
	}
}
