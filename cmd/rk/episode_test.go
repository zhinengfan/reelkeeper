package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/config"
)

const fetchTestReferer = "https://www.example.test/"

// fetchStub is a minimal CMS site: one search/detail endpoint plus two
// playable episodes. It lets the strm-writing tests run without the network.
type fetchStub struct {
	srv *httptest.Server

	mu       sync.Mutex
	searches []string
	probes   []string
}

func newFetchStub(t *testing.T) *fetchStub {
	t.Helper()
	stub := &fetchStub{}
	stub.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.mu.Lock()
		stub.probes = append(stub.probes, r.URL.Path)
		stub.mu.Unlock()

		switch r.URL.Path {
		case "/api.php/provide/vod/":
			stub.mu.Lock()
			stub.searches = append(stub.searches, r.URL.Query().Get("wd"))
			stub.mu.Unlock()
			base := "http://" + r.Host
			fmt.Fprintf(w, `{"code":1,"msg":"ok","list":[{
				"vod_id":39567,
				"vod_name":"爱的迫降",
				"vod_year":"2019",
				"vod_area":"韩国",
				"vod_class":"韩剧",
				"vod_play_from":"lineweb$$$linehls",
				"vod_play_url":"第01集$%s/e1.m3u8#第02集$%s/e2.m3u8$$$第01集$%s/e1.m3u8#第02集$%s/e2.m3u8"
			}]}`, base, base, base, base)
		case "/e1.m3u8", "/e2.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:2.0,\nseg.ts\n#EXT-X-ENDLIST\n")
		case "/seg.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write([]byte{0x47, 0x00, 0x11, 0x22})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(stub.srv.Close)
	return stub
}

// writeSources writes a sources.yaml pointing at the stub and returns its path.
func writeSources(t *testing.T, api, mediaRoot string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sources.yaml")
	body := fmt.Sprintf(`cms:
  - key: stub
    name: 测试站
    api: %s
    referer: %s
    alive: true
  - key: disabled
    name: 停用站
    api: https://disabled.example.test/api.php/provide/vod/
    referer: https://www.example.test/
    alive: false
fntv:
  media_root: %s
`, api, fetchTestReferer, mediaRoot)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write sources: %v", err)
	}
	return path
}

// TestParseEpisodeNumbers pins the range syntax used by --episodes.
func TestParseEpisodeNumbers(t *testing.T) {
	cases := []struct {
		spec string
		max  int
		want []int
	}{
		{"", 4, []int{1, 2, 3, 4}},
		{"all", 3, []int{1, 2, 3}},
		{"2", 4, []int{2}},
		{"1-3", 4, []int{1, 2, 3}},
		{"2-", 4, []int{2, 3, 4}},
		{"-2", 4, []int{1, 2}},
		{"1,3,2", 4, []int{1, 2, 3}},
		{"3-4,1", 4, []int{1, 3, 4}},
	}
	for _, tc := range cases {
		got, err := parseEpisodeNumbers(tc.spec, tc.max)
		if err != nil {
			t.Errorf("parseEpisodeNumbers(%q, %d): %v", tc.spec, tc.max, err)
			continue
		}
		if fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("parseEpisodeNumbers(%q, %d) = %v, want %v", tc.spec, tc.max, got, tc.want)
		}
	}

	bad := []struct {
		spec string
		max  int
	}{
		{"0", 4}, {"5", 4}, {"1-5", 4}, {"3-2", 4}, {"x", 4}, {"", 0},
	}
	for _, tc := range bad {
		if got, err := parseEpisodeNumbers(tc.spec, tc.max); err == nil {
			t.Errorf("parseEpisodeNumbers(%q, %d) = %v, want an error", tc.spec, tc.max, got)
		}
	}
}

// TestResolveSourcesPath covers the --sources > --config > default precedence.
func TestResolveSourcesPath(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "custom.yaml")

	if got, want := resolveSourcesPath(&globalOptions{config: dir}, ""), filepath.Join(dir, "sources.yaml"); got != want {
		t.Errorf("--config dir -> %q, want %q", got, want)
	}
	if got, want := resolveSourcesPath(&globalOptions{config: file}, ""), file; got != want {
		t.Errorf("--config file -> %q, want %q", got, want)
	}
	if got, want := resolveSourcesPath(&globalOptions{config: dir}, "/explicit/sources.yaml"), "/explicit/sources.yaml"; got != want {
		t.Errorf("--sources -> %q, want %q", got, want)
	}
	if got, want := resolveSourcesPath(&globalOptions{}, ""), defaultDataDir+"/sources.yaml"; got != want {
		t.Errorf("default -> %q, want %q", got, want)
	}
}

// TestLoadPlaySitesFiltersDisabled makes sure serve exposes only alive sites.
func TestLoadPlaySitesFiltersDisabled(t *testing.T) {
	stub := newFetchStub(t)
	path := writeSources(t, stub.srv.URL+"/api.php/provide/vod/", "")
	sites, err := loadPlaySites(&globalOptions{}, &serveOptions{sources: path})
	if err != nil {
		t.Fatalf("loadPlaySites: %v", err)
	}
	if len(sites) != 1 {
		t.Fatalf("sites = %v, want only the alive site", sites)
	}
	cfg, ok := sites["stub"]
	if !ok || cfg.API != stub.srv.URL+"/api.php/provide/vod/" || cfg.Referer != fetchTestReferer {
		t.Errorf("stub config = %+v, ok=%v", cfg, ok)
	}
}

// TestLoadPlaySitesMissingConfig fails fast instead of serving a site table
// that silently 404s every playback request.
func TestLoadPlaySitesMissingConfig(t *testing.T) {
	_, err := loadPlaySites(&globalOptions{}, &serveOptions{sources: filepath.Join(t.TempDir(), "nope.yaml")})
	if err == nil {
		t.Fatal("loadPlaySites accepted a missing sources file")
	}
	if !strings.Contains(err.Error(), "use --sources or --config") {
		t.Errorf("error = %q, want an actionable hint", err)
	}
}

// TestIsUnder protects the CIFS path check from prefix bugs such as /mnt/fnos2
// being mistaken for /mnt/fnos.
func TestIsUnder(t *testing.T) {
	cases := []struct {
		path, root string
		want       bool
	}{
		{"/mnt/fnos", "/mnt/fnos", true},
		{"/mnt/fnos/tv/x.strm", "/mnt/fnos", true},
		{"/mnt/fnos2/tv", "/mnt/fnos", false},
		{"/srv/reelkeeper/media", "/mnt/fnos", false},
	}
	for _, tc := range cases {
		if got := isUnder(tc.path, tc.root); got != tc.want {
			t.Errorf("isUnder(%q, %q) = %v, want %v", tc.path, tc.root, got, tc.want)
		}
	}
}

// TestUnescapeMountField covers the \040 escapes used by /proc/mounts.
func TestUnescapeMountField(t *testing.T) {
	if got := unescapeMountField(`/mnt/my\040share`); got != "/mnt/my share" {
		t.Errorf("unescapeMountField = %q, want /mnt/my share", got)
	}
	if got := unescapeMountField("/mnt/plain"); got != "/mnt/plain" {
		t.Errorf("unescapeMountField = %q", got)
	}
}

// TestFindCMSSiteListsAlternatives keeps the error actionable.
func TestFindCMSSiteListsAlternatives(t *testing.T) {
	sites := []config.CMSSource{{Key: "a"}, {Key: "b"}}
	if _, err := findCMSSite(sites, "c"); err == nil || !strings.Contains(err.Error(), "a, b") {
		t.Errorf("error = %v, want available keys", err)
	}
}
