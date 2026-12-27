package config

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestLegacyPanTransferIsOnlyAMigrationHint(t *testing.T) {
	const cms = "cms:\n  - key: demo\n    name: demo\n    api: https://cms.example/api\n    alive: true\n"
	for _, tc := range []struct {
		name, extra string
		retired     bool
	}{
		{"absent", "", false},
		{"manual search only", "pan:\n  - key: demo\n    base: https://search.example\n", false},
		{"old mount", "pan:\n  - key: demo\n    mount_root: /mnt/example-drive\n", true},
		{"old transfer", "transfer:\n  qas:\n    base: https://old.example\n    save_root: /rk\n    token_env: RK_OLD\n", true},
		{"missing save root", "transfer:\n  qas:\n    base: https://old.example\n", true},
		{"missing base", "transfer:\n  qas:\n    save_root: /rk\n", true},
		{"bad mapping", "transfer:\n  qas:\n    base: https://old.example\n    save_root: ../bad\n    mount_subdir: ../bad\n    task_prefix: bad/name\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := LoadSources(writeConfig(t, "sources.yaml", cms+tc.extra))
			if err != nil {
				t.Fatal(err)
			}
			if doc.HasLegacyPanTransfer() != tc.retired || len(doc.CMS) != 1 || !doc.CMS[0].Alive || len(doc.Drives) != 0 || doc.BuiltinSearch {
				t.Fatalf("legacy transfer changed the enabled sources or migration hint")
			}
			data, err := yaml.Marshal(doc)
			if err != nil || strings.Contains(string(data), "old.example") || strings.Contains(string(data), "RK_OLD") || strings.Contains(string(data), "../bad") {
				t.Fatal("retired service settings survived parsing")
			}
		})
	}
}
