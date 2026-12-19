//go:build integration

package mediaprobe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestVerifierIntegrationGeneratedVideoAndTruncatedSample uses only temporary
// files and the host ffmpeg/ffprobe tools. It is opt-in under the repository's
// integration build tag and skips when either tool is unavailable.
func TestVerifierIntegrationGeneratedVideoAndTruncatedSample(t *testing.T) {
	if testing.Short() {
		t.Skip("short test run excludes real ffmpeg integration")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skipf("ffmpeg is unavailable: %v", err)
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skipf("ffprobe is unavailable: %v", err)
	}

	dir := t.TempDir()
	sample := filepath.Join(dir, "tiny.mkv")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	generate := exec.CommandContext(ctx, ffmpeg,
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=160x120:rate=10",
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=44100",
		"-map", "0:v:0", "-map", "1:a:0",
		"-t", "1", "-c:v", "mpeg4", "-q:v", "5",
		"-c:a", "aac", "-b:a", "32k", "-shortest", sample)
	if output, err := generate.CombinedOutput(); err != nil {
		t.Fatalf("generate tiny video: %v\n%s", err, output)
	}

	verifier, err := New(Options{
		FFprobePath: ffprobe,
		FFmpegPath:  ffmpeg,
		Timeout:     30 * time.Second,
	})
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}
	result, err := verifier.Verify(context.Background(), sample)
	if err != nil {
		t.Fatalf("Verify valid sample returned error: %v", err)
	}
	if !result.Complete || result.DecodedFrames < 1 {
		t.Fatalf("valid sample was not completely verified: %+v", result)
	}
	if !strings.Contains(result.Container, "matroska") || result.Width != 160 || result.Height != 120 {
		t.Fatalf("container/dimensions = %q/%dx%d", result.Container, result.Width, result.Height)
	}
	if result.DurationMS <= 0 || result.DurationMS > 5000 {
		t.Fatalf("duration = %dms, want a positive duration below 5s", result.DurationMS)
	}
	if result.VideoStreams != 1 || result.AudioStreams != 1 {
		t.Fatalf("stream counts = video %d/audio %d", result.VideoStreams, result.AudioStreams)
	}
	data, err := os.ReadFile(sample)
	if err != nil {
		t.Fatalf("read generated sample: %v", err)
	}
	sum := sha256.Sum256(data)
	if result.Fingerprint.Kind != FingerprintLocalCopy || result.Fingerprint.Algorithm != "sha256" ||
		result.Fingerprint.Value != hex.EncodeToString(sum[:]) || result.Fingerprint.Bytes != int64(len(data)) {
		t.Fatalf("fingerprint = %+v, want sha256 %s over %d bytes",
			result.Fingerprint, hex.EncodeToString(sum[:]), len(data))
	}

	truncated := filepath.Join(dir, "truncated.mkv")
	cut := len(data) * 3 / 4
	if cut == 0 {
		t.Fatal("generated sample is empty")
	}
	if err := os.WriteFile(truncated, data[:cut], 0o600); err != nil {
		t.Fatalf("write truncated sample: %v", err)
	}
	badResult, err := verifier.Verify(context.Background(), truncated)
	if err == nil {
		t.Fatalf("Verify truncated sample returned Complete=%v", badResult.Complete)
	}
	assertClass(t, err, ClassTruncated)
	if badResult.Complete {
		t.Fatal("Complete = true for truncated sample")
	}
}
