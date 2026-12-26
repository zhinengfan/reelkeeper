//go:build !linux && !darwin && !dragonfly && !freebsd && !netbsd && !openbsd && !illumos

package pan

import (
	"os"
	"os/exec"
)

func lockOfficialProfile(*os.File) error  { return ErrOfficialUnsupported }
func officialProcessGroup(*exec.Cmd)      {}
func singleOfficialLink(os.FileInfo) bool { return false }
