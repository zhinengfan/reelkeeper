package download

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/mediaprobe"
)

type probeVerifier struct {
	ffprobe string
	ffmpeg  string
}

func (v probeVerifier) Verify(ctx context.Context, path string, policy VerifyPolicy) (Verification, error) {
	verifier, err := mediaprobe.New(mediaprobe.Options{
		FFprobePath:    v.ffprobe,
		FFmpegPath:     v.ffmpeg,
		ExpectedSHA256: policy.ExpectedSHA256,
	})
	if err != nil {
		return Verification{}, fmt.Errorf("%w: %w", ErrVerification, err)
	}
	measured, err := verifier.Verify(ctx, path)
	if err != nil {
		return Verification{}, fmt.Errorf("%w: %w", ErrVerification, err)
	}
	out := Verification{
		Complete:       measured.Complete,
		Container:      measured.Container,
		Duration:       time.Duration(measured.DurationMS) * time.Millisecond,
		Width:          measured.Width,
		Height:         measured.Height,
		VideoStreams:   measured.VideoStreams,
		AudioStreams:   measured.AudioStreams,
		DecodedFrames:  measured.DecodedFrames,
		Bytes:          measured.Fingerprint.Bytes,
		SHA256:         measured.Fingerprint.Value,
		ProbeVersion:   measured.Probe.Version,
		DecoderVersion: measured.Decoder.Version,
	}
	if err := ValidateVerification(out, policy); err != nil {
		return out, err
	}
	return out, nil
}

// ValidateVerification applies the download policy to measured evidence. The
// hard configured resolution floor always applies when quality enforcement is
// on; tolerance only relaxes the advertised target-quality dimensions.
func ValidateVerification(v Verification, policy VerifyPolicy) error {
	fail := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrVerification, fmt.Sprintf(format, args...))
	}
	if !v.Complete || v.VideoStreams < 1 || v.AudioStreams < 1 || v.DecodedFrames < 1 {
		return fail("incomplete probe/decode/stream evidence")
	}
	if v.Bytes <= 0 || len(strings.TrimSpace(v.SHA256)) != 64 || !strings.EqualFold(strings.TrimSpace(v.SHA256), strings.TrimSpace(policy.ExpectedSHA256)) {
		return fail("exact staged byte/hash evidence is missing or mismatched")
	}
	if policy.EnforceQualityFloor {
		if v.Width < policy.MinWidth || v.Height < policy.MinHeight {
			return fail("measured %dx%d is below hard floor %dx%d", v.Width, v.Height, policy.MinWidth, policy.MinHeight)
		}
		if targetW, targetH, ok := targetDimensions(policy.TargetQuality); ok {
			allowedW := int(math.Floor(float64(targetW) * (1 - policy.ResolutionTolerance)))
			allowedH := int(math.Floor(float64(targetH) * (1 - policy.ResolutionTolerance)))
			if v.Width < allowedW || v.Height < allowedH {
				return fail("measured %dx%d is outside target %s tolerance %g", v.Width, v.Height, policy.TargetQuality, policy.ResolutionTolerance)
			}
		}
	}
	if policy.ExpectedDuration > 0 {
		min := time.Duration(float64(policy.ExpectedDuration) * (1 - policy.DurationTolerance))
		max := time.Duration(float64(policy.ExpectedDuration) * (1 + policy.DurationTolerance))
		if v.Duration < min || v.Duration > max {
			return fail("duration %s outside TMDB runtime %s +/- %g", v.Duration, policy.ExpectedDuration, policy.DurationTolerance)
		}
	} else if v.Duration < policy.MinDuration {
		return fail("duration %s below configured minimum %s", v.Duration, policy.MinDuration)
	}
	return nil
}

func targetDimensions(quality string) (int, int, bool) {
	switch strings.ToLower(strings.TrimSpace(quality)) {
	case "2160p", "4k", "uhd":
		return 3840, 2160, true
	case "1080p", "1080i", "fhd":
		return 1920, 1080, true
	case "720p", "720i", "hd":
		return 1280, 720, true
	case "480p", "sd":
		return 854, 480, true
	default:
		return 0, 0, false
	}
}

type noopHooks struct{}

func (noopHooks) Boundary(context.Context, string, map[string]any) error { return nil }

func toolUnavailable(err error) bool {
	class := mediaprobe.ClassOf(err)
	return class == mediaprobe.ClassToolMissing || class == mediaprobe.ClassToolUnusable
}

func verificationRejection(v Verification, err error, digest string) string {
	switch mediaprobe.ClassOf(err) {
	case mediaprobe.ClassNoVideoStream, mediaprobe.ClassNoAudioStream, mediaprobe.ClassInvalidDuration, mediaprobe.ClassInvalidDimensions, mediaprobe.ClassTruncated:
		return "invalid_media"
	case mediaprobe.ClassDecodeFailed:
		return "verification"
	}
	if errors.Is(err, ErrVerification) && v.Complete && v.Bytes > 0 && strings.EqualFold(v.SHA256, digest) {
		return "verification"
	}
	return ""
}
