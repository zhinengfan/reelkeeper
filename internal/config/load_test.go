package config

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// writeConfig writes one temporary YAML file and returns its path.
func writeConfig(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

// TestLoadSourcesExample: the shipped example parses and
// yields the expected site table.
func TestLoadSourcesExample(t *testing.T) {
	path := filepath.Join("..", "..", "configs", "sources.example.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Check commented-out mirror and search examples as well.
	hosts := regexp.MustCompile("(?i)https?://([^/:[:space:]]+)")
	for _, match := range hosts.FindAllStringSubmatch(string(raw), -1) {
		host := match[1]
		if !strings.HasSuffix(host, ".example") && !(strings.HasPrefix(host, "<") && strings.HasSuffix(host, ">")) {
			t.Error("use .example domains or <host> placeholders in the source template")
		}
	}
	doc, err := LoadSources(path)
	if err != nil {
		t.Fatalf("LoadSources(%s): %v", path, err)
	}
	if len(doc.CMS) != 2 {
		t.Fatalf("cms sites = %d, want 2", len(doc.CMS))
	}
	first := doc.CMS[0]
	if first.Key != "demoalpha" || first.Name != "示例甲" ||
		first.API != "https://alpha.example/api.php/provide/vod/" ||
		first.Referer != "https://www.alpha.example/" {
		t.Errorf("cms[0] = %+v, want the demoalpha entry", first)
	}
	if doc.CMS[1].Key != "demobeta" {
		t.Errorf("cms[1].key = %q, want demobeta", doc.CMS[1].Key)
	}
	for _, site := range doc.CMS {
		if site.Alive {
			t.Errorf("example CMS %q must be disabled", site.Key)
		}
	}
	if len(doc.Pan) != 0 {
		t.Error("example must not enable pan search")
	}
	if len(doc.BT)+len(doc.Indexers)+len(doc.Downloaders)+len(doc.Drives) != 0 || doc.HasLegacyPanTransfer() || doc.BuiltinSearch || doc.Automation.Enabled {
		t.Error("example must leave search, downloads and automatic saving opt-in")
	}
	optional := regexp.MustCompile(`(?m)^# drives:\n(?:# [^\n]*\n)+`).FindString(string(raw))
	sample, err := ParseSources([]byte(regexp.MustCompile(`(?m)^# `).ReplaceAllString(optional, "")))
	if err != nil {
		t.Fatal(err)
	}
	if err := sample.Services.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(sample.Drives) != 1 || len(sample.Indexers) != 1 || len(sample.Downloaders) != 1 || sample.DefaultDownloaderID != sample.Downloaders[0].ID {
		t.Fatal("incomplete optional service example")
	}
	// The shipped example is copied verbatim by new users, so its media root must
	// be an absolute placeholder — never the reference deployment's NAS path
	// No private deployment data belongs in the examples.
	if !filepath.IsAbs(doc.FNTv.MediaRoot) {
		t.Errorf("fntv.media_root = %q, want an absolute placeholder path", doc.FNTv.MediaRoot)
	}
	if doc.FNTv.MediaRoot == "/srv/reelkeeper/media" {
		t.Errorf("fntv.media_root still points at the reference deployment's media root")
	}
}

// TestLoadSourcesValidation: missing required fields,
// duplicate keys, and broken URLs all fail loudly.
func TestLoadSourcesValidation(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantMsg string
	}{
		{
			name: "missing key",
			yaml: `cms:
  - name: 示例甲
    api: https://alpha.example/api.php/provide/vod/
`,
			wantMsg: "key is required",
		},
		{
			name: "missing name",
			yaml: `cms:
  - key: demoalpha
    api: https://alpha.example/api.php/provide/vod/
`,
			wantMsg: "name is required",
		},
		{
			name: "missing api",
			yaml: `cms:
  - key: demoalpha
    name: 示例甲
`,
			wantMsg: "api",
		},
		{
			name: "duplicate key",
			yaml: `cms:
  - key: demoalpha
    name: 示例甲
    api: https://alpha.example/api.php/provide/vod/
  - key: demoalpha
    name: 示例甲镜像
    api: https://mirror.example.test/api.php/provide/vod/
`,
			wantMsg: "duplicate key",
		},
		{
			name: "non-http api",
			yaml: `cms:
  - key: demoalpha
    name: 示例甲
    api: ftp://alpha.example/api.php/provide/vod/
`,
			wantMsg: "scheme must be http or https",
		},
		{
			name: "relative api",
			yaml: `cms:
  - key: demoalpha
    name: 示例甲
    api: /api.php/provide/vod/
`,
			wantMsg: "scheme must be http or https",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, "sources.yaml", tc.yaml)
			_, err := LoadSources(path)
			if err == nil {
				t.Fatalf("LoadSources accepted invalid config:\n%s", tc.yaml)
			}
			if !strings.Contains(err.Error(), tc.wantMsg) {
				t.Errorf("error = %q, want it to mention %q", err, tc.wantMsg)
			}
		})
	}
}

