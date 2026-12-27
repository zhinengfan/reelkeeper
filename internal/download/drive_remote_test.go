package download

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/source/drive"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

const remoteBytes = "only the selected episode"

type testDriveClient struct {
	files                                            []drive.OfficialFile
	search, listed, sent, checked, fetches, inspects int
	transferError, fetchError                        error
	lost                                             bool
	fetched                                          drive.OfficialFetch
}

func (c *testDriveClient) Manifest(_ context.Context, s drive.OfficialShare) ([]drive.OfficialFile, error) {
	c.listed++
	if s.Password != "demo-pass" {
		return nil, drive.ErrOfficialAuth
	}
	return c.files, nil
}
func (*testDriveClient) SelectionRef(files []drive.OfficialFile) string {
	data, _ := json.Marshal(files)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}
func (c *testDriveClient) Transfer(_ context.Context, _ drive.OfficialShare, files []drive.OfficialFile, approved string) (drive.OfficialTransfer, error) {
	c.sent++
	out := drive.OfficialTransfer{State: drive.NotSent, Selection: approved}
	if len(files) != 1 || files[0].ID != "wanted" || approved != c.SelectionRef(files) {
		return out, drive.ErrOfficialConsent
	}
	if c.transferError != nil {
		return out, c.transferError
	}
	out.State = drive.Unknown
	if c.lost {
		return out, context.DeadlineExceeded
	}
	out.State, out.TaskID = drive.Confirmed, "private-transfer-id"
	return out, nil
}
func (c *testDriveClient) InspectTransfer(_ context.Context, files []drive.OfficialFile, r drive.OfficialTransfer) ([]drive.OfficialTarget, error) {
	c.checked++
	if r.TaskID != "private-transfer-id" || r.Selection != c.SelectionRef(files) {
		return nil, drive.ErrOfficialPending
	}
	f := files[0]
	return []drive.OfficialTarget{{ID: "target", SourceRef: f.Ref, Name: f.Name, Version: f.Version, Size: f.Size, Ref: strings.Repeat("c", 64)}}, nil
}
func (c *testDriveClient) Fetch(_ context.Context, v drive.OfficialTarget, dir string) (drive.OfficialFetch, error) {
	c.fetches++
	if c.fetchError != nil {
		return drive.OfficialFetch{State: drive.Unknown}, c.fetchError
	}
	if err := os.Mkdir(filepath.Join(dir, v.Ref), 0700); err != nil {
		return drive.OfficialFetch{}, err
	}
	rel := filepath.Join(v.Ref, v.Name)
	if err := os.WriteFile(filepath.Join(dir, rel), []byte(remoteBytes), 0600); err != nil {
		return drive.OfficialFetch{}, err
	}
	c.fetched = drive.OfficialFetch{State: drive.Confirmed, RelativePath: rel, Size: int64(len(remoteBytes)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(remoteBytes)))}
	return c.fetched, nil
}
func (c *testDriveClient) InspectFetch(context.Context, drive.OfficialTarget, string) (drive.OfficialFetch, error) {
	c.inspects++
	if c.fetched.State != drive.Confirmed {
		return drive.OfficialFetch{State: drive.Unknown}, drive.ErrOfficialStage
	}
	return c.fetched, nil
}

func remoteFixture(t *testing.T, provider string) (*fixture, *testDriveClient, Share) {
	t.Helper()
	f := driveFixture(t, provider, "pan", "bt")
	c := &testDriveClient{}
	for id, name := range map[string]string{
		"movie": "其他 S01E01 2160p.mkv", "date": "测试剧 2010 S01E01 2160p.mkv", "sample": "测试剧 S01E01 sample 2160p.mkv",
		"next": "测试剧 S01E02 2160p.mkv", "multi": "测试剧 S01E01E02 2160p.mkv", "vague": "测试剧 01 2160p.mkv",
		"wanted": "测试剧 S01E01 1080p.mkv",
	} {
		c.files = append(c.files, drive.OfficialFile{ID: id, Name: name, Size: int64(len(remoteBytes)), Version: "v1", Ref: fmt.Sprintf("%x", sha256.Sum256([]byte(id)))})
	}
	f.cfg.Drives[1].Official = true
	f.cfg.Drives[1].Root = ""
	f.cfg.Drives[1].Client = c
	share := Share{Provider: provider, URL: "https://share.invalid/s/private-id", Password: "demo-pass"}
	f.cfg.SearchShares = func(_ context.Context, title, _ string) (SharePage, error) {
		c.search++
		if title != "测试剧" {
			return SharePage{}, errors.New("wrong title")
		}
		return SharePage{Shares: []Share{share}}, nil
	}
	return f, c, share
}

