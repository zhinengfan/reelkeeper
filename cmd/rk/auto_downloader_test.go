package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// writeDownloaderConfigDir writes a complete data directory whose rules.yaml and
// sources.yaml are the caller's documents, so each test controls exactly which
// pan[] fields (and which permission) exist.
func writeDownloaderConfigDir(t *testing.T, rulesYAML, sourcesYAML string) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		rules.RulesFile:       rulesYAML,
		rules.CorrectionsFile: "corrections: []\n",
		rules.SourcesFile:     sourcesYAML,
		rules.HooksFile:       cliHooks,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return dir
}

const repairStreamRules = `match:
  auto_accept_score: 0.85
routing:
  - when: {}
    action: download
    prefer: [pan]
download:
  auto: true
  kinds: [pan]
verify:
  before_write: false
lifecycle:
  prune:
    enabled: false
`

func TestAutoNeverUsesLegacyPanLocators(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name                        string
		share, qas, mount, download bool
	}{
		{name: "share with configured QAS", share: true, qas: true, mount: true},
		{name: "share without QAS", share: true, mount: true},
		{name: "mount path with QAS", qas: true, mount: true},
		{name: "mount path without QAS", mount: true},
		{name: "missing mount", qas: true},
		{name: "explicit executor without a drive", share: true, qas: true, mount: true, download: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer service.Close()
			const name = "示例剧"
			const id = 91001
			t.Setenv("RK_TEST_QAS", "fixture-only")
			mountRoot, mediaRoot := t.TempDir(), t.TempDir()
			source := filepath.Join(mountRoot, "incoming")
			target := filepath.Join(mediaRoot, "tv", name+" (2024)")
			for _, dir := range []string{source, target} {
				if err := os.MkdirAll(dir, 0755); err != nil {
					t.Fatal(err)
				}
			}
			preserved := map[string]string{
				filepath.Join(source, "示例剧 S01E01.mp4"):  "original",
				filepath.Join(source, "示例剧 S01E02.mkv"):  "other episode",
				filepath.Join(source, "note.txt"):        "untouched",
				filepath.Join(target, "示例剧 S01E01.strm"): "existing stream",
				filepath.Join(target, "示例剧 S01E03.mp4"):  "existing media",
			}
			for path, content := range preserved {
				if err := os.WriteFile(path, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}

			sources := fmt.Sprintf("pan:\n  - key: demo\n    base: %s\n", service.URL)
			if tc.mount {
				sources += "    mount_root: " + mountRoot + "\n"
			}
			if tc.qas {
				sources += "transfer:\n  qas:\n    base: " + service.URL + "\n    save_root: /rk\n    token_env: RK_TEST_QAS\n"
			}
			dir := writeDownloaderConfigDir(t, repairStreamRules, sources)
			var warnings []string
			reports := &saveReports{}
			stack, err := newAutoStack(&globalOptions{config: dir}, autoBuildOptions{
				mediaRoot: mediaRoot, download: tc.download, reports: reports,
				warnf: func(format string, args ...any) { warnings = append(warnings, fmt.Sprintf(format, args...)) },
			})
			if err != nil {
				t.Fatal(err)
			}
			defer stack.Close()
			if err := stack.store.CreateTitle(ctx, &registry.Title{
				TMDBID: id, MediaType: "tv", NameZH: stringPointerForTest(name), Year: intPtrCLI(2024), State: registry.StateSourced,
			}); err != nil {
				t.Fatal(err)
			}
			locator := source
			if tc.share {
				locator = "https://drive.example/s/private-share"
			}
			if _, err := stack.store.UpsertSource(ctx, &registry.Source{
				TMDBID: int64PtrCLI(id), Kind: stringPointerForTest("pan"), Locator: &locator, Alive: boolPointerForTest(true),
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := stack.store.CreateSaveIntent(ctx, registry.LocalSaveIntent{
				TMDBID: id, MediaType: "tv", Scope: registry.SaveScopeEpisode, Season: intPtrCLI(1), Episode: intPtrCLI(1),
				Mode: registry.SaveModeOn, TargetQuality: "1080p",
			}); err != nil {
				t.Fatal(err)
			}
			for episode, kind := range map[int]string{1: "strm", 3: "mp4"} {
				path := filepath.Join(target, fmt.Sprintf("%s S01E%02d.%s", name, episode, kind))
				if err := stack.store.WriteArtifact(ctx, &registry.Artifact{
					TMDBID: int64PtrCLI(id), Season: intPtrCLI(1), Episode: intPtrCLI(episode), Kind: &kind, Path: &path,
				}); err != nil {
					t.Fatal(err)
				}
			}
			reports.record(download.PlanReport{Skipped: []download.PlanSkip{
				{TMDBID: id, Season: 1, Episode: 1, Reason: "active_job"},
			}})
			step, err := stack.engine.Advance(ctx, id)
			if err != nil || step.Reason != lifecycle.ReasonExistingTask || step.To != registry.StateSourced {
				t.Fatalf("active job in shared report was ignored: step=%v err=%v", step, err)
			}
			reports.record(download.PlanReport{})
			for round := 0; round < 2; round++ {
				step, err := stack.engine.Advance(ctx, id)
				if err == nil || step.Reason != lifecycle.ReasonChannelUnsupported || step.To != registry.StateSourced ||
					!strings.Contains(step.Detail, "rk episode fetch --source pan") {
					t.Fatalf("legacy source needs an explicit save, got %v, %v", step, err)
				}
				if strings.Contains(step.Detail, locator) {
					t.Fatal("save diagnostic exposed the private locator")
				}
			}
			if requests.Load() != 0 {
				t.Fatal("obsolete service received a request")
			}
			if warning := strings.Join(warnings, " "); !strings.Contains(warning, "drives") || strings.Contains(warning, mountRoot) || strings.Contains(warning, service.URL) {
				t.Error("missing or unsafe migration hint")
			}
			for path, content := range preserved {
				if got, err := os.ReadFile(path); err != nil || string(got) != content {
					t.Errorf("changed %s", filepath.Base(path))
				}
			}
			if err := filepath.WalkDir(mediaRoot, func(path string, entry os.DirEntry, err error) error {
				if err == nil && !entry.IsDir() && preserved[path] == "" {
					t.Errorf("unexpected copy %s", entry.Name())
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			rows, err := stack.aux.ListArtifactsByTitle(ctx, id)
			if err != nil || len(rows) != 2 {
				t.Fatalf("unexpected registrations %d, err=%v", len(rows), err)
			}
			for _, row := range rows {
				if row.Path == nil || preserved[*row.Path] == "" || filepath.Dir(*row.Path) != target {
					t.Fatal("registered media or stream was replaced")
				}
			}
			if jobs, err := stack.store.ListJobs(ctx, store.JobFilter{}); err != nil || len(jobs) != 0 {
				t.Fatalf("unexpected jobs %d, err=%v", len(jobs), err)
			}
		})
	}
}

func TestStackRebuildNeverCopiesFromTheMount(t *testing.T) {
	ctx := context.Background()
	mountRoot := filepath.Join(t.TempDir(), "mount")
	showDir := filepath.Join(mountRoot, "示例剧 (2024)")
	if err := os.MkdirAll(showDir, 0o755); err != nil {
		t.Fatalf("mkdir show: %v", err)
	}
	staged := filepath.Join(showDir, "示例剧 S01E02.mp4")
	if err := os.WriteFile(staged, []byte("fake mp4 payload"), 0o644); err != nil {
		t.Fatalf("write staged video: %v", err)
	}
	mediaRoot := filepath.Join(t.TempDir(), "media")

	dir := writeDownloaderConfigDir(t, repairStreamRules, fmt.Sprintf(`cms:
  - key: demoalpha
    name: 测试站
    api: https://cms.example.test/api.php/provide/vod/
    alive: true
pan:
  - key: quark
    provider: quark
    base: https://pan.example.test
    mount_root: %s
fntv:
  media_root: %s
`, mountRoot, mediaRoot))

	// One title with both a higher-priority pan row and a CMS source.
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	name, year, now := "示例剧", 2024, time.Now().Unix()
	if err := st.CreateTitle(ctx, &registry.Title{
		TMDBID: 92001, MediaType: "tv", NameZH: &name, Year: &year,
		State: registry.StateAvailable, DiscoveredAt: &now, UpdatedAt: &now,
	}); err != nil {
		t.Fatalf("CreateTitle: %v", err)
	}
	panKind, panLocator, panPriority := "pan", showDir, 30
	cmsKind, cmsLocator, cmsPriority := "cms", "demoalpha|42", 20
	season, episode, alive := 1, 2, true
	tmdbID := int64(92001)
	for _, source := range []*registry.Source{
		{TMDBID: &tmdbID, Kind: &panKind, Locator: &panLocator, Priority: &panPriority, Alive: &alive},
		{TMDBID: &tmdbID, Kind: &cmsKind, Locator: &cmsLocator, Season: &season, Episode: &episode, Priority: &cmsPriority, Alive: &alive},
	} {
		if _, err := st.UpsertSource(ctx, source); err != nil {
			t.Fatalf("UpsertSource(%s): %v", *source.Kind, err)
		}
	}
	title, err := st.GetTitle(ctx, 92001)
	if err != nil {
		t.Fatalf("GetTitle: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	stack, err := newAutoStack(&globalOptions{config: dir}, autoBuildOptions{
		mediaRoot: mediaRoot, serveURL: testServeURL,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stack.Close()

	outcome, err := stack.engine.MaterializeEpisodes(ctx, title, []lifecycle.EpisodeRef{{Season: 1, Episode: 2}})
	if err != nil {
		t.Fatalf("MaterializeEpisodes: %v", err)
	}
	if outcome.Written != 1 {
		t.Fatalf("written = %d, want 1 (the cms strm was rebuilt)", outcome.Written)
	}

	strm := filepath.Join(mediaRoot, "tv", "示例剧 (2024)", "示例剧 S01E02.strm")
	if info, statErr := os.Stat(strm); statErr != nil || info.Size() == 0 {
		t.Fatalf("rebuilt strm %q missing: %v", strm, statErr)
	}
	// No copy happened: the downloader would have produced an mp4 in the library.
	if copies, globErr := filepath.Glob(filepath.Join(mediaRoot, "tv", "*", "*.mp4")); globErr != nil || len(copies) != 0 {
		t.Fatalf("library contains mp4 copies after a rebuild: %v (err=%v)", copies, globErr)
	}
	if _, statErr := os.Stat(staged); statErr != nil {
		t.Fatalf("the mount content was touched by a repair: %v", statErr)
	}
	artifacts, listErr := stack.aux.ListArtifactsByTitle(ctx, 92001)
	if listErr != nil {
		t.Fatalf("ListArtifactsByTitle: %v", listErr)
	}
	if len(artifacts) != 1 || artifacts[0].Kind == nil || *artifacts[0].Kind != "strm" {
		t.Fatalf("artifacts = %+v, want exactly one strm row", artifacts)
	}
}
