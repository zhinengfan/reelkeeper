package pan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/source/pan/panwire"
)

func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "rk-pansearch-protocol-test" {
		protocolPeer()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func protocolPeer() {
	var req panwire.Request
	if err := json.NewDecoder(os.Stdin).Decode(&req); err != nil {
		os.Exit(2)
	}
	if len(os.Args) != 1 || os.Getenv("RK_TEST_PRIVATE") != "" || os.Getenv("PATH") != "" || os.Getenv("HOME") != "." || os.Getenv("CACHE_PATH") != "." {
		os.Exit(3)
	}
	if err := os.WriteFile("scratch", []byte("isolated"), 0600); err != nil {
		os.Exit(4)
	}
	fmt.Fprint(os.Stderr, "fixture-private-stderr")
	res := panwire.Response{Protocol: req.Protocol, Commit: req.Commit}
	switch req.Query {
	case "crash":
		os.Exit(25)
	case "hang":
		time.Sleep(30 * time.Second)
	case "oversize":
		_, _ = io.WriteString(os.Stdout, strings.Repeat("x", panwire.MaxResponse+1))
		return
	case "junk":
		fmt.Fprint(os.Stdout, "fixture-private-output")
		return
	case "version":
		res.Commit = "wrong"
	case "protocol":
		res.Protocol = "wrong"
	}
	for i, id := range req.Sources {
		s := panwire.Outcome{ID: id, Status: panwire.OK}
		s.Hits = []panwire.Hit{
			{Type: "quark", URL: "https://cloud.example/s/private", Password: "fixture-pass", Note: "A"},
			{Type: "aliyun", URL: "https://other.example/s/2", Note: "B"},
			{Type: "title", Note: "Reading Room"},
			{Type: "magnet", URL: "magnet:?xt=urn:btih:" + strings.Repeat("0", 40)},
		}
		switch req.Query {
		case "bad id":
			s.ID = "plugin:unknown"
		case "bad status":
			s.Status = "fixture-private-status"
		case "bad kind":
			s.Hits[0].Type = "unexpected"
		case "bad URL":
			s.Hits[0].URL = "file:///untrusted"
		case "first fails":
			for _, source := range BuiltinSources() {
				if source.Selectable && strings.HasPrefix(source.ID, "tg:") {
					if source.ID == id {
						s.Status, s.Hits = panwire.RateLimited, nil
					}
					break
				}
			}
		case "partial":
			if i == 0 {
				s.Status = panwire.RateLimited
				s.Hits = nil
			}
		case "all timed out":
			s.Status = panwire.Timeout
			s.Hits = nil
		}
		res.Sources = append(res.Sources, s)
	}
	_ = json.NewEncoder(os.Stdout).Encode(res)
}

func channelIDs(t *testing.T, n int) []string {
	t.Helper()
	var ids []string
	for _, s := range BuiltinSources() {
		if s.Selectable && strings.HasPrefix(s.ID, "tg:") {
			ids = append(ids, s.ID)
		}
		if len(ids) == n {
			return ids
		}
	}
	t.Fatal("audited channel catalog missing")
	return nil
}

func peer(t *testing.T, n int) *Client {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("bundled search targets Linux and macOS")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "rk-pansearch-protocol-test")
	if err := os.Symlink(exe, path); err != nil {
		t.Fatal(err)
	}
	c := New(Config{Base: BuiltinBase, Types: []string{"aliyun", "quark"}, ApprovedSources: channelIDs(t, n)})
	c.builtin = &builtinSearch{path: path}
	return c
}

