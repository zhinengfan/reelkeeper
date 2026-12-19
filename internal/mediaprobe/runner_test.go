package mediaprobe

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"
)

// fakeRunner routes calls by tool name and by whether the invocation is a
// `-version` identity check. It lets every unit test script the exact
// ffprobe/ffmpeg behaviour it needs without touching the host toolchain.
type fakeRunner struct {
	ffprobeVersion string
	ffmpegVersion  string

	probeStdout  []byte
	probeStderr  []byte
	probeErr     error
	decodeStdout []byte
	decodeStderr []byte
	decodeErr    error

	// calls records every invocation as "name arg1 arg2" for ordering
	// assertions.
	calls []string
}

func (f *fakeRunner) Run(ctx context.Context, name string, args ...string) (CommandOutput, error) {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	if len(args) > 0 && args[0] == "-version" {
		version := ""
		switch name {
		case "ffprobe":
			version = f.ffprobeVersion
		case "ffmpeg":
			version = f.ffmpegVersion
		default:
			return CommandOutput{}, fmt.Errorf("%w: %s: not found", ErrToolNotFound, name)
		}
		if version == "" {
			return CommandOutput{}, fmt.Errorf("%w: %s: not found", ErrToolNotFound, name)
		}
		return CommandOutput{Path: "/usr/bin/" + name, Stdout: []byte(version + "\n")}, nil
	}
	switch name {
	case "ffprobe":
		return CommandOutput{Path: "/usr/bin/ffprobe", Stdout: f.probeStdout, Stderr: f.probeStderr}, f.probeErr
	case "ffmpeg":
		return CommandOutput{Path: "/usr/bin/ffmpeg", Stdout: f.decodeStdout, Stderr: f.decodeStderr}, f.decodeErr
	default:
		return CommandOutput{}, fmt.Errorf("%w: %s: not found", ErrToolNotFound, name)
	}
}

func TestExecRunnerResolvesAndCapturesOutput(t *testing.T) {
	if _, err := exec.LookPath("echo"); err != nil {
		t.Skip("echo is unavailable on this host")
	}
	output, err := (ExecRunner{}).Run(context.Background(), "echo", "mediaprobe-ok")
	if err != nil {
		t.Fatalf("Run(echo) returned error: %v", err)
	}
	if !strings.Contains(string(output.Stdout), "mediaprobe-ok") {
		t.Fatalf("stdout = %q, want it to contain %q", output.Stdout, "mediaprobe-ok")
	}
	if output.Path == "" {
		t.Fatal("resolved Path is empty")
	}
}

func TestExecRunnerReportsFailingExitStatus(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is unavailable on this host")
	}
	_, err := (ExecRunner{}).Run(context.Background(), "sh", "-c", "echo boom >&2; exit 3")
	if err == nil {
		t.Fatal("Run(sh -c 'exit 3') returned nil error")
	}
	if !strings.Contains(err.Error(), "3") || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error %q should carry the exit status and stderr", err)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
		t.Fatalf("error %q does not wrap the command's exit status 3", err)
	}
}

func TestExecRunnerMissingToolMapsToErrToolNotFound(t *testing.T) {
	_, err := (ExecRunner{}).Run(context.Background(), "mediaprobe-definitely-missing-tool")
	if !errors.Is(err, ErrToolNotFound) {
		t.Fatalf("error = %v, want ErrToolNotFound", err)
	}
}

func TestExecRunnerCanceledContextStopsCommand(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is unavailable on this host")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := (ExecRunner{}).Run(ctx, "sh", "-c", "sleep 5")
	if err == nil {
		t.Fatal("Run with canceled context returned nil error")
	}
}
