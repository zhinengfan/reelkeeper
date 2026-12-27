//go:build linux || darwin

package panel_test

import (
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/panel"
)

func TestEmbeddedWizard(t *testing.T) {
	opts := options(t)
	opts.Assets = panel.Assets()
	win := start(t, opts).open(t)
	client := browser{origin: win.URL}
	get := func(path string) string {
		t.Helper()
		res, body := check(t, localHTTP, client.request(t, path, ""), http.StatusOK)
		if body == "" || !strings.Contains(res.Header.Get("Content-Security-Policy"), "default-src 'self'") {
			t.Fatalf("empty or unprotected resource %s", path)
		}
		return body
	}

	page := get("/")
	if !strings.Contains(page, `lang="zh-CN"`) || !strings.Contains(page, "rk panel open") {
		t.Fatal("missing Chinese pairing instructions")
	}
	if regexp.MustCompile(`(?i)<style\b|<script\b[^>]*>\s*[^<\s]|\s(?:on\w+|style)=`).MatchString(page) {
		t.Fatal("inline styles or scripts would be blocked by the panel policy")
	}

	seen := map[string]bool{"index.html": true}
	refs := regexp.MustCompile(`(?:src|href)="([^"]+)"|\bfrom "([^"]+)"`)
	var visit func(string)
	visit = func(body string) {
		for _, match := range refs.FindAllStringSubmatch(body, -1) {
			path := strings.TrimPrefix(match[1]+match[2], ".")
			if !strings.HasPrefix(path, "/") || !fs.ValidPath(path[1:]) {
				t.Fatalf("expected a local asset, got %q", path)
			}
			if seen[path[1:]] {
				continue
			}
			seen[path[1:]] = true
			content := get(path)
			if strings.HasSuffix(path, ".js") {
				visit(content)
			}
		}
	}
	visit(page)
	entries, err := fs.ReadDir(opts.Assets, ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !seen[entry.Name()] {
			t.Errorf("unreferenced file in the management panel: %s", entry.Name())
		}
	}
}

