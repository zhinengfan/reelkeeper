package main

import (
	"os"

	"golang.org/x/sys/unix"
)

func panelTerminal(out *os.File) bool {
	_, err := unix.IoctlGetTermios(int(out.Fd()), unix.TIOCGETA)
	return err == nil
}
