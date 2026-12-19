package main

// Acceptance tests for the write-time verification: L0/L1 checks before anything
// is written, and the "verified_at is a fact with a TTL" contract.
//
// The round is real (newAutoStack + lifecycle engine + store + file system), but
// the source step is not: each test seeds a Sourced title with the source rows it
// wants, so the test is about the write half only. Everything is t.TempDir() +
// httptest; no real TMDB/CMS/NAS.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// sourcedEpisode is one CMS source row to seed: "siteKey|vodID serves episode N".
type sourcedEpisode struct {
	siteKey string
	vodID   int64
	episode int
}

// setVerifyRules rewrites rules.yaml with the verify: block, keeping the
// rest of the document the round needs.
func (env *fullSeasonEnv) setVerifyRules(t *testing.T, extra string) {
	t.Helper()
	body := `match:
  auto_accept_score: 0.85
routing: []
lifecycle:
  prune:
    enabled: false
` + extra
	if err := os.WriteFile(filepath.Join(env.dir, "rules.yaml"), []byte(body), 0o644); err != nil {
		t.Fatalf("write rules.yaml: %v", err)
	}
}

// seedVerifiedSourcedTitle inserts a title already in Sourced, one CMS source row
// per episode (each naming its own site), plus the matching episode rows so the
// write-time episode state is observable.
func seedVerifiedSourcedTitle(t *testing.T, env *fullSeasonEnv, tmdbID int64, name string, year int, episodes []sourcedEpisode) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(filepath.Join(env.dir, "registry.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	now := time.Now().Unix()
	from := "test"
	if err := st.CreateTitle(ctx, &registry.Title{
		TMDBID:         tmdbID,
		MediaType:      "tv",
		NameZH:         &name,
		Year:           &year,
		State:          registry.StateSourced,
		DiscoveredFrom: &from,
		DiscoveredAt:   &now,
		UpdatedAt:      &now,
	}); err != nil {
		t.Fatalf("CreateTitle(%d): %v", tmdbID, err)
	}
	for _, episode := range episodes {
		season, number := 1, episode.episode
		locator := fmt.Sprintf("%s|%d", episode.siteKey, episode.vodID)
		alive := true
		if _, err := st.UpsertSource(ctx, &registry.Source{
			TMDBID: &tmdbID, Season: &season, Episode: &number,
			Kind: stringPointerForTest("cms"), Locator: &locator,
			Alive: &alive, CheckedAt: &now,
		}); err != nil {
			t.Fatalf("UpsertSource(S01E%02d): %v", episode.episode, err)
		}
		state := registry.State(store.EpisodeStateDiscovered)
		if err := st.UpsertEpisode(ctx, &registry.Episode{
			TMDBID: tmdbID, Season: season, Episode: number, State: &state,
		}); err != nil {
			t.Fatalf("UpsertEpisode(S01E%02d): %v", episode.episode, err)
		}
	}
}

// breakPlaylist makes one episode's playlist body a non-HLS page, so the L1
// check fails for that episode only.
func (env *fullSeasonEnv) breakPlaylist(t *testing.T, siteKey string, vodID int64, episode int) {
	t.Helper()
	path := fmt.Sprintf("/cdn/%s/%d/e%d.m3u8", siteKey, vodID, episode)
	env.mu.Lock()
	env.badPlaylists[path] = struct{}{}
	env.mu.Unlock()
}

// playlistRequestCount reports how many playlist bodies the stub served.
func (env *fullSeasonEnv) playlistRequestCount() int {
	env.mu.Lock()
	defer env.mu.Unlock()
	return env.playlistRequests
}

// episodeState returns the episode-table state of one episode ("" when the row or
// its state is missing).
func (env *fullSeasonEnv) episodeState(t *testing.T, tmdbID int64, episode int) string {
	t.Helper()
	rows := env.episodeRows(t, tmdbID, 1)
	for _, row := range rows {
		if row.Episode != episode {
			continue
		}
		if row.State == nil {
			return ""
		}
		return string(*row.State)
	}
	t.Fatalf("no episode row for %d S01E%02d", tmdbID, episode)
	return ""
}

// TestLoopbackServeURLReason pins the static rule itself for every shape named
// in the docs: 127.0.0.1 / ::1 / localhost / empty, plus the addresses that must
// stay legal.
func TestLoopbackServeURLReason(t *testing.T) {
	bad := []string{
		"http://127.1",
		"http://0",
		"http://2130706433",
		"http://0177.0.0.1",
		"http://0x7F.1.",
		"http://0x7f000001",
		"http://127.000.000.001",
		"http://0.0",
		"http://[::ffff:127.0.0.1]",
		"http://[nas]",
		"http://nas..test",
		"http://127.0.0.1:7570",
		"http://127.0.0.5:7570",
		"http://localhost:7570",
		"http://LOCALHOST:7570",
		"http://[::1]:7570",
		"",
	}
	for _, serveURL := range bad {
		if reason := loopbackServeURLReason(serveURL); reason == "" {
			t.Errorf("loopbackServeURLReason(%q) = \"\", want a refusal", serveURL)
		}
	}
	good := []string{
		"https://[2001:db8::a]:8080",
		"http://123.media.test",
		"http://nas-2",
		"http://0x7f.lan",
		"http://rk.test:7570",
		"http://192.0.2.11:7570",
		"https://media.example.com",
		"http://192.0.2.1:7570",
	}
	for _, serveURL := range good {
		if reason := loopbackServeURLReason(serveURL); reason != "" {
			t.Errorf("loopbackServeURLReason(%q) = %q, want it accepted", serveURL, reason)
		}
	}
}

// TestServeURLRejection pins the three-part refusal every call point shares:
// the reason, what to pass instead, and a copy-pasteable command.
func TestServeURLRejection(t *testing.T) {
	t.Setenv("RK_SERVE_URL", "")
	bad := []string{
		"",
		"http://127.0.0.1:7570",
		"http://localhost:7570",
		"not-a-url",
	}
	for _, serveURL := range bad {
		rejection := resolveServeURL(serveURL, config.PlaybackRules{}).rejection("auto")
		if rejection == "" {
			t.Errorf("serveURLRejection(%q) = \"\", want a refusal", serveURL)
			continue
		}
		for _, want := range []string{"player-accessible", "Set a", "rk auto --serve-url http://", "playback.serve_url", "RK_SERVE_URL"} {
			if !strings.Contains(rejection, want) {
				t.Errorf("serveURLRejection(%q) = %q, want it to contain %q", serveURL, rejection, want)
			}
		}
	}
	good := []string{
		"http://192.0.2.42:7570",
		"https://media.example.com",
	}
	for _, serveURL := range good {
		if rejection := resolveServeURL(serveURL, config.PlaybackRules{}).rejection("auto"); rejection != "" {
			t.Errorf("serveURLRejection(%q) = %q, want it accepted", serveURL, rejection)
		}
	}
}

// TestL0RejectsLoopbackServeURL at round level: a loopback
// serve_url writes nothing at all, says why, and does not fail the title.
func TestL0RejectsLoopbackServeURL(t *testing.T) {
	const tmdbID = 4601
	env := newFullSeasonEnv(t)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至2集", episodes: 2})
	seedVerifiedSourcedTitle(t, env, tmdbID, "黑暗荣耀", 2022, []sourcedEpisode{
		{siteKey: "siteA", vodID: 7788, episode: 1},
		{siteKey: "siteA", vodID: 7788, episode: 2},
	})
	env.serveURL = "http://127.0.0.1:7570"

	report := env.runRound(t, env.newStack(t, 0))
	if files := env.strmFiles(t); len(files) != 0 {
		t.Fatalf("strm files = %d, want 0 (a loopback serve_url must write nothing): %v", len(files), files)
	}
	if artifacts := artifactRows(t, env.dir); len(artifacts) != 0 {
		t.Fatalf("artifact rows = %d, want 0", len(artifacts))
	}
	if got := env.titleState(t, tmdbID); got != registry.StateSourced {
		t.Fatalf("title state = %s, want Sourced (not Failed, not Available)", got)
	}
	if report.Failed == 0 {
		t.Error("failed = 0, want the blocked materialize step")
	}
	// The reason rides the blocked step's error (the engine fixes Step.Detail to
	// the action name, so RunReport.ErrorMessages — the JSON `errors` field — is
	// the operator-visible channel).
	reasons := strings.Join(report.ErrorMessages, "\n")
	for _, want := range []string{"L0", "loopback", "127.0.0.1", "serve_url"} {
		if !strings.Contains(reasons, want) {
			t.Errorf("report errors = %q, want it to contain %q", reasons, want)
		}
	}
}

// TestL0RejectsUnknownSiteAndWritesTheRest: a locator whose
// site is no longer in sources.yaml is skipped with a reason, while the other
// episode is written normally.
func TestL0RejectsUnknownSiteAndWritesTheRest(t *testing.T) {
	const tmdbID = 4602
	env := newFullSeasonEnv(t)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至1集", episodes: 1})
	// episode 1 is servable, episode 2 points at a site that is not configured.
	seedVerifiedSourcedTitle(t, env, tmdbID, "黑暗荣耀", 2022, []sourcedEpisode{
		{siteKey: "siteA", vodID: 7788, episode: 1},
		{siteKey: "siteGone", vodID: 9999, episode: 2},
	})

	report := env.runRound(t, env.newStack(t, 0))
	files := env.strmFiles(t)
	if len(files) != 1 || !strings.Contains(files[0], "S01E01") {
		t.Fatalf("strm files = %v, want exactly S01E01 (the rest of the season keeps going)", files)
	}
	artifacts := artifactRows(t, env.dir)
	if len(artifacts) != 1 {
		t.Fatalf("artifact rows = %d, want 1", len(artifacts))
	}
	if got := env.titleState(t, tmdbID); got != registry.StateAvailable {
		t.Errorf("title state = %s, want Available (a per-episode refusal must not fail the title)", got)
	}
	if got := env.episodeState(t, tmdbID, 2); got != store.EpisodeStateUnverified {
		t.Errorf("S01E02 episode state = %q, want %q", got, store.EpisodeStateUnverified)
	}
	if got := env.episodeState(t, tmdbID, 1); got != store.EpisodeStateMaterialized {
		t.Errorf("S01E01 episode state = %q, want %q", got, store.EpisodeStateMaterialized)
	}
	details := strings.Join(stepDetails(report), "\n")
	for _, want := range []string{"siteGone", "not enabled in sources.yaml", "validation refused 1 episode(s)"} {
		if !strings.Contains(details, want) {
			t.Errorf("materialize Detail = %q, want it to contain %q", details, want)
		}
	}
}

// TestL1RejectsDeadPlaylistAndVerifiesTheGoodOne: a
// non-#EXTM3U response writes nothing and leaves verified_at NULL for that
// episode; the #EXTM3U episode is written with verified_at set.
func TestL1RejectsDeadPlaylistAndVerifiesTheGoodOne(t *testing.T) {
	const tmdbID = 4603
	env := newFullSeasonEnv(t)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至2集", episodes: 2})
	seedVerifiedSourcedTitle(t, env, tmdbID, "黑暗荣耀", 2022, []sourcedEpisode{
		{siteKey: "siteA", vodID: 7788, episode: 1},
		{siteKey: "siteA", vodID: 7788, episode: 2},
	})
	env.breakPlaylist(t, "siteA", 7788, 2)

	report := env.runRound(t, env.newStack(t, 0))
	files := env.strmFiles(t)
	if len(files) != 1 || !strings.Contains(files[0], "S01E01") {
		t.Fatalf("strm files = %v, want exactly S01E01 (the dead playlist must not be written)", files)
	}
	if env.playlistRequestCount() == 0 {
		t.Fatal("the stub served no playlist: L1 did not run")
	}

	artifacts := artifactRows(t, env.dir)
	if len(artifacts) != 1 {
		t.Fatalf("artifact rows = %d, want 1", len(artifacts))
	}
	if artifacts[0].VerifiedAt == nil || *artifacts[0].VerifiedAt == 0 {
		t.Errorf("S01E01 artifact.verified_at = %v, want a non-NULL timestamp", artifacts[0].VerifiedAt)
	}
	if got := env.episodeState(t, tmdbID, 2); got != store.EpisodeStateUnverified {
		t.Errorf("S01E02 episode state = %q, want %q (refused, no file)", got, store.EpisodeStateUnverified)
	}
	details := strings.Join(stepDetails(report), "\n")
	for _, want := range []string{"L1 verification", "passed=1/2"} {
		if !strings.Contains(details, want) {
			t.Errorf("materialize Detail = %q, want it to contain %q", details, want)
		}
	}
}

// TestL1OffWritesWithoutProbing: the switch turns the check
// off — neither the playlist nor the CMS detail is fetched, the file is written,
// and verified_at stays NULL.
func TestL1OffWritesWithoutProbing(t *testing.T) {
	const tmdbID = 4604
	env := newFullSeasonEnv(t)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至2集", episodes: 2})
	seedVerifiedSourcedTitle(t, env, tmdbID, "黑暗荣耀", 2022, []sourcedEpisode{
		{siteKey: "siteA", vodID: 7788, episode: 1},
		{siteKey: "siteA", vodID: 7788, episode: 2},
	})
	env.setVerifyRules(t, "verify:\n  before_write: false\n")

	stack := env.newStack(t, 0)
	if stack.materializer == nil || stack.materializer.verifier != nil {
		t.Fatalf("materializer.verifier = %v, want nil when verify.before_write=false", stack.materializer)
	}
	env.runRound(t, stack)

	if files := env.strmFiles(t); len(files) != 2 {
		t.Fatalf("strm files = %d, want 2 (the switch off must write as before): %v", len(files), files)
	}
	if got := env.playlistRequestCount(); got != 0 {
		t.Errorf("playlist requests = %d, want 0 (no write-time probe when L1 is off)", got)
	}
	artifacts := artifactRows(t, env.dir)
	if len(artifacts) != 2 {
		t.Fatalf("artifact rows = %d, want 2", len(artifacts))
	}
	for _, artifact := range artifacts {
		if artifact.VerifiedAt != nil {
			t.Errorf("artifact %d verified_at = %d, want NULL (never verified)", artifact.ID, *artifact.VerifiedAt)
		}
	}
	if got := env.episodeState(t, tmdbID, 1); got != store.EpisodeStateMaterialized {
		t.Errorf("S01E01 episode state = %q, want materialized", got)
	}

}

// TestL1DefaultIsOn keeps the default honest at wiring level: with no verify:
// block, the materializer really has the verifier installed and the concurrency
// cap from the code default.
func TestL1DefaultIsOn(t *testing.T) {
	env := newFullSeasonEnv(t)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至1集", episodes: 1})
	stack := env.newStack(t, 0)
	if stack.materializer == nil {
		t.Fatal("stack has no materializer")
	}
	if stack.materializer.verifier == nil {
		t.Error("materializer.verifier = nil, want the default L1 check wired in")
	}
	if stack.materializer.verifyConcurrency != 4 {
		t.Errorf("verifyConcurrency = %d, want the default 4", stack.materializer.verifyConcurrency)
	}
	if got := len(stack.materializer.sites); got != 1 {
		t.Errorf("materializer site table = %d entries, want 1", got)
	}
}

// TestL1StableAddressFailureBlocksTheWholeBatch is the stable-address half of
// L1: the check for the first episode runs the address the strm will really
// contain (/hls?tmdb=…). The site files the show as a movie, so the stable entry
// refuses every episode's aggregate check — the per-episode fallback fails too —
// and the whole batch stays unwritten instead of producing dead files.
func TestL1StableAddressFailureBlocksTheWholeBatch(t *testing.T) {
	const tmdbID = 4605
	env := newFullSeasonEnv(t)
	// The site files the show as a movie. The legacy single-site probe would play
	// it (the playlist is valid), but the stable entry checks the media type and
	// refuses to search a series against a 电影 entry.
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, class: "电影", remarks: "更新至2集", episodes: 2})
	seedVerifiedSourcedTitle(t, env, tmdbID, "黑暗荣耀", 2022, []sourcedEpisode{
		{siteKey: "siteA", vodID: 7788, episode: 1},
		{siteKey: "siteA", vodID: 7788, episode: 2},
	})

	report := env.runRound(t, env.newStack(t, 0))
	if files := env.strmFiles(t); len(files) != 0 {
		t.Fatalf("strm files = %v, want none (the written address cannot resolve)", files)
	}
	// The blocked step keeps the machine action in Detail and the reason in Err;
	// RunReport.ErrorMessages is where the reason is rendered.
	details := strings.Join(stepDetails(report), "\n") + "\n" + strings.Join(report.ErrorMessages, "\n")
	if !strings.Contains(details, "L1 stable URL") {
		t.Errorf("round report = %q, want it to name the stable-address failure", details)
	}
	// The episode rows keep their pre-write state: a total failure
	// is systemic, so the table must not paint the whole season unverified.
	for _, episode := range []int{1, 2} {
		if got := env.episodeState(t, tmdbID, episode); got != store.EpisodeStateDiscovered {
			t.Errorf("S01E%02d episode state = %q, want %q (the batch wrote nothing and marked nothing)",
				episode, got, store.EpisodeStateDiscovered)
		}
	}
	if rows := artifactRows(t, env.dir); len(rows) != 0 {
		t.Errorf("artifact rows = %d, want 0", len(rows))
	}
}

