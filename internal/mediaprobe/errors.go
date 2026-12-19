package mediaprobe

import (
	"errors"
	"fmt"
)

// ErrorClass is a stable, machine-readable category for a verification failure.
//
// The classes are deliberately narrow: each one implies a different next action
// (reject the candidate, repair the tool installation, retry the download,
// report a corrupt payload). Collapsing them into "failed" would leave the
// download executor and the operator guessing, so the string values are part of
// the package contract and must not be renamed casually.
type ErrorClass string

const (
	// ClassInvalidInput: the caller passed a path that cannot be verified
	// (empty, unreadable, not absolute-resolvable).
	ClassInvalidInput ErrorClass = "invalid_input"
	// ClassInputMissing: nothing exists at the path.
	ClassInputMissing ErrorClass = "input_missing"
	// ClassInputNotRegular: a directory, device, socket or other non-file
	// occupies the path.
	ClassInputNotRegular ErrorClass = "input_not_regular"
	// ClassInputSymlink: a symbolic link occupies the path. Verification must
	// judge the exact local candidate, not whatever the link points at now.
	ClassInputSymlink ErrorClass = "input_symlink"
	// ClassInputEmpty: the file is zero bytes. A zero-byte file cannot be a
	// completed download even when qBittorrent claims progress.
	ClassInputEmpty ErrorClass = "input_empty"

	// ClassToolMissing: ffprobe or ffmpeg is not installed / not on PATH.
	// Production verification is fail-closed; there is no header-only pass.
	ClassToolMissing ErrorClass = "tool_missing"
	// ClassToolUnusable: the tool exists but its identity/version command
	// failed, so it cannot be trusted for evidence.
	ClassToolUnusable ErrorClass = "tool_unusable"

	// ClassProbeFailed: ffprobe ran and exited non-zero without a truncation
	// signature.
	ClassProbeFailed ErrorClass = "probe_failed"
	// ClassProbeMalformed: ffprobe answered with JSON this package cannot
	// parse, or omitted the container/format facts the evidence requires.
	ClassProbeMalformed ErrorClass = "probe_malformed"

	// ClassNoVideoStream: no non-attached-picture video stream exists.
	ClassNoVideoStream ErrorClass = "no_video_stream"
	// ClassNoAudioStream: no audio stream exists.
	ClassNoAudioStream ErrorClass = "no_audio_stream"
	// ClassInvalidDuration: duration is absent, non-finite, or not positive.
	ClassInvalidDuration ErrorClass = "invalid_duration"
	// ClassInvalidDimensions: the selected video stream has no positive
	// width/height.
	ClassInvalidDimensions ErrorClass = "invalid_dimensions"

	// ClassTruncated: the container declares more bytes than exist, or the
	// probe/decoder reported a partial-file signature.
	ClassTruncated ErrorClass = "truncated"

	// ClassDecodeFailed: ffmpeg could not decode the first video frame.
	ClassDecodeFailed ErrorClass = "decode_failed"

	// ClassHashMismatch: the local-copy SHA-256 differs from the expected
	// digest, or the file changed while it was being verified.
	ClassHashMismatch ErrorClass = "hash_mismatch"
	// ClassHashFailed: the file could not be read for hashing.
	ClassHashFailed ErrorClass = "hash_failed"
)

// Stage names are attached to Error for diagnostics. They are not part of the
// failure contract; ErrorClass is.
const (
	stageInput     = "input"
	stageTool      = "tool"
	stageContainer = "container"
	stageProbe     = "probe"
	stageDecode    = "decode"
	stageHash      = "hash"
)

// Error is the single error type Verify returns. Callers match the class with
// ClassOf and may still inspect the underlying command error through Unwrap.
type Error struct {
	Class  ErrorClass
	Stage  string
	Path   string
	Detail string
	Err    error
}

func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	message := "mediaprobe: " + string(e.Class)
	if e.Stage != "" {
		message += " (" + e.Stage + ")"
	}
	if e.Path != "" {
		message += ": " + e.Path
	}
	if e.Detail != "" {
		message += ": " + e.Detail
	}
	if e.Err != nil {
		message += ": " + e.Err.Error()
	}
	return message
}

// Unwrap exposes the command/OS error for logging. Callers must not depend on
// its text; ErrorClass is the stable part.
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ClassOf returns the stable class of err, or "" when err is nil or was not
// produced by this package.
func ClassOf(err error) ErrorClass {
	var target *Error
	if errors.As(err, &target) {
		return target.Class
	}
	return ""
}

func newError(class ErrorClass, stage, path, detail string, cause error) *Error {
	return &Error{Class: class, Stage: stage, Path: path, Detail: detail, Err: cause}
}

// truncationMarkers are the stderr signatures ffprobe/ffmpeg emit when the
// container or stream ends before its declared extent. They are matched
// case-insensitively and only used to choose between ClassTruncated and the
// generic probe/decode failure, never to prove success.
var truncationMarkers = []string{
	"moov atom not found",
	"partial file",
	"truncated",
	"unexpected end of file",
}

func hasTruncationSignature(stderr []byte) bool {
	text := string(stderr)
	for _, marker := range truncationMarkers {
		if containsFold(text, marker) {
			return true
		}
	}
	return false
}

// containsFold is a small ASCII case-insensitive substring check. Command
// stderr is ASCII; avoiding strings.ToLower keeps the hot path allocation-free
// for the common case.
func containsFold(haystack, needle string) bool {
	if len(needle) == 0 {
		return true
	}
	if len(haystack) < len(needle) {
		return false
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		match := true
		for j := 0; j < len(needle); j++ {
			if lowerASCII(haystack[i+j]) != lowerASCII(needle[j]) {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func lowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func errorf(class ErrorClass, stage, path, format string, args ...any) *Error {
	return newError(class, stage, path, fmt.Sprintf(format, args...), nil)
}
