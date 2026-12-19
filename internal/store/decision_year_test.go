package store_test

// Regression tests for the pending-decision queue: the year component of the business subject. The
// business subject of match_ambiguous/no_match includes the year, so 信号/2016 and 信号/2018 are two
// rows; year=0 (missing) is its own bucket. Everything runs in t.TempDir(); no real registry.db, NAS,
// Docker or external service is touched.

import (
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// preYearSignalKey is the key computed for 信号/2016 before the year component
// was added. The migration must rewrite it in place.
const preYearSignalKey = "title=信号|media_type=tv"

// postYearSignalKey is the year-aware key.
const postYearSignalKey = "title=信号|media_type=tv|year=2016"

// TestPushDecisionKeepsSameTitleDifferentYearApart: two
// PushDecision calls for the same raw title and different years must produce two
// rows. The same title/year still dedupes, and a missing year is its own bucket.
func TestPushDecisionKeepsSameTitleDifferentYearApart(t *testing.T) {
	s, ctx := newStore(t)

	first, err := s.PushDecision(ctx, registry.KindMatchAmbiguous, map[string]any{
		"raw_title": "信号", "media_type": "tv", "year": 2016,
	})
	if err != nil {
		t.Fatalf("push 信号/2016: %v", err)
	}
	second, err := s.PushDecision(ctx, registry.KindMatchAmbiguous, map[string]any{
		"raw_title": "信号", "media_type": "tv", "year": 2018,
	})
	if err != nil {
		t.Fatalf("push 信号/2018: %v", err)
	}
	if first == second {
		t.Fatalf("信号/2016 and 信号/2018 were folded into row %d; they are two works", first)
	}
	again, err := s.PushDecision(ctx, registry.KindMatchAmbiguous, map[string]any{
		"raw_title": "信号", "media_type": "tv", "year": 2016,
	})
	if err != nil {
		t.Fatalf("re-push 信号/2016: %v", err)
	}
	if again != first {
		t.Fatalf("re-push 信号/2016 returned row %d, want the existing row %d", again, first)
	}
	noYear, err := s.PushDecision(ctx, registry.KindMatchAmbiguous, map[string]any{
		"raw_title": "信号", "media_type": "tv",
	})
	if err != nil {
		t.Fatalf("push 信号 without year: %v", err)
	}
	if noYear == first || noYear == second {
		t.Fatalf("a year-less payload was folded into a real year bucket (id %d)", noYear)
	}
	if got := countPendingDecisions(t, s, ctx, registry.KindMatchAmbiguous); got != 3 {
		t.Fatalf("pending rows = %d, want 3 (2016, 2018, unknown year)", got)
	}
}
