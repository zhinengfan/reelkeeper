package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// doctorFixture is a throwaway data directory: four YAML files, a registry and
// a media root, all under t.TempDir(). Nothing here can reach /vol1 or /vol2.
type doctorFixture struct {
	dir       string
	mediaRoot string
	dbPath    string
}

func newDoctorFixture(t *testing.T, pruneEnabled bool) *doctorFixture {
	t.Helper()
	fixture := &doctorFixture{dir: t.TempDir()}
	fixture.mediaRoot = filepath.Join(fixture.dir, "media")
	if err := os.MkdirAll(fixture.mediaRoot, 0o755); err != nil {
		t.Fatalf("mkdir media root: %v", err)
	}

	prune := "false"
	pruneRules := "rules: []"
	if pruneEnabled {
		prune = "true"
		// Same shape as configs/rules.example.yaml: a keep rule for favorites,
		// then a prune rule for everything else, mp4 only.
		pruneRules = `rules:
      - name: 收藏永不删
        when: { favorited: true }
        action: keep
      - name: 未收藏淘汰
        when: { favorited: false }
        action: prune
    applies_to: [artifact_mp4]`
	}
	files := map[string]string{
		"sources.yaml": fmt.Sprintf(`cms: []
fntv:
  base: http://127.0.0.1:1
  token: ""
  media_root: %s
`, fixture.mediaRoot),
		"rules.yaml": fmt.Sprintf(`match:
  auto_accept_score: 0.85
routing: []
lifecycle:
  prune:
    enabled: %s
    %s
`, prune, pruneRules),
		"corrections.yaml": "corrections: []\n",
		"hooks.yaml":       "hooks: {}\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(fixture.dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	fixture.dbPath = filepath.Join(fixture.dir, "registry.db")
	st, err := store.Open(fixture.dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	return fixture
}

// seed inserts one title and, when artifactPath is non-empty, one strm
// artifact row.
func (f *doctorFixture) seed(t *testing.T, tmdbID int64, state registry.State, artifactPath string) {
	f.seedKind(t, tmdbID, state, artifactPath, "strm")
}

// seedKind is seed with an explicit artifact kind: the kind-sensitive checks
// need it.
func (f *doctorFixture) seedKind(t *testing.T, tmdbID int64, state registry.State, artifactPath, kind string) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(f.dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	now := time.Now().Unix()
	name := fmt.Sprintf("测试剧 %d", tmdbID)
	from := "test"
	if err := st.CreateTitle(ctx, &registry.Title{
		TMDBID:         tmdbID,
		MediaType:      "tv",
		NameZH:         &name,
		State:          state,
		DiscoveredFrom: &from,
		DiscoveredAt:   &now,
		UpdatedAt:      &now,
	}); err != nil {
		t.Fatalf("CreateTitle(%d): %v", tmdbID, err)
	}
	if artifactPath == "" {
		return
	}
	if err := st.WriteArtifact(ctx, &registry.Artifact{
		TMDBID:    &tmdbID,
		Path:      &artifactPath,
		Kind:      stringPointer(kind),
		WrittenAt: &now,
	}); err != nil {
		t.Fatalf("WriteArtifact(%d): %v", tmdbID, err)
	}
}

// seedUserState records a synced favorite flag; Stale→Pruned needs it to know
// whether a keep rule applies.
func (f *doctorFixture) seedUserState(t *testing.T, tmdbID int64, favorited bool) {
	t.Helper()
	aux, err := lifecycle.OpenRegistry(f.dbPath)
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	defer aux.Close()
	if err := aux.PutUserState(context.Background(), &registry.UserState{
		TMDBID:    tmdbID,
		Favorited: &favorited,
	}); err != nil {
		t.Fatalf("PutUserState(%d): %v", tmdbID, err)
	}
}

func (f *doctorFixture) state(t *testing.T, tmdbID int64) registry.State {
	t.Helper()
	st, err := store.Open(f.dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	title, err := st.GetTitle(context.Background(), tmdbID)
	if err != nil {
		t.Fatalf("GetTitle(%d): %v", tmdbID, err)
	}
	return title.State
}

func (f *doctorFixture) artifacts(t *testing.T) []registry.Artifact {
	t.Helper()
	st, err := store.Open(f.dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	artifacts, err := st.ListArtifacts(context.Background(), 0)
	if err != nil {
		t.Fatalf("ListArtifacts: %v", err)
	}
	return artifacts
}

func stringPointer(value string) *string { return &value }

// runCLI executes the real rk command tree and returns stdout+stderr.
func runCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), err
}

func decodeDoctorReport(t *testing.T, output string) lifecycle.ReconcileReport {
	t.Helper()
	var report lifecycle.ReconcileReport
	if err := json.Unmarshal([]byte(output), &report); err != nil {
		t.Fatalf("decode doctor JSON: %v\noutput:\n%s", err, output)
	}
	return report
}

// Acceptance 8: the command is in `rk --help` and exposes the documented
// switches.
func TestDoctorIsInHelpTree(t *testing.T) {
	out, err := runCLI(t, "--help")
	if err != nil {
		t.Fatalf("rk --help: %v", err)
	}
	if !strings.Contains(out, "doctor") {
		t.Fatalf("rk --help does not list doctor:\n%s", out)
	}

	help, err := runCLI(t, "doctor", "--help")
	if err != nil {
		t.Fatalf("rk doctor --help: %v", err)
	}
	for _, flag := range []string{"--json", "--dry-run", "--apply", "--media-root", "--stored-root", "--prune", "--force"} {
		if !strings.Contains(help, flag) {
			t.Fatalf("rk doctor --help does not mention %s:\n%s", flag, help)
		}
	}
}

// Acceptance 2 + 8: the default run is a dry-run JSON report that names the
// missing path, and it does not move the title.
func TestDoctorJSONReportsMissingWithoutWriting(t *testing.T) {
	t.Setenv("FNTV_TOKEN", "")
	fixture := newDoctorFixture(t, false)
	missingPath := filepath.Join(fixture.mediaRoot, "tv", "缺失剧 (2026)", "缺失剧 S01E01.strm")
	fixture.seed(t, 4001, registry.StateAvailable, missingPath)

	out, err := runCLI(t, "--config", fixture.dir, "--json", "doctor")
	if err != nil {
		t.Fatalf("rk doctor --json: %v\n%s", err, out)
	}
	report := decodeDoctorReport(t, out)
	if !report.DryRun {
		t.Fatal("dry_run = false, want true by default")
	}
	if report.Checked != 1 || report.Missing != 1 || report.OK != 0 || report.Mismatch != 0 {
		t.Fatalf("counts = %d/%d/%d/%d, want checked=1 missing=1", report.Checked, report.OK, report.Missing, report.Mismatch)
	}
	if len(report.Items) != 1 || report.Items[0].Path != missingPath {
		t.Fatalf("items = %+v, want the stored path %q", report.Items, missingPath)
	}
	if len(report.Actions) != 1 || report.Actions[0].Applied {
		t.Fatalf("actions = %+v, want one unfolded plan", report.Actions)
	}
	if got := fixture.state(t, 4001); got != registry.StateAvailable {
		t.Fatalf("state = %s, want Available (dry run)", got)
	}
	if !strings.Contains(report.Scan.Note, "artifact.scanned") {
		t.Fatalf("scan note = %q, want the scanned visibility explanation", report.Scan.Note)
	}
	if report.Scan.TokenConfigured {
		t.Fatalf("scan token flags = %t, want false", report.Scan.TokenConfigured)
	}
}

// Acceptance 3 + 8: --apply moves Available → Stale, keeps the artifact row and
// leaves the file system alone.
func TestDoctorApplyMovesAvailableToStale(t *testing.T) {
	t.Setenv("FNTV_TOKEN", "")
	fixture := newDoctorFixture(t, false)
	missingPath := filepath.Join(fixture.mediaRoot, "tv", "缺失剧 (2026)", "缺失剧 S01E01.strm")
	fixture.seed(t, 4101, registry.StateAvailable, missingPath)

	out, err := runCLI(t, "--config", fixture.dir, "--json", "doctor", "--apply")
	if err != nil {
		t.Fatalf("rk doctor --apply: %v\n%s", err, out)
	}
	report := decodeDoctorReport(t, out)
	if report.DryRun {
		t.Fatal("dry_run = true, want false with --apply")
	}
	if len(report.Actions) != 1 || !report.Actions[0].Applied {
		t.Fatalf("actions = %+v, want one applied move", report.Actions)
	}
	if report.Actions[0].From != registry.StateAvailable || report.Actions[0].To != registry.StateStale {
		t.Fatalf("action = %+v, want Available→Stale", report.Actions[0])
	}
	if got := fixture.state(t, 4101); got != registry.StateStale {
		t.Fatalf("state = %s, want Stale", got)
	}
	artifacts := fixture.artifacts(t)
	if len(artifacts) != 1 || artifacts[0].Path == nil || *artifacts[0].Path != missingPath {
		t.Fatalf("artifacts = %+v, want the original row untouched", artifacts)
	}
	if _, statErr := os.Stat(missingPath); !os.IsNotExist(statErr) {
		t.Fatalf("apply wrote or removed %q: %v", missingPath, statErr)
	}
}

// Acceptance 4: an existing file is ok and --apply keeps the state.
func TestDoctorOKDoesNotTouchState(t *testing.T) {
	t.Setenv("FNTV_TOKEN", "")
	fixture := newDoctorFixture(t, false)
	path := filepath.Join(fixture.mediaRoot, "tv", "存在剧 (2026)", "存在剧 S01E01.strm")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixture.seed(t, 4201, registry.StateAvailable, path)

	out, err := runCLI(t, "--config", fixture.dir, "--json", "doctor", "--apply")
	if err != nil {
		t.Fatalf("rk doctor --apply: %v\n%s", err, out)
	}
	report := decodeDoctorReport(t, out)
	if report.OK != 1 || report.Missing != 0 || report.Mismatch != 0 {
		t.Fatalf("counts = ok:%d missing:%d mismatch:%d, want 1/0/0", report.OK, report.Missing, report.Mismatch)
	}
	if len(report.Actions) != 0 {
		t.Fatalf("actions = %+v, want none", report.Actions)
	}
	if got := fixture.state(t, 4201); got != registry.StateAvailable {
		t.Fatalf("state = %s, want Available", got)
	}
}

// Acceptance 6: with prune disabled the human report says Stale→Pruned is
// unreachable because the config is off, and --apply --prune changes nothing.
func TestDoctorReportsPruneDisabled(t *testing.T) {
	t.Setenv("FNTV_TOKEN", "")
	fixture := newDoctorFixture(t, false)
	missingPath := filepath.Join(fixture.mediaRoot, "tv", "缺失剧 (2026)", "缺失剧 S01E01.strm")
	fixture.seed(t, 4301, registry.StateAvailable, missingPath)
	fixture.seed(t, 4302, registry.StateStale, "")

	out, err := runCLI(t, "--config", fixture.dir, "doctor")
	if err != nil {
		t.Fatalf("rk doctor: %v\n%s", err, out)
	}
	for _, want := range []string{
		"Stale to Pruned transitions disabled",
		"disabled by configuration",
		"checked=1 ok=0 missing=1 mismatch=0",
		"Scan status remains unknown (NULL)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("doctor output does not contain %q:\n%s", want, out)
		}
	}

	out, err = runCLI(t, "--config", fixture.dir, "--json", "doctor", "--apply", "--prune")
	if err != nil {
		t.Fatalf("rk doctor --apply --prune: %v\n%s", err, out)
	}
	report := decodeDoctorReport(t, out)
	if report.Prune.Enabled || report.Prune.StaleToPruned != 0 {
		t.Fatalf("prune = %+v, want disabled and nothing pruned", report.Prune)
	}
	if !strings.Contains(report.Prune.Note, "Stale to Pruned transitions disabled") {
		t.Fatalf("prune note = %q, want the unreachable explanation", report.Prune.Note)
	}
	if got := fixture.state(t, 4302); got != registry.StateStale {
		t.Fatalf("state = %s, want Stale (prune was not opened behind our back)", got)
	}
}

// Acceptance 7 through the real entry point: prune.enabled=true makes
// Stale→Pruned happen with --prune --apply.
func TestDoctorApplyPruneReachesPruned(t *testing.T) {
	t.Setenv("FNTV_TOKEN", "")
	fixture := newDoctorFixture(t, true)
	path := filepath.Join(fixture.mediaRoot, "tv", "陈旧剧 (2020)", "陈旧剧 S01E01.mp4")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixture.seedKind(t, 4401, registry.StateStale, path, "mp4")
	fixture.seedUserState(t, 4401, false)

	out, err := runCLI(t, "--config", fixture.dir, "--json", "doctor", "--apply", "--prune")
	if err != nil {
		t.Fatalf("rk doctor --apply --prune: %v\n%s", err, out)
	}
	report := decodeDoctorReport(t, out)
	if !report.Prune.Enabled || !report.Prune.Ran {
		t.Fatalf("prune = %+v, want enabled and ran", report.Prune)
	}
	if report.Prune.StaleToPruned != 1 {
		t.Fatalf("stale_to_pruned = %d, want 1 (steps: %+v)", report.Prune.StaleToPruned, report.Prune.Steps)
	}
	if got := fixture.state(t, 4401); got != registry.StatePruned {
		t.Fatalf("state = %s, want Pruned", got)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("prune deleted the file: %v", err)
	}
}

// Container-view artifact paths are rebased with --stored-root.
func TestDoctorStoredRootFlag(t *testing.T) {
	t.Setenv("FNTV_TOKEN", "")
	fixture := newDoctorFixture(t, false)
	path := filepath.Join(fixture.mediaRoot, "tv", "黑暗荣耀 (2022)", "黑暗荣耀 S01E01.strm")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixture.seed(t, 4501, registry.StateAvailable, "/data/media/tv/黑暗荣耀 (2022)/黑暗荣耀 S01E01.strm")

	out, err := runCLI(t, "--config", fixture.dir, "--json", "doctor", "--stored-root", "/data/media")
	if err != nil {
		t.Fatalf("rk doctor --stored-root: %v\n%s", err, out)
	}
	report := decodeDoctorReport(t, out)
	if report.OK != 1 || report.Mismatch != 0 || report.Missing != 0 {
		t.Fatalf("counts = ok:%d missing:%d mismatch:%d, want 1/0/0 (items: %+v)",
			report.OK, report.Missing, report.Mismatch, report.Items)
	}
	if report.StoredRoot != "/data/media" {
		t.Fatalf("stored_root = %q, want /data/media", report.StoredRoot)
	}
}

// Acceptance 8: the three switches cannot be combined accidentally.
func TestDoctorFlagSemantics(t *testing.T) {
	t.Setenv("FNTV_TOKEN", "")
	fixture := newDoctorFixture(t, false)
	fixture.seed(t, 4601, registry.StateAvailable, filepath.Join(fixture.mediaRoot, "tv", "x", "x.strm"))

	if _, err := runCLI(t, "--config", fixture.dir, "doctor", "--apply", "--dry-run"); err == nil ||
		!strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("--apply --dry-run error = %v, want a mutual-exclusion error", err)
	}
	if _, err := runCLI(t, "--config", fixture.dir, "doctor", "--dry-run=false"); err == nil ||
		!strings.Contains(err.Error(), "--apply") {
		t.Fatalf("--dry-run=false error = %v, want a hint to use --apply", err)
	}
}

