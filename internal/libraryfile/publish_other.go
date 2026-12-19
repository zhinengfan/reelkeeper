//go:build !unix

package libraryfile

import "os"

func openReadOnlyNoFollow(path string) (*os.File, error) { return os.Open(path) }
