package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func driveFixture(t *testing.T, provider string, kinds ...string) *fixture {
	t.Helper()
	f := newFixture(t)
	f.policy.cfg.Kinds = kinds
	f.policy.decisions[101] = rules.RouteDecision{Action: rules.ActionDownload, Download: true, DownloadKinds: kinds, PreferredQuality: "2160p", MinQuality: "1080p"}
	if !slices.Contains(kinds, "bt") {
		f.cfg.Adapter = nil
		f.cfg.Category = ""
		f.cfg.SavePath = ""
	}
	for _, id := range []string{"north", "south"} {
		root := filepath.Join(f.root, id)
		if err := os.MkdirAll(filepath.Join(root, ".rk-ready"), 0700); err != nil {
			t.Fatal(err)
		}
		f.cfg.Drives = append(f.cfg.Drives, Drive{ID: id, Provider: provider, Identity: "account-" + id, Root: root})
	}
	return f
}

func handoffFixture(t *testing.T, d Drive, quality string) (string, []byte) {
	t.Helper()
	data := []byte("test-video-input-" + d.ID)
	return handoffBytes(t, d, quality, data), data
}

func handoffBytes(t *testing.T, d Drive, quality string, data []byte) string {
	t.Helper()
	name := "private S01E01 " + quality + ".mkv"
	file := filepath.Join(d.Root, name)
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	row := completion{DriveID: d.ID, TMDBID: 101, Season: 1, Episode: 1, File: name, Bytes: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256(data)), Quality: quality}
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(d.Root, ".rk-ready", "101-s1-e1.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	return file
}

func driveRun(t *testing.T, f *fixture, target registry.JobState) registry.DownloadJob {
	t.Helper()
	for i := 0; i < 15; i++ {
		jobs := f.jobs(t)
		if len(jobs) != 1 {
			t.Fatalf("jobs=%d", len(jobs))
		}
		j := jobs[0]
		if j.State == target {
			return j
		}
		if j.State == registry.JobWaiting || j.State.ClosesCoordinate() {
			t.Fatalf("unexpected %s %s %s", j.State, strValue(j.ErrorClass), strValue(j.ErrorDetail))
		}
		out, err := f.runner(t).RunDue(f.ctx, 1)
		if err != nil || len(out.Errors) > 0 {
			t.Fatalf("run %+v: %v", out, err)
		}
	}
	t.Fatalf("did not reach %s", target)
	return registry.DownloadJob{}
}

func strValue(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func TestDriveHandoffThroughPublication(t *testing.T) {
	for _, provider := range []string{"baidu", "quark", "aliyun"} {
		t.Run(provider, func(t *testing.T) {
			f := driveFixture(t, provider, "pan")
			strm := f.addStrm(t)
			handoffFixture(t, f.cfg.Drives[0], "720p")
			original, data := handoffFixture(t, f.cfg.Drives[1], "1080p")
			f.plan(t)
			j := driveRun(t, f, registry.JobCompleted)
			for file, want := range map[string][]byte{f.strmPath: strm, original: data, f.finalPath: data} {
				got, err := os.ReadFile(file)
				if err != nil || !bytes.Equal(got, want) {
					t.Fatalf("missing or changed %s: %v", filepath.Ext(file), err)
				}
			}
			if f.adapter.search+f.adapter.submit != 0 || f.scan.count() != 1 {
				t.Fatal("unexpected search, submission or scan")
			}
			a, err := f.runner(t).latestAttempt(f.ctx, j.ID)
			if err != nil || a.DownloaderKind != "pan" || a.DownloaderInstanceID != "south" || a.SubmitCount != 1 || strings.Contains(strValue(a.CandidateSnapshot), "private") || filepath.IsAbs(*a.PayloadRef) {
				t.Fatalf("attempt %+v %v", a, err)
			}
			receipt, err := f.st.DeliveryStep(f.ctx, a.ID, registry.DeliveryFetch)
			if err != nil || receipt.State != registry.SubmissionConfirmed || receipt.ReceiptRef == "" {
				t.Fatal(receipt, err)
			}
			if _, err := f.st.DeliveryStep(f.ctx, a.ID, registry.DeliveryTransfer); !errors.Is(err, store.ErrNotFound) {
				t.Fatal(err)
			}
			f.plan(t)
			for i := 0; i < 2; i++ {
				if report, err := f.runner(t).Recover(f.ctx); err != nil || len(report.Errors) != 0 {
					t.Fatal(report, err)
				}
			}
			if len(f.jobs(t)) != 1 || f.scan.count() != 1 {
				t.Fatal("repeated file or scan")
			}
		})
	}
}

func TestDriveSelectionAndFallback(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		kinds                   []string
		file, invalid, skip, bt bool
	}{
		{"drive_first", []string{"pan", "bt"}, true, false, false, false},
		{"bt_first", []string{"bt", "pan"}, true, false, false, true},
		{"empty_drive", []string{"pan", "bt"}, false, false, false, true},
		{"drive_changed", []string{"pan", "bt"}, true, true, false, false},
		{"allow_unavailable", []string{"pan", "bt"}, true, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := driveFixture(t, "quark", tc.kinds...)
			f.policy.cfg.SkipFailedSources = tc.skip
			if tc.file {
				file, _ := handoffFixture(t, f.cfg.Drives[1], "1080p")
				if tc.invalid {
					if err := os.Remove(file); err != nil {
						t.Fatal(err)
					}
				}
			}
			f.plan(t)
			if tc.invalid && !tc.skip {
				j := driveRun(t, f, registry.JobWaiting)
				if strValue(j.WaitReason) != "handoff_invalid" {
					t.Fatal("reason", strValue(j.WaitReason))
				}
			} else {
				driveRun(t, f, registry.JobCompleted)
			}
			if (f.adapter.submit == 1) != tc.bt || f.adapter.submit > 1 || !tc.bt && f.adapter.search != 0 {
				t.Fatalf("BT search=%d submit=%d", f.adapter.search, f.adapter.submit)
			}
		})
	}
}

