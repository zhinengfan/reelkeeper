export const $ = (selector, root = document) => root.querySelector(selector);

export function element(tag, style, ...children) {
  const node = document.createElement(tag);
  node.className = style;
  node.append(...children);
  return node;
}

export function button(text, action, style = "") {
  const node = element("button", style, text);
  node.type = "button";
  node.onclick = action;
  return node;
}

export const drivers = {
  fnos: "飞牛下载", qbittorrent: "qBittorrent", transmission: "Transmission",
  prowlarr: "Prowlarr", torznab: "Torznab / Jackett",
  quark: "夸克网盘", baidu: "百度网盘", aliyun: "阿里云盘"
};
export const groups = {
  media_root: "媒体目录", serve_url: "播放地址", metadata: "TMDB 授权", library: "飞牛影视",
  cms: "CMS 片源", downloaders: "BT 下载器", indexers: "BT 索引器", drives: "网盘",
  default_downloader_id: "默认下载器", builtin_search: "内置搜索",
  search_permissions: "来源授权", saving: "保存规则", schedule: "后台检查"
};

const idPattern = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$/;
const driveBindings = new WeakMap();
const split = text => text.trim().split(/[\s,，、]+/).filter(Boolean);
const fields = box => box.querySelectorAll("[name]:not([type=radio])");
const field = (box, name) => $('[name="' + name + '"]', box);

function input(name, type = "text", placeholder = "") {
  const control = element("input", "");
  Object.assign(control, { type, name, placeholder, autocomplete: "off" });
  return control;
}

function check(name, title) {
  return element("label", "check", input(name, "checkbox"), title);
}

function options(name, labels) {
  const select = element("select", "");
  select.name = name;
  for (const [value, label] of Object.entries(labels)) select.add(new Option(label, value));
  return select;
}

function populate(box, values) {
  for (const control of fields(box)) {
    const value = values[control.name];
    if (value == null || control.type === "password") continue;
    if (control.type === "checkbox") control.checked = value;
    else if (control.type === "number" && value === 0) control.value = "";
    else control.value = value;
  }
}

function show(node, visible) {
  node.hidden = !visible;
  node.toggleAttribute("data-inactive", !visible);
}

function sameDrive(target, row) {
  return target.id === row.id && target.provider === row.provider && !!target.official === !!row.official &&
    (!row.official || (target.destination || "") === row.destination);
}

function values(box) {
  const row = {};
  for (const control of fields(box)) {
    const { name, value, type } = control;
    if (control.closest("[data-inactive]") || control.hasAttribute("data-managed-target")) continue;
    if (type === "password" && (!value || control.disabled)) continue;
    if (box.id === "schedule" && !value) continue;
    if (type === "checkbox") {
      if (name !== "revoke" || control.checked) row[name] = control.checked;
    } else if (control.hasAttribute("data-numbers")) {
      row[name] = split(value).map(Number);
    } else if (name === "kinds") {
      row.kinds = split(value);
    } else row[name] = type === "number" ? Number(value) : value;
  }
  const binding = driveBindings.get(box);
  if (binding && sameDrive(binding, row)) {
    if (binding.account) row.account = binding.account;
    if (!row.official && binding.destination) row.destination = binding.destination;
  }
  return row;
}

export class FieldError extends Error {
  constructor(control, message) {
    super(message);
    this.control = control;
  }
}

function fail(control, message) {
  throw new FieldError(control, message);
}

function absolutePath(path) {
  return path.startsWith("/") && path.split("/").slice(1).every(part => part && part !== "." && part !== "..");
}

export function validDriveFolder(provider, folder) {
  if (provider === "quark") return /^[a-zA-Z0-9][a-zA-Z0-9_-]{0,255}$/.test(folder);
  if (provider !== "baidu") return false;
  return folder === "" || /^\/apps\/bdpan(?:\/|$)/.test(folder) && absolutePath(folder) && !/[%\\\x00\r\n]/.test(folder);
}

