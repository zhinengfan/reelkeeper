package cms

import "errors"

// ErrNoPlayableLine means a search succeeded but no line produced a playable
// m3u8 (or the search itself returned nothing). Callers should match it with
// errors.Is and fall back to another source.
var ErrNoPlayableLine = errors.New("cms: no playable line")

// ErrNotFound means the CMS answered successfully but had no item for the
// query (unknown ID, deleted entry, or a code != 1 envelope). Callers match it
// with errors.Is and map it to HTTP 404 rather than an upstream failure.
var ErrNotFound = errors.New("cms: not found")

// Title disambiguation lives in internal/select. Ambiguity and
// year-mismatch are now selection failures (select.ErrAmbiguous /
// select.ErrAllFiltered / select.ErrBelowThreshold) so `rk auto` and
// `rk episode fetch` share one rule set and one error table. There is no
// second title normalizer or "first result" fallback left in this package.
