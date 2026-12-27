//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/panel"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/setup"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type socketAgent struct {
	bin, dir string
}

func startAgentSocket(t *testing.T, bin string, a *setupApplication) (socketAgent, *panel.Service) {
	t.Helper()
	service, err := panel.Start(panel.Options{DataDir: a.dir, Assets: panel.Assets(), Addr: "127.0.0.1:0"}, a, a)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { service.Close() })
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(a.dir, "agent"), filepath.Join(dir, "agent")); err != nil {
		t.Fatal(err)
	}
	return socketAgent{bin, dir}, service
}

func checkAgentOutput(t *testing.T, raw string) {
	t.Helper()
	if containsSecret(raw) || strings.Contains(raw, "fixture-private") || strings.Contains(raw, "FIXTURE_PRIVATE") || strings.Contains(raw, "private-guid-") ||
		strings.Contains(raw, "://") || strings.Contains(raw, "/tmp/") || strings.Contains(raw, "credential_ref") {
		t.Fatal("restricted response disclosed private data")
	}
}

// The CLI decoder can drop fields. Check the reply available to other socket clients too.
func (c socketAgent) checkStatusBody(t *testing.T) {
	t.Helper()
	client := http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", filepath.Join(c.dir, "agent", "rk.sock"))
		},
	}}
	res, err := client.Get("http://rk/agent/status")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != http.StatusOK || !json.Valid(raw) {
		t.Fatal("missing restricted socket status", err)
	}
	checkAgentOutput(t, string(raw))
}

func (c socketAgent) call(t *testing.T, want error, draft string, args ...string) panel.AgentReport {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.bin, append([]string{"agent", "--json"}, args...)...)
	cmd.Dir = c.dir
	cmd.Env = []string{"RK_CONFIG=" + c.dir, "HOME=" + c.dir}
	cmd.Stdin = strings.NewReader(draft)
	var out, diag bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &diag
	err := cmd.Run()
	checkAgentOutput(t, out.String()+diag.String())
	if want != nil {
		code := 1
		if want == panel.ErrInvalid {
			code = 2
		}
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != code || out.Len() != 0 ||
			want != panel.ErrInvalid && !strings.Contains(diag.String(), want.Error()) {
			t.Errorf("agent %s: expected %v, got %v", args[0], want, err)
		}
		return panel.AgentReport{}
	}
	var report panel.AgentReport
	if err != nil || diag.Len() != 0 || json.Unmarshal(out.Bytes(), &report) != nil || len(report.Revision) != 64 {
		t.Fatalf("agent %s did not return a full revision and a clean JSON report: %v", args[0], err)
	}
	return report
}

func (c socketAgent) change(t *testing.T, want error, op, rev, id, draft string) panel.AgentReport {
	t.Helper()
	return c.call(t, want, draft, op, "--base-revision", rev, "--request-id", id, "--stdin")
}

func runAgentScheduler(t *testing.T, a *setupApplication) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := a.saves.start(ctx)
	t.Cleanup(func() { cancel(); <-done })
}

