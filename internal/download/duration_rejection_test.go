package download

import (
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestShortPreviewYieldsToCompletedHandoffAfterReplan(t *testing.T) {
	f := driveFixture(t, "quark", "bt", "pan")
	_, full := handoffFixture(t, f.cfg.Drives[0], "1080p")
	f.policy.cfg.MaxAttempts = 1
	f.verifier.verification.Duration = time.Minute
	f.plan(t)
	driveRun(t, f, registry.JobFailed)

	f.reopen(t)
	f.verifier.verification.Duration = 45 * time.Minute
	f.plan(t)
	runUpgradeTo(t, f, "completed")
	if upgradeBytes(t, f.finalPath) != string(full) || f.adapter.submit != 1 || f.verifier.calls != 2 || f.scan.count() != 1 {
		t.Fatal("a rejected preview displaced the completed episode")
	}
}

func TestReplanChecksDurationAgainstCurrentRules(t *testing.T) {
	for _, tc := range []struct {
		name      string
		duration  time.Duration
		minutes   int
		tolerance float64
		minimum   time.Duration
		eligible  bool
	}{
		{"still short", time.Minute, 40, 0.2, time.Minute, false},
		{"corrected runtime", time.Minute, 1, 0.2, 10 * time.Minute, true},
		{"lower boundary", 30 * time.Minute, 40, 0.25, 0, true},
		{"above upper boundary", 60*time.Minute + time.Millisecond, 48, 0.25, 0, false},
		{"upper boundary", 60 * time.Minute, 48, 0.25, 0, true},
		{"minimum without runtime", time.Minute, 0, 0.2, time.Minute + time.Millisecond, false},
		{"relaxed minimum", time.Minute, 0, 0.2, time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.policy.cfg.MaxAttempts = 1
			f.verifier.verification.Duration = tc.duration
			f.plan(t)
			driveRun(t, f, registry.JobFailed)
			r := f.reopen(t)
			if err := f.st.UpsertEpisode(f.ctx, &registry.Episode{TMDBID: 101, Season: 1, Episode: 1, RuntimeMinutes: &tc.minutes}); err != nil {
				t.Fatal(err)
			}
			f.policy.cfg.Verify.TMDBDurationTolerance = tc.tolerance
			f.policy.cfg.Verify.MinDuration = tc.minimum
			preview, err := r.PlanEpisodeDryRun(f.ctx, f.now, 101, 1, 1)
			if err != nil || len(preview.Candidates) != 1 || preview.Candidates[0].Eligible != tc.eligible {
				t.Fatalf("expected eligible=%t, got %+v, err=%v", tc.eligible, preview.Candidates, err)
			}
		})
	}
}

func TestHandoffDurationRecheckedAfterRuntimeCorrection(t *testing.T) {
	f := driveFixture(t, "aliyun", "pan")
	file, original := handoffFixture(t, f.cfg.Drives[0], "1080p")
	f.policy.cfg.MaxAttempts = 1
	f.verifier.verification.Duration = 20 * time.Minute
	f.plan(t)
	driveRun(t, f, registry.JobFailed)
	f.reopen(t)
	if err := f.st.UpsertEpisode(f.ctx, &registry.Episode{TMDBID: 101, Season: 1, Episode: 1, RuntimeMinutes: intPtr(20)}); err != nil {
		t.Fatal(err)
	}
	f.plan(t)
	runUpgradeTo(t, f, "completed")
	if f.verifier.calls != 2 || f.scan.count() != 1 || upgradeBytes(t, f.finalPath) != string(original) || upgradeBytes(t, file) != string(original) {
		t.Fatal("runtime correction did not trigger a fresh check of the same handoff")
	}
}
