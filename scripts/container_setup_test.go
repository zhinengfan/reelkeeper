package scripts

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

type composeService struct {
	Environment map[string]string
	Ports       []string
	Volumes     []struct {
		Source, Target string
		Bind           struct {
			Create bool `yaml:"create_host_path"`
		}
	}
	Command []string
}

func installation(t *testing.T) composeService {
	t.Helper()
	raw, err := os.ReadFile("../docker-compose.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var template struct{ Services map[string]composeService }
	if err = yaml.Unmarshal(raw, &template); err != nil {
		t.Fatal(err)
	}
	s := template.Services["reelkeeper"]
	if len(s.Volumes) != 1 || s.Volumes[0].Source != "./data" || s.Volumes[0].Target != "/data" || s.Volumes[0].Bind.Create {
		t.Fatal("preserve a single existing volume for credentials, staging and media")
	}
	env := s.Environment
	if env["RK_CONFIG"] != "/data/config" || env["RK_PANEL_ADDR"] != "0.0.0.0:7571" || env["RK_PANEL_HOST_GATEWAY"] != "docker" || env["RK_PANEL_ORIGIN"] != "http://127.0.0.1:7571" || strings.Join(s.Ports, ",") != "7570:7570,127.0.0.1:7571:7571" {
		t.Fatal("invalid loopback mapping, configuration directory or panel origin")
	}
	if len(s.Command) > 0 {
		t.Fatal("use image defaults so the saved schedule controls execution")
	}
	return s
}

func TestInstallationDefaults(t *testing.T) {
	installation(t)
}

// The image check runs only on disposable Linux builders with a local image.
// Never forward provider credentials or emit the one-time code.
func TestContainerSetup(t *testing.T) {
	image := os.Getenv("RK_TEST_SETUP_IMAGE")
	if image == "" {
		t.Skip("set RK_TEST_SETUP_IMAGE to the locally built image")
	}
	service := installation(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	docker := func(args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, "docker", args...)
		data, err := cmd.Output()
		if err != nil {
			t.Fatalf("docker %s failed (exit %d)", args[0], cmd.ProcessState.ExitCode())
		}
		return bytes.TrimSpace(data)
	}
	docker("compose", "--env-file", "/dev/null", "-f", "../docker-compose.example.yaml", "config", "--quiet")
	addr, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	host := addr.Addr().String()
	addr.Close()
	panelURL := &url.URL{Scheme: "http", Host: host}
	origin := panelURL.String()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "media"), 0700); err != nil {
		t.Fatal("could not create the temporary media directory")
	}
	uid := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	env := service.Environment
	start := func(command ...string) string {
		t.Helper()
		args := []string{"run", "-d", "--pull=never", "--read-only", "--tmpfs", "/tmp", "--user", uid,
			"-v", dir + ":/data", "-p", host + ":7571",
			"-e", "RK_CONFIG=" + env["RK_CONFIG"], "-e", "RK_PANEL_ADDR=" + env["RK_PANEL_ADDR"],
			"-e", "RK_PANEL_HOST_GATEWAY=" + env["RK_PANEL_HOST_GATEWAY"], "-e", "RK_PANEL_ORIGIN=" + origin, image}
		id := string(docker(append(args, command...)...))
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if exec.CommandContext(cleanup, "docker", "rm", "-f", id).Run() != nil {
				t.Error("could not remove the setup test container")
			}
		})
		return id
	}
	id := start()
	ready := func() {
		t.Helper()
		for i := 0; i < 30 && ctx.Err() == nil; i++ {
			if exec.CommandContext(ctx, "docker", "exec", id, "wget", "-qO-", "http://127.0.0.1:7570/health").Run() == nil {
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
		t.Fatal("playback health unavailable")
	}
	ready()
	jar, _ := cookiejar.New(nil)
	web := &http.Client{
		Timeout: 3 * time.Second, Jar: jar, Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	closed := func() {
		t.Helper()
		if resp, err := web.Get(origin); err == nil {
			resp.Body.Close()
			t.Fatal("setup returned HTTP outside a pairing window")
		} else if os.IsTimeout(err) {
			t.Fatal("setup listener timed out instead of closing")
		}
	}
	closed()
	const sample = "fixture-private-install"
	private := []string{sample, dir, `"draft":`}
	checkPrivate := func(source string, data []byte) {
		t.Helper()
		for _, value := range private {
			if bytes.Contains(data, []byte(value)) {
				t.Fatalf("%s exposed private setup data", source)
			}
		}
	}
	open := func() string {
		t.Helper()
		out := string(docker("exec", "-t", id, "rk", "panel", "open"))
		_, line, ok := strings.Cut(out, "One-time code  ")
		code, _, _ := strings.Cut(line, "\n")
		code = strings.TrimSpace(code)
		if !ok || code == "" || !strings.Contains(out, origin) {
			t.Fatal("interactive terminal did not receive setup instructions")
		}
		private = append(private, code)
		return code
	}
	var csrf string
	request := func(path string, v any, want int, result any) []*http.Cookie {
		t.Helper()
		method := http.MethodGet
		var body bytes.Buffer
		if v != nil {
			method = http.MethodPost
			if err := json.NewEncoder(&body).Encode(v); err != nil {
				t.Fatal(err)
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, origin+"/api/"+path, &body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf)
		resp, err := web.Do(req)
		if err != nil {
			t.Fatalf("setup %s request failed", path)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("setup %s returned %d, want %d", path, resp.StatusCode, want)
		}
		data, err := io.ReadAll(resp.Body)
		if err != nil || result != nil && json.Unmarshal(data, result) != nil {
			t.Fatalf("setup %s did not return valid JSON", path)
		}
		return resp.Cookies()
	}
	pair := func(code string) []*http.Cookie {
		t.Helper()
		var session struct{ CSRF string }
		cookies := request("pair", map[string]string{"code": code}, http.StatusOK, &session)
		if session.CSRF == "" || len(cookies) == 0 || cookies[0].Value == "" {
			t.Fatal("pairing did not issue a session")
		}
		csrf = session.CSRF
		private = append(private, csrf, cookies[0].Value)
		return cookies
	}
	oldSession := pair(open())
	var initial struct{ Revision string }
	request("status", nil, http.StatusOK, &initial)
	if initial.Revision == "" {
		t.Fatal("could not read initial setup revision")
	}
	change := map[string]any{
		"request_id":    "setup-local",
		"base_revision": initial.Revision,
		"draft": map[string]any{
			"media_root": "/data/media", "serve_url": "http://player.invalid:7570",
			"schedule": map[string]bool{"enabled": true},
		},
	}
	var preview, saved struct {
		Revision string
		Applied  bool
		Changes  []string
	}
	request("preview", change, http.StatusOK, &preview)
	if preview.Applied || len(preview.Changes) == 0 {
		t.Fatal("setup preview did not list pending changes")
	}
	request("apply", change, http.StatusOK, &saved)
	if !saved.Applied || saved.Revision == "" || saved.Revision == initial.Revision {
		t.Fatal("failed to save initial configuration")
	}
	request("close", struct{}{}, http.StatusOK, nil)
	closed()
	ready()
	unused := open()
	jar.SetCookies(panelURL, oldSession)
	request("status", nil, http.StatusUnauthorized, nil)
	fresh := open()
	request("pair", map[string]string{"code": unused}, http.StatusUnauthorized, nil)
	pair(fresh)
	var reopened struct{ Revision string }
	request("status", nil, http.StatusOK, &reopened)
	if reopened.Revision != saved.Revision {
		t.Fatal("reopened setup lost the saved revision")
	}
	request("close", struct{}{}, http.StatusOK, nil)
	closed()
	configDir := filepath.Join(dir, "config")
	for deadline := time.Now().Add(15 * time.Second); ; {
		snapshots, err := filepath.Glob(filepath.Join(configDir, "db-snapshots", "*.db"))
		if err == nil && len(snapshots) == 1 {
			break
		}
		if err != nil || time.Now().After(deadline) {
			t.Fatal("first verified registry snapshot did not appear")
		}
		time.Sleep(200 * time.Millisecond)
	}
	for _, name := range []string{"credentials/fixture", "service.log"} {
		path := filepath.Join(configDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal("could not create the private fixture directory")
		}
		if err := os.WriteFile(path, []byte(sample), 0600); err != nil {
			t.Fatal("could not write the private fixture")
		}
	}
	agentDir := filepath.Join(configDir, "agent")
	limited := func(mount string) []string {
		return []string{"run", "--rm", "--pull=never", "--network", "none", "--read-only", "--user", uid,
			"-v", mount + ":/limited/agent:ro"}
	}
	checkAgent := func() {
		t.Helper()
		result := docker(append(limited(agentDir), "--entrypoint", "sh", image, "-ec", `
			test "$(ls -A /limited)" = agent
			test -S /limited/agent/rk.sock
			exec rk --config /limited agent status --json
		`)...)
		checkPrivate("agent status", result)
		var status struct {
			Revision, Reason string
			Running          string `json:"running_revision"`
		}
		if json.Unmarshal(result, &status) != nil || status.Reason != "" || status.Revision != saved.Revision || status.Running != saved.Revision {
			t.Fatal("limited agent did not receive the active saved revision")
		}
	}
	rejectAgent := func(mount, want string, command ...string) {
		t.Helper()
		args := append(limited(mount), image, "--config", "/limited", "agent", "--json")
		cmd := exec.CommandContext(ctx, "docker", append(args, command...)...)
		out, err := cmd.Output()
		exit, ok := err.(*exec.ExitError)
		if !ok || exit.ExitCode() != 1 {
			t.Fatalf("agent %s expected %q with exit 1, got exit %d", command[0], want, cmd.ProcessState.ExitCode())
		}
		if len(out) != 0 || strings.TrimSpace(string(exit.Stderr)) != "error: "+want {
			t.Fatalf("agent %s expected only %q on stderr", command[0], want)
		}
	}
	checkLogs := func() {
		t.Helper()
		logs, err := exec.CommandContext(ctx, "docker", "logs", id).CombinedOutput()
		if err != nil {
			t.Fatal("could not read setup container logs")
		}
		checkPrivate("container logs", logs)
	}
	checkAgent()
	rejectAgent(agentDir, "operation not permitted", "apply", "--downloader", "unapproved",
		"--base-revision", saved.Revision, "--request-id", "switch-unapproved")
	checkAgent()
	rejectAgent(t.TempDir(), "setup service unavailable", "status")
	checkLogs()
	docker("restart", id)
	ready()
	closed()
	checkAgent()
	docker("stop", id)

	id = start("serve", "--addr", "0.0.0.0:7570", "--auto-interval=0", "--download-interval=0")
	ready()
	closed()
	pair(open())
	type stage struct {
		Seconds int64 `json:"interval_seconds"`
		Running bool
		Next    int64
		Reason  string
	}
	var status struct {
		Revision string
		Running  string `json:"running_revision"`
		Stages   struct {
			Configured           bool
			Sync, Plan, Download stage
		}
	}
	for deadline := time.Now().Add(3 * time.Second); ; {
		request("status", nil, http.StatusOK, &status)
		if status.Stages.Configured || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if status.Revision != saved.Revision || status.Running != saved.Revision || !status.Stages.Configured {
		t.Fatal("explicit interval overrides lost the saved schedule")
	}
	checkOff := func(name string, got stage, reason string) {
		t.Helper()
		if got != (stage{Reason: reason}) {
			t.Fatalf("explicit zero intervals should stop %s with reason %s and no next run", name, reason)
		}
	}
	checkOff("sync", status.Stages.Sync, "auto_interval_zero")
	checkOff("planning", status.Stages.Plan, "auto_interval_zero")
	checkOff("downloads", status.Stages.Download, "download_interval_zero")
	request("close", struct{}{}, http.StatusOK, nil)
	closed()
	checkLogs()
	t.Log("verified setup reopening, agent isolation, saved revision after restart and explicit timer overrides")
}
