package lifecycle

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/events"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// Engine-level regression: a budget smaller than the backlog must rotate through
// every row instead of serving the same head forever. With limit=50 over 7 states
// the Discovered share is 8 (50/7 = 7 plus the remainder), and the 20 seeded rows
// are covered after 3 passes.
func TestAdvanceAllRotatesThroughTheBacklog(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	for i := 1; i <= 20; i++ {
		env.seedTitle(t, int64(1000+i), registry.StateDiscovered, "待匹配剧")
	}

	visited := make(map[int64]int)
	engine := env.newEngine(WithMatcher(MatcherFunc(func(_ context.Context, title *registry.Title) (*MatchResult, error) {
		visited[title.TMDBID]++
		return nil, errors.New("tmdb /search/tv: request failed: EOF")
	})))

	for round := 0; round < 3; round++ {
		_, stats, err := engine.AdvanceAllWithStats(context.Background(), 50)
		if err != nil {
			t.Fatalf("AdvanceAllWithStats round %d: %v", round, err)
		}
		if round == 0 {
			if stats.PerState != 7 {
				t.Errorf("PerState = %d, want 7 (50/7)", stats.PerState)
			}
			if stats.Visited != 8 {
				t.Errorf("Visited = %d, want 8 (7 + the 50%%7 remainder)", stats.Visited)
			}
			if stats.Deferred != 12 {
				t.Errorf("Deferred = %d, want 12 of the 20 Discovered rows", stats.Deferred)
			}
			if len(stats.States) != 7 || stats.States[0].State != registry.StateDiscovered {
				t.Fatalf("states = %+v, want Discovered first", stats.States)
			}
			discovered := stats.States[0]
			if discovered.Total != 20 || discovered.Picked != 8 || discovered.Deferred != 12 {
				t.Errorf("Discovered stat = %+v, want total=20 picked=8 deferred=12", discovered)
			}
			if discovered.Cursor != 1008 {
				t.Errorf("Discovered cursor = %d, want 1008 (last id of the first window)", discovered.Cursor)
			}
		}
	}

	for id := int64(1001); id <= 1020; id++ {
		if visited[id] == 0 {
			t.Errorf("title %d was never visited after 3 passes (visited=%v)", id, visited)
		}
	}
	if len(visited) != 20 {
		t.Errorf("visited %d distinct titles, want 20", len(visited))
	}
}

// A fresh process (`rk auto` builds a new Engine per invocation) must resume the
// rotation from the number of closed auto rounds instead of always restarting at
// the head. One closed automation.run round shifts the first window by one
// quota.
func TestAdvanceAllSeedsTheCursorFromClosedRounds(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	for i := 1; i <= 20; i++ {
		env.seedTitle(t, int64(1000+i), registry.StateDiscovered, "待匹配剧")
	}
	if err := env.st.AppendEvent(context.Background(), events.TopicAutomationRun, map[string]any{"n": 1}); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}

	var visited []int64
	engine := env.newEngine(WithMatcher(MatcherFunc(func(_ context.Context, title *registry.Title) (*MatchResult, error) {
		visited = append(visited, title.TMDBID)
		return nil, errors.New("TMDB unavailable")
	})))

	if _, err := engine.AdvanceAll(context.Background(), 50); err != nil {
		t.Fatalf("AdvanceAll: %v", err)
	}
	want := []int64{1009, 1010, 1011, 1012, 1013, 1014, 1015, 1016}
	if len(visited) != len(want) {
		t.Fatalf("visited = %v, want %v", visited, want)
	}
	for i := range want {
		if visited[i] != want[i] {
			t.Fatalf("visited = %v, want %v", visited, want)
		}
	}
}

