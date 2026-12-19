// Package registry defines the ReelKeeper registry data model and the
// lifecycle state machine.
package registry

import (
	"slices"
	"strings"
)

// State is a lifecycle state of a title or episode.
type State string

// Lifecycle states, in display order:
// Discovered → Matched → Sourced → Materialized → Available → Watching,
// whose branch is Finished / Dropped / Stale → Pruned, plus the Failed
// side branch reachable from every non-terminal step.
const (
	StateDiscovered   State = "Discovered"
	StateMatched      State = "Matched"
	StateSourced      State = "Sourced"
	StateMaterialized State = "Materialized"
	StateAvailable    State = "Available"
	StateWatching     State = "Watching"
	StateFinished     State = "Finished"
	StateDropped      State = "Dropped"
	StateStale        State = "Stale"
	StatePruned       State = "Pruned"
	StateFailed       State = "Failed"
)

var lifecycleStates = []State{
	StateDiscovered, StateMatched, StateSourced, StateMaterialized, StateAvailable,
	StateWatching, StateFinished, StateDropped, StateStale, StatePruned, StateFailed,
}

// LifecycleStates returns a copy in CLI display order.
func LifecycleStates() []State { return slices.Clone(lifecycleStates) }

// TitleTopic is shared by the SQLite event stream and live webhooks.
func (s State) TitleTopic() string { return "title." + strings.ToLower(string(s)) }

// These states cannot enter Failed or be retry targets.
var terminalStates = map[State]struct{}{
	StateFinished: {},
	StateDropped:  {},
	StatePruned:   {},
}

// forwardTransitions is the ordinary state graph. The Failed side branch is
// handled separately in ValidTransition.
var forwardTransitions = map[State][]State{
	StateDiscovered:   {StateMatched},
	StateMatched:      {StateSourced},
	StateSourced:      {StateMaterialized},
	StateMaterialized: {StateAvailable},
	StateAvailable:    {StateWatching, StateStale},
	StateWatching:     {StateFinished, StateDropped, StateStale},
	StateFinished:     {StateStale},
	StateDropped:      {StateStale},
	StateStale:        {StatePruned},
}

// String returns the state name as stored.
func (s State) String() string {
	return string(s)
}

// ValidTransition reports whether from → to is a legal lifecycle transition.
//
// Legal edges are forwardTransitions plus the Failed side branch:
// every non-terminal state may enter Failed, and Failed may retry back to
// any non-terminal state. Finished and Dropped can still become Stale.
// Self-transitions are rejected.
func ValidTransition(from, to State) bool {
	if !slices.Contains(lifecycleStates, from) {
		return false
	}
	if !slices.Contains(lifecycleStates, to) {
		return false
	}
	if from == to {
		return false
	}

	if to == StateFailed {
		_, terminal := terminalStates[from]
		return !terminal
	}
	if from == StateFailed {
		_, terminal := terminalStates[to]
		return !terminal
	}

	for _, next := range forwardTransitions[from] {
		if next == to {
			return true
		}
	}
	return false
}
