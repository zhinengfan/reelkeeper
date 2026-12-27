//go:build linux || darwin

package panel_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/panel"
)

func socketCall(t *testing.T, dir, name, path, body string, want int) string {
	t.Helper()
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", filepath.Join(dir, name, "rk.sock"))
		},
	}}
	request := (browser{origin: "http://rk"}).request(t, path, body)
	_, data := check(t, client, request, want)
	return data
}

func TestIndependentSockets(t *testing.T) {
	opts := options(t)
	f := start(t, opts)
	ctx := context.Background()
	for _, name := range []string{"control", "agent"} {
		dir := filepath.Join(opts.DataDir, name)
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
			t.Fatal("insecure socket directory", err)
		}
		if info, err := os.Lstat(filepath.Join(dir, "rk.sock")); err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0600 {
			t.Fatal("insecure Unix socket", err)
		}
	}
	opening := f.open(t)
	for _, result := range []string{
		socketCall(t, opts.DataDir, "control", "/panel/status", "", 200),
		socketCall(t, opts.DataDir, "agent", "/agent/status", "", 200),
	} {
		if strings.Contains(result, opening.Code) || strings.Contains(result, `"code"`) {
			t.Fatal("status leaked a pairing code")
		}
	}
	for _, path := range []string{"/panel/open", "/panel/close", "/panel/status", "/api/apply", "/agent/exec"} {
		socketCall(t, opts.DataDir, "agent", path, "{}", 404)
	}
	socketCall(t, opts.DataDir, "control", "/agent/apply", "{}", 404)
	socketCall(t, opts.DataDir, "control", "/panel/open", "", 405)
	socketCall(t, opts.DataDir, "control", "/panel/open", `{"addr":"0.0.0.0:7571"}`, 400)
	socketCall(t, opts.DataDir, "agent", "/agent/apply", "", 405)
	socketCall(t, opts.DataDir, "agent", "/agent/status", "{}", 405)
	for _, draft := range []string{
		`{"default_downloader_id":"second","url":"https://other.example"}`,
		`{"default_downloader_id":"second","password_env":"UNSAFE"}`,
		`{"default_downloader_id":"second","role":"admin"}`,
		`{"default_downloader_id":"second","command":"open"}`,
		`{"default_downloader_id":"second","hook":"run"}`,
		`{"default_downloader_id":"second","path":"/elsewhere"}`,
		`{"default_downloader_id":"../elsewhere"}`,
		`{"default_downloader_id":"https://other.example"}`,
		`{}`,
	} {
		change := `{"request_id":"req","base_revision":"v1","draft":` + draft + `}`
		socketCall(t, opts.DataDir, "agent", "/agent/apply", change, 400)
	}
	unauthorized := `{"request_id":"req","base_revision":"v1","draft":{"default_downloader_id":"unauthorized"}}`
	socketCall(t, opts.DataDir, "agent", "/agent/apply", unauthorized, 403)
	change := panel.Change[panel.AgentDraft]{
		RequestID: "req", BaseRevision: "v1", Draft: &panel.AgentDraft{DefaultDownloaderID: "second"},
	}
	if preview, err := f.agent.Preview(ctx, change); err != nil || preview.DefaultDownloaderID != "second" {
		t.Fatal("agent preview unavailable", err)
	}
	if f.app.writes.Load() != 0 || f.app.selections.Load() != 0 {
		t.Fatal("an unauthorized request or preview wrote a change")
	}
	if report, err := f.agent.Apply(ctx, change); err != nil || report.Revision != "v2" || f.app.selections.Load() != 1 {
		t.Fatal("agent could not select an approved downloader", err)
	}
	pair(t, opening)
}

func TestSocketOwnershipAndRecovery(t *testing.T) {
	opts := options(t)
	dir := filepath.Join(opts.DataDir, "control")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rk.sock")
	existing, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	existing.SetUnlinkOnClose(false)
	defer existing.Close()
	app := new(application)
	if duplicate, err := panel.Start(opts, app, app); err == nil {
		duplicate.Close()
		t.Fatal("replaced a live socket")
	}
	existing.Close()
	f := start(t, opts)
	if duplicate, err := panel.Start(opts, app, app); err == nil {
		duplicate.Close()
		t.Fatal("allowed two owners")
	}
	if _, err := f.control.Status(context.Background()); err != nil {
		t.Fatal("original owner lost the socket", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.service.Close(); err != nil {
		t.Fatal(err)
	}
	if replacement, err := panel.Start(opts, app, app); err == nil {
		replacement.Close()
		t.Fatal("replaced a regular file")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "keep" {
		t.Fatal("deleted unrelated file", err)
	}
}

func TestSocketDirectoryLinks(t *testing.T) {
	app := new(application)
	for _, name := range []string{"control", "agent"} {
		opts := options(t)
		if err := os.Symlink(t.TempDir(), filepath.Join(opts.DataDir, name)); err != nil {
			t.Fatal(err)
		}
		if svc, err := panel.Start(opts, app, app); err == nil {
			svc.Close()
			t.Fatal("accepted a socket directory link")
		}
		if _, err := os.Lstat(filepath.Join(opts.DataDir, "control", "rk.sock")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("failed startup left the admin socket behind")
		}
	}
}

func TestSharedControlDirectories(t *testing.T) {
	opts := options(t)
	for _, name := range []string{".", "control", "agent"} {
		dir := filepath.Join(opts.DataDir, name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0777); err != nil {
			t.Fatal(err)
		}
	}
	start(t, opts)
	for _, name := range []string{".", "control", "agent"} {
		dir := filepath.Join(opts.DataDir, name)
		if info, err := os.Lstat(dir); err != nil || info.Mode().Perm() != 0777 {
			t.Fatal("changed shared directory", err)
		}
		if name != "." {
			if info, err := os.Lstat(filepath.Join(dir, "rk.sock")); err != nil || info.Mode().Perm() != 0600 {
				t.Fatal("sharing a directory granted socket access", err)
			}
		}
	}
}

func TestAgentGroupIsOptIn(t *testing.T) {
	opts := options(t)
	dir := filepath.Join(opts.DataDir, "agent")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0750); err != nil {
		t.Fatal(err)
	}
	f := start(t, opts)
	if info, err := os.Lstat(filepath.Join(dir, "rk.sock")); err != nil || info.Mode().Perm() != 0660 {
		t.Fatal("agent group cannot use its socket", err)
	}
	if _, err := f.agent.Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(filepath.Join(opts.DataDir, "control")); err != nil || info.Mode().Perm() != 0700 {
		t.Fatal("agent group gained administrator access", err)
	}
}

func TestPortInUse(t *testing.T) {
	opts := options(t)
	other, err := net.Listen("tcp", opts.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	opts.Addr = other.Addr().String()
	f := start(t, opts)
	ctx := context.Background()
	if _, err := f.control.Open(ctx); !errors.Is(err, panel.ErrListen) {
		t.Fatal("occupied port did not prevent opening", err)
	}
	if status, err := f.control.Status(ctx); err != nil || status.Open {
		t.Fatal("reported a failed listener as open", err)
	}
	other.Close()
	f.open(t)
	f.open(t)
	if err := f.control.Close(ctx); err != nil {
		t.Fatal(err)
	}
	released(t, "http://"+opts.Addr)
}
