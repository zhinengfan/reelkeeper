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

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// newSaveTestDir makes an isolated data directory with an initialized
// registry.db. No external service is touched by any save command.
func newSaveTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}
	return dir
}

func runRK(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	cmd := newRootCmd()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), errOut.String(), err
}

func TestBuildSaveIntentValidation(t *testing.T) {
	cases := []struct {
		name string
		opts saveOptions
		want string
	}{
		{"missing tmdb", saveOptions{mediaType: "tv", mode: "on"}, "--tmdb"},
		{"bad media type", saveOptions{tmdbID: 1, mediaType: "anime", mode: "on"}, "--media-type"},
		{"follow favorite rejected", saveOptions{tmdbID: 1, mediaType: "tv", mode: registry.SaveModeFollowFavorite}, "follow_favorite"},
		{"off rejected", saveOptions{tmdbID: 1, mediaType: "tv", mode: registry.SaveModeOff}, "off"},
		{"title with season", saveOptions{tmdbID: 1, mediaType: "tv", mode: "on", scope: "title", season: 1}, "title"},
		{"season without number", saveOptions{tmdbID: 1, mediaType: "tv", mode: "on", scope: "season"}, "--season"},
		{"season with episode", saveOptions{tmdbID: 1, mediaType: "tv", mode: "on", scope: "season", season: 1, episode: 2}, "--episode"},
		{"episode without coordinates", saveOptions{tmdbID: 1, mediaType: "tv", mode: "on", scope: "episode"}, "--season"},
		{"movie with season", saveOptions{tmdbID: 1, mediaType: "movie", mode: "on", scope: "episode", season: 1, episode: 2}, "movie"},
		{"unknown scope", saveOptions{tmdbID: 1, mediaType: "tv", mode: "on", scope: "chapter"}, "--scope"},
		{"empty quality", saveOptions{tmdbID: 1, mediaType: "tv", mode: "on", quality: "  "}, "--quality"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.opts
			if opts.mode == "" {
				opts.mode = registry.SaveModeOn
			}
			if opts.quality == "" {
				opts.quality = defaultSaveQuality
			}
			_, err := buildSaveIntent(&opts)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("buildSaveIntent error = %v, want substring %q", err, tc.want)
			}
		})
	}

	valid := saveOptions{tmdbID: 123, mediaType: "tv", mode: "on", quality: "720p", season: 2, episode: 5}
	intent, err := buildSaveIntent(&valid)
	if err != nil {
		t.Fatalf("valid episode intent: %v", err)
	}
	if intent.Scope != registry.SaveScopeEpisode || intent.State != registry.SaveIntentActive ||
		intent.Mode != registry.SaveModeOn || intent.Revision != 1 || intent.Season == nil ||
		*intent.Season != 2 || intent.Episode == nil || *intent.Episode != 5 {
		t.Fatalf("intent = %+v", intent)
	}
}

func TestLibrarySaveEnableCobraWritesExplicitOnIntent(t *testing.T) {
	dir := newSaveTestDir(t)
	out, _, err := runRK(t, "--config", dir, "--json",
		"library", "save", "enable", "--tmdb", "101", "--scope", "episode",
		"--season", "1", "--episode", "3", "--quality", "720p")
	if err != nil {
		t.Fatalf("enable: %v\nstdout=%s", err, out)
	}
	var view saveIntentJSON
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		t.Fatalf("decode enable JSON %q: %v", out, err)
	}
	if view.TMDBID != 101 || view.Scope != registry.SaveScopeEpisode ||
		view.Mode != registry.SaveModeOn || view.State != registry.SaveIntentActive ||
		view.Revision != 1 || view.TargetQuality != "720p" || view.ID <= 0 {
		t.Fatalf("view = %+v", view)
	}
	if view.CreatedAt <= 0 || view.UpdatedAt <= 0 || view.CreatedAtText == "-" {
		t.Fatalf("timestamps missing from view: %+v", view)
	}

	s, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()
	stored, err := s.GetSaveIntent(context.Background(), view.ID)
	if err != nil {
		t.Fatalf("GetSaveIntent: %v", err)
	}
	if stored.Mode != registry.SaveModeOn || stored.State != registry.SaveIntentActive {
		t.Fatalf("stored = %+v", stored)
	}

	for _, mode := range []string{registry.SaveModeFollowFavorite, registry.SaveModeOff} {
		_, _, err := runRK(t, "--config", dir, "library", "save", "enable",
			"--tmdb", "102", "--mode", mode)
		if err == nil || !strings.Contains(err.Error(), mode) {
			t.Fatalf("enable --mode %s: err=%v, want rejection", mode, err)
		}
	}
}

