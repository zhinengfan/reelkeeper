package mediaprobe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func assertClass(t *testing.T, err error, want ErrorClass) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want class %q", want)
	}
	var probeErr *Error
	if !errors.As(err, &probeErr) {
		t.Fatalf("error = %T %v, want *mediaprobe.Error", err, err)
	}
	if probeErr.Class != want || ClassOf(err) != want {
		t.Fatalf("class = %q (ClassOf %q), want %q: %v", probeErr.Class, ClassOf(err), want, err)
	}
}

func workingRunner() *fakeRunner {
	return &fakeRunner{
		ffprobeVersion: "ffprobe version test",
		ffmpegVersion:  "ffmpeg version test",
		probeStdout:    validProbeJSON(),
		decodeStdout:   []byte("frame=1\nprogress=end\n"),
	}
}

func TestVerifyCompleteEvidence(t *testing.T) {
	candidate := []byte("candidate bytes measured by the fake tools")
	path := writeTempFile(t, "episode.mkv", candidate)
	sum := sha256.Sum256(candidate)
	expected := hex.EncodeToString(sum[:])
	runner := workingRunner()

	verifier, err := New(Options{
		Runner:         runner,
		ExpectedSHA256: "sha256:" + expected,
	})
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}
	result, err := verifier.Verify(context.Background(), path)
	if err != nil {
		t.Fatalf("Verify returned error: %v", err)
	}
	if !result.Complete {
		t.Fatal("Complete = false after probe, decode and hash succeeded")
	}
	if result.Input.Path != path || result.Input.Bytes != int64(len(candidate)) {
		t.Fatalf("input = %+v, want path %q and %d bytes", result.Input, path, len(candidate))
	}
	if !strings.HasPrefix(result.Input.Mode, "-") {
		t.Fatalf("input mode = %q, want a regular file", result.Input.Mode)
	}
	if result.Container != "matroska,webm" || result.DurationMS != 1440239 {
		t.Fatalf("container/duration = %q/%dms", result.Container, result.DurationMS)
	}
	if result.Width != 1920 || result.Height != 1080 {
		t.Fatalf("dimensions = %dx%d, want 1920x1080", result.Width, result.Height)
	}
	if result.VideoStreams != 1 || result.AudioStreams != 1 {
		t.Fatalf("stream counts = video %d/audio %d", result.VideoStreams, result.AudioStreams)
	}
	if result.DecodedFrames != 1 {
		t.Fatalf("DecodedFrames = %d, want 1", result.DecodedFrames)
	}
	if result.Fingerprint.Kind != FingerprintLocalCopy || result.Fingerprint.Algorithm != "sha256" ||
		result.Fingerprint.Value != expected || result.Fingerprint.Bytes != int64(len(candidate)) {
		t.Fatalf("fingerprint = %+v, want local-copy sha256 %s over %d bytes",
			result.Fingerprint, expected, len(candidate))
	}
	if result.Probe.Name != "ffprobe" || result.Probe.Path != "/usr/bin/ffprobe" ||
		result.Probe.Version != "ffprobe version test" || !strings.Contains(result.Probe.Command, "-print_format json") {
		t.Fatalf("probe identity = %+v", result.Probe)
	}
	if result.Decoder.Name != "ffmpeg" || result.Decoder.Path != "/usr/bin/ffmpeg" ||
		result.Decoder.Version != "ffmpeg version test" || !strings.Contains(result.Decoder.Command, "-frames:v 1") ||
		!strings.Contains(result.Decoder.Command, "-map 0:0") {
		t.Fatalf("decoder identity = %+v", result.Decoder)
	}
	if len(runner.calls) != 4 {
		t.Fatalf("runner calls = %q, want version/version/probe/decode", runner.calls)
	}
	if !strings.HasSuffix(runner.calls[0], " -version") || !strings.HasSuffix(runner.calls[1], " -version") ||
		!strings.HasPrefix(runner.calls[2], "ffprobe -v error") || !strings.HasPrefix(runner.calls[3], "ffmpeg ") {
		t.Fatalf("unexpected command order: %q", runner.calls)
	}

	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal evidence: %v", err)
	}
	if !strings.Contains(string(encoded), `"kind":"local_copy"`) || !strings.Contains(string(encoded), `"complete":true`) {
		t.Fatalf("evidence JSON does not retain its labels: %s", encoded)
	}
	if strings.Contains(string(encoded), "infohash") {
		t.Fatalf("evidence JSON incorrectly labels the local digest as an infohash: %s", encoded)
	}
}

