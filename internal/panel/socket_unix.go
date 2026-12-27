//go:build linux || darwin

package panel

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
)

type localListener struct {
	*net.UnixListener
	dir        *os.File
	bound      os.FileInfo
	groupAgent bool
	once       sync.Once
}

func (l *localListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.AcceptUnix()
		if err != nil {
			return nil, err
		}
		if l.groupAgent || sameUser(conn) {
			return conn, nil
		}
		conn.Close()
	}
}

func sameUser(conn *net.UnixConn) bool {
	raw, err := conn.SyscallConn()
	if err != nil {
		return false
	}
	var ok bool
	err = raw.Control(func(fd uintptr) {
		ok = peerIsOwner(int(fd))
	})
	return err == nil && ok
}

func (l *localListener) Close() error {
	var err error
	l.once.Do(func() {
		err = l.UnixListener.Close()
		path := l.Addr().String()
		if current, statErr := os.Lstat(path); statErr == nil && os.SameFile(current, l.bound) {
			err = errors.Join(err, os.Remove(path))
		}
		err = errors.Join(err, l.dir.Close())
	})
	return err
}

// Keep the directory locked for the lifetime of the listener. Only an existing,
// unconnected socket owned by this user can be left over from a crashed process.
func listenLocal(dataDir, name string) (net.Listener, error) {
	parent, err := os.Stat(dataDir)
	if err != nil || !parent.IsDir() {
		return nil, errors.New("the control socket needs a data directory")
	}
	rklog.WarnPermissions("configuration", parent.Mode())
	dir := filepath.Join(dataDir, name)
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, errors.New("cannot create the control socket directory")
	}
	fd, err := unix.Open(dir, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, errors.New("cannot open the control socket directory")
	}
	lock := os.NewFile(uintptr(fd), dir)
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || int(stat.Uid) != os.Geteuid() {
		lock.Close()
		return nil, errors.New("the control socket directory must belong to the service user")
	}
	groupAgent := name == agentDir && stat.Mode&0777 == 0750
	if !groupAgent {
		rklog.WarnPermissions("socket_directory", os.ModeDir|os.FileMode(stat.Mode&0777))
	}
	if unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB) != nil {
		lock.Close()
		return nil, errors.New("control socket directory already in use or locking unavailable")
	}
	path := socketPath(dataDir, name)
	if err := removeStaleSocket(path); err != nil {
		lock.Close()
		return nil, err
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		lock.Close()
		return nil, errors.New("cannot listen on the control socket. Check the directory and path length")
	}
	ln.SetUnlinkOnClose(false)
	info, err := os.Lstat(path)
	listener := &localListener{UnixListener: ln, dir: lock, bound: info, groupAgent: groupAgent}
	// An operator may pre-create only the agent directory with a dedicated group.
	mode := os.FileMode(0600)
	if err == nil && groupAgent {
		mode = 0660
		err = os.Chown(path, -1, int(stat.Gid))
	}
	if err != nil || os.Chmod(path, mode) != nil {
		listener.Close()
		return nil, errors.New("cannot protect the control socket")
	}
	return listener, nil
}

func removeStaleSocket(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	occupied := errors.New("control socket path already in use")
	if err != nil || info.Mode()&os.ModeSocket == 0 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return occupied
	}
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err == nil {
		conn.Close()
		return occupied
	}
	current, statErr := os.Lstat(path)
	if !errors.Is(err, syscall.ECONNREFUSED) || statErr != nil || !os.SameFile(current, info) || os.Remove(path) != nil {
		return occupied
	}
	return nil
}
