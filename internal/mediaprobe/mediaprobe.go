// Package mediaprobe verifies that a local media candidate is a real, decodable video file before it
// is published into the library. Deliberately low-level: it answers measurement questions — container,
// duration, dimensions, stream presence, first-frame decodability, local-copy digest — and nothing
// else; quality thresholds belong to the download/verifier policy layer, and keeping them out prevents
// a second policy source growing here. Production verification is fail-closed: ffprobe must exist and
// produce parseable facts, ffmpeg must exist and decode the first video frame (header-only probing is
// never enough), and the exact local file must be hashed successfully. A Verification is Complete only
// when all three stages succeeded; anything else leaves Complete false and returns an *Error with a
// stable ErrorClass. The SHA-256 is the local-copy fingerprint of the bytes rk is about to publish —
// it is not, and must never be presented as, the upstream torrent infohash.
package mediaprobe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// DefaultTimeout bounds one external command when Options.Timeout is zero.
// Probing and first-frame decoding are small reads; a hung filesystem or
// decoder must not pin a download worker forever.
const DefaultTimeout = 60 * time.Second

// FingerprintLocalCopy is the only fingerprint kind this package produces. The
// explicit label keeps a local SHA-256 from being mistaken for an upstream
// infohash in evidence, logs or database rows.
const FingerprintLocalCopy = "local_copy"

// Options configures a Verifier. The zero value is usable: ffprobe/ffmpeg are
// resolved from PATH, ExecRunner is used, and the default timeout applies.
type Options struct {
	// FFprobePath is the ffprobe executable name or path. Empty means
	// "ffprobe".
	FFprobePath string
	// FFmpegPath is the ffmpeg executable name or path. Empty means "ffmpeg".
	FFmpegPath string
	// Runner executes the tools. Nil means ExecRunner. Tests inject a fake
	// runner so they never depend on the host toolchain.
	Runner CommandRunner
	// Timeout bounds one command. Zero means DefaultTimeout.
	Timeout time.Duration
	// ExpectedSHA256, when set, is compared with the local-copy digest. A
	// mismatch is ClassHashMismatch. It is optional: the digest is always
	// computed and recorded.
	ExpectedSHA256 string
}

// Input identifies the exact local candidate that was inspected.
type Input struct {
	// Path is the absolute, cleaned path that was verified.
	Path string `json:"path"`
	// Device/Inode identify the file where the platform exposes them. They
	// detect a replacement during verification; zero/omitted means the
	// platform cannot report them.
	Device uint64 `json:"device,omitempty"`
	Inode  uint64 `json:"inode,omitempty"`
	Bytes  int64  `json:"bytes"`
	Mode   string `json:"mode"`
	// ModifiedUnix is the file mtime in Unix seconds. The nanosecond value is
	// kept unexported for change detection.
	ModifiedUnix int64 `json:"modified_unix"`

	modifiedUnixNano int64
}

// Fingerprint is the SHA-256 of the exact local candidate. Kind is always
// "local_copy": this digest is evidence about the bytes on this disk, not about
// the upstream torrent.
type Fingerprint struct {
	Kind      string `json:"kind"`
	Algorithm string `json:"algorithm"`
	Value     string `json:"value"`
	Bytes     int64  `json:"bytes"`
}

// Tool is the command identity used for one stage. Name/Path/Version come from
// the tool itself; Command is the exact invocation, so a result can be
// reproduced after an upgrade changes behaviour.
type Tool struct {
	Name    string `json:"name"`
	Path    string `json:"path,omitempty"`
	Version string `json:"version,omitempty"`
	Command string `json:"command,omitempty"`
}

