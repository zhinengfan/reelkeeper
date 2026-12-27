//go:build darwin || linux

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/panel"
)

func TestAdminFavoriteMatchHTTP(t *testing.T) {
	// Keep the temporary Unix socket path below the platform limit.
	t.Setenv("TMPDIR", "/tmp")
	a, st, _, lib := matchFixture(t)
	a.saves.active = nil
	a.saves.opts.downloadExplicit = true
	runAgentScheduler(t, a)
	waitForRoundSync(t, "verified collection", 5*time.Second, func() bool {
		return a.saves.snapshot().Sync.Last > 0
	})
	svc, err := panel.Start(panel.Options{DataDir: a.dir, Assets: panel.Assets(), Addr: "127.0.0.1:0"}, a, a)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	opening, err := (panel.Control{DataDir: a.dir}).Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	admin := &http.Client{Jar: jar, Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	agent := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", filepath.Join(a.dir, "agent", "rk.sock"))
		},
	}}
	var session struct{ CSRF string }
	request := func(path, body string, want int) []byte {
		t.Helper()
		client, origin := admin, opening.URL
		if strings.HasPrefix(path, "/agent/") {
			client, origin = agent, "http://rk"
		}
		method := http.MethodPost
		if body == "" {
			method = http.MethodGet
		}
		req, err := http.NewRequest(method, origin+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if client == admin {
			req.Header.Set("Origin", origin)
			req.Header.Set("X-CSRF-Token", session.CSRF)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != want || !json.Valid(raw) {
			t.Fatalf("%s returned %d, want %d, read error %v", path, res.StatusCode, want, err)
		}
		return raw
	}
	if err := json.Unmarshal(request("/api/pair", fmt.Sprintf(`{"code":%q}`, opening.Code), 200), &session); err != nil || session.CSRF == "" {
		t.Fatal("pairing failed", err)
	}
	var status setupStatus
	if err := json.Unmarshal(request("/api/status", "", 200), &status); err != nil || status.Favorites == nil || len(status.Favorites.Pending) != 1 {
		t.Fatal("no candidate on the management API", err)
	}
	id := status.Favorites.Pending[0].ID
	input := fmt.Sprintf(`{"request_id":"m1","base_revision":%q,"draft":{"match":{"id":%q,"tmdb_id":52}}}`, status.Revision, id)
	before := lib.reads.Load()
	request("/api/apply", input, 400)
	request("/api/test", input, 400)
	request("/api/preview", strings.Replace(input, `"match":`, `"takeover":"all","match":`, 1), 400)
	request("/api/preview", strings.Replace(input, `"match":`, `"confirm_routes":true,"match":`, 1), 400)
	request("/api/preview", strings.Replace(input, id, "private-guid-series", 1), 409)
	raw := request("/api/preview", input, 200)
	checkAgentOutput(t, string(raw))
	var report setupReport
	if err := json.Unmarshal(raw, &report); err != nil || report.Favorites == nil || report.Favorites.Match == nil {
		t.Fatal("missing confirmation preview", err)
	}
	m := report.Favorites.Match
	if m.ID != id || m.Confirm == "" || m.Action != "create" || !strings.Contains(string(raw), `"seasons":[2]`) {
		t.Fatal("preview omitted the selected favorite or its grant")
	}
	confirmed := strings.Replace(input, `"tmdb_id":52`, fmt.Sprintf(`"tmdb_id":52,"confirm":%q`, m.Confirm), 1)
	request("/agent/apply", confirmed, 400)
	request("/api/apply", strings.Replace(confirmed, "m1", "m2", 1), 409)
	request("/api/apply", strings.Replace(confirmed, status.Revision, "stale", 1), 409)
	request("/api/apply", strings.Replace(confirmed, `"tmdb_id":52`, `"tmdb_id":51`, 1), 409)
	request("/api/apply", strings.Replace(confirmed, m.Confirm, "invalid", 1), 409)
	if yes, err := st.IsFavorited(context.Background(), 52); err != nil || yes || lib.reads.Load() != before {
		t.Fatal("an invalid request reached the library or bound the favorite", err)
	}
	applied := request("/api/apply", confirmed, 200)
	if !strings.Contains(string(applied), `"applied":true`) || lib.reads.Load() <= before {
		t.Fatal("confirmation did not re-read the collection and apply the match")
	}
	waitForRoundSync(t, "matched favorite after the controller resumed", 5*time.Second, func() bool {
		v := a.favoriteStatus(context.Background())
		return v != nil && v.Reason == "" && v.Count == 1 && v.Unmatched == 0
	})
	if yes, err := st.IsFavorited(context.Background(), 52); err != nil || !yes {
		t.Fatal("confirmed match did not reach the registry", err)
	}
}
