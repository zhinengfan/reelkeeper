package store_test

import (
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestLibraryAuditFindsEachInconsistentRow(t *testing.T) {
	s, ctx := newStore(t)
	seedTitle(t, s, ctx)
	for _, id := range []int64{85552, 42} {
		if err := s.UpsertEpisode(ctx, &registry.Episode{TMDBID: id, Season: 1, Episode: 1}); err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range []struct {
		id   int64
		file string
	}{{85552, "series.strm"}, {42, "orphan.strm"}, {42, "orphan.mkv"}} {
		if err := s.WriteArtifact(ctx, &registry.Artifact{TMDBID: p(a.id), Season: p(1), Episode: p(1), Path: p(a.file)}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.AuditArtifacts(ctx, 1)
	if err != nil || len(rows) != 1 || rows[0].Reason != "episode_not_materialized" {
		t.Errorf("artifact audit = %+v, %v; want episode_not_materialized", rows, err)
	}
	if err := s.AdvanceEpisodeState(ctx, 85552, 1, 1, "materialized"); err != nil {
		t.Fatal(err)
	}
	rows, err = s.AuditArtifacts(ctx, 1)
	if err != nil || len(rows) != 1 || rows[0].Reason != "title_missing" {
		t.Errorf("limited audit = %+v, %v; want orphan", rows, err)
	}
	gaps, err := s.AuditEpisodes(ctx, 0)
	if err != nil || len(gaps) != 1 || gaps[0].TMDBID != 42 || gaps[0].Reason != "title_missing" {
		t.Errorf("episode audit returned %d rows, %v; want one orphan", len(gaps), err)
	}
}