func agentEpisodes(t *testing.T, a *setupApplication) *store.Store {
	t.Helper()
	st := openQueueCLIStore(t, a.dir)
	seedManualTitle(t, st, 53, "Harbor Lights", "Harbor Lights", 2024)
	for _, ep := range []int{1, 2} {
		if err := st.UpsertEpisode(context.Background(), &registry.Episode{TMDBID: 53, Season: 2, Episode: ep, AirDate: strPtr("20240101")}); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

func buildAgentCLI(t *testing.T) string {
	t.Helper()
	t.Setenv("TMPDIR", "/tmp")
	clearFNTvEnv(t)
	t.Setenv("FLYNIU_TOKEN", "")
	t.Setenv("RK_SOURCES", "")
	t.Setenv("RK_SERVE_URL", "")
	bin := filepath.Join(t.TempDir(), "rk")
	if err := exec.Command("go", "build", "-mod=readonly", "-buildvcs=false", "-o", bin, ".").Run(); err != nil {
		t.Fatalf("build rk: %v", err)
	}
	return bin
}

func TestRestrictedAgentSocket(t *testing.T) {
	bin := buildAgentCLI(t)
	t.Run("check", func(t *testing.T) { agentCheck(t, bin) })
	t.Run("unmatched", func(t *testing.T) { agentUnmatched(t, bin) })
	t.Run("switch", func(t *testing.T) { agentSwitch(t, bin) })
	t.Run("zero", func(t *testing.T) { agentZeroInterval(t, bin) })
	t.Run("drive", func(t *testing.T) { agentDrivePreview(t, bin) })
}

func agentUnmatched(t *testing.T, bin string) {
	a, st, _, library := matchFixture(t)
	cli, _ := startAgentSocket(t, bin, a)
	before := adminStatus(t, a)
	calls := library.reads.Load()
	r := cli.call(t, nil, "", "preview", "--action", "unmatched")
	if r.State != "unmatched" || r.Count != 1 || len(r.Unmatched) != 1 || r.Reason != "" {
		t.Fatal("expected one unresolved TV favorite")
	}
	item := r.Unmatched[0]
	if item.Ref != before.Favorites.Pending[0].ID[:8] || item.Reason != "favorite_unmatched" || item.TMDBID != 0 ||
		!item.Authorized || !item.CanMatch || item.MediaType != "tv" {
		t.Fatal("agent entry did not match the panel")
	}
	cmd := exec.Command(bin, "agent", "preview", "--action", "unmatched")
	cmd.Dir, cmd.Env = cli.dir, []string{"RK_CONFIG=" + cli.dir, "HOME=" + cli.dir}
	out, err := cmd.CombinedOutput()
	checkAgentOutput(t, string(out))
	if err != nil || !bytes.Contains(out, []byte(item.Ref)) || bytes.Contains(out, []byte(before.Favorites.Pending[0].Title)) ||
		bytes.Contains(out, []byte(before.Favorites.Pending[0].ID)) {
		t.Fatal("agent did not print only the short item reference and reason", err)
	}
	cli.change(t, panel.ErrInvalid, "apply", r.Revision, "read-only", `{"action":"unmatched"}`)
	cli.change(t, panel.ErrInvalid, "apply", r.Revision, "owner-only", `{"action":"match","tmdb":52}`)
	if current, err := st.FavoriteStatus(context.Background()); err != nil ||
		current.Version() != before.Favorites.reviewVersion || library.reads.Load() != calls {
		t.Fatal("restricted lookup changed the baseline or read a remote service", err)
	}
	ctx := context.Background()
	snapshot, err := library.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := range panel.MaxPreviewItems {
		snapshot.Entries = append(snapshot.Entries, registry.FavoriteEntry{
			EntryID: fmt.Sprintf("private-guid-%03d", i), MediaType: "tv", Name: "private title",
		})
	}
	snapshot.Total = len(snapshot.Entries)
	if _, err := st.ReconcileFavorites(ctx, func(context.Context) (registry.FavoriteSnapshot, error) { return snapshot, nil }); err != nil {
		t.Fatal(err)
	}
	r = cli.call(t, nil, "", "preview", "--action", "unmatched")
	if r.Count != snapshot.Total || len(r.Unmatched) != panel.MaxPreviewItems {
		t.Fatal("expected a bounded list with the total count")
	}
	a.saves.activeMu.Lock()
	a.saves.active = nil
	a.saves.activeMu.Unlock()
	r = cli.call(t, nil, "", "preview", "--action", "unmatched")
	if r.Reason != store.FavoriteSyncRequired || len(r.Unmatched) != 0 || r.Count != 0 {
		t.Fatal("unverified favorites should not be listed")
	}

}

func agentDrivePreview(t *testing.T, bin string) {
	ctx := context.Background()
	a := fixtureSetup(t)
	mockDriveSetup(t, "quark")
	tool := filepath.Join(os.Getenv("RK_QUARK_SKILL_DIR"), "count")
	const wrapper = `#!/bin/sh
printf x >> "${0%/*}/calls"
exec "${0%/*}/node" "$@"
`
	if err := os.WriteFile(tool, []byte(wrapper), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RK_QUARK_EXECUTABLE", tool)
	drive, err := officialDrive(config.Credentials{DataDir: a.dir}, config.Drive{ID: "cloud", Provider: "quark", Official: true, Destination: "0"}, true)
	if err != nil {
		t.Fatal(err)
	}
	account := probeAccount(ctx, drive)
	if account.State != "authenticated" {
		t.Fatal("mock drive did not authenticate")
	}
	calls := func() int64 {
		t.Helper()
		info, err := os.Stat(filepath.Join(filepath.Dir(tool), "calls"))
		if err != nil {
			t.Fatal(err)
		}
		return info.Size()
	}
	var searches atomic.Int32
	search := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		searches.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/api/search" {
			t.Error("unexpected drive request")
		}
		fmt.Fprint(w, `{"code":0,"data":{"total":1,"merged_by_type":{"quark":[{"url":"https://drive.example/s/fixture-private","password":"fixture-private-code","note":"Harbor Lights 1080p","source":"plugin:sample"}]}}}`)
	}))
	t.Cleanup(search.Close)
	writeCLIFile(t, filepath.Join(a.dir, "sources.yaml"), fmt.Sprintf("pan: [{key: cloud, provider: quark, base: %q}]\n", search.URL))
	media := t.TempDir()
	saved := applySetup(t, a, changeSetup(t, a, "cloud", setup.Draft{
		MediaRoot: media,
		Drives:    []setup.Drive{{ID: "cloud", Provider: "quark", Official: true, Account: account.Account, Destination: "0"}},
		Saving:    &setup.Saving{Manual: true, Kinds: []string{"pan"}, Preferred: "1080p", Minimum: "1080p"},
		Schedule:  &setup.Schedule{Enabled: true, TimeZone: "UTC"},
	}))
	st := agentEpisodes(t, a)
	cli, _ := startAgentSocket(t, bin, a)
	before := calls()
	const draft = `{"action":"submit","tmdb":53,"season":2,"episode":1}`
	p := cli.change(t, nil, "preview", saved.Revision, "drive", draft)
	rows, err := st.ListJobs(ctx, store.JobFilter{})
	files, readErr := os.ReadDir(media)
	if err != nil || readErr != nil || len(files) != 0 || len(rows) != 0 || p.Count != 1 || p.JobID != 0 || searches.Load() != 0 || calls() != before {
		t.Fatal("drive preview wrote data, searched or invoked the drive tool", p.Reason, err, readErr)
	}
	job := cli.change(t, nil, "apply", saved.Revision, "drive", draft)
	runAgentScheduler(t, a)
	waitForRoundSync(t, "drive evidence failure", 8*time.Second, func() bool {
		row, err := st.GetJob(ctx, job.JobID)
		if err != nil {
			t.Fatal(err)
		}
		if row.State == registry.JobWaiting {
			if row.WaitReason == nil || *row.WaitReason != "drive_evidence" {
				t.Fatal("the mock share was not rejected for invalid evidence")
			}
			return true
		}
		a.saves.checkNow()
		return false
	})
	why := cli.call(t, nil, "", "preview", "--action", "why", "--tmdb", "53", "--season", "2", "--episode", "1")
	if searches.Load() != 1 || calls() != before || why.JobID != job.JobID || why.State != "waiting" || why.Reason == "" {
		t.Fatal("invalid share was not held before transfer", why.Reason)
	}
	cli.call(t, nil, "", "status")
	cli.checkStatusBody(t)
}

