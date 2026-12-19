package main

// Tests for the pan download channel: the pan downloader must actually be
// assembled into the lifecycle engine by newAutoStack.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/source/pan"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// downloadPermitRules is the explicit disk-landing permission. Without
// it an automated round never downloads, which is the shipped default; these
// tests are about the downloader wiring, so they grant it.
const downloadPermitRules = `match:
  auto_accept_score: 0.85
routing:
  - when: {}
    action: download
    prefer: [pan]
download:
  auto: true
  kinds: [pan]
lifecycle:
  prune:
    serve_url: http://nas:7570
`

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

// seedSourcedPanTitle inserts one Sourced title with a single alive pan source,
// which is exactly the shape advanceSourced dispatches to the downloader.
func seedSourcedPanTitle(t *testing.T, dir string, tmdbID int64, name, locator string) {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	year := 2024
	now := time.Now().Unix()
	if err := st.CreateTitle(ctx, &registry.Title{
		TMDBID: tmdbID, MediaType: "tv", NameZH: &name, Year: &year,
		State: registry.StateSourced, DiscoveredAt: &now, UpdatedAt: &now,
	}); err != nil {
		t.Fatalf("CreateTitle: %v", err)
	}
	kind := "pan"
	alive := true
	if _, err := st.UpsertSource(ctx, &registry.Source{
		TMDBID: &tmdbID, Kind: &kind, Locator: &locator, Alive: &alive,
	}); err != nil {
		t.Fatalf("UpsertSource: %v", err)
	}
}

// newDownloaderTestStack builds the stack while capturing warnings and info.
func newDownloaderTestStack(t *testing.T, dir, mediaRoot string) (*autoStack, *[]string, *[]string) {
	t.Helper()
	return newDownloaderTestStackWithURL(t, dir, mediaRoot, "")
}

// newDownloaderTestStackWithURL is the same stack with an explicit serve_url,
// which the strm-writing (cms) paths need: L0 refuses a loopback/empty address
// before the first file.
func newDownloaderTestStackWithURL(t *testing.T, dir, mediaRoot, serveURL string) (*autoStack, *[]string, *[]string) {
	t.Helper()
	var warnings, infos []string
	stack, err := newAutoStack(&globalOptions{config: dir}, autoBuildOptions{
		sourcesPath: filepath.Join(dir, "sources.yaml"),
		mediaRoot:   mediaRoot,
		serveURL:    serveURL,
		warnf: func(format string, args ...any) {
			warnings = append(warnings, fmt.Sprintf(format, args...))
		},
		infof: func(format string, args ...any) {
			infos = append(infos, fmt.Sprintf(format, args...))
		},
	})
	if err != nil {
		t.Fatalf("newAutoStack: %v", err)
	}
	t.Cleanup(func() { stack.Close() })
	if stack.panDownloader != nil {
		stack.panDownloader.FreeSpace = func(string) (int64, error) { return 1 << 40, nil }
	}
	return stack, &warnings, &infos
}

