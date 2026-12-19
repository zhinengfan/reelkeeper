package pan

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
)

// ErrMountsUnsupported means this platform has no /proc/mounts to read.
// Callers should treat it as "cannot tell", not as a failed probe.
var ErrMountsUnsupported = errors.New("pan: mount detection is only supported on linux")

// MountsPath is where Linux exposes the current mount table. Tests use it as
// the default fixture name; callers can also use ReadMounts directly.
const MountsPath = "/proc/mounts"

// Mount is one rclone-backed cloud-drive mount.
type Mount struct {
	Device string `json:"device"` // e.g. "example-drive:remote/folder"
	Path   string `json:"path"`   // e.g. "/mnt/example-drive"
	FSType string `json:"fstype"` // always "fuse.rclone" in practice
}

// DetectMounts returns the rclone mounts of this machine.
//
// On non-Linux platforms it returns an empty slice together with
// ErrMountsUnsupported instead of panicking: the test/dev environment has no
// /proc/mounts, and "this platform cannot tell" differs from "no mounts".
func DetectMounts() ([]Mount, error) {
	return detectMounts(runtime.GOOS, MountsPath)
}

// detectMounts is the testable core of DetectMounts. goos is injected so the
// non-Linux branch can be exercised on a Linux test runner.
func detectMounts(goos, path string) ([]Mount, error) {
	if goos != "linux" {
		return []Mount{}, ErrMountsUnsupported
	}
	return ReadMounts(path)
}

// ReadMounts parses a /proc/mounts-style file and returns only fuse.rclone
// entries. path is injectable so tests can use a fixture; an empty path means
// MountsPath.
//
// A file with no rclone mounts returns an empty (non-nil) slice. A missing or
// unreadable file returns a contextual error.
func ReadMounts(path string) ([]Mount, error) {
	if strings.TrimSpace(path) == "" {
		path = MountsPath
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("pan: read mount table %q: %w", path, err)
	}
	defer file.Close()

	mounts, err := parseMounts(file)
	if err != nil {
		return nil, fmt.Errorf("pan: read mount table %q: %w", path, err)
	}
	return mounts, nil
}

// parseMounts scans one /proc/mounts document. Each line is six whitespace
// separated fields: device mountpoint fstype options dump pass. Lines with too
// few fields are skipped rather than failing the whole probe.
func parseMounts(r io.Reader) ([]Mount, error) {
	mounts := make([]Mount, 0)
	scanner := bufio.NewScanner(r)
	// /proc/mounts lines are short, but an odd options list must not silently
	// truncate the scan.
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 3 {
			continue
		}
		if !isRcloneFSType(fields[2]) {
			continue
		}
		mounts = append(mounts, Mount{
			Device: unescapeMountField(fields[0]),
			Path:   unescapeMountField(fields[1]),
			FSType: fields[2],
		})
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan mount table: %w", err)
	}
	return mounts, nil
}

// isRcloneFSType matches the fstype 飞牛 (and a manual `rclone mount`) report.
func isRcloneFSType(fstype string) bool {
	return fstype == "fuse.rclone"
}

// unescapeMountField decodes the octal escapes used by /proc/mounts (\040 for
// a space, \011 for a tab, \134 for a backslash) so mount paths compare
// correctly with sources.yaml.
func unescapeMountField(field string) string {
	if !strings.Contains(field, "\\") {
		return field
	}
	var builder strings.Builder
	for i := 0; i < len(field); i++ {
		if field[i] == '\\' && i+3 < len(field) {
			if value, err := parseOctal(field[i+1 : i+4]); err == nil {
				builder.WriteByte(value)
				i += 3
				continue
			}
		}
		builder.WriteByte(field[i])
	}
	return builder.String()
}

// parseOctal parses exactly three octal digits, the form /proc/mounts uses.
func parseOctal(text string) (byte, error) {
	if len(text) != 3 {
		return 0, errors.New("not three octal digits")
	}
	value := 0
	for i := 0; i < len(text); i++ {
		digit := text[i]
		if digit < '0' || digit > '7' {
			return 0, errors.New("not an octal digit")
		}
		value = value*8 + int(digit-'0')
	}
	return byte(value), nil
}
