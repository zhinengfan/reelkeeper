package mediaprobe

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// ErrToolNotFound reports that a command runner could not find the executable.
// ExecRunner wraps exec.LookPath's failure with it; fake runners return it to
// simulate a host without ffmpeg/ffprobe. Verify maps it to ClassToolMissing.
var ErrToolNotFound = errors.New("mediaprobe: command not found")

// CommandOutput is one completed command invocation.
//
// Path is the resolved executable, when the runner can report it. Version and
// command identity in the evidence come from this output plus the arguments
// the verifier supplied, so a result can be reproduced even after PATH changes.
type CommandOutput struct {
	Path   string
	Stdout []byte
	Stderr []byte
}

// CommandRunner runs one external command. The interface is the only way
// mediaprobe executes ffprobe/ffmpeg, which keeps unit tests independent of the
// host toolchain and lets the download executor inject a bounded runner.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) (CommandOutput, error)
}

// ExecRunner is the production runner. It resolves name through PATH and runs
// it with the supplied context; a canceled or expired context kills the child.
type ExecRunner struct{}

// Run implements CommandRunner.
func (ExecRunner) Run(ctx context.Context, name string, args ...string) (CommandOutput, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return CommandOutput{}, fmt.Errorf("%w: %s: %v", ErrToolNotFound, name, err)
	}
	command := exec.CommandContext(ctx, path, args...)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	runErr := command.Run()
	output := CommandOutput{Path: path, Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
	if runErr == nil {
		return output, nil
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail == "" {
			return output, fmt.Errorf("mediaprobe: %s: %w", name, exitErr)
		}
		return output, fmt.Errorf("mediaprobe: %s: %w: %s", name, exitErr, detail)
	}
	if errors.Is(runErr, exec.ErrNotFound) {
		return output, fmt.Errorf("%w: %s", ErrToolNotFound, name)
	}
	return output, fmt.Errorf("mediaprobe: run %s: %w", name, runErr)
}
