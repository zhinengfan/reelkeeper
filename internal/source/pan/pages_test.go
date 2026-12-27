package pan

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/source/pan/panwire"
)

func TestSearchPagesContinueByQuery(t *testing.T) {
	for _, n := range []int{4, 6, 8, 11} {
		c := peer(t, n+1)
		disabled := c.cfg.ApprovedSources[n]
		c.cfg.DisabledSources = []string{disabled}
		queries := []string{"A title", "Another title"}
		seen := map[string][]string{}
		token := map[string]string{}
		for start := 0; start < n; start += panwire.MaxSources {
			for _, query := range queries {
				if start > 0 {
					c.builtin = &builtinSearch{path: c.builtin.path}
				}
				r, err := c.SearchPage(context.Background(), query, token[query])
				remaining := max(0, n-start-panwire.MaxSources)
				token[query] = r.Next.Token()
				if err != nil || r.Partial != (remaining > 0) || r.Remaining != remaining ||
					(token[query] != "") != r.Partial || len(r.Sources) > panwire.MaxSources || strings.Contains(token[query], query) {
					t.Fatalf("page %d/%d remaining=%d partial=%t err=%v", start, n, r.Remaining, r.Partial, err)
				}
				for _, s := range r.Sources {
					if s.ID == disabled || slices.Contains(seen[query], s.ID) {
						t.Fatal("disabled or duplicate source")
					}
					seen[query] = append(seen[query], s.ID)
				}
			}
		}
		for _, query := range queries {
			if len(seen[query]) != n {
				t.Fatal("incomplete scan", len(seen[query]), n)
			}
		}
	}
}

func TestSearchPagesKeepFailuresAndResetOnChange(t *testing.T) {
	c := peer(t, 8)
	page := func(query, cursor string) SearchReport {
		t.Helper()
		r, err := c.SearchPage(context.Background(), query, cursor)
		if err != nil && !errors.Is(err, ErrBuiltinFailed) {
			t.Fatal(err)
		}
		return r
	}
	first := page("first fails", "")
	if !first.Next.Failed || first.Next.Token() == "" {
		t.Fatal("lost a source error")
	}
	// A restarted client sees a healthy last page after an earlier failure.
	c.builtin = &builtinSearch{path: c.builtin.path}
	token := first.Next.Token()
	r := page("first fails", token)
	if len(r.Sources) != 4 || r.Sources[0].Status != panwire.OK || !r.Partial || r.Next.Token() != "" || r.Remaining != 0 {
		t.Fatal("claimed a complete scan after a failed page")
	}
	c.builtin = &builtinSearch{path: c.builtin.path}
	if r = page("new name", token); r.Remaining != 4 || r.Next.Failed {
		t.Fatal("title change did not restart the scan")
	}
	token = r.Next.Token()
	c.cfg.Types = []string{"quark", "aliyun"}
	if r = page("new name", token); r.Remaining != 4 {
		t.Fatal("provider change reused old results")
	}
	token = r.Next.Token()
	c.cfg.DisabledSources = []string{c.cfg.ApprovedSources[0]}
	if r = page("new name", token); r.Remaining != 3 {
		t.Fatal("grant change reused old results")
	}
	c.cfg.ApprovedSources = append(c.cfg.ApprovedSources, "unlisted")
	if _, err := c.SearchPage(context.Background(), "new name", r.Next.Token()); !errors.Is(err, ErrBuiltinApproval) {
		t.Fatal("unapproved ID after first page")
	}
}