// Acceptance 3: pan + mount_root + mediaRoot means the downloader is assembled,
// and the proof is behavioural: a Sourced pan title really goes through
// Download and lands a real mp4 in the library instead of blocking with
// ErrNoDownloader.
func TestAutoStackInstallsPanDownloaderWhenConfigured(t *testing.T) {
	mountRoot := filepath.Join(t.TempDir(), "mount")
	showDir := filepath.Join(mountRoot, "示例剧 (2024)")
	if err := os.MkdirAll(showDir, 0o755); err != nil {
		t.Fatalf("mkdir show: %v", err)
	}
	video := filepath.Join(showDir, "示例剧 S01E02.mp4")
	if err := os.WriteFile(video, []byte("fake mp4 payload"), 0o644); err != nil {
		t.Fatalf("write video: %v", err)
	}
	mediaRoot := filepath.Join(t.TempDir(), "media")

	dir := writeDownloaderConfigDir(t, downloadPermitRules, fmt.Sprintf(`cms: []
pan:
  - key: quark
    provider: quark
    base: https://pan.example.test
    mount_root: %s
fntv:
  media_root: %s
`, mountRoot, mediaRoot))
	seedSourcedPanTitle(t, dir, 91001, "示例剧", showDir)

	stack, warnings, infos := newDownloaderTestStack(t, dir, mediaRoot)
	if stack.panDownloader == nil {
		t.Fatalf("panDownloader = nil with pan[] configured; warnings=%v infos=%v", *warnings, *infos)
	}
	if got := stack.panDownloader.MountRoot; got != mountRoot {
		t.Errorf("MountRoot = %q, want %q", got, mountRoot)
	}
	if got := stack.panDownloader.MediaRoot; got != mediaRoot {
		t.Errorf("MediaRoot = %q, want %q", got, mediaRoot)
	}
	if !strings.Contains(strings.Join(*infos, "\n"), "Pan downloads enabled") {
		t.Errorf("info log does not report the installed downloader: %v", *infos)
	}

	step, err := stack.engine.Advance(context.Background(), 91001)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if step.To != registry.StateMaterialized {
		t.Fatalf("step = %s (%+v), want Sourced→Materialized", step, step)
	}
	if strings.Contains(step.Detail, "downloader is not configured") {
		t.Fatalf("pan title still blocked by ErrNoDownloader: %s", step.Detail)
	}

	// The real file landed in {mediaRoot}/tv/{剧名 (年份)}/. the round
	// asks for no deletion, so the mount copy stays as staging until a later task
	// owns trusted cleanup.
	landed := filepath.Join(mediaRoot, "tv", "示例剧 (2024)", "示例剧 S01E02.mp4")
	if info, statErr := os.Stat(landed); statErr != nil || info.Size() == 0 {
		t.Fatalf("library file %q missing after download: %v", landed, statErr)
	}
	if _, statErr := os.Stat(showDir); statErr != nil {
		t.Errorf("mount source was removed although this round asked for no deletion: %v", statErr)
	}
	if !strings.Contains(step.Detail, "staging retained") {
		t.Errorf("detail does not report the retained source: %s", step.Detail)
	}

	// The engine recorded an mp4 artifact, never a strm.
	artifacts, listErr := stack.aux.ListArtifactsByTitle(context.Background(), 91001)
	if listErr != nil {
		t.Fatalf("ListArtifactsByTitle: %v", listErr)
	}
	if len(artifacts) != 1 {
		t.Fatalf("artifacts = %+v, want 1", artifacts)
	}
	if artifacts[0].Kind == nil || *artifacts[0].Kind != "mp4" {
		t.Errorf("artifact kind = %v, want mp4", artifacts[0].Kind)
	}
	if artifacts[0].Path == nil || *artifacts[0].Path != landed {
		t.Errorf("artifact path = %v, want %q", artifacts[0].Path, landed)
	}
}

// Without pan the stack must behave exactly as it did before the channel
// existed — no downloader, and a pan source still blocks with ErrNoDownloader.
func TestAutoStackLeavesPanDownloaderNilWithoutPan(t *testing.T) {
	mediaRoot := filepath.Join(t.TempDir(), "media")
	dir := writeDownloaderConfigDir(t, downloadPermitRules, fmt.Sprintf(`cms: []
fntv:
  media_root: %s
`, mediaRoot))
	seedSourcedPanTitle(t, dir, 91002, "没有网盘", "/srv/mount/没有网盘")

	stack, warnings, _ := newDownloaderTestStack(t, dir, mediaRoot)
	if stack.panDownloader != nil {
		t.Fatalf("panDownloader = %+v without pan[], want nil", stack.panDownloader)
	}
	for _, warning := range *warnings {
		if strings.Contains(warning, "网盘下载通道") {
			t.Errorf("unexpected downloader warning without pan[]: %s", warning)
		}
	}

	step, err := stack.engine.Advance(context.Background(), 91002)
	if err == nil {
		t.Fatalf("Advance = %+v, want the pre-021 ErrNoDownloader block", step)
	}
	if !errors.Is(err, lifecycle.ErrNoDownloader) {
		t.Errorf("error = %v, want ErrNoDownloader", err)
	}
	if step.To != registry.StateSourced {
		t.Errorf("state advanced to %s without a downloader, want Sourced", step.To)
	}
}