func TestRemoteDriveRestarts(t *testing.T) {
	for _, provider := range []string{"baidu", "quark"} {
		for _, boundary := range []string{"delivery_reserved", "transfer_accepted", "transfer_confirmed", "fetch_returned", "fetch_confirmed", "published"} {
			t.Run(provider+"/"+boundary, func(t *testing.T) {
				f, c, _ := remoteFixture(t, provider)
				hook := &faultHooks{boundary: boundary, err: context.Canceled}
				f.cfg.Hooks = hook
				f.plan(t)
				for i := 0; i < 14 && !hook.fired; i++ {
					report, err := f.runner(t).RunDue(f.ctx, 1)
					if err != nil {
						t.Fatal(report, err)
					}
				}
				if !hook.fired {
					t.Fatalf("boundary missing, job=%+v counts=%d/%d", f.jobs(t), c.sent, c.fetches)
				}
				f.cfg.Hooks = nil
				if report, err := f.runner(t).Recover(f.ctx); err != nil || len(report.Errors) > 0 {
					t.Fatal(report, err)
				}
				j := driveRun(t, f, registry.JobCompleted)
				a, err := f.runner(t).latestAttempt(f.ctx, j.ID)
				if err != nil || a.DownloaderInstanceID != "south" || a.SubmitCount != 2 || c.search != 1 || c.listed != 1 || c.sent != 1 || c.fetches != 1 || f.adapter.submit+f.adapter.search != 0 || f.scan.count() != 1 {
					t.Fatal(err, a, c.sent, c.fetches, c.search, c.listed)
				}
				data, _ := os.ReadFile(f.finalPath)
				if string(data) != remoteBytes {
					t.Fatal("wrong file")
				}
				public, _ := json.Marshal([]any{j, a})
				for _, key := range []string{"demo-pass", "private-id", "private-transfer-id", "wanted"} {
					if strings.Contains(string(public), key) {
						t.Fatal("private input in registry")
					}
				}
				for _, phase := range []string{registry.DeliveryTransfer, registry.DeliveryFetch} {
					step, err := f.st.DeliveryStep(f.ctx, a.ID, phase)
					if err != nil || step.State != registry.SubmissionConfirmed || step.ReceiptRef == "" {
						t.Fatal(step, err)
					}
				}
			})
		}
	}
}

func TestRemoteDriveManualSelection(t *testing.T) {
	f, c, share := remoteFixture(t, "quark")
	ref, err := KeepShare(f.ctx, f.runner(t).cfg.Payloads, share)
	if err != nil {
		t.Fatal(err)
	}
	req := ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{1}, Source: "pan", DriveID: "south", ShareRef: strings.TrimPrefix(ref, "share:"), DryRun: true}
	if _, err := f.runner(t).PlanEpisodes(f.ctx, f.now, req); err != nil || c.listed != 0 || c.search != 0 || len(f.jobs(t)) != 0 {
		t.Fatal(err)
	}
	req.DryRun = false
	if _, err := f.runner(t).PlanEpisodes(f.ctx, f.now, req); err != nil {
		t.Fatal(err)
	}
	handoffFixture(t, f.cfg.Drives[0], "2160p")
	driveRun(t, f, registry.JobCompleted)
	if c.search != 0 || c.sent != 1 || c.fetches != 1 {
		t.Fatal("manual selection not respected")
	}
}

