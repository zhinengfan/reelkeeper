package lifecycle

// Machine-readable reasons. save_intent_protected is used as the whole reason
// of a pruned-title skip and as the Reason of a protected cleanup action;
// save_intent_lookup_error marks a fail-closed lookup failure.
const (
	ReasonSaveIntentProtected   = "save_intent_protected"
	ReasonSaveIntentLookupError = "save_intent_lookup_error"
)
