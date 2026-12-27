package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

const (
	v3Title       = 96002
	v3OldFavorite = `{"guid":"old","type":"tv","tmdb_id":96001,"title":"Old Harbor"}`
	v3Favorite    = `{"guid":"new","type":"tv","tmdb_id":96002,"title":"Harbor Lights"}`
	v3Token       = "fixture-viewer-session"
)

type v3Run struct {
	ctx                 context.Context
	dir, media, sources string
	stack               *autoStack
	a, b                *v3QB
	index               *v3Index
	drives              map[string]string
	favorites           atomic.Value
	log                 bytes.Buffer
}

func v3Tools(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	const tool = `#!/bin/sh
set -eu
if [ "$1" = -version ]; then echo "$0 version fixture"; exit; fi
case "$0" in
  */ffprobe)
    for input do :; done
    read -r episode quality source < "$input"
    case "$quality" in
      2160p) w=3840 h=2160 ;;
      1080p|bad-frame) w=1920 h=1080 ;;
      720p)  w=1280 h=720 ;;
      *) exit 1 ;;
    esac
    printf '{"format":{"format_name":"mp4","duration":"2700"},"streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":%s,"height":%s},{"index":1,"codec_type":"audio","codec_name":"aac"}]}\n' "$w" "$h"
    ;;
  */ffmpeg)
    while [ "$1" != -i ]; do shift; done
    read -r episode quality source < "$2"
    [ "$quality" != "bad-frame" ] || exit 1
    printf 'frame=1\nprogress=end\n'
    ;;
esac
`
	for _, name := range []string{"ffprobe", "ffmpeg"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(tool), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
}

// Use a short poll interval so restart and reconciliation can run without sleeping.
func v3Rules(order, minimum string) string {
	return fmt.Sprintf(`routing:
  - {purpose: save, grant: follow_favorite, action: download, prefer: [%s], preferred_quality: 2160p, min_quality: %s}
  - {purpose: save, grant: manual, action: download, prefer: [bt, pan], preferred_quality: 2160p, min_quality: 1080p}
  - {when: {}, prefer: [cms]}
download:
  auto: true
  kinds: [bt, pan]
  allow_pack: auto
  max_tasks_per_round: 2
  poll_interval: 1ns
  capacity: {headroom_gb: 0.001, minimum_reserve_gb: 0.001}
`, order, minimum)
}

func newV3Run(t *testing.T, slow bool, releases ...v3Release) *v3Run {
	t.Helper()
	v3Tools(t)
	return v3Services(t, slow, releases...)
}

func v3Services(t *testing.T, slow bool, releases ...v3Release) *v3Run {
	t.Helper()
	clearFNTvEnv(t)
	setTestAuthX(t)
	t.Setenv("FNTV_TOKEN", v3Token)
	t.Setenv("FLYNIU_TOKEN", "")
	t.Setenv("TMDB_API_KEY", "")
	t.Setenv("WIRING_PROWLARR_KEY", wiringProwlarrKey)
	t.Setenv("WIRING_QB_USER", wiringQBUser)
	t.Setenv("WIRING_QB_PASS", wiringQBPass)
	f := &v3Run{ctx: context.Background(), media: t.TempDir(), drives: map[string]string{}}
	prev := rklog.Default()
	rklog.SetDefault(rklog.New(&f.log, rklog.LevelInfo))
	t.Cleanup(func() { rklog.SetDefault(prev) })
	f.feed(v3OldFavorite)
	tv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != v3Token || r.Header.Get("Authx") == "" {
			t.Error("missing library authentication")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v/api/v1/mediadb/sum":
			fmt.Fprint(w, `{"code":0,"data":{"tv":2,"total":2}}`)
		case "/v/api/v1/favorite/list":
			body := f.favorites.Load().(string)
			if body == "" {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, body)
		case "/v/api/v1/play/list":
			fmt.Fprint(w, `{"code":0,"data":[{"guid":"played","type":"Episode","tv_title":"Harbor Lights","tmdb_id":96002,"season_number":1,"episode_number":1,"watched":1}]}`)
		default:
			t.Error("unexpected library request")
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(tv.Close)
	f.a, f.b = newV3QB(t, releases), newV3QB(t, releases)
	f.sources = fmt.Sprintf(`fntv: {base: %q, media_root: %q}
downloaders:
  - {id: a, driver: qbittorrent, url: %q, username_env: WIRING_QB_USER, password_env: WIRING_QB_PASS, save_path: %q, category: rk-tv}
  - {id: b, driver: qbittorrent, url: %q, username_env: WIRING_QB_USER, password_env: WIRING_QB_PASS, save_path: %q, category: rk-tv}
drives:
`, tv.URL, f.media, f.a.url, f.a.root, f.b.url, f.b.root)
	for _, drive := range []string{"baidu", "quark", "aliyun"} {
		root := t.TempDir()
		f.drives[drive] = root
		f.sources += fmt.Sprintf("  - {id: %s, provider: %s, root: %q}\n", drive, drive, root)
	}
	if len(releases) > 0 {
		f.index = newV3Index(t, releases, slow)
		f.sources += fmt.Sprintf("indexers:\n  - {id: search, driver: prowlarr, url: %q, apikey_env: WIRING_PROWLARR_KEY}\n", f.index.url)
	}
	f.dir = writeDownloaderConfigDir(t, v3Rules("bt, pan", "1080p"), f.sources)
	f.open(t, "a")
	t.Cleanup(func() { f.stack.Close() })
	for id, name := range map[int64]string{96001: "Old Harbor", v3Title: "Harbor Lights"} {
		title := &registry.Title{
			TMDBID: id, NameZH: &name, MediaType: "tv", Year: intPtrCLI(2024), Origin: strPtr("US"), State: registry.StateWatching,
		}
		if err := f.stack.store.CreateTitle(f.ctx, title); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.stack.store.UpsertEpisode(f.ctx, &registry.Episode{TMDBID: 96001, Season: 2, Episode: 1, AirDate: strPtr("20240101")}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *v3Run) open(t *testing.T, defaultID string) {
	t.Helper()
	f.stack.Close()
	path := filepath.Join(f.dir, "sources.yaml")
	if err := os.WriteFile(path, []byte(f.sources+"default_downloader_id: "+defaultID+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	logf := func(format string, args ...any) { fmt.Fprintf(&f.log, format, args...) }
	stack, err := newAutoStack(&globalOptions{config: f.dir}, autoBuildOptions{
		download: true, sourcesPath: path, mediaRoot: f.media, timeout: time.Second, infof: logf, warnf: logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.stack = stack
	stack.librarySync = testRoundLibrarySync(t, path, logf)
	if stack.downloadRunner == nil || stack.librarySync.client == nil {
		t.Fatal("missing production runner or favorite client")
	}
}

func (f *v3Run) feed(entries ...string) {
	f.favorites.Store(fmt.Sprintf(`{"code":0,"data":{"server_id":"library","subject_id":"viewer","total":%d,"list":[%s]}}`, len(entries), strings.Join(entries, ",")))
}

func (f *v3Run) sync(t *testing.T) *lifecycle.SyncResult {
	t.Helper()
	result, err := lifecycle.SyncLibrary(f.ctx, f.stack.engine, f.stack.librarySync.client)
	if err != nil || !result.OK || !result.FeiniuReachable {
		t.Fatalf("library sync failed: %v", err)
	}
	return result
}

func (f *v3Run) enable(t *testing.T) {
	t.Helper()
	_, err := f.stack.store.EnableFavoriteFollow(f.ctx, registry.FavoriteEnrollment{
		Account: registry.FavoriteAccount{ServerID: "library", SubjectID: "viewer"},
		Policy:  registry.FavoritePolicy{Seasons: []int{2}, Kinds: []string{"bt", "pan"}, TargetQuality: "2160p", MinQuality: "1080p", AllowPack: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if r := f.sync(t).Favorites; r == nil || r.Count != 1 || r.Created != 0 || r.Reason != "" {
		t.Fatalf("old favorite baseline: %+v", r)
	}
}

func (f *v3Run) follow(t *testing.T, episodes ...int) {
	t.Helper()
	for _, ep := range episodes {
		f.episode(t, ep, strPtr("20240101"))
	}
	f.enable(t)
	f.feed(v3OldFavorite, v3Favorite)
	if r := f.sync(t).Favorites; r == nil || r.Created != 1 || r.Reason != "" {
		t.Fatalf("new favorite: %+v", r)
	}
}

func (f *v3Run) episode(t *testing.T, ep int, day *string) {
	t.Helper()
	if err := f.stack.store.UpsertEpisode(f.ctx, &registry.Episode{TMDBID: v3Title, Season: 2, Episode: ep, AirDate: day, RuntimeMinutes: intPtrCLI(45)}); err != nil {
		t.Fatal(err)
	}
}

func (f *v3Run) rules(t *testing.T, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, "rules.yaml"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func (f *v3Run) plan(t *testing.T, episodes ...int) download.PlanReport {
	t.Helper()
	r, err := f.stack.reports.plan(f.ctx, f.stack.downloadRunner, time.Now())
	if err != nil || len(r.Errors) > 0 {
		t.Fatalf("planning %v: %v %v", episodes, r.Errors, err)
	}
	var got []int
	for _, j := range r.Created {
		if j.TMDBID != v3Title || j.Season == nil || *j.Season != 2 || j.Episode == nil || j.ID <= 0 {
			t.Fatalf("unexpected job %d for title %d", j.ID, j.TMDBID)
		}
		got = append(got, *j.Episode)
	}
	slices.Sort(got)
	if !slices.Equal(got, episodes) {
		t.Fatalf("planned %v, want %v, skipped=%v", got, episodes, r.Skipped)
	}
	return r
}

func (f *v3Run) jobs(t *testing.T) map[int]registry.DownloadJob {
	t.Helper()
	rows, err := f.stack.store.ListJobs(f.ctx, store.JobFilter{})
	if err != nil {
		t.Fatal(err)
	}
	jobs := make(map[int]registry.DownloadJob)
	for _, j := range rows {
		if j.TMDBID != v3Title || j.Season == nil || *j.Season != 2 || j.Episode == nil || jobs[*j.Episode].ID != 0 {
			t.Fatalf("unexpected or duplicate job %d", j.ID)
		}
		jobs[*j.Episode] = j
	}
	return jobs
}

func (f *v3Run) advance(t *testing.T) {
	t.Helper()
	report, err := advanceDownloadsOnce(f.ctx, f.stack, 2)
	if err != nil || len(report.Errors) > 0 {
		t.Fatalf("advance: steps=%v errors=%v err=%v", report.Steps, report.Errors, err)
	}
}

func (f *v3Run) until(t *testing.T, want map[int]registry.JobState) map[int]registry.DownloadJob {
	t.Helper()
	var states map[int]registry.JobState
	for range 24 {
		jobs := f.jobs(t)
		states = make(map[int]registry.JobState)
		for ep, j := range jobs {
			states[ep] = j.State
		}
		if maps.Equal(states, want) {
			return jobs
		}
		f.advance(t)
	}
	for ep, j := range f.jobs(t) {
		t.Logf("E%d job=%d state=%s wait=%s error=%s", ep, j.ID, j.State, derefString(j.WaitReason), derefString(j.ErrorClass))
	}
	t.Fatalf("states=%v, want %v", states, want)
	return nil
}

func (f *v3Run) untilIngest(t *testing.T, count int, state registry.IngestState) []registry.LibraryIngest {
	t.Helper()
	var states []registry.IngestState
	for range 24 {
		rows, err := f.stack.store.ListIngests(f.ctx, store.IngestFilter{})
		if err != nil {
			t.Fatal(err)
		}
		states = states[:0]
		for _, row := range rows {
			states = append(states, row.State)
		}
		if len(rows) == count && !slices.ContainsFunc(states, func(s registry.IngestState) bool { return s != state }) {
			return rows
		}
		f.advance(t)
	}
	t.Fatalf("ingests=%v, want %d %s", states, count, state)
	return nil
}

func (f *v3Run) recover(t *testing.T) {
	t.Helper()
	r, err := f.stack.downloadRunner.Recover(f.ctx)
	if err != nil || len(r.Errors) != 0 {
		t.Fatalf("recover: %v %v", r.Errors, err)
	}
}

func (f *v3Run) attempt(t *testing.T, job registry.DownloadJob) (registry.DownloadAttempt, registry.DownloadAttemptEpisode) {
	t.Helper()
	rows, err := f.stack.store.ListAttempts(f.ctx, job.ID)
	if err != nil || len(rows) != 1 || rows[0].JobID != job.ID || rows[0].Generation != 1 || job.AttemptNo != 1 {
		t.Fatalf("job %d attempts=%d generation=%d err=%v", job.ID, len(rows), job.AttemptNo, err)
	}
	a := rows[0]
	ledger, err := f.stack.store.ListAttemptEpisodes(f.ctx, a.ID)
	if err != nil || len(ledger) != 1 || ledger[0].Season != 2 || ledger[0].Episode != *job.Episode {
		t.Fatalf("job %d attempt %d incorrect episode ledger: %v", job.ID, a.ID, err)
	}
	return a, ledger[0]
}

func v3MockVideo(drive string, ep int, measured string) []byte {
	return []byte(fmt.Sprintf("S02E%02d %s %s\n", ep, measured, drive))
}

func (f *v3Run) deliver(t *testing.T, drive string, ep int, label, measured string) string {
	t.Helper()
	return f.deliverBytes(t, drive, ep, label, v3MockVideo(drive, ep, measured))
}

func (f *v3Run) deliverBytes(t *testing.T, drive string, ep int, label string, body []byte) string {
	t.Helper()
	name := fmt.Sprintf("Harbor Lights S02E%02d.%s.mp4", ep, label)
	root := f.drives[drive]
	if err := os.MkdirAll(filepath.Join(root, ".rk-ready"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, name), body, 0600); err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal(map[string]any{
		"drive": drive, "tmdb": v3Title, "season": 2, "episode": ep, "file": name,
		"quality": label, "bytes": len(body), "sha256": fmt.Sprintf("%x", sha256.Sum256(body)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".rk-ready", fmt.Sprintf("%d-s2-e%d.json", v3Title, ep)), manifest, 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		got, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || !bytes.Equal(got, body) {
			t.Errorf("%s original E%d lost or changed", drive, ep)
		}
	})
	return string(body)
}
