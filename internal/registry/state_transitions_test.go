package registry

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestArtifactProvenanceDoesNotChangeJSON(t *testing.T) {
	taskID, format, size := int64(1), "mkv", int64(2)
	data, err := json.Marshal(Artifact{TaskID: &taskID, Format: &format, Bytes: &size})
	if err != nil {
		t.Fatalf("marshal artifact: %v", err)
	}
	for _, field := range []string{`"TaskID"`, `"Format"`, `"Bytes"`} {
		if bytes.Contains(data, []byte(field)) {
			t.Errorf("artifact JSON gained %s before a consumer contract was added: %s", field, data)
		}
	}
}

func TestSaveIntentTransitions(t *testing.T) {
	valid := map[[2]string]bool{
		{SaveIntentActive, SaveIntentPaused}:   true,
		{SaveIntentActive, SaveIntentCanceled}: true,
		{SaveIntentPaused, SaveIntentCanceled}: true,
	}
	states := []string{SaveIntentActive, SaveIntentPaused, SaveIntentCanceled, "unknown"}
	for _, from := range states {
		for _, to := range states {
			if got, want := ValidSaveIntentTransition(from, to), valid[[2]string{from, to}]; got != want {
				t.Errorf("ValidSaveIntentTransition(%q, %q) = %v, want %v", from, to, got, want)
			}
		}
	}
	for _, mode := range []string{SaveModeOff, SaveModeOn, SaveModeFollowFavorite} {
		if got, want := SaveModeEnabled(mode), mode == SaveModeOn; got != want {
			t.Errorf("SaveModeEnabled(%q) = %v, want %v", mode, got, want)
		}
	}
}

func TestJobStateTransitions(t *testing.T) {
	line := []JobState{
		JobRequested, JobSearching, JobQueued, JobDownloading,
		JobVerifying, JobIngesting, JobCompleted,
	}
	for i := 0; i+1 < len(line); i++ {
		if !ValidJobTransition(line[i], line[i+1]) {
			t.Errorf("main-line transition %s → %s rejected", line[i], line[i+1])
		}
	}
	for _, state := range line[:len(line)-1] {
		if !ValidJobTransition(state, JobWaiting) {
			t.Errorf("%s → waiting rejected", state)
		}
		if !ValidJobTransition(state, JobFailed) || !ValidJobTransition(state, JobCanceled) {
			t.Errorf("%s → failed/canceled rejected", state)
		}
	}
	for _, state := range line[:len(line)-1] {
		if !ValidJobTransition(JobWaiting, state) {
			t.Errorf("waiting → %s rejected", state)
		}
	}
	if !ValidJobTransition(JobFailed, JobRequested) || !ValidJobTransition(JobFailed, JobCanceled) {
		t.Fatal("failed must allow an operator retry or cancellation")
	}
	for _, terminal := range []JobState{JobCompleted, JobCanceled} {
		for _, next := range line {
			if ValidJobTransition(terminal, next) {
				t.Errorf("terminal %s → %s accepted", terminal, next)
			}
		}
	}
	if ValidJobTransition(JobRequested, JobCompleted) || ValidJobTransition(JobRequested, JobRequested) ||
		ValidJobTransition(JobState("unknown"), JobSearching) || ValidJobTransition(JobRequested, JobState("unknown")) {
		t.Fatal("skip, self-transition or unknown state accepted")
	}
}

func TestIngestStateTransitions(t *testing.T) {
	valid := map[[2]IngestState]bool{
		{IngestPrepared, IngestPublished}:     true,
		{IngestPrepared, IngestRollingBack}:   true,
		{IngestPrepared, IngestRolledBack}:    true,
		{IngestPublished, IngestCommitted}:    true,
		{IngestPublished, IngestRollingBack}:  true,
		{IngestPublished, IngestRolledBack}:   true,
		{IngestCommitted, IngestRollingBack}:  true,
		{IngestCommitted, IngestRolledBack}:   true,
		{IngestRollingBack, IngestRolledBack}: true,
	}
	states := []IngestState{
		IngestPrepared, IngestPublished, IngestCommitted, IngestRollingBack, IngestRolledBack, "unknown",
	}
	for _, from := range states {
		for _, to := range states {
			if got, want := ValidIngestTransition(from, to), valid[[2]IngestState{from, to}]; got != want {
				t.Errorf("ValidIngestTransition(%q, %q) = %v, want %v", from, to, got, want)
			}
		}
	}
}
