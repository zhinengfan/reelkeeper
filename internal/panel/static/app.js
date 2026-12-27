import { $, button, editor, element, FieldError, groups } from "./editor.js";
import { changes, enabledStages, favoriteSummary, matchReview, previewReport, reason, runtime, showChecks, waitingForApply } from "./report.js";
import { driveDialog } from "./drive.js";

const workspace = $("#workspace");
const modal = $("#modal");
const start = $("#start");
const busy = $("#busy");
const code = $("#code");
const drive = driveDialog(request, change, expired);
const narrow = window.matchMedia("(max-width: 920px)");
let csrf, idle, status, readDraft, step;

function layout() {
  if (status) $(narrow.matches ? "#mobile-session" : "aside").append($(".side-note"));
}
narrow.onchange = layout;

function clearDialog() {
  modal.close();
  $("#dialog-body").replaceChildren();
  $("#consent input").checked = false;
  $("#consent").hidden = true;
  $("#confirm").onclick = null;
}

function disconnect() {
  drive.close();
  clearTimeout(idle);
  csrf = status = readDraft = null;
  code.value = "";
  clearDialog();
  workspace.replaceChildren();
  workspace.hidden = $("#session").hidden = true;
}

function access(title, message = "", retry = "") {
  disconnect();
  start.hidden = false;
  $("#welcome").textContent = title;
  $("#access-message").textContent = message;
  $("#instructions").hidden = false;
  $("#pair").hidden = !!retry;
  $("#retry").hidden = !retry;
  $("#retry").textContent = retry;
  $("#copy").textContent = "复制命令";
  if (!retry) code.focus();
}

function expired() {
  access("请重新配对", "会话已失效，未提交的草稿已清除。请在终端重新打开面板。");
}

function notice(text = "", style = "error") {
  const node = $("#notice");
  node.hidden = !text;
  node.textContent = text;
  node.className = style;
  if (text) node.scrollIntoView({ block: "nearest" });
}

function dialog(title, content, label, action, consent) {
  $("#dialog-title").textContent = title;
  const body = $("#dialog-body");
  body.replaceChildren(content);
  const confirm = $("#confirm");
  confirm.disabled = !!consent;
  if (consent) {
    $("#consent span").textContent = consent;
    $("#consent").hidden = false;
  }
  confirm.textContent = label;
  confirm.onclick = () => {
    clearDialog();
    action();
  };
  modal.showModal();
  body.scrollTop = 0;
}
$("#cancel").onclick = clearDialog;
$("#consent input").onchange = event => { $("#confirm").disabled = !event.target.checked; };
modal.oncancel = clearDialog;

async function request(path, data, controller = new AbortController()) {
  const options = { cache: "no-store", credentials: "same-origin", mode: "same-origin", redirect: "error" };
  if (data) {
    options.method = "POST";
    options.headers = { "Content-Type": "application/json" };
    if (csrf) options.headers["X-CSRF-Token"] = csrf;
    options.body = JSON.stringify(data);
  }
  const timeout = setTimeout(() => controller.abort(), 55000);
  clearTimeout(idle);
  try {
    const response = await fetch("/api/" + path, { ...options, signal: controller.signal });
    if (!response.ok) throw response;
    const result = await response.json();
    if (path === "status") csrf = response.headers.get("X-CSRF-Token");
    if (path === "pair") csrf = result.csrf;
    return result;
  } finally {
    clearTimeout(timeout);
    clearTimeout(idle);
    if (csrf) idle = setTimeout(expired, 15 * 60 * 1000);
  }
}

function loading(text) {
  busy.hidden = !text;
  busy.textContent = text;
  start.inert = workspace.inert = $("#session").inert = !!text;
}

async function conflict() {
  const current = await request("status");
  const changed = Object.keys(groups).filter(key =>
    JSON.stringify(status.draft[key]) !== JSON.stringify(current.draft[key]));
  const message = changed.length ? "其他人已修改" + changed.map(key => groups[key]).join("、") + "。" :
    "配置版本、收藏范围或上次请求的状态已变化。";
  const body = element("div", "", element("p", "", message + "旧草稿不会覆盖新设置。凭据内容不会显示。"));
  if (changed.length) {
    body.append(element("h3", "", "服务当前值"));
    const remote = Object.fromEntries(changed.filter(k => current.draft[k] != null).map(k => [k, current.draft[k]]));
    changes(body, remote);
  }
  if (dirty()) {
    body.append(element("h3", "", "本页草稿"));
    changes(body, readDraft());
  }
  notice("配置已变化。请核对后刷新状态，重新编辑。");
  dialog("需要核对最新设置", body, "放弃草稿并刷新", refresh);
}

