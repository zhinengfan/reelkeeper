package main

// Acceptance tests: `rk library withdraw` / `rk library restore`, run against
// one isolated registry + media root. They pin the promises that are easy to
// regress: the preview is read-only (no marker, no deletion, no schema
// migration); only in-scope, provably-owned strm files and registrations are
// removed — MP4, user_state, other titles and unrelated files survive; the
// marker is persisted before deletion, blocks the store/reconcile/migrate write
// paths, and a replay of the same plan converges after an interruption between
// the file and the registration; title- and episode-level markers stack and
// restore removes exactly the requested one; plan/root/file changes between
// preview and apply are refused.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// withdrawFixture is one registry + media root + title.
type withdrawFixture struct {
	env       *checkEnv
	dir       string
	mediaRoot string
	title     *registry.Title
}

func newWithdrawFixture(t *testing.T) *withdrawFixture {
	t.Helper()
	env := newCheckEnv(t)
	mediaRoot := filepath.Join(env.dir, "media")
	if err := os.MkdirAll(mediaRoot, 0o755); err != nil {
		t.Fatalf("mkdir media root: %v", err)
	}
	env.addTitle(t, 72896, "我家的熊孩子")
	env.addEpisode(t, 72896, 1, 1, store.EpisodeStateMaterialized)
	env.addEpisode(t, 72896, 1, 2, store.EpisodeStateMaterialized)
	title, err := env.st.GetTitle(context.Background(), 72896)
	if err != nil {
		t.Fatalf("GetTitle: %v", err)
	}
	return &withdrawFixture{env: env, dir: env.dir, mediaRoot: mediaRoot, title: title}
}

// expectedPath is the canonical path for one episode.
func (f *withdrawFixture) expectedPath(t *testing.T, season, episode int) string {
	t.Helper()
	path, err := libraryfile.ExpectedStrmPath(f.mediaRoot, f.title, season, episode)
	if err != nil {
		t.Fatalf("ExpectedStrmPath: %v", err)
	}
	return path
}

// seedStable writes the stable rk address at the canonical path and registers it.
func (f *withdrawFixture) seedStable(t *testing.T, season, episode int) string {
	t.Helper()
	path := f.expectedPath(t, season, episode)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	content := fmt.Sprintf("http://rk.test:7570/hls?tmdb=%d&type=tv&season=%d&ep=%d\n", f.title.TMDBID, season, episode)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write strm: %v", err)
	}
	f.env.addArtifact(t, f.title.TMDBID, season, episode, path)
	return path
}

// seedForeignAddress writes a non-rk address at the canonical path and registers
// it.
func (f *withdrawFixture) seedForeignAddress(t *testing.T, season, episode int) string {
	t.Helper()
	path := f.expectedPath(t, season, episode)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	content := fmt.Sprintf("http://rk.test:7570/hls?site=demoalpha&vod=145126&ep=%d\n", episode)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write foreign strm: %v", err)
	}
	f.env.addArtifact(t, 72896, season, episode, path)
	return path
}

func (f *withdrawFixture) args(extra ...string) []string {
	base := []string{"--config", f.dir, "--json", "library", "withdraw"}
	if !slices.Contains(extra, "--plan") {
		base = append(base, "--title", "72896", "--media-root", f.mediaRoot)
	}
	return append(base, extra...)
}

func (f *withdrawFixture) restoreArgs(extra ...string) []string {
	base := []string{"--config", f.dir, "--json", "library", "restore", "--title", "72896"}
	return append(base, extra...)
}

func loadWithdrawPlan(path string) (withdrawPlan, error) {
	var plan withdrawPlan
	body, err := os.ReadFile(path)
	if err != nil {
		return plan, err
	}
	err = json.Unmarshal(body, &plan)
	return plan, err
}

func decodeWithdrawRun(t *testing.T, output string) withdrawRun {
	t.Helper()
	var run withdrawRun
	if err := json.Unmarshal([]byte(output), &run); err != nil || run.Contract != "rk.library.v1" || run.Results == nil || run.Errors == nil {
		t.Fatalf("decode withdrawal result: %v\\n%s", err, output)
	}
	return run
}

func decodeWithdrawReport(t *testing.T, output string) withdrawResult {
	t.Helper()
	run := decodeWithdrawRun(t, output)
	if len(run.Results) != 1 || run.Summary.Requested != 1 {
		t.Fatalf("expected one result: %s", output)
	}
	return run.Results[0]
}

func withdrawStatuses(report withdrawResult) map[string]int {
	counts := make(map[string]int)
	for _, item := range report.Items {
		counts[item.ReasonCode]++
	}
	return counts
}

func requireWithdrawExit(t *testing.T, out string, err error, code int, status string) {
	t.Helper()
	var exit *withdrawExit
	if !errors.As(err, &exit) || exit.code != code || decodeWithdrawRun(t, out).Status != status {
		t.Fatalf("expected exit %d and %s, got %v\\n%s", code, status, err, out)
	}
}

func (f *withdrawFixture) markers(t *testing.T) []registry.Withdrawal {
	t.Helper()
	rows, err := f.env.st.ListWithdrawals(context.Background(), 72896)
	if err != nil {
		t.Fatalf("ListWithdrawals: %v", err)
	}
	return rows
}

func (f *withdrawFixture) seedUserState(t *testing.T, watchedTo int) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(f.dir, "registry.db"))
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT OR REPLACE INTO user_state (tmdb_id, favorited, watched_to, last_seen)
VALUES (?, 1, ?, ?)`, 72896, watchedTo, time.Now().Unix()); err != nil {
		t.Fatalf("insert user_state: %v", err)
	}
}

func TestWithdrawRejectsAmbiguousScope(t *testing.T) {
	f := newWithdrawFixture(t)
	for _, args := range [][]string{
		{"--season", "0"},
		{"--episode=0"},
		{"--season=0", "--episode=0"},
		{"--season", "1"},
		{"--season", "-1", "--episode", "1"},
		{"--list", "--apply"},
		{"--list", "--episode", "1"},
		{"--plan-out="},
		{"extra"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			if out, _, err := runRK(t, f.args(args...)...); err == nil {
				t.Fatalf("accepted conflicting flags: %s", out)
			}
		})
	}
}

func TestWithdrawApplyChecksPlanSelectors(t *testing.T) {
	f := newWithdrawFixture(t)
	f.env.addTitle(t, 12345, "另一部")
	path := f.seedStable(t, 1, 1)
	plan := filepath.Join(f.dir, "episode.json")
	if out, _, err := runRK(t, f.args("--season=1", "--episode=1", "--plan-out", plan)...); err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	apply := []string{"--config", f.dir, "library", "withdraw", "--apply", "--plan", plan}
	for _, extra := range [][]string{
		{"--title=12345"},
		{"--title=72896"},
		{"--media-root", f.mediaRoot},
		{"--stored-root", f.mediaRoot},
		{"--title=我家的熊孩子", "--season=1", "--episode=1", "--media-type=tv"},
		{"--title=12345", "--title=72896"},
		{"--plan", plan},
		{"--title="},
		{"--media-type=movie"},
		{"--season=1", "--episode=2"},
		{"--season=0", "--episode=0"},
		{"--plan-out", filepath.Join(f.dir, "other.json")},
		{"--note", "覆盖计划里的备注"},
		{"stray"},
	} {
		if out, _, err := runRK(t, append(apply, extra...)...); err == nil {
			t.Fatalf("accepted %v: %s", extra, out)
		}
	}
	edited, err := loadWithdrawPlan(plan)
	if err != nil {
		t.Fatal(err)
	}
	edited.Entries[0].Episode++
	body, err := json.Marshal(edited)
	if err != nil {
		t.Fatal(err)
	}
	tampered := filepath.Join(f.dir, "tampered.json")
	if err := os.WriteFile(tampered, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := f.withdraw(t, "--apply", "--plan", tampered); err == nil {
		t.Fatalf("accepted an entry for another episode: %s", out)
	}
	if got := f.markers(t); len(got) != 0 {
		t.Fatalf("rejected arguments persisted markers: %+v", got)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("rejected arguments changed the file: %v", err)
	}
	if out, _, err := runRK(t, apply...); err != nil {
		t.Fatalf("apply without overrides: %v\n%s", err, out)
	}
}

// TestWithdrawPreviewIsReadOnlyAndPlanIs0600 pins the preview contract: no marker,
// no deletion, no schema migration, and a plan file that is 0600 and carries the
// exact approved bytes.
func TestWithdrawPreviewIsReadOnlyAndPlanIs0600(t *testing.T) {
	fixture := newWithdrawFixture(t)
	e01 := fixture.seedStable(t, 1, 1)
	e02 := fixture.seedStable(t, 1, 2)
	planPath := filepath.Join(fixture.dir, "withdraw-plan.json")

	out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...)
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	report := decodeWithdrawReport(t, out)
	if run := decodeWithdrawRun(t, out); run.Mode != withdrawPreview || run.Status != "preview" || report.Outcome != planned || report.Changed || report.PlannedBytes == 0 || report.Bytes != 0 {
		t.Fatalf("expected a preview without actual deletions: %s", out)
	}
	if report.PlannedItems != 2 || report.Deleted != 0 {
		t.Fatalf("planned=%d deleted=%d, want 2/0", report.PlannedItems, report.Deleted)
	}
	if got := fixture.markers(t); len(got) != 0 {
		t.Fatalf("preview persisted %d markers, want 0", len(got))
	}
	for _, path := range []string{e01, e02} {
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("preview removed %s: %v", path, statErr)
		}
	}

	info, err := os.Stat(planPath)
	if err != nil {
		t.Fatalf("stat plan: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("plan mode = %04o, want 0600", perm)
	}
	plan, err := loadWithdrawPlan(planPath)
	if err != nil {
		t.Fatalf("load plan: %v", err)
	}
	if plan.Version != withdrawPlanVersion || plan.Scope != registry.WithdrawalScopeTitle {
		t.Fatalf("plan version/scope = %d/%s", plan.Version, plan.Scope)
	}
	if strings.TrimSpace(plan.IntentID) == "" {
		t.Fatal("plan has no intent_id")
	}
	if plan.ApprovedActiveID != 0 || plan.ApprovedRestoredID != 0 {
		t.Fatalf("fresh plan active/restored ids = %d/%d, want 0/0", plan.ApprovedActiveID, plan.ApprovedRestoredID)
	}
	if len(plan.Entries) != 2 {
		t.Fatalf("plan entries = %d, want 2", len(plan.Entries))
	}
	for _, entry := range plan.Entries {
		if entry.Action != withdrawActionDeleteFile {
			t.Fatalf("plan entry %q action = %q, want delete-file", entry.Path, entry.Action)
		}
		if strings.TrimSpace(entry.Content) == "" {
			t.Fatalf("plan entry %q has no approved bytes", entry.Path)
		}
		if !strings.Contains(entry.Content, fmt.Sprintf("ep=%d", entry.Episode)) {
			t.Fatalf("plan entry %q approved unexpected bytes %q", entry.Path, entry.Content)
		}
		if entry.ResolvedPath == "" || entry.ResolvedDir == "" {
			t.Fatalf("plan entry %q lacks resolved path/dir", entry.Path)
		}
	}

	// A second preview must not overwrite the plan (0600 exclusive creation).
	out, err = runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...)
	if err == nil {
		t.Fatalf("second --plan-out succeeded, want refusal:\n%s", out)
	}
	if !errors.Is(err, libraryfile.ErrFileExists) || !strings.Contains(out, "plan_exists") {
		t.Fatalf("second --plan-out error = %v\n%s", err, out)
	}
}

// TestWithdrawPreviewOnOldSchemaDoesNotMigrate pins the read-only rule for the
// new command: an old registry without the withdrawal table is reported, not
// upgraded by a preview.
func TestWithdrawPreviewOnOldSchemaDoesNotMigrate(t *testing.T) {
	fixture := newWithdrawFixture(t)
	fixture.seedStable(t, 1, 1)
	db, err := sql.Open("sqlite", filepath.Join(fixture.dir, "registry.db"))
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	if _, err := db.Exec(`DROP TABLE withdrawal`); err != nil {
		t.Fatalf("drop withdrawal: %v", err)
	}
	db.Close()

	out, err := runCLIWithContext(t, context.Background(), fixture.args()...)
	if err == nil {
		t.Fatalf("preview on old schema succeeded, want schema-upgrade refusal:\n%s", out)
	}
	if !errors.Is(err, store.ErrSchemaIncompatible) {
		t.Fatalf("preview error does not name the schema upgrade: %v\n%s", err, out)
	}
	db, err = sql.Open("sqlite", filepath.Join(fixture.dir, "registry.db"))
	if err != nil {
		t.Fatalf("reopen raw db: %v", err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='withdrawal'`).Scan(&count); err != nil {
		t.Fatalf("inspect schema: %v", err)
	}
	if count != 0 {
		t.Fatalf("preview created the withdrawal table (count=%d)", count)
	}
}

