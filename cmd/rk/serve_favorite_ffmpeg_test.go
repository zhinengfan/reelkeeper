//go:build ffmpeg && (darwin || linux)

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestFFmpegServeFavoriteFollow(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s is required for the ffmpeg test", tool)
		}
	}
	dir := t.TempDir()
	clip := func(size string) []byte {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		path := filepath.Join(dir, size+".mp4")
		// Two frames and a silent track span the 45-minute episode.
		cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-v", "error", "-filter_threads", "1",
			"-f", "lavfi", "-i", "color=s="+size+":r=1/1350",
			"-f", "lavfi", "-i", "anullsrc=r=8000:cl=mono",
			"-t", "2700", "-c:v", "mpeg4", "-c:a", "aac", "-threads", "1", path)
		if err := cmd.Run(); err != nil {
			t.Fatalf("ffmpeg could not generate %s MP4 (exit code %d)", size, cmd.ProcessState.ExitCode())
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("could not read %s MP4", size)
		}
		return body
	}
	uhd, hd := clip("3840x2160"), clip("1920x1080")
	t.Run("closed_panel", func(t *testing.T) { testServeFavoriteFollow(t, uhd, hd) })
	t.Run("bt_switch", func(t *testing.T) { testFavoriteBTSwitch(t, string(uhd), string(hd)) })
}
