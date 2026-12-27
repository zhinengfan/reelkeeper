package download

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/mediaprobe"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestBTReplanChecksBothMeasuredDimensions(t *testing.T) {
	f := newFixture(t)
	setQuality(f, "2160p", "1080p")
	f.policy.cfg.MaxAttempts = 1
	f.adapter.fileMap[f.adapter.candidates[0].ExternalID][0].Index = -1
	f.verifier.verification.Width, f.verifier.verification.Height = 1280, 720
	f.plan(t)
	f.runUntil(t, f.runner(t), registry.JobFailed, 6)
	rejected := upgradeLedger(t, f, 1)
	if rejected.State != registry.AttemptEpisodeRejected || rejected.SourceFileIndex == nil || *rejected.SourceFileIndex != -1 ||
		rejected.MeasuredWidth != 1280 || rejected.MeasuredHeight != 720 {
		t.Fatal("missing single-file rejection evidence")
	}

	r := f.reopen(t)
	setQuality(f, "1080p", "720p")
	for _, floor := range [][2]int{{1281, 720}, {1280, 721}, {1280, 720}} {
		f.policy.cfg.Verify.MinWidth, f.policy.cfg.Verify.MinHeight = floor[0], floor[1]
		preview, err := r.PlanEpisodeDryRun(f.ctx, f.now, 101, 1, 1)
		want := floor == [2]int{1280, 720}
		if err != nil || len(preview.Candidates) != 1 || preview.Candidates[0].Eligible != want {
			t.Fatalf("floor %v: want eligible=%t, got %+v, err=%v", floor, want, preview.Candidates, err)
		}
	}
	f.plan(t)
	runUpgradeTo(t, f, "completed")
	file := upgradeLedger(t, f, 2)
	if file.State != registry.AttemptEpisodeRegistered || file.MeasuredQuality != "720p" || f.verifier.calls != 2 || f.adapter.submit != 1 {
		t.Fatal("relaxed floor did not reverify and register the existing BT file")
	}
}

func TestBTBadFrameExcludesOnlyTheMatchingFile(t *testing.T) {
	f, a := packFixture(t)
	f.policy.cfg.MaxAttempts = 1
	hash := a.addPack(t, f, "A", 11, 13)
	ids := packJobs(t, f, 12)
	f.runUntil(t, f.runner(t), registry.JobDownloading, 3)
	a.fileMap[hash][1].Progress = 1
	f.verifier.err = &mediaprobe.Error{Class: mediaprobe.ClassDecodeFailed}
	f.runUntil(t, f.runner(t), registry.JobFailed, 3)
	if len(a.selected(hash)) != 0 {
		t.Fatal("failed file still selected")
	}

	f.verifier.err = nil
	r := f.reopen(t)
	setQuality(f, "1080p", "720p")
	req := ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{12, 13}, DryRun: true}
	preview, err := r.PlanEpisodes(f.ctx, f.now, req)
	if err != nil || len(preview.Candidates) != 1 || !slices.Equal(preview.Candidates[0].Selected, []int{13}) || preview.Candidates[0].Reasons[12] != "verification_failed" {
		t.Fatalf("expected only the healthy sibling, got %+v, err=%v", preview.Candidates, err)
	}
	if err := f.st.CreateTitle(f.ctx, &registry.Title{TMDBID: 102, MediaType: "tv", NameEN: stringPtr("Test Show"), State: registry.StateAvailable}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.UpsertEpisode(f.ctx, &registry.Episode{TMDBID: 102, Season: 1, Episode: 12, AirDate: stringPtr("20200101")}); err != nil {
		t.Fatal(err)
	}
	other, err := r.PlanEpisodeDryRun(f.ctx, f.now, 102, 1, 12)
	if err != nil || len(other.Candidates) != 1 || !other.Candidates[0].Eligible {
		t.Fatal("a different title inherited the rejection", err)
	}

	req.Episodes, req.Torrent, req.DryRun = []int{12}, a.candidates[0].Payload, false
	if _, err := r.PlanEpisodes(f.ctx, f.now, req); err == nil {
		t.Fatal("manual recheck bypassed import consent")
	}
	req.AcceptUnknownSeeders = true
	batch, err := r.PlanEpisodes(f.ctx, f.now, req)
	if err != nil || len(batch.Plans) != 1 || !batch.Plans[0].Created || batch.Plans[0].Job.ID == ids[0] {
		t.Fatal("explicit import did not authorize a new check", err)
	}
	runUpgradeTo(t, f, "ingesting")
	checked, err := f.st.GetJob(f.ctx, batch.Plans[0].Job.ID)
	if err != nil || checked.State != registry.JobIngesting || a.submit != 1 || f.verifier.calls != 2 || !slices.Equal(a.selected(hash), []int{12}) {
		t.Fatalf("adds=%d checks=%d selected=%v err=%v", a.submit, f.verifier.calls, a.selected(hash), err)
	}
	if _, err := r.Cancel(f.ctx, checked.ID, checked.Version); err != nil {
		t.Fatal(err)
	}
	rechecked, err := f.reopen(t).PlanEpisodeDryRun(f.ctx, f.now, 101, 1, 12)
	if err != nil || len(rechecked.Candidates) != 1 || !rechecked.Candidates[0].Eligible {
		t.Fatal("an older rejection hid a successful manual recheck", err)
	}
	if original := upgradeLedger(t, f, 1); original.State != registry.AttemptEpisodeRejected || strValue(original.ErrorClass) != "invalid_media" {
		t.Fatal("the successful recheck erased the original failure")
	}
}

