import { $, button, driveDestination, drivers, element } from "./editor.js";
import { reason } from "./report.js";

const lifetime = 5 * 60 * 1000;

export function officialURL(provider, raw) {
  const domain = { baidu: "baidu.com", quark: "quark.cn" }[provider];
  if (!domain || typeof raw !== "string" || new TextEncoder().encode(raw).length > 8192 || /[\s\\\x00-\x1f\x7f]/.test(raw)) return;
  const match = /^https:\/\/([a-z0-9.-]+)(?::443)?(?:[/?#]|$)/i.exec(raw);
  if (!match) return;
  const host = match[1].toLowerCase();
  if (host.length > 253 || host !== domain && !host.endsWith("." + domain)) return;
  if (host.split(".").some(label => !/^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(label))) return;
  return raw;
}

export function driveDialog(request, change, expired) {
  const dialog = $("#drive-dialog");
  const step = $("#drive-step");
  const exit = $("#drive-exit");
  let active;

  function close() {
    if (!active) return;
    clearTimeout(active.timer);
    active.controller?.abort();
    active = null;
    step.replaceChildren();
    $("#drive-target").textContent = "";
    dialog.close();
  }
  exit.onclick = dialog.oncancel = () => {
    active?.cancel();
    close();
  };

  function open({ target, operation, account, bind, cancel }) {
    const flow = { cancel };
    active = flow;
    const name = drivers[target.provider];
    $("#drive-title").textContent = name + "授权";
    $("#drive-target").textContent = "实例 " + target.id + " · " + driveDestination(target);
    dialog.showModal();
    $("#drive-body").scrollTop = 0;

    function show(message, ...actions) {
      step.replaceChildren(element("p", "", message));
      if (actions.length) step.append(element("div", "actions", ...actions));
      exit.textContent = "返回设置";
    }

    function timeout() {
      show("本次等待已超时。请检查授权状态，必要时重新发起。");
    }

    function pending() {
      show("官方工具正在处理，面板会自动查询进度，最多等待 5 分钟。");
      exit.textContent = "停止等待";
    }

    function enterCode() {
      const code = element("input", "");
      Object.assign(code, { type: "password", autocomplete: "off", spellcheck: false });
      const submit = button("提交授权码", () => {
        const value = code.value;
        code.value = "";
        if (!value || /^-|\s|\x00/.test(value) || new TextEncoder().encode(value).length > 2048) {
          code.setCustomValidity("请填写有效的夸克授权码，不要包含空格。");
          code.reportValidity();
          code.setCustomValidity("");
          return;
        }
        run("code", value);
      }, "primary");
      show("只提交夸克官方页面提供的一次性授权码。不要填写密码或 Cookie。");
      step.append(element("label", "", "夸克授权码", code), element("div", "actions", submit));
      code.focus();
    }

    function result(view, operation) {
      switch (view?.state) {
        case "pending":
          if (operation !== "status") pending();
          flow.timer = setTimeout(() => run("status"), 1500);
          return;
        case "confirmation_required":
          show("官方工具要求你确认登录。继续后，工具会在服务的私有目录中保存登录状态。",
            button("确认登录" + name, () => run("confirm"), "primary"));
          break;
        case "authorization_required": {
          const url = officialURL(target.provider, view.authorization_url);
          if (!url) return show("授权地址未通过官方域名检查，已阻止打开。请检查工具版本后重新发起。");
          const visit = button("打开" + name + "授权页", () => {
            if (Date.now() >= flow.until) return timeout();
            window.open(url, "_blank", "noopener,noreferrer");
          }, "primary");
          show("在新窗口完成官方授权，再回到这里检查。若未打开，请允许此页弹出窗口。",
            visit, button("已完成，检查授权", () => run("probe")));
          if (target.provider === "quark") step.append(button("使用夸克授权码", enterCode, "link"));
          break;
        }
        case "authenticated":
          if (typeof view.account !== "string" || !/^[0-9a-f]{64}$/.test(view.account)) {
            return show("未收到有效的账号确认，请重新检查授权。");
          }
          if (account && account !== view.account) return show("账号与原实例不符。请使用原账号或新增实例。");
          if (!bind(view.account)) return show("网盘或目录已变化，本次结果未绑定。请重新授权。");
          close();
          return;
        case "blocked":
          return show(reason(view.reason));
        default:
          return show("未收到授权结果。请检查服务和工具版本。");
      }
      flow.until = Date.now() + lifetime;
      flow.timer = setTimeout(timeout, lifetime);
    }

    async function run(operation, code) {
      clearTimeout(flow.timer);
      if (flow.until && Date.now() >= flow.until) return timeout();
      const test = operation === "status" || operation === "probe";
      if (operation !== "status") {
        flow.until = Date.now() + lifetime;
        show(operation === "probe" ? "正在检查官方工具和账号…" : "正在等待官方工具回复…");
        exit.textContent = "停止等待";
      }
      const input = change({ drive_auth: { ...target, operation, code } });
      flow.controller = new AbortController();
      let report;
      try {
        report = await request(test ? "test" : "apply", input, flow.controller);
      } catch (error) {
        if (active !== flow) return;
        if (error.status === 401) return expired();
        if (error.status === 403) return show("本次授权已失效或被拒绝。请在当前配对窗口重新发起。");
        if (error.status === 409) return show("已有授权在进行，或配置已变化。请先检查授权或刷新状态，不要重复提交。");
        if (error.status === 400) return show("授权请求无效。请检查网盘类型、实例 ID 和目标目录。");
        if (operation === "status") {
          return show("授权服务暂时不可用。恢复连接后可继续查询，不会重新提交登录请求。",
            button("继续查询进度", () => {
              pending();
              run("status");
            }));
        }
        return show("授权服务暂时不可用，结果未确认。恢复连接后请先检查授权，面板不会自动重发。");
      }
      if (active !== flow) return;
      if (Date.now() >= flow.until) return timeout();
      if (!report?.revision) return show("未收到有效的授权结果。请先检查授权，不要重复提交。");
      if (report.reason) return show(reason(report.reason));
      if (report.revision !== input.base_revision) return show("配置版本已变化。请刷新状态后重新授权。");
      result(report.drive_auth, operation);
    }

    if (operation === "code") enterCode();
    else run(operation);
  }
  return { open, close };
}
