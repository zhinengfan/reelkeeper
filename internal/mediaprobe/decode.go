package mediaprobe

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// decodeFirstFrame asks ffmpeg to decode exactly one frame of the selected
// video stream to the null muxer. This is the L4 evidence: a header that
// probes cleanly is not enough, because a candidate whose codec data is broken
// still has a readable container.
//
// `-progress pipe:1` makes ffmpeg report frame counts on stdout; a zero count
// with exit status 0 is still a failure (the decoder produced nothing).
func (v *Verifier) decodeFirstFrame(ctx context.Context, path string, streamIndex int, base Tool) (Tool, int, error) {
	if streamIndex < 0 {
		return base, 0, errorf(ClassNoVideoStream, stageDecode, path, "no video stream index to decode")
	}
	args := []string{
		"-hide_banner",
		"-nostdin",
		"-v", "error",
		"-xerror",
		"-progress", "pipe:1",
		"-nostats",
		"-i", path,
		"-map", fmt.Sprintf("0:%d", streamIndex),
		"-frames:v", "1",
		"-an", "-sn", "-dn",
		"-f", "null",
		"-",
	}
	base.Command = commandLine(v.ffmpegPath, args)
	output, err := v.run(ctx, v.ffmpegPath, args...)
	if output.Path != "" {
		base.Path = output.Path
	}
	frames := parseDecodedFrames(output.Stdout)
	if err != nil {
		if errors.Is(err, ErrToolNotFound) {
			return base, frames, newError(ClassToolMissing, stageDecode, path,
				"ffmpeg disappeared after its version check; production verification is fail-closed", err)
		}
		class := ClassDecodeFailed
		if hasTruncationSignature(output.Stderr) {
			class = ClassTruncated
		}
		return base, frames, newError(class, stageDecode, path, "ffmpeg could not decode the first video frame", err)
	}
	if frames < 1 {
		return base, frames, errorf(ClassDecodeFailed, stageDecode, path,
			"ffmpeg exited successfully but decoded %d frames", frames)
	}
	return base, frames, nil
}

// parseDecodedFrames reads the largest `frame=N` value from ffmpeg's -progress
// output. The stream ends with progress=end after the final counter.
func parseDecodedFrames(stdout []byte) int {
	frames := 0
	for _, line := range strings.Split(string(stdout), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if !strings.HasPrefix(line, "frame=") {
			continue
		}
		value, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "frame=")))
		if err == nil && value > frames {
			frames = value
		}
	}
	return frames
}