function validate(control) {
  if (control.closest("[data-inactive]") || control.disabled || control.type === "password") return;
  const { name, value, validity } = control;
  if (name === "destination") {
    const provider = field(control.closest(".instance"), "provider").value;
    if (!validDriveFolder(provider, value)) fail(control, provider === "quark" ?
      "请填夸克目录 FID，或明确选用根目录 0。" :
      "请填 /apps/bdpan 或其子目录，不要包含 %、反斜线、相对路径或结尾的斜线。");
  }
  if (validity.valueMissing) fail(control, "请填写" + control.closest("label").firstChild.textContent.trim() + "。");
  if (control.type === "number" && !validity.valid) fail(control, "间隔请填 1 到 86400 之间的整数秒。");
  if (!value) return;
  if (value.trim() !== value || new TextEncoder().encode(value).length > 2048 || value.includes("${")) {
    fail(control, "请去掉两端空格或变量引用，内容最多 2048 字节。");
  }
  if (control.hasAttribute("data-id") && !idPattern.test(value)) {
    fail(control, "ID 用字母或数字开头，只含字母、数字、点、下划线和短横线，最多 64 位。");
  }
  if (control.hasAttribute("data-path") && !absolutePath(value)) {
    fail(control, "请填绝对目录，例如 /data/media。不要用根目录、相对路径或结尾的斜线。");
  }
  if (control.type === "url") {
    let url;
    try { url = new URL(value); } catch {
      fail(control, "请填写完整的 HTTP 或 HTTPS 地址。");
    }
    if (!url || !/^https?:\/\//i.test(value) || url.username || url.password || /[?#\\]/.test(value)) {
      fail(control, "请填完整的 HTTP 或 HTTPS 地址，不要附带凭据、查询参数或锚点。");
    }
  }
  if (name === "category" && value.includes(",")) fail(control, "分类不能包含逗号。");
  if (control.hasAttribute("data-numbers")) {
    const parts = split(value);
    if (parts.some(part => !/^\d+$/.test(part) || Number(part) < 1 || !Number.isSafeInteger(Number(part))) ||
        new Set(parts.map(Number)).size !== parts.length || !parts.length) {
      fail(control, "请用逗号分隔不重复的正整数。");
    }
    if (name === "seasons" && (parts.length > 100 || parts.some(n => Number(n) > 9999))) {
      fail(control, "最多填写 100 个季号，每个季号在 1 到 9999 之间。");
    }
  }
}

function credentials(status, box, scope, labels) {
  let managed = false;
  let saved = false;
  for (const [key, title] of Object.entries(labels)) {
    const name = scope + "." + key;
    const external = status.managed?.includes(name);
    const present = status.configured?.includes(name);
    managed ||= external;
    saved ||= present;
    const hint = external ? "由部署管理" : present ? "已配置，留空保留" : "未配置";
    const control = input(key, "password", hint);
    control.disabled = !!external;
    box.append(element("label", "", title, control));
  }
  if (scope === "metadata" && (managed || saved)) {
    $("#metadata summary span").textContent = managed ? "TMDB · 由部署管理" : "TMDB · 已配置";
  }
  if (saved && managed) box.append(element("p", "hint", "部分凭据由部署管理。需撤销整组授权时，请先移除部署中的凭据。"));
  if (!saved || managed) return;
  const revoke = check("revoke", "撤销此处保存的凭据");
  revoke.classList.add("revoke");
  box.append(revoke);
  $("input", revoke).oninput = event => {
    for (const control of box.querySelectorAll('input[type="password"]')) {
      control.value = "";
      control.disabled = event.target.checked;
    }
  };
}

export function driveDestination({ provider, destination }) {
  if (provider === "baidu") return destination || "/apps/bdpan";
  if (destination === "0") return "根目录（0）";
  return destination ? "FID " + destination : "尚未选择目录";
}