// Verification is the evidence document produced by Verify.
//
// Complete is true only after ffprobe, first-frame decode and hashing all
// succeeded. Every other field is best-effort evidence gathered before the
// failing stage, so a caller can record why a candidate was rejected without
// losing the measurements that were already taken.
type Verification struct {
	Input       Input       `json:"input"`
	Fingerprint Fingerprint `json:"fingerprint"`

	Container string `json:"container,omitempty"`
	// DurationMS is the measured duration in whole milliseconds, positive on success.
	DurationMS int64 `json:"duration_ms,omitempty"`
	Width      int   `json:"width,omitempty"`
	Height     int   `json:"height,omitempty"`
	// VideoStreams/AudioStreams count real streams. Attached pictures (cover
	// art) are not video streams.
	VideoStreams int    `json:"video_streams"`
	AudioStreams int    `json:"audio_streams"`
	VideoCodec   string `json:"video_codec,omitempty"`
	AudioCodec   string `json:"audio_codec,omitempty"`

	Probe   Tool `json:"probe"`
	Decoder Tool `json:"decoder"`

	// DecodedFrames is the frame count ffmpeg reported for the first-frame
	// decode. It must be at least 1 for Complete.
	DecodedFrames int `json:"decoded_frames"`

	Complete bool `json:"complete"`
}

// Verifier runs the fixed probe → decode → hash sequence. It holds no
// per-call state and is safe for concurrent use.
type Verifier struct {
	ffprobePath    string
	ffmpegPath     string
	runner         CommandRunner
	timeout        time.Duration
	expectedSHA256 string
}

