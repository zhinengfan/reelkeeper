package store_test

// the two store capabilities the re-verification needs.
//
//   - ListArtifactsFiltered: walk the table with --kind / --title / --limit,
//     where --limit must cap the *selected* rows (not the whole table).
//   - MarkArtifactVerified: advance verified_at and nothing else.
//
// Everything runs in t.TempDir(); no NAS, no production registry.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// seedArtifactRow writes one artifact through the public API.
func seedArtifactRow(t *testing.T, s *store.Store, ctx context.Context, tmdbID int64, path, kind string, writtenAt, verifiedAt *int64) {
	t.Helper()
	if err := s.WriteArtifact(ctx, &registry.Artifact{
		TMDBID:     p(tmdbID),
		Path:       p(path),
		Kind:       p(kind),
		WrittenAt:  writtenAt,
		VerifiedAt: verifiedAt,
	}); err != nil {
		t.Fatalf("WriteArtifact(%s): %v", path, err)
	}
}

// TestListArtifactsFilteredNarrowsByKindTitleAndLimit pins the filter contract:
// an empty filter is "everything", and --limit applies after filtering (a limit
// that capped the table first would silently return the wrong kind).
func TestListArtifactsFilteredNarrowsByKindTitleAndLimit(t *testing.T) {
	s, ctx := newStore(t)
	now := int64(1_700_000_000)
	seedArtifactRow(t, s, ctx, 100, "/media/100a.strm", "strm", &now, nil)
	seedArtifactRow(t, s, ctx, 100, "/media/100b.mp4", "mp4", &now, nil)
	seedArtifactRow(t, s, ctx, 200, "/media/200a.strm", "strm", &now, nil)

	all, err := s.ListArtifactsFiltered(ctx, store.ArtifactFilter{})
	if err != nil {
		t.Fatalf("ListArtifactsFiltered(all): %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("all = %d rows, want 3", len(all))
	}

	strm, err := s.ListArtifactsFiltered(ctx, store.ArtifactFilter{Kind: "strm"})
	if err != nil {
		t.Fatalf("ListArtifactsFiltered(kind=strm): %v", err)
	}
	if len(strm) != 2 {
		t.Fatalf("kind=strm = %d rows, want 2", len(strm))
	}
	for _, artifact := range strm {
		if artifact.Kind == nil || *artifact.Kind != "strm" {
			t.Fatalf("kind=strm returned kind %v", artifact.Kind)
		}
	}

	oneTitle, err := s.ListArtifactsFiltered(ctx, store.ArtifactFilter{TMDBID: 100})
	if err != nil {
		t.Fatalf("ListArtifactsFiltered(tmdb=100): %v", err)
	}
	if len(oneTitle) != 2 {
		t.Fatalf("tmdb=100 = %d rows, want 2", len(oneTitle))
	}

	limited, err := s.ListArtifactsFiltered(ctx, store.ArtifactFilter{TMDBID: 100, Kind: "strm", Limit: 1})
	if err != nil {
		t.Fatalf("ListArtifactsFiltered(limit=1): %v", err)
	}
	if len(limited) != 1 {
		t.Fatalf("limit=1 = %d rows, want 1", len(limited))
	}
	if limited[0].Path == nil || *limited[0].Path != "/media/100a.strm" {
		t.Fatalf("limit=1 path = %v, want the first *strm* row /media/100a.strm", limited[0].Path)
	}
}

// TestMarkArtifactVerifiedWritesOnlyVerifiedAt is the "no side effects" proof
// for the write half: verified_at advances, and path / kind / written_at /
// scanned / the title row stay exactly as they were.
func TestMarkArtifactVerifiedWritesOnlyVerifiedAt(t *testing.T) {
	s, ctx := newStore(t)
	written := int64(1_700_000_000)
	oldVerified := int64(1_700_000_500)
	seedArtifactRow(t, s, ctx, 100, "/media/a.strm", "strm", &written, nil)
	seedArtifactRow(t, s, ctx, 200, "/media/b.strm", "strm", &written, &oldVerified)

	if err := s.CreateTitle(ctx, &registry.Title{
		TMDBID: 100, MediaType: "tv", NameZH: p("测试剧"), State: registry.StateAvailable,
		DiscoveredFrom: p("test"), DiscoveredAt: &written, UpdatedAt: &written,
	}); err != nil {
		t.Fatalf("CreateTitle: %v", err)
	}

	before, err := s.ListArtifactsFiltered(ctx, store.ArtifactFilter{})
	if err != nil {
		t.Fatalf("ListArtifactsFiltered: %v", err)
	}
	if len(before) != 2 {
		t.Fatalf("artifacts = %d, want 2", len(before))
	}

	at := time.Unix(1_800_000_000, 0)
	if err := s.MarkArtifactVerified(ctx, before[0].ID, at); err != nil {
		t.Fatalf("MarkArtifactVerified: %v", err)
	}

	after, err := s.ListArtifactsFiltered(ctx, store.ArtifactFilter{})
	if err != nil {
		t.Fatalf("ListArtifactsFiltered: %v", err)
	}
	for i := range after {
		was, now := before[i], after[i]
		if was.ID != now.ID || deref(was.Path) != deref(now.Path) || deref(was.Kind) != deref(now.Kind) {
			t.Fatalf("row %d changed identity: %+v -> %+v", was.ID, was, now)
		}
		if derefInt(was.WrittenAt) != derefInt(now.WrittenAt) || derefBool(was.Scanned) != derefBool(now.Scanned) {
			t.Fatalf("row %d changed written_at/scanned: %+v -> %+v", was.ID, was, now)
		}
		if was.TMDBID == nil || now.TMDBID == nil || *was.TMDBID != *now.TMDBID {
			t.Fatalf("row %d changed tmdb_id: %v -> %v", was.ID, was.TMDBID, now.TMDBID)
		}
	}
	if after[0].VerifiedAt == nil || *after[0].VerifiedAt != at.Unix() {
		t.Errorf("verified_at = %v, want %d", after[0].VerifiedAt, at.Unix())
	}
	if after[1].VerifiedAt == nil || *after[1].VerifiedAt != oldVerified {
		t.Errorf("the untouched row's verified_at = %v, want %d", after[1].VerifiedAt, oldVerified)
	}

	title, err := s.GetTitle(ctx, 100)
	if err != nil {
		t.Fatalf("GetTitle: %v", err)
	}
	if title.State != registry.StateAvailable {
		t.Errorf("title state = %s, want Available (this command must never move a title)", title.State)
	}

	if err := s.MarkArtifactVerified(ctx, 999_999, at); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("MarkArtifactVerified(missing id) = %v, want store.ErrNotFound", err)
	}
}