// TestWithdrawEpisodeKeepsEverythingElse applies a single-episode withdrawal and
// checks the preserved facts: other episodes, the title/episode rows, favorites,
// watch progress, MP4, and unrelated directories.
func TestWithdrawEpisodeKeepsEverythingElse(t *testing.T) {
	fixture := newWithdrawFixture(t)
	e01 := fixture.seedStable(t, 1, 1)
	e02 := fixture.seedStable(t, 1, 2)
	fixture.seedUserState(t, 2)
	// MP4 in the same title directory, registered as kind=mp4.
	mp4Path := filepath.Join(filepath.Dir(e01), "我家的熊孩子 S01E01.mp4")
	if err := os.WriteFile(mp4Path, []byte("not really an mp4"), 0o644); err != nil {
		t.Fatalf("write mp4: %v", err)
	}
	tmdb, season, episode, kind := int64(72896), 1, 1, "mp4"
	if err := fixture.env.st.WriteArtifact(context.Background(), &registry.Artifact{
		TMDBID: &tmdb, Season: &season, Episode: &episode, Path: &mp4Path, Kind: &kind,
	}); err != nil {
		t.Fatalf("WriteArtifact(mp4): %v", err)
	}
	// Another work in another directory.
	otherDir := filepath.Join(fixture.mediaRoot, "tv", "别的剧 (2024)")
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatalf("mkdir other: %v", err)
	}
	otherFile := filepath.Join(otherDir, "别的剧 S01E01.strm")
	if err := os.WriteFile(otherFile, []byte("http://rk.test:7570/hls?tmdb=999&type=tv&season=1&ep=1\n"), 0o644); err != nil {
		t.Fatalf("write other: %v", err)
	}
	planPath := filepath.Join(fixture.dir, "episode-plan.json")

	out, err := runCLIWithContext(t, context.Background(),
		fixture.args("--season", "1", "--episode", "1", "--plan-out", planPath)...)
	if err != nil {
		t.Fatalf("preview S01E01: %v\n%s", err, out)
	}
	report := decodeWithdrawReport(t, out)
	if report.PlannedItems != 1 {
		t.Fatalf("planned=%d, want 1 (only the E01 strm)\n%s", report.PlannedItems, out)
	}
	counts := withdrawStatuses(report)
	if counts[withdrawStatusMP4] != 1 {
		t.Fatalf("mp4 not reported as preserved: %+v\n%s", counts, out)
	}

	out, err = runCLIWithContext(t, context.Background(),
		fixture.args("--apply", "--plan", planPath)...)
	if err != nil {
		t.Fatalf("apply S01E01: %v\n%s", err, out)
	}
	report = decodeWithdrawReport(t, out)
	if report.Deleted != 1 || report.RowsRemoved != 1 {
		t.Fatalf("deleted=%d rows_removed=%d, want 1/1\n%s", report.Deleted, report.RowsRemoved, out)
	}
	if _, statErr := os.Stat(e01); !os.IsNotExist(statErr) {
		t.Fatalf("E01 strm still exists (err=%v)", statErr)
	}
	if _, statErr := os.Stat(e02); statErr != nil {
		t.Fatalf("E02 strm was touched: %v", statErr)
	}
	if _, statErr := os.Stat(mp4Path); statErr != nil {
		t.Fatalf("MP4 was removed: %v", statErr)
	}
	if _, statErr := os.Stat(otherFile); statErr != nil {
		t.Fatalf("other work's file was removed: %v", statErr)
	}
	rows, err := fixture.env.st.ListArtifactsByPath(context.Background(), e01)
	if err != nil || len(rows) != 0 {
		t.Fatalf("E01 strm registration still present: %d rows, err=%v", len(rows), err)
	}
	if rows, _ := fixture.env.st.ListArtifactsByPath(context.Background(), e02); len(rows) != 1 {
		t.Fatalf("E02 registration = %d rows, want 1", len(rows))
	}
	if rows, _ := fixture.env.st.ListArtifactsByPath(context.Background(), mp4Path); len(rows) != 1 {
		t.Fatalf("MP4 registration = %d rows, want 1", len(rows))
	}
	title, err := fixture.env.st.GetTitle(context.Background(), 72896)
	if err != nil {
		t.Fatalf("GetTitle: %v", err)
	}
	if title.State != registry.StateAvailable {
		t.Fatalf("title state = %s, want Available (withdraw must not transition)", title.State)
	}
	episodes, err := fixture.env.st.ListEpisodes(context.Background(), 72896, 1, 0)
	if err != nil {
		t.Fatalf("ListEpisodes: %v", err)
	}
	if len(episodes) != 2 {
		t.Fatalf("episode rows = %d, want 2 (rows preserved)", len(episodes))
	}
	states, err := fixture.env.st.ListUserStates(context.Background())
	if err != nil {
		t.Fatalf("ListUserStates: %v", err)
	}
	if len(states) != 1 || states[0].TMDBID != 72896 {
		t.Fatalf("user_state = %+v, want the favorite/watch row preserved", states)
	}
	// The title directory must survive: it still holds E02 + the MP4.
	if _, statErr := os.Stat(filepath.Dir(e01)); statErr != nil {
		t.Fatalf("title directory removed although not empty: %v", statErr)
	}

	// The marker is persisted and visible.
	if markers := fixture.markers(t); len(markers) != 1 ||
		markers[0].Scope != registry.WithdrawalScopeEpisode ||
		markers[0].Season == nil || *markers[0].Season != 1 ||
		markers[0].Episode == nil || *markers[0].Episode != 1 {
		t.Fatalf("markers = %+v, want one S01E01 episode marker", markers)
	}
	// library check stays clean: the withdrawn coordinate is not an inconsistency.
	out, err = runCLIWithContext(t, context.Background(), "--config", fixture.dir, "library", "check")
	if err != nil {
		t.Fatalf("library check after withdrawal: %v\n%s", err, out)
	}
	if !strings.Contains(out, "withdrawn: 1 markers") {
		t.Fatalf("library check does not show the withdrawal state:\n%s", out)
	}
}

