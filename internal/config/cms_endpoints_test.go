package config

import (
	"strings"
	"testing"
)

// TestLoadSourcesCMSEndpoints pins the mirror syntax: the legacy api stays the
// first endpoint, endpoints[] follows in document order, and each row keeps its
// own Referer. Only the declared shared_id marks a mirror as replayable for old
// locators; the identity baseline is shared implicitly.
func TestLoadSourcesCMSEndpoints(t *testing.T) {
	path := writeConfig(t, "sources.yaml", `cms:
  - key: demomirror
    name: 示例镜像
    api: https://origin.example/api.php/provide/vod/
    referer: https://origin.example/
    alive: true
    endpoints:
      - api: https://mirror.example/api.php/provide/vod/
        referer: https://mirror.example/
        shared_id: true
      - api: https://other.example.test/api.php/provide/vod/
        referer: https://other.example.test/
  - key: mirror-only
    name: 只有镜像
    alive: true
    endpoints:
      - api: https://m1.example.test/api.php/provide/vod/
        referer: https://m1.example.test/
      - api: https://m2.example.test/api.php/provide/vod/
`)

	doc, err := LoadSources(path)
	if err != nil {
		t.Fatalf("LoadSources: %v", err)
	}
	if len(doc.CMS) != 2 {
		t.Fatalf("cms sites = %d, want 2", len(doc.CMS))
	}

	demomirror := doc.CMS[0].EndpointList()
	if len(demomirror) != 3 {
		t.Fatalf("demomirror endpoints = %d, want 3: %+v", len(demomirror), demomirror)
	}
	if demomirror[0].API != "https://origin.example/api.php/provide/vod/" || demomirror[0].Referer != "https://origin.example/" {
		t.Errorf("endpoint[0] = %+v, want the legacy api first", demomirror[0])
	}
	if !demomirror[0].SharedID {
		t.Error("the legacy api must be the shared identity baseline")
	}
	if demomirror[1].API != "https://mirror.example/api.php/provide/vod/" || demomirror[1].Referer != "https://mirror.example/" {
		t.Errorf("endpoint[1] = %+v, want the mirrorline mirror with its own referer", demomirror[1])
	}
	if !demomirror[1].SharedID {
		t.Error("endpoint[1] declared shared_id: true")
	}
	if demomirror[2].SharedID {
		t.Error("endpoint[2] did not declare shared_id, so it must not share the ID space")
	}

	// An endpoints-only site has no legacy api; its first row is the identity
	// baseline and counts as shared even without an explicit flag.
	only := doc.CMS[1].EndpointList()
	if len(only) != 2 {
		t.Fatalf("mirror-only endpoints = %d, want 2", len(only))
	}
	if !only[0].SharedID {
		t.Error("the first endpoint of an endpoints-only site is the identity baseline")
	}
	if only[1].SharedID {
		t.Error("a second endpoint must opt in to shared_id")
	}
}

// TestLoadSourcesCMSEndpointsValidation covers the mirror section's failure
// modes: they must be loud at load time, because a silently ignored mirror is a
// site that looks configured and is not.
func TestLoadSourcesCMSEndpointsValidation(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantMsg string
	}{
		{
			name: "endpoint api missing",
			yaml: `cms:
  - key: k
    name: n
    endpoints:
      - referer: https://www.example.test/
`,
			wantMsg: "is required",
		},
		{
			name: "endpoint api relative",
			yaml: `cms:
  - key: k
    name: n
    endpoints:
      - api: /api.php/provide/vod/
`,
			wantMsg: "scheme must be http or https",
		},
		{
			name: "endpoint referer not a URL",
			yaml: `cms:
  - key: k
    name: n
    endpoints:
      - api: https://mirror.example.test/api.php/provide/vod/
        referer: mirror.example.test
`,
			wantMsg: "referer",
		},
		{
			name: "duplicate endpoint api",
			yaml: `cms:
  - key: k
    name: n
    api: https://one.example.test/api.php/provide/vod/
    endpoints:
      - api: https://one.example.test/api.php/provide/vod/
`,
			wantMsg: "appears twice",
		},
		{
			name: "unknown endpoint field",
			yaml: `cms:
  - key: k
    name: n
    endpoints:
      - api: https://mirror.example.test/api.php/provide/vod/
        shared_ids: true
`,
			wantMsg: "shared_ids",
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