function driveEditor(box, original, onChange, authorize) {
  const id = field(box, "id");
  const provider = field(box, "provider");
  const official = field(box, "official");
  const root = field(box, "root");
  const destination = field(box, "destination");
  const info = element("p", "hint");
  const message = element("p", "hint");
  message.setAttribute("role", "status");
  if (original) driveBindings.set(box, original);
  const useRoot = button("选用根目录（0）", () => {
    destination.value = "0";
    destination.dispatchEvent(new Event("input", { bubbles: true }));
  }, "link");
  const login = button(original ? "重新授权" : "开始授权", () => start("login"), "primary");
  const probe = button("检查授权", () => start("probe"));
  const code = button("已有夸克授权码", () => start("code"), "link");
  const clear = button("撤销本页绑定", () => {
    driveBindings.delete(box);
    update();
    message.textContent = "已移除本页绑定。如需撤销网盘权限，请在网盘端操作。";
    onChange();
  }, "link");
  const actions = element("div", "actions", login, probe, code, clear);
  box.append(useRoot, info, actions, message, check("disabled", "停用此网盘"));
  field(box, "disabled").checked = !!original?.disabled;

  function start(operation) {
    authorize(() => {
      validate(id);
      for (const other of $("#drives").querySelectorAll('[name="id"]')) {
        if (other !== id && other.value === id.value) fail(id, "网盘实例 ID 已使用。请为新账号填写其他 ID。");
      }
      validate(destination);
      const target = { id: id.value, provider: provider.value, destination: destination.value };
      return {
        target, operation, account: original?.account,
        bind(account) {
          const binding = { ...target, official: true, account };
          if (!box.isConnected || !sameDrive(binding, values(box))) return false;
          driveBindings.set(box, binding);
          update();
          message.textContent = original ? "原账号授权已核验。转存和下载能力请在第 4 步测试。" :
            "账号已核验。请在第 4 步测试并应用，再使用这个网盘。";
          onChange();
          return true;
        },
        cancel() { message.textContent = "已退出本次操作，未更改已有绑定。"; }
      };
    });
  }

  function update() {
    const quark = provider.value === "quark";
    const directoryOnly = provider.value === "aliyun";
    if (directoryOnly) official.checked = false;
    const usingTool = official.checked;
    const bound = !original && driveBindings.has(box);
    show(official.parentNode, !directoryOnly);
    show(root.parentNode, !usingTool || !!original?.root);
    show(destination.parentNode, usingTool);
    destination.parentNode.firstChild.textContent = quark ? "夸克目录 FID" : "百度应用目录";
    destination.placeholder = quark ? "填写目标文件夹的 FID" : "默认 /apps/bdpan";
    destination.required = quark;
    useRoot.hidden = !usingTool || !quark || !!original || destination.value === "0";
    actions.hidden = message.hidden = !usingTool;
    login.hidden = probe.hidden = !usingTool || bound;
    code.hidden = !quark || bound;
    clear.hidden = !bound;
    info.textContent = usingTool ?
      (quark ? "服务需要 Node.js 和夸克工具。请选择根目录或指定文件夹。" :
        "服务需要百度工具、Bash 和 Python 3 或 Node.js。只允许 /apps/bdpan 或其子目录。") +
      "官方工具在服务的私有目录保存登录状态。停用不会撤销网盘权限。" :
      (directoryOnly ? "阿里云盘仅支持目录交接。" : "") + "请为每个账号使用独立的交接目录。只接收完成文件，保留原件。";
    message.textContent = original ? "已保存账号绑定。可检查授权，失效后用原账号重新授权。" :
      "如果已在此服务上登录，可直接检查授权。";
  }
  update();
  if (original) return;
  for (const control of [id, provider, official, destination]) {
    control.oninput = () => {
      if (control === provider) destination.value = "";
      const removed = driveBindings.delete(box);
      update();
      if (removed) message.textContent = "实例或目录已变化，请重新核验账号。";
    };
  }
}