// TestWithdrawTitleCoversFutureEpisodesAndRefillGuard covers the work-level
// marker: existing files are removed, a future episode cannot be written through
// the normal store/materialize paths, and restoring re-opens the coordinate.
func TestWithdrawTitleCoversFutureEpisodesAndRefillGuard(t *testing.T) {
	fixture := newWithdrawFixture(t)
	rootAlias := filepath.Join(t.TempDir(), "data")
	if err := os.Symlink(fixture.dir, rootAlias); err != nil {
		t.Fatal(err)
	}
	fixture.mediaRoot = filepath.Join(rootAlias, "media")
	fixture.seedStable(t, 1, 1)
	fixture.env.addEpisode(t, 72896, 2, 1, store.EpisodeStateMaterialized)
	fixture.seedStable(t, 2, 1)
	planPath := filepath.Join(fixture.dir, "title-plan.json")

	out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...)
	if err != nil {
		t.Fatalf("preview title: %v\n%s", err, out)
	}
	out, err = runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
	if err != nil {
		t.Fatalf("apply title: %v\n%s", err, out)
	}
	report := decodeWithdrawReport(t, out)
	if report.Deleted != 2 {
		t.Fatalf("deleted=%d, want 2 (both seasons)\n%s", report.Deleted, out)
	}
	titleDir := filepath.Dir(fixture.expectedPath(t, 1, 1))
	if _, statErr := os.Stat(titleDir); !os.IsNotExist(statErr) {
		t.Fatalf("empty title directory was not removed (err=%v)", statErr)
	}

	// A future episode has no artifact yet; the store guard must refuse one.
	futureSeason, futureEpisode := 3, 1
	futurePath := fixture.expectedPath(t, futureSeason, futureEpisode)
	tmdb := int64(72896)
	kind := "strm"
	err = fixture.env.st.WriteArtifact(context.Background(), &registry.Artifact{
		TMDBID: &tmdb, Season: &futureSeason, Episode: &futureEpisode, Path: &futurePath, Kind: &kind,
	})
	if !errors.Is(err, store.ErrWithdrawn) {
		t.Fatalf("WriteArtifact(future S03E01) error = %v, want ErrWithdrawn", err)
	}
	// Reconcile must not re-register a trustworthy file that appeared after the
	// withdrawal (the post-write race / an external copy).
	if err := os.MkdirAll(filepath.Dir(futurePath), 0o755); err != nil {
		t.Fatalf("mkdir future: %v", err)
	}
	content := "http://rk.test:7570/hls?tmdb=72896&type=tv&season=3&ep=1\n"
	if err := os.WriteFile(futurePath, []byte(content), 0o644); err != nil {
		t.Fatalf("write future strm: %v", err)
	}
	out, err = runCLIWithContext(t, context.Background(),
		"--config", fixture.dir, "library", "reconcile", "--media-root", fixture.mediaRoot, "--apply")
	if err != nil {
		t.Fatalf("reconcile after withdrawal: %v\n%s", err, out)
	}
	if rows, _ := fixture.env.st.ListArtifactsByPath(context.Background(), futurePath); len(rows) != 0 {
		t.Fatalf("reconcile re-registered a withdrawn coordinate: %d rows", len(rows))
	}
	if !strings.Contains(out, "withdrawn") {
		t.Fatalf("reconcile output does not report the withdrawn skip:\n%s", out)
	}

	// Restoring the title marker allows a normal write again.
	out, err = runCLIWithContext(t, context.Background(), fixture.restoreArgs("--apply")...)
	if err != nil {
		t.Fatalf("restore title: %v\n%s", err, out)
	}
	if markers := fixture.markers(t); len(markers) != 0 {
		t.Fatalf("restore left markers: %+v", markers)
	}
	if err := fixture.env.st.WriteArtifact(context.Background(), &registry.Artifact{
		TMDBID: &tmdb, Season: &futureSeason, Episode: &futureEpisode, Path: &futurePath, Kind: &kind,
	}); err != nil {
		t.Fatalf("WriteArtifact after restore: %v (want allowed)", err)
	}
}

// TestWithdrawStackedRestoreRemovesExactlyOneMarker covers title+episode stacking.
func TestWithdrawStackedRestoreRemovesExactlyOneMarker(t *testing.T) {
	fixture := newWithdrawFixture(t)
	fixture.seedStable(t, 1, 1)
	fixture.env.addEpisode(t, 72896, 2, 1, store.EpisodeStateMaterialized)
	fixture.seedStable(t, 2, 1)

	// Episode marker first, then title marker.
	episodePlan := filepath.Join(fixture.dir, "e01-plan.json")
	if out, err := runCLIWithContext(t, context.Background(),
		fixture.args("--season", "1", "--episode", "1", "--plan-out", episodePlan)...); err != nil {
		t.Fatalf("preview episode: %v\n%s", err, out)
	}
	if out, err := runCLIWithContext(t, context.Background(),
		fixture.args("--apply", "--plan", episodePlan)...); err != nil {
		t.Fatalf("apply episode: %v\n%s", err, out)
	}
	titlePlan := filepath.Join(fixture.dir, "title-plan-2.json")
	if out, err := runCLIWithContext(t, context.Background(),
		fixture.args("--plan-out", titlePlan)...); err != nil {
		t.Fatalf("preview title: %v\n%s", err, out)
	}
	if out, err := runCLIWithContext(t, context.Background(),
		fixture.args("--apply", "--plan", titlePlan)...); err != nil {
		t.Fatalf("apply title: %v\n%s", err, out)
	}
	if markers := fixture.markers(t); len(markers) != 2 {
		t.Fatalf("markers = %d, want 2 (title + S01E01)", len(markers))
	}

	// Restore the episode marker only: the title marker still blocks it.
	out, err := runCLIWithContext(t, context.Background(),
		fixture.restoreArgs("--season", "1", "--episode", "1", "--apply")...)
	if err != nil {
		t.Fatalf("restore episode: %v\n%s", err, out)
	}
	if !strings.Contains(out, "title marker still blocks") {
		t.Fatalf("restore report does not warn that the title marker still blocks:\n%s", out)
	}
	blocked, err := fixture.env.st.WithdrawalBlocks(context.Background(), 72896, 1, 1)
	if err != nil || !blocked {
		t.Fatalf("after episode restore blocked=%v err=%v, want true (title marker remains)", blocked, err)
	}
	if markers := fixture.markers(t); len(markers) != 1 || markers[0].Scope != registry.WithdrawalScopeTitle {
		t.Fatalf("markers after episode restore = %+v, want only the title marker", markers)
	}

	// Restore the title marker: nothing left, both scopes free.
	out, err = runCLIWithContext(t, context.Background(), fixture.restoreArgs("--apply")...)
	if err != nil {
		t.Fatalf("restore title: %v\n%s", err, out)
	}
	if markers := fixture.markers(t); len(markers) != 0 {
		t.Fatalf("markers after title restore = %+v, want none", markers)
	}

	// Restore is idempotent: a second preview/apply reports marker_missing.
	out, err = runCLIWithContext(t, context.Background(), fixture.restoreArgs("--apply")...)
	if err != nil {
		t.Fatalf("idempotent restore: %v\n%s", err, out)
	}
	if !strings.Contains(out, withdrawStatusRemoveMissing) {
		t.Fatalf("second restore did not report marker_missing:\n%s", out)
	}
}