func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func derefInt(value *int64) int64 {
	if value == nil {
		return -1
	}
	return *value
}

func derefBool(value *bool) bool {
	return value != nil && *value
}

// TestListArtifactsVerifyDueOrderIsTheSpotCheckRotation pins the order a bounded
// spot check depends on: never-verified rows first, then the oldest verified_at,
// then id. Without it `rk artifact verify --limit N` would re-check the same first
// N rows every night and never see the rest of the library.
func TestListArtifactsVerifyDueOrderIsTheSpotCheckRotation(t *testing.T) {
	s, ctx := newStore(t)
	now := int64(1_700_000_000)
	old := now - 30*86400
	older := now - 90*86400
	seedArtifactRow(t, s, ctx, 100, "/media/fresh.strm", "strm", &now, &now)
	seedArtifactRow(t, s, ctx, 101, "/media/old.strm", "strm", &now, &old)
	seedArtifactRow(t, s, ctx, 102, "/media/never.strm", "strm", &now, nil)
	seedArtifactRow(t, s, ctx, 103, "/media/older.strm", "strm", &now, &older)

	due, err := s.ListArtifactsFiltered(ctx, store.ArtifactFilter{Order: store.ArtifactOrderVerifyDue})
	if err != nil {
		t.Fatalf("ListArtifactsFiltered(verify_due): %v", err)
	}
	want := []string{"/media/never.strm", "/media/older.strm", "/media/old.strm", "/media/fresh.strm"}
	if len(due) != len(want) {
		t.Fatalf("verify_due = %d rows, want %d", len(due), len(want))
	}
	for i, path := range want {
		if due[i].Path == nil || *due[i].Path != path {
			t.Fatalf("verify_due[%d] = %v, want %s (order: never → oldest → newest)", i, due[i].Path, path)
		}
	}

	// --limit therefore takes the least recently observed rows.
	limited, err := s.ListArtifactsFiltered(ctx, store.ArtifactFilter{Order: store.ArtifactOrderVerifyDue, Limit: 2})
	if err != nil {
		t.Fatalf("ListArtifactsFiltered(verify_due, limit=2): %v", err)
	}
	if len(limited) != 2 || limited[0].Path == nil || *limited[0].Path != "/media/never.strm" ||
		limited[1].Path == nil || *limited[1].Path != "/media/older.strm" {
		t.Fatalf("verify_due limit=2 = %v, want never + oldest", limited)
	}

	// The historical id order stays available and unchanged.
	byID, err := s.ListArtifactsFiltered(ctx, store.ArtifactFilter{Order: store.ArtifactOrderID})
	if err != nil {
		t.Fatalf("ListArtifactsFiltered(id): %v", err)
	}
	if len(byID) != 4 || byID[0].ID > byID[1].ID {
		t.Fatalf("id order = %v, want ascending id", byID)
	}
}
