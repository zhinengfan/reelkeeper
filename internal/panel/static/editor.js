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
  cms: "CMS 片源", downloaders: "BT 下载器", indexers: "BT 索引器", drives: "网盘交接",
  default_downloader_id: "默认下载器", migrate_bt: "迁移旧版 BT", builtin_search: "内置搜索",
  search_permissions: "来源授权", saving: "保存规则", schedule: "后台检查"
};

const idPattern = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$/;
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

function values(box) {
  const row = {};
  for (const control of fields(box)) {
    const { name, value, type } = control;
    if (control.closest("[data-inactive]")) continue;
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

function validate(control) {
  if (control.closest("[data-inactive]") || control.disabled || control.type === "password") return;
  const { name, value, validity } = control;
  if (validity.valueMissing) fail(control, "请填写" + control.closest("label").firstChild.textContent.trim() + "。");
  if (control.type === "number" && !validity.valid) fail(control, "间隔请填 1 到 86400 之间的整数秒。");
  if (!value) return;
  if (value.trim() !== value || new TextEncoder().encode(value).length > 2048 || value.includes("${")) {
    fail(control, "请去掉两端空格或变量引用，内容最多 2048 字节。");
  }
  if (control.hasAttribute("data-id") && !idPattern.test(value)) {
    fail(control, "ID 用字母或数字开头，只含字母、数字、点、下划线和短横线，最多 64 位。");
  }
  if (control.hasAttribute("data-path") && (!value.startsWith("/") || value.split("/").slice(1).some(p => !p || p === "." || p === ".."))) {
    fail(control, "请填绝对目录，例如 /media/library。不要用根目录、相对路径或结尾的斜线。");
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

function instance(status, kind, original, onChange) {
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
    lock(address());
    add("下载目录", input("save_path", "text", "/incoming"), true).setAttribute("data-path", "");
    const category = add("分类", input("category"), true);
    category.value = "reelkeeper";
    credentials(status, auth, kind + "." + (item.id || ""), { username: "用户名", password: "密码" });
    const radio = input("default", "radio");
    radio.checked = !!original && status.draft.default_downloader_id === item.id;
    defaults.append(element("label", "check", radio, "设为默认"), check("drain", "只处理旧任务"));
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
    lock(add("交接目录", input("root", "text", "/incoming/cloud"), true)).setAttribute("data-path", "");
    lock(add("已授权账号 ID", input("account"), true)).setAttribute("data-id", "");
    box.append(check("official", "使用已授权的官方工具"), note, check("disabled", "停用此网盘"));
  }

  populate(box, item);
  function update() {
    const driver = service?.value;
    title.textContent = (original ? item.name || item.id : "新增") + " · " + (driver ? drivers[driver] : "CMS");
    if (kind === "downloaders") {
      const fnos = driver === "fnos";
      id.parentNode.firstChild.textContent = fnos ? "已授权的 fnos-cli Profile（实例 ID）" : "实例 ID";
      show(auth, !fnos);
      show(field(box, "url").parentNode, !fnos || !!item.url);
      if (fnos) {
        note.textContent = "飞牛下载只读检测并交接已完成文件。请先在飞牛完成下载，不会自动接单。";
      } else {
        note.textContent = (status.verified?.includes(item.id) ? "上次保存时已记录连接验证。" : "连接尚未验证。") +
          "下载器和 ReelKeeper 需使用相同的绝对路径。";
      }
      const radio = $('input[type="radio"]', defaults);
      radio.disabled = field(box, "drain").checked;
      if (radio.disabled) radio.checked = false;
    }
    if (kind === "indexers") show(field(box, "indexer_ids").parentNode, driver === "prowlarr");
    if (kind === "drives") {
      const official = field(box, "official");
      show(official.parentNode, driver !== "aliyun" && (!original || !!item.account));
      show(field(box, "account").parentNode, !!item.account || driver !== "aliyun" && official.checked);
      note.textContent = driver === "aliyun" ? "阿里云盘仅支持客户端目录交接。" :
        "使用官方工具需先完成账号授权。未授权时请选择目录交接。";
    }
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

function searchEditor(status) {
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
    const details = [feature, policies[policy] || policy, methods.toUpperCase()].filter(Boolean);
    const state = element("span", "hint");
    const row = element("label", "source", toggle, element("span", "", element("strong", "", id),
      element("small", "", details.join(" · "))), state);
    list.append(row);
    return { id, toggle, state, row };
  });
  if (!rows.length) list.append(element("p", "hint", "暂无可用清单，请检查内置搜索组件。"));
  function filter() {
    const terms = [...new Set(split($("#filter").value.toLowerCase()))];
    const chosen = $("#selected").checked;
    let count = 0;
    let visible = 0;
    let newPermission = false;
    for (const { id, toggle, row, state } of rows) {
      const match = terms.length > 1 ? terms.includes(id.toLowerCase()) : id.toLowerCase().includes(terms[0] || "");
      row.hidden = !match || chosen && !toggle.checked;
      if (!row.hidden) visible++;
      if (toggle.checked) count++;
      if (toggle.checked && !current.has(id)) newPermission = true;
      state.textContent = toggle.disabled ? "不可选" : toggle.checked ? "已选" : blocked.has(id) || allowed.has(id) ? "停用" : "";
    }
    const missing = !chosen && terms.length > 1 ? terms.length - visible : 0;
    $("#selection").textContent = "显示 " + visible + " 项 · 已选 " + count + " 项" +
      (missing > 0 ? " · " + missing + " 项未找到" : "");
    $("#search summary span").textContent = enabled.checked ? "已选 " + count + " 项" : "搜索已关闭";
    $("#approval").hidden = !newPermission && !(enabled.checked && !status.draft.builtin_search && count);
  }
  for (const node of [$("#filter"), $("#selected"), list, enabled]) {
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

export function editor(status, onChange) {
  const saved = status.draft;
  const readSearch = searchEditor(status);
  const media = field($("#media"), "media_root");
  const playback = field($("#playback"), "serve_url");
  media.value = saved.media_root || "";
  playback.value = saved.serve_url || "";
  $("#watch").checked = !!(saved.serve_url || saved.cms?.length);
  $("#keep").checked = !!(saved.downloaders?.length || saved.drives?.length || saved.indexers?.length ||
    saved.builtin_search || status.legacy_bt || saved.saving?.kinds?.length);
  function purposes() {
    $("#playback").open = $("#watch").checked;
    $("#local-help").hidden = !$("#keep").checked;
    $("#purpose-help").hidden = $("#keep").checked || $("#watch").checked;
  }
  $("#watch").oninput = $("#keep").oninput = purposes;
  purposes();
  credentials(status, $("#metadata .credentials"), "metadata", { api_key: "TMDB API 密钥" });
  credentials(status, $("#library .credentials"), "library", {
    token: "登录令牌", salt: "签名盐值（Salt）", api_key: "签名 API 密钥"
  });
  const base = field($("#library"), "base");
  const managed = status.managed || [];
  if (managed.includes("library.base") || saved.library?.base && managed.some(key => key.startsWith("library."))) {
    base.readOnly = true;
    base.parentNode.firstChild.textContent = "飞牛影视地址 · 由部署管理";
  }
  if (saved.library) $("#library summary span").textContent = saved.library.sync ? "已设置同步" : "未开启同步";
  const initial = new Map();
  for (const key of ["metadata", "library", "schedule", "saving"]) {
    const box = $("#" + key);
    if (key === "saving") setupSaving(saved.saving || {});
    else populate(box, saved[key] || {});
    if (key !== "schedule") initial.set(box, JSON.stringify(values(box)));
  }
  if (status.legacy_bt) {
    $("#legacy").hidden = false;
    $("#legacy p").textContent = "检测到 " + status.legacy_bt + " 组旧版配置。请先预览并应用迁移，再分别设置下载器与索引器。";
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
      const box = instance(status, key, null, changed);
      list.insertBefore(box, add);
      changed();
      field(box, "id").focus();
    }, "add");
    function changed() {
      count();
      onChange();
    }
    for (const row of rows) {
      const box = instance(status, key, row, changed);
      list.append(box);
      initial.set(box, JSON.stringify(values(box)));
    }
    list.append(add);
    if (rows.length) count();
  }
  return (validateInput = false) => {
    const draft = {};
    for (const control of [media, playback]) {
      if (control.value === (saved[control.name] || "")) continue;
      if (validateInput) {
        if (!control.value) fail(control, "请填写新值，或撤销更改以保留原值。");
        validate(control);
      }
      draft[control.name] = control.value;
    }
    if (field($("#legacy"), "migrate_bt").checked) draft.migrate_bt = true;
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
        if (initial.get(box) === JSON.stringify(data)) continue;
        if (validateInput) for (const control of fields(box)) validate(control);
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
