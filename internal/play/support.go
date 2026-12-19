package play

// Small shared helpers for the playback layer. They live in one file so the
// error-classification rules are visible together.

import (
	"context"
	"errors"
	"net"
)

// isTimeoutError reports whether err is a deadline or a network timeout. The
// distinction matters: "slow site, retry later" and "site answered 404" need
// different fixes, and the failure record must not collapse them.
func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr.Timeout()
	}
	return false
}
