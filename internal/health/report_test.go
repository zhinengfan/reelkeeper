package health

import (
	"testing"
	"time"
)

func TestCoolingUpdatesDeadlineWithoutAnotherAttempt(t *testing.T) {
	var stage Stage
	stage.ObserveSample(10, Sample{Stage: "maintenance", State: "ok", Complete: true}, time.Minute)
	failure := Sample{Stage: "maintenance", State: "verification_failed", Reason: "verification", Retryable: true, NextRetryAt: 80}
	stage.ObserveSample(20, failure, time.Minute)
	failure.Cooling = true
	failure.NextRetryAt = 110
	stage.ObserveSample(80, failure, time.Minute)
	if stage.LastAttemptAt != 20 || stage.LastSuccessAt != 10 || stage.LastCompleteAt != 10 ||
		stage.ConsecutiveFailures != 1 || stage.RecoveredAt != 0 || stage.NextRetryAt != 110 {
		t.Fatalf("cooldown changed attempt history or lost the new deadline: %+v", stage)
	}
}
