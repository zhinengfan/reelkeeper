//go:build playhook

package play

// The deterministic send hook (probe_hook.go) exists only under this build tag.
// Run the hook test with: go test -tags playhook ./internal/play

import (
	"context"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

// TestMeasureFairCompletedUncollectedProbeIsNotReportedCanceled pins that a
// probe which completed but was never collected is not reported as canceled.
// The send hook stops the selection between probe completion and result
// collection: it cancels the round context and then blocks until the collector
// has exited, so the completed producer resumes only after collection is gone.
func TestMeasureFairCompletedUncollectedProbeIsNotReportedCanceled(t *testing.T) {
	a := newScheduleSite("a")
	srv := scheduleHTTPServer(t, a)
	close(a.release)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	releaseProducer := make(chan struct{})
	producerDone := make(chan struct{})
	server := &Server{Sites: []cms.Config{{Key: "a"}}, Client: srv.Client(), Playback: schedulePlaybackRules()}
	server.cache = newPlayCache(time.Minute, time.Minute)
	ctx = context.WithValue(ctx, probeHookKey{}, func(index int) {
		if index == 0 {
			cancel()
			<-releaseProducer
			close(producerDone)
		}
	})
	metrics, _, diagnostics := server.measureAllWithDiagnostics(ctx, startupTarget{}, []candidateLine{
		{Site: "a", LineName: "a1", URL: srv.URL + "/a/1.m3u8"},
	}, server.playbackRules())
	close(releaseProducer)
	select {
	case <-producerDone:
	case <-time.After(time.Second):
		t.Fatal("completed producer did not resume after collector exit")
	}
	if len(metrics) != 1 || !metrics[0].Verified {
		t.Fatalf("completed outcome missing: %+v", metrics)
	}
	if diagnostics.StopReason != stopReasonBudget || len(diagnostics.CanceledProbes) != 0 || len(diagnostics.NotAttempted) != 0 {
		t.Fatalf("completed probe was classified before collection: %+v", diagnostics)
	}
}

func TestCompletedMirrorSurvivesDelayedNotification(t *testing.T) {
	primary := newStartupTestEndpoint(t, "primary", startupReply{id: 4242}, nil, nil, nil)
	mirror := newStartupTestEndpoint(t, "mirror", startupReply{id: 4242}, nil, nil, nil)
	primary.badList.Store(true)
	server, _, _, _ := startupTestServer(t, primary.endpoint, mirror.endpoint)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	ctx = context.WithValue(ctx, probeHookKey{}, func(id int) {
		if id == 1 {
			cancel()
			<-release
		}
	})
	work, _ := server.LookupTitle(ctx, 100)
	selected, err := server.SelectStable(ctx, work, 1, 2)
	if err != nil || !selected.Verified || selected.Line.Endpoint != mirror.endpoint || selected.Diagnostics.StopReason != stopReasonBudget || len(selected.Diagnostics.CanceledProbes) != 0 || selected.Attempted != 2 {
		t.Fatalf("selected=%+v err=%v", selected, err)
	}
}
