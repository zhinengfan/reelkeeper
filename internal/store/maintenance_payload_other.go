//go:build !unix

package store

import "os"

func PrivatePayloadFile(os.FileInfo) bool { return false }
