package play

// The ordering rule, pinned on synthetic metrics.
//
// The three rungs are decided by what is known about a line right now, not by how
// good it used to look:
//
//	known bad (recent real failure)  <  untried (no sample)  <  measured, no failure
//
// These tests use measurements whose throughput/TTFB weights are 0 (only the
// health weight is set), so a wall-clock measurement can never decide the order
// here: the assertions are about knowledge, not about how fast this machine ran.

import (
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
)

// knowledgeOnlyRules keeps the score components out of the deterministic
// ordering assertions: only the failure memory contributes a number, and the
// availability group decides the order.
func knowledgeOnlyRules() config.PlaybackRules {
	return config.PlaybackRules{Weights: config.PlaybackWeights{Health: 1}}
}

// newRankServer builds the minimum Server the ranking needs (the failure memory).
func newRankServer(t *testing.T) *Server {
	t.Helper()
	server := &Server{Playback: knowledgeOnlyRules()}
	server.cache = newPlayCache(time.Minute, time.Minute)
	return server
}

// TestRankLinesOrdersKnownBadAfterUntriedAndProven is the rule "real
// recent segment failures outrank an old speed measurement": a line that just
// failed for real is the last choice, even though its old sample was the fastest,
// and an untried line is a better bet than the known-bad one.
//
// It also re-proves the rule it must not regress: an unmeasured line
// still never outranks a measured line with no recent failure.
func TestRankLinesOrdersKnownBadAfterUntriedAndProven(t *testing.T) {
	server := newRankServer(t)
	proven := candidateLine{Site: "proven", VodID: 1, LineName: "主线", EpisodeName: "第01集"}
	untried := candidateLine{Site: "untried", VodID: 2, LineName: "主线", EpisodeName: "第01集"}
	knownBad := candidateLine{Site: "bad", VodID: 3, LineName: "主线", EpisodeName: "第01集"}
	// A real segment failure during playback: this is what /seg.ts records.
	server.cache.noteFailure(lineKey(knownBad), failClassSampleFailed)

	accepted, rejected := server.rankLines([]lineMetrics{
		// Fastest old measurement, but its segments just failed for real.
		{Line: knownBad, PlaylistOK: true, Sampled: true, ThroughputKBps: 9000, TTFB: time.Millisecond},
		// Nobody has tried this one this time.
		{Line: untried, PlaylistOK: true, Sampled: false, FailureStage: failStageSample, FailureClass: failClassSampleFailed},
		// Slow but healthy and content-verified: the winner of this trio.
		{Line: proven, PlaylistOK: true, Sampled: true, Verified: true, ThroughputKBps: 100, TTFB: 300 * time.Millisecond},
	})
	if len(rejected) != 0 {
		t.Fatalf("rejected = %+v, want none", rejected)
	}
	if len(accepted) != 3 {
		t.Fatalf("accepted = %d lines, want 3", len(accepted))
	}
	got := []string{accepted[0].Metrics.Line.Site, accepted[1].Metrics.Line.Site, accepted[2].Metrics.Line.Site}
	want := []string{"proven", "untried", "bad"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("order = %v, want %v (verified > untried > known bad)", got, want)
	}
	availability := []lineAvailability{accepted[0].Availability, accepted[1].Availability, accepted[2].Availability}
	wantAvailability := []lineAvailability{availabilityVerified, availabilityUnproven, availabilityFailed}
	for i := range wantAvailability {
		if availability[i] != wantAvailability[i] {
			t.Errorf("line %d (%s) availability = %s, want %s",
				i, got[i], availability[i], wantAvailability[i])
		}
	}
	if accepted[2].Failures != 1 {
		t.Errorf("known-bad line reports %d failures, want 1", accepted[2].Failures)
	}
	if reasons := strings.Join(accepted[2].Reasons, "；"); !strings.Contains(reasons, "recent failures") {
		t.Errorf("known-bad line reasons = %q, want the failure memory named", reasons)
	}
}

// TestRankLinesKeepsCancellationApartFromFailure is the "unsampled and
// user-cancel are distinguishable" half: an interrupted sample is unknown, not
// broken. It must rank above a line that really failed, and its reason must say
// canceled.
func TestRankLinesKeepsCancellationApartFromFailure(t *testing.T) {
	server := newRankServer(t)
	canceled := candidateLine{Site: "canceled", VodID: 1, LineName: "主线", EpisodeName: "第01集"}
	failed := candidateLine{Site: "failed", VodID: 2, LineName: "主线", EpisodeName: "第01集"}
	server.cache.noteFailure(lineKey(failed), failClassSampleFailed)

	accepted, _ := server.rankLines([]lineMetrics{
		// The first segment never arrived because the request was canceled: the
		// playlist parsed, the line was not judged.
		{Line: canceled, PlaylistOK: true, Sampled: false, FailureStage: failStageSample,
			FailureClass: failClassCanceled, FailureDetail: "context canceled"},
		{Line: failed, PlaylistOK: true, Sampled: true, ThroughputKBps: 8000, TTFB: time.Millisecond},
	})
	if len(accepted) != 2 {
		t.Fatalf("accepted = %d lines, want 2", len(accepted))
	}
	if got := accepted[0].Metrics.Line.Site; got != "canceled" {
		t.Errorf("winner = %q, want the cancelled (untried) line ahead of the known-bad one", got)
	}
	if accepted[0].Availability != availabilityUnproven {
		t.Errorf("cancelled line availability = %s, want unproven", accepted[0].Availability)
	}
	reasons := strings.Join(accepted[0].Reasons, "；")
	if !strings.Contains(reasons, failClassCanceled) {
		t.Errorf("cancelled line reasons = %q, want the canceled class, not a failure", reasons)
	}
	if strings.Contains(reasons, "recent failures") {
		t.Errorf("cancelled line reasons = %q, want no failure claim", reasons)
	}
	if state := server.cache.state(lineKey(canceled)); state.Failures != 0 {
		t.Errorf("cancelled line recorded %d failures, want 0", state.Failures)
	}
}

