//go:build unix

package libraryfile

import (
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func (g *RootGuard) openRelative(rel string) (*os.File, error) {
	const flags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
	fd, err := unix.Open(g.Real(), flags|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	dir := os.NewFile(uintptr(fd), g.Real())
	info, err := dir.Stat()
	if err != nil || !os.SameFile(g.realInfo, info) {
		dir.Close()
		return nil, ErrRootChanged
	}
	for {
		name, rest, more := strings.Cut(rel, "/")
		mode := flags
		if more {
			mode |= unix.O_DIRECTORY
		}
		next, err := unix.Openat(int(dir.Fd()), name, mode, 0)
		dir.Close()
		if err != nil {
			return nil, err
		}
		dir = os.NewFile(uintptr(next), name)
		if !more {
			return dir, nil
		}
		rel = rest
	}
}
