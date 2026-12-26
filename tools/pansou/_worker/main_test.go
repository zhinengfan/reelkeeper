package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pansou/config"
	"pansou/internal/panwire"
	"pansou/plugin"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

const magnet = "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"
const resultsPage = `<div class="tgme_widget_message_wrap"><div class="tgme_widget_message" data-post="sample/1">
<a class="tgme_widget_message_date"><time datetime="2025-02-03T01:02:03Z"></time></a>
<div class="tgme_widget_message_text">Night Window<br><a href="` + magnet + `">` + magnet + `</a></div></div></div>`

func response(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

func request(t *testing.T, ids []string, rt http.RoundTripper) panwire.Response {
	t.Helper()
	commit, _ := panwire.Catalog()
	req := panwire.Request{Protocol: panwire.Protocol(), Commit: commit, Sources: ids, Query: "Night Window", Types: []string{"quark"}}
	b, _ := json.Marshal(req)
	var out bytes.Buffer
	if err := serve(bytes.NewReader(b), &out, rt); err != nil {
		t.Fatal(err)
	}
	var res panwire.Response
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Commit != commit || len(res.Sources) != len(ids) {
		t.Fatal("bad response")
	}
	return res
}

func TestEverySelectableEntryUsesGuard(t *testing.T) {
	_, rows := panwire.Catalog()
	var plugins, channels int
	for _, row := range rows {
		if !row.Selectable() {
			if _, ok := names[row.ID]; ok {
				t.Fatalf("blocked ID compiled: %s", row.ID)
			}
			continue
		}
		if strings.HasPrefix(row.ID, "plugin:") {
			if _, ok := plugin.GetPluginByName(names[row.ID]); !ok {
				t.Fatalf("missing registration %s", row.ID)
			}
			plugins++
		} else {
			channels++
		}
		t.Run(row.ID, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), panwire.SourceTimeout)
			defer cancel()
			var calls atomic.Int32
			transport := transportFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				return response(http.StatusTooManyRequests, ""), nil
			})
			got := search(ctx, row, panwire.Request{Query: "Night Window", Types: []string{"quark"}}, transport)
			if calls.Load() != 1 || got.Status != panwire.RateLimited {
				t.Errorf("expected one synthetic 429, received %d status %s", calls.Load(), got.Status)
			}
		})
	}
	if plugins != len(plugin.GetRegisteredPlugins()) || plugins+channels != len(names) || channels == 0 {
		t.Fatal("registry mismatch")
	}
}

func TestRealParsers(t *testing.T) {
	const api = "plugin:913996092942d5be"
	const titles = "plugin:56171f1f36a77570"
	const shares = "plugin:96a0eb68d8b301e5"
	for id, body := range map[string]string{
		api:    `{"code":1,"list":[{"vod_id":1,"vod_name":"Night Window","vod_down_from":"magnet","vod_down_url":"` + magnet + `"}]}`,
		titles: `<a class="video-card" href="/voddetail/12/" title="Night Window"></a>`,
		shares: `{"code":0,"data":[{"unique_id":"f1","title":"Night Window","links":[{"type":"quark","url":"https://cloud.example/s/sample","password":"fixture"},{"type":"baidu","url":"https://other.example/s/ignore"}]}]}`,
	} {
		var count atomic.Int32
		res := request(t, []string{id}, transportFunc(func(r *http.Request) (*http.Response, error) {
			count.Add(1)
			if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
				t.Error("unexpected credentials")
			}
			return response(200, body), nil
		}))
		out := res.Sources[0]
		if count.Load() != 1 || out.Status != panwire.OK || len(out.Hits) != 1 {
			t.Errorf("%s: %d requests, status %s, %d hits", id, count.Load(), out.Status, len(out.Hits))
			continue
		}
		h := out.Hits[0]
		switch id {
		case titles:
			if h.Type != "title" || h.URL != "" || h.Note != "Night Window" {
				t.Error("guest search left title scope")
			}
		case shares:
			if h.Type != "quark" || h.URL != "https://cloud.example/s/sample" || h.Password != "fixture" {
				t.Error("cloud filtering lost the selected offer")
			}
		default:
			if h.Type != "magnet" || h.URL != magnet {
				t.Error("lost magnet lead")
			}
		}
	}
}