async function perform(path, label, action) {
  if (!busy.hidden) return;
  loading(label);
  try {
    await action();
  } catch (error) {
    if (error.status !== 409) loading("");
    if (error.status === 401) {
      if (path === "pair") access("配对未成功", "请检查 8 位配对码是否正确、过期或已使用。");
      else if (!status) access("与这台 NAS 配对");
      else expired();
    } else if (error.status === 403) {
      if (status) notice("服务拒绝了这次操作。请刷新状态，核对授权后重试。");
      else access("无法访问面板", "请使用终端显示的管理入口，并检查受信代理或 HTTPS 设置。", "重新连接");
    } else if (error.status === 429) {
      access("配对次数已达上限", "请重新运行下方命令，使用新的配对码。", "重新配对");
    } else if (error.status === 409) {
      try {
        await conflict();
      } catch (err) {
        if (err.status === 401 || err.status === 403) expired();
        else notice("发生冲突，暂时无法读取最新设置。请检查连接后刷新状态。");
      }
    } else if (error.status === 413) {
      notice("本次内容过多，请减少单次更改或检查凭据长度。");
    } else if (path === "apply" && error.status !== 400) {
      access("应用结果尚未确认", "请重新读取状态后核对改动。系统不会自动再次提交。", "读取当前状态");
    } else if (path === "close") {
      access("关闭结果尚未确认", "请在终端运行 rk panel status 核对。仍在监听时可运行 rk panel close。", "重新连接");
    } else if (!status) {
      access("无法读取面板", "请检查管理端口和网络，确认终端中的入口仍然有效。", "重新连接");
    } else {
      notice(error.status === 400 ? "请求无效。请核对输入并重新预览。" :
        "未收到有效回复。请检查连接，面板可能已因空闲关闭。草稿暂留在本页。");
    }
  } finally {
    loading("");
  }
}

function dirty() {
  return readDraft && Object.keys(readDraft()).length > 0;
}

function testScope(draft) {
  const save = $("#keep").checked;
  const follow = $("#saving [name=follow]").checked;
  return {
    playback: $("#watch").checked,
    save,
    library: !draft.library?.revoke && (!!draft.library || $("#library").open || (save && follow)),
    metadata: !draft.metadata?.revoke && (!!draft.metadata || $("#metadata").open)
  };
}

function showTestScope() {
  const scope = testScope(readDraft());
  const names = ["快照目录"];
  if (scope.playback || scope.save) names.push("媒体目录");
  if (scope.playback) names.push("在线播放");
  if (scope.save) names.push("本地保存");
  if (scope.library) names.push("飞牛影视");
  if (scope.metadata) names.push("TMDB");
  $("#test-scope").textContent = "本次将检查" + names.join("、") + "。";
  $("#write-scope").textContent = "本次允许在专用目录创建并清理测试文件，检查" +
    (scope.save ? "硬链接、锁和扩展属性" : "锁和扩展属性");
}

function updatePending() {
  const draft = readDraft();
  const keys = Object.keys(draft);
  $("#reset").disabled = $("#preview").disabled = !keys.length;
  $("#pending").textContent = keys.length ? "待应用 · " + keys.map(key => groups[key]).join("、") : "没有待应用的更改。可以直接测试已保存的设置。";
  if ($("#check-now")) $("#check-now").disabled = !!keys.length;
  const lib = draft.library;
  if (lib?.sync && status.draft.saving?.follow && draft.saving?.follow !== false &&
      (lib.token || lib.salt || lib.api_key || lib.base !== status.draft.library?.base)) {
    $("#pending").append(element("p", "hint", "预览时将连接飞牛影视，核对账号并读取收藏列表。"));
  }
  if ($("#takeover")) $("#takeover").disabled = !!keys.length;
  if ($("#favorite-choice")) $("#favorite-choice").disabled = !!keys.length;
  if ($("#favorites-hint")) $("#favorites-hint").hidden = !keys.length;
}

function go(index) {
  step = index;
  if (step === 3) showTestScope();
  workspace.querySelectorAll("#editor > section").forEach((box, i) => { box.hidden = i !== index; });
  workspace.querySelectorAll("nav button").forEach((node, i) => {
    if (i === index) node.setAttribute("aria-current", "step");
    else node.removeAttribute("aria-current");
  });
  $("#back").hidden = index === 0;
  $("#next").hidden = index === 3;
  $("#next").textContent = index === 2 ? "前往测试" : "下一步";
  window.scrollTo(0, 0);
  $("#editor > section:not([hidden]) h1").focus({ preventScroll: true });
}