func TestRemoteDriveFallback(t *testing.T) {
	for _, tc := range []struct {
		name, file, wait string
		timeout, skip    bool
		revokeBT         bool
	}{
		{name: "wrong_episode", file: "测试剧 S01E02 1080p.mkv"},
		{name: "below_minimum", file: "测试剧 S01E01 720p.mkv"},
		{name: "bt_revoked_during_lookup", file: "测试剧 S01E01 720p.mkv", revokeBT: true, skip: true, wait: "delivery_policy"},
		{name: "timeout", timeout: true, wait: "drive_search_failed"},
		{name: "skip_timeout", timeout: true, skip: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c, _ := remoteFixture(t, "quark")
			f.policy.cfg.SkipFailedSources = tc.skip
			if tc.timeout {
				f.cfg.SearchShares = func(context.Context, string, string) (SharePage, error) {
					c.search++
					return SharePage{}, context.DeadlineExceeded
				}
			} else {
				for i := range c.files {
					if c.files[i].ID == "wanted" {
						c.files[i].Name = tc.file
					}
				}
			}
			f.plan(t)
			if tc.revokeBT {
				search := f.cfg.SearchShares
				f.cfg.SearchShares = func(ctx context.Context, title, cursor string) (SharePage, error) {
					route := f.policy.decisions[101]
					route.DownloadKinds = []string{"pan"}
					f.policy.decisions[101] = route
					return search(ctx, title, cursor)
				}
			}
			target, wantBT := registry.JobCompleted, 1
			if tc.wait != "" {
				target, wantBT = registry.JobWaiting, 0
			}
			job := driveRun(t, f, target)
			if strValue(job.WaitReason) != tc.wait || c.search != 1 || c.sent+c.fetches != 0 || f.adapter.search != wantBT || f.adapter.submit != wantBT {
				t.Fatalf("wait=%q drive=%d/%d/%d BT=%d/%d", strValue(job.WaitReason), c.search, c.sent, c.fetches, f.adapter.search, f.adapter.submit)
			}
		})
	}
}

func TestCanceledDriveSearchNeverFallsBack(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state registry.JobState
		err   error
	}{
		{"context", registry.JobSearching, context.Canceled},
		{"job", registry.JobCanceled, store.ErrVersionConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c, _ := remoteFixture(t, "quark")
			f.policy.cfg.SkipFailedSources = true
			f.plan(t)
			job := driveRun(t, f, registry.JobSearching)
			ctx, cancel := context.WithCancel(f.ctx)
			defer cancel()
			f.cfg.SearchShares = func(context.Context, string, string) (SharePage, error) {
				if tc.name == "context" {
					cancel()
				} else if _, err := f.runner(t).Cancel(f.ctx, job.ID, job.Version); err != nil {
					t.Fatal(err)
				}
				return SharePage{}, context.Canceled
			}
			_, step, err := f.runner(t).AdvanceJob(ctx, job.ID)
			if !errors.Is(err, tc.err) || f.adapter.search+f.adapter.submit+c.sent != 0 || f.jobs(t)[0].State != tc.state {
				t.Fatal(step, err, f.adapter.search, f.adapter.submit, c.sent)
			}
		})
	}
}