func TestDriveAsSecondSource(t *testing.T) {
	for _, tc := range []struct {
		name          string
		partial, skip bool
		state         registry.JobState
	}{
		{"no_results", false, false, registry.JobCompleted},
		{"partial", true, false, registry.JobWaiting},
		{"skip_partial", true, true, registry.JobCompleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := driveFixture(t, "quark", "bt", "pan")
			f.adapter.candidates = nil
			if tc.partial {
				f.cfg.Indexer = tracedSearch{f.adapter}
			}
			f.policy.cfg.SkipFailedSources = tc.skip
			handoffFixture(t, f.cfg.Drives[0], "1080p")
			f.plan(t)
			job := driveRun(t, f, tc.state)
			attempts, err := f.st.ListAttempts(f.ctx, job.ID)
			if err != nil || f.adapter.search != 1 || f.adapter.submit != 0 {
				t.Fatal(err, f.adapter.search, f.adapter.submit)
			}
			if tc.state == registry.JobWaiting {
				if len(attempts) != 0 || strValue(job.WaitReason) != "no_candidate" {
					t.Fatal("incomplete BT search started a delivery")
				}
			} else if len(attempts) != 1 || attempts[0].Channel() != "pan" {
				t.Fatal("expected a single drive delivery", attempts)
			}
		})
	}
}