func TestBuiltinRotatesBoundsAndRedacts(t *testing.T) {
	t.Setenv("RK_TEST_PRIVATE", "private")
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	c := peer(t, 6)
	c.cfg.DisabledSources = []string{c.cfg.ApprovedSources[5]}
	seen := map[string]bool{}
	for range 2 {
		r, err := c.SearchWithStatus(context.Background(), "Night Window", 0)
		if err != nil {
			t.Fatal(err)
		}
		if !r.Partial || len(r.Sources) != 4 || r.Remaining != 1 || len(r.Results) != 8 || len(r.Hints) != 8 {
			t.Fatalf("unexpected coverage %d/%d, %d hits", len(r.Sources), r.Remaining, len(r.Results))
		}
		for _, status := range r.Sources {
			if status.Status != "ok" || status.LastSuccess.IsZero() {
				t.Fatal("missing source health")
			}
			seen[status.ID] = true
		}
		if r.Results[0].Type != "aliyun" || r.Results[0].Note != "B" || r.Results[4].Password != "fixture-pass" || r.Hints[1].Reason != "manifest_unavailable" {
			t.Fatal("offers and hints not separated in provider order")
		}
		info, _ := json.Marshal(r)
		if strings.Contains(string(info), "private") || strings.Contains(string(info), "fixture-pass") || strings.Contains(string(info), "magnet:") {
			t.Fatal("diagnostic leaked an offer")
		}
	}
	if len(seen) != 5 || seen[c.cfg.DisabledSources[0]] {
		t.Fatal("rotation omitted a source or contacted a disabled one")
	}
	if matches, _ := filepath.Glob(filepath.Join(tmp, "rk-search-*")); len(matches) != 0 {
		t.Fatal("scratch data survived child exit")
	}
}

func TestBuiltinBackoffAndPartialResults(t *testing.T) {
	c := peer(t, 2)
	r, err := c.SearchWithStatus(context.Background(), "partial", 1)
	if err != nil || !r.Partial || len(r.Results) != 1 || r.Sources[0].Status != panwire.RateLimited || r.Sources[0].RetryAfter.IsZero() {
		t.Fatalf("partial failure was hidden: %v", err)
	}
	r, err = c.SearchWithStatus(context.Background(), "success", 0)
	if err != nil || len(r.Results) != 2 || r.Remaining != 1 || !r.Partial || r.Results[0].Source == r.Sources[0].ID {
		t.Fatal("source was retried during backoff")
	}
	_, err = c.SearchWithStatus(context.Background(), "all timed out", 0)
	if !errors.Is(err, ErrBuiltinFailed) {
		t.Fatal("reported empty success for all failures")
	}
	r, err = c.SearchWithStatus(context.Background(), "success", 0)
	if !errors.Is(err, ErrBuiltinFailed) || r.Remaining != 2 || !r.Partial {
		t.Fatal("all sources cooling down")
	}
}

func TestBuiltinRequiresGrantsAndExactProtocol(t *testing.T) {
	c := peer(t, 1)
	for _, query := range []string{"crash", "junk", "oversize", "version", "protocol", "bad id", "bad status", "bad kind"} {
		t.Run(query, func(t *testing.T) {
			c.builtin.sources = nil
			_, err := c.Search(context.Background(), query, 0)
			if !errors.Is(err, ErrBuiltinFailed) || strings.Contains(err.Error(), "private") {
				t.Fatalf("expected safe failure, got %v", err)
			}
		})
	}
	c.builtin.sources = nil
	r, err := c.SearchWithStatus(context.Background(), "bad URL", 0)
	if err != nil || !r.Partial || len(r.Results) != 1 || r.Results[0].Note != "B" {
		t.Fatal("invalid share reached caller")
	}
	c.builtin = &builtinSearch{path: filepath.Join(t.TempDir(), "missing")}
	if _, err := c.Search(context.Background(), "valid", 0); !errors.Is(err, ErrBuiltinUnavailable) {
		t.Fatal("missing helper did not fail closed")
	}
	blocked := ""
	for _, s := range BuiltinSources() {
		if !s.Selectable {
			blocked = s.ID
			break
		}
	}
	if blocked == "" {
		t.Fatal("missing blocked sources")
	}
	for _, ids := range [][]string{nil, {"*"}, {"plugin:unknown"}, {blocked}, append(slices.Clone(c.cfg.ApprovedSources), blocked)} {
		c.cfg.ApprovedSources = ids
		if _, err := c.Search(context.Background(), "valid", 0); !errors.Is(err, ErrBuiltinApproval) {
			t.Fatal("unapproved source reached executable")
		}
	}
}