// The empty media_root check through the real entry point: an existing-but-empty media_root is
// warned about in dry-run and refused for --apply, with checked/ok/missing and
// the actual path visible. No title moves (registry.ValidTransition has no Stale→Available).
func TestDoctorRefusesApplyOnEmptyMediaRoot(t *testing.T) {
	t.Setenv("FNTV_TOKEN", "")
	fixture := newDoctorFixture(t, false)
	ids := make([]int64, 0, 11)
	for i := 0; i < 11; i++ {
		tmdbID := int64(4801 + i)
		ids = append(ids, tmdbID)
		fixture.seed(t, tmdbID, registry.StateAvailable,
			filepath.Join(fixture.mediaRoot, "tv", fmt.Sprintf("空挂载剧%d (2026)", i),
				fmt.Sprintf("空挂载剧%d S01E01.strm", i)))
	}

	// dry-run: same warning, still no writes.
	out, err := runCLI(t, "--config", fixture.dir, "--json", "doctor")
	if err != nil {
		t.Fatalf("rk doctor --json: %v\n%s", err, out)
	}
	report := decodeDoctorReport(t, out)
	if !report.EmptyRootSuspected {
		t.Fatal("empty_root_suspected = false, want true for 11 missing rows and an empty media_root")
	}
	if report.Checked != 11 || report.OK != 0 || report.Missing != 11 || report.Mismatch != 0 {
		t.Fatalf("counts = %d/%d/%d/%d, want 11/0/11/0", report.Checked, report.OK, report.Missing, report.Mismatch)
	}
	warnings := strings.Join(report.Warnings, " ")
	for _, want := range []string{"may be empty", "checked=11", "ok=0", "missing=11", "--force"} {
		if !strings.Contains(warnings, want) {
			t.Fatalf("dry-run warnings %q do not mention %q", warnings, want)
		}
	}
	if len(report.Actions) != 11 || report.Actions[0].Applied {
		t.Fatalf("actions = %+v, want 11 planned but unapplied", report.Actions)
	}

	// --apply without --force is refused; the report is still printed first.
	out, err = runCLI(t, "--config", fixture.dir, "doctor", "--apply")
	if err == nil {
		t.Fatalf("rk doctor --apply accepted an empty media_root:\n%s", out)
	}
	for _, want := range []string{"may be empty", "checked=11", "ok=0", "missing=11", fixture.mediaRoot} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal error %q does not mention %q", err.Error(), want)
		}
	}
	if !strings.Contains(out, "checked=11 ok=0 missing=11 mismatch=0") {
		t.Fatalf("refusal did not print the summary:\n%s", out)
	}
	for _, tmdbID := range ids {
		if got := fixture.state(t, tmdbID); got != registry.StateAvailable {
			t.Fatalf("title %d state = %s, want Available (refused, nothing written)", tmdbID, got)
		}
	}
}

