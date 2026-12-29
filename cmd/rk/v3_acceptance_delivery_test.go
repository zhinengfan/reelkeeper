package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestV3AcceptanceDriveHandoff(t *testing.T) {
	single := v3Torrent("2160p", 2)
	fallback := v3Torrent("1080p", 5)
	f := newV3Run(t, false, single, fallback)
	f.rules(t, v3Rules("pan, bt", "1080p"))
	f.follow(t, 2, 3)
	f.deliver(t, "baidu", 3, "720p", "720p")
	f.deliver(t, "aliyun", 2, "1080p", "1080p")
	want := map[string]string{
		"Harbor Lights S02E02.4K.mp4":    f.deliver(t, "baidu", 2, "2160p", "2160p"),
		"Harbor Lights S02E03.1080p.mp4": f.deliver(t, "quark", 3, "2160p", "1080p"),
	}
	f.plan(t, 2, 3)
	f.until(t, map[int]registry.JobState{2: registry.JobVerifying, 3: registry.JobVerifying})
	f.open(t, "b")
	f.sync(t)
	f.recover(t)
	f.untilIngest(t, 2, registry.IngestPrepared)
	f.library(t, nil, 0)
	f.open(t, "b")
	f.sync(t)
	f.recover(t)
	f.recover(t)
	f.plan(t)
	f.library(t, want, 2)

	f.episode(t, 4, strPtr("20240102"))
	want["Harbor Lights S02E04.1080p.mp4"] = f.deliver(t, "aliyun", 4, "1080p", "1080p")
	f.plan(t, 4)
	f.until(t, map[int]registry.JobState{2: registry.JobCompleted, 3: registry.JobCompleted, 4: registry.JobCompleted})
	f.library(t, want, 3)
	if len(f.index.counts())+len(f.a.counts())+len(f.b.counts()) != 0 {
		t.Fatal("drive-first handoff also contacted BT")
	}

	f.episode(t, 5, strPtr("20240103"))
	f.deliver(t, "quark", 5, "1080p", "bad-frame")
	f.plan(t, 5)
	done := f.until(t, map[int]registry.JobState{2: registry.JobCompleted, 3: registry.JobCompleted, 4: registry.JobCompleted, 5: registry.JobWaiting})
	if derefString(done[5].WaitReason) != "verification" || derefString(done[5].ResumeState) != "searching" {
		t.Fatalf("bad frame retry at %s", derefString(done[5].WaitReason))
	}
	var rejected registry.DownloadAttempt
	var saved registry.DeliveryStep
	for ep, drive := range map[int]string{2: "baidu", 3: "quark", 4: "aliyun", 5: "quark"} {
		a, l := f.attempt(t, done[ep])
		receipt, err := f.stack.store.DeliveryStep(f.ctx, a.ID, registry.DeliveryFetch)
		if err != nil || receipt.State != registry.SubmissionConfirmed || receipt.ReceiptRef == "" ||
			a.SubmitCount != 1 || a.DownloaderKind != "pan" || a.DownloaderInstanceID != drive || (l.ArtifactID != nil) != (ep != 5) {
			t.Fatalf("E%d unexpected delivery: %s count=%d receipt=%s err=%v", ep, a.DownloaderInstanceID, a.SubmitCount, receipt.State, err)
		}
		if ep == 5 {
			if l.State != registry.AttemptEpisodeRejected || derefString(l.ErrorClass) != "verification" {
				t.Fatal("missing bad-frame rejection")
			}
			rejected, saved = a, receipt
		}
		t.Logf("S02E%02d job=%d attempt=%d drive=%s fetch=%s state=%s", ep, done[ep].ID, a.ID, drive, receipt.State, done[ep].State)
	}
	f.library(t, want, 3)
	f.recover(t)
	f.plan(t)
	f.until(t, map[int]registry.JobState{2: registry.JobCompleted, 3: registry.JobCompleted, 4: registry.JobCompleted, 5: registry.JobDownloading})
	f.b.finish(t, fallback, 0)
	want["Harbor Lights S02E05.1080p.mp4"] = fallback.contents[0]
	completed := f.until(t, map[int]registry.JobState{2: registry.JobCompleted, 3: registry.JobCompleted, 4: registry.JobCompleted, 5: registry.JobCompleted})
	f.library(t, want, 4)
	attempts, err := f.stack.store.ListAttempts(f.ctx, done[5].ID)
	if err != nil || completed[5].ID != done[5].ID || completed[5].AttemptNo != 2 || len(attempts) != 2 ||
		attempts[1].ID != rejected.ID || attempts[0].DownloaderKind != "bt" || attempts[0].DownloaderInstanceID != "b" ||
		attempts[0].SubmitCount != 1 || derefString(attempts[0].ExternalID) != fallback.hash || len(f.a.counts()) != 0 || f.b.counts()["torrents/add"] != 1 {
		t.Fatalf("unexpected fallback: attempts=%d adds=%d err=%v", len(attempts), f.b.counts()["torrents/add"], err)
	}
	if receipt, err := f.stack.store.DeliveryStep(f.ctx, rejected.ID, registry.DeliveryFetch); err != nil || receipt != saved {
		t.Fatal("lost original fetch receipt", err)
	}
	f.noSecrets(t)
}