func TestLibrarySavePauseCancelUseRevisionCASAndKeepFiles(t *testing.T) {
	dir := newSaveTestDir(t)
	media := filepath.Join(t.TempDir(), "S01E01.mkv")
	if err := os.WriteFile(media, []byte("keep me"), 0o644); err != nil {
		t.Fatalf("seed local file: %v", err)
	}

	out, _, err := runRK(t, "--config", dir, "--json",
		"library", "save", "enable", "--tmdb", "200", "--scope", "episode",
		"--season", "1", "--episode", "1")
	if err != nil {
		t.Fatalf("enable: %v", err)
	}
	var created saveIntentJSON
	if err := json.Unmarshal([]byte(out), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	args := []string{"--config", dir, "library", "save"}

	if _, _, err := runRK(t, append(append([]string{}, args...), "pause", "--id", fmt.Sprint(created.ID), "--revision", "99")...); err == nil ||
		!strings.Contains(err.Error(), "revision") {
		t.Fatalf("pause with stale revision: err=%v", err)
	}
	pausedOut, _, err := runRK(t, append(append([]string{}, args...), "pause", "--id", fmt.Sprint(created.ID), "--revision", "1")...)
	if err != nil {
		t.Fatalf("pause: %v", err)
	}
	if !strings.Contains(pausedOut, "state=paused") {
		t.Fatalf("pause output = %q", pausedOut)
	}
	if _, _, err := runRK(t, append(append([]string{}, args...), "cancel", "--id", fmt.Sprint(created.ID), "--revision", "1")...); err == nil ||
		!strings.Contains(err.Error(), "revision") {
		t.Fatalf("cancel with stale revision: err=%v", err)
	}
	if _, _, err := runRK(t, append(append([]string{}, args...), "cancel", "--id", fmt.Sprint(created.ID), "--revision", "2")...); err != nil {
		t.Fatalf("cancel: %v", err)
	}

	s, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()
	final, err := s.GetSaveIntent(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("GetSaveIntent: %v", err)
	}
	if final.State != registry.SaveIntentCanceled || final.Revision != 3 || final.CanceledAt == nil {
		t.Fatalf("final = %+v", final)
	}
	body, err := os.ReadFile(media)
	if err != nil || string(body) != "keep me" {
		t.Fatalf("local file changed by pause/cancel: body=%q err=%v", body, err)
	}
}

func TestLibrarySaveListStatusReadOnlyAndActionableOnMissingDB(t *testing.T) {
	dir := newSaveTestDir(t)
	s, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	intent, err := s.CreateSaveIntent(context.Background(), registry.LocalSaveIntent{
		TMDBID: 301, MediaType: "tv", Scope: registry.SaveScopeSeason,
		Season: intPtrCLI(2), Mode: registry.SaveModeOn, TargetQuality: "1080p",
	})
	if err != nil {
		t.Fatalf("seed intent: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	listOut, listErr, err := runRK(t, "--config", dir, "library", "save", "list")
	if err != nil {
		t.Fatalf("list: %v %s", err, listErr)
	}
	for _, column := range []string{"scope", "mode", "state", "revision", "quality", "created", "updated"} {
		if !strings.Contains(listOut, column) {
			t.Fatalf("list output missing %q: %q", column, listOut)
		}
	}
	if !strings.Contains(listOut, "season on active 1 1080p") {
		t.Fatalf("list output missing intent fields: %q", listOut)
	}
	statusJSON, _, err := runRK(t, "--config", dir, "--json", "library", "save", "status", "--id", fmt.Sprint(intent.ID))
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	var payload struct {
		Status []struct {
			Intent saveIntentJSON    `json:"intent"`
			Jobs   []downloadJobView `json:"jobs"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(statusJSON), &payload); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if len(payload.Status) != 1 || payload.Status[0].Intent.Revision != 1 ||
		payload.Status[0].Intent.Scope != registry.SaveScopeSeason {
		t.Fatalf("status payload = %+v", payload)
	}

	missing := filepath.Join(t.TempDir(), "empty")
	if _, _, err := runRK(t, "--config", missing, "library", "save", "list"); err == nil ||
		!strings.Contains(err.Error(), "registry.db") {
		t.Fatalf("list on missing DB: err=%v, want actionable registry.db error", err)
	}
	if _, err := os.Stat(filepath.Join(missing, "registry.db")); !os.IsNotExist(err) {
		t.Fatalf("read-only list created registry.db: err=%v", err)
	}
}