func agentZeroInterval(t *testing.T, bin string) {
	a, st, env := agentFixture(t)
	cli, service := startAgentSocket(t, bin, a)
	rev := cli.call(t, nil, "", "status").Revision
	const draft = `{"action":"submit","tmdb":52,"season":2,"episode":1}`
	job := cli.change(t, nil, "apply", rev, "queue", draft)
	if job.State != "requested" || job.Count != 1 {
		t.Fatal("missing work for the disabled timer")
	}
	if err := service.Close(); err != nil {
		t.Fatal(err)
	}
	cli.call(t, panel.ErrUnavailable, "", "status")
	searches, requests := env.counts()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	server := exec.CommandContext(ctx, bin, "serve", "--addr", "127.0.0.1:0", "--download-interval=0")
	server.Dir = a.dir
	server.Env = []string{"RK_CONFIG=" + a.dir, "HOME=" + a.dir}
	var logs bytes.Buffer
	server.Stdout, server.Stderr = &logs, &logs
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		server.Process.Signal(os.Interrupt)
		if err := server.Wait(); err != nil || containsSecret(logs.String()) {
			t.Errorf("serve failed or exposed a credential: %v", err)
		}
	}()
	checkDisabled := func(revision string) {
		t.Helper()
		waitForRoundSync(t, "disabled executor", 8*time.Second, func() bool {
			report, err := (panel.AgentClient{DataDir: cli.dir}).Status(ctx)
			if err != nil || report.BusinessHealth == nil || report.RunningRevision != revision {
				return false
			}
			for _, stage := range report.BusinessHealth.Stages {
				if stage.Stage == "download" {
					return stage.Reason == "download_interval_zero"
				}
			}
			return false
		})
		status := cli.call(t, nil, "", "status")
		if status.BusinessHealth == nil || status.RunningRevision != revision || status.Revision != revision {
			t.Fatal("missing effective revision or business health")
		}
		var blocked []string
		for _, stage := range status.BusinessHealth.Stages {
			if stage.State == "disabled" && stage.Reason == "download_interval_zero" && !stage.Retryable {
				blocked = append(blocked, stage.Stage)
			}
		}
		if !slices.Contains(blocked, "download") || !slices.Contains(blocked, "plan") {
			t.Fatalf("wrong disabled stages: %v", blocked)
		}
	}
	checkDisabled(rev)
	if replay := cli.change(t, nil, "apply", rev, "queue", draft); !reflect.DeepEqual(replay, job) {
		t.Fatal("could not retrieve the original receipt after restart")
	}
	const preference = `{"action":"preference","preferred":"1080p"}`
	preview := cli.change(t, nil, "preview", rev, "preference", preference)
	updated := cli.change(t, nil, "apply", rev, "preference", preference)
	want := &panel.PreferenceChange{Previous: []string{"2160p"}, Preferred: "1080p", NewJobsOnly: true}
	if preview.Revision != rev || updated.Revision == rev || !reflect.DeepEqual(preview.Preference, want) || !reflect.DeepEqual(updated.Preference, want) {
		t.Fatal("the preference change or revision was lost")
	}
	checkDisabled(updated.Revision)
	const submit = `{"action":"submit","tmdb":51,"season":2,"episode":2}`
	cli.change(t, panel.ErrConflict, "apply", rev, "obsolete", submit)
	for _, op := range []string{"preview", "apply"} {
		r := cli.change(t, nil, op, updated.Revision, "disabled", submit)
		if r.Reason != "download_disabled" || r.Count != 0 || r.JobID != 0 {
			t.Fatalf("%s reported a submission with the timer disabled", op)
		}
	}
	jobs, err := st.ListJobs(ctx, store.JobFilter{})
	p, q := env.counts()
	if err != nil || len(jobs) != 1 || jobs[0].ID != job.JobID || jobs[0].Version != job.Version ||
		jobs[0].State != registry.JobRequested || p != searches || !maps.Equal(q, requests) {
		t.Fatal("zero interval created or advanced work, or contacted a service", err)
	}
}

