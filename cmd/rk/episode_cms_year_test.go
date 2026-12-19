package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type twoSiteStub struct {
	srv *httptest.Server

	mu      sync.Mutex
	queries []string
}

func newTwoSiteStub(t *testing.T) *twoSiteStub {
	t.Helper()
	stub := &twoSiteStub{}
	stub.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.mu.Lock()
		stub.queries = append(stub.queries, r.URL.Path)
		stub.mu.Unlock()
		base := "http://" + r.Host

		switch {
		case r.URL.Path == "/site1/api.php/provide/vod/":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"code":1,"list":[
				{"vod_id":5560,"vod_name":"黑暗荣耀 第二季","vod_year":"2023","vod_area":"韩国","vod_class":"韩剧","vod_actor":"宋慧乔","vod_remarks":"第8集","vod_play_from":"主线","vod_play_url":"第01集$%s/site1/5560/e1.m3u8"}
			]}`, base)
		case r.URL.Path == "/site2/api.php/provide/vod/":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"code":1,"list":[
				{"vod_id":145126,"vod_name":"黑暗荣耀","vod_year":"2024","vod_area":"中国大陆","vod_class":"现代都市","vod_remarks":"第41-66集完结","vod_play_from":"主线","vod_play_url":"第01集$%s/site2/145126/e1.m3u8"},
				{"vod_id":7747,"vod_name":"黑暗荣耀","vod_year":"2022","vod_area":"韩国","vod_class":"韩剧","vod_actor":"宋慧乔","vod_remarks":"第08集","vod_play_from":"主线","vod_play_url":"第01集$%s/site2/7747/e1.m3u8"}
			]}`, base, base)
		case isSegmentRequest(r.URL.Path):
			writeFakeTSSegment(w)
		case strings.HasPrefix(r.URL.Path, "/site1/") || strings.HasPrefix(r.URL.Path, "/site2/"):
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:2.0,\nseg.ts\n#EXT-X-ENDLIST\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(stub.srv.Close)
	return stub
}

// writeTwoSiteSources writes a sources.yaml with the two live stubs plus a
// disabled one (aggregation must skip alive: false).
func writeTwoSiteSources(t *testing.T, stub *twoSiteStub) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sources.yaml")
	body := fmt.Sprintf(`cms:
  - key: site1
    name: 站一
    api: %s/site1/api.php/provide/vod/
    referer: %s/
    alive: true
  - key: site2
    name: 站二
    api: %s/site2/api.php/provide/vod/
    referer: %s/
    alive: true
  - key: off
    name: 停用站
    api: https://off.example.test/api.php/provide/vod/
    referer: https://off.example.test/
    alive: false
fntv:
  media_root: %s
`, stub.srv.URL, stub.srv.URL, stub.srv.URL, stub.srv.URL, t.TempDir())
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write sources: %v", err)
	}
	return path
}

func TestCMSFetchPublishesAndRegistersTMDBStrm(t *testing.T) {
	t.Setenv("TMDB_API_KEY", "")
	t.Setenv("RK_SERVE_URL", "")
	dir := writeCLIConfigDir(t)
	dbPath := filepath.Join(dir, "registry.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	seedManualTitle(t, st, 12345, "黑暗荣耀", "The Glory", 2022)
	st.Close()

	mediaRoot := t.TempDir()
	config, err := os.ReadFile(writeTwoSiteSources(t, newTwoSiteStub(t)))
	if err != nil {
		t.Fatal(err)
	}
	config = append(config, []byte("playback:\n  serve_url: http://player.test:7570\n")...)
	if err := os.WriteFile(filepath.Join(dir, "sources.yaml"), config, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "selection.pan.yaml"), []byte("["), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--config", dir, "--json", "episode", "fetch", "--media-root", mediaRoot, "--episodes", "1"}
	preview, _, err := runRoot(t, append(append([]string{}, args...), "--title", "黑暗荣耀", "--year", "2022", "--dry-run")...)
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, preview)
	}
	var planned cmsFetchReport
	if err := json.Unmarshal([]byte(preview), &planned); err != nil || planned.TMDBID != 12345 || !planned.DryRun {
		t.Fatalf("preview = %s, err = %v", preview, err)
	}
	if files := strmFilesUnder(t, mediaRoot); len(files) != 0 {
		t.Fatalf("preview wrote %v", files)
	}

	for run := range 2 {
		output, _, err := runRoot(t, append(append([]string{}, args...), "--tmdb-id", "12345")...)
		if err != nil {
			t.Fatalf("fetch: %v\n%s", err, output)
		}
		var report cmsFetchReport
		if err := json.Unmarshal([]byte(output), &report); err != nil || report.MaterializationOutcome == nil || report.Written != 1-run {
			t.Fatalf("run %d output = %s, err = %v", run, output, err)
		}
	}

	reg, err := lifecycle.OpenRegistry(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	rows, err := reg.ListArtifactsByTitle(context.Background(), 12345)
	if err != nil || len(rows) != 1 || rows[0].Path == nil {
		t.Fatalf("registered artifacts = %+v, err = %v", rows, err)
	}
	body, err := os.ReadFile(*rows[0].Path)
	if err != nil || string(body) != "http://player.test:7570/hls?tmdb=12345&type=tv&season=1&ep=1\n" {
		t.Fatalf("registered file = %q, err = %v", body, err)
	}
}
