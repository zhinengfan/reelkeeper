package download

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/mediaprobe"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

var errBelowQuality = errors.New("measured resolution is below the quality floor")

type probeVerifier struct {
	ffprobe string
	ffmpeg  string
}

func (v probeVerifier) CheckTools(ctx context.Context) error {
	verifier, err := mediaprobe.New(mediaprobe.Options{FFprobePath: v.ffprobe, FFmpegPath: v.ffmpeg})
	if err != nil {
		return err
	}
	return verifier.CheckTools(ctx)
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
	return out, nil
}

// ValidateVerification checks the staged bytes, streams, runtime and resolution.
// Only legacy target_quality accepts a resolution tolerance.
func ValidateVerification(v Verification, policy VerifyPolicy) error {
	fail := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrVerification, fmt.Sprintf(format, args...))
	}
	if !v.Complete || v.VideoStreams < 1 || v.AudioStreams < 1 || v.DecodedFrames < 1 {
		return fail("incomplete probe/decode/stream evidence")
	}
	if v.Bytes <= 0 || (policy.ExpectedBytes > 0 && v.Bytes != policy.ExpectedBytes) || len(strings.TrimSpace(v.SHA256)) != 64 || !strings.EqualFold(strings.TrimSpace(v.SHA256), strings.TrimSpace(policy.ExpectedSHA256)) {
		return fail("exact staged byte/hash evidence is missing or mismatched")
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
	if v.Width <= 0 || v.Height <= 0 {
		return fmt.Errorf("%w: %w", ErrVerification, errQualityUnknown)
	}
	w, h := policy.MinWidth, policy.MinHeight
	if !policy.floorResolved {
		floor := rules.QualityPolicy{Minimum: policy.MinQuality}
		if policy.MinQuality == "" {
			floor.Minimum, floor.Legacy = policy.TargetQuality, true
		}
		floor.Tighten(rules.DownloadVerifyRules{
			EnforceQualityFloor: policy.EnforceQualityFloor, ResolutionTolerance: policy.ResolutionTolerance,
			MinWidth: w, MinHeight: h,
		}, "")
		w, h = floor.MinWidth, floor.MinHeight
	}
	if v.Width < w || v.Height < h {
		return fmt.Errorf("%w: %w: %dx%d < %dx%d", ErrVerification, errBelowQuality, v.Width, v.Height, w, h)
	}
	return nil
}

type noopHooks struct{}

func (noopHooks) Boundary(context.Context, string, map[string]any) error { return nil }

func toolUnavailable(err error) bool {
	class := mediaprobe.ClassOf(err)
	return class == mediaprobe.ClassToolMissing || class == mediaprobe.ClassToolUnusable
}

func verificationRejection(v Verification, err error, digest string) string {
	switch mediaprobe.ClassOf(err) {
	case mediaprobe.ClassNoVideoStream, mediaprobe.ClassNoAudioStream, mediaprobe.ClassInvalidDuration, mediaprobe.ClassTruncated:
		return "invalid_media"
	case mediaprobe.ClassDecodeFailed:
		return "verification"
	}
	if errors.Is(err, ErrVerification) && v.Complete && v.Bytes > 0 && strings.EqualFold(v.SHA256, digest) {
		return "verification"
	}
	return ""
}
