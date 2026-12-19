package store

// the two corrective writes of the disk reconciliation. Both are
// narrow on purpose — one removes a registration whose file is confirmed gone,
// the other corrects a wrong completion mark — and both are regression-pinned
// here so a later refactor cannot turn them into general-purpose deletes or a
// backward state machine.

import (
	"context"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func intRef(value int) *int       { return &value }
func int64Ref(value int64) *int64 { return &value }

func TestDeleteArtifactCheckedIsNarrowAndConditional(t *testing.T) {
	ctx := context.Background()
	st := openEpisodeStore(t)

	path := "/media/tv/剧 (2020)/剧 S01E01.strm"
	kind := "strm"
	if err := st.WriteArtifact(ctx, &registry.Artifact{
		TMDBID: int64Ref(9), Season: intRef(1), Episode: intRef(1),
		Path: &path, Kind: &kind, WrittenAt: int64Ref(1),
	}); err != nil {
		t.Fatalf("WriteArtifact: %v", err)
	}
	artifacts, err := st.ListArtifacts(ctx, 0)
	if err != nil || len(artifacts) != 1 {
		t.Fatalf("artifacts = %d (err=%v), want 1", len(artifacts), err)
	}
	row := artifacts[0]

	// A conditional delete whose expected row differs from the stored one does
	// nothing: this is the concurrent-change protection.
	wrong := row
	otherPath := "/media/tv/剧 (2020)/剧 S01E02.strm"
	wrong.Path = &otherPath
	removed, err := st.DeleteArtifactChecked(ctx, wrong)
	if err != nil || removed {
		t.Fatalf("DeleteArtifactChecked(wrong path) = %v/%v, want false/nil", removed, err)
	}
	wrong = row
	otherEpisode := 2
	wrong.Episode = &otherEpisode
	removed, err = st.DeleteArtifactChecked(ctx, wrong)
	if err != nil || removed {
		t.Fatalf("DeleteArtifactChecked(wrong episode) = %v/%v, want false/nil", removed, err)
	}
	if rows, err := st.ListArtifacts(ctx, 0); err != nil || len(rows) != 1 {
		t.Fatalf("conditional delete removed the row: %d (err=%v)", len(rows), err)
	}

	removed, err = st.DeleteArtifactChecked(ctx, row)
	if err != nil || !removed {
		t.Fatalf("DeleteArtifactChecked(matching) = %v/%v, want true/nil", removed, err)
	}
	removed, err = st.DeleteArtifactChecked(ctx, row)
	if err != nil || removed {
		t.Fatalf("second DeleteArtifactChecked(matching) = %v/%v, want false/nil", removed, err)
	}
	if rows, err := st.ListArtifacts(ctx, 0); err != nil || len(rows) != 0 {
		t.Fatalf("artifacts = %d (err=%v), want 0", len(rows), err)
	}
	byPath, err := st.ListArtifactsByPath(ctx, path)
	if err != nil || len(byPath) != 0 {
		t.Fatalf("ListArtifactsByPath after delete = %d (err=%v), want 0", len(byPath), err)
	}
}

func TestResetEpisodeMaterializedOnlyWithoutArtifact(t *testing.T) {
	ctx := context.Background()
	st := openEpisodeStore(t)
	title := &registry.Title{TMDBID: 77, MediaType: "tv", State: registry.StateAvailable}
	if err := st.CreateTitle(ctx, title); err != nil {
		t.Fatalf("CreateTitle: %v", err)
	}
	if err := st.UpsertEpisode(ctx, &registry.Episode{
		TMDBID: 77, Season: 1, Episode: 1, State: episodeStateOf(EpisodeStateMaterialized),
	}); err != nil {
		t.Fatalf("UpsertEpisode: %v", err)
	}
	if err := st.UpsertEpisode(ctx, &registry.Episode{
		TMDBID: 77, Season: 1, Episode: 2, State: episodeStateOf(EpisodeStateMaterialized),
	}); err != nil {
		t.Fatalf("UpsertEpisode: %v", err)
	}
	path := "/media/tv/剧 (2020)/剧 S01E02.strm"
	kind := "mp4"
	if err := st.WriteArtifact(ctx, &registry.Artifact{
		TMDBID: int64Ref(77), Season: intRef(1), Episode: intRef(2),
		Path: &path, Kind: &kind, WrittenAt: int64Ref(1),
	}); err != nil {
		t.Fatalf("WriteArtifact: %v", err)
	}

	stateOf := func(episode int) string {
		rows, err := st.ListEpisodes(ctx, 77, 1, 0)
		if err != nil {
			t.Fatalf("ListEpisodes: %v", err)
		}
		for _, row := range rows {
			if row.Episode == episode {
				if row.State == nil {
					return ""
				}
				return string(*row.State)
			}
		}
		t.Fatalf("episode %d not found", episode)
		return ""
	}

	// E01 has no artifact: the wrong completion mark is corrected.
	changed, err := st.ResetEpisodeMaterialized(ctx, 77, 1, 1)
	if err != nil || !changed {
		t.Fatalf("ResetEpisodeMaterialized(E01) = %v/%v, want true/nil", changed, err)
	}
	if got := stateOf(1); got != EpisodeStateMissing {
		t.Fatalf("E01 state = %q, want %q", got, EpisodeStateMissing)
	}
	// Second call is a no-op: the mark is no longer materialized.
	changed, err = st.ResetEpisodeMaterialized(ctx, 77, 1, 1)
	if err != nil || changed {
		t.Fatalf("second ResetEpisodeMaterialized(E01) = %v/%v, want false/nil", changed, err)
	}

	// E02 still has an artifact row: its completion mark is true, never reset.
	changed, err = st.ResetEpisodeMaterialized(ctx, 77, 1, 2)
	if err != nil || changed {
		t.Fatalf("ResetEpisodeMaterialized(E02) = %v/%v, want false/nil", changed, err)
	}
	if got := stateOf(2); got != EpisodeStateMaterialized {
		t.Fatalf("E02 state = %q, want materialized", got)
	}

	// A non-materialized episode is not touched either.
	if err := st.AdvanceEpisodeState(ctx, 77, 1, 2, EpisodeStateUnverified); err != nil {
		// Forward-only: unverified is behind materialized, so this is a no-op.
		t.Fatalf("AdvanceEpisodeState: %v", err)
	}
	if got := stateOf(2); got != EpisodeStateMaterialized {
		t.Fatalf("E02 state = %q, want materialized (advance is forward-only)", got)
	}
}
