package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func openStore(t *testing.T) (*store.Store, context.Context) {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s, context.Background()
}

func TestRekeyTitleMovesTemporaryRow(t *testing.T) {
	s, ctx := openStore(t)
	// temporary row inserted by the discovery layer
	temp := &registry.Title{
		TMDBID: -1234567, MediaType: "tv", NameZH: p("暗潮之下"),
		State: registry.StateDiscovered, DiscoveredFrom: p("tmdb:trending"),
	}
	if err := s.CreateTitle(ctx, temp); err != nil {
		t.Fatal(err)
	}

	const key = "discover:douban:10"
	if err := s.PutAlias(ctx, key, temp.TMDBID, "discover douban"); err != nil {
		t.Fatal(err)
	}
	if err := s.RekeyTitle(ctx, -1234567, 285322); err != nil {
		t.Fatalf("RekeyTitle: %v", err)
	}

	if id, ok, err := s.GetAlias(ctx, key); err != nil || !ok || id != 285322 {
		t.Errorf("discovery alias = %d, %v, %v; want 285322", id, ok, err)
	}
	// the temporary row must be gone
	if _, err := s.GetTitle(ctx, -1234567); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("临时行应已消失, got %v", err)
	}
	// the positive-id row must exist and keep the original data
	got, err := s.GetTitle(ctx, 285322)
	if err != nil {
		t.Fatalf("正数行应存在: %v", err)
	}
	if got.NameZH == nil || *got.NameZH != "暗潮之下" {
		t.Fatalf("数据丢失: %+v", got)
	}
	if got.State != registry.StateDiscovered {
		t.Fatalf("状态应保留 Discovered, got %v", got.State)
	}
}

func TestRekeyTitleDropsTemporaryWhenTargetExists(t *testing.T) {
	s, ctx := openStore(t)
	for _, id := range []int64{-999, 12345} {
		if err := s.CreateTitle(ctx, &registry.Title{
			TMDBID: id, MediaType: "tv", NameZH: p("同名作品"),
			State: registry.StateDiscovered,
		}); err != nil {
			t.Fatal(err)
		}
	}
	const key = "discover:douban:10"
	if err := s.PutAlias(ctx, key, -999, "discover douban"); err != nil {
		t.Fatal(err)
	}
	if err := s.RekeyTitle(ctx, -999, 12345); err != nil {
		t.Fatal(err)
	}
	if id, ok, err := s.GetAlias(ctx, key); err != nil || !ok || id != 12345 {
		t.Errorf("discovery alias = %d, %v, %v; want 12345", id, ok, err)
	}
	if _, err := s.GetTitle(ctx, -999); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("目标已存在时应删掉临时行")
	}
	if _, err := s.GetTitle(ctx, 12345); err != nil {
		t.Fatal("目标行必须保留")
	}
}

func TestRekeyTitleRejectsBadArgs(t *testing.T) {
	s, ctx := openStore(t)
	if err := s.RekeyTitle(ctx, 100, 200); err == nil {
		t.Fatal("源不是负数应报错")
	}
	if err := s.RekeyTitle(ctx, -100, 0); err == nil {
		t.Fatal("目标不是正数应报错")
	}
}
