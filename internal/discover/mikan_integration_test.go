//go:build integration

package discover

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestMikanIntegration hits the live Mikan RSS feed and checks that
// episode-level items aggregate into work-level candidates. Acceptance #9.
func TestMikanIntegration(t *testing.T) {
	base := os.Getenv("MIKAN_BASE")
	if base == "" {
		t.Skip("MIKAN_BASE is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	src := NewMikan(MikanConfig{BaseURL: base})
	cands, err := src.Pull(ctx, Options{Limit: 200})
	if err != nil {
		t.Fatalf("live Mikan RSS: %v", err)
	}
	if len(cands) < 10 {
		t.Fatalf("live Mikan RSS aggregated %d works, want >= 10", len(cands))
	}
	t.Logf("aggregated %d works from Classic RSS", len(cands))
	for _, c := range cands {
		t.Logf("%-42s %-6s %s", c.Title, c.Origin, c.Remark)
	}
}
