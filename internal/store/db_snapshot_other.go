//go:build !linux && !darwin

package store

import (
	"context"
	"errors"
)

func (*SnapshotReport) run(context.Context, string, bool) error {
	return errors.New("snapshot directory locking and file identity checks unavailable on this platform")
}