// The remaining budget is distributed instead of being thrown away by the
// integer division: limit=10 over 7 states is 2/2/2/1/1/1/1, not 1*7.
func TestAdvanceAllUsesTheWholeBudget(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	for i := 0; i < 5; i++ {
		env.seedTitle(t, int64(2000+i), registry.StateDiscovered, "D")
		env.seedTitle(t, int64(3000+i), registry.StateMatched, "M")
		env.seedTitle(t, int64(4000+i), registry.StateSourced, "S")
	}
	for i := 0; i < 2; i++ {
		env.seedTitle(t, int64(5000+i), registry.StateMaterialized, "Ma")
		env.seedTitle(t, int64(6000+i), registry.StateAvailable, "A")
		env.seedTitle(t, int64(7000+i), registry.StateWatching, "W")
		env.seedTitle(t, int64(8000+i), registry.StateStale, "St")
	}
	engine := env.newEngine()

	steps, stats, err := engine.AdvanceAllWithStats(context.Background(), 10)
	if err != nil {
		t.Fatalf("AdvanceAllWithStats: %v", err)
	}
	if stats.PerState != 1 {
		t.Errorf("PerState = %d, want 1 (10/7)", stats.PerState)
	}
	if stats.Visited != 10 || len(steps) != 10 {
		t.Errorf("visited/steps = %d/%d, want 10/10 (the remainder must be used)", stats.Visited, len(steps))
	}
	wantPicked := []int{2, 2, 2, 1, 1, 1, 1}
	for i, want := range wantPicked {
		if stats.States[i].Picked != want {
			t.Errorf("state %s picked %d, want %d", stats.States[i].State, stats.States[i].Picked, want)
		}
	}
}

// A CLI invocation builds a new Engine every time. Simulating three fresh
// processes (append automation.run after each pass, build a new Engine) must
// still visit all 20 rows: otherwise the tail is only reachable in `rk serve`.
func TestFreshEnginesRotateAcrossCLIRounds(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	for i := 1; i <= 20; i++ {
		env.seedTitle(t, int64(1000+i), registry.StateDiscovered, "待匹配剧")
	}

	visited := make(map[int64]struct{})
	for round := 0; round < 3; round++ {
		engine := env.newEngine(WithMatcher(MatcherFunc(func(_ context.Context, title *registry.Title) (*MatchResult, error) {
			visited[title.TMDBID] = struct{}{}
			return nil, errors.New("TMDB unavailable")
		})))
		if _, err := engine.AdvanceAll(context.Background(), 50); err != nil {
			t.Fatalf("AdvanceAll round %d: %v", round, err)
		}
		// rk auto closes the round with automation.run; the next process reads
		// that count to resume the rotation.
		if err := env.st.AppendEvent(context.Background(), events.TopicAutomationRun, map[string]any{"round": round}); err != nil {
			t.Fatalf("AppendEvent round %d: %v", round, err)
		}
	}

	for id := int64(1001); id <= 1020; id++ {
		if _, ok := visited[id]; !ok {
			t.Errorf("title %d was never visited by the three fresh Engines (visited=%v)", id, visited)
		}
	}
}

// PerState is only the floor share (limit/7); the real budget is 8/7/7/7/7/7/7 for
// limit=50, and a `--json` reader must be able to see that without recomputing the
// remainder split. QuotaPerState and States[i].Quota carry the actual numbers, and
// the algorithm itself is untouched (the 8/7/7/7/7/7/7 behaviour is deliberate).
func TestAdvanceAllReportsTheRealPerStateQuota(t *testing.T) {
	env := newTestEnv(t, defaultRules)
	for i := 0; i < 20; i++ {
		env.seedTitle(t, int64(1000+i), registry.StateDiscovered, "待匹配剧")
	}
	engine := env.newEngine()

	_, stats, err := engine.AdvanceAllWithStats(context.Background(), 50)
	if err != nil {
		t.Fatalf("AdvanceAllWithStats: %v", err)
	}
	if stats.PerState != 7 {
		t.Fatalf("PerState (floor) = %d, want 7", stats.PerState)
	}
	wantQuotas := []int{8, 7, 7, 7, 7, 7, 7}
	if !slices.Equal(stats.QuotaPerState, wantQuotas) {
		t.Fatalf("QuotaPerState = %v, want %v", stats.QuotaPerState, wantQuotas)
	}
	if len(stats.States) != len(wantQuotas) {
		t.Fatalf("states = %d, want %d", len(stats.States), len(wantQuotas))
	}
	for index, want := range wantQuotas {
		if stats.States[index].Quota != want {
			t.Errorf("state %s quota = %d, want %d",
				stats.States[index].State, stats.States[index].Quota, want)
		}
	}

	// limit=10 must report 2/2/2/1/1/1/1, not 1/1/1/1/1/1/1.
	_, limited, err := engine.AdvanceAllWithStats(context.Background(), 10)
	if err != nil {
		t.Fatalf("AdvanceAllWithStats limit=10: %v", err)
	}
	if want := []int{2, 2, 2, 1, 1, 1, 1}; !slices.Equal(limited.QuotaPerState, want) {
		t.Fatalf("QuotaPerState (limit=10) = %v, want %v", limited.QuotaPerState, want)
	}
}