func TestVerifyDurationMilliseconds(t *testing.T) {
	path := writeTempFile(t, "episode.mkv", []byte("candidate"))
	for _, tc := range []struct {
		seconds string
		millis  int64
	}{
		{"1024.003000", 1024003},
		{"1024.003999", 1024003},
		{"0.000500", 0},
	} {
		t.Run(tc.seconds, func(t *testing.T) {
			runner := workingRunner()
			runner.probeStdout = []byte(strings.ReplaceAll(string(validProbeJSON()), "1440.239", tc.seconds))
			v, err := New(Options{Runner: runner})
			if err != nil {
				t.Fatal(err)
			}
			result, err := v.Verify(context.Background(), path)
			if tc.millis == 0 {
				if result.Complete || ClassOf(err) != ClassInvalidDuration {
					t.Fatalf("Complete=%t duration_ms=%d error=%v, want invalid_duration", result.Complete, result.DurationMS, err)
				}
			} else if err != nil || !result.Complete || result.DurationMS != tc.millis {
				t.Fatalf("Complete=%t duration_ms=%d error=%v, want %dms", result.Complete, result.DurationMS, err, tc.millis)
			}
		})
	}
}

func TestVerifyPreservesIncompleteProbeEvidence(t *testing.T) {
	runner := workingRunner()
	runner.probeStdout = []byte(`{"format":{"format_name":"matroska"},"streams":[{"index":0,"codec_type":"video","width":640,"height":480}]}`)
	v, err := New(Options{Runner: runner})
	if err != nil {
		t.Fatal(err)
	}
	result, err := v.Verify(context.Background(), writeTempFile(t, "silent.mkv", []byte("candidate")))
	assertClass(t, err, ClassNoAudioStream)
	if result.Complete || result.Container != "matroska" || result.VideoStreams != 1 || result.Width != 640 || result.Height != 480 {
		t.Fatalf("Complete=%t container=%q video_streams=%d dimensions=%dx%d, want incomplete matroska with one 640x480 video", result.Complete, result.Container, result.VideoStreams, result.Width, result.Height)
	}
}

