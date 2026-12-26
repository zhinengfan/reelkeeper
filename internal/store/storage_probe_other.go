//go:build !linux && !darwin

package store

import "errors"

func ProbeSnapshotStorage(string) error {
	return errors.New("snapshot storage is unsupported on this platform")
}
