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
	"time"
)

type officialFixture struct {
	t     *testing.T
	cfg   OfficialConfig
	share OfficialShare
	stage string
}

// The scripts implement the public command line, including argument positions.
// They record only action names and fictitious file IDs, never private argv.
const mockOfficial = `#!/bin/sh
set -eu
[ -z "${RK_UNUSED_ENV-}${NODE_OPTIONS-}${BDPAN_CONFIG_PATH-}" ] || exit 70
if [ "$1" = --version ]; then cat "$HOME/version"; exit; fi
case "$1" in
  */scripts/quark-drive.cjs) shift ;;
  *) case "$*" in
    *"--json --no-check-update --agentname reelkeeper --auth-flow cli --skill-name baidu-drive --skill-version v1.7.8"*) ;;
    *) exit 71 ;;
  esac ;;
esac
case "$*" in
  *--session-input*|*--auth-confirmed*|*--save-all*|*--overwrite*|*--token*|*saveas-update*) exit 72 ;;
esac
for arg; do last="$arg"; done
printf '%s\n' "$last" | grep -Eq '^[0-9]+-[a-z0-9]{6}$' || exit 73
action="$1"
if [ "$1" = transfer ]; then action="$2"; fi
case " $* " in
  *" --help "*)
    [ ! -e "$HOME/missing-$action" ] || exit 74
    if [ -e "$HOME/help-$action" ]; then cat "$HOME/help-$action"; exit; fi
    case "$action" in
      login) echo 'login --auth-flow --auth-confirmed' ;;
      list) echo 'transfer list --source-dir --page --page-size --json' ;;
      select) echo 'transfer select --fsid --dir --json' ;;
      quota|ls|download) echo "$action --json" ;;
      share-detail) echo 'share-detail --url --page --size --pdir-fid' ;;
      saveas) echo 'saveas --url --fid-list --to-pdir-fid' ;;
      browse) echo 'browse --parent-fid --all --task-dir' ;;
      read-file) echo 'read-file --fid' ;;
      *) exit 75 ;;
    esac
    exit ;;
esac
echo "$action" >> "$HOME/actions"
reply() {
  cat "$HOME/$1"
  if [ -e "$HOME/fail-$1" ]; then echo "private-failure" >&2; exit 1; fi
  exit 0
}
send() {
  echo "$1" >> "$HOME/sent"
  if [ -e "$HOME/stall" ]; then exec sleep 30; fi
  if [ -e "$HOME/lose" ]; then echo "private-failure" >&2; exit 1; fi
  reply receipt
}
put() {
  echo "$1" >> "$HOME/fetched"
  if [ -e "$HOME/partial" ]; then printf de > "$2"; exit 1; fi
  if [ -e "$HOME/symlink" ]; then ln -s "$HOME/external" "$2"
  elif [ -e "$HOME/corrupt" ]; then printf swap > "$2"
  else printf demo > "$2"; fi
  if [ -e "$HOME/changed" ]; then cp "$HOME/changed" "$HOME/destination"; fi
}
`

func (f *officialFixture) put(name, data string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.cfg.Home, name), []byte(data), 0600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *officialFixture) read(name string) string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.cfg.Home, name))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return string(data)
}

func (f *officialFixture) drive() *Official {
	f.t.Helper()
	d, err := NewOfficial(f.cfg)
	if err != nil {
		f.t.Fatal(err)
	}
	return d
}