// Acceptance 5: pan configured but no mount_root is a loud warning, never a
// panic, and the engine stays nil-downloader.
func TestAutoStackWarnsWhenPanHasNoMountRoot(t *testing.T) {
	mediaRoot := filepath.Join(t.TempDir(), "media")
	dir := writeDownloaderConfigDir(t, downloadPermitRules, fmt.Sprintf(`cms: []
pan:
  - key: quark
    provider: quark
    base: https://pan.example.test
fntv:
  media_root: %s
`, mediaRoot))
	seedSourcedPanTitle(t, dir, 91003, "缺挂载根", "/srv/mount/缺挂载根")

	stack, warnings, _ := newDownloaderTestStack(t, dir, mediaRoot)
	if stack.panDownloader != nil {
		t.Fatalf("panDownloader = %+v without mount_root, want nil", stack.panDownloader)
	}
	joined := strings.Join(*warnings, "\n")
	for _, want := range []string{"lack mount_root", "Pan downloads blocked", "pan downloader is not configured"} {
		if !strings.Contains(joined, want) {
			t.Errorf("warning missing %q:\n%s", want, joined)
		}
	}

	step, err := stack.engine.Advance(context.Background(), 91003)
	if !errors.Is(err, lifecycle.ErrNoDownloader) {
		t.Errorf("error = %v, want ErrNoDownloader (warn but keep the old behaviour)", err)
	}
	if step == nil || step.To != registry.StateSourced {
		t.Errorf("step = %+v, want a blocked Sourced step", step)
	}
}

// Same rule one step later: pan + mount_root but no media root cannot download,
// so it warns instead of installing a downloader that is guaranteed to fail.
func TestAutoStackWarnsWhenPanHasNoMediaRoot(t *testing.T) {
	mountRoot := filepath.Join(t.TempDir(), "mount")
	dir := writeDownloaderConfigDir(t, downloadPermitRules, fmt.Sprintf(`cms: []
pan:
  - key: quark
    provider: quark
    base: https://pan.example.test
    mount_root: %s
`, mountRoot))

	stack, warnings, _ := newDownloaderTestStack(t, dir, "")
	if stack.panDownloader != nil {
		t.Fatalf("panDownloader = %+v without media root, want nil", stack.panDownloader)
	}
	joined := strings.Join(*warnings, "\n")
	if !strings.Contains(joined, "needs --media-root") || !strings.Contains(joined, "Pan downloads blocked") {
		t.Errorf("warning does not explain the missing media root:\n%s", joined)
	}
}

// The downloader default root cannot vary per site (the engine passes only a
// locator), so the first declared mount_root wins and the others are reported.
func TestPanDownloaderMountRootPicksFirstAndReportsDisagreement(t *testing.T) {
	sites := []pan.Site{
		{Key: "nokey"},
		{Key: "first", MountRoot: "/mnt/drive-a"},
		{Key: "same", MountRoot: "/mnt/drive-a/"},
		{Key: "second", MountRoot: "/mnt/drive-b"},
	}
	root, distinct := panDownloaderMountRoot(sites)
	if root != "/mnt/drive-a" {
		t.Errorf("root = %q, want the first declared mount_root", root)
	}
	if len(distinct) != 2 || distinct[0] != "/mnt/drive-a" || distinct[1] != "/mnt/drive-b" {
		t.Errorf("distinct = %v, want the two distinct roots", distinct)
	}

	root, distinct = panDownloaderMountRoot([]pan.Site{{Key: "empty"}})
	if root != "" || len(distinct) != 0 {
		t.Errorf("empty sites = %q/%v, want empty", root, distinct)
	}
}

// repairStreamRules grants the automated download and prefers pan. It is the
// configuration in which a repair must still not copy: the download permission
// belongs to automated rounds, and the reconcile rebuild is an explicit stream
// repair.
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
    serve_url: http://nas:7570
`

// TestStackRebuildNeverCopiesFromTheMount is the assembly-level reconcile ↔
// download-permission regression: the reconcile stack really has the pan downloader
// installed and the rules really permit it, yet `MaterializeEpisodes` writes the cms
// strm and leaves the mount content (and the library) exactly as it was — no mp4,
// no deletion.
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

	// One title with both a winning pan row (priority 10) and the cms row a
	// rebuild is allowed to use (priority 20).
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
	panKind, panLocator, panPriority := "pan", showDir, 10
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

	stack, _, infos := newDownloaderTestStackWithURL(t, dir, mediaRoot, "http://legacy-host-7.example:7570")
	if stack.panDownloader == nil {
		t.Fatalf("panDownloader = nil with pan[] configured; infos=%v", *infos)
	}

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
