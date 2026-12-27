//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/panel"
)

func panelCLI(dir string, in io.Reader, out io.Writer, args ...string) error {
	global := &globalOptions{config: dir}
	cmd := &cobra.Command{Use: "rk", SilenceErrors: true, SilenceUsage: true}
	cmd.PersistentFlags().BoolVar(&global.json, "json", false, "Print JSON")
	cmd.AddCommand(newPanelCmd(global), newAgentCmd(global))
	setCommandDefaults(cmd, new(bool))
	cmd.SetIn(in)
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs(args)
	return cmd.Execute()
}

func controlFixture(t *testing.T, name string, handle http.HandlerFunc) string {
	t.Helper()
	t.Setenv("TMPDIR", "/tmp")
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(dir, name, "rk.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handle, ReadHeaderTimeout: 2 * time.Second}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return dir
}

func TestPanelCommands(t *testing.T) {
	var calls atomic.Int32
	dir := controlFixture(t, "control", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.Method + " " + r.URL.Path {
		case "GET /panel/status":
			io.WriteString(w, `{"open":true,"url":"http://127.0.0.1:7571","paired":true,"code":"never-print"}`)
		case "POST /panel/close":
			io.WriteString(w, `{"open":false}`)
		default:
			t.Errorf("unexpected local request to %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	var out bytes.Buffer
	for _, args := range [][]string{{"panel", "open"}, {"panel", "open", "--json"}} {
		if err := panelCLI(dir, nil, &out, args...); err == nil || out.Len() != 0 || calls.Load() != 0 {
			t.Fatal("redirected output opened setup")
		}
	}
	redirect, err := os.CreateTemp(t.TempDir(), "output")
	if err != nil {
		t.Fatal(err)
	}
	defer redirect.Close()
	if err := panelCLI(dir, nil, redirect, "panel", "open"); err == nil || calls.Load() != 0 {
		t.Fatal("a regular file received the pairing code")
	}
	if err := panelCLI(dir, nil, &out, "panel", "status", "--json"); err != nil || strings.Contains(out.String(), "never-print") || !strings.Contains(out.String(), `"paired": true`) {
		t.Fatal("status output missing or unsafe", err)
	}
	out.Reset()
	if err := panelCLI(dir, nil, &out, "panel", "close"); err != nil || !strings.Contains(out.String(), "closed") || calls.Load() != 2 {
		t.Fatal("close command failed", err)
	}
}

func TestPanelOpenTerminal(t *testing.T) {
	if dir := os.Getenv("RK_TEST_PANEL_TTY_DIR"); dir != "" {
		if err := panelCLI(dir, nil, os.Stdout, "panel", "open"); err != nil {
			t.Fatal(err)
		}
		return
	}
	script, err := exec.LookPath("script")
	if err != nil {
		t.Skip("PTY test needs script")
	}
	dir := controlFixture(t, "control", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/panel/open" {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(panel.Opening{URL: "http://127.0.0.1:7571", Code: "12345678", ExpiresAt: time.Now().Add(time.Minute)})
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	args := []string{"-q", "/dev/null", os.Args[0], "-test.run=^TestPanelOpenTerminal$"}
	if runtime.GOOS == "linux" {
		args = []string{"-qec", `exec "$RK_TEST_PANEL_BINARY" -test.run=^TestPanelOpenTerminal$`, "/dev/null"}
	}
	child := exec.CommandContext(ctx, script, args...)
	child.Env = append(os.Environ(), "RK_TEST_PANEL_TTY_DIR="+dir, "RK_TEST_PANEL_BINARY="+os.Args[0])
	output, err := child.CombinedOutput()
	if err != nil || !bytes.Contains(output, []byte("Open http://127.0.0.1:7571")) || bytes.Count(output, []byte("12345678")) != 1 {
		t.Fatal("interactive open did not show exactly one code", err)
	}
}

func TestAgentCommands(t *testing.T) {
	var writes atomic.Int32
	dir := controlFixture(t, "agent", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /agent/status":
			io.WriteString(w, `{"revision":"v1","downloaders":["office"]}`)
		case "POST /agent/preview", "POST /agent/apply":
			var change panel.Change[panel.AgentDraft]
			if json.NewDecoder(r.Body).Decode(&change) != nil || change.Draft == nil {
				t.Error("missing draft")
				w.WriteHeader(400)
				return
			}
			if r.URL.Path == "/agent/apply" {
				if change.RequestID != "op-1" || change.BaseRevision != "v1" {
					t.Error("lost request identity")
				}
				writes.Add(1)
			}
			var previous *panel.PreviousDownloader
			if change.Draft.DefaultDownloaderID != "" {
				previous = &panel.PreviousDownloader{InstanceID: "home", Count: 2, JobIDs: []int64{23, 42}}
			}
			var preference *panel.PreferenceChange
			if change.Draft.Action == panel.ActionPreference {
				preference = &panel.PreferenceChange{Previous: []string{"2160p"}, Preferred: change.Draft.Preferred, NewJobsOnly: true}
			}
			json.NewEncoder(w).Encode(panel.AgentReport{
				Preference:         preference,
				PreviousDownloader: previous,
				Revision:           "v2", State: string(change.Draft.Action), JobID: change.Draft.JobID,
				Version: change.Draft.IfVersion, DefaultDownloaderID: change.Draft.DefaultDownloaderID,
			})
		default:
			t.Error("unexpected endpoint")
			http.NotFound(w, r)
		}
	})
	for _, tc := range []struct {
		args, input, want string
	}{
		{"agent status --json", "", `"office"`},
		{"agent preview --action why --tmdb 123 --season 2 --episode 3", "", "why"},
		{"agent preview --stdin --json", `{"action":"why","tmdb":123,"season":2,"episode":3}`, `"state": "why"`},
		{"agent preview --downloader office --base-revision v1 --request-id op-1", "", "Previous downloader  home (2 jobs) [23 42]"},
		{"agent apply --downloader office --base-revision v1 --request-id op-1", "", "office"},
		{"agent apply --stdin --base-revision v1 --request-id op-1", `{"action":"retry","job_id":27,"if_version":3}`, "27 (version 3)"},
		{"agent apply --action submit --tmdb 123 --season 2 --inbox-id item3 --base-revision v1 --request-id op-1", "", "submit"},
		{"agent preview --action preference --preferred 1080p --base-revision v1 --request-id op-1", "", "2160p -> 1080p (new jobs only)"},
		{"agent apply --action preference --preferred 1080p --base-revision v1 --request-id op-1", "", "preference"},
		{"agent apply --action pause --job-id 27 --if-version 4 --base-revision v1 --request-id op-1", "", "pause"},
	} {
		var out bytes.Buffer
		err := panelCLI(dir, strings.NewReader(tc.input), &out, strings.Fields(tc.args)...)
		if err != nil || !strings.Contains(out.String(), tc.want) {
			t.Errorf("%s missing expected result, error %v", tc.args, err)
		}
	}
	for _, bad := range []struct{ args, input string }{
		{"agent apply --stdin", `{"action":"why","tmdb":123,"season":1,"episode":2}`},
		{"agent preview --stdin", `{"action":"status","path":"private diagnostic"}`},
		{"agent preview --stdin", `{"action":"status"} {}`},
		{"agent preview --stdin", `{"action":"status"}` + strings.Repeat(" ", 4096)},
		{"agent preview --stdin --action why", `{"action":"status"}`},
		{"agent apply --downloader office", ""},
		{"agent apply --action retry --job-id 27 --request-id op-1 --base-revision v1", ""},
	} {
		var out bytes.Buffer
		err := panelCLI(dir, strings.NewReader(bad.input), &out, strings.Fields(bad.args)...)
		if err == nil || out.Len() != 0 || strings.Contains(err.Error(), "private diagnostic") {
			t.Errorf("invalid or private draft was accepted or echoed by %s", bad.args)
		}
	}
	if writes.Load() != 5 {
		t.Fatalf("unexpected writes %d", writes.Load())
	}
	if _, err := os.Stat(filepath.Join(dir, "registry.db")); !os.IsNotExist(err) {
		t.Fatal("agent command touched the registry")
	}
}