func agentSwitch(t *testing.T, bin string) {
	ctx := context.Background()
	a := fixtureSetup(t)
	writeCLIFile(t, filepath.Join(a.dir, "rules.yaml"), "download:\n  capacity: {headroom_gb: 0.001, minimum_reserve_gb: 0.001}\n")
	releases := []v3Release{v3Torrent("1080p", 1), v3Torrent("1080p", 2)}
	idx := newV3Index(t, releases, false)
	home, office := newV3QB(t, releases[:1]), newV3QB(t, releases[1:])
	for _, qb := range []*v3QB{home, office} {
		sample := v3Torrent("1080p", 90)
		qb.mu.Lock()
		qb.transfers[sample.hash] = &v3Transfer{v3Release: sample, state: "downloading"}
		qb.mu.Unlock()
		qb.finish(t, sample, 0)
	}
	target, err := url.Parse(office.url)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	var rotated atomic.Bool
	var logins atomic.Int32
	const replacement = "fixture-private-replacement"
	device := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/auth/login" {
			proxy.ServeHTTP(w, r)
			return
		}
		want := wiringQBPass
		if rotated.Load() {
			want = replacement
		}
		if r.FormValue("password") != want || r.FormValue("username") != wiringQBUser {
			http.Error(w, "https://drive.example/s/fixture-private", http.StatusForbidden)
			return
		}
		logins.Add(1)
		fmt.Fprint(w, "Ok.")
	}))
	t.Cleanup(device.Close)
	second := setup.Downloader{ID: "office", Driver: "qbittorrent", URL: device.URL, SavePath: office.root, Category: "rk-tv", Username: wiringQBUser, Password: wiringQBPass}
	initial := applySetup(t, a, changeSetup(t, a, "init", setup.Draft{
		MediaRoot: t.TempDir(), DefaultDownloaderID: "home",
		Downloaders: []setup.Downloader{
			{ID: "home", Driver: "qbittorrent", URL: home.url, SavePath: home.root, Category: "rk-tv", Username: wiringQBUser, Password: wiringQBPass},
			second,
		},
		Indexers: []setup.Indexer{{ID: "catalog", URL: idx.url, Driver: "prowlarr", Key: setup.Key{APIKey: wiringProwlarrKey}}},
		Saving:   &setup.Saving{Manual: true, Kinds: []string{"bt"}, Preferred: "1080p", Minimum: "1080p"},
		Schedule: &setup.Schedule{Enabled: true, TimeZone: "UTC"},
	}))
	st := agentEpisodes(t, a)
	cli, _ := startAgentSocket(t, bin, a)
	runAgentScheduler(t, a)
	loaded := func(rev, id string, verified bool) {
		t.Helper()
		waitForRoundSync(t, "save configuration reload", 8*time.Second, func() bool {
			return a.saves.runningRevision() == rev && a.saves.snapshot().Download.Last > 0
		})
		s := cli.call(t, nil, "", "status")
		if s.Revision != rev || s.RunningRevision != rev || s.RestartRequired || s.Reason != "" ||
			s.DefaultDownloaderID != id || !slices.Contains(s.Downloaders, "home") || slices.Contains(s.Downloaders, "office") != verified {
			t.Fatal("agent reported the wrong running revision or verified devices")
		}
	}
	loaded(initial.Revision, "home", true)
	const switchDraft = `{"default_downloader_id":"office"}`
	if p := cli.change(t, nil, "preview", initial.Revision, "switch", switchDraft); p.DefaultDownloaderID != "office" ||
		!reflect.DeepEqual(p.PreviousDownloader, &panel.PreviousDownloader{InstanceID: "home"}) {
		t.Fatal("preview did not show an empty queue on the previous downloader")
	}
	loaded(initial.Revision, "home", true)

	rotated.Store(true)
	failed := applySetup(t, a, changeSetup(t, a, "expired", setup.Draft{Downloaders: []setup.Downloader{second}}))
	requireSetupCheck(t, failed.Checks, "downloader", "blocked")
	loaded(failed.Revision, "home", false)
	cli.checkStatusBody(t)
	cli.change(t, panel.ErrConflict, "apply", initial.Revision, "switch", switchDraft)
	for _, op := range []string{"preview", "apply"} {
		cli.change(t, panel.ErrDenied, op, failed.Revision, "unverified", switchDraft)
	}
	second.Password = replacement
	updated := applySetup(t, a, changeSetup(t, a, "replace", setup.Draft{Downloaders: []setup.Downloader{second}}))
	requireSetupCheck(t, updated.Checks, "downloader", "ok")
	loaded(updated.Revision, "home", true)
	loginCount := logins.Load()
	oldRequests, newRequests := home.counts(), office.counts()
	const first = `{"action":"submit","tmdb":53,"season":2,"episode":1}`
	const next = `{"action":"submit","tmdb":53,"season":2,"episode":2}`
	rev := updated.Revision
	cli.change(t, panel.ErrConflict, "apply", rev[:12], "short", first)
	cli.change(t, panel.ErrInvalid, "apply", rev, "", first)
	for _, extra := range []string{
		`"url":"https://drive.example/s/fixture-private"`, `"password_env":"FIXTURE_PRIVATE"`,
		`"media_root":"/fixture-private"`, `"hooks":{}`, `"script":"fixture-private"`,
		`"saving":{"follow":true}`, `"share_url":"https://drive.example/s/fixture-private"`,
	} {
		draft := `{"default_downloader_id":"office",` + extra + `}`
		cli.change(t, panel.ErrInvalid, "apply", rev, "refuse", draft)
	}
	p := cli.change(t, nil, "preview", rev, "first", first)
	jobs, err := st.ListJobs(ctx, store.JobFilter{})
	if err != nil || len(jobs) != 0 || p.Count != 1 || p.JobID != 0 || len(idx.counts()) != 0 ||
		!maps.Equal(home.counts(), oldRequests) || !maps.Equal(office.counts(), newRequests) || logins.Load() != loginCount {
		t.Fatal("preview or a rejected draft changed the queue or reached a service", err)
	}
	old := cli.change(t, nil, "apply", rev, "first", first)
	cli.change(t, panel.ErrConflict, "apply", rev, "first", next)
	pause := fmt.Sprintf(`{"action":"pause","job_id":%d,"if_version":%d}`, old.JobID, old.Version)
	paused := cli.change(t, nil, "apply", rev, "hold", pause)
	why := cli.call(t, nil, "", "preview", "--action", "why", "--tmdb", "53", "--season", "2", "--episode", "1")
	if why.JobID != old.JobID || why.Reason != registry.PausedByAgent || why.Version != paused.Version || why.Version <= old.Version {
		t.Fatal("why did not identify the paused job and its new version")
	}
	cli.change(t, panel.ErrConflict, "apply", rev, "stale", pause)
	wantPrevious := &panel.PreviousDownloader{InstanceID: "home", Count: 1, JobIDs: []int64{old.JobID}}
	preview := cli.change(t, nil, "preview", rev, "switch", switchDraft)
	view, err := a.AdminPreview(ctx, changeSetup(t, a, "review", setup.Draft{DefaultDownloaderID: "office"}))
	if err != nil || !reflect.DeepEqual(preview.PreviousDownloader, wantPrevious) ||
		!reflect.DeepEqual(view.(setupReport).PreviousDownloader, wantPrevious) || logins.Load() != loginCount ||
		!maps.Equal(home.counts(), oldRequests) || !maps.Equal(office.counts(), newRequests) {
		t.Fatal("switch previews must identify the paused job without contacting either device", err)
	}
	switched := cli.call(t, nil, "", "apply", "--base-revision", rev, "--request-id", "switch", "--downloader", "office")
	loaded(switched.Revision, "office", true)
	replay := cli.change(t, nil, "apply", rev, "switch", switchDraft)
	if switched.Revision == rev || !reflect.DeepEqual(switched.PreviousDownloader, wantPrevious) || !reflect.DeepEqual(switched, replay) {
		t.Fatal("lost original switch result on replay")
	}
	cli.change(t, panel.ErrConflict, "apply", rev, "obsolete", next)
	retry := fmt.Sprintf(`{"action":"retry","job_id":%d,"if_version":%d}`, why.JobID, why.Version)
	resumed := cli.change(t, nil, "apply", switched.Revision, "resume", retry)
	current := cli.change(t, nil, "apply", switched.Revision, "second", next)
	if resumed.JobID != old.JobID || resumed.Version <= why.Version || resumed.State != "requested" || current.JobID == old.JobID || current.Count != 1 {
		t.Fatal("retry did not preserve the old job or the new job was not queued")
	}
	waitForRoundSync(t, "both bound downloads", 8*time.Second, func() bool {
		rows, err := st.ListJobs(ctx, store.JobFilter{})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 2 && rows[0].State == registry.JobDownloading && rows[1].State == registry.JobDownloading {
			return true
		}
		a.saves.checkNow()
		return false
	})
	for jobID, deviceID := range map[int64]string{old.JobID: "home", current.JobID: "office"} {
		attempts, err := st.ListAttempts(ctx, jobID)
		if err != nil || len(attempts) != 1 || attempts[0].DownloaderInstanceID != deviceID {
			t.Fatalf("job %d did not stay on %s: %v", jobID, deviceID, err)
		}
	}
	if logins.Load() <= loginCount || home.counts()["torrents/add"] != 1 || office.counts()["torrents/add"] != 1 {
		t.Fatal("expected one submission per device and a fresh login with the replacement credential")
	}
	if r := cli.call(t, nil, "", "preview", "--action", "why", "--tmdb", "53", "--season", "2", "--episode", "2"); r.JobID != current.JobID || r.State != "downloading" {
		t.Fatal("why did not report the new download")
	}
}