// The same-run half of apply-prune: doctor --apply --prune must not continue a title it just
// moved Available→Stale into Pruned in the same pass. It is two phases: the
// next --prune run evaluates Stale→Pruned and really does it.
func TestDoctorApplyPruneDoesNotPruneFreshStaleInSameRun(t *testing.T) {
	t.Setenv("FNTV_TOKEN", "")
	fixture := newDoctorFixture(t, true)
	path := filepath.Join(fixture.mediaRoot, "tv", "本轮缺失剧 (2026)", "本轮缺失剧 S01E01.mp4")
	// Unfavorited mp4 with a matching prune rule: if the same run were allowed
	// to continue, this title would reach the terminal Pruned state from Stale.
	fixture.seedKind(t, 4901, registry.StateAvailable, path, "mp4")
	fixture.seedUserState(t, 4901, false)

	out, err := runCLI(t, "--config", fixture.dir, "--json", "doctor", "--apply", "--prune")
	if err != nil {
		t.Fatalf("rk doctor --apply --prune: %v\n%s", err, out)
	}
	report := decodeDoctorReport(t, out)
	if len(report.Actions) != 1 || !report.Actions[0].Applied || report.Actions[0].To != registry.StateStale {
		t.Fatalf("actions = %+v, want one applied Available→Stale", report.Actions)
	}
	if report.Prune.StaleToPruned != 0 {
		t.Fatalf("stale_to_pruned = %d, want 0 for a title this run just marked Stale (steps: %+v)",
			report.Prune.StaleToPruned, report.Prune.Steps)
	}
	notes := strings.Join(report.Prune.Notes, " ")
	for _, want := range []string{"deferred pruning", "Run --prune --apply again"} {
		if !strings.Contains(notes, want) {
			t.Fatalf("prune notes %q do not mention %q", notes, want)
		}
	}
	if got := fixture.state(t, 4901); got != registry.StateStale {
		t.Fatalf("state after phase 1 = %s, want Stale", got)
	}

	// Phase 2: the title is no longer newly-Stale, so the same command may now
	// finish the Stale→Pruned move.
	out, err = runCLI(t, "--config", fixture.dir, "--json", "doctor", "--apply", "--prune")
	if err != nil {
		t.Fatalf("rk doctor --apply --prune (phase 2): %v\n%s", err, out)
	}
	report = decodeDoctorReport(t, out)
	if len(report.Actions) != 0 {
		t.Fatalf("phase-2 actions = %+v, want none (the title is already Stale)", report.Actions)
	}
	if report.Prune.StaleToPruned != 1 {
		t.Fatalf("phase-2 stale_to_pruned = %d, want 1 (notes: %v)", report.Prune.StaleToPruned, report.Prune.Notes)
	}
	if got := fixture.state(t, 4901); got != registry.StatePruned {
		t.Fatalf("state after phase 2 = %s, want Pruned", got)
	}
}
