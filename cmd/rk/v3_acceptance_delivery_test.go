package main

import (
	"os"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestV3AcceptanceDriveHandoff(t *testing.T) {
	single := v3Torrent("2160p", 2)
	f := newV3Run(t, false, single)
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
	f.episode(t, 5, strPtr("20240103"))
	want["Harbor Lights S02E04.1080p.mp4"] = f.deliver(t, "aliyun", 4, "1080p", "1080p")
	f.deliver(t, "quark", 5, "1080p", "bad-frame")
	f.plan(t, 4, 5)
	done := f.until(t, map[int]registry.JobState{2: registry.JobCompleted, 3: registry.JobCompleted, 4: registry.JobCompleted, 5: registry.JobFailed})
	if derefString(done[5].ErrorClass) != "verification" {
		t.Fatalf("bad frame failed at %s", derefString(done[5].ErrorClass))
	}
	for ep, drive := range map[int]string{2: "baidu", 3: "quark", 4: "aliyun", 5: "quark"} {
		a, l := f.attempt(t, done[ep])
		receipt, err := f.stack.store.DeliveryStep(f.ctx, a.ID, registry.DeliveryFetch)
		if err != nil || receipt.State != registry.SubmissionConfirmed || receipt.ReceiptRef == "" ||
			a.SubmitCount != 1 || a.DownloaderKind != "pan" || a.DownloaderInstanceID != drive || (l.ArtifactID != nil) != (ep != 5) {
			t.Fatalf("E%d unexpected delivery: %s count=%d receipt=%s err=%v", ep, a.DownloaderInstanceID, a.SubmitCount, receipt.State, err)
		}
		t.Logf("S02E%02d job=%d attempt=%d drive=%s fetch=%s state=%s", ep, done[ep].ID, a.ID, drive, receipt.State, done[ep].State)
	}
	f.library(t, want, 3)
	if len(f.index.counts())+len(f.a.counts())+len(f.b.counts()) != 0 {
		t.Fatal("drive-first handoff also contacted BT")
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
	jobs := f.until(t, map[int]registry.JobState{2: registry.JobWaiting, 3: registry.JobFailed})
	if jobs[2].AttemptNo != 0 || derefString(jobs[2].WaitReason) != "delivery_policy" ||
		derefString(jobs[3].ErrorClass) != "verification" || jobs[3].MinQuality != "2160p" {
		t.Fatalf("strict 4K: E02 attempts=%d wait=%s E03 minimum=%s failure=%s",
			jobs[2].AttemptNo, derefString(jobs[2].WaitReason), jobs[3].MinQuality, derefString(jobs[3].ErrorClass))
	}
	f.library(t, nil, 0)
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
	if got, err := os.ReadFile(ingests[0].StagingPath); err != nil || string(got) != body {
		t.Fatal("missing staged bytes after quality hold", err)
	}
	f.library(t, nil, 0)
}