func agentCheck(t *testing.T, bin string) {
	env := newRoundSyncEnv(t, "")
	setTestAuthX(t)
	t.Setenv("FNTV_TOKEN", "tok-048")
	env.feiniu.emptyFeeds = true
	c := newSaveController(&globalOptions{config: env.dir}, &serveOptions{autoInterval: time.Hour})
	a, err := newSetupApplication(c)
	if err != nil {
		t.Fatal(err)
	}
	runAgentScheduler(t, a)
	cli, _ := startAgentSocket(t, bin, a)
	waitForRoundSync(t, "startup check", 5*time.Second, func() bool { return c.snapshot().Sync.Last != 0 })
	start := env.feiniu.count()
	if start == 0 {
		t.Fatal("missing initial sync")
	}
	rev := c.runningRevision()
	const draft = `{"action":"check"}`
	peek := cli.change(t, nil, "preview", rev, "check-one", draft)
	if peek.State != "check_ready" || env.feiniu.count() != start {
		t.Fatal("check preview contacted the library", peek.State)
	}
	queued := cli.change(t, nil, "apply", rev, "check-one", draft)
	if queued.State != "check_queued" {
		t.Fatal("no check scheduled", queued.State, queued.Reason)
	}
	waitForRoundSync(t, "one extra sync", 5*time.Second, func() bool {
		return env.feiniu.count() >= 2*start && !c.snapshot().Sync.Running
	})
	replay := cli.change(t, nil, "apply", rev, "check-one", draft)
	if replay.State != queued.State || c.snapshot().Download.Last != 0 || env.feiniu.count() != 2*start || len(c.check) != 0 {
		t.Fatal("replayed a check or woke a disabled stage")
	}
}