function instance(status, kind, original, onChange, authorize) {
  const item = original || {};
  const box = element("div", "instance");
  const title = element("strong", "");
  const head = element("div", "row", title);
  const body = element("div", "grid");
  box.append(head, body);
  const add = (title, control, required = false) => {
    control.required = required;
    body.append(element("label", "", title, control));
    return control;
  };
  const lock = control => {
    if (original) control.readOnly = true;
    return control;
  };
  const id = lock(add("实例 ID", input("id", "text", "例如 home"), true));
  id.setAttribute("data-id", "");
  add("显示名称", input("name", "text", "可选"));
  let service;
  const address = () => add("服务地址", input("url", "url", "https://service.example"), true);
  const auth = element("div", "credentials");
  const note = element("p", "hint");
  const defaults = element("div", "row");
  const type = (key, choices) => {
    service = add(key === "driver" ? "类型" : "网盘", options(key, Object.fromEntries(choices.map(k => [k, drivers[k]]))));
    service.disabled = !!original;
  };

  if (kind === "cms") {
    address();
    add("Referer", input("referer", "url", "可选，填写完整地址"));
    box.append(check("disabled", "停用此片源"));
  }
  if (kind === "downloaders") {
    type("driver", ["fnos", "qbittorrent", "transmission"]);
    if (!original) {
      service.add(new Option("请选择下载器", "", true, true), 0);
      service.required = true;
    }
    lock(address());
    add("下载目录", input("save_path", "text", "/incoming"), true).setAttribute("data-path", "");
    const category = add("分类", input("category"), true);
    category.value = "reelkeeper";
    credentials(status, auth, kind + "." + (item.id || ""), { username: "用户名", password: "密码" });
    const radio = input("default", "radio");
    radio.checked = !!original && status.draft.default_downloader_id === item.id;
    defaults.append(element("label", "check", radio, "设为默认"), check("drain", "只处理旧任务"));
    if (original && item.driver !== "fnos") {
      const again = element("input", "");
      again.type = "checkbox";
      again.setAttribute("data-recheck", "");
      defaults.append(element("label", "check", again, "重新核对并保存连接和挂载结果"));
    }
    box.append(note, auth, defaults);
  }
  if (kind === "indexers") {
    type("driver", ["prowlarr", "torznab"]);
    lock(address());
    add("索引器编号", input("indexer_ids", "text", "用逗号分隔，留空不限")).setAttribute("data-numbers", "");
    credentials(status, auth, kind + "." + (item.id || ""), { api_key: "API 密钥" });
    box.append(auth, check("disabled", "停用此索引器"));
  }
  if (kind === "drives") {
    type("provider", ["quark", "baidu", "aliyun"]);
    const mode = check("official", "使用官方工具转存和下载");
    $("input", mode).disabled = !!original;
    body.append(mode);
    lock(add("交接目录", input("root", "text", "/incoming/cloud"), true)).setAttribute("data-path", "");
    lock(add("转存目录", input("destination")));
  }

  populate(box, item);
  if (kind === "downloaders") {
    for (const [name, label] of [["save_path", "下载目录"], ["category", "分类"]]) {
      if (!status.managed?.includes("downloaders." + name)) continue;
      const control = field(box, name);
      control.value = status.download_overrides?.[name] || "";
      managedField(control, label);
      control.setAttribute("data-managed-target", "");
    }
  }
  if (kind === "drives") driveEditor(box, original, onChange, authorize);
  function update() {
    const driver = service?.value;
    title.textContent = (original ? item.name || item.id : "新增") + " · " + (drivers[driver] || groups[kind]);
    if (kind === "downloaders") {
      const fnos = driver === "fnos";
      id.parentNode.firstChild.textContent = fnos ? "已授权的 fnos-cli Profile（实例 ID）" : "实例 ID";
      show(auth, !!driver && !fnos);
      show(field(box, "url").parentNode, !!driver && (!fnos || !!item.url));
      if (!driver) {
        note.textContent = "按实际安装的下载器选择类型。";
      } else if (fnos) {
        note.textContent = "飞牛下载目前只有只读权限。请先在飞牛完成下载，再交接文件。设为默认也不会自动接单。";
      } else {
        note.textContent = (status.verified?.includes(item.id) ? "上次保存时已核对连接和挂载。" : "连接或挂载待核对。") +
          "下载器和 ReelKeeper 需使用相同的绝对路径。";
      }
      const radio = $('input[type="radio"]', defaults);
      radio.disabled = field(box, "drain").checked;
      if (radio.disabled) radio.checked = false;
      const again = $("[data-recheck]", defaults);
      if (again) {
        again.disabled = radio.disabled;
        if (again.disabled) again.checked = false;
      }
    }
    if (kind === "indexers") show(field(box, "indexer_ids").parentNode, driver === "prowlarr");
  }
  if (!original) {
    head.append(button("移除", () => {
      box.remove();
      onChange();
    }, "link"));
  }
  box.addEventListener("change", update);
  update();
  return box;
}