func TestVerifyFailuresRemainIncomplete(t *testing.T) {
	cases := []struct {
		name      string
		mutate    func(*fakeRunner)
		wantClass ErrorClass
		wantStage string
		wantFrame int
	}{
		{
			name: "missing ffprobe",
			mutate: func(r *fakeRunner) {
				r.ffprobeVersion = ""
			},
			wantClass: ClassToolMissing,
			wantStage: stageTool,
		},
		{
			name: "missing ffmpeg",
			mutate: func(r *fakeRunner) {
				r.ffmpegVersion = ""
			},
			wantClass: ClassToolMissing,
			wantStage: stageTool,
		},
		{
			name: "malformed probe JSON",
			mutate: func(r *fakeRunner) {
				r.probeStdout = []byte(`{"streams":[`)
			},
			wantClass: ClassProbeMalformed,
			wantStage: stageProbe,
		},
		{
			name: "audio only",
			mutate: func(r *fakeRunner) {
				r.probeStdout = []byte(`{"streams":[{"index":0,"codec_type":"audio","codec_name":"aac"}],"format":{"format_name":"matroska,webm","duration":"60"}}`)
			},
			wantClass: ClassNoVideoStream,
			wantStage: stageProbe,
		},
		{
			name: "video only",
			mutate: func(r *fakeRunner) {
				r.probeStdout = []byte(`{"streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":1280,"height":720}],"format":{"format_name":"matroska,webm","duration":"60"}}`)
			},
			wantClass: ClassNoAudioStream,
			wantStage: stageProbe,
		},
		{
			name: "invalid duration",
			mutate: func(r *fakeRunner) {
				r.probeStdout = []byte(`{"streams":[{"index":0,"codec_type":"video","width":1280,"height":720},{"index":1,"codec_type":"audio"}],"format":{"format_name":"matroska,webm","duration":"0"}}`)
			},
			wantClass: ClassInvalidDuration,
			wantStage: stageProbe,
		},
		{
			name: "invalid dimensions",
			mutate: func(r *fakeRunner) {
				r.probeStdout = []byte(`{"streams":[{"index":0,"codec_type":"video","width":0,"height":720},{"index":1,"codec_type":"audio"}],"format":{"format_name":"matroska,webm","duration":"60"}}`)
			},
			wantClass: ClassInvalidDimensions,
			wantStage: stageProbe,
		},
		{
			name: "probe command failure",
			mutate: func(r *fakeRunner) {
				r.probeErr = errors.New("ffprobe exited 1")
				r.probeStderr = []byte("invalid data")
			},
			wantClass: ClassProbeFailed,
			wantStage: stageProbe,
		},
		{
			name: "probe truncation signature",
			mutate: func(r *fakeRunner) {
				r.probeErr = errors.New("ffprobe exited 1")
				r.probeStderr = []byte("partial file")
			},
			wantClass: ClassTruncated,
			wantStage: stageProbe,
		},
		{
			name: "decoder failure",
			mutate: func(r *fakeRunner) {
				r.decodeErr = errors.New("ffmpeg exited 1")
				r.decodeStderr = []byte("invalid frame data")
			},
			wantClass: ClassDecodeFailed,
			wantStage: stageDecode,
			wantFrame: 1,
		},
		{
			name: "decoder truncation signature",
			mutate: func(r *fakeRunner) {
				r.decodeErr = errors.New("ffmpeg exited 1")
				r.decodeStderr = []byte("unexpected end of file")
			},
			wantClass: ClassTruncated,
			wantStage: stageDecode,
			wantFrame: 1,
		},
		{
			name: "decoder produced no frame",
			mutate: func(r *fakeRunner) {
				r.decodeStdout = []byte("frame=0\nprogress=end\n")
			},
			wantClass: ClassDecodeFailed,
			wantStage: stageDecode,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTempFile(t, "episode.mkv", []byte("candidate bytes"))
			runner := workingRunner()
			tc.mutate(runner)
			verifier, err := New(Options{Runner: runner})
			if err != nil {
				t.Fatalf("New returned error: %v", err)
			}
			result, err := verifier.Verify(context.Background(), path)
			assertClass(t, err, tc.wantClass)
			if result.Complete {
				t.Fatal("Complete = true for a rejected candidate")
			}
			if result.Fingerprint.Value != "" {
				t.Fatalf("fingerprint = %q, want no successful hash after an earlier failure", result.Fingerprint.Value)
			}
			if result.DecodedFrames != tc.wantFrame {
				t.Fatalf("DecodedFrames = %d, want %d", result.DecodedFrames, tc.wantFrame)
			}
			var probeErr *Error
			if !errors.As(err, &probeErr) || probeErr.Stage != tc.wantStage {
				t.Fatalf("error stage = %+v, want %q", probeErr, tc.wantStage)
			}
		})
	}
}

func TestVerifyRejectsInvalidInputsBeforeRunningTools(t *testing.T) {
	runner := workingRunner()
	verifier, err := New(Options{Runner: runner})
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}
	check := func(t *testing.T, path string, want ErrorClass) {
		t.Helper()
		result, err := verifier.Verify(context.Background(), path)
		assertClass(t, err, want)
		if result.Complete {
			t.Fatal("Complete = true for invalid input")
		}
		if len(runner.calls) != 0 {
			t.Fatalf("runner calls = %q, want none for invalid input", runner.calls)
		}
	}

	t.Run("empty path", func(t *testing.T) {
		check(t, "", ClassInvalidInput)
	})
	t.Run("missing file", func(t *testing.T) {
		check(t, filepath.Join(t.TempDir(), "missing.mkv"), ClassInputMissing)
	})
	t.Run("directory", func(t *testing.T) {
		check(t, t.TempDir(), ClassInputNotRegular)
	})
	t.Run("symlink", func(t *testing.T) {
		dir := t.TempDir()
		target := writeTempFile(t, "target.mkv", []byte("target"))
		link := filepath.Join(dir, "episode.mkv")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlinks are unavailable: %v", err)
		}
		check(t, link, ClassInputSymlink)
	})
	t.Run("zero bytes", func(t *testing.T) {
		check(t, writeTempFile(t, "empty.mkv", nil), ClassInputEmpty)
	})
}