function focusControl(control) {
  const sections = [...workspace.querySelectorAll("#editor > section")];
  go(sections.indexOf(control.closest("section")));
  for (let parent = control.parentElement; parent; parent = parent.parentElement) {
    if (parent.tagName === "DETAILS") parent.open = true;
  }
  control.scrollIntoView({ block: "center" });
  control.focus({ preventScroll: true });
}

function mount(data, index) {
  status = data;
  start.hidden = true;
  workspace.hidden = $("#session").hidden = false;
  workspace.replaceChildren($("#wizard").content.cloneNode(true));
  workspace.querySelectorAll("nav button").forEach((node, i) => { node.onclick = () => go(i); });
  $("#back").onclick = () => go(step - 1);
  $("#next").onclick = () => go(step + 1);
  $("#go-library").onclick = () => focusControl($('#library [name="base"]'));
  $("#refresh").onclick = () => discard("刷新状态", refresh);
  $("#reset").onclick = () => discard("撤销更改", () => mount(status, step));
  $("#test").onclick = () => checkDraft(true);
  $("#preview").onclick = () => checkDraft(false);
  runtime(data);
  if (!data.reason && data.revision === data.running_revision && enabledStages(data).length) {
    const action = button("立即检查", checkNow);
    action.id = "check-now";
    $("#running").append(action);
  }
  layout();
  const favorites = $("#favorites");
  favorites.append(element("h2", "", "收藏跟随"));
  favoriteSummary(favorites, data.favorites, matchFavorite);
  if (data.favorites?.takeover) {
    const action = button("预览接管原有收藏", takeover);
    action.id = "takeover";
    favorites.append(action);
  }
  if ($("#favorite-choice") || $("#takeover")) {
    const help = element("p", "hint", "请先应用或撤销本页更改，再单独确认收藏匹配或接管。");
    help.id = "favorites-hint";
    favorites.append(help);
  }
  const changed = () => {
    $("#test-paths").checked = false;
    $("#checks").replaceChildren();
    if (!data.reason) notice();
    updatePending();
  };
  readDraft = editor(data, changed, read => {
    const binding = checked(read);
    if (binding) drive.open(binding);
  });
  $("#editor").onchange = event => {
    if (!event.target.closest("#favorites") && !["selected", "test-paths"].includes(event.target.id) &&
        event.target.matches("select, [type=checkbox], [type=radio]")) changed();
  };
  $("#editor").oninput = event => {
    if (event.target.matches('input:not([type=checkbox], [type=radio], [type=search])')) changed();
  };
  updatePending();
  go(index);
  if (data.reason) notice(reason(data.reason));
}

function discard(label, action) {
  if (!dirty()) return action();
  dialog(label, "这会丢弃尚未应用的设置和新输入的凭据。", "确认" + label, action);
}

async function load(index = 0, appliedRevision) {
  let data = await request("status");
  if (appliedRevision) {
    for (const delay of [100, 250, 450, 750, 850]) {
      if (!waitingForApply(data, appliedRevision)) break;
      await new Promise(resolve => setTimeout(resolve, delay));
      data = await request("status");
    }
  }
  if (!data.draft || !data.revision || !csrf) throw new Error("Invalid status");
  loading("");
  mount(data, index);
}

function refresh() {
  return perform("status", "正在读取设置…", () => load(status ? step : 0));
}

function change(draft) {
  return { request_id: crypto.randomUUID(), base_revision: status.revision, draft };
}

function checked(read) {
  try {
    return read();
  } catch (error) {
    if (!(error instanceof FieldError)) throw error;
    const { control, message } = error;
    notice(message);
    focusControl(control);
    control.setCustomValidity(message);
    control.reportValidity();
    control.setCustomValidity("");
  }
}

