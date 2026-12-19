//go:build integration

// This file is an opt-in smoke test against a real CMS site. It is excluded
// from `go test ./...` by default; run it with:
//
//	go test -tags integration -run TestIntegrationCMS -v ./internal/source/cms/
package cms

import (
	"context"
	"os"
	"testing"
	"time"
)

// Set CMS_API and, if needed, CMS_REFERER for a site you can query.
func TestIntegrationCMS(t *testing.T) {
	api := os.Getenv("CMS_API")
	if api == "" {
		t.Skip("CMS_API is not set")
	}
	c := New(Config{Key: "test", API: api, Referer: os.Getenv("CMS_REFERER"),
		Timeout: 20 * time.Second,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	items, err := c.Search(ctx, "爱的迫降")
	if err != nil {
		t.Skip("CMS unreachable")
	}
	t.Logf("hits=%d", len(items))
	if len(items) == 0 {
		t.Skip("CMS returned 0 hits for 爱的迫降; nothing to probe")
	}

	first := items[0]
	lines := ParseLines(first.PlayFrom, first.PlayURL)
	t.Logf("first item lines=%d play_from=%q", len(lines), first.PlayFrom)
	if len(lines) == 0 {
		t.Fatalf("first item %q has no parsed lines", first.VodName)
	}
	line := lines[0]
	t.Logf("first line name=%q episodes=%d", line.Name, len(line.Episodes))
	if len(line.Episodes) == 0 {
		t.Fatalf("first line %q has no episodes", line.Name)
	}

	ep := line.Episodes[0]
	_, ok := c.Probe(ctx, ep.URL)
	t.Logf("first episode playable=%v", ok)
}
