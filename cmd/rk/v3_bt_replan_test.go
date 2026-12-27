package main

import (
	"fmt"
	"os"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestV3AcceptanceRejectedBTFallsBackAfterReplan(t *testing.T) {
	var releases []v3Release
	for i := 1; i <= 3; i++ {
		releases = append(releases, v3TorrentWithVideo(fmt.Sprintf("2160p.GROUP%d", i), fmt.Sprintf("S02E02 720p group%d\n", i), 2))
	}
	f := newV3Run(t, false, releases...)
	f.follow(t, 2)
	good := f.deliver(t, "quark", 2, "1080p", "1080p")
	first := f.plan(t, 2).Created[0]
	for i := range releases {
		f.until(t, map[int]registry.JobState{2: registry.JobDownloading})
		attempts, err := f.stack.store.ListAttempts(f.ctx, first.ID)
		if err != nil || len(attempts) != i+1 || attempts[0].DownloaderKind != "bt" || attempts[0].SubmitCount != 1 {
			t.Fatalf("expected a new BT transfer on attempt %d, got %d attempts, err=%v", i+1, len(attempts), err)
		}
		for _, rel := range releases {
			if rel.hash == derefString(attempts[0].ExternalID) {
				f.a.finish(t, rel, 0)
			}
		}
		want := registry.JobWaiting
		if i == len(releases)-1 {
			want = registry.JobFailed
		}
		f.until(t, map[int]registry.JobState{2: want})
	}
	f.library(t, nil, 0)

	f.open(t, "a")
	f.sync(t)
	f.recover(t)
	next := f.plan(t, 2).Created[0]
	for range 12 {
		f.advance(t)
	}
	done, err := f.stack.store.GetJob(f.ctx, next.ID)
	if err != nil || done.State != registry.JobCompleted || done.AttemptNo != 1 {
		t.Fatalf("expected the first attempt after restart to finish via drive, got %s after %d attempts, err=%v", done.State, done.AttemptNo, err)
	}
	attempt, file := f.attempt(t, done)
	if attempt.DownloaderKind != "pan" || attempt.DownloaderInstanceID != "quark" || file.MeasuredQuality != "1080p" || f.a.counts()["torrents/add"] != 3 {
		t.Fatalf("unexpected fallback via %s/%s, measured %s", attempt.DownloaderKind, attempt.DownloaderInstanceID, file.MeasuredQuality)
	}
	f.recover(t)
	f.plan(t)
	rows, err := f.stack.store.ListArtifactsFiltered(f.ctx, store.ArtifactFilter{TMDBID: v3Title})
	if err != nil || len(rows) != 1 || rows[0].TaskID == nil || *rows[0].TaskID != done.ID || rows[0].Path == nil {
		t.Fatalf("expected one registration for the replacement job, got %d, err=%v", len(rows), err)
	}
	if data, err := os.ReadFile(*rows[0].Path); err != nil || string(data) != good {
		t.Fatal("registered file differs from the completed drive handoff")
	}
}
