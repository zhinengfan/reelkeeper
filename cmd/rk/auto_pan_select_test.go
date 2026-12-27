package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/pipeline"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestAutoPlaybackIgnoresLegacySearchEvenWithSavePermission(t *testing.T) {
	for _, tc := range []struct {
		name, extra                string
		badSelection, defaultRules bool
	}{
		{name: "stream only", defaultRules: true, extra: "    save_root: /rk\n"},
		{name: "configured", extra: "    save_root: /rk\n"},
		{name: "incomplete transfer"},
		{name: "invalid manual search rules", extra: "    save_root: /rk\n", badSelection: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var requests atomic.Int32
			external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				io.WriteString(w, `{"code":0,"data":{"total":1,"merged_by_type":{"quark":[{"url":"https://drive.example/s/private","note":"示例剧 1080p"}]}}}`)
			}))
			defer external.Close()

			const id = 91201
			env := newFullSeasonEnv(t, "第1集", "第2集")
			env.addSite(t, fakeCMSSite{key: "demo", vodID: 1234, title: "示例剧", remarks: "更新至2集", episodes: 2})
			if !tc.defaultRules {
				env.setRules(t, `match:
  auto_accept_score: 0.85
routing:
  - when: {}
    action: download
    prefer: [pan, bt, cms]
download:
  auto: true
  kinds: [pan, bt]
`)
			}
			t.Setenv("RK_TEST_QAS", "fixture-only")
			t.Setenv("RK_TEST_INDEX", "fixture-only")
			env.sourcesExtra = fmt.Sprintf(`pan:
  - key: external
    provider: quark
    base: %[1]s
    mount_root: %[2]s
bt:
  - key: old
    url: %[1]s
    apikey_env: RK_TEST_INDEX
    downloader:
      kind: qbittorrent
      url: %[1]s
      category: tv
      save_path: %[3]s
transfer:
  qas:
    base: %[1]s
    token_env: RK_TEST_QAS
%[4]s`, external.URL, t.TempDir(), t.TempDir(), tc.extra)
			if tc.badSelection {
				if err := os.WriteFile(filepath.Join(env.dir, "selection.pan.yaml"), []byte("rules: ["), 0600); err != nil {
					t.Fatal(err)
				}
			}
			seedMatchedTitle(t, env.dir, id, "示例剧", 2024)
			stack := env.newStack(t, 0)
			if _, err := stack.store.CreateSaveIntent(ctx, registry.LocalSaveIntent{
				TMDBID: id, MediaType: "tv", Scope: registry.SaveScopeSeason, Season: intPtrCLI(1),
				Mode: registry.SaveModeOn, TargetQuality: "1080p",
			}); err != nil {
				t.Fatal(err)
			}
			job, err := stack.store.CreateJob(ctx, registry.DownloadJob{
				TMDBID: id, MediaType: "tv", Season: intPtrCLI(1), Episode: intPtrCLI(1),
				Authorization: registry.JobAuthorizationManual, TargetQuality: "1080p",
			})
			if err != nil {
				t.Fatal(err)
			}
			job, err = stack.store.TransitionJob(ctx, job.ID, job.Version, registry.JobSearching, registry.JobTransition{})
			if err != nil {
				t.Fatal(err)
			}
			report := env.runRound(t, stack)
			if got := requests.Load(); got != 0 {
				t.Errorf("automatic playback contacted a search, transfer or download service %d times", got)
			}
			if report.Failed != 0 || env.titleState(t, id) != registry.StateAvailable || len(env.strmFiles(t)) != 2 {
				t.Fatalf("CMS publication failed: %v, %v", report.ErrorMessages, env.warnings)
			}
			if env.searchCount("demo") == 0 {
				t.Fatal("CMS was not searched")
			}
			rows := env.sourceRows(t, id)
			if len(rows) != 2 {
				t.Fatalf("got %d sources, want two CMS episodes", len(rows))
			}
			for _, row := range rows {
				if row.Kind == nil || *row.Kind != "cms" || row.Locator == nil || *row.Locator != "demo|1234" {
					t.Fatal("automatic lookup recorded a non-CMS locator")
				}
			}
			jobs, err := stack.store.ListJobs(ctx, store.JobFilter{})
			if err != nil || len(jobs) != 1 || jobs[0].ID != job.ID || jobs[0].State != registry.JobSearching || jobs[0].Version != job.Version {
				t.Fatalf("automatic playback created or advanced a save job, jobs=%d err=%v", len(jobs), err)
			}
			warnings := strings.Join(env.warnings, " ")
			if !strings.Contains(warnings, "transfer.qas") || !strings.Contains(warnings, "drives") || strings.Contains(warnings, external.URL) {
				t.Fatalf("missing or unsafe migration hint: %v", env.warnings)
			}
		})
	}
}

type failingSavePlan struct {
	fakeDownloadOps
	err error
}

func (ops *failingSavePlan) Plan(context.Context, time.Time) (download.PlanReport, error) {
	ops.calls = append(ops.calls, "Plan")
	return download.PlanReport{}, ops.err
}

func TestAutoSavePlanFailureDoesNotInterruptCMS(t *testing.T) {
	const id = 91202
	env := newFullSeasonEnv(t, "第一集")
	env.addSite(t, fakeCMSSite{key: "demo", vodID: 1234, title: "示例剧", remarks: "更新至1集", episodes: 1})
	seedMatchedTitle(t, env.dir, id, "示例剧", 2024)
	stack := env.newStack(t, 0)
	ops := &failingSavePlan{err: errors.New("save plan unavailable")}
	stack.downloadRunner = ops
	stack.reports = &saveReports{}
	stack.reports.record(download.PlanReport{Created: []registry.DownloadJob{{TMDBID: id}}})

	report, err := stack.Run(context.Background(), pipeline.Options{MatchLimit: 20, AdvanceLimit: 50})
	if !errors.Is(err, ops.err) || report == nil || !strings.Contains(strings.Join(report.ErrorMessages, " "), ops.err.Error()) {
		t.Fatalf("missing failure in round report: report=%v err=%v", report, err)
	}
	if env.titleState(t, id) != registry.StateAvailable || len(env.strmFiles(t)) != 1 || env.searchCount("demo") == 0 {
		t.Fatal("save planning failure interrupted CMS publication")
	}
	if strings.Join(ops.calls, ",") != "Plan" {
		t.Fatalf("unexpected save operations: %v", ops.calls)
	}
	previous, err := stack.reports.ReportForTitle(id)
	if err != nil || previous.Considered != 0 || len(previous.Created) != 0 {
		t.Fatal("failed plan left a stale job in the current round")
	}
}
