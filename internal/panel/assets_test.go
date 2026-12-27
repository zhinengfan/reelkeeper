//go:build linux || darwin

package panel_test

import (
	"io/fs"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/panel"
)

func TestEmbeddedWizard(t *testing.T) {
	opts := options(t)
	opts.Assets = panel.Assets()
	win := start(t, opts).open(t)
	client := browser{origin: win.URL}
	get := func(path string) string {
		t.Helper()
		res, body := check(t, localHTTP, client.request(t, path, ""), http.StatusOK)
		if body == "" || !strings.Contains(res.Header.Get("Content-Security-Policy"), "default-src 'self'") {
			t.Fatalf("empty or unprotected resource %s", path)
		}
		return body
	}

	page := get("/")
	if !strings.Contains(page, `lang="zh-CN"`) || !strings.Contains(page, "rk panel open") {
		t.Fatal("missing Chinese pairing instructions")
	}
	if regexp.MustCompile(`(?i)<style\b|<script\b[^>]*>\s*[^<\s]|\s(?:on\w+|style)=`).MatchString(page) {
		t.Fatal("inline styles or scripts would be blocked by the panel policy")
	}

	seen := map[string]bool{"index.html": true}
	refs := regexp.MustCompile(`(?:src|href)="([^"]+)"|\bfrom "([^"]+)"`)
	var visit func(string)
	visit = func(body string) {
		for _, match := range refs.FindAllStringSubmatch(body, -1) {
			path := strings.TrimPrefix(match[1]+match[2], ".")
			if !strings.HasPrefix(path, "/") || !fs.ValidPath(path[1:]) {
				t.Fatalf("expected a local asset, got %q", path)
			}
			if seen[path[1:]] {
				continue
			}
			seen[path[1:]] = true
			content := get(path)
			if strings.HasSuffix(path, ".js") {
				visit(content)
			}
		}
	}
	visit(page)
	entries, err := fs.ReadDir(opts.Assets, ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !seen[entry.Name()] {
			t.Errorf("unreferenced file in the management panel: %s", entry.Name())
		}
	}
}
