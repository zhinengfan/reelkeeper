//go:build integration

package discover

import (
	"context"
	"testing"
	"time"
)

// TestBangumiRankIntegration hits the live Bangumi API.
func TestBangumiRankIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	src := NewBangumi(BangumiConfig{})
	cands, err := src.Pull(ctx, Options{Limit: 5})
	if err != nil {
		t.Fatalf("live Bangumi rank: %v", err)
	}
	if len(cands) < 5 {
		t.Fatalf("live Bangumi rank returned %d candidates, want >= 5", len(cands))
	}
	for _, c := range cands {
		t.Logf("id=%-8s year=%-4d score=%-4.1f %-5s %s", c.ExternalID, c.Year, c.Score, c.Remark, c.Title)
	}
}

// TestBangumiCalendarIntegration hits the live calendar endpoint.
func TestBangumiCalendarIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	src := NewBangumi(BangumiConfig{})
	cands, err := src.Pull(ctx, Options{Tag: "calendar", Limit: 10})
	if err != nil {
		t.Fatalf("live Bangumi calendar: %v", err)
	}
	if len(cands) < 5 {
		t.Fatalf("live Bangumi calendar returned %d candidates, want >= 5", len(cands))
	}
	for _, c := range cands {
		t.Logf("%-5s year=%-4d score=%-4.1f %s", c.Remark, c.Year, c.Score, c.Title)
	}
}
