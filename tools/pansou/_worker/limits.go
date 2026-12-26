//go:build linux || darwin

package main

import (
	"runtime"

	"golang.org/x/sys/unix"
)

func limits() error {
	bounds := map[int]uint64{
		unix.RLIMIT_CORE:   0,
		unix.RLIMIT_FSIZE:  0,
		unix.RLIMIT_NOFILE: 96,
		unix.RLIMIT_CPU:    10,
	}
	if runtime.GOOS == "linux" {
		bounds[unix.RLIMIT_DATA] = 192 << 20
	}
	for resource, bound := range bounds {
		var limit unix.Rlimit
		if err := unix.Getrlimit(resource, &limit); err != nil {
			return err
		}
		if limit.Cur < bound {
			bound = limit.Cur
		}
		if err := unix.Setrlimit(resource, &unix.Rlimit{Cur: bound, Max: bound}); err != nil {
			return err
		}
	}
	return nil
}