// Match inventory.add in tools/pansou. Upstream names stay in this page.
export async function panSouNames(text) {
  const line = /^(ENABLED_PLUGINS|CHANNELS)\s*=\s*(.+)$/i.exec(text.trim());
  if (!line || text.length > 16384) return null;
  const kind = line[1].toUpperCase() === "CHANNELS" ? "tg" : "plugin";
  const names = [...new Set(line[2].toLowerCase().split(",").map(s => s.trim()))];
  if (names.length > 256 || names.some(name => !/^[a-z0-9_-]+$/.test(name))) return null;
  const encoder = new TextEncoder();
  const entries = await Promise.all(names.map(async name => {
    const hash = await crypto.subtle.digest("SHA-256", encoder.encode(kind + ":" + name));
    const id = Array.from(new Uint8Array(hash, 0, 8), n => n.toString(16).padStart(2, "0")).join("");
    return [kind + ":" + id, name];
  }));
  const sources = new Map(entries);
  return sources.size === names.length ? sources : null;
}

export function sourceFilter(text, sources, blocked, names) {
  const ids = names ? [...names.keys()] : [...new Set(split(text.toLowerCase()))];
  const batch = !!names || ids.length > 1;
  const matches = sources.filter(({ id }) => batch ? ids.includes(id) : id.includes(ids[0] || ""));
  const missing = batch ? ids.length - matches.length : 0;
  const excluded = matches.filter(s => !s.selectable || blocked.has(s.id)).length;
  return { matches, missing, excluded, batch, complete: batch && ids.length > 0 && !missing && !excluded };
}