func TestVerifyPreservesWhitespaceFilenameIdentity(t *testing.T) {
	cases := []struct {
		name   string
		suffix string
	}{
		{name: "trailing space", suffix: " "},
		{name: "trailing tab", suffix: "\t"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			clean := filepath.Join(dir, "episode.mkv")
			requested := filepath.Join(dir, "episode.mkv"+tc.suffix)
			cleanBytes := []byte("clean candidate")
			requestedBytes := []byte("requested whitespace candidate")
			if err := os.WriteFile(clean, cleanBytes, 0o600); err != nil {
				t.Fatalf("write clean sibling: %v", err)
			}
			if err := os.WriteFile(requested, requestedBytes, 0o600); err != nil {
				t.Fatalf("write whitespace-suffixed candidate: %v", err)
			}
			wantPath, err := filepath.Abs(requested)
			if err != nil {
				t.Fatalf("make requested path absolute: %v", err)
			}
			runner := workingRunner()
			verifier, err := New(Options{Runner: runner})
			if err != nil {
				t.Fatalf("New returned error: %v", err)
			}
			result, err := verifier.Verify(context.Background(), requested)
			if err != nil {
				t.Fatalf("Verify returned error: %v", err)
			}
			if !result.Complete {
				t.Fatal("Complete = false for the requested whitespace-suffixed file")
			}
			if result.Input.Path != wantPath {
				t.Fatalf("Input.Path = %q, want exact absolute path %q", result.Input.Path, wantPath)
			}
			sum := sha256.Sum256(requestedBytes)
			cleanSum := sha256.Sum256(cleanBytes)
			wantHash := hex.EncodeToString(sum[:])
			if result.Fingerprint.Kind != FingerprintLocalCopy || result.Fingerprint.Algorithm != "sha256" ||
				result.Fingerprint.Value != wantHash || result.Fingerprint.Bytes != int64(len(requestedBytes)) {
				t.Fatalf("fingerprint = %+v, want requested-file sha256 %s over %d bytes",
					result.Fingerprint, wantHash, len(requestedBytes))
			}
			if result.Fingerprint.Value == hex.EncodeToString(cleanSum[:]) {
				t.Fatal("fingerprint belongs to the trimmed sibling, not the requested file")
			}
			if len(runner.calls) != 4 {
				t.Fatalf("runner calls = %q, want version/version/probe/decode", runner.calls)
			}
			for _, call := range runner.calls[2:] {
				if !strings.Contains(call, requested) {
					t.Fatalf("command %q does not contain exact requested path %q", call, requested)
				}
			}
		})
	}
}

func TestVerifyWhitespaceSuffixedOnlyFileSucceeds(t *testing.T) {
	for _, suffix := range []string{" ", "\t"} {
		t.Run("suffix_"+hex.EncodeToString([]byte(suffix)), func(t *testing.T) {
			requested := filepath.Join(t.TempDir(), "episode.mkv"+suffix)
			content := []byte("only the whitespace-suffixed candidate exists")
			if err := os.WriteFile(requested, content, 0o600); err != nil {
				t.Fatalf("write whitespace-suffixed candidate: %v", err)
			}
			verifier, err := New(Options{Runner: workingRunner()})
			if err != nil {
				t.Fatalf("New returned error: %v", err)
			}
			result, err := verifier.Verify(context.Background(), requested)
			if err != nil {
				t.Fatalf("Verify returned error: %v", err)
			}
			sum := sha256.Sum256(content)
			if !result.Complete || result.Input.Path != requested || result.Fingerprint.Value != hex.EncodeToString(sum[:]) ||
				result.Fingerprint.Bytes != int64(len(content)) {
				t.Fatalf("result = %+v, want complete evidence for exact path %q and its fingerprint", result, requested)
			}
		})
	}
}

func TestVerifyMissingWhitespaceSuffixedFileDoesNotUseTrimmedSibling(t *testing.T) {
	for _, suffix := range []string{" ", "\t"} {
		t.Run("suffix_"+hex.EncodeToString([]byte(suffix)), func(t *testing.T) {
			dir := t.TempDir()
			clean := filepath.Join(dir, "episode.mkv")
			requested := filepath.Join(dir, "episode.mkv"+suffix)
			if err := os.WriteFile(clean, []byte("trimmed sibling must not be verified"), 0o600); err != nil {
				t.Fatalf("write clean sibling: %v", err)
			}
			runner := workingRunner()
			verifier, err := New(Options{Runner: runner})
			if err != nil {
				t.Fatalf("New returned error: %v", err)
			}
			result, err := verifier.Verify(context.Background(), requested)
			assertClass(t, err, ClassInputMissing)
			if result.Complete || result.Input.Path != requested {
				t.Fatalf("result = %+v, want Complete=false and exact missing path %q", result, requested)
			}
			if result.Fingerprint.Value != "" {
				t.Fatalf("fingerprint = %q, want no hash of the trimmed sibling", result.Fingerprint.Value)
			}
			if len(runner.calls) != 0 {
				t.Fatalf("runner calls = %q, want none for a missing requested path", runner.calls)
			}
		})
	}
}

