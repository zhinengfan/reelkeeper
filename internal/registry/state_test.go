package registry

import "testing"

func TestStaleReachableFromAllStaleSources(t *testing.T) {
	// Pruning (Stale/Pruned) must be reachable from every state the rules can
	// judge stale, otherwise lifecycle's prune rules would never take effect.
	for _, from := range []State{StateAvailable, StateWatching, StateFinished, StateDropped} {
		if !ValidTransition(from, StateStale) {
			t.Fatalf("%s → Stale 应合法（否则淘汰规则不可达）", from)
		}
	}
	if !ValidTransition(StateStale, StatePruned) {
		t.Fatal("Stale → Pruned 应合法")
	}
	if ValidTransition(StateAvailable, StatePruned) {
		t.Fatal("不能跳过 Stale 直接 Pruned（要留观察点）")
	}
	if ValidTransition(StatePruned, StateStale) {
		t.Fatal("Pruned 是终点，不能复活")
	}
}