func TestBuiltinCancelsAndReaps(t *testing.T) {
	c := peer(t, 1)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := c.Search(ctx, "hang", 0); done <- err }()
	start := time.Now()
	for {
		matches, _ := filepath.Glob(filepath.Join(tmp, "rk-search-*", "scratch"))
		if len(matches) == 1 {
			break
		}
		if time.Since(start) > 5*time.Second {
			t.Fatal("child did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := c.Search(context.Background(), "second", 0); !errors.Is(err, ErrBuiltinBusy) {
		t.Fatal("two children admitted")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal("cancellation was lost")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled child not reaped")
	}
	if matches, _ := filepath.Glob(filepath.Join(tmp, "rk-search-*")); len(matches) > 0 {
		t.Fatal("scratch survived cancellation")
	}
	c.cfg.Timeout = 50 * time.Millisecond
	if _, err := c.Search(context.Background(), "hang", 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("configured deadline ignored")
	}
	c.cfg.Timeout = 5 * time.Second
	if _, err := c.Search(context.Background(), "recovered", 1); err != nil {
		t.Fatal(err)
	}
}

func TestExplicitExternalNeverFallsBackOrFollowsRedirect(t *testing.T) {
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("query escaped endpoint") }))
	defer destination.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	c := New(Config{Base: redirect.URL, ApprovedSources: channelIDs(t, 1)})
	if _, err := c.Search(context.Background(), "private-query", 0); err == nil || !strings.Contains(err.Error(), "307") || strings.Contains(err.Error(), "private") {
		t.Fatalf("unexpected redirect %v", err)
	}
	bad, _ := newSearchServer(t, 200, `{"code":5,"message":"https://cloud.example/s/private?password=fixture"}`)
	c = New(Config{Base: bad.URL})
	if _, err := c.Search(context.Background(), "private-query", 0); err == nil || strings.Contains(err.Error(), "private") {
		t.Fatal("external endpoint leaked sensitive data")
	}
	srv, _ := newSearchServer(t, 200, `{"data":{"total":-99,"merged_by_type":{"quark":[{"url":"magnet:?xt=urn:btih:example"},{"url":"https://cloud.example/s/1"}]}}}`)
	report, err := New(Config{Base: srv.URL}).SearchWithStatus(context.Background(), "fixture", 0)
	if err != nil || len(report.Results) != 1 || len(report.Hints) != 1 || report.Hints[0].Reason != "manifest_unavailable" {
		t.Fatalf("external results: %v", err)
	}
	grouped, _ := newSearchServer(t, 200, `{"data":{"merged_by_type":{"magnet":[{"url":"magnet:?xt=urn:btih:grouped"},{"url":"https://cloud.example/s/reject"}]}}}`)
	for _, kinds := range [][]string{nil, {"quark", "magnet"}} {
		report, err := New(Config{Base: grouped.URL, Types: kinds}).SearchWithStatus(context.Background(), "fixture", 0)
		if err != nil || len(report.Results) != 0 || len(report.Hints) != 1 || !report.Partial {
			t.Fatal("separate magnet group was lost, duplicated or treated as a share")
		}
	}
}

func TestExternalSearchBoundsDecodedArraysAndRedactsQuery(t *testing.T) {
	for _, body := range []string{
		`{"code":4,"message":"Night Window search failed"}`,
		`{"data":{"merged_by_type":{"quark":[` + strings.Repeat("{},", 20000) + `{}]}}}`,
	} {
		srv, _ := newSearchServer(t, http.StatusOK, body)
		_, err := New(Config{Base: srv.URL}).Search(context.Background(), "Night Window", 0)
		if err == nil || strings.Contains(err.Error(), "Night Window") {
			t.Fatal("unexpected success or leaked query")
		}
	}
	var reply panwire.Response
	for range panwire.MaxSources {
		row := panwire.Outcome{ID: "fixture", Status: panwire.OK}
		for range panwire.MaxHits {
			row.Hits = append(row.Hits, panwire.Hit{Type: "cloud", URL: "https://cloud.example/a", Password: "sample", Note: "{}", DateTime: "2025-01-01"})
		}
		reply.Sources = append(reply.Sources, row)
	}
	body, _ := json.Marshal(reply)
	var got panwire.Response
	if err := decodeReply(body, &got); err != nil || len(got.Sources) != panwire.MaxSources || len(got.Sources[0].Hits) != panwire.MaxHits {
		t.Fatal("rejected a full valid response")
	}
}