func TestDriveManualEvidence(t *testing.T) {
	f := driveFixture(t, "aliyun", "bt", "pan")
	d := f.cfg.Drives[1]
	req := ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{1}, File: "video.mkv", DriveID: d.ID, DryRun: true}
	if err := os.WriteFile(filepath.Join(d.Root, req.File), []byte("ready"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.sourcePath, filepath.Join(d.Root, "link.mkv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.savePath, filepath.Join(d.Root, "escape")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"evil S01E02.mkv", "evil S02E01.mkv", "evil S01E01E02.mkv", "evil S01E01-02.mkv", "sample.mkv", "x.strm", "../video.mkv", "./video.mkv", "video.mkv.part", "/video.mkv", ".part/video.mkv", "unfinished.tmp/video.mkv"} {
		if safeDeliveryName(bad, 1, 1) {
			t.Errorf("accepted %q", bad)
		}
	}
	for _, bad := range []string{"link.mkv", "escape/" + filepath.Base(f.sourcePath)} {
		other := req
		other.File = bad
		if _, err := f.runner(t).PlanEpisodes(f.ctx, f.now, other); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	batch, err := f.runner(t).PlanEpisodes(f.ctx, f.now, req)
	if err != nil || len(batch.Files) != 1 || len(f.jobs(t)) != 0 || f.adapter.search != 0 {
		t.Fatal(batch, err)
	}
	req.DryRun = false
	if _, err := f.runner(t).PlanEpisodes(f.ctx, f.now, req); err != nil {
		t.Fatal(err)
	}
	driveRun(t, f, registry.JobCompleted)
	if f.adapter.search+f.adapter.submit != 0 {
		t.Fatal("leaked into BT")
	}
}

func TestDriveBeforeAndAfterCopy(t *testing.T) {
	for _, mode := range []string{"different_account", "changed_file", "disk_full", "verified_copy_changed", "revoked"} {
		t.Run(mode, func(t *testing.T) {
			f := driveFixture(t, "baidu", "pan", "bt")
			source, data := handoffFixture(t, f.cfg.Drives[0], "1080p")
			f.plan(t)
			j := driveRun(t, f, registry.JobDownloading)
			expected := registry.JobWaiting
			switch mode {
			case "different_account":
				f.cfg.Drives[0].Identity = "new-account"
			case "changed_file":
				if err := os.WriteFile(source, bytes.Repeat([]byte{'x'}, len(data)), 0600); err != nil {
					t.Fatal(err)
				}
			case "disk_full":
				f.cfg.Capacity = fakeCapacity{}
			case "verified_copy_changed":
				j = driveRun(t, f, registry.JobVerifying)
				a, err := f.runner(t).latestAttempt(f.ctx, j.ID)
				if err != nil {
					t.Fatal(err)
				}
				staged := filepath.Join(f.stagingDir, fmt.Sprintf("job-%d-attempt-%d", j.ID, a.ID), "video.mkv")
				if err := os.WriteFile(staged, bytes.Repeat([]byte{'x'}, len(data)), 0600); err != nil {
					t.Fatal(err)
				}
			case "revoked":
				f.policy.decisions[101] = rules.RouteDecision{}
				expected = registry.JobFailed
			}
			driveRun(t, f, expected)
			if _, err := os.Stat(f.finalPath); !errors.Is(err, os.ErrNotExist) || f.adapter.submit != 0 || f.scan.count() > 0 {
				t.Fatal("published or switched to BT", err)
			}
		})
	}
}

func TestDriveRestarts(t *testing.T) {
	for _, boundary := range []string{"delivery_reserved", "delivery_staged", "prepared", "published"} {
		t.Run(boundary, func(t *testing.T) {
			f := driveFixture(t, "baidu", "pan", "bt")
			handoffFixture(t, f.cfg.Drives[0], "1080p")
			hook := &faultHooks{boundary: boundary, err: context.Canceled}
			f.cfg.Hooks = hook
			f.plan(t)
			for i := 0; i < 12 && !hook.fired; i++ {
				if _, err := f.runner(t).RunDue(f.ctx, 1); err != nil {
					t.Fatal(err)
				}
			}
			if !hook.fired {
				t.Fatal("missed fault")
			}
			f.cfg.Hooks = nil
			f.cfg.Now = func() time.Time { return f.now.Add(time.Hour) }
			if report, err := f.runner(t).Recover(f.ctx); err != nil || len(report.Errors) > 0 {
				t.Fatal(report, err)
			}
			j := driveRun(t, f, registry.JobCompleted)
			attempts, err := f.st.ListAttempts(f.ctx, j.ID)
			if err != nil || len(attempts) != 1 || attempts[0].SubmitCount != 1 || f.scan.count() != 1 || f.adapter.submit != 0 {
				t.Fatal(attempts, err)
			}
		})
	}
}

func TestFNOSDeliveryAcceptsOnlyConfiguredCompletedFile(t *testing.T) {
	f := newFixture(t)
	marker := filepath.Join(f.root, "called")
	f.cfg.Adapter = fnosDriver(t, fmt.Sprintf("echo called > '%s'; exit 1", marker))
	f.cfg.Identity = "device"
	f.plan(t)
	if len(f.jobs(t)) != 0 {
		t.Fatal("unverified driver must not receive new automated jobs")
	}
	req := ManualRequest{Source: "bt", TMDBID: 101, Season: 1, Episodes: []int{1}, DriveID: "nas", File: filepath.Base(f.sourcePath)}
	denied := req
	denied.Source = "pan"
	if _, err := f.runner(t).PlanEpisodes(f.ctx, f.now, denied); err == nil {
		t.Fatal("BT file accepted as drive share")
	}
	bad := req
	bad.DriveID = "unregistered"
	if _, err := f.runner(t).PlanEpisodes(f.ctx, f.now, bad); err == nil {
		t.Fatal("unknown downloader accepted")
	}
	batch, err := f.runner(t).PlanEpisodes(f.ctx, f.now, req)
	if err != nil || len(batch.Plans) != 1 || !batch.Plans[0].Created {
		t.Fatal(batch, err)
	}
	j := driveRun(t, f, registry.JobCompleted)
	a, err := f.runner(t).latestAttempt(f.ctx, j.ID)
	if err != nil || a.DownloaderKind != registry.DeliveryBTFile || a.Channel() != "bt" || a.DownloaderInstanceID != "nas" {
		t.Fatalf("attempt %+v %v", a, err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("hand-off called external client")
	}
	old, err := os.ReadFile(f.sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(f.finalPath)
	if err != nil || !bytes.Equal(old, got) {
		t.Fatal("copy", err)
	}
}

type cancelDuringVerification struct{ cancel context.CancelFunc }

func (v cancelDuringVerification) Verify(ctx context.Context, path string, _ VerifyPolicy) (Verification, error) {
	v.cancel()
	return Verification{}, ctx.Err()
}

func TestDeliveryReloadDuringVerification(t *testing.T) {
	f := driveFixture(t, "baidu", "pan")
	original, data := handoffFixture(t, f.cfg.Drives[0], "1080p")
	f.plan(t)
	job := driveRun(t, f, registry.JobVerifying)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	r := f.runner(t)
	r.cfg.Verifier = cancelDuringVerification{cancel}
	if _, _, err := r.AdvanceJob(ctx, job.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted verification returned %v", err)
	}
	stage := filepath.Join(f.stagingDir, "job-1-attempt-1", "video.mkv")
	if got, err := os.ReadFile(stage); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("reload dropped confirmed receipt file: %v", err)
	}
	if err := os.Remove(original); err != nil {
		t.Fatal(err)
	}
	driveRun(t, f, registry.JobCompleted)
	a, err := f.st.ListAttempts(f.ctx, job.ID)
	if err != nil || len(a) != 1 || a[0].SubmitCount != 1 || f.scan.count() != 1 {
		t.Fatal(a, err)
	}
}
