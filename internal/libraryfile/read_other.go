//go:build !unix

package libraryfile

import (
	"os"
	"path/filepath"
	"strings"
)

func (g *RootGuard) openRelative(rel string) (*os.File, error) {
	path := g.Real()
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		path = filepath.Join(path, part)
		info, err := os.Lstat(path)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, os.ErrInvalid
		}
	}
	return os.Open(path)
}
