//go:build linux || darwin

package drive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const mockBaidu = `
case "$action" in
whoami) reply account ;;
quota) reply quota ;;
list)
  [ "$3" = 'https://share.example/s/story?pwd=demo' ] && [ "$4" = --page ] && [ "$6" = --page-size ] && [ "$7" = 100 ] || exit 80
  if [ "$8" = --source-dir ]; then [ "$9" = /season ] || exit 81; reply nested; fi
  reply "page-$5" ;;
select)
  [ "$3" = 'https://share.example/s/story?pwd=demo' ] && [ "$4" = --fsid ] && [ "$6" = --dir ] && [ "$7" = /apps/bdpan/selected ] || exit 82
  send "$5" ;;
ls)
  if [ "$2" = /apps/bdpan ]; then reply owners; fi
  [ "$2" = /apps/bdpan/selected ] || exit 83
  if [ -e "$HOME/sent" ] || [ -e "$HOME/existing" ]; then reply destination; fi
  echo '[]' ;;
download)
  [ "$2" = '/apps/bdpan/selected/Episode 1.mkv' ] && [ "$3" = "$PWD/Episode 1.mkv" ] || exit 84
  put 101 "$3"
  printf '{"code":0,"data":{"remote":"%s","local":"%s","fsid":"101","return_url":"https://signed.example/file?sig=private-failure"}}\n' "$2" "$3" ;;
*) exit 89 ;;
esac
`

const mockBaiduLogin = `#!/bin/bash
set -eu
if [ "$#" = 0 ]; then
  echo challenge >> "$HOME/login-actions"
  if [ -e "$HOME/authorized" ]; then echo '{"code":0,"data":{"status":"authenticated"}}'; exit 0; fi
  echo '{"code":1,"data":{"status":"confirmation_required"}}'
  exit 1
fi
[ "$#" = 1 ] && [ "$1" = --confirmed ] || exit 1
echo confirmed >> "$HOME/login-actions"
echo '{"code":1,"data":{"status":"authorization_required","auth_url":"https://auth.example/allow?key=private-failure"}}'
exit 1
`

const baiduFirstPage = `{"code":0,"data":{"count":2,"has_more":true,"items":[
{"fs_id":"9007199254740993","name":"Episode 1.mkv","path":"/Episode 1.mkv","size":4,"is_dir":false,"md5":"fe01ce2a7fbac8fafaed7c982a04e229"},
{"fs_id":"22","name":"Episode 2.mkv","path":"/Episode 2.mkv","size":6,"is_dir":false,"server_mtime":1600000000}]}}`

const baiduDestination = `[
{"fs_id":101,"fsid":"101","path":"/apps/bdpan/selected/Episode 1.mkv","server_filename":"Episode 1.mkv","size":4,"isdir":false,"md5":"fe01ce2a7fbac8fafaed7c982a04e229"},
{"fs_id":103,"fsid":"103","path":"/apps/bdpan/selected/Episode 3.mkv","size":4,"isdir":false,"md5":"fe01ce2a7fbac8fafaed7c982a04e229"}]`

func (f *officialFixture) baiduDefaults() {
	f.put("version", "bdpan version 3.9.0")
	f.put("account", `{"authenticated":true,"has_valid_token":true,"owner_uid":123}`)
	f.put("quota", `{"code":0,"data":{"total_bytes":60,"used_bytes":20,"free_bytes":40}}`)
	f.put("page-1", baiduFirstPage)
	f.put("page-2", `{"count":1,"has_more":false,"items":[{"fs_id":"99","path":"/season","is_dir":true}]}`)
	f.put("nested", `{"count":1,"has_more":false,"items":[{"fs_id":"33","path":"/season/Episode 3.mkv","is_dir":false,"size":4,"md5":"fe01ce2a7fbac8fafaed7c982a04e229"}]}`)
	f.put("receipt", `{"code":0,"data":{"task_id":9007199254740995,"status":"submitted","dir":"/apps/bdpan/selected"}}`)
	f.put("destination", baiduDestination)
}

