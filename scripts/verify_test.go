package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifyScript(t *testing.T) {
	requireTools(t, "bash", "python3", "make")
	t.Setenv("FNTV_BASE", "http://127.0.0.1:1")
	t.Setenv("FLYNIU_BASE", "http://127.0.0.1:2")
	bin := t.TempDir()
	const fakeFmt = `#!/bin/sh
case "$CASE" in
  fmt) echo 'internal/store/schema.go' ;;
  fmt_error) echo 'cannot parse file' >&2; exit 2 ;;
esac`
	if err := os.WriteFile(filepath.Join(bin, "gofmt"), []byte(fakeFmt), 0755); err != nil {
		t.Fatal(err)
	}
	const fakeGo = `export PATH="${BASH_ENV%/*}:$PATH"
go() {
case "$*" in
  env*|mod\ verify|build*|vet*) return 0 ;;
  test*playhook*) if [ "$CASE" = playhook ]; then echo 'FAIL playhook simulated' >&2; return 1; fi ;;
  test*900s*) if [ "$CASE" = fulltest ]; then echo 'FAIL fulltest simulated' >&2; return 1; fi ;;
  test*) return 0 ;;
  *discover\ pull*)
    if [ "$CASE" = source ] && [[ "$*" == *"--source douban"* ]]; then return 1; fi
    echo '{"pulled": 1}' ;;
  *status*--json*)
    [ -z "${FNTV_BASE:-}${FLYNIU_BASE:-}" ] || return 1
    if [ "$CASE" = status_json ]; then echo '{}'; return 0; fi
    echo '{"titles":{"total":1,"by_state":{}}}'
    if [ "$CASE" = status_exit ]; then return 1; fi ;;
  *) return 2 ;;
esac
}
`
	env := filepath.Join(bin, "env.sh")
	t.Setenv("BASH_ENV", env)
	if err := os.WriteFile(env, []byte(fakeGo), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		exit int
		want string
	}{
		{"success", 0, "通过 3 / 失败 0"},
		{"configured_rss", 0, "通过 4 / 失败 0"},
		{"status_exit", 1, "通过 2 / 失败 1"},
		{"status_json", 1, "通过 2 / 失败 1"},
		{"fmt", 1, "internal/store/schema.go"},
		{"fulltest", 1, "FAIL fulltest simulated"},
		{"playhook", 1, "FAIL playhook simulated"},
		{"fmt_error", 1, "cannot parse file"},
		{"source", 1, "豆瓣 失败"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CASE", tc.name)
			t.Setenv("MIKAN_BASE", "")
			if tc.name == "configured_rss" {
				t.Setenv("MIKAN_BASE", "https://feed.example")
			}
			cmd := exec.Command("bash", "verify.sh")
			out, err := cmd.CombinedOutput()
			if cmd.ProcessState == nil {
				t.Fatal(err)
			}
			if rc := cmd.ProcessState.ExitCode(); rc != tc.exit || !strings.Contains(string(out), tc.want) {
				t.Fatalf("exit %d, want %d and %q in output:\n%s", rc, tc.exit, tc.want, out)
			}
		})
	}
}

func TestScriptsRequireTempDir(t *testing.T) {
	requireTools(t, "bash")
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("HOME", t.TempDir())
	for name, script := range map[string]string{
		"mktemp": "echo \"$SCRATCH\"; exit 1",
		"go":     "echo go >> \"$CALLS\"; exit 1",
		"curl":   "echo curl >> \"$CALLS\"; exit 1",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script+"\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, script := range []string{"verify.sh", "smoke.sh"} {
		t.Run(script, func(t *testing.T) {
			t.Setenv("SCRATCH", t.TempDir())
			t.Setenv("CALLS", filepath.Join(t.TempDir(), "calls"))
			cmd := exec.Command("bash", script)
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Errorf("exit 0 after mktemp failed:\n%s", out)
			}
			if _, err := os.Stat(os.Getenv("CALLS")); !os.IsNotExist(err) {
				t.Errorf("%s continued after mktemp failed", script)
			}
		})
	}
}
