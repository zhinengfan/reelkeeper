//go:build integration

package discover_test

import (
	"context"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/discover"
)

// TestIntegrationDoubanPull (douban half). It talks to
// the real movie.douban.com. Run it with:
//
//	go test -tags integration ./internal/discover -run Douban -v -count=1
//
// 豆瓣 needs no key; requests carry UA + Referer, and one page sends one request.
func TestIntegrationDoubanPull(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	source := discover.NewDouban(discover.DoubanConfig{Delay: -1})
	candidates, err := source.Pull(ctx, discover.Options{Limit: 5, Tag: "热门"})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(candidates) == 0 {
		t.Fatal("Pull returned no candidates for 热门")
	}
	for i, candidate := range candidates {
		if candidate.Title == "" || candidate.ExternalID == "" {
			t.Errorf("candidate %d has an empty title/id: %+v", i, candidate)
		}
		if candidate.Source != "douban" {
			t.Errorf("candidate %d source = %q", i, candidate.Source)
		}
		if candidate.Year != 0 {
			t.Errorf("candidate %d year = %d, want 0 (douban gives no year)", i, candidate.Year)
		}
		t.Logf("douban[%d]: title=%q id=%s remark=%q score=%.1f",
			i, candidate.Title, candidate.ExternalID, candidate.Remark, candidate.Score)
	}
}

// TestIntegrationDoubanKoreanTag checks that the 韩剧 tag still exists and
// yields KR candidates on the live endpoint.
func TestIntegrationDoubanKoreanTag(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	source := discover.NewDouban(discover.DoubanConfig{Delay: -1})
	candidates, err := source.Pull(ctx, discover.Options{Limit: 3, Tag: "韩剧"})
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(candidates) == 0 {
		t.Fatal("Pull returned no candidates for 韩剧")
	}
	for i, candidate := range candidates {
		if candidate.Origin != "KR" {
			t.Errorf("candidate %d origin = %q, want KR", i, candidate.Origin)
		}
		t.Logf("douban 韩剧[%d]: title=%q id=%s", i, candidate.Title, candidate.ExternalID)
	}
}