func TestRemoteDriveHoldsUnknown(t *testing.T) {
	for _, boundary := range []string{"lost", "transfer_reserved", "interrupted_fetch"} {
		t.Run(boundary, func(t *testing.T) {
			f, c, _ := remoteFixture(t, "baidu")
			f.policy.cfg.SkipFailedSources = true
			f.policy.cfg.MaxAttempts = 3
			switch boundary {
			case "lost":
				c.lost = true
			case "interrupted_fetch":
				c.fetchError = context.DeadlineExceeded
			case "transfer_reserved":
				f.cfg.Hooks = &faultHooks{boundary: boundary, err: context.Canceled}
			}
			f.plan(t)
			now := f.now
			f.cfg.Now = func() time.Time { return now }
			for i := 0; i < 16; i++ {
				now = now.Add(time.Hour)
				if _, err := f.runner(t).RunDue(f.ctx, 1); err != nil {
					t.Fatal(err)
				}
				if _, err := f.runner(t).Recover(f.ctx); err != nil {
					t.Fatal(err)
				}
			}
			j := f.jobs(t)[0]
			if j.State != registry.JobFailed || !strings.HasSuffix(strValue(j.ErrorClass), "_unresolved") {
				t.Fatal(j.State, strValue(j.ErrorClass))
			}
			f.plan(t)
			ids, err := f.st.UnresolvedSubmissions(f.ctx, true)
			if err != nil || len(ids) != 1 || len(f.jobs(t)) != 1 || c.sent > 1 || c.fetches > 1 || c.inspects+c.checked > 8 || f.adapter.submit+f.adapter.search != 0 || f.scan.count() != 0 {
				t.Fatal(ids, err, c.sent, c.fetches, c.checked, c.inspects)
			}
			if boundary == "transfer_reserved" && c.sent != 0 {
				t.Fatal("resent without evidence")
			}
		})
	}
}

func TestRemoteDriveStopsBeforeSideEffects(t *testing.T) {
	for _, tc := range []struct{ mode, want string }{
		{"quota", "drive_quota"}, {"consent", "drive_confirmation"}, {"expired", "drive_authorization"},
		{"tied", "drive_ambiguous"}, {"partial", "drive_search_partial"}, {"unauthorized", "drive_unavailable"},
		{"version", "drive_evidence"}, {"revoked", ""}, {"capacity", ""},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f, c, _ := remoteFixture(t, "baidu")
			switch tc.mode {
			case "quota":
				c.transferError = drive.ErrOfficialQuota
			case "consent":
				c.transferError = drive.ErrOfficialConsent
			case "expired":
				c.transferError = drive.ErrOfficialAuth
			case "partial":
				f.cfg.SearchShares = func(context.Context, string, string) (SharePage, error) { return SharePage{Partial: true}, nil }
			case "unauthorized":
				f.cfg.Drives[1].Client = nil
			case "version", "tied":
				for i, v := range c.files {
					if v.ID != "wanted" {
						continue
					}
					if tc.mode == "version" {
						c.files[i].Version = ""
					} else {
						v.ID = "other"
						c.files = append(c.files, v)
					}
				}
			}
			f.plan(t)
			state := registry.JobWaiting
			if tc.mode == "revoked" || tc.mode == "capacity" {
				driveRun(t, f, registry.JobQueued)
				if tc.mode == "revoked" {
					f.policy.decisions[101] = rules.RouteDecision{}
					state = registry.JobFailed
				} else {
					f.cfg.Capacity = fakeCapacity{}
				}
			}
			j := driveRun(t, f, state)
			if tc.want != "" && strValue(j.WaitReason) != tc.want {
				t.Fatal(strValue(j.WaitReason))
			}
			if c.fetches+c.checked+f.adapter.submit+f.adapter.search+f.scan.count() != 0 || c.transferError == nil && c.sent != 0 {
				t.Fatal("unapproved action")
			}
		})
	}
}

func TestDirectoryOnlyShareRequiresHandoff(t *testing.T) {
	f, c, share := remoteFixture(t, "quark")
	share.Provider = "aliyun"
	r := f.runner(t)
	ref, err := KeepShare(f.ctx, r.cfg.Payloads, share)
	if err != nil {
		t.Fatal(err)
	}
	req := ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{1}, Source: "pan", ShareRef: strings.TrimPrefix(ref, "share:")}
	for _, dry := range []bool{true, false} {
		req.DryRun = dry
		if _, err := r.PlanEpisodes(f.ctx, f.now, req); !errors.Is(err, drive.ErrOfficialUnsupported) {
			t.Fatal("expected a directory handoff, not a corrupt record", err)
		}
	}
	if len(f.jobs(t)) != 0 || c.listed+c.search+c.sent+c.fetches != 0 {
		t.Fatal("directory handoff caused remote activity")
	}
}