func TestL1FailedFirstEpisodeDoesNotBlockPlayableLaterEpisode(t *testing.T) {
	const tmdbID = 4610
	env := newFullSeasonEnv(t)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至2集", episodes: 2})
	seedVerifiedSourcedTitle(t, env, tmdbID, "黑暗荣耀", 2022, []sourcedEpisode{
		{siteKey: "siteA", vodID: 7788, episode: 1},
		{siteKey: "siteA", vodID: 7788, episode: 2},
	})
	env.breakPlaylist(t, "siteA", 7788, 1)
	env.runRound(t, env.newStack(t, 0))
	files := env.strmFiles(t)
	if len(files) != 1 || !strings.Contains(files[0], "S01E02") {
		t.Fatalf("strm files = %v, want only the playable S01E02", files)
	}
	if got := env.episodeState(t, tmdbID, 1); got != store.EpisodeStateUnverified {
		t.Errorf("S01E01 state = %q, want unverified", got)
	}
}

// TestL1FirstEpisodeFailureStillRetriesLaterEpisodes pins the per-episode fallback
// for the first-episode path itself: the first episode's aggregate check fails
// AND a later episode's single-site probe fails too, so only that later
// episode's own aggregate retry (which finds siteB) can save it. Short-circuiting
// the fallback loop fails this test: S01E02 would stay unwritten.
func TestL1FirstEpisodeFailureStillRetriesLaterEpisodes(t *testing.T) {
	const tmdbID = 4612
	env := newFullSeasonEnv(t)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至2集", episodes: 2})
	env.addSite(t, fakeCMSSite{key: "siteB", vodID: 7799, remarks: "更新至2集", episodes: 2})
	seedVerifiedSourcedTitle(t, env, tmdbID, "黑暗荣耀", 2022, []sourcedEpisode{
		{siteKey: "siteA", vodID: 7788, episode: 1},
		{siteKey: "siteA", vodID: 7788, episode: 2},
	})
	// Both sites fail for S01E01, so the first episode's aggregate check fails;
	// siteA also fails for S01E02, so its single-site probe fails and only the
	// aggregate retry can rescue it.
	env.breakPlaylist(t, "siteA", 7788, 1)
	env.breakPlaylist(t, "siteB", 7799, 1)
	env.breakPlaylist(t, "siteA", 7788, 2)
	env.runRound(t, env.newStack(t, 0))
	files := env.strmFiles(t)
	if len(files) != 1 || !strings.Contains(files[0], "S01E02") {
		t.Fatalf("strm files = %v, want only the rescued S01E02", files)
	}
	if got := env.episodeState(t, tmdbID, 1); got != store.EpisodeStateUnverified {
		t.Errorf("S01E01 state = %q, want unverified", got)
	}
	if got := env.episodeState(t, tmdbID, 2); got != store.EpisodeStateMaterialized {
		t.Errorf("S01E02 state = %q, want materialized", got)
	}
}

func TestL1FallsBackToAnotherSiteForAnEpisode(t *testing.T) {
	const tmdbID = 4611
	env := newFullSeasonEnv(t)
	env.addSite(t, fakeCMSSite{key: "siteA", vodID: 7788, remarks: "更新至2集", episodes: 2})
	env.addSite(t, fakeCMSSite{key: "siteB", vodID: 7799, remarks: "更新至2集", episodes: 2})
	seedVerifiedSourcedTitle(t, env, tmdbID, "黑暗荣耀", 2022, []sourcedEpisode{
		{siteKey: "siteA", vodID: 7788, episode: 1},
		{siteKey: "siteA", vodID: 7788, episode: 2},
	})
	env.breakPlaylist(t, "siteA", 7788, 2)
	env.runRound(t, env.newStack(t, 0))
	files := env.strmFiles(t)
	if len(files) != 2 {
		t.Fatalf("strm files = %v, want both episodes after aggregate fallback", files)
	}
	if got := env.episodeState(t, tmdbID, 2); got != store.EpisodeStateMaterialized {
		t.Errorf("S01E02 state = %q, want materialized", got)
	}
}