func TestVerifyRejectsTruncatedContainerBeforeProbe(t *testing.T) {
	// EBML header followed by a Segment declaring 126 bytes with only 8 present.
	content := []byte{0x1A, 0x45, 0xDF, 0xA3, 0x81, 0x01, 0x18, 0x53, 0x80, 0x67, 0xFE,
		0, 0, 0, 0, 0, 0, 0, 0}
	path := writeTempFile(t, "truncated.mkv", content)
	runner := workingRunner()
	verifier, err := New(Options{Runner: runner})
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}
	result, err := verifier.Verify(context.Background(), path)
	assertClass(t, err, ClassTruncated)
	if result.Complete {
		t.Fatal("Complete = true for a truncated container")
	}
	if len(runner.calls) != 2 || !strings.HasSuffix(runner.calls[0], " -version") ||
		!strings.HasSuffix(runner.calls[1], " -version") {
		t.Fatalf("runner calls = %q, want only tool identity checks", runner.calls)
	}
}

func TestVerifyHashMismatchRemainsIncomplete(t *testing.T) {
	candidate := []byte("the exact local candidate")
	path := writeTempFile(t, "episode.mkv", candidate)
	runner := workingRunner()
	verifier, err := New(Options{Runner: runner, ExpectedSHA256: strings.Repeat("0", 64)})
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}
	result, err := verifier.Verify(context.Background(), path)
	assertClass(t, err, ClassHashMismatch)
	if result.Complete {
		t.Fatal("Complete = true after a hash mismatch")
	}
	sum := sha256.Sum256(candidate)
	if result.Fingerprint.Value != hex.EncodeToString(sum[:]) || result.Fingerprint.Bytes != int64(len(candidate)) {
		t.Fatalf("fingerprint = %+v, want the measured local-copy digest", result.Fingerprint)
	}
}

func TestVerifyHashFailureRemainsIncomplete(t *testing.T) {
	original := hashFile
	t.Cleanup(func() { hashFile = original })
	hashFile = func(context.Context, string) (string, int64, error) {
		return "", 7, errors.New("injected read failure")
	}

	path := writeTempFile(t, "episode.mkv", []byte("candidate bytes"))
	verifier, err := New(Options{Runner: workingRunner()})
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}
	result, err := verifier.Verify(context.Background(), path)
	assertClass(t, err, ClassHashFailed)
	if result.Complete {
		t.Fatal("Complete = true after a hash failure")
	}
	if result.Fingerprint.Value != "" || result.Fingerprint.Bytes != 7 {
		t.Fatalf("fingerprint = %+v, want partial hash evidence only", result.Fingerprint)
	}
}

func TestVerifyRejectsCandidateChangedDuringHash(t *testing.T) {
	candidate := []byte("candidate before hashing")
	path := writeTempFile(t, "episode.mkv", candidate)
	original := hashFile
	t.Cleanup(func() { hashFile = original })
	hashFile = func(ctx context.Context, path string) (string, int64, error) {
		digest, bytes, err := hashFileSHA256(ctx, path)
		if err != nil {
			return "", 0, err
		}
		if err := os.WriteFile(path, append(append([]byte(nil), candidate...), 'x'), 0o600); err != nil {
			return "", 0, err
		}
		return digest, bytes, nil
	}

	verifier, err := New(Options{Runner: workingRunner()})
	if err != nil {
		t.Fatalf("New returned error: %v", err)
	}
	result, err := verifier.Verify(context.Background(), path)
	assertClass(t, err, ClassHashMismatch)
	if result.Complete {
		t.Fatal("Complete = true when the candidate changed during verification")
	}
}

func TestNewRejectsInvalidExpectedSHA256(t *testing.T) {
	for _, value := range []string{"abc", strings.Repeat("g", 64)} {
		if _, err := New(Options{ExpectedSHA256: value}); err == nil {
			t.Fatalf("New(ExpectedSHA256 %q) returned nil error", value)
		}
	}
}

func TestVerifyNilVerifier(t *testing.T) {
	var verifier *Verifier
	result, err := verifier.Verify(context.Background(), "episode.mkv")
	assertClass(t, err, ClassInvalidInput)
	if result.Complete {
		t.Fatal("Complete = true for a nil verifier")
	}
}
