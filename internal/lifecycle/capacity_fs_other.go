//go:build !linux

package lifecycle

import "fmt"

// filesystemUsage is unavailable off Linux. Capacity still reports registry and
// media-tree sizes; only the volume totals are marked unavailable.
func filesystemUsage(path string) (total, free, used int64, err error) {
	return 0, 0, 0, fmt.Errorf("statfs %q is unsupported on this platform", path)
}