function checkDraft(test) {
  const draft = checked(() => readDraft(true));
  if (!draft) return;
  go(3);
  notice();
  if (!test) {
    if (!Object.keys(draft).length) return;
    const input = change(draft);
    return perform("preview", "正在核对更改…", async () => {
      const report = await request("preview", input);
      if (report.reason && report.reason !== "review_routes") return notice(reason(report.reason));
      const switching = report.follow_change === "switch_account";
      if (switching && !report.account_review) return notice(reason("review_account"));
      const body = element("div", "");
      previewReport(body, draft, report, status);
      const review = report.reason === "review_routes" || report.changed_rules?.length;
      const consent = [];
      if (review) consent.push("已核对受影响的规则，同意调整保存顺序");
      if (switching) consent.push("同意停止原账号的跟随计划，改为跟随新账号");
      dialog(switching ? "确认更换收藏账号" : "确认这些更改", body, "确认并应用", () => {
        if (review) draft.confirm_routes = true;
        if (switching) draft.confirm_account = report.account_review;
        apply(input);
      }, consent.join("。"));
    });
  }
  draft.test = testScope(draft);
  draft.test.write_paths = $("#test-paths").checked;
  $("#test-paths").checked = false;
  $("#checks").replaceChildren();
  return perform("test", "正在测试连接与环境…", async () => {
    const report = await request("test", change(draft));
    if (report.reason) return notice(reason(report.reason));
    showChecks(report, "本次测试结果");
    $("#checks").scrollIntoView({ block: "nearest" });
  });
}

function checkNow() {
  if (dirty()) return;
  const input = change({ check_now: true });
  return perform("preview", "正在确认已启用的任务…", async () => {
    const report = await request("preview", input);
    if (report.reason) return notice(reason(report.reason));
    const body = element("div", "", element("p", "", "追加一轮检查，按已保存的设置执行以下操作。"),
      element("p", "note", enabledStages(report).join("、")),
      element("p", "hint", "可能访问已授权的服务并执行保存任务。已关闭的阶段不会运行。"));
    dialog("立即检查", body, "确认检查", () => apply(input));
  });
}

function matchFavorite(match) {
  if (dirty()) return;
  const input = change({ match });
  return perform("preview", "正在核对收藏与保存范围…", async () => {
    const report = await request("preview", input);
    if (report.reason) return notice(reason(report.reason));
    const body = matchReview(report.favorites, match);
    if (!body) return notice(reason("favorite_review_required"));
    input.draft.match.confirm = report.favorites.match.confirm;
    dialog("核对收藏匹配", body, "确认匹配", () => apply(input), "我已核对这是同一部剧集");
  });
}

function takeover() {
  if (dirty()) return;
  const input = change({ takeover: status.favorites.takeover });
  return perform("preview", "正在核对原有收藏…", async () => {
    const report = await request("preview", input);
    if (report.reason) return notice(reason(report.reason));
    if (report.favorites?.takeover !== input.draft.takeover) return notice(reason("favorite_review_required"));
    const body = element("div", "");
    favoriteSummary(body, report.favorites);
    body.append(element("p", "", "确认后将重新读取收藏并建立或更新跟随计划。"));
    dialog("接管原有收藏", body, "确认接管", () => apply(input), "同意按上述范围接管原有收藏");
  });
}

function apply(input) {
  return perform("apply", "正在应用并读取状态…", async () => {
    const report = await request("apply", input);
    if (!report.applied) return notice(reason(report.reason));
    const saved = input.draft.check_now ? "已请求后台检查，请稍后刷新状态查看结果。" :
      input.draft.match ? "已确认收藏与剧集的对应关系。" :
      input.draft.takeover ? "已接管原有收藏。" : "更改已保存。";
    disconnect();
    try {
      await load(3, report.revision);
    } catch {
      access(saved, "暂时无法读取新状态，请重新连接核对。", "重新读取");
      return;
    }
    if (report.checks?.length) showChecks(report, "保存时的连接检查");
    notice(saved + (report.reason ? " " + reason(report.reason) : ""), report.reason ? "warning" : "success");
  });
}

$("#copy").onclick = async () => {
  try {
    await navigator.clipboard.writeText("rk panel open");
    $("#copy").textContent = "已复制";
  } catch {
    $("#copy").textContent = "请手动复制";
  }
};
$("#pair").onsubmit = event => {
  event.preventDefault();
  perform("pair", "正在配对…", async () => {
    const attempt = request("pair", { code: code.value });
    code.value = "";
    await attempt;
    await load();
  });
};
code.oninput = () => { code.value = code.value.replace(/[\s-]/g, ""); };
$("#retry").onclick = refresh;
$("#close").onclick = () => discard("关闭面板", () => perform("close", "正在关闭面板…", async () => {
  await request("close", {});
  access("面板已关闭", "管理端口已释放，播放和后台任务继续运行。下次设置时请重新打开。", "重新配对");
}));
$("#origin").textContent = "当前入口 " + location.origin;
window.addEventListener("pagehide", disconnect);
window.addEventListener("pageshow", event => { if (event.persisted) refresh(); });
refresh();