func newOfficialFixture(t *testing.T, provider string) *officialFixture {
	t.Helper()
	cfg := OfficialConfig{Provider: provider, InstanceID: "primary", PrivateArgs: true,
		Home: t.TempDir(), SkillDir: t.TempDir(), Timeout: 5 * time.Second}
	f := &officialFixture{t: t, cfg: cfg, stage: t.TempDir(), share: OfficialShare{URL: "https://" + shareHost(provider) + "/s/story", Password: "demo"}}
	for _, dir := range []string{f.cfg.Home, f.stage} {
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	scripts := filepath.Join(cfg.SkillDir, "scripts")
	if err := os.Mkdir(scripts, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(cfg.SkillDir, name), []byte(data), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if provider == "baidu" {
		f.cfg.Executable = filepath.Join(cfg.SkillDir, "bdpan")
		f.cfg.Destination = "/apps/bdpan/selected"
		write("bdpan", mockOfficial+strings.ReplaceAll(mockBaidu, "share.example", shareHost(provider)))
		write("VERSION", "v1.7.8\n")
		write("scripts/login.sh", mockBaiduLogin)
		f.baiduDefaults()
	} else {
		f.cfg.Executable = filepath.Join(cfg.SkillDir, "node")
		f.cfg.Destination = "folder"
		write("node", mockOfficial+strings.ReplaceAll(mockQuark, "share.example", shareHost(provider)))
		write("scripts/quark-drive.cjs", "")
		write("SKILL.md", "---\nversion: 1.0.26\n---\n")
		f.quarkDefaults()
	}
	probe, err := f.drive().Probe(context.Background())
	if err != nil || !probe.Authenticated || probe.AccountMatched || probe.CanTransfer || probe.AccountRef == "" {
		t.Fatalf("initial account probe: %+v, %v", probe, err)
	}
	f.cfg.AccountRef = probe.AccountRef
	return f
}

func (f *officialFixture) manifest(d *Official) []OfficialFile {
	f.t.Helper()
	files, err := d.Manifest(context.Background(), f.share)
	if err != nil || len(files) != 3 || files[0].Name != "Episode 1.mkv" || files[2].Directory != "season" ||
		files[2].Name != "Episode 3.mkv" || files[0].Size != 4 || files[0].Version == "" || files[0].Ref == "" {
		f.t.Fatalf("manifest: %+v, %v", files, err)
	}
	return files
}

// This is the caller's happy path, with ledger writes represented by a
// private receipt round trip and fresh driver instances at both restarts.
func TestOfficialSelectedTransferAndRecovery(t *testing.T) {
	t.Setenv("RK_UNUSED_ENV", "private-failure")
	t.Setenv("NODE_OPTIONS", "private-failure")
	t.Setenv("BDPAN_CONFIG_PATH", "private-failure")
	for _, provider := range []string{"baidu", "quark"} {
		t.Run(provider, func(t *testing.T) {
			ctx := context.Background()
			f := newOfficialFixture(t, provider)
			d := f.drive()
			c, err := d.Probe(ctx)
			if err != nil || !c.Connected || !c.AccountMatched || !c.CanAuthorize || !c.CanList || !c.CanTransfer ||
				!c.CanInspect || !c.CanFetch || c.CanQueryTask || c.CanResume {
				t.Fatalf("capabilities: %+v, %v", c, err)
			}
			files := f.manifest(d)
			selected := []OfficialFile{files[0], files[2]}
			approved := d.SelectionRef(selected)
			r, err := d.Transfer(ctx, f.share, selected, approved)
			if err != nil || r.State != Confirmed || r.TaskID == "" || r.Destination != f.cfg.Destination || r.Complete != (provider == "quark") {
				t.Fatalf("transfer: %+v, %v", r, err)
			}
			wantIDs := "9007199254740993,33\n"
			if provider == "quark" {
				wantIDs = "first,third\n"
			}
			if got := f.read("sent"); got != wantIDs {
				t.Fatalf("sent %q, want only %q", got, wantIDs)
			}
			raw, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			var saved OfficialTransfer
			if err := json.Unmarshal(raw, &saved); err != nil {
				t.Fatal(err)
			}
			d = f.drive()
			targets, err := d.InspectTransfer(ctx, selected, saved)
			if err != nil || len(targets) != 2 || targets[0].SourceRef != selected[0].Ref {
				t.Fatalf("inspect: %+v, %v", targets, err)
			}
			fetch, err := d.Fetch(ctx, targets[0], f.stage)
			if err != nil || fetch.State != Confirmed || fetch.Size != 4 || len(fetch.SHA256) != 64 {
				t.Fatalf("fetch: %+v, %v", fetch, err)
			}
			d = f.drive()
			path := filepath.Join(f.stage, fetch.RelativePath)
			if b, err := os.ReadFile(path); err != nil || string(b) != "demo" {
				t.Fatalf("invalid local file: %v", err)
			}
			before := f.read("actions")
			recovered, err := d.InspectFetch(ctx, targets[0], f.stage)
			if err != nil || recovered != fetch {
				t.Fatalf("local evidence: %+v, %v", recovered, err)
			}
			repeated, err := d.Fetch(ctx, targets[0], f.stage)
			if err != nil || repeated != fetch || f.read("actions") != before || f.read("sent") != wantIDs ||
				f.read("fetched") != targets[0].ID+"\n" {
				t.Fatalf("replayed an external action or lost evidence: %+v, %v", repeated, err)
			}
			if err := os.WriteFile(path, []byte("swap"), 0600); err != nil {
				t.Fatal(err)
			}
			if v, err := d.InspectFetch(ctx, targets[0], f.stage); !errors.Is(err, ErrOfficialStage) || v.State != Unknown {
				t.Fatal("accepted a same-size replacement")
			}
		})
	}
}

func (f *officialFixture) transfer() ([]OfficialFile, OfficialTransfer) {
	f.t.Helper()
	d := f.drive()
	files := f.manifest(d)
	pick := []OfficialFile{files[0], files[2]}
	r, err := d.Transfer(context.Background(), f.share, pick, d.SelectionRef(pick))
	if err != nil || r.State != Confirmed {
		f.t.Fatalf("transfer: %+v, %v", r, err)
	}
	return pick, r
}

func (f *officialFixture) target() OfficialTarget {
	f.t.Helper()
	pick, r := f.transfer()
	targets, err := f.drive().InspectTransfer(context.Background(), pick, r)
	if err != nil || len(targets) != 2 {
		f.t.Fatalf("inspect: %+v, %v", targets, err)
	}
	return targets[0]
}

func TestOfficialRejectsChangedOrUnapprovedSelection(t *testing.T) {
	ctx := context.Background()
	for _, provider := range []string{"baidu", "quark"} {
		t.Run(provider, func(t *testing.T) {
			f := newOfficialFixture(t, provider)
			d := f.drive()
			files := f.manifest(d)
			pick := files[:1]
			ref := d.SelectionRef(pick)
			bad := files[0]
			bad.ID += ",other"
			cases := []struct {
				selected []OfficialFile
				approval string
				want     error
			}{
				{nil, "", ErrOfficialConsent},
				{pick, "", ErrOfficialConsent},
				{files, ref, ErrOfficialConsent},
				{[]OfficialFile{bad}, d.SelectionRef([]OfficialFile{bad}), ErrOfficialEvidence},
				{[]OfficialFile{pick[0], pick[0]}, d.SelectionRef([]OfficialFile{pick[0], pick[0]}), ErrOfficialEvidence},
			}
			for _, tc := range cases {
				r, err := d.Transfer(ctx, f.share, tc.selected, tc.approval)
				if !errors.Is(err, tc.want) || r.State != NotSent {
					t.Fatalf("bad selection: %+v, %v", r, err)
				}
			}
			page := f.read("page-1")
			f.put("page-1", strings.Replace(page, `"size":4`, `"size":5`, 1))
			if r, err := d.Transfer(ctx, f.share, pick, ref); !errors.Is(err, ErrOfficialEvidence) || r.State != NotSent {
				t.Fatal("submitted a stale selection")
			}
			f.put("page-1", page)
			f.put("existing", "")
			if r, err := d.Transfer(ctx, f.share, pick, ref); !errors.Is(err, ErrOfficialEvidence) || r.State != NotSent {
				t.Fatal("claimed a pre-existing cloud file")
			}
			f.cfg.AccountRef = "other"
			if r, err := f.drive().Transfer(ctx, f.share, pick, ref); !errors.Is(err, ErrOfficialConsent) || r.State != NotSent {
				t.Fatal("reused approval on another account")
			}
			if _, err := f.drive().Manifest(ctx, f.share); !errors.Is(err, ErrOfficialAccount) {
				t.Fatal("ignored account mismatch")
			}
			if f.read("sent") != "" {
				t.Fatal("a rejected selection reached the cloud")
			}
		})
	}
}

func TestOfficialUnknownTransferNeverReissuedByInspection(t *testing.T) {
	ctx := context.Background()
	for _, provider := range []string{"baidu", "quark"} {
		t.Run(provider, func(t *testing.T) {
			f := newOfficialFixture(t, provider)
			f.put("lose", "")
			d := f.drive()
			pick := f.manifest(d)[:1]
			r, err := d.Transfer(ctx, f.share, pick, d.SelectionRef(pick))
			if !errors.Is(err, ErrOfficialCommand) || r.State != Unknown {
				t.Fatalf("lost receipt: %+v, %v", r, err)
			}
			for i := 0; i < 2; i++ {
				if targets, err := f.drive().InspectTransfer(ctx, pick, r); !errors.Is(err, ErrOfficialPending) || len(targets) != 0 {
					t.Fatal("took ownership without a receipt")
				}
			}
			if got := f.read("sent"); got != pick[0].ID+"\n" || f.read("fetched") != "" {
				t.Fatal("reissued a write while checking a lost receipt")
			}
		})
	}
}

func TestOfficialUncertainReceipts(t *testing.T) {
	for _, tc := range []struct {
		name, provider, reply string
		want                  error
		task                  string
	}{
		{"restricted", "baidu", `{"code":1,"errno":13080,"data":{"status":"submitted","task_id":"123"}}`, ErrOfficialPending, "123"},
		{"challenge", "baidu", `{"code":0,"status":"confirmation_required","data":{"status":"submitted","task_id":"123"}}`, ErrOfficialConsent, "123"},
		{"missing task", "baidu", `{"status":"submitted"}`, ErrOfficialPending, ""},
		{"no status", "baidu", `{"code":0,"data":{"task_id":"321"}}`, ErrOfficialPending, "321"},
		{"raw error", "baidu", `{"code":1,"error":"private-failure"}`, ErrOfficialCommand, ""},
		{"non terminal", "quark", `{"type":"result","action":"saveas","code":0,"data":{"task_id":"sample","task_type":17,"status":1}}`, ErrOfficialPending, "sample"},
		{"wrong directory", "quark", `{"type":"result","action":"saveas","code":0,"data":{"task_id":"sample","task_type":17,"status":2,"save_as":{"to_pdir_fid":"other"}}}`, ErrOfficialPending, "sample"},
		{"quota", "quark", `{"code":32003,"type":"result","action":"saveas","msg":"private-failure"}`, ErrOfficialQuota, ""},
		{"wrong action", "quark", `{"code":0,"type":"result","action":"saveas-update","data":{}}`, ErrOfficialCommand, ""},
		{"damaged", "quark", `{"code":0,"msg":"private-failure"`, ErrOfficialCommand, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOfficialFixture(t, tc.provider)
			d := f.drive()
			pick := f.manifest(d)[:1]
			f.put("receipt", tc.reply)
			r, err := d.Transfer(context.Background(), f.share, pick, d.SelectionRef(pick))
			if r.State != Unknown || r.Complete || !errors.Is(err, tc.want) || r.TaskID != tc.task || f.read("sent") != pick[0].ID+"\n" {
				t.Fatalf("unverified receipt: %+v, %v", r, err)
			}
			if strings.Contains(err.Error(), "private-failure") {
				t.Fatal("leaked a CLI error")
			}
		})
	}
}

func TestOfficialInterruptedFetchIsNeverReplayed(t *testing.T) {
	ctx := context.Background()
	for _, provider := range []string{"baidu", "quark"} {
		for _, fault := range []string{"partial", "changed", "symlink"} {
			t.Run(provider+"-"+fault, func(t *testing.T) {
				f := newOfficialFixture(t, provider)
				target := f.target()
				f.put("external", "demo")
				f.put(fault, strings.Replace(f.read("destination"), `"size":4`, `"size":3`, 1))
				fetch, err := f.drive().Fetch(ctx, target, f.stage)
				if err == nil || fetch.State != Unknown || fetch.RelativePath != "" {
					t.Fatalf("accepted interrupted fetch: %+v, %v", fetch, err)
				}
				d := f.drive()
				if r, err := d.InspectFetch(ctx, target, f.stage); !errors.Is(err, ErrOfficialStage) || r.State != Unknown {
					t.Fatal("treated partial output as ready after restart")
				}
				if r, err := d.Fetch(ctx, target, f.stage); !errors.Is(err, ErrOfficialStage) || r.State != Unknown ||
					f.read("fetched") != target.ID+"\n" || f.read("external") != "demo" {
					t.Fatal("replayed a fetch or changed the original file")
				}
			})
		}
	}
}

func TestOfficialTransferProfileLockAndCancellation(t *testing.T) {
	f := newOfficialFixture(t, "baidu")
	d := f.drive()
	pick := f.manifest(d)[:1]
	f.put("stall", "")
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	type result struct {
		r   OfficialTransfer
		err error
	}
	done := make(chan result, 1)
	go func() {
		r, err := d.Transfer(ctx, f.share, pick, d.SelectionRef(pick))
		done <- result{r, err}
	}()
	for f.read("sent") == "" {
		select {
		case res := <-done:
			t.Fatalf("no send: %+v", res)
		case <-time.After(5 * time.Millisecond):
		}
	}
	if _, err := f.drive().Probe(ctx); !errors.Is(err, ErrOfficialBusy) {
		t.Fatalf("second writer active in the same account: %v", err)
	}
	other := newOfficialFixture(t, "baidu")
	if _, err := other.drive().Probe(ctx); err != nil {
		t.Fatalf("blocked a different account: %v", err)
	}
	cancel()
	res := <-done
	if !errors.Is(res.err, context.Canceled) || res.r.State != Unknown {
		t.Fatalf("canceled after send: %+v", res)
	}
	if r, err := d.Transfer(ctx, f.share, pick, d.SelectionRef(pick)); !errors.Is(err, context.Canceled) || r.State != NotSent || f.read("sent") != pick[0].ID+"\n" {
		t.Fatal("canceled before send")
	}
}

func TestOfficialProfileAndPrivateInputs(t *testing.T) {
	ctx := context.Background()
	if _, err := NewOfficial(OfficialConfig{Provider: "aliyun"}); !errors.Is(err, ErrOfficialUnsupported) {
		t.Fatal("enabled native transfers for a directory-only provider")
	}
	f := newOfficialFixture(t, "quark")
	raw, _ := json.Marshal(f.share)
	if string(raw) != "{}" || strings.Contains(fmt.Sprintf("%+v %#v", f.share, f.share), "story") {
		t.Fatal("exposed a share argument")
	}
	for _, link := range []string{"https://share.example/s/story", "https://" + shareHost("baidu") + "/s/story", "http://" + shareHost("quark") + "/s/story", f.share.URL + "?sig=private-failure", "https://user@" + shareHost("quark") + "/s/story", f.share.URL + "?pwd=other"} {
		if _, err := f.drive().Manifest(ctx, OfficialShare{URL: link, Password: "demo"}); !errors.Is(err, ErrOfficialEvidence) {
			t.Fatalf("unsafe or ambiguous share: %v", err)
		}
	}
	f.cfg.PrivateArgs = false
	if _, err := f.drive().Manifest(ctx, f.share); !errors.Is(err, ErrOfficialPrivateArgs) {
		t.Fatal("passed private arguments without process isolation")
	}
	if strings.Contains(f.read("actions"), "share-detail") {
		t.Fatal("attempted a rejected share")
	}
	if err := os.Chmod(f.cfg.Home, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := NewOfficial(f.cfg); !errors.Is(err, ErrOfficialProfile) {
		t.Fatal("accepted a public profile")
	}
}

func TestOfficialMissingOrAmbiguousCapability(t *testing.T) {
	ctx := context.Background()
	for _, provider := range []string{"baidu", "quark"} {
		t.Run(provider, func(t *testing.T) {
			f := newOfficialFixture(t, provider)
			d := f.drive()
			pick := f.manifest(d)[:1]
			if provider == "quark" {
				f.put("help-saveas", "saveas --url --fid-list-unavailable --to-pdir-fid")
			} else {
				f.put("help-select", "transfer select --dir --fsid-file --json")
			}
			c, err := d.Probe(ctx)
			if err != nil || c.CanTransfer || !c.CanList {
				t.Fatalf("unsupported selection: %+v, %v", c, err)
			}
			r, err := d.Transfer(ctx, f.share, pick, d.SelectionRef(pick))
			if !errors.Is(err, ErrOfficialUnsupported) || r.State != NotSent || f.read("sent") != "" {
				t.Fatalf("fell back to an unsafe transfer: %+v, %v", r, err)
			}
		})
	}
}

func TestOfficialRejectsConflictingDestinationEvidence(t *testing.T) {
	ctx := context.Background()
	for _, provider := range []string{"baidu", "quark"} {
		t.Run(provider, func(t *testing.T) {
			f := newOfficialFixture(t, provider)
			pick, receipt := f.transfer()
			d := f.drive()
			dst := f.read("destination")
			dup := strings.ReplaceAll(dst, "103", "101")
			foreign := strings.ReplaceAll(dst, "fe01ce2a7fbac8fafaed7c982a04e229", "aabbccddaabbccddaabbccddaabbccdd")
			if provider == "quark" {
				dup = strings.ReplaceAll(dst, "third", "first")
				foreign = strings.ReplaceAll(dst, "first", "foreign")
			}
			f.put("destination", dup)
			if _, err := d.InspectTransfer(ctx, pick, receipt); !errors.Is(err, ErrOfficialEvidence) {
				t.Fatal("same destination ID was bound twice")
			}
			f.put("destination", foreign)
			if _, err := d.InspectTransfer(ctx, pick, receipt); !errors.Is(err, ErrOfficialPending) {
				t.Fatal("adopted a same-size, same-name file without proof")
			}
			f.put("destination", dst)
			pick[0].ID = "other"
			if _, err := d.InspectTransfer(ctx, pick, receipt); !errors.Is(err, ErrOfficialEvidence) {
				t.Fatal("bound a changed selection to an earlier receipt")
			}
		})
	}
}

func TestOfficialIncompleteManifestCannotAuthorizeWrites(t *testing.T) {
	for _, provider := range []string{"baidu", "quark"} {
		t.Run(provider, func(t *testing.T) {
			f := newOfficialFixture(t, provider)
			d := f.drive()
			pick := f.manifest(d)[:1]
			f.put("nested", f.read("page-1"))
			if files, err := d.Manifest(context.Background(), f.share); err == nil || len(files) != 0 {
				t.Fatal("accepted a repeated page or cyclic directory")
			}
			r, err := d.Transfer(context.Background(), f.share, pick, d.SelectionRef(pick))
			if err == nil || r.State != NotSent || f.read("sent") != "" {
				t.Fatal("sent from incomplete manifest")
			}
		})
	}
}

func TestOfficialFetchChecksBindingBeforeStarting(t *testing.T) {
	ctx := context.Background()
	for _, provider := range []string{"baidu", "quark"} {
		t.Run(provider, func(t *testing.T) {
			f := newOfficialFixture(t, provider)
			target := f.target()
			d := f.drive()
			f.cfg.InstanceID = "replacement"
			if r, err := f.drive().Fetch(ctx, target, f.stage); r.State != NotSent || !errors.Is(err, ErrOfficialEvidence) {
				t.Fatal("changed the instance of an existing receipt")
			}
			bad := target
			bad.Name = "../outside.mkv"
			if r, err := d.Fetch(ctx, bad, f.stage); r.State != NotSent || !errors.Is(err, ErrOfficialEvidence) {
				t.Fatal("changed the output of an existing receipt")
			}
			outside := t.TempDir()
			link := filepath.Join(outside, "incoming")
			if err := os.Symlink(f.stage, link); err != nil {
				t.Fatal(err)
			}
			if r, err := d.Fetch(ctx, target, link); r.State != NotSent || !errors.Is(err, ErrOfficialStage) {
				t.Fatal("accepted a symlink as the staging root")
			}
			f.put("destination", strings.Replace(f.read("destination"), `"size":4`, `"size":8`, 1))
			if r, err := d.Fetch(ctx, target, f.stage); r.State != NotSent || !errors.Is(err, ErrOfficialEvidence) ||
				f.read("fetched") != "" {
				t.Fatal("started a fetch after the cloud file changed")
			}
		})
	}
}

func TestOfficialToolMustBePresentAndCompatible(t *testing.T) {
	ctx := context.Background()
	f := newOfficialFixture(t, "baidu")
	d := f.drive()
	f.put("version", "bdpan version 3.8.7")
	if _, err := d.Probe(ctx); !errors.Is(err, ErrOfficialUnsupported) {
		t.Fatal("accepted a CLI without the current authorization flow")
	}
	f.put("version", "bdpan version 3.9.0")
	f.put("account", `{"authenticated":true,"has_valid_token":false}`)
	if c, err := d.Probe(ctx); !errors.Is(err, ErrOfficialAuth) || !c.CanAuthorize || c.CanTransfer {
		t.Fatalf("expired authorization: %+v, %v", c, err)
	}
	f.cfg.Executable = filepath.Join(t.TempDir(), "bdpan")
	if _, err := f.drive().Probe(ctx); !errors.Is(err, ErrOfficialUnsupported) {
		t.Fatal("missing executable did not disable operations")
	}
}