func TestWizardInputs(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is required to exercise the embedded browser modules")
	}
	dir := t.TempDir()
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("package.json", []byte(`{"type":"module"}`))
	assets := panel.Assets()
	files, err := fs.Glob(assets, "*.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		data, err := fs.ReadFile(assets, name)
		if err != nil {
			t.Fatal(err)
		}
		write(name, data)
	}
	cmd := exec.Command(node, "--input-type=module")
	cmd.Dir, cmd.Env = dir, []string{"HOME=" + dir}
	cmd.Stdin = strings.NewReader(`
import assert from "node:assert/strict";
import { officialURL } from "./drive.js";
import { createHash, webcrypto } from "node:crypto";
import { panSouNames, sourceFilter, validDriveFolder } from "./editor.js";
import { matchReview, previewReport, reason, waitingForApply } from "./report.js";

assert.match(reason("tmdb_key_missing"), /作品识别.*TMDB/);
assert.match(reason("episode_dates_missing"), /播出日期/);
assert.match(reason("verification", "maintenance"), /验播/);
assert.match(reason("verification", "download"), /验片/);

const saved = { revision: "new", running_revision: "new" };
const check = snapshot => waitingForApply({ ...saved, business_health: { snapshot } }, "new");
assert.equal(check({ state: "missing" }), true);
assert.equal(check({ state: "unavailable", inventory_error: "snapshot_locked" }), true);
assert.equal(check({ state: "failed", last_attempt_at: 1, inventory_error: "snapshot_locked" }), false);
assert.equal(check({ state: "unavailable", inventory_error: "verification_failed" }), false);
assert.equal(check({ state: "ok" }), false);
assert.equal(waitingForApply({ ...saved, running_revision: "old" }, "new"), true);
assert.equal(waitingForApply(saved, "earlier"), false);
for (const reason of ["favorite_sync_required", "favorite_syncing", "favorite_baseline_pending"]) {
  const reading = { ...saved, favorites: { reason }, stages: { sync: { interval_seconds: 60 } } };
  assert.equal(waitingForApply(reading, "new"), true);
  reading.stages.sync.interval_seconds = 0;
  assert.equal(waitingForApply(reading, "new"), false);
}

const rows = ["plugin:one", "tg:two", "tg:three", "tg:four"].map((id, i) => ({ id, selectable: i !== 3 }));
const filter = term => sourceFilter(term, rows, new Set(["tg:three"]));
const accepted = filter("TG:TWO，plugin:one tg:two");
assert.ok(accepted.complete);
assert.deepEqual(accepted.matches, rows.slice(0, 2));
assert.equal(filter("tg:").matches.length, 3);
for (const term of ["", "tg:", "*", "tg:two,tg:two", "tg:two,unknown", "tg:two,tg:three", "tg:two,tg:four"]) {
  assert.ok(!filter(term).complete);
}

if (!globalThis.crypto) globalThis.crypto = webcrypto;
const key = (kind, name) => kind + ":" + createHash("sha256").update(kind + ":" + name).digest("hex").slice(0,16);
const first = key("plugin", "fictional-one");
const second = key("plugin", "fictional_two");
const byName = await panSouNames("ENABLED_PLUGINS=Fictional-One, fictional_two,fictional-one");
assert.deepEqual([...byName.keys()], [first, second]);
assert.deepEqual([...(await panSouNames("CHANNELS=Fictional-One")).keys()], [key("tg", "fictional-one")]);
const fromNames = (extra, disabled) => sourceFilter("", [{id: first, selectable: true}, ...extra], new Set(disabled), byName);
assert.ok(fromNames([{id: second, selectable: true}]).complete);
assert.ok(!fromNames([]).complete);
assert.ok(!fromNames([{id: second, selectable: false}]).complete);
assert.ok(!fromNames([{id: second, selectable: true}], [second]).complete);
assert.ok(!sourceFilter("", rows, new Set(), new Map()).complete);
for (const term of ["CHANNELS=", "CHANNELS=*", "CHANNELS=https://share.example", "ENABLED_PLUGINS=x,y=z", "CHANNELS=x\\nTOKEN=no", "OTHER=demo"]) {
  assert.equal(await panSouNames(term), null);
}

for (const [provider, domain] of [["baidu", "baidu.com"], ["quark", "quark.cn"]]) {
  for (const url of ["https://" + domain, "https://login." + domain + ":443/authorize"]) {
    assert.equal(officialURL(provider, url), url);
  }
  for (const url of ["http://" + domain, "https://" + domain + ".example", "https://fake" + domain,
    "https://user@" + domain, "https://" + domain + ":444", "https://" + domain + "\\@other.example",
    "https://" + "test.".repeat(52) + domain, "https://" + domain + "/".repeat(8192), "javascript:void(0)"]) {
    assert.ok(!officialURL(provider, url));
  }
}
assert.ok(!officialURL("quark", "https://baidu.com"));
assert.ok(!officialURL("aliyun", "https://quark.cn"));
for (const dir of ["", "/apps/bdpan", "/apps/bdpan/剧集"]) assert.ok(validDriveFolder("baidu", dir));
for (const dir of ["/", "/apps/bdpan2", "/apps/bdpan/../a", "/apps/bdpan/a%2Fb", "/apps/bdpan/"])
  assert.ok(!validDriveFolder("baidu", dir));
for (const id of ["0", "folder_1", "a".repeat(256)]) assert.ok(validDriveFolder("quark", id));
for (const id of ["", "/a", "-1", "a".repeat(257)]) assert.ok(!validDriveFolder("quark", id));
assert.ok(!validDriveFolder("aliyun", "0"));

globalThis.document = { createElement() {
  return { textContent: "", append(...items) { for (const item of items) this.textContent += item.textContent ?? item; } };
} };
const selection = { id: "0123456789ab", tmdb_id: 52 };
function reviewMatch(match) {
  return matchReview({
    pending: [{ id: selection.id, title: "Harbor", can_match: true, authorized: !!match.authorized }],
    targets: [{ tmdb_id: 52, title: "Port", year: 2024 }],
    match: { ...selection, confirm: "private-proof", authorized: false, ...match }
  }, selection)?.textContent;
}
const ignored = reviewMatch({ action: "none", reason: "favorite_takeover_required" });
assert.match(ignored, /Harbor.*Port.*2024.*TMDB 52.*单独接管/);
assert.doesNotMatch(ignored, /private-proof|0123456789ab/);
assert.match(reviewMatch({ action: "none", authorized: true, reason: "manual_decision" }), /保留手动决定/);
assert.match(reviewMatch({ action: "update", seasons: [2, 4], authorized: true }), /更新跟随计划.*2、4/);
assert.match(reviewMatch({ action: "create", seasons: [2], authorized: true }), /建立跟随计划.*2/);
for (const change of [{ confirm: "" }, { id: "stale" }, { tmdb_id: 53 }, { action: "create" }]) {
  assert.equal(reviewMatch({ action: "none", ...change }), undefined);
}

function loginPreview(follow_change) {
  const box = document.createElement("div");
  const draft = { library: { sync: true, token: "fixture-login" } };
  const saving = { follow: true, kinds: ["bt"], seasons: [2] };
  previewReport(box, draft, { follow_change, favorites: { count: 3 } }, { draft: { saving } });
  assert.ok(!box.textContent.includes("fixture-login"));
  return box.textContent;
}
const switched = loginPreview("switch_account");
assert.match(switched, /停止原账号的跟随计划/);
assert.match(switched, /3 条收藏.*另行确认接管/);
assert.match(switched, /第 2 季/);
assert.match(loginPreview("check_account"), /原账号.*保留原有跟随计划/);

function savingPreview(follow_change, downloaders) {
  const box = document.createElement("div");
  const saving = { follow: true, preferred: "1080p", minimum: "1080p", kinds: ["bt"] };
  const draft = downloaders ? { downloaders } : { saving };
  previewReport(box, draft, { follow_change }, { draft: { saving } });
  return box.textContent;
}
assert.match(savingPreview("preference"), /已有任务和收藏授权保持不变/);
assert.doesNotMatch(savingPreview("preference"), /读取收藏|核实授权|核对.*挂载/);
assert.match(savingPreview("enable"), /读取收藏/);
assert.match(loginPreview("check_account"), /读取收藏/);
assert.doesNotMatch(savingPreview("", [{ id: "old", drain: true }, { id: "box", revoke: true }]), /核对.*挂载|读取收藏/);
assert.match(savingPreview("", [{ id: "box" }]), /核对.*挂载/);
`)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("wizard input checks: %v\n%s", err, out)
	}
}
