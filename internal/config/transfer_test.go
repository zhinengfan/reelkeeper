package config

// the `transfer:` block (QAS share → mount handoff). These tests pin
// the config shape and the load-time rejection of a half-configured channel.

import (
	"strings"
	"testing"
)

const transferSourcesBase = `cms: []
pan:
  - key: quark
    provider: quark
    mount_root: /mnt/example-drive
fntv:
  media_root: /srv/reelkeeper/media
`

// TestLoadSourcesTransferBlock parses the documented shape and expands ${VAR} in
// the base URL (the token itself never comes from YAML).
func TestLoadSourcesTransferBlock(t *testing.T) {
	t.Setenv("RK_QAS_BASE", "http://192.0.2.11:5005")
	path := writeConfig(t, "sources.yaml", transferSourcesBase+`transfer:
  qas:
    base: ${RK_QAS_BASE}
    token_env: QAS_TOKEN
    save_root: /rk
    mount_subdir: rk
    task_prefix: rk
`)
	doc, err := LoadSources(path)
	if err != nil {
		t.Fatalf("LoadSources: %v", err)
	}
	qas := doc.Transfer.QAS
	if !qas.Configured() {
		t.Fatal("Configured() = false for a complete block")
	}
	if qas.Base != "http://192.0.2.11:5005" {
		t.Fatalf("base = %q, want the expanded URL", qas.Base)
	}
	if qas.TokenEnv != "QAS_TOKEN" || qas.SaveRoot != "/rk" || qas.MountSubdir != "rk" || qas.TaskPrefix != "rk" {
		t.Fatalf("transfer.qas = %+v, want the documented fields", qas)
	}
}

// TestLoadSourcesTransferBlockOptional: no transfer section is not an error, and
// the channel reports "not configured" (the handoff is simply absent).
func TestLoadSourcesTransferBlockOptional(t *testing.T) {
	path := writeConfig(t, "sources.yaml", transferSourcesBase)
	doc, err := LoadSources(path)
	if err != nil {
		t.Fatalf("LoadSources: %v", err)
	}
	if doc.Transfer.QAS.Configured() {
		t.Fatal("Configured() = true without a transfer section")
	}
}

// TestLoadSourcesRejectsHalfTransferChannel covers the combinations that would
// otherwise assemble a handoff that cannot map a task onto the mount, or leave a
// task name that is not path-safe.
func TestLoadSourcesRejectsHalfTransferChannel(t *testing.T) {
	cases := []struct {
		name string
		qas  string
		want string
	}{
		{
			name: "base without save root",
			qas:  "    base: http://legacy-host-13.example:5005\n",
			want: "save_root is empty",
		},
		{
			name: "save root without base",
			qas:  "    save_root: /rk\n",
			want: "base is empty",
		},
		{
			name: "relative save root",
			qas:  "    base: http://legacy-host-13.example:5005\n    save_root: rk\n",
			want: "must be an absolute cloud path",
		},
		{
			name: "non-http base",
			qas:  "    base: legacy-host-13.example:5005\n    save_root: /rk\n",
			want: "transfer.qas.base",
		},
		{
			name: "absolute mount subdir",
			qas:  "    base: http://legacy-host-13.example:5005\n    save_root: /rk\n    mount_subdir: /rk\n",
			want: "mount_subdir",
		},
		{
			name: "escaping mount subdir",
			qas:  "    base: http://legacy-host-13.example:5005\n    save_root: /rk\n    mount_subdir: ../elsewhere\n",
			want: "mount_subdir",
		},
		{
			name: "task prefix with a slash",
			qas:  "    base: http://legacy-host-13.example:5005\n    save_root: /rk\n    task_prefix: rk/tv\n",
			want: "task_prefix",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, "sources.yaml", transferSourcesBase+"transfer:\n  qas:\n"+tc.qas)
			_, err := LoadSources(path)
			if err == nil {
				t.Fatalf("LoadSources accepted a half transfer block (%s)", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestLoadSourcesTransferMountNameWithDots(t *testing.T) {
	path := writeConfig(t, "sources.yaml", `transfer:
  qas:
    base: https://transfer.example.test
    save_root: /TV
    mount_subdir: Media/TV..archive
`)
	if _, err := LoadSources(path); err != nil {
		t.Fatal(err)
	}
}