function searchEditor(status, onChange) {
  const features = { search: "资源搜索", magnet: "磁链线索", direct: "已有分享", titles: "仅标题" };
  const policies = {
    anonymous: "匿名", guest_session: "访客会话", login: "需要登录", challenge: "需要验证",
    duplicate: "重复来源", protected_links: "链接受保护"
  };
  const { approved, disabled } = status.draft.search_permissions || {};
  const allowed = new Set(approved);
  const blocked = new Set(disabled);
  const current = new Set([...allowed].filter(id => !blocked.has(id)));
  const list = $("#source-list");
  const enabled = field($("#search"), "builtin_search");
  const approval = $("#approval input");
  enabled.checked = status.draft.builtin_search;
  const rows = (status.search_sources || []).map(source => {
    const { id, feature, policy, methods, selectable } = source;
    const toggle = input("", "checkbox");
    toggle.checked = selectable && current.has(id);
    toggle.disabled = !selectable;
    const details = [features[feature] || feature, policies[policy] || policy, methods.toUpperCase()].filter(Boolean);
    const state = element("span", "hint");
    const label = element("strong", "", id);
    const row = element("label", "source", toggle, element("span", "", label,
      element("small", "", details.join(" · "))), state);
    list.append(row);
    return { id, toggle, state, row, selectable, label };
  });
  if (!rows.length) list.append(element("p", "hint", "暂无可用清单，请检查内置搜索组件。"));
  const query = $("#filter");
  let names, note = "";
  function filter() {
    const { matches, missing, excluded, batch, complete } = sourceFilter(query.value, rows, blocked, names);
    const chosen = $("#selected").checked;
    let count = 0;
    let visible = 0;
    let newPermission = false;
    for (const entry of rows) {
      const { id, toggle, row, state, label } = entry;
      label.textContent = names?.has(id) ? names.get(id) + " · " + id : id;
      row.hidden = !matches.includes(entry) || chosen && !toggle.checked;
      if (!row.hidden) visible++;
      if (toggle.checked) count++;
      if (toggle.checked && !current.has(id)) newPermission = true;
      state.textContent = toggle.disabled ? "不可选" : toggle.checked ? "已选" : blocked.has(id) || allowed.has(id) ? "停用" : "";
    }
    $("#selection").textContent = note || "显示 " + visible + " 项 · 已选 " + count + " 项" +
      (batch && missing ? " · " + missing + " 项未找到" : "") +
      (batch && excluded ? " · " + excluded + " 项受限或已停用" : "");
    $("#source-batch").hidden = chosen || !complete;
    for (const [selector, value] of [["#choose-sources", true], ["#clear-sources", false]]) {
      const action = $(selector);
      action.disabled = chosen || !complete || matches.every(({ toggle }) => toggle.checked === value);
      action.onclick = () => {
        for (const { toggle } of matches) toggle.checked = value;
        approval.checked = false;
        filter();
        onChange();
      };
    }
    $("#search summary span").textContent = enabled.checked ? "已选 " + count + " 项" : "搜索已关闭";
    $("#approval").hidden = !newPermission && !(enabled.checked && !status.draft.builtin_search && count);
  }
  query.oninput = async () => {
    const text = query.value;
    note = "";
    names = null;
    if (!text.includes("=")) return filter();
    names = new Map();
    note = "正在本地匹配…";
    filter();
    let result;
    try {
      result = await panSouNames(text);
    } catch {
      if (query.value !== text || !query.isConnected) return;
      note = "浏览器无法匹配名称，请改用完整 ID。";
      return filter();
    }
    if (query.value !== text || !query.isConnected) return;
    if (result) names = result;
    note = result ? "" : "每次只粘贴一行插件或频道名称，用英文逗号隔开。";
    filter();
  };
  for (const node of [$("#selected"), list, enabled]) {
    node.oninput = () => {
      if (node === list || node === enabled) approval.checked = false;
      filter();
    };
  }
  filter();
  return (draft, validateInput) => {
    const next = new Set(allowed);
    const off = new Set(blocked);
    let changed = false;
    for (const { id, toggle } of rows) {
      if (toggle.disabled || toggle.checked === current.has(id)) continue;
      changed = true;
      if (toggle.checked) {
        next.add(id);
        off.delete(id);
      } else {
        next.delete(id);
        off.add(id);
      }
    }
    if (changed) draft.search_permissions = { approved: [...next], disabled: [...off] };
    if (enabled.checked !== !!status.draft.builtin_search) draft.builtin_search = enabled.checked;
    if (!validateInput || !changed && draft.builtin_search === undefined) return;
    if (enabled.checked && !rows.some(row => row.toggle.checked)) {
      fail(enabled, "请核对并勾选至少一个可用来源，或关闭内置搜索。");
    }
    if (!$("#approval").hidden && !approval.checked) fail(approval, "启用前请逐项核对所选来源，确认访问权限。");
  };
}

function setupSaving(saving) {
  const box = $("#saving");
  const qualities = {
    "2160p": ["4k", "uhd"], "1080p": ["1080i", "fhd"], "720p": ["720i", "hd"], "480p": ["sd"]
  };
  for (const name of ["preferred", "minimum"]) {
    const select = field(box, name);
    const saved = saving[name];
    for (const [resolution, aliases] of Object.entries(qualities)) {
      const same = saved && [resolution, ...aliases].includes(saved.toLowerCase());
      select.add(new Option(resolution === "2160p" ? "4K（2160p）" : resolution, same ? saved : resolution));
    }
  }
  populate(box, { ...saving, preferred: saving.preferred || "2160p", minimum: saving.minimum || "1080p" });
  function update() {
    const follow = field(box, "follow").checked;
    const auto = follow || field(box, "intent").checked;
    const kinds = field(box, "kinds");
    show($("#follow-options"), follow);
    show($("#save-options"), auto || field(box, "manual").checked);
    show($("#skip"), kinds.value.includes(","));
    const enabled = field($("#schedule"), "enabled").checked;
    $("#schedule-hint").textContent = auto && !enabled ?
      "自动保存依赖后台检查。未开启时，请在运行状态里核对部署是否已提供定时任务。" :
      "关闭设置面板不会中断后台检查。运行状态以服务实际使用的间隔为准。";
  }
  box.onchange = update;
  $("#schedule").onchange = update;
  update();
}

