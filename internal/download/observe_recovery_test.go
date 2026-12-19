package download

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/mediaprobe"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
)

func TestObservationWithdrawsOnlyDisallowedFiles(t *testing.T) {
	for _, kind := range []string{"exclude", "withdraw", "route"} {
		t.Run(kind, func(t *testing.T) {
			f, a := packFixture(t)
			h := a.addPack(t, f, "A", 11, 14)
			ids := packJobs(t, f, 12, 13)
			packStep(t, f, ids, 0)
			packStep(t, f, ids, 0)
			want := []int{13}
			var err error
			switch kind {
			case "exclude":
				_, _, err = f.st.AddExclusion(f.ctx, registry.LocalSaveExclusion{TMDBID: 101, MediaType: "tv", Season: intPtr(1), Episode: intPtr(12), Reason: "owner"})
			case "withdraw":
				_, _, err = f.st.AddWithdrawal(f.ctx, registry.Withdrawal{TMDBID: 101, Scope: "episode", Season: intPtr(1), Episode: intPtr(12)})
			case "route":
				f.policy.decisions[101] = rules.RouteDecision{Action: rules.ActionStream}
				want = nil
			}
			if err != nil {
				t.Fatal(err)
			}
			j := packStep(t, f, ids, 0)
			if j.State != registry.JobFailed || j.ErrorClass == nil || *j.ErrorClass != "authorization" || !slices.Equal(a.selected(h), want) || a.starts != 1 {
				t.Fatalf("E12=%s selected=%v starts=%d", j.State, a.selected(h), a.starts)
			}
			sibling := packStep(t, f, ids, 1)
			if kind == "route" && (sibling.State != registry.JobFailed || a.stops != 1) || kind != "route" && (sibling.State != registry.JobDownloading || a.stops != 0) {
				t.Fatalf("E13=%s stopped=%d", sibling.State, a.stops)
			}
		})
	}
}

func TestSelectedEpisodeWaitsForFilesAndTools(t *testing.T) {
	for _, issue := range []string{"moving", "moved before verify", "tool missing", "tool unusable", "broken link"} {
		t.Run(issue, func(t *testing.T) {
			f, a := packFixture(t)
			h := a.addPack(t, f, "A", 10, 12)
			ids := packJobs(t, f, 12)
			packStep(t, f, ids, 0)
			packStep(t, f, ids, 0)
			file := &a.fileMap[h][0]
			file.Progress = 1
			name := filepath.Join(f.savePath, file.Name)
			before := registry.JobDownloading
			why := "file_not_ready"
			if issue != "moving" && issue != "broken link" {
				if j := packStep(t, f, ids, 0); j.State != registry.JobVerifying {
					t.Fatal(j.State)
				}
				before = registry.JobVerifying
			}
			restore := func() {}
			switch issue {
			case "moving", "moved before verify", "broken link":
				tmp := filepath.Join(f.root, "not-ready")
				if err := os.Rename(name, tmp); err != nil {
					t.Fatal(err)
				}
				if issue == "broken link" {
					if err := os.Symlink(filepath.Join(f.root, "absent"), name); err != nil {
						t.Fatal(err)
					}
					if j := packStep(t, f, ids, 0); j.State != registry.JobFailed {
						t.Fatalf("unsafe path: %s", j.State)
					}
					return
				}
				restore = func() {
					if err := os.Rename(tmp, name); err != nil {
						t.Fatal(err)
					}
				}
			case "tool missing", "tool unusable":
				why = "verifier_unavailable"
				class := mediaprobe.ClassToolMissing
				if issue == "tool unusable" {
					class = mediaprobe.ClassToolUnusable
				}
				f.verifier.err = &mediaprobe.Error{Class: class}
				restore = func() { f.verifier.err = nil }
			}
			j := packStep(t, f, ids, 0)
			if j.State != registry.JobWaiting || j.ResumeState == nil || *j.ResumeState != string(before) || j.WaitReason == nil || *j.WaitReason != why || j.NextAttemptAt == nil {
				t.Fatalf("not resumable: %s %v", j.State, j.WaitReason)
			}
			if ledger := upgradeLedger(t, f, 1); ledger.State != registry.AttemptEpisodePlanned || !slices.Equal(a.selected(h), []int{12}) {
				t.Fatalf("discarded valid file: %+v", ledger)
			}
			restore()
			next := time.Unix(*j.NextAttemptAt, 0)
			f.cfg.Now = func() time.Time { return next }
			for i := 0; i < 9 && j.State != registry.JobCompleted; i++ {
				j = packStep(t, f, ids, 0)
			}
			if j.State != registry.JobCompleted || a.submit != 1 || a.search != 1 || a.starts != 1 {
				t.Fatalf("state=%s submits=%d searches=%d starts=%d", j.State, a.submit, a.search, a.starts)
			}
		})
	}
}

func TestDamagedEpisodeRejectedAcrossNewJobs(t *testing.T) {
	f, a := packFixture(t)
	h := a.addPack(t, f, "A", 11, 14)
	f.policy.cfg.MaxAttempts = 1
	ids := packJobs(t, f, 12)
	packStep(t, f, ids, 0)
	packStep(t, f, ids, 0)
	a.fileMap[h][2].Progress = 1
	packStep(t, f, ids, 0)
	f.verifier.err = &mediaprobe.Error{Class: mediaprobe.ClassTruncated}
	if j := packStep(t, f, ids, 0); j.State != registry.JobFailed {
		t.Fatal(j.State)
	}
	req := ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{12, 13}, DryRun: true}
	preview, err := f.runner(t).PlanEpisodes(f.ctx, f.now, req)
	if err != nil || len(preview.Candidates) != 1 || !slices.Equal(preview.Candidates[0].Selected, []int{13}) || preview.Candidates[0].Reasons[12] != "verification_failed" {
		t.Fatalf("damaged E12 must not exclude E13: %+v %v", preview.Candidates, err)
	}
}
