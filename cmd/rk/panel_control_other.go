//go:build !linux && !darwin

package main

import "os"

func panelTerminal(*os.File) bool { return false }