func TestV3AcceptanceStrictQuality(t *testing.T) {
	f := newV3Run(t, false)
	f.rules(t, v3Rules("pan", "2160p"))
	f.follow(t, 2, 3)
	f.deliver(t, "baidu", 2, "1080p", "1080p")
	f.deliver(t, "quark", 3, "2160p", "1080p")
	f.plan(t, 2, 3)
	jobs := f.until(t, map[int]registry.JobState{2: registry.JobWaiting, 3: registry.JobVerifying})
	if jobs[2].AttemptNo != 0 || derefString(jobs[2].WaitReason) != "delivery_policy" || jobs[3].MinQuality != "2160p" {
		t.Fatalf("strict 4K: E02 attempts=%d wait=%s E03 minimum=%s",
			jobs[2].AttemptNo, derefString(jobs[2].WaitReason), jobs[3].MinQuality)
	}
	f.advance(t)
	rejected := f.jobs(t)[3]
	first, ledger := f.attempt(t, rejected)
	if rejected.State != registry.JobWaiting || derefString(rejected.WaitReason) != "verification" || first.SubmitCount != 1 ||
		ledger.State != registry.AttemptEpisodeRejected || ledger.MeasuredQuality != "1080p" || ledger.ArtifactID != nil {
		t.Fatal("the 1080p file advertised as 4K was not rejected")
	}
	for range 6 {
		f.plan(t)
		f.advance(t)
	}
	waiting := f.jobs(t)[3]
	if waiting.ID != jobs[3].ID || waiting.AttemptNo != 1 || derefString(waiting.WaitReason) != "delivery_policy" {
		t.Fatal("repeated the same rejected version or lost the reason")
	}
	f.library(t, nil, 0)
	replacement := f.deliver(t, "aliyun", 3, "2160p", "2160p")
	done := f.until(t, map[int]registry.JobState{2: registry.JobWaiting, 3: registry.JobCompleted})
	if done[3].ID != jobs[3].ID || done[3].AttemptNo != 2 || done[2].AttemptNo != 0 {
		t.Fatal("a new 4K file did not resume just E03")
	}
	f.library(t, map[string]string{"Harbor Lights S02E03.4K.mp4": replacement}, 1)
}

func TestV3AcceptanceTightenBeforePublish(t *testing.T) {
	f := newV3Run(t, false)
	f.rules(t, v3Rules("pan", "1080p"))
	f.follow(t, 3)
	body := f.deliver(t, "aliyun", 3, "1080p", "1080p")
	f.plan(t, 3)
	f.untilIngest(t, 1, registry.IngestPrepared)
	f.rules(t, v3Rules("pan", "2160p"))
	f.open(t, "b")
	f.sync(t)
	f.recover(t)
	job := f.jobs(t)[3]
	ingests, err := f.stack.store.ListIngests(f.ctx, store.IngestFilter{})
	if err != nil || len(ingests) != 1 || ingests[0].State != registry.IngestPrepared ||
		job.State != registry.JobWaiting || derefString(job.WaitReason) != "quality_policy_changed" {
		t.Fatalf("tightened minimum: state=%s wait=%s ingests=%d err=%v", job.State, derefString(job.WaitReason), len(ingests), err)
	}
	if filepath.Dir(filepath.Dir(ingests[0].StagingPath)) != filepath.Join(filepath.Dir(f.media), ".rk-staging") {
		t.Fatal("delivery was staged outside the media mount")
	}
	if got, err := os.ReadFile(ingests[0].StagingPath); err != nil || string(got) != body {
		t.Fatal("missing staged bytes after quality hold", err)
	}
	f.library(t, nil, 0)
}