// TestLoadSourcesMissingFile pins that a missing file is ErrNotFound, never a
// silent empty site table.
func TestLoadSourcesMissingFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope.yaml")
	_, err := LoadSources(missing)
	if err == nil {
		t.Fatal("LoadSources(missing) returned nil error")
	}
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("error = %v, want errors.Is ErrNotFound", err)
	}
	if !strings.Contains(err.Error(), missing) {
		t.Errorf("error = %q, want it to name the path", err)
	}
}

// TestLoadSourcesExpandsEnv: ${VAR} becomes os.Getenv.
func TestLoadSourcesExpandsEnv(t *testing.T) {
	t.Setenv("RK_TEST_CMS_TOKEN", "s3cr3t-token")
	t.Setenv("RK_TEST_CMS_API", "https://env.example.test/api.php/provide/vod/")

	path := writeConfig(t, "sources.yaml", `cms:
  - key: envsite
    name: 环境变量站
    api: ${RK_TEST_CMS_API}
    referer: https://env.example.test/
fntv:
  base: http://192.0.2.12:8005
  token: ${RK_TEST_CMS_TOKEN}
  media_root: /srv/reelkeeper/media
`)
	doc, err := LoadSources(path)
	if err != nil {
		t.Fatalf("LoadSources: %v", err)
	}
	if got := doc.CMS[0].API; got != "https://env.example.test/api.php/provide/vod/" {
		t.Errorf("api = %q, want the expanded env value", got)
	}

	// An unset variable expands to empty rather than leaving a literal ${...}.
	emptyPath := writeConfig(t, "empty.yaml", `fntv:
  token: ${RK_TEST_DEFINITELY_UNSET_VAR}
`)
	_, err = LoadSources(emptyPath)
	if err != nil {
		t.Fatalf("LoadSources(empty env): %v", err)
	}
}

// TestLoadOtherDocuments keeps the three non-source loaders honest against the
// shipped examples.
func TestLoadOtherDocuments(t *testing.T) {
	root := filepath.Join("..", "..", "configs")

	rules, err := LoadRules(filepath.Join(root, "rules.example.yaml"))
	if err != nil {
		t.Fatalf("LoadRules: %v", err)
	}
	if rules.Match.AutoAcceptScore != 0.85 {
		t.Errorf("auto_accept_score = %v, want 0.85", rules.Match.AutoAcceptScore)
	}
	if len(rules.Routing) != 3 {
		t.Errorf("routing rules = %d, want 3", len(rules.Routing))
	}
	if rules.Routing[2].When.Favorited == nil || !*rules.Routing[2].When.Favorited {
		t.Errorf("favorited pointer = %v, want true", rules.Routing[2].When.Favorited)
	}

	corrections, err := LoadCorrections(filepath.Join(root, "corrections.example.yaml"))
	if err != nil {
		t.Fatalf("LoadCorrections: %v", err)
	}
	if len(corrections.Corrections) != 3 {
		t.Errorf("corrections = %d, want 3", len(corrections.Corrections))
	}
	if corrections.Corrections[0].TMDBID != 65432 {
		t.Errorf("first tmdb_id = %d, want 65432", corrections.Corrections[0].TMDBID)
	}

	hooks, err := LoadHooks(filepath.Join(root, "hooks.example.yaml"))
	if err != nil {
		t.Fatalf("LoadHooks: %v", err)
	}
	// The shipped example must not deliver anything: it is copied verbatim by
	// new users, and an unreachable host costs 4 retries per event plus a
	// webhook.failed row.
	if n := len(hooks.Subscriptions.OnAvailable) + len(hooks.Subscriptions.OnWatching); n != 0 {
		t.Errorf("hooks.example.yaml ships %d enabled subscription(s), want 0", n)
	}
}

// TestLoadRejectsBadYAML makes a malformed document an explicit error rather
// than a zero-value config.
func TestLoadRejectsBadYAML(t *testing.T) {
	path := writeConfig(t, "bad.yaml", "cms: [unclosed\n")
	if _, err := LoadSources(path); err == nil {
		t.Fatal("LoadSources accepted malformed YAML")
	}
	if _, err := LoadRules(path); err == nil {
		t.Fatal("LoadRules accepted malformed YAML")
	}
}

// TestLoadSourcesFNTvSection: the current `fntv:` key loads
// without any deprecation notice.
func TestLoadSourcesFNTvSection(t *testing.T) {
	path := writeConfig(t, "sources.yaml", `fntv:
  base: http://legacy-host-4.example:8005
  media_root: /tmp/media
`)
	doc, err := LoadSources(path)
	if err != nil {
		t.Fatalf("LoadSources: %v", err)
	}
	if doc.FNTv.Base != "http://legacy-host-4.example:8005" || doc.FNTv.MediaRoot != "/tmp/media" {
		t.Errorf("fntv = %+v, want the document's values", doc.FNTv)
	}
}

func TestLoadSourcesRejectsInvalidCMSURLs(t *testing.T) {
	for _, fields := range []string{
		"api: https://:8443/api",
		"api: https://station.example.test/api\n    referer: /index",
	} {
		path := writeConfig(t, "sources.yaml", "cms:\n  - key: site\n    name: Station\n    "+fields+"\n")
		if _, err := LoadSources(path); err == nil {
			t.Errorf("accepted %s", fields)
		}
	}
}
