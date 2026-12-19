package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// the per-round 飞牛 sync switch lives in sources.yaml under
// fntv: and defaults to ON. A document that never mentions it keeps the new
// behaviour; only an explicit false turns the timer's sync off (the old
// behaviour: nothing but `rk library sync` writes user_state).
func TestSyncUserStateSwitchDefaultsOn(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want bool
	}{
		{name: "key absent", yaml: "fntv:\n  media_root: /tmp/media\n", want: true},
		{name: "no fntv section at all", yaml: "cms: []\n", want: true},
		{name: "explicit true", yaml: "fntv:\n  sync_user_state: true\n", want: true},
		{name: "explicit false", yaml: "fntv:\n  sync_user_state: false\n", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := LoadSources(writeConfig(t, "sources.yaml", tc.yaml))
			if err != nil {
				t.Fatalf("LoadSources: %v", err)
			}
			if got := doc.SyncUserStateEnabled(); got != tc.want {
				t.Errorf("SyncUserStateEnabled() = %t, want %t", got, tc.want)
			}
		})
	}
}

// A nil *Sources (no document loaded) must not panic or silently disable the
// feature: the default is the answer.
func TestSyncUserStateSwitchOnNilDocument(t *testing.T) {
	var doc *Sources
	if !doc.SyncUserStateEnabled() {
		t.Fatal("nil *Sources: SyncUserStateEnabled() = false, want the default (true)")
	}
}

// The shipped example has to show the switch (the operator must
// be able to find the key without reading the code), and the value it ships is
// the default (on).
func TestLoadSourcesExampleDocumentsSyncUserState(t *testing.T) {
	path := filepath.Join("..", "..", "configs", "sources.example.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read example: %v", err)
	}
	if !strings.Contains(string(raw), "sync_user_state: true") {
		t.Fatalf("%s does not document fntv.sync_user_state: true", path)
	}
	doc, err := LoadSources(path)
	if err != nil {
		t.Fatalf("LoadSources(%s): %v", path, err)
	}
	if !doc.SyncUserStateEnabled() {
		t.Error("the shipped example disables the per-round sync; it must ship the default (on)")
	}
}