func TestBTInconclusiveProbeKeepsOriginalFile(t *testing.T) {
	for name, failure := range map[string]*mediaprobe.Error{
		"malformed probe": {Class: mediaprobe.ClassProbeMalformed},
		"timeout":         {Class: mediaprobe.ClassDecodeFailed, Err: context.DeadlineExceeded},
		"signal":          {Class: mediaprobe.ClassDecodeFailed, Err: &exec.ExitError{}},
		"cannot start":    {Class: mediaprobe.ClassDecodeFailed, Err: &os.PathError{Op: "fork/exec", Err: os.ErrPermission}},
	} {
		t.Run(name, func(t *testing.T) {
			f := driveFixture(t, "quark", "bt", "pan")
			handoffFixture(t, f.cfg.Drives[0], "1080p")
			f.policy.cfg.MaxAttempts = 1
			f.verifier.err = failure
			f.plan(t)
			held := repeatedStepFailures(t, f, 8)
			file := upgradeLedger(t, f, 1)
			if strValue(held.WaitReason) != registry.VerificationReview || file.State != registry.AttemptEpisodePlanned || file.SHA256 == nil || f.verifier.calls != 1 {
				t.Fatalf("inconclusive verification lost the staged file: job=%s file=%s", held.State, file.State)
			}
			f.verifier.err = nil
			retryAfterReview(t, f, held)
			done := f.runUntil(t, f.reopen(t), registry.JobCompleted, 6)
			if done.ID != held.ID || done.AttemptNo != 1 || f.verifier.calls != 2 || f.adapter.submit != 1 || f.scan.count() != 1 {
				t.Fatal("manual retry changed the attempt or repeated the download")
			}
		})
	}
}

func TestBTReplanSkipsFileWithNoDecodedFrame(t *testing.T) {
	f := driveFixture(t, "quark", "bt", "pan")
	_, good := handoffFixture(t, f.cfg.Drives[0], "1080p")
	f.policy.cfg.MaxAttempts = 1
	f.verifier.verification.DecodedFrames = 0
	f.plan(t)
	f.runUntil(t, f.runner(t), registry.JobFailed, 6)

	f.verifier.verification.DecodedFrames = 1
	f.reopen(t)
	f.plan(t)
	runUpgradeTo(t, f, "completed")
	if f.verifier.calls != 2 || f.adapter.submit != 1 || upgradeBytes(t, f.finalPath) != string(good) {
		t.Fatal("the file with no decoded frame displaced a valid drive handoff")
	}
}

func TestBTReplanRequiresConclusiveFileEvidence(t *testing.T) {
	f := newFixture(t)
	f.policy.cfg.MaxAttempts = 1
	f.verifier.verification.Width, f.verifier.verification.Height = 1280, 720
	f.plan(t)
	f.runUntil(t, f.runner(t), registry.JobFailed, 6)
	original := upgradeLedger(t, f, 1)
	for name, change := range map[string]func(*registry.DownloadAttemptEpisode){
		"unknown reason": func(e *registry.DownloadAttemptEpisode) { e.ErrorClass = nil },
		"unknown pixels": func(e *registry.DownloadAttemptEpisode) { e.MeasuredWidth, e.MeasuredHeight = 0, 0 },
		"unbound file":   func(e *registry.DownloadAttemptEpisode) { e.SourceFileIndex = nil },
		"other path":     func(e *registry.DownloadAttemptEpisode) { e.SourceRelPath = stringPtr("another.mkv") },
		"other size":     func(e *registry.DownloadAttemptEpisode) { e.Bytes = int64Ptr(*e.Bytes + 1) },
	} {
		t.Run(name, func(t *testing.T) {
			row := original
			change(&row)
			if err := f.st.UpsertAttemptEpisode(f.ctx, row); err != nil {
				t.Fatal(err)
			}
			preview, err := f.runner(t).PlanEpisodeDryRun(f.ctx, f.now, 101, 1, 1)
			if err != nil || len(preview.Candidates) != 1 || !preview.Candidates[0].Eligible {
				t.Fatal("an ambiguous history entry excluded the file", err)
			}
		})
	}
}
