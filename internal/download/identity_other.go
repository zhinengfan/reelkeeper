//go:build !unix

package download

import "os"

func deviceInode(os.FileInfo) (uint64, uint64, bool) { return 0, 0, false }
