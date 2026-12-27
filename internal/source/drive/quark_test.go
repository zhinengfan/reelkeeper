//go:build linux || darwin

package drive

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const mockQuark = `
case "$action" in
get-user-info) reply account ;;
login) reply login ;;
share-detail)
  [ "$2" = --url ] && [ "$3" = 'https://share.example/s/story?pwd=demo' ] &&
  [ "$4" = --page ] && [ "$5" = 1 ] && [ "$6" = --size ] && [ "$7" = 50 ] && [ "$8" = --pdir-fid ] || exit 80
  if [ "$9" = season ]; then reply nested; fi
  [ "$9" = 0 ] || exit 81
  reply page-1 ;;
saveas)
  [ "$2" = --url ] && [ "$3" = 'https://share.example/s/story?pwd=demo' ] &&
  [ "$4" = --fid-list ] && [ "$6" = --to-pdir-fid ] && [ "$7" = folder ] || exit 82
  send "$5" ;;
browse)
  [ "$2" = --parent-fid ] && [ "$3" = folder ] && [ "$4" = --all ] && [ "$5" = --task-dir ] || exit 83
  mkdir "$6/browse"
  artifact="$6/browse/result.jsonl"
  : > "$artifact"
  if [ -e "$HOME/sent" ] || [ -e "$HOME/existing" ]; then cp "$HOME/destination" "$artifact"; fi
  count=$(wc -l < "$artifact")
  if [ -e "$HOME/escape" ]; then rm "$artifact"; ln -s "$HOME/destination" "$artifact"; fi
  printf '{"type":"result","action":"browse","code":0,"data":{"file_path":"%s","parent_fid":"folder","hasMore":false,"count":%s}}\n' "$artifact" "$count" ;;
read-file)
  [ "$2" = --fid ] && [ "$3" = first ] && [ "$PWD" = "$OPENCLAW_RUNTIME_DIR" ] || exit 84
  mkdir "$OPENCLAW_RUNTIME_DIR/.quarkclouddrive"
  local="$OPENCLAW_RUNTIME_DIR/.quarkclouddrive/Episode 1.mkv"
  put "$3" "$local"
  if [ -e "$HOME/long-read" ]; then
    awk 'BEGIN{for(i=0;i<140000;i++) print "{\"action\":\"read-file\",\"type\":\"progress\",\"data\":{\"current\":" i ",\"total\":140000}}"}'
  fi
  echo '{"action":"read-file","type":"progress","data":{"current":4,"total":4}}'
  printf '{"type":"list","action":"read-file","code":0,"data":{"fid":"first","filePath":"%s","fileName":"Episode 1.mkv","fileSize":4}}\n' "$local"
  printf '{"type":"result","action":"read-file","code":0,"data":{"totalCount":1,"successCount":1,"failCount":0,"files":[{"fid":"first","fileName":"Episode 1.mkv","fileSize":4,"filePath":"%s","success":true}]}}\n' "$local" ;;
*) exit 89 ;;
esac
`

const quarkFirstPage = `{"code":0,"action":"share-detail","type":"result","data":{"file_count":3,"share_info":{"file_num":3},"files":[
{"fid":"first","file_type":"1","filename":"Episode 1.mkv","size":4,"updated_at":1600000000,"share_fid_token":"private-failure"},
{"fid":"second","file_type":"1","filename":"Episode 2.mkv","size":6,"updated_at":1600000000000},
{"fid":"season","file_type":"0","filename":"season"}]}}`

const quarkDestination = `{"fid":"first","filename":"Episode 1.mkv","parent_fid":"folder","size":4,"file_type":"1","updated_at":1600000000000,"content_hash":"sample-v1"}
{"fid":"third","filename":"Episode 3.mkv","parent_fid":"folder","size":4,"file_type":"1","updated_at":1600000000000}
`

func (f *officialFixture) quarkDefaults() {
	f.put("version", "v20.7.0")
	f.put("login", `{"code":0,"action":"login","type":"result","data":{"status":"confirmed","skill_vip_url":"https://auth.example/?sig=private-failure"}}`)
	f.put("account", `{"code":0,"action":"get-user-info","type":"result","data":{"user_id":"sample"}}`)
	f.put("page-1", quarkFirstPage)
	f.put("nested", `{"code":0,"action":"share-detail","type":"result","data":{"file_count":1,"files":[{"fid":"third","file_type":"1","filename":"Episode 3.mkv","size":4,"updated_at":1600000000000}]}}`)
	f.put("receipt", `{"code":0,"type":"result","action":"saveas","data":{"task_id":"task123","task_type":17,"status":2,"save_as":{"to_pdir_fid":"folder"}}}`)
	f.put("destination", quarkDestination)
}

func TestQuarkLoginAndRuntime(t *testing.T) {
	ctx := context.Background()
	f := newOfficialFixture(t, "quark")
	d := f.drive()
	auth, err := d.Authorize(ctx, false)
	if err != nil || auth.Status != "authenticated" || auth.AuthorizationURL() != "" {
		t.Fatalf("login: %v, %v", auth, err)
	}
	f.put("version", "v14.1.1")
	if _, err := d.Probe(ctx); !errors.Is(err, ErrOfficialUnsupported) {
		t.Fatal("unsupported Node runtime was accepted")
	}
	f.put("version", "v16.0.0")
	f.put("missing-read-file", "")
	c, err := d.Probe(ctx)
	if err != nil || c.CanFetch || !c.CanInspect || !c.CanList {
		t.Fatalf("missing command: %+v, %v", c, err)
	}
	f.put("account", `{"code":-1,"type":"result","action":"get-user-info","msg":"token private-failure"}`)
	if _, err := d.Manifest(ctx, f.share); !errors.Is(err, ErrOfficialAuth) {
		t.Fatalf("expired authorization: %v", err)
	}
	if strings.Count(f.read("actions"), "login") != 1 {
		t.Fatal("automatically requested a new login")
	}
}

func TestQuarkRejectsUntrustedArtifact(t *testing.T) {
	ctx := context.Background()
	f := newOfficialFixture(t, "quark")
	f.put("escape", "")
	d := f.drive()
	pick := f.manifest(d)[:1]
	r, err := d.Transfer(ctx, f.share, pick, d.SelectionRef(pick))
	if !errors.Is(err, ErrOfficialEvidence) || r.State != NotSent || f.read("sent") != "" {
		t.Fatalf("followed an untrusted artifact path: %+v, %v", r, err)
	}
	if entries, err := filepath.Glob(filepath.Join(f.cfg.Home, "browse-*")); err != nil || len(entries) != 0 {
		t.Fatal("left private directory listings behind")
	}
	if _, err := os.Stat(filepath.Join(f.cfg.Home, "destination")); err != nil {
		t.Fatal("deleted the source of a symlink")
	}
}

func TestQuarkLongReadKeepsTerminalResult(t *testing.T) {
	f := newOfficialFixture(t, "quark")
	target := f.target()
	f.put("long-read", "")
	f.cfg.Timeout = 30 * time.Second
	r, err := f.drive().Fetch(context.Background(), target, f.stage)
	if err != nil || r.State != Confirmed {
		t.Fatalf("lost result after many progress frames: %+v, %v", r, err)
	}
}