func TestRestrictedAgentInboxSelection(t *testing.T) {
	bin := buildAgentCLI(t)
	for _, tc := range []struct {
		name          string
		episode, want int
	}{
		{"paused", 1, 0},
		{"off", 1, 0},
		{"wrong_episode", 1, 0},
		{"season_missing_file", 0, 0},
		{"season_with_pause", 0, 1},
		{"changed_after_preview", 1, 0},
		{"allowed", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			a, _, services := agentFixture(t)
			st := agentEpisodes(t, a)
			if tc.name == "season_with_pause" {
				applySetup(t, a, changeSetup(t, a, "packs", setup.Draft{Saving: &setup.Saving{
					Manual: true, Intent: true, Packs: true, Kinds: []string{"bt"}, Preferred: "2160p", Minimum: "1080p",
				}}))
			}
			cli, _ := startAgentSocket(t, bin, a)
			rev := cli.call(t, nil, "", "status").Revision
			pause := func() {
				i, err := st.CreateSaveIntent(ctx, registry.LocalSaveIntent{TMDBID: 53, MediaType: "tv",
					Scope: registry.SaveScopeEpisode, Season: intPtrCLI(2), Episode: intPtrCLI(1), Mode: registry.SaveModeOn, TargetQuality: "1080p"})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := st.PauseSaveIntent(ctx, i.ID, i.Revision); err != nil {
					t.Fatal(err)
				}
			}
			episodes := []int{1}
			switch tc.name {
			case "season_with_pause":
				episodes = append(episodes, 2)
				pause()
			case "paused":
				pause()
			case "off":
				if _, err := st.CreateSaveOff(ctx, registry.SaveIntentKey{TMDBID: 53, MediaType: "tv", Scope: registry.SaveScopeEpisode, Season: 2, Episode: 1}); err != nil {
					t.Fatal(err)
				}
			case "wrong_episode", "season_missing_file":
				episodes = []int{2}
			}
			body := v3Torrent("1080p", episodes...).torrent
			id := fmt.Sprintf("%x", sha256.Sum256(body))
			inbox := filepath.Join(a.dir, "inbox")
			if err := os.MkdirAll(inbox, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(inbox, id+".torrent"), body, 0600); err != nil {
				t.Fatal(err)
			}
			d, err := json.Marshal(panel.AgentDraft{Action: panel.ActionSubmit, TMDBID: 53, Season: 2, Episode: tc.episode,
				InboxID: id, AcceptUnknownSeeders: true})
			if err != nil {
				t.Fatal(err)
			}
			before, counts := services.counts()
			p := cli.change(t, nil, "preview", rev, "inbox", string(d))
			if jobs, err := st.ListJobs(ctx, store.JobFilter{}); err != nil || len(jobs) != 0 {
				t.Fatalf("preview changed queue: %v", err)
			}
			wantPreview := tc.want
			if tc.name == "changed_after_preview" {
				wantPreview = 1
				pause()
			}
			r := cli.change(t, nil, "apply", rev, "inbox", string(d))
			if p.Count != wantPreview || r.Count != tc.want || tc.want == 0 && (r.JobID != 0 || r.Reason == "") {
				t.Fatalf("preview=%d/%s apply=%d/%s", p.Count, p.Reason, r.Count, r.Reason)
			}
			if again := cli.change(t, nil, "apply", rev, "inbox", string(d)); !reflect.DeepEqual(again, r) {
				t.Fatal("replay returned a different result")
			}
			jobs, err := st.ListJobs(ctx, store.JobFilter{})
			if err != nil || len(jobs) != tc.want {
				t.Fatalf("jobs=%d err=%v", len(jobs), err)
			}
			if tc.want == 1 && (jobs[0].ID != r.JobID || *jobs[0].Episode != episodes[len(episodes)-1]) {
				t.Fatal("unexpected episode queued")
			}
			if ps, qs := services.counts(); ps != before || !reflect.DeepEqual(qs, counts) {
				t.Fatal("submission contacted a service")
			}
		})
	}
}
