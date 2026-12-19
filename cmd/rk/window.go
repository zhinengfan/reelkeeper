package main

// Rotating windows shared by the round's bounded passes.
//
// Two passes need the same fairness rule: `rk episode dates` walks titles
// whose episodes still lack a broadcast date, and the maintain pass walks
// in-library titles that may have new episodes. Both are bounded per round, and
// both must keep moving when the head of the list never finishes (a title whose
// TMDB has no dates, a title whose gap nobody serves). lifecycle.selectAdvanceWindow
// is the reference implementation for that rule; these helpers keep the arithmetic
// in one place so the two passes cannot drift apart.

// rotationStart is where a rotating window of quota items starts inside total
// items for a given round seed. quota <= 0 or an empty list starts at the head.
func rotationStart(total, seed, quota int) int {
	if total <= 0 || quota <= 0 || seed <= 0 {
		return 0
	}
	start := (seed * quota) % total
	if start < 0 || start >= total {
		return 0
	}
	return start
}

// rotateSlice returns a rotating window over items: the window wraps around the
// end, so every item is reached after at most ceil(total/quota) rounds.
func rotateSlice[T any](items []T, seed, quota int) []T {
	total := len(items)
	if total == 0 {
		return nil
	}
	if quota <= 0 || quota >= total {
		return append([]T(nil), items...)
	}
	start := rotationStart(total, seed, quota)
	page := make([]T, 0, quota)
	for i := 0; i < quota; i++ {
		page = append(page, items[(start+i)%total])
	}
	return page
}
