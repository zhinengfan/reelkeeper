//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/panel"
	"github.com/zhinengfan/reelkeeper/internal/setup"
)

func mockDriveSetup(t *testing.T, provider string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	key := "RK_" + strings.ToUpper(provider)
	t.Setenv(key+"_SKILL_DIR", dir)
	t.Setenv("RK_DRIVE_PRIVATE_ARGS", "1")
	if provider == "baidu" {
		t.Setenv(key+"_EXECUTABLE", filepath.Join(dir, "bdpan"))
		write("VERSION", "v1.7.8")
		write("bdpan", `#!/bin/sh
case "$1" in
--version) echo 3.9.0 ;;
login) echo 'login --auth-flow --auth-confirmed' ;;
whoami) echo '{"authenticated":true,"has_valid_token":true,"owner_uid":72}' ;;
*) exit 2 ;;
esac
`)
		write("scripts/login.sh", `#!/bin/sh
echo login >> "$HOME/actions"
if [ "$1" = "--confirmed" ]; then
  echo '{"code":1,"data":{"status":"authorization_required","auth_url":"https://login.baidu.com/allow?code=private-test-only"}}'
else
  echo '{"code":1,"data":{"status":"confirmation_required"}}'
fi
exit 1
`)
	} else {
		t.Setenv(key+"_EXECUTABLE", filepath.Join(dir, "node"))
		write("SKILL.md", "---\nversion: 1.0.26\n---\n")
		write("scripts/quark-drive.cjs", "")
		write("node", `#!/bin/sh
if [ "$1" = "--version" ]; then echo v22.0.0; exit; fi
shift
case "$1" in
login)
  if [ "$2" = "--help" ]; then echo 'login --token'; exit; fi
  [ "$2" = "--token" ] && [ "$3" = "synthetic-input-only" ] || exit 2
  echo login >> "$HOME/actions"
  echo '{"code":0,"type":"result","action":"login","data":{}}' ;;
get-user-info) echo '{"code":0,"type":"result","action":"get-user-info","data":{"user_id":"17"}}' ;;
*) exit 2 ;;
esac
`)
	}
}

func pollDriveSetup(t *testing.T, a *setupApplication, ctx context.Context, input setup.DriveAuthorization) driveAuthView {
	t.Helper()
	input.Operation = "status"
	input.Code = ""
	poll := changeSetup(t, a, "poll", setup.Draft{DriveAuth: &input})
	for until := time.Now().Add(6 * time.Second); time.Now().Before(until); {
		result, err := a.AdminTest(ctx, poll)
		if err != nil {
			t.Fatal(err)
		}
		view := result.(setupReport).DriveAuth
		if view.State != "pending" {
			return *view
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("authorization did not finish")
	return driveAuthView{}
}

func TestDriveLoginIsScopedAndIdempotent(t *testing.T) {
	for _, provider := range []string{"baidu", "quark"} {
		t.Run(provider, func(t *testing.T) {
			mockDriveSetup(t, provider)
			a := fixtureSetup(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			input := setup.DriveAuthorization{ID: "account1", Provider: provider, Operation: "login"}
			if provider == "quark" {
				input.Operation = "code"
				input.Code = "synthetic-input-only"
				input.Destination = "0"
			}
			run := func(id string) driveAuthView {
				change := changeSetup(t, a, id, setup.Draft{DriveAuth: &input})
				if _, err := a.AdminPreview(ctx, change); !errors.Is(err, panel.ErrInvalid) {
					t.Fatal("authorized on preview", err)
				}
				for n := 0; n < 2; n++ {
					result, err := a.AdminApply(ctx, change)
					if err != nil || result.(setupReport).DriveAuth.State != "pending" {
						t.Fatal("login", err)
					}
				}
				return pollDriveSetup(t, a, ctx, input)
			}
			view := run("start-login")
			expected := 1
			if provider == "baidu" {
				if view.State != "confirmation_required" {
					t.Fatal(view.State)
				}
				input.Operation = "confirm"
				other, closeOther := context.WithCancel(context.Background())
				defer closeOther()
				if _, err := a.AdminApply(other, changeSetup(t, a, "other", setup.Draft{DriveAuth: &input})); !errors.Is(err, panel.ErrDenied) {
					t.Fatal("cross-session confirmation", err)
				}
				view = run("confirm-login")
				if view.State != "authorization_required" || !strings.Contains(view.AuthorizationURL, "private-test-only") {
					t.Fatal(view.State)
				}
				expected = 2
				input.Operation = "probe"
				res, err := a.AdminTest(ctx, changeSetup(t, a, "check", setup.Draft{DriveAuth: &input}))
				if err != nil {
					t.Fatal(err)
				}
				view = *res.(setupReport).DriveAuth
			}
			if view.State != "authenticated" || len(view.Account) != 64 {
				t.Fatal(view.State, view.Reason)
			}
			root, err := (config.Credentials{DataDir: a.dir}).DriveHome(provider, input.ID, false)
			if err != nil {
				t.Fatal(err)
			}
			actions, err := os.ReadFile(filepath.Join(root, "actions"))
			if err != nil || strings.Count(string(actions), "login") != expected {
				t.Fatal("duplicate or missing login", err)
			}
			save := setup.Draft{Drives: []setup.Drive{{ID: input.ID, Provider: provider, Account: view.Account, Official: true, Destination: input.Destination}}}
			change := changeSetup(t, a, "save", save)
			result, err := a.AdminApply(ctx, change)
			if err != nil || !result.(setupReport).Applied {
				t.Fatal(result, err)
			}
			if err := filepath.WalkDir(a.dir, func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				raw, err := os.ReadFile(path)
				if strings.Contains(string(raw), "private-test-only") || strings.Contains(string(raw), "synthetic-input-only") {
					t.Fatal("authorization link or code persisted")
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			cancel()
			if _, err := a.AdminTest(ctx, changeSetup(t, a, "expired", setup.Draft{DriveAuth: &input})); !errors.Is(err, panel.ErrDenied) {
				t.Fatal("closed session accepted", err)
			}
		})
	}
}

func TestDriveSearchOnlyReturnsAcceptedShares(t *testing.T) {
	env := newPanEpisodeEnv(t, panFixtureBody)
	doc, err := config.LoadSources(env.sources)
	if err != nil {
		t.Fatal(err)
	}
	search := driveSearch(env.dir, env.sources, doc, time.Second, nil)
	page, err := search(context.Background(), "黑暗荣耀", "")
	if err != nil || page.Partial || len(page.Shares) != 3 || page.Shares[0].Provider != "quark" {
		t.Fatal(len(page.Shares), page.Partial, err)
	}
	page, err = search(context.Background(), "其他无关项目", "")
	if err != nil || page.Partial || len(page.Shares) != 0 {
		t.Fatal("wrong title", len(page.Shares), page.Partial, err)
	}
	for _, bad := range []string{"https://baidu.com.evil.invalid", "http://login.baidu.com", "https://login.example", "javascript:alert(1)", "https://me@login.baidu.com"} {
		if providerURL("baidu", bad) != "" {
			t.Fatal("unsafe login link")
		}
	}
}
