package store_test

// Acceptance tests: the artifact.verified_at round-trip and the episode state
// around verification.
//
// All databases are built in t.TempDir(); no real registry.db is connected to,
// and NAS / Docker are never touched.

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// preVerifiedAtArtifactDDL is the artifact table without the verified_at
// column (the shape before the column existed).
const preVerifiedAtArtifactDDL = `
CREATE TABLE artifact (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  tmdb_id    INTEGER, season INTEGER, episode INTEGER,
  path       TEXT,
  kind       TEXT,
  written_at INTEGER,
  scanned    INTEGER DEFAULT 0,
  UNIQUE(path)
)`

// statePtr is a tiny helper local to this file (ptrString lives in decision_test.go).
func statePtr(state registry.State) *registry.State { return &state }

// TestArtifactVerifiedAtRoundTrip: the new column is written on insert and read
// back, and "never verified" stays NULL (not 0, which would look like 1970).
func TestArtifactVerifiedAtRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	verified := int64(1700000123)
	if err := s.WriteArtifact(ctx, &registry.Artifact{
		Path: ptrString("/media/tv/a/S01E01.strm"), Kind: ptrString("strm"), VerifiedAt: &verified,
	}); err != nil {
		t.Fatalf("WriteArtifact(verified): %v", err)
	}
	if err := s.WriteArtifact(ctx, &registry.Artifact{
		Path: ptrString("/media/tv/a/S01E02.strm"), Kind: ptrString("strm"),
	}); err != nil {
		t.Fatalf("WriteArtifact(unverified): %v", err)
	}

	rows, err := s.ListArtifacts(ctx, 0)
	if err != nil {
		t.Fatalf("ListArtifacts: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("artifacts = %d, want 2", len(rows))
	}
	if rows[0].VerifiedAt == nil || *rows[0].VerifiedAt != verified {
		t.Errorf("verified row VerifiedAt = %v, want %d", rows[0].VerifiedAt, verified)
	}
	if rows[1].VerifiedAt != nil {
		t.Errorf("unverified row VerifiedAt = %v, want NULL", *rows[1].VerifiedAt)
	}
}

// TestEpisodeStateUnverifiedIsForwardOnly pins the episode state around
// verification: a
// sourced episode may become unverified (the file was refused at write time), and
// unverified may still become materialized on a later round, but a written file is
// never erased.
func TestEpisodeStateUnverifiedIsForwardOnly(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	if err := s.UpsertEpisode(ctx, &registry.Episode{
		TMDBID: 7, Season: 1, Episode: 1, State: statePtr(registry.State(store.EpisodeStateSourced)),
	}); err != nil {
		t.Fatalf("UpsertEpisode: %v", err)
	}
	stateOf := func() string {
		rows, err := s.ListEpisodes(ctx, 7, 1, 0)
		if err != nil {
			t.Fatalf("ListEpisodes: %v", err)
		}
		if len(rows) != 1 || rows[0].State == nil {
			t.Fatalf("rows = %+v", rows)
		}
		return string(*rows[0].State)
	}

	if err := s.AdvanceEpisodeState(ctx, 7, 1, 1, store.EpisodeStateUnverified); err != nil {
		t.Fatalf("AdvanceEpisodeState(unverified): %v", err)
	}
	if got := stateOf(); got != store.EpisodeStateUnverified {
		t.Fatalf("state = %q, want %q", got, store.EpisodeStateUnverified)
	}
	if err := s.AdvanceEpisodeState(ctx, 7, 1, 1, store.EpisodeStateMaterialized); err != nil {
		t.Fatalf("AdvanceEpisodeState(materialized): %v", err)
	}
	if got := stateOf(); got != store.EpisodeStateMaterialized {
		t.Fatalf("state = %q, want materialized", got)
	}
	if err := s.AdvanceEpisodeState(ctx, 7, 1, 1, store.EpisodeStateUnverified); err != nil {
		t.Fatalf("AdvanceEpisodeState(unverified after materialized): %v", err)
	}
	if got := stateOf(); got != store.EpisodeStateMaterialized {
		t.Fatalf("state = %q, want the written file to stay materialized", got)
	}
}