// TestLineFailureMemoryOnlyRecordsRealFailures covers the memory invariants the
// ranking relies on: a cancellation never becomes memory, a success clears it, and
// an old entry expires instead of suppressing a line forever.
func TestLineFailureMemoryOnlyRecordsRealFailures(t *testing.T) {
	base := time.Now()
	now := base
	cache := newPlayCache(time.Minute, time.Minute)
	cache.mu.Lock()
	cache.now = func() time.Time { return now }
	cache.mu.Unlock()

	key := lineKey(candidateLine{Site: "s", VodID: 7, LineName: "主线", EpisodeName: "第01集"})

	// A canceled fetch is not a line fault (the memory refuses it defensively too).
	cache.noteFailure(key, failClassCanceled)
	if state := cache.state(key); state.Failures != 0 {
		t.Fatalf("failures after a cancellation = %d, want 0", state.Failures)
	}

	// A real failure is remembered with its class.
	cache.noteFailure(key, failClassSampleFailed)
	state := cache.state(key)
	if state.Failures != 1 || state.LastClass != failClassSampleFailed {
		t.Fatalf("state = %+v, want one sample_failed failure", state)
	}
	if !state.knownBad() {
		t.Error("knownBad() = false, want true right after a real failure")
	}

	// A real success corrects the memory: a line that just served a segment is not
	// demoted by an older failure.
	cache.noteSuccess(key)
	if state := cache.state(key); state.Failures != 0 {
		t.Fatalf("failures after success = %d, want 0", state.Failures)
	}

	// Without a success, the memory expires after failure_ttl.
	cache.noteFailure(key, failClassSampleFailed)
	cache.mu.Lock()
	now = base.Add(2 * time.Minute)
	cache.mu.Unlock()
	if state := cache.state(key); state.Failures != 0 {
		t.Errorf("failures after failure_ttl = %d, want 0 (expired, not permanent)", state.Failures)
	}
}

// TestRankLinesVerifiedContainerBeatsSpeedOnlySample pins the last tier: a sample
// that proved the content (recognized container) outranks one that only proved the
// network (an encrypted first segment, whose container is judged after decryption by
// the proxy). Both are "measured", but they are not the same evidence.
func TestRankLinesVerifiedContainerBeatsSpeedOnlySample(t *testing.T) {
	server := newRankServer(t)
	verified := candidateLine{Site: "verified", VodID: 1, LineName: "主线", EpisodeName: "第01集"}
	encrypted := candidateLine{Site: "encrypted", VodID: 2, LineName: "主线", EpisodeName: "第01集"}

	accepted, rejected := server.rankLines([]lineMetrics{
		// Much faster, but the bytes were ciphertext: speed only.
		{Line: encrypted, PlaylistOK: true, Sampled: true, EncryptedSample: true,
			ThroughputKBps: 9000, TTFB: time.Millisecond},
		// Slower, but the container was recognized.
		{Line: verified, PlaylistOK: true, Sampled: true, Verified: true,
			ThroughputKBps: 100, TTFB: 300 * time.Millisecond},
	})
	if len(rejected) != 0 {
		t.Fatalf("rejected = %+v, want none", rejected)
	}
	if len(accepted) != 2 {
		t.Fatalf("accepted = %d, want 2", len(accepted))
	}
	if got := accepted[0].Metrics.Line.Site; got != "verified" {
		t.Errorf("winner = %q, want the container-verified line", got)
	}
	if accepted[0].Availability != availabilityVerified || accepted[1].Availability != availabilityMeasured {
		t.Errorf("availability = %s/%s, want verified/measured",
			accepted[0].Availability, accepted[1].Availability)
	}
	if reasons := strings.Join(accepted[1].Reasons, "；"); !strings.Contains(reasons, "speed only") {
		t.Errorf("speed-only reasons = %q, want it labelled 仅测速", reasons)
	}
}

// TestRankLinesRejectsProvenNonMedia is the cold-path rule at unit level: a valid
// playlist with an image body is never accepted, and when that is the only candidate
// the caller is told so by class (rejectedClass).
func TestRankLinesRejectsProvenNonMedia(t *testing.T) {
	server := newRankServer(t)
	jpeg := candidateLine{Site: "jpeg", VodID: 1, LineName: "主线", EpisodeName: "第01集"}
	unknown := candidateLine{Site: "unknown", VodID: 2, LineName: "主线", EpisodeName: "第01集"}

	accepted, rejected := server.rankLines([]lineMetrics{
		{Line: jpeg, PlaylistOK: true, FailureStage: failStageSample, FailureClass: failClassNotMedia,
			FailureDetail: "body looks like jpeg"},
		// An unrecognized container stays a legitimate candidate: unknown is not false.
		{Line: unknown, PlaylistOK: true, FailureStage: failStageSample, FailureClass: failClassMediaUnverified},
	})
	if len(accepted) != 1 || accepted[0].Metrics.Line.Site != "unknown" {
		t.Fatalf("accepted = %+v, want only the unverified-but-servable line", accepted)
	}
	if len(rejected) != 1 {
		t.Fatalf("rejected = %d, want 1", len(rejected))
	}
	if got := rejectedClass(rejected); got != failClassNotMedia {
		t.Errorf("rejectedClass = %q, want %q when every rejection is non-media", got, failClassNotMedia)
	}
	if got := strings.Join(rejected[0].Reasons, "；"); !strings.Contains(got, "not media") {
		t.Errorf("rejection reasons = %q, want the content reason", got)
	}
}