func TestAllChannelParsers(t *testing.T) {
	var ids []string
	for id := range names {
		if strings.HasPrefix(id, "tg:") {
			ids = append(ids, id)
		}
	}
	for len(ids) > 0 {
		count := min(len(ids), panwire.MaxSources)
		result := request(t, ids[:count], transportFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet || r.URL.Query().Get("q") != "Night Window" {
				t.Error("unexpected channel query")
			}
			return response(http.StatusOK, resultsPage), nil
		}))
		for i, row := range result.Sources {
			if row.ID != ids[i] || row.Status != panwire.OK || len(row.Hits) != 1 || row.Hits[0].URL != magnet {
				t.Fatalf("invalid synthetic channel result for %s", ids[i])
			}
		}
		ids = ids[count:]
	}
}

func TestRejectsWholeRequestBeforeSearching(t *testing.T) {
	commit, rows := panwire.Catalog()
	var blocked, ok string
	for _, s := range rows {
		if s.Selectable() {
			ok = s.ID
		} else {
			blocked = s.ID
		}
	}
	none := transportFunc(func(r *http.Request) (*http.Response, error) {
		t.Error("unexpected request")
		return response(429, ""), nil
	})
	stale, _ := json.Marshal(panwire.Request{Protocol: "rk-pansearch/1/stale", Commit: commit, Query: "fixture", Types: []string{"quark"}, Sources: []string{ok}})
	if serve(bytes.NewReader(stale), io.Discard, none) == nil {
		t.Fatal("accepted a different review of the same upstream commit")
	}
	for _, ids := range [][]string{{ok, ok}, {ok, blocked}, {ok, "unknown"}, {ok, ok, ok, ok, ok}, nil} {
		b, _ := json.Marshal(panwire.Request{Protocol: panwire.Protocol(), Commit: commit, Query: "fixture", Types: []string{"quark"}, Sources: ids})
		if serve(bytes.NewReader(b), io.Discard, none) == nil {
			t.Fatal("accepted invalid request")
		}
	}
	if serve(strings.NewReader(strings.Repeat(" ", panwire.MaxRequest+1)), io.Discard, none) == nil {
		t.Fatal("accepted oversized input")
	}
}

func TestDeadlineDoesNotLoseFastResult(t *testing.T) {
	var ids []string
	for id := range names {
		if strings.HasPrefix(id, "tg:") {
			ids = append(ids, id)
		}
		if len(ids) == 2 {
			break
		}
	}
	var count atomic.Int32
	started := time.Now()
	got := request(t, ids, transportFunc(func(r *http.Request) (*http.Response, error) {
		if count.Add(1) == 1 {
			return response(200, resultsPage), nil
		}
		<-r.Context().Done()
		return nil, r.Context().Err()
	}))
	if time.Since(started) > panwire.SourceTimeout+time.Second {
		t.Fatal("search did not stop")
	}
	var ok, timeout bool
	for _, s := range got.Sources {
		ok = ok || (s.Status == "ok" && len(s.Hits) == 1)
		timeout = timeout || s.Status == panwire.Timeout
	}
	if !ok || !timeout {
		t.Fatalf("missing fast result or timeout: %s %s", got.Sources[0].Status, got.Sources[1].Status)
	}
}

// Only the explicitly compiled test binary supports the playback experiment.
// Its transport never opens a socket.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "rk-pansearch-fixture" {
		if len(os.Args) == 2 && os.Args[1] == "--offline-fixture" {
			fmt.Println("offline")
			os.Exit(0)
		}
		start(transportFunc(loadFixture))
		os.Exit(0)
	}
	config.AppConfig = &config.Config{PluginTimeout: panwire.SourceTimeout, AsyncResponseTimeoutDur: panwire.SourceTimeout, CachePath: "."}
	os.Exit(m.Run())
}

var memory sync.Once
var ballast []byte

func loadFixture(req *http.Request) (*http.Response, error) {
	switch req.URL.Query().Get("q") {
	case "slow":
		<-req.Context().Done()
		return nil, req.Context().Err()
	case "oversize":
		return response(200, strings.Repeat("a", panwire.MaxBody+1)), nil
	case "crash":
		os.Exit(86)
	case "memory":
		memory.Do(func() {
			ballast = make([]byte, 96<<20)
			for i := 0; i < len(ballast); i += 4096 {
				ballast[i] = 1
			}
		})
		time.Sleep(200 * time.Millisecond)
	}
	return response(200, resultsPage), nil
}