// New validates options and applies defaults.
func New(opts Options) (*Verifier, error) {
	expected := normalizeSHA256(opts.ExpectedSHA256)
	if opts.ExpectedSHA256 != "" && !isSHA256Hex(expected) {
		return nil, fmt.Errorf("mediaprobe: ExpectedSHA256 %q is not a 64-character hex digest", opts.ExpectedSHA256)
	}
	ffprobe := strings.TrimSpace(opts.FFprobePath)
	if ffprobe == "" {
		ffprobe = "ffprobe"
	}
	ffmpeg := strings.TrimSpace(opts.FFmpegPath)
	if ffmpeg == "" {
		ffmpeg = "ffmpeg"
	}
	runner := opts.Runner
	if runner == nil {
		runner = ExecRunner{}
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Verifier{
		ffprobePath:    ffprobe,
		ffmpegPath:     ffmpeg,
		runner:         runner,
		timeout:        timeout,
		expectedSHA256: expected,
	}, nil
}

// CheckTools checks both executables before a caller stages an unlabelled file.
func (v *Verifier) CheckTools(ctx context.Context) error {
	if _, err := v.resolveTool(ctx, v.ffprobePath, ""); err != nil {
		return err
	}
	_, err := v.resolveTool(ctx, v.ffmpegPath, "")
	return err
}

// Verify inspects one local candidate.
//
// On success it returns a Complete Verification and nil error. On failure it
// returns the evidence gathered so far, Complete=false, and an *Error whose
// Class identifies the rejection reason. A nil context is treated as
// context.Background.
func (v *Verifier) Verify(ctx context.Context, path string) (Verification, error) {
	if v == nil {
		return Verification{}, newError(ClassInvalidInput, stageInput, path, "nil verifier", nil)
	}
	result := Verification{
		Fingerprint: Fingerprint{Kind: FingerprintLocalCopy, Algorithm: "sha256"},
	}

	input, inputErr := inspectInput(path)
	result.Input = input
	if inputErr != nil {
		return result, inputErr
	}

	// Resolve both tools before touching the file. A host without ffmpeg must
	// fail before a candidate is judged, otherwise a probe-only pass could look
	// like progress while production publication remains impossible.
	probeTool, err := v.resolveTool(ctx, v.ffprobePath, input.Path)
	result.Probe = probeTool
	if err != nil {
		return result, err
	}
	decodeTool, err := v.resolveTool(ctx, v.ffmpegPath, input.Path)
	result.Decoder = decodeTool
	if err != nil {
		return result, err
	}

	// A container that declares more bytes than the file holds is truncated
	// even when its header still probes cleanly. This check is local and
	// container-specific; formats it does not understand fall through to the
	// probe/decode failure signatures below.
	if err := checkContainerExtent(input.Path, input.Bytes); err != nil {
		return result, err
	}

	probe, probeTool, err := v.probe(ctx, input.Path, probeTool)
	result.Probe = probeTool
	result.Container = probe.Container
	result.DurationMS = probe.Duration.Milliseconds()
	result.Width = probe.Width
	result.Height = probe.Height
	result.VideoStreams = probe.VideoStreams
	result.AudioStreams = probe.AudioStreams
	result.VideoCodec = probe.VideoCodec
	result.AudioCodec = probe.AudioCodec
	if err != nil {
		return result, err
	}

	decodeTool, frames, err := v.decodeFirstFrame(ctx, input.Path, probe.VideoIndex, decodeTool)
	result.Decoder = decodeTool
	result.DecodedFrames = frames
	if err != nil {
		return result, err
	}

	digest, hashed, err := v.hash(ctx, input.Path)
	result.Fingerprint.Value = digest
	result.Fingerprint.Bytes = hashed
	if err != nil {
		return result, err
	}

	// The digest must describe the exact file that was probed and decoded. A
	// file replaced or rewritten during verification would otherwise pair one
	// file's measurements with another file's hash.
	if hashed != input.Bytes {
		return result, errorf(ClassHashMismatch, stageHash, input.Path,
			"hashed %d bytes but the candidate was %d bytes when verification started", hashed, input.Bytes)
	}
	if changed, detail := inputChanged(input); changed {
		return result, errorf(ClassHashMismatch, stageHash, input.Path, "%s", detail)
	}
	if v.expectedSHA256 != "" && digest != v.expectedSHA256 {
		return result, errorf(ClassHashMismatch, stageHash, input.Path,
			"local-copy sha256 %s does not match expected %s", digest, v.expectedSHA256)
	}

	result.Complete = true
	return result, nil
}

// inspectInput enforces the L0 file contract: the candidate is an existing,
// regular, non-symlink file with at least one byte. Only the empty string is
// rejected here; whitespace is valid Linux filename data and must be preserved
// so every stage inspects the exact path the caller supplied.
func inspectInput(path string) (Input, *Error) {
	if path == "" {
		return Input{}, newError(ClassInvalidInput, stageInput, "", "path is empty", nil)
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return Input{Path: path}, newError(ClassInvalidInput, stageInput, path, "cannot make path absolute", err)
	}
	absolute = filepath.Clean(absolute)

	info, err := os.Lstat(absolute)
	if err != nil {
		input := Input{Path: absolute}
		if os.IsNotExist(err) {
			return input, newError(ClassInputMissing, stageInput, absolute, "no such file or directory", err)
		}
		return input, newError(ClassInvalidInput, stageInput, absolute, "cannot stat candidate", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return Input{Path: absolute, Mode: info.Mode().String()}, newError(ClassInputSymlink, stageInput, absolute,
			"candidate is a symbolic link; verification requires the real local file", nil)
	}
	if !info.Mode().IsRegular() {
		return Input{Path: absolute, Bytes: info.Size(), Mode: info.Mode().String()}, errorf(ClassInputNotRegular, stageInput, absolute,
			"candidate is not a regular file (mode %s)", info.Mode())
	}
	if info.Size() <= 0 {
		return Input{Path: absolute, Bytes: info.Size(), Mode: info.Mode().String(), ModifiedUnix: info.ModTime().Unix()},
			errorf(ClassInputEmpty, stageInput, absolute, "candidate is %d bytes", info.Size())
	}

	input := Input{
		Path:             absolute,
		Bytes:            info.Size(),
		Mode:             info.Mode().String(),
		ModifiedUnix:     info.ModTime().Unix(),
		modifiedUnixNano: info.ModTime().UnixNano(),
	}
	input.Device, input.Inode, _ = deviceInode(info)
	return input, nil
}

// inputChanged re-stats the candidate after hashing. Device/inode, size and
// mtime are the portable evidence that the hashed bytes are the measured ones.
func inputChanged(input Input) (bool, string) {
	info, err := os.Lstat(input.Path)
	if err != nil {
		return true, "candidate disappeared or became unreadable during verification: " + err.Error()
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return true, "candidate is no longer a regular file"
	}
	if info.Size() != input.Bytes {
		return true, fmt.Sprintf("candidate size changed from %d to %d bytes during verification", input.Bytes, info.Size())
	}
	if device, inode, ok := deviceInode(info); ok {
		if device != input.Device || inode != input.Inode {
			return true, "candidate inode changed during verification"
		}
	}
	if info.ModTime().UnixNano() != input.modifiedUnixNano {
		return true, "candidate modification time changed during verification"
	}
	return false, ""
}

// resolveTool records the tool version once per verification. A tool whose
// version cannot be read is unusable for evidence and fails closed.
func (v *Verifier) resolveTool(ctx context.Context, name, path string) (Tool, error) {
	tool := Tool{Name: name}
	output, err := v.run(ctx, name, "-version")
	tool.Path = output.Path
	if err != nil {
		if errors.Is(err, ErrToolNotFound) {
			return tool, newError(ClassToolMissing, stageTool, path,
				fmt.Sprintf("%s is not installed or not on PATH; production verification is fail-closed", name), err)
		}
		return tool, newError(ClassToolUnusable, stageTool, path,
			fmt.Sprintf("%s -version failed", name), err)
	}
	tool.Version = firstLine(output.Stdout)
	if tool.Version == "" {
		tool.Version = firstLine(output.Stderr)
	}
	if tool.Version == "" {
		return tool, newError(ClassToolUnusable, stageTool, path,
			fmt.Sprintf("%s -version produced no version text", name), nil)
	}
	tool.Command = commandLine(name, []string{"-version"})
	return tool, nil
}

func (v *Verifier) run(ctx context.Context, name string, args ...string) (CommandOutput, error) {
	bounded, cancel := context.WithTimeout(ctx, v.timeout)
	defer cancel()
	return v.runner.Run(bounded, name, args...)
}

// hash computes the local-copy SHA-256. hashFile is a variable so tests can
// exercise read failures without relying on filesystem permissions.
func (v *Verifier) hash(ctx context.Context, path string) (string, int64, error) {
	digest, bytes, err := hashFile(ctx, path)
	if err != nil {
		return digest, bytes, newError(ClassHashFailed, stageHash, path, "cannot hash local candidate", err)
	}
	return digest, bytes, nil
}

var hashFile = hashFileSHA256

func hashFileSHA256(ctx context.Context, path string) (string, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	digest := sha256.New()
	written, err := io.Copy(digest, &contextReader{ctx: ctx, reader: file})
	if err != nil {
		return "", written, err
	}
	return hex.EncodeToString(digest.Sum(nil)), written, nil
}

// contextReader stops a long hash when the caller cancels. Local reads are
// normally fast; this keeps a canceled verification from holding a worker.
type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r *contextReader) Read(p []byte) (int, error) {
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	default:
		return r.reader.Read(p)
	}
}

func normalizeSHA256(raw string) string {
	value := strings.ToLower(strings.TrimSpace(raw))
	value = strings.TrimPrefix(value, "sha256:")
	return value
}

func isSHA256Hex(value string) bool {
	if len(value) != 64 {
		return false
	}
	for i := 0; i < len(value); i++ {
		switch {
		case value[i] >= '0' && value[i] <= '9':
		case value[i] >= 'a' && value[i] <= 'f':
		default:
			return false
		}
	}
	return true
}

func firstLine(body []byte) string {
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line != "" {
			return line
		}
	}
	return ""
}

// commandLine renders the exact invocation for evidence. Arguments that need
// quoting are quoted; this is a record, not a shell command to re-execute.
func commandLine(name string, args []string) string {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, name)
	for _, arg := range args {
		if arg == "" || strings.ContainsAny(arg, " \t\n\"'\\$") {
			parts = append(parts, strconv.Quote(arg))
			continue
		}
		parts = append(parts, arg)
	}
	return strings.Join(parts, " ")
}