func TestBaiduLoginChecksScriptTools(t *testing.T) {
	for _, program := range []string{"node", "python3"} {
		t.Run(program, func(t *testing.T) {
			dir := t.TempDir()
			tool := filepath.Join(dir, program)
			if err := os.WriteFile(tool, []byte("#!/bin/sh\nexit 1\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if baiduLoginRuntime(dir) {
				t.Fatal("accepted a non-executable interpreter")
			}
			if err := os.Chmod(tool, 0700); err != nil {
				t.Fatal(err)
			}
			if !baiduLoginRuntime(dir) {
				t.Fatal("rejected a supported interpreter in the private search path")
			}
		})
	}
}

func TestBaiduConfirmationIsLocalAndSingleUse(t *testing.T) {
	ctx := context.Background()
	f := newOfficialFixture(t, "baidu")
	d := f.drive()
	if _, err := d.Authorize(ctx, true); !errors.Is(err, ErrOfficialConsent) {
		t.Fatal("accepted a confirmation without a challenge")
	}
	first, err := d.Authorize(ctx, false)
	if !errors.Is(err, ErrOfficialConsent) || first.Status != "confirmation_required" || first.AuthorizationURL() != "" {
		t.Fatalf("challenge: %v, %v", first, err)
	}
	if _, err := f.drive().Authorize(ctx, true); !errors.Is(err, ErrOfficialConsent) {
		t.Fatal("reused a previous session's confirmation")
	}
	auth, err := d.Authorize(ctx, true)
	if !errors.Is(err, ErrOfficialAuth) || auth.Status != "authorization_required" || auth.AuthorizationURL() == "" {
		t.Fatalf("authorization: %v, %v", auth, err)
	}
	raw, _ := json.Marshal(auth)
	if strings.Contains(fmt.Sprintf("%+v %#v %s", auth, auth, raw), "private-failure") {
		t.Fatal("authorization URL escaped the administrator flow")
	}
	if _, err := d.Authorize(ctx, true); !errors.Is(err, ErrOfficialConsent) {
		t.Fatal("replayed a consumed confirmation")
	}
	f.put("authorized", "")
	auth, err = d.Authorize(ctx, false)
	if err != nil || auth.Status != "authenticated" || f.read("login-actions") != "challenge\nconfirmed\nchallenge\n" {
		t.Fatalf("login: %v, %v", auth, err)
	}
}

func TestBaiduQuotaAndAccountEvidence(t *testing.T) {
	ctx := context.Background()
	f := newOfficialFixture(t, "baidu")
	d := f.drive()
	f.put("account", `{"authenticated":true,"has_valid_token":true}`)
	f.put("owners", `[{"return_url":"https://drive.example/open?uid=999&owner_uid=123"}]`)
	if c, err := d.Probe(ctx); err != nil || !c.AccountMatched || c.FreeBytes != 40 || !c.QuotaKnown {
		t.Fatalf("account probe: %+v, %v", c, err)
	}
	pick := f.manifest(d)[:1]
	for _, tc := range []struct {
		quota string
		want  error
	}{
		{`{"code":0,"data":{"total_bytes":60,"used_bytes":59,"free_bytes":1}}`, ErrOfficialQuota},
		{`{"code":0,"data":{"total_bytes":60,"used_bytes":59,"free_bytes":40}}`, ErrOfficialEvidence},
		{`{"code":0,"data":{"total_bytes":60,"free_bytes":40}}`, ErrOfficialEvidence},
		{`{"code":1,"error":"private-failure"}`, ErrOfficialCommand},
	} {
		f.put("quota", tc.quota)
		r, err := d.Transfer(ctx, f.share, pick, d.SelectionRef(pick))
		if r.State != NotSent || !errors.Is(err, tc.want) || f.read("sent") != "" {
			t.Fatalf("quota failure sent a transfer: %+v, %v", r, err)
		}
	}
	f.put("owners", `[{"return_url":"https://drive.example/open?uid=123"}]`)
	if _, err := d.Manifest(ctx, f.share); !errors.Is(err, ErrOfficialAccount) {
		t.Fatal("host tracking ID treated as proof of account")
	}
}

func TestBaiduNeverTransfersOutsideApplication(t *testing.T) {
	ctx := context.Background()
	f := newOfficialFixture(t, "baidu")
	for _, dir := range []string{"", "/apps", "/apps/bdpan-other", "/apps/bdpan/../outside", "/apps/bdpan/%2e%2e", "/apps/bdpan/..\\outside"} {
		f.cfg.Destination = dir
		d := f.drive()
		pick := []OfficialFile{{ID: "33"}}
		r, err := d.Transfer(ctx, f.share, pick, d.SelectionRef(pick))
		if !errors.Is(err, ErrOfficialEvidence) || r.State != NotSent || f.read("sent") != "" {
			t.Fatalf("accepted invalid directory %q", dir)
		}
	}
}

func TestBaiduRejectsCorruptDownload(t *testing.T) {
	f := newOfficialFixture(t, "baidu")
	target := f.target()
	f.put("corrupt", "")
	r, err := f.drive().Fetch(context.Background(), target, f.stage)
	if !errors.Is(err, ErrOfficialStage) || r.State != Unknown {
		t.Fatalf("accepted a wrong checksum: %+v, %v", r, err)
	}
}

func TestBaiduRequiresPageNavigation(t *testing.T) {
	f := newOfficialFixture(t, "baidu")
	f.put("help-list", "transfer list --source-dir --page-size --json")
	d := f.drive()
	c, err := d.Probe(context.Background())
	if err != nil || c.CanList || c.CanTransfer || !c.CanInspect {
		t.Fatalf("missing page flag: %+v, %v", c, err)
	}
	if _, err := d.Manifest(context.Background(), f.share); !errors.Is(err, ErrOfficialUnsupported) ||
		strings.Contains(f.read("actions"), "list\n") {
		t.Fatal("tried to list without page navigation")
	}
}