function managedField(control, title) {
  control.readOnly = true;
  const label = control.parentElement;
  label.firstChild.textContent = title + " · 由部署管理";
  if (!control.value) {
    control.placeholder = "未读取到有效值";
    label.after(element("p", "issue", "未读取到有效的部署值，请核对部署设置后刷新。"));
  }
}

export function editor(status, onChange, authorize) {
  const saved = status.draft;
  const managed = status.managed || [];
  const readSearch = searchEditor(status, onChange);
  const media = field($("#media"), "media_root");
  const playback = field($("#playback"), "serve_url");
  for (const control of [media, playback]) {
    control.value = saved[control.name] || "";
    if (!managed.includes(control.name)) continue;
    managedField(control, groups[control.name]);
    const summary = $("summary span", control.closest("details"));
    summary.textContent = (control === playback ? "地址" : "") + "由部署管理";
    if (!control.value) summary.textContent += " · 待修正";
  }
  $("#watch").checked = !!(saved.serve_url || saved.cms?.length);
  $("#keep").checked = !!(saved.downloaders?.length || saved.drives?.length || saved.indexers?.length ||
    saved.builtin_search || status.legacy_bt || saved.saving?.kinds?.length);
  if (!media.readOnly) {
    media.oninput = () => { $("#media summary span").textContent = media.value ? "已填写" : "展开填写"; };
    media.oninput();
  }
  function purposes() {
    $("#playback").open = $("#watch").checked && !saved.serve_url;
    if (!media.value) $("#media").open = $("#watch").checked || $("#keep").checked;
    $("#local-help").hidden = !$("#keep").checked;
    $("#purpose-help").hidden = $("#keep").checked || $("#watch").checked;
  }
  $("#watch").oninput = $("#keep").oninput = purposes;
  purposes();
  credentials(status, $("#metadata .credentials"), "metadata", { api_key: "TMDB API 密钥" });
  credentials(status, $("#library .credentials"), "library", {
    token: "登录令牌", salt: "签名盐值（Salt）", api_key: "签名 API 密钥"
  });
  const initial = new Map();
  for (const key of ["metadata", "library", "schedule", "saving"]) {
    const box = $("#" + key);
    if (key === "saving") setupSaving(saved.saving || {});
    else populate(box, saved[key] || {});
    if (key !== "schedule") initial.set(box, JSON.stringify(values(box)));
  }
  const base = field($("#library"), "base");
  if (managed.includes("library.base") || saved.library?.base && managed.some(key => key.startsWith("library."))) {
    managedField(base, "飞牛影视地址");
  }
  const scan = field($("#library"), "scan_library");
  const revoke = field($("#library"), "revoke");
  function scanSummary() {
    scan.disabled = !!revoke?.checked;
    const active = scan.value && !scan.disabled;
    $("#library-scan summary span").textContent = active ? "已指定库" : "关闭";
    const sync = field($("#library"), "sync").checked && !revoke?.checked;
    $("#library summary span").textContent = active ? (sync ? "同步与入库扫描" : "入库后扫描") :
      sync ? "已设置同步" : saved.library ? "未开启同步" : "同步收藏与观看状态";
  }
  let scanTarget = { base: base.value, guid: scan.value };
  scan.oninput = () => {
    scanTarget = { base: base.value, guid: scan.value };
    scanSummary();
  };
  field($("#library"), "sync").oninput = scanSummary;
  revoke?.addEventListener("input", scanSummary);
  base.oninput = () => {
    if (!scanTarget.base) return;
    scan.value = base.value === scanTarget.base ? scanTarget.guid : "";
    scanSummary();
  };
  scanSummary();
  if (status.legacy_bt) {
    $("#legacy").hidden = false;
    $("#legacy p").textContent = "检测到 " + status.legacy_bt + " 组旧版配置。请停服后使用 rk db preflight 核对旧任务，再按升级指南用 rk db maintenance 备份并升级副本。";
    $("#devices").hidden = $("#catalogs").hidden = true;
  }
  const lists = ["cms", "downloaders", "indexers", "drives"];
  for (const key of lists) {
    const list = $("#" + key);
    const rows = saved[key] || [];
    const summary = $("summary span", list.closest("details"));
    function count() {
      summary.textContent = list.querySelectorAll(".instance").length + " 个实例";
    }
    const add = button("添加" + groups[key], () => {
      const box = instance(status, key, null, changed, authorize);
      list.insertBefore(box, add);
      changed();
      field(box, "id").focus();
    }, "add");
    function changed() {
      count();
      onChange();
    }
    for (const row of rows) {
      const box = instance(status, key, row, changed, authorize);
      list.append(box);
      initial.set(box, JSON.stringify(values(box)));
    }
    list.append(add);
    if (rows.length) count();
  }
  return (validateInput = false) => {
    const draft = {};
    for (const control of [media, playback]) {
      if (control.readOnly || control.value === (saved[control.name] || "")) continue;
      if (validateInput) {
        if (!control.value) fail(control, "请填写新值，或撤销更改以保留原值。");
        validate(control);
      }
      draft[control.name] = control.value;
    }
    for (const key of ["metadata", "library", "saving", "schedule"]) {
      const box = $("#" + key);
      const data = values(box);
      if (key === "schedule") {
        for (const name of Object.keys(data)) {
          if (name !== "enabled" && data[name] === saved.schedule?.[name]) delete data[name];
        }
        if (Object.keys(data).length === 1 && data.enabled === !!saved.schedule?.enabled) continue;
      } else if (initial.get(box) === JSON.stringify(data)) continue;
      if (key === "library" && data.revoke) {
        data.sync = false;
        data.base = saved.library?.base || "";
        data.scan_library = "";
      }
      draft[key] = data;
      if (!validateInput || data.revoke) continue;
      for (const control of fields(box)) validate(control);
      if (key === "saving" && (data.manual || data.intent || data.follow)) {
        if (!data.kinds.length) fail(field(box, "kinds"), "请选择至少一个保存渠道。");
        if (field(box, "preferred").selectedIndex > field(box, "minimum").selectedIndex) {
          fail(field(box, "preferred"), "优先画质不能低于最低画质。");
        }
        if (data.follow && !data.seasons.length) fail(field(box, "seasons"), "请指定跟随的季号。");
        if (data.follow && !(draft.library || saved.library)?.sync) {
          fail(field($("#library"), "sync"), "请先授权飞牛影视并勾选同步收藏，或关闭跟随。");
        }
      }
    }
    for (const key of lists) {
      const seen = new Set();
      for (const box of $("#" + key).querySelectorAll(".instance")) {
        const data = values(box);
        if (validateInput && seen.has(data.id)) fail(field(box, "id"), "实例 ID 不能重复。");
        seen.add(data.id);
        if (initial.get(box) === JSON.stringify(data) && !$("[data-recheck]:checked", box)) continue;
        if (validateInput) for (const control of fields(box)) validate(control);
        if (validateInput && data.official && !data.account) {
          fail(field(box, "destination"), "请先为这个网盘授权或检查已有授权。");
        }
        if (data.indexer_ids) {
          const prior = saved.indexers?.find(row => row.id === data.id)?.indexer_ids || [];
          if (String(prior) === String(data.indexer_ids)) delete data.indexer_ids;
        }
        (draft[key] ||= []).push(data);
      }
    }
    const chosen = $('#downloaders input[type="radio"]:checked');
    const selected = chosen && field(chosen.closest(".instance"), "id").value;
    if (selected !== (saved.default_downloader_id || null)) draft.default_downloader_id = selected || "";
    if (validateInput && !selected && $("#downloaders .instance")) {
      fail($('#downloaders input[type="radio"]:enabled') || field($("#downloaders"), "drain"),
        "请选择默认下载器。仅处理旧任务的实例不能作为默认值。");
    }
    readSearch(draft, validateInput);
    return draft;
  };
}