// TestWithdrawPlanRefusesWorldChanges covers the plan-binding boundary: an edited
// root identity, a replaced media root, a changed file and a moved registration
// must not be acted on.
func TestWithdrawPlanRefusesWorldChanges(t *testing.T) {
	fixture := newWithdrawFixture(t)
	path := fixture.seedStable(t, 1, 1)
	planPath := filepath.Join(fixture.dir, "bind-plan.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...); err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}

	// 1. Editing root_identified=false cannot opt out on a machine that can prove
	//    the identity (unix); on platforms without identity the plan already says
	//    false and this sub-check is a no-op.
	body, err := os.ReadFile(planPath)
	if err != nil {
		t.Fatalf("read plan: %v", err)
	}
	var plan withdrawPlan
	if err := json.Unmarshal(body, &plan); err != nil {
		t.Fatalf("decode plan: %v", err)
	}
	if plan.RootIdentified {
		edited := plan
		edited.RootIdentified = false
		editedBody, _ := json.Marshal(edited)
		if err := os.WriteFile(planPath, editedBody, 0o600); err != nil {
			t.Fatalf("write edited plan: %v", err)
		}
		out, err := runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
		if err == nil {
			t.Fatalf("apply accepted an opted-out root identity:\n%s", out)
		}
		run := decodeWithdrawRun(t, out)
		if len(run.Errors) != 1 || run.Errors[0].Code != withdrawStatusRootChange || run.Summary.NotRun != 1 {
			t.Fatalf("root-identity refusal = %v", err)
		}
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("file was removed by a refused plan: %v", statErr)
		}
		// Restore the original plan for the remaining checks.
		if err := os.WriteFile(planPath, body, 0o600); err != nil {
			t.Fatalf("restore plan: %v", err)
		}
	}

	// 2. A stale file rejects the plan before the first marker.
	if err := os.WriteFile(path, []byte("http://rk.test:7570/hls?tmdb=72896&type=tv&season=1&ep=2\n"), 0o644); err != nil {
		t.Fatalf("change file: %v", err)
	}
	out, err := runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
	requireWithdrawExit(t, out, err, 2, "rejected")
	report := decodeWithdrawReport(t, out)
	// The rewritten file is a valid rk strm for another episode: the stable
	// coordinate re-check catches it as ownership_changed (before the byte compare).
	if report.Deleted != 0 || withdrawStatuses(report)[withdrawStatusOwnershipChanged] != 1 {
		t.Fatalf("changed-file apply = %+v\n%s", withdrawStatuses(report), out)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("changed file was removed: %v", statErr)
	}
	fixture.checkUntouched(t, path)

	// 3. Registration moved to another episode after the preview: skip, no delete.
	fixture2 := newWithdrawFixture(t)
	path2 := fixture2.seedStable(t, 1, 1)
	planPath2 := filepath.Join(fixture2.dir, "bind-plan-2.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture2.args("--plan-out", planPath2)...); err != nil {
		t.Fatalf("preview2: %v\n%s", err, out)
	}
	rows, err := fixture2.env.st.ListArtifactsByPath(context.Background(), path2)
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListArtifactsByPath: %d rows, err=%v", len(rows), err)
	}
	// Fixture setup only: move the registration to another episode in place.
	db, dbErr := sql.Open("sqlite", filepath.Join(fixture2.dir, "registry.db"))
	if dbErr != nil {
		t.Fatalf("open raw db: %v", dbErr)
	}
	if _, execErr := db.Exec(`UPDATE artifact SET episode = 2 WHERE id = ?`, rows[0].ID); execErr != nil {
		db.Close()
		t.Fatalf("rewrite artifact: %v", execErr)
	}
	db.Close()
	out, err = runCLIWithContext(t, context.Background(), fixture2.args("--apply", "--plan", planPath2)...)
	requireWithdrawExit(t, out, err, 2, "rejected")
	report2 := decodeWithdrawReport(t, out)
	if report2.Deleted != 0 || withdrawStatuses(report2)[withdrawStatusRegChange] != 1 {
		t.Fatalf("moved-registration apply = %+v\n%s", withdrawStatuses(report2), out)
	}
	if _, statErr := os.Stat(path2); statErr != nil {
		t.Fatalf("file removed despite moved registration: %v", statErr)
	}

	// 4. Replaced media root between preview and apply: refused before the helper
	//    touches anything (plan validation happens before the marker is written).
	fixture3 := newWithdrawFixture(t)
	fixture3.seedStable(t, 1, 1)
	planPath3 := filepath.Join(fixture3.dir, "bind-plan-3.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture3.args("--plan-out", planPath3)...); err != nil {
		t.Fatalf("preview3: %v\n%s", err, out)
	}
	otherRoot := filepath.Join(fixture3.dir, "media-replaced")
	if err := os.Rename(fixture3.mediaRoot, otherRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(fixture3.mediaRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	out, err = runCLIWithContext(t, context.Background(), fixture3.args("--apply", "--plan", planPath3)...)
	requireWithdrawExit(t, out, err, 2, "rejected")
	fixture3.mediaRoot = otherRoot
	if markers := fixture3.markers(t); len(markers) != 0 {
		t.Fatalf("refused apply still wrote a marker: %+v", markers)
	}
	if _, statErr := os.Stat(fixture3.expectedPath(t, 1, 1)); statErr != nil {
		t.Fatalf("file was removed by a plan for another root: %v", statErr)
	}
}

// TestWithdrawReplayConvergesAfterInterruption pins the crash-recovery order:
// the file is gone but the registration remains, so the same plan finishes the
// row-only half.
func TestWithdrawReplayConvergesAfterInterruption(t *testing.T) {
	fixture := newWithdrawFixture(t)
	path := fixture.seedStable(t, 1, 1)
	planPath := filepath.Join(fixture.dir, "interrupted-plan.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...); err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(fixture.dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER keep_registration BEFORE DELETE ON artifact
BEGIN SELECT RAISE(ABORT, 'registration cleanup failed'); END`); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	out, err := runCLIWithContext(t, ctx, fixture.args("--apply", "--plan", planPath)...)
	requireWithdrawExit(t, out, err, 1, "partial")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected the file to be gone: %v", err)
	}
	if rows, err := fixture.env.st.ListArtifactsByPath(ctx, path); err != nil || len(rows) != 1 {
		t.Fatalf("expected the registration to remain: %v, %v", rows, err)
	}
	report := decodeWithdrawReport(t, out)
	if report.Deleted != 1 || report.RowsRemoved != 0 || report.Bytes != info.Size() || withdrawStatuses(report)[withdrawStatusDeleteFailed] != 1 ||
		!strings.Contains(out, "Record cleanup incomplete") {
		t.Fatalf("inaccurate file and registration counts: %s", out)
	}
	if _, err := db.Exec(`DROP TRIGGER keep_registration`); err != nil {
		t.Fatal(err)
	}
	out, err = runCLIWithContext(t, ctx, fixture.args("--apply", "--plan", planPath)...)
	if err != nil {
		t.Fatalf("apply after interruption: %v\n%s", err, out)
	}
	report = decodeWithdrawReport(t, out)
	if withdrawStatuses(report)[withdrawStatusRowOnly] != 1 || report.RowsRemoved != 1 || report.Deleted != 0 || report.Bytes != 0 {
		t.Fatalf("interrupted apply = %+v\n%s", withdrawStatuses(report), out)
	}
	if rows, _ := fixture.env.st.ListArtifactsByPath(context.Background(), path); len(rows) != 0 {
		t.Fatalf("registration survived the replay: %d rows", len(rows))
	}
	// A second replay is a no-op ("already gone"), not a failure. Apply reads the
	// plan, so it also works without repeating --title.
	out, err = runCLIWithContext(t, context.Background(),
		"--config", fixture.dir, "--json", "library", "withdraw",
		"--apply", "--plan", planPath)
	if err != nil {
		t.Fatalf("second apply: %v\n%s", err, out)
	}
	if !strings.Contains(out, withdrawStatusAlreadyGone) {
		t.Fatalf("second apply did not converge to already_gone:\n%s", out)
	}
}

// TestWithdrawPreservesForeignAndMismatchedFiles pins the protected cases.
func TestWithdrawPreservesForeignAndMismatchedFiles(t *testing.T) {
	fixture := newWithdrawFixture(t)
	// A strm that is not an rk address cannot prove ownership, so it is not
	// deletable on path+episode alone.
	kind := "cms"
	locator := "demoalpha|145126"
	priority := 10
	if _, err := fixture.env.st.UpsertSource(context.Background(), &registry.Source{
		TMDBID: registryInt64Ptr(72896), Season: registryIntPtr(1), Episode: registryIntPtr(1),
		Kind: &kind, Locator: &locator, Priority: &priority,
	}); err != nil {
		t.Fatalf("UpsertSource: %v", err)
	}
	unproven := fixture.seedForeignAddress(t, 1, 1)
	// A registered strm whose stable content names another episode: the row path
	// and content disagree, so deletion could hit the wrong episode.
	wrong := filepath.Join(fixture.mediaRoot, "tv", "我家的熊孩子", "我家的熊孩子 S01E02.strm")
	if err := os.MkdirAll(filepath.Dir(wrong), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(wrong, []byte("http://rk.test:7570/hls?tmdb=72896&type=tv&season=1&ep=3\n"), 0o644); err != nil {
		t.Fatalf("write wrong: %v", err)
	}
	fixture.env.addArtifact(t, 72896, 1, 2, wrong)
	// A real video at the expected path.
	foreign := filepath.Join(fixture.mediaRoot, "tv", "我家的熊孩子", "我家的熊孩子 S01E03.strm")
	if err := os.WriteFile(foreign, []byte("not an rk strm"), 0o644); err != nil {
		t.Fatalf("write foreign: %v", err)
	}
	fixture.env.addArtifact(t, 72896, 1, 3, foreign)
	planPath := filepath.Join(fixture.dir, "protected-plan.json")

	out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...)
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	report := decodeWithdrawReport(t, out)
	counts := withdrawStatuses(report)
	if counts[withdrawStatusUntrusted] != 1 {
		t.Fatalf("untrusted content not reported: %+v\n%s", counts, out)
	}
	if counts[withdrawStatusForeign] != 2 {
		t.Fatalf("foreign file not reported: %+v\n%s", counts, out)
	}
	if report.PlannedItems != 0 {
		t.Fatalf("planned=%d, want 0", report.PlannedItems)
	}
	out, err = runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, out)
	}
	report = decodeWithdrawReport(t, out)
	if withdrawStatuses(report)[withdrawStatusDeleted] != 0 {
		t.Fatalf("withdraw deleted a protected file: %+v\n%s", withdrawStatuses(report), out)
	}
	for _, path := range []string{unproven, wrong, foreign} {
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("protected file %q was removed: %v", path, statErr)
		}
	}
}

// TestWithdrawPartialChangeKeepsTheRestAndConverges covers an apply where one
// planned file changed after the preview: the other entries still go through,
// the changed one is protected, and a fresh preview finishes it.
func TestWithdrawPartialChangeKeepsTheRestAndConverges(t *testing.T) {
	fixture := newWithdrawFixture(t)
	e01 := fixture.seedStable(t, 1, 1)
	e02 := fixture.seedStable(t, 1, 2)
	planPath := filepath.Join(fixture.dir, "partial-plan.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...); err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	changed := "http://rk.test:7570/hls?tmdb=72896&type=tv&season=1&ep=2&v=2\n"
	original := withdrawBeforeEntry
	t.Cleanup(func() { withdrawBeforeEntry = original })
	withdrawBeforeEntry = func() {
		withdrawBeforeEntry = original
		if err := os.WriteFile(e02, []byte(changed), 0o644); err != nil {
			t.Fatalf("rewrite E02: %v", err)
		}
	}
	out, err := runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
	requireWithdrawExit(t, out, err, 1, "partial")
	report := decodeWithdrawReport(t, out)
	if withdrawStatuses(report)[withdrawStatusContentChange] != 1 {
		t.Fatalf("changed file not reported: %+v\n%s", withdrawStatuses(report), out)
	}
	if _, statErr := os.Stat(e01); !os.IsNotExist(statErr) {
		t.Fatalf("unchanged E01 was not deleted (err=%v)", statErr)
	}
	if body, err := os.ReadFile(e02); err != nil || string(body) != changed {
		t.Fatalf("changed E02 was modified: %q err=%v", body, err)
	}
	if rows, _ := fixture.env.st.ListArtifactsByPath(context.Background(), e02); len(rows) != 1 {
		t.Fatalf("changed E02 registration was removed: %d rows", len(rows))
	}

	// A fresh preview sees the new bytes and can finish; the marker already exists.
	freshPlan := filepath.Join(fixture.dir, "partial-plan-2.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", freshPlan)...); err != nil {
		t.Fatalf("second preview: %v\n%s", err, out)
	}
	out, err = runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", freshPlan)...)
	if err != nil {
		t.Fatalf("second apply: %v\n%s", err, out)
	}
	if _, statErr := os.Stat(e02); !os.IsNotExist(statErr) {
		t.Fatalf("E02 still exists after the fresh plan (err=%v)", statErr)
	}
	if rows, _ := fixture.env.st.ListArtifactsByPath(context.Background(), e02); len(rows) != 0 {
		t.Fatalf("E02 registration survived: %d rows", len(rows))
	}
}

// TestWithdrawDeleteFailureKeepsIntentAndConverges injects a real unlink failure
// by making the directory read-only: apply must report delete_failed, keep the
// file and the registration, and the same plan must converge after the operator
// fixes the permission.
func TestWithdrawDeleteFailureKeepsIntentAndConverges(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission-based unlink injection is ineffective as root")
	}
	fixture := newWithdrawFixture(t)
	path := fixture.seedStable(t, 1, 1)
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatalf("chmod read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	planPath := filepath.Join(fixture.dir, "perm-plan.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...); err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	out, err := runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
	requireWithdrawExit(t, out, err, 1, "partial")
	report := decodeWithdrawReport(t, out)
	if withdrawStatuses(report)[withdrawStatusDeleteFailed] != 1 {
		t.Fatalf("delete failure not reported: %+v\n%s", withdrawStatuses(report), out)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("file disappeared despite the failed unlink: %v", statErr)
	}
	if rows, _ := fixture.env.st.ListArtifactsByPath(context.Background(), path); len(rows) != 1 {
		t.Fatalf("registration removed despite the failed unlink: %d rows", len(rows))
	}
	if markers := fixture.markers(t); len(markers) != 1 {
		t.Fatalf("intent marker = %d, want 1 (persisted before the failed delete)", len(markers))
	}

	// Fix the permission and replay the same plan.
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("chmod writable: %v", err)
	}
	out, err = runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
	if err != nil {
		t.Fatalf("replay: %v\n%s", err, out)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("replay did not delete the file (err=%v)", statErr)
	}
	if rows, _ := fixture.env.st.ListArtifactsByPath(context.Background(), path); len(rows) != 0 {
		t.Fatalf("replay did not remove the registration: %d rows", len(rows))
	}
}

// TestWithdrawStoredRootRebasesTheDeletionPath covers a registry written by the
// container spelling (/data/media/...): the preview must plan the local path while
// the conditional registration delete keeps using the stored path.
func TestWithdrawStoredRootRebasesTheDeletionPath(t *testing.T) {
	fixture := newWithdrawFixture(t)
	sibling := fixture.expectedPath(t, 1, 1)
	local := sibling + " \t"
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(sibling, []byte("another file"), 0o644); err != nil {
		t.Fatal(err)
	}
	content := "http://rk.test:7570/hls?tmdb=72896&type=tv&season=1&ep=1\n"
	if err := os.WriteFile(local, []byte(content), 0o644); err != nil {
		t.Fatalf("write strm: %v", err)
	}
	storedPath := filepath.Join("/data/media", strings.TrimPrefix(local, fixture.mediaRoot))
	fixture.env.addArtifact(t, 72896, 1, 1, storedPath)
	planPath := filepath.Join(fixture.dir, "stored-root-plan.json")

	out, err := runCLIWithContext(t, context.Background(),
		fixture.args("--stored-root", "/data/media", "--plan-out", planPath)...)
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	plan, err := loadWithdrawPlan(planPath)
	if err != nil {
		t.Fatalf("load plan: %v", err)
	}
	if len(plan.Entries) != 1 {
		t.Fatalf("plan entries = %d, want 1", len(plan.Entries))
	}
	entry := plan.Entries[0]
	if filepath.Clean(entry.Path) != filepath.Clean(local) {
		t.Fatalf("plan local path = %q, want %q", entry.Path, local)
	}
	if entry.RegistryPath != storedPath {
		t.Fatalf("plan registry path = %q, want %q", entry.RegistryPath, storedPath)
	}
	out, err = runCLIWithContext(t, context.Background(),
		fixture.args("--apply", "--plan", planPath)...)
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, out)
	}
	report := decodeWithdrawReport(t, out)
	if report.Deleted != 1 || report.RowsRemoved != 1 {
		t.Fatalf("stored-root apply = %+v\n%s", withdrawStatuses(report), out)
	}
	if _, statErr := os.Stat(local); !os.IsNotExist(statErr) {
		t.Fatalf("local file not deleted (err=%v)", statErr)
	}
	if body, err := os.ReadFile(sibling); err != nil || string(body) != "another file" {
		t.Fatalf("sibling = %q, err = %v", body, err)
	}
	if rows, _ := fixture.env.st.ListArtifactsByPath(context.Background(), storedPath); len(rows) != 0 {
		t.Fatalf("stored-path registration survived: %d rows", len(rows))
	}
}

func TestWithdrawResolvePathPreservesNonblankNames(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"show.strm", " show.strm\t", filepath.Join(root, "show.strm ")} {
		want := name
		if !filepath.IsAbs(name) {
			want = filepath.Join(root, name)
		}
		got, err := withdrawResolvePath(root, "", name)
		if err != nil || got != want {
			t.Errorf("resolve %q = %q, %v; want %q", name, got, err, want)
		}
	}
	if _, err := withdrawResolvePath(root, "", " \t "); err == nil {
		t.Error("accepted a blank registry path")
	}
}

// TestWithdrawMovieTitleRemovesStrmKeepsMP4 covers the movie path: a movie has no
// season/episode, only the stable type=movie address is provable, and the MP4 in
// the same directory is preserved (withdrawal does not extend to MP4).
func TestWithdrawMovieTitleRemovesStrmKeepsMP4(t *testing.T) {
	fixture := newWithdrawFixture(t)
	now := int64(1)
	name := "电影样本"
	if err := fixture.env.st.CreateTitle(context.Background(), &registry.Title{
		TMDBID: 55001, MediaType: "movie", NameZH: &name, State: registry.StateAvailable, UpdatedAt: &now,
	}); err != nil {
		t.Fatalf("CreateTitle(movie): %v", err)
	}
	dir := filepath.Join(fixture.mediaRoot, "movies", "电影样本 (2020)")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir movie: %v", err)
	}
	strmPath := filepath.Join(dir, "电影样本.strm")
	content := "http://rk.test:7570/hls?tmdb=55001&type=movie\n"
	if err := os.WriteFile(strmPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write movie strm: %v", err)
	}
	tmdb, kind := int64(55001), "strm"
	if err := fixture.env.st.WriteArtifact(context.Background(), &registry.Artifact{
		TMDBID: &tmdb, Path: &strmPath, Kind: &kind,
	}); err != nil {
		t.Fatalf("WriteArtifact(movie strm): %v", err)
	}
	mp4Path := filepath.Join(dir, "电影样本.mp4")
	if err := os.WriteFile(mp4Path, []byte("mp4 bytes"), 0o644); err != nil {
		t.Fatalf("write movie mp4: %v", err)
	}
	mp4Kind := "mp4"
	if err := fixture.env.st.WriteArtifact(context.Background(), &registry.Artifact{
		TMDBID: &tmdb, Path: &mp4Path, Kind: &mp4Kind,
	}); err != nil {
		t.Fatalf("WriteArtifact(movie mp4): %v", err)
	}
	planPath := filepath.Join(fixture.dir, "movie-plan.json")
	args := []string{"--config", fixture.dir, "--json", "library", "withdraw",
		"--title", "55001", "--media-root", fixture.mediaRoot}
	out, warnings, err := runRK(t, append(args, "--plan-out", planPath)...)
	if !strings.Contains(warnings, "unregistered movie .strm") {
		t.Fatalf("movie preview lost warning: %s", warnings)
	}
	if err != nil {
		t.Fatalf("preview movie: %v\n%s", err, out)
	}
	report := decodeWithdrawReport(t, out)
	if report.PlannedItems != 1 || withdrawStatuses(report)[withdrawStatusMP4] != 1 {
		t.Fatalf("movie preview = %+v\n%s", withdrawStatuses(report), out)
	}
	out, err = runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
	if err != nil {
		t.Fatalf("apply movie: %v\n%s", err, out)
	}
	report = decodeWithdrawReport(t, out)
	if report.Deleted != 1 || report.RowsRemoved != 1 {
		t.Fatalf("movie apply = %+v\n%s", withdrawStatuses(report), out)
	}
	if _, statErr := os.Stat(strmPath); !os.IsNotExist(statErr) {
		t.Fatalf("movie strm not deleted (err=%v)", statErr)
	}
	if _, statErr := os.Stat(mp4Path); statErr != nil {
		t.Fatalf("movie MP4 was deleted: %v", statErr)
	}
	if _, statErr := os.Stat(dir); statErr != nil {
		t.Fatalf("movie directory removed although the MP4 remains: %v", statErr)
	}
	if blocked, err := fixture.env.st.WithdrawalBlocks(context.Background(), 55001, 0, 0); err != nil || !blocked {
		t.Fatalf("movie title marker missing: blocked=%v err=%v", blocked, err)
	}
	// A new movie strm registration is refused while the marker exists.
	newPath := filepath.Join(dir, "电影样本.2.strm")
	if err := fixture.env.st.WriteArtifact(context.Background(), &registry.Artifact{
		TMDBID: &tmdb, Path: &newPath, Kind: &kind,
	}); !errors.Is(err, store.ErrWithdrawn) {
		t.Fatalf("movie WriteArtifact error = %v, want ErrWithdrawn", err)
	}
}

// TestWithdrawNoteIsPersistedInPlanAndMarker pins the operator note path.
func TestWithdrawNoteIsPersistedInPlanAndMarker(t *testing.T) {
	fixture := newWithdrawFixture(t)
	fixture.seedStable(t, 1, 1)
	planPath := filepath.Join(fixture.dir, "note-plan.json")
	out, err := runCLIWithContext(t, context.Background(),
		fixture.args("--note", "owner asked", "--plan-out", planPath)...)
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	plan, err := loadWithdrawPlan(planPath)
	if err != nil {
		t.Fatalf("load plan: %v", err)
	}
	if plan.Note != "owner asked" {
		t.Fatalf("plan note = %q, want the --note value", plan.Note)
	}
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...); err != nil {
		t.Fatalf("apply: %v\n%s", err, out)
	}
	markers := fixture.markers(t)
	if len(markers) != 1 || markers[0].Note == nil || *markers[0].Note != "owner asked" {
		t.Fatalf("marker note = %+v, want the plan note", markers)
	}
}

// TestWithdrawPreservesSymlinkedRegistration pins the link boundary: a registry
// path occupied by a symbolic link (even one pointing at a valid rk strm inside
// the root) is reported and never unlinked, because the target is not the file the
// registration names.
func TestWithdrawPreservesSymlinkedRegistration(t *testing.T) {
	fixture := newWithdrawFixture(t)
	realPath := filepath.Join(fixture.mediaRoot, "elsewhere", "real.strm")
	if err := os.MkdirAll(filepath.Dir(realPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(realPath, []byte("http://rk.test:7570/hls?tmdb=72896&type=tv&season=1&ep=1\n"), 0o644); err != nil {
		t.Fatalf("write target: %v", err)
	}
	linkPath := fixture.expectedPath(t, 1, 1)
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
		t.Fatalf("mkdir link dir: %v", err)
	}
	if err := os.Symlink(realPath, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	fixture.env.addArtifact(t, 72896, 1, 1, linkPath)
	planPath := filepath.Join(fixture.dir, "link-plan.json")
	out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...)
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	report := decodeWithdrawReport(t, out)
	if report.PlannedItems != 0 || withdrawStatuses(report)[withdrawStatusOutsideRoot] != 1 {
		t.Fatalf("symlink preview = %+v\n%s", withdrawStatuses(report), out)
	}
	out, err = runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, out)
	}
	if _, statErr := os.Lstat(linkPath); statErr != nil {
		t.Fatalf("symlink was removed: %v", statErr)
	}
	if _, statErr := os.Stat(realPath); statErr != nil {
		t.Fatalf("symlink target was removed: %v", statErr)
	}
	if rows, _ := fixture.env.st.ListArtifactsByPath(context.Background(), linkPath); len(rows) != 1 {
		t.Fatalf("symlink registration was removed: %d rows", len(rows))
	}
}

// TestWithdrawRefusesSymlinkSwapAfterPreview pins the path-swap boundary: if the
// approved regular file is replaced by a symlink to another rk strm inside the
// root, apply must not delete the link or its target.
func TestWithdrawRefusesSymlinkSwapAfterPreview(t *testing.T) {
	fixture := newWithdrawFixture(t)
	path := fixture.seedStable(t, 1, 1)
	planPath := filepath.Join(fixture.dir, "swap-plan.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...); err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	target := filepath.Join(fixture.mediaRoot, "elsewhere", "other.strm")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.WriteFile(target, []byte("http://rk.test:7570/hls?tmdb=72896&type=tv&season=1&ep=2\n"), 0o644); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove approved file: %v", err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	out, err := runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
	requireWithdrawExit(t, out, err, 2, "rejected")
	if len(fixture.markers(t)) != 0 {
		t.Fatal("stale plan wrote a marker")
	}
	counts := withdrawStatuses(decodeWithdrawReport(t, out))
	if counts[withdrawStatusPathChange] != 1 {
		t.Fatalf("symlink swap not reported as path_changed: %+v\n%s", counts, out)
	}
	if info, statErr := os.Lstat(path); statErr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("swapped symlink was removed (info=%v err=%v)", info, statErr)
	}
	if _, statErr := os.Stat(target); statErr != nil {
		t.Fatalf("symlink target was removed: %v", statErr)
	}
	if rows, _ := fixture.env.st.ListArtifactsByPath(context.Background(), path); len(rows) != 1 {
		t.Fatalf("registration removed despite the path swap: %d rows", len(rows))
	}
}

// TestWithdrawApplyTakesRootFromPlan pins that the documented
// `rk library withdraw --apply --plan FILE` (no --media-root/--title) works: the
// plan names both, and apply still re-validates them.
func TestWithdrawApplyTakesRootFromPlan(t *testing.T) {
	fixture := newWithdrawFixture(t)
	path := fixture.seedStable(t, 1, 1)
	planPath := filepath.Join(fixture.dir, "root-plan.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...); err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	out, err := runCLIWithContext(t, context.Background(),
		"--config", fixture.dir, "--json", "library", "withdraw", "--apply", "--plan", planPath)
	if err != nil {
		t.Fatalf("apply without --title/--media-root: %v\n%s", err, out)
	}
	report := decodeWithdrawReport(t, out)
	if report.Deleted != 1 || report.Items[0].Path != path {
		t.Fatalf("apply-from-plan = %+v\n%s", report, out)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("file not deleted (err=%v)", statErr)
	}
}

// TestWithdrawRowOnlyPlanCannotUpgradeToDeletion pins the row-only action
// contract: a plan previewed when the file was missing has no approved bytes and
// only removes the registration; a file that reappears keeps both file and row.
func TestWithdrawRowOnlyPlanCannotUpgradeToDeletion(t *testing.T) {
	fixture := newWithdrawFixture(t)
	path := fixture.expectedPath(t, 1, 1)
	fixture.env.addArtifact(t, 72896, 1, 1, path) // file never existed
	planPath := filepath.Join(fixture.dir, "row-only-plan.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...); err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	plan, err := loadWithdrawPlan(planPath)
	if err != nil {
		t.Fatalf("load plan: %v", err)
	}
	if len(plan.Entries) != 1 || plan.Entries[0].Action != withdrawActionRemoveRegistration || plan.Entries[0].Content != "" {
		t.Fatalf("row-only plan entry = %+v, want remove-registration without content", plan.Entries)
	}

	// The file appears after the preview: the row-only approval must not delete it.
	content := "http://rk.test:7570/hls?tmdb=72896&type=tv&season=1&ep=1\n"
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	out, err := runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
	requireWithdrawExit(t, out, err, 2, "rejected")
	if len(fixture.markers(t)) != 0 {
		t.Fatal("stale plan wrote a marker")
	}
	counts := withdrawStatuses(decodeWithdrawReport(t, out))
	if counts[withdrawStatusFileReappeared] != 1 {
		t.Fatalf("row-only apply = %+v, want file_reappeared\n%s", counts, out)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("row-only approval deleted a reappeared file: %v", statErr)
	}
	if rows, _ := fixture.env.st.ListArtifactsByPath(context.Background(), path); len(rows) != 1 {
		t.Fatalf("row-only approval deleted the registration: %d rows", len(rows))
	}

	// A fresh preview now has approved bytes and may delete the file.
	freshPlan := filepath.Join(fixture.dir, "row-only-plan-2.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", freshPlan)...); err != nil {
		t.Fatalf("second preview: %v\n%s", err, out)
	}
	fresh, err := loadWithdrawPlan(freshPlan)
	if err != nil {
		t.Fatalf("load fresh plan: %v", err)
	}
	if len(fresh.Entries) != 1 || fresh.Entries[0].Action != withdrawActionDeleteFile || fresh.Entries[0].Content != content {
		t.Fatalf("fresh plan entry = %+v, want delete-file with the approved bytes", fresh.Entries)
	}
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", freshPlan)...); err != nil {
		t.Fatalf("second apply: %v\n%s", err, out)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("fresh plan did not delete the file: %v", statErr)
	}
}

// TestWithdrawDeletePlanConvergesWhenFileIsAlreadyGone asserts the other
// direction: a delete-file approval whose file vanished is finished as a
// row-only operation by the same plan.
func TestWithdrawDeletePlanConvergesWhenFileIsAlreadyGone(t *testing.T) {
	fixture := newWithdrawFixture(t)
	path := fixture.seedStable(t, 1, 1)
	planPath := filepath.Join(fixture.dir, "delete-plan.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...); err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	plan, err := loadWithdrawPlan(planPath)
	if err != nil || len(plan.Entries) != 1 || plan.Entries[0].Action != withdrawActionDeleteFile || plan.Entries[0].Content == "" {
		t.Fatalf("delete plan = %+v err=%v", plan.Entries, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove approved file: %v", err)
	}
	out, err := runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, out)
	}
	if withdrawStatuses(decodeWithdrawReport(t, out))[withdrawStatusRowOnly] != 1 {
		t.Fatalf("delete approval with a missing file did not converge to row-only:\n%s", out)
	}
	if rows, _ := fixture.env.st.ListArtifactsByPath(context.Background(), path); len(rows) != 0 {
		t.Fatalf("registration survived: %d rows", len(rows))
	}
}

// TestWithdrawApplyRechecksStableCoordinates pins the TOCTOU fix: a plan whose
// approved bytes were swapped for another episode's valid stable strm must be
// refused on the real tmdb/season/episode re-check.
func TestWithdrawApplyRechecksStableCoordinates(t *testing.T) {
	fixture := newWithdrawFixture(t)
	path := fixture.seedStable(t, 1, 1)
	planPath := filepath.Join(fixture.dir, "swap-bytes-plan.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...); err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	// Simulate the preview-time swap: the plan now carries the bytes of S02E09,
	// and the file on disk holds exactly those bytes. Content equality passes, so
	// only the coordinate re-check can catch it.
	swapped := "http://rk.test:7570/hls?tmdb=72896&type=tv&season=2&ep=9\n"
	if err := os.WriteFile(path, []byte(swapped), 0o644); err != nil {
		t.Fatalf("write swapped: %v", err)
	}
	plan, err := loadWithdrawPlan(planPath)
	if err != nil {
		t.Fatalf("load plan: %v", err)
	}
	plan.Entries[0].Content = swapped
	body, _ := json.Marshal(plan)
	if err := os.WriteFile(planPath, body, 0o600); err != nil {
		t.Fatalf("write edited plan: %v", err)
	}
	out, err := runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
	requireWithdrawExit(t, out, err, 2, "rejected")
	if len(fixture.markers(t)) != 0 {
		t.Fatal("stale plan wrote a marker")
	}
	counts := withdrawStatuses(decodeWithdrawReport(t, out))
	if counts[withdrawStatusOwnershipChanged] != 1 {
		t.Fatalf("swapped stable coordinates = %+v, want ownership_changed\n%s", counts, out)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("wrong episode's file was deleted: %v", statErr)
	}
	if rows, _ := fixture.env.st.ListArtifactsByPath(context.Background(), path); len(rows) != 1 {
		t.Fatalf("registration removed on a refused ownership check: %d rows", len(rows))
	}
}

// TestWithdrawRefusesWhenTheRowIDVanishedButThePathIsReused covers the
// "original registration id gone, path re-registered" shape: it must not fall
// back to deleting the file as unregistered.
func TestWithdrawRefusesWhenTheRowIDVanishedButThePathIsReused(t *testing.T) {
	fixture := newWithdrawFixture(t)
	path := fixture.seedStable(t, 1, 1)
	planPath := filepath.Join(fixture.dir, "reused-path-plan.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...); err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	rows, err := fixture.env.st.ListArtifactsByPath(context.Background(), path)
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListArtifactsByPath: %d rows, err=%v", len(rows), err)
	}
	db, dbErr := sql.Open("sqlite", filepath.Join(fixture.dir, "registry.db"))
	if dbErr != nil {
		t.Fatalf("open raw db: %v", dbErr)
	}
	defer db.Close()
	if _, err := db.Exec(`DELETE FROM artifact WHERE id = ?`, rows[0].ID); err != nil {
		t.Fatalf("delete old row: %v", err)
	}
	// Re-register the same path for another episode (fixture setup only).
	season, episode := 1, 2
	if _, err := db.Exec(`INSERT INTO artifact (tmdb_id, season, episode, path, kind, written_at)
VALUES (72896, ?, ?, ?, 'strm', 1)`, season, episode, path); err != nil {
		t.Fatalf("insert reused row: %v", err)
	}
	out, err := runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
	requireWithdrawExit(t, out, err, 2, "rejected")
	if len(fixture.markers(t)) != 0 {
		t.Fatal("stale plan wrote a marker")
	}
	counts := withdrawStatuses(decodeWithdrawReport(t, out))
	if counts[withdrawStatusRegChange] != 1 {
		t.Fatalf("reused path = %+v, want registration_changed\n%s", counts, out)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("file deleted although its path was re-registered: %v", statErr)
	}
	if rows, _ := fixture.env.st.ListArtifactsByPath(context.Background(), path); len(rows) != 1 {
		t.Fatalf("new registration removed: %d rows", len(rows))
	}
}

// TestWithdrawOldPlanAfterRestoreDoesNotWithdrawAgain pins the intent history:
// withdraw → restore → refill → re-run the old plan must neither create a marker
// nor delete the refilled file; a new preview may withdraw again.
func TestWithdrawOldPlanAfterRestoreDoesNotWithdrawAgain(t *testing.T) {
	fixture := newWithdrawFixture(t)
	path := fixture.seedStable(t, 1, 1)
	planPath := filepath.Join(fixture.dir, "old-plan.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...); err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...); err != nil {
		t.Fatalf("apply: %v\n%s", err, out)
	}
	if out, err := runCLIWithContext(t, context.Background(),
		fixture.restoreArgs("--apply")...); err != nil {
		t.Fatalf("restore: %v\n%s", err, out)
	}
	if markers := fixture.markers(t); len(markers) != 0 {
		t.Fatalf("restore left active markers: %+v", markers)
	}
	// Refill: the episode is still materialized in the registry; the file/row come back.
	refilled := "http://rk.test:7570/hls?tmdb=72896&type=tv&season=1&ep=1\n"
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(refilled), 0o644); err != nil {
		t.Fatalf("refill file: %v", err)
	}
	fixture.env.addArtifact(t, 72896, 1, 1, path)

	// The old plan carries the restored intent: it must be refused before any write.
	out, err := runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
	if err == nil {
		t.Fatalf("old plan re-applied after restore:\n%s", out)
	}
	if !errors.Is(err, store.ErrWithdrawalRestored) || decodeWithdrawReport(t, out).NextAction != "repreview" {
		t.Fatalf("old-plan refusal = %v", err)
	}
	if markers := fixture.markers(t); len(markers) != 0 {
		t.Fatalf("old plan re-created an active marker: %+v", markers)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("old plan deleted the refilled file: %v", statErr)
	}
	if rows, _ := fixture.env.st.ListArtifactsByPath(context.Background(), path); len(rows) != 1 {
		t.Fatalf("old plan removed the refilled registration: %d rows", len(rows))
	}

	// A fresh preview gets a new intent and may withdraw again.
	freshPlan := filepath.Join(fixture.dir, "new-plan.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", freshPlan)...); err != nil {
		t.Fatalf("fresh preview: %v\n%s", err, out)
	}
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", freshPlan)...); err != nil {
		t.Fatalf("fresh apply: %v\n%s", err, out)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("fresh plan did not delete the refilled file: %v", statErr)
	}
	if markers := fixture.markers(t); len(markers) != 1 {
		t.Fatalf("fresh plan active markers = %d, want 1", len(markers))
	}
}

// TestWithdrawUnregisteredCanonicalFile pins the "file written but registration
// refused" convergence shape: an unregistered stable strm at the canonical path
// is deleted, while a renamed copy in the same title directory is preserved.
func TestWithdrawUnregisteredCanonicalFile(t *testing.T) {
	fixture := newWithdrawFixture(t)
	canonical := fixture.expectedPath(t, 1, 1)
	content := "http://rk.test:7570/hls?tmdb=72896&type=tv&season=1&ep=1\n"
	if err := os.MkdirAll(filepath.Dir(canonical), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(canonical, []byte(content), 0o644); err != nil {
		t.Fatalf("write canonical: %v", err)
	}
	renamed := filepath.Join(filepath.Dir(canonical), "我家的熊孩子 S01E01 副本.strm")
	if err := os.WriteFile(renamed, []byte(content), 0o644); err != nil {
		t.Fatalf("write renamed: %v", err)
	}
	planPath := filepath.Join(fixture.dir, "orphan-plan.json")
	out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...)
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	plan, err := loadWithdrawPlan(planPath)
	if err != nil {
		t.Fatalf("load plan: %v", err)
	}
	if len(plan.Entries) != 1 || plan.Entries[0].ArtifactID != 0 ||
		filepath.Clean(plan.Entries[0].Path) != filepath.Clean(canonical) ||
		plan.Entries[0].Action != withdrawActionDeleteFile || plan.Entries[0].Content != content {
		t.Fatalf("unregistered plan = %+v, want only the canonical orphan with approved bytes", plan.Entries)
	}
	out, err = runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, out)
	}
	if _, statErr := os.Stat(canonical); !os.IsNotExist(statErr) {
		t.Fatalf("canonical orphan not deleted: %v", statErr)
	}
	if _, statErr := os.Stat(renamed); statErr != nil {
		t.Fatalf("renamed copy was deleted: %v", statErr)
	}
}

// TestWithdrawApplyRecomputesTheRegisteredPath pins the path binding: a plan
// whose local target was edited (same content, another path) is refused because
// apply recomputes the destination from the current row + stored_root.
func TestWithdrawApplyRecomputesTheRegisteredPath(t *testing.T) {
	fixture := newWithdrawFixture(t)
	path := fixture.seedStable(t, 1, 1)
	other := filepath.Join(fixture.mediaRoot, "tv", "我家的熊孩子", "我家的熊孩子 S01E09.strm")
	content := "http://rk.test:7570/hls?tmdb=72896&type=tv&season=1&ep=1\n"
	if err := os.WriteFile(other, []byte(content), 0o644); err != nil {
		t.Fatalf("write other: %v", err)
	}
	planPath := filepath.Join(fixture.dir, "path-bind-plan.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...); err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	plan, err := loadWithdrawPlan(planPath)
	if err != nil {
		t.Fatalf("load plan: %v", err)
	}
	plan.Entries[0].Path = other
	plan.Entries[0].ResolvedPath = other
	plan.Entries[0].ResolvedDir = filepath.Dir(other)
	body, _ := json.Marshal(plan)
	if err := os.WriteFile(planPath, body, 0o600); err != nil {
		t.Fatalf("write edited plan: %v", err)
	}
	out, err := runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
	requireWithdrawExit(t, out, err, 2, "rejected")
	if len(fixture.markers(t)) != 0 {
		t.Fatal("stale plan wrote a marker")
	}
	if withdrawStatuses(decodeWithdrawReport(t, out))[withdrawStatusPlanMismatch] != 1 {
		t.Fatalf("edited local path not refused:\n%s", out)
	}
	for _, candidate := range []string{path, other} {
		if _, statErr := os.Stat(candidate); statErr != nil {
			t.Fatalf("file %q removed despite the path mismatch: %v", candidate, statErr)
		}
	}
	if rows, _ := fixture.env.st.ListArtifactsByPath(context.Background(), path); len(rows) != 1 {
		t.Fatalf("registration removed despite the path mismatch: %d rows", len(rows))
	}
}

// TestWithdrawCleanupRefusesSymlinkedAncestor reproduces the cleanup gap: the
// title directory itself is a real directory, but media_root/tv is repointed at a
// directory outside the library after the approved file deletion. Cleanup must
// resolve the full ancestor chain and keep the outside directory.
func TestWithdrawCleanupRefusesSymlinkedAncestor(t *testing.T) {
	fixture := newWithdrawFixture(t)
	path := fixture.seedStable(t, 1, 1)
	titleDir := filepath.Dir(path)
	planPath := filepath.Join(fixture.dir, "ancestor-plan.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...); err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	outside := t.TempDir()
	outsideTitle := filepath.Join(outside, filepath.Base(titleDir))
	if err := os.MkdirAll(outsideTitle, 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}
	originalHook := withdrawBeforeDirCleanup
	withdrawBeforeDirCleanup = func() {
		// Between the file deletions and the directory cleanup, media_root/tv is
		// replaced by a link to the outside tree (same relative title directory).
		tvDir := filepath.Join(fixture.mediaRoot, "tv")
		if err := os.RemoveAll(tvDir); err != nil {
			t.Fatalf("remove tv: %v", err)
		}
		if err := os.Symlink(outside, tvDir); err != nil {
			t.Fatalf("symlink tv: %v", err)
		}
	}
	t.Cleanup(func() { withdrawBeforeDirCleanup = originalHook })

	out, err := runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
	requireWithdrawExit(t, out, err, 1, "partial")
	report := decodeWithdrawReport(t, out)
	if report.DirRemoved != 0 || report.FailedItems != 1 {
		t.Fatalf("unsafe directory cleanup should fail without removal:\n%s", out)
	}
	if _, statErr := os.Stat(outsideTitle); statErr != nil {
		t.Fatalf("cleanup deleted a directory outside media_root: %v", statErr)
	}
	if withdrawStatuses(report)[withdrawStatusPathChange] == 0 {
		t.Fatalf("no path_changed result for the symlinked ancestor:\n%s", out)
	}
}

// TestWithdrawCleanupKeepsPreExistingEmptyDirForRowOnly pins the authorization
// rule: a row-only plan (file was already missing) did not delete anything in the
// title directory, so a pre-existing empty directory is not removed.
func TestWithdrawCleanupKeepsPreExistingEmptyDirForRowOnly(t *testing.T) {
	fixture := newWithdrawFixture(t)
	path := fixture.expectedPath(t, 1, 1)
	titleDir := filepath.Dir(path)
	if err := os.MkdirAll(titleDir, 0o755); err != nil {
		t.Fatalf("mkdir title: %v", err)
	}
	fixture.env.addArtifact(t, 72896, 1, 1, path) // file stays missing
	planPath := filepath.Join(fixture.dir, "rowonly-dir-plan.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...); err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	out, err := runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, out)
	}
	report := decodeWithdrawReport(t, out)
	if report.DirRemoved != 0 {
		t.Fatalf("row-only apply removed a pre-existing empty directory:\n%s", out)
	}
	if _, statErr := os.Stat(titleDir); statErr != nil {
		t.Fatalf("pre-existing empty directory was removed: %v", statErr)
	}
	if !strings.Contains(out, "No files deleted here") {
		t.Fatalf("row-only cleanup did not explain the keep:\n%s", out)
	}
}

// TestWithdrawRefusesSwappedParentDirectory covers the per-file parent identity:
// the approved path is recreated as the same path inside the root but on a
// different directory inode. The file content/coordinates match, yet os.Remove
// must not proceed.
func TestWithdrawRefusesSwappedParentDirectory(t *testing.T) {
	fixture := newWithdrawFixture(t)
	path := fixture.seedStable(t, 1, 1)
	titleDir := filepath.Dir(path)
	content := "http://rk.test:7570/hls?tmdb=72896&type=tv&season=1&ep=1\n"
	planPath := filepath.Join(fixture.dir, "parent-swap-plan.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...); err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	backup := titleDir + ".old"
	if err := os.Rename(titleDir, backup); err != nil {
		t.Fatalf("move title dir: %v", err)
	}
	if err := os.MkdirAll(titleDir, 0o755); err != nil {
		t.Fatalf("recreate title dir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("rewrite file: %v", err)
	}
	out, err := runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
	requireWithdrawExit(t, out, err, 2, "rejected")
	if len(fixture.markers(t)) != 0 {
		t.Fatal("stale plan wrote a marker")
	}
	report := decodeWithdrawReport(t, out)
	if len(report.Items) != 2 || report.Items[0].Path != path || report.Items[1].Path != titleDir ||
		withdrawStatuses(report)[withdrawStatusPathChange] != 2 || report.Changed || report.FailedItems != 0 {
		t.Fatalf("swapped parent directory not refused:\n%s", out)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("file deleted after the parent directory swap: %v", statErr)
	}
	if rows, _ := fixture.env.st.ListArtifactsByPath(context.Background(), path); len(rows) != 1 {
		t.Fatalf("registration removed after the parent directory swap: %d rows", len(rows))
	}
}

// TestWithdrawRestoreDuringApplyStopsRemainingDeletes reproduces a restore landing
// between two entries (direct store write, i.e. a process that did not take the
// CLI lock). The first file is already deleted; the second entry must observe the
// restored marker, keep its file/registration, and report intent_restored.
func TestWithdrawRestoreDuringApplyStopsRemainingDeletes(t *testing.T) {
	fixture := newWithdrawFixture(t)
	first := fixture.seedStable(t, 1, 1)
	second := fixture.seedStable(t, 1, 2)
	planPath := filepath.Join(fixture.dir, "restore-mid-plan.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...); err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	originalHook := withdrawBeforeEntry
	calls := 0
	withdrawBeforeEntry = func() {
		calls++
		if calls != 2 {
			return
		}
		rows, err := fixture.env.st.ListWithdrawals(context.Background(), 72896)
		if err != nil || len(rows) == 0 {
			t.Fatalf("restore hook could not read the active marker: %v (%d rows)", err, len(rows))
		}
		ok, err := fixture.env.st.RestoreWithdrawalChecked(context.Background(), rows[0], time.Now().Unix())
		if err != nil || !ok {
			t.Fatalf("restore hook failed: ok=%v err=%v", ok, err)
		}
	}
	t.Cleanup(func() { withdrawBeforeEntry = originalHook })

	out, err := runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
	if err == nil {
		t.Fatalf("apply continued after the marker was restored:\n%s", out)
	}
	if decodeWithdrawReport(t, out).ReasonCode != withdrawStatusIntentRestored {
		t.Fatalf("mid-apply restore error = %v", err)
	}
	report := decodeWithdrawReport(t, out)
	if withdrawStatuses(report)[withdrawStatusIntentRestored] != 1 || report.Deleted != 1 || report.RowsRemoved != 1 || report.Bytes == 0 {
		t.Fatalf("mid-apply restore not reported as intent_restored:\n%s", out)
	}
	if _, statErr := os.Stat(first); !os.IsNotExist(statErr) {
		t.Fatalf("first (already approved) file should be deleted, stat err=%v", statErr)
	}
	if _, statErr := os.Stat(second); statErr != nil {
		t.Fatalf("second file was deleted after the marker was restored: %v", statErr)
	}
	if rows, _ := fixture.env.st.ListArtifactsByPath(context.Background(), second); len(rows) != 1 {
		t.Fatalf("second registration removed after the marker was restored: %d rows", len(rows))
	}
	if markers := fixture.markers(t); len(markers) != 0 {
		t.Fatalf("restored marker became active again: %+v", markers)
	}
}

// TestWithdrawApplyTakesTheDataDirLock pins the CLI mutual exclusion: while the
// config-directory kernel lock is held, apply refuses instead of racing a restore.
func TestWithdrawApplyTakesTheDataDirLock(t *testing.T) {
	fixture := newWithdrawFixture(t)
	path := fixture.seedStable(t, 1, 1)
	planPath := filepath.Join(fixture.dir, "lock-plan.json")
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--plan-out", planPath)...); err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	originalWait := rules.LockWait
	rules.LockWait = 100 * time.Millisecond
	t.Cleanup(func() { rules.LockWait = originalWait })
	lock, err := rules.LockDir(fixture.dir)
	if err != nil {
		t.Fatalf("LockDir: %v", err)
	}
	if out, _, err := runRK(t, fixture.args("--apply")...); err == nil || !errors.Is(err, rules.ErrLocked) {
		lock.Unlock()
		t.Fatalf("direct apply ignored the data-dir lock: %v\n%s", err, out)
	}
	out, err := runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...)
	if err == nil {
		lock.Unlock()
		t.Fatalf("apply ignored the data-dir lock:\n%s", out)
	}
	if !errors.Is(err, rules.ErrLocked) {
		lock.Unlock()
		t.Fatalf("locked apply error = %v", err)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		lock.Unlock()
		t.Fatalf("locked apply deleted the file: %v", statErr)
	}
	if markers := fixture.markers(t); len(markers) != 0 {
		lock.Unlock()
		t.Fatalf("locked apply persisted a marker: %+v", markers)
	}
	if err := lock.Unlock(); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if out, err := runCLIWithContext(t, context.Background(), fixture.args("--apply", "--plan", planPath)...); err != nil {
		t.Fatalf("apply after unlock: %v\n%s", err, out)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("apply after unlock did not delete the file: %v", statErr)
	}
}
