//go:build !linux

package pan

import "fmt"

// defaultFreeSpace is unavailable off Linux. Download fails before writing
// anything rather than skipping the safety check; tests and other platforms
// must inject Downloader.FreeSpace.
func defaultFreeSpace(path string) (int64, error) {
	return 0, fmt.Errorf("free-space check on %q is unsupported on this platform; inject Downloader.FreeSpace", path)
}
