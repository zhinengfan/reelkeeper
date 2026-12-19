package mediaprobe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
)

// ffprobeOutput is the subset of `ffprobe -show_format -show_streams` this
// package reads. Unknown fields are ignored so a newer ffprobe does not break
// parsing.
type ffprobeOutput struct {
	Streams []ffprobeStream `json:"streams"`
	Format  ffprobeFormat   `json:"format"`
}

type ffprobeStream struct {
	Index       int    `json:"index"`
	CodecType   string `json:"codec_type"`
	CodecName   string `json:"codec_name"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	Duration    string `json:"duration"`
	Disposition struct {
		// AttachedPic marks cover art stored as a video stream. It is not a
		// playable video track and must not satisfy the video requirement.
		AttachedPic int `json:"attached_pic"`
	} `json:"disposition"`
}

type ffprobeFormat struct {
	FormatName string `json:"format_name"`
	Duration   string `json:"duration"`
	Size       string `json:"size"`
}

// probeInfo is the validated measurement set taken from ffprobe.
type probeInfo struct {
	Container    string
	Duration     time.Duration
	Width        int
	Height       int
	VideoIndex   int
	VideoStreams int
	AudioStreams int
	VideoCodec   string
	AudioCodec   string
}

// probe runs ffprobe and turns its JSON into measurements.
//
// The command identity is stamped onto the Tool even when ffprobe fails, so the
// evidence records what was attempted.
func (v *Verifier) probe(ctx context.Context, path string, base Tool) (probeInfo, Tool, error) {
	args := []string{
		"-v", "error",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		path,
	}
	base.Command = commandLine(v.ffprobePath, args)
	output, err := v.run(ctx, v.ffprobePath, args...)
	if output.Path != "" {
		base.Path = output.Path
	}
	if err != nil {
		if errors.Is(err, ErrToolNotFound) {
			return probeInfo{}, base, newError(ClassToolMissing, stageProbe, path,
				"ffprobe disappeared after its version check; production verification is fail-closed", err)
		}
		class := ClassProbeFailed
		if hasTruncationSignature(output.Stderr) {
			class = ClassTruncated
		}
		return probeInfo{}, base, newError(class, stageProbe, path, "ffprobe could not read the candidate", err)
	}
	info, parseErr := parseFFprobeJSON(output.Stdout, path)
	if parseErr != nil {
		return info, base, parseErr
	}
	return info, base, nil
}

// parseFFprobeJSON validates the facts the evidence contract requires:
// container, a real video stream with dimensions, an audio stream, and a
// positive finite duration.
//
// Validation order matters for the error classes: a file with no video is
// ClassNoVideoStream even if it also lacks duration, because the operator's
// first action is "this is not an episode video".
func parseFFprobeJSON(body []byte, path string) (probeInfo, *Error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return probeInfo{}, errorf(ClassProbeMalformed, stageProbe, path, "ffprobe produced no JSON")
	}
	var output ffprobeOutput
	if err := json.Unmarshal(body, &output); err != nil {
		return probeInfo{}, newError(ClassProbeMalformed, stageProbe, path, "ffprobe JSON is not parseable", err)
	}
	if strings.TrimSpace(output.Format.FormatName) == "" {
		return probeInfo{}, errorf(ClassProbeMalformed, stageProbe, path,
			"ffprobe reported no container (format_name)")
	}

	info := probeInfo{Container: strings.TrimSpace(output.Format.FormatName), VideoIndex: -1}
	longestStreamSeconds := 0.0
	for _, stream := range output.Streams {
		if seconds, ok := parseSeconds(stream.Duration); ok && seconds > longestStreamSeconds {
			longestStreamSeconds = seconds
		}
		switch strings.ToLower(strings.TrimSpace(stream.CodecType)) {
		case "video":
			if stream.Disposition.AttachedPic != 0 {
				continue
			}
			info.VideoStreams++
			if info.VideoIndex < 0 {
				info.VideoIndex = stream.Index
				info.Width = stream.Width
				info.Height = stream.Height
				info.VideoCodec = strings.TrimSpace(stream.CodecName)
			}
		case "audio":
			info.AudioStreams++
			if info.AudioCodec == "" {
				info.AudioCodec = strings.TrimSpace(stream.CodecName)
			}
		}
	}

	if info.VideoStreams == 0 {
		return info, errorf(ClassNoVideoStream, stageProbe, path,
			"no non-attached-picture video stream")
	}
	if info.AudioStreams == 0 {
		return info, errorf(ClassNoAudioStream, stageProbe, path, "no audio stream")
	}

	seconds, ok := parseSeconds(output.Format.Duration)
	if !ok {
		seconds, ok = longestStreamSeconds, longestStreamSeconds > 0
	}
	if !ok || seconds <= 0 {
		return info, errorf(ClassInvalidDuration, stageProbe, path,
			"duration is absent, non-finite or not positive (format duration %q)", output.Format.Duration)
	}
	// Round ffprobe's decimal seconds to the nearest nanosecond before
	// truncating to whole milliseconds in the evidence.
	nanos := math.Round(seconds * float64(time.Second))
	if nanos >= float64(math.MaxInt64) {
		return info, errorf(ClassInvalidDuration, stageProbe, path,
			"duration %.3f seconds is out of range", seconds)
	}
	if seconds < time.Millisecond.Seconds() {
		return info, errorf(ClassInvalidDuration, stageProbe, path,
			"duration %.12g seconds is below one millisecond", seconds)
	}
	info.Duration = time.Duration(nanos)

	if info.Width <= 0 || info.Height <= 0 {
		return info, errorf(ClassInvalidDimensions, stageProbe, path,
			"video stream %d has invalid dimensions %dx%d", info.VideoIndex, info.Width, info.Height)
	}
	return info, nil
}

// parseSeconds parses ffprobe's decimal-seconds strings. "N/A", an empty
// string, NaN and Inf are all "absent", never zero.
func parseSeconds(raw string) (float64, bool) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return 0, false
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, false
	}
	return value, true
}
