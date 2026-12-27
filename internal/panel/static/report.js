import { $, element, groups, drivers } from "./editor.js";

const reasons = {
  new_service_id_required: "服务地址、类型或网盘身份已变。请添加新实例，保留旧实例以便核对。",
  deployment_managed: "部分字段由部署管理。请在部署中调整后再试。",
  migration_review_required: "请先核对并迁移旧版 BT 配置。检查实例 ID、地址、目录和分类是否完整。",
  invalid_setup: "配置未通过校验。请核对目录、地址、实例 ID、时区和授权范围。",
  external_sources: "服务使用外部配置文件。请先在部署中改回受管配置，再通过向导修改。",
  review_routes: "新的保存规则会影响已有规则，请核对下面的编号。",
  verification_record_failed: "设置已保存，但下载器验证结果未记录。请检查服务私有目录的写权限。",
  config_audit_failed: "设置已保存，但审计记录未完成。请检查审计目录。",
  credential_retirement_failed: "新设置已保存，但旧凭据未清除。请检查服务私有目录。",
  favorite_setup_pending: "收藏设置尚未生效，请检查登记库与账号授权后刷新。",
  favorite_review_required: "收藏清单或账号需要重新核对。请刷新状态，重新预览接管范围。",
  favorite_identity_unverified: "无法确认收藏账号。请检查飞牛影视地址、签名凭据与同步开关。",
  favorite_incomplete: "收藏列表不完整。等同步成功后再试，原有记录会保留。",
  favorite_unavailable: "无法读取收藏，请检查飞牛影视连接与授权。",
  favorite_disabled: "未开启收藏跟随。",
  favorite_baseline_pending: "正在等待首次完整同步。原有收藏不会自动补下。",
  favorite_sync_required: "需要重新同步以验证账号。请稍后刷新状态。",
  favorite_removal_unconfirmed: "尚不能确认取消收藏，等待下一次完整同步。",
  snapshot_lock_or_xattr: "快照目录不支持所需的锁或扩展属性，或无写权限。",
  write_test_required: "尚未允许写入测试文件。勾选本次路径测试后再测。",
  player_address_required: "请使用播放器可访问的非回环地址。",
  media_directory_unavailable: "请检查媒体目录是否存在、可访问且与配置目录分开。",
  space_unavailable: "未能确认可用空间。请检查 Linux 容量检测和剩余空间。",
  hardlink_unavailable: "请检查暂存目录与媒体库是否可写，并位于支持硬链接的同一文件系统。",
  directory_unreadable_or_overlapping: "请检查读取权限，并将交接目录与配置、媒体目录分开。",
  executable_unavailable: "服务无法运行此工具，请检查安装和执行权限。",
  connection_or_login_failed: "连接或登录失败。请检查驱动、地址及授权。",
  selection_unavailable: "尚不能按集选择文件，请勿使用合集自动下载。",
  no_completed_comparison: "没有可供核对的完成文件，尚不能证明两端看到同一份文件。",
  directory_unavailable: "服务无法打开下载目录。请检查挂载。",
  path_mismatch: "下载器与服务看到的文件不一致。请核对两端的绝对路径。",
  search_partial: "部分来源没有返回结果，其他来源仍可使用。",
  search_failed: "未能完成搜索，请检查地址、网络与授权。",
  source_approval_required: "请先核对并允许至少一个可用来源。",
  search_worker_missing: "内置搜索组件不可用，请检查安装。",
  search_worker_busy: "已有搜索在进行，请稍后重试。",
  search_timeout: "搜索超时，请稍后重试。",
  cms_unavailable: "片源不可用，请检查服务地址与访问权限。",
  library_authorization_required: "请检查飞牛影视地址、登录令牌和两项签名凭据。",
  metadata_key_unavailable: "无法查询作品资料，请检查 API 密钥和网络。",
  disabled: "已关闭",
  sync_user_state_disabled: "未开启飞牛影视同步。",
  auto_interval_zero: "启动参数把自动检查间隔设为零。请在部署中调整。",
  download_interval_zero: "启动参数把下载间隔设为零。请在部署中调整。",
  download_auto_disabled: "没有开启自动保存。",
  sources_invalid: "来源设置无效，请检查服务配置。",
  rules_invalid: "保存规则无效，请检查现有规则。",
  registry_unavailable: "无法打开登记库，请检查文件权限。",
  sync_registry_unavailable: "无法打开同步所需的登记库。",
  fntv_authorization_required: "请检查飞牛影视授权。",
  sync_disabled: "同步已关闭。",
  sync_not_configured: "请先配置飞牛影视同步。",
  sync_failed: "上次同步失败，请检查网络和授权。",
  sync_no_result: "上次同步没有返回可确认的结果。",
  download_config_invalid: "无法启动下载，请检查渠道、默认下载器及挂载目录。",
  downloader_required: "请配置可执行下载的实例。",
  plan_failed: "上次生成计划时出错。可让 Agent 查询具体原因。",
  download_failed: "上次推进下载时出错。可让 Agent 核对原任务。",
  recovery_failed: "旧任务恢复失败。请先核对原服务的接单记录，避免重复提交。"
};

export function reason(code) {
  return Object.hasOwn(reasons, code) ? reasons[code] : "服务未确认结果，请检查配置后刷新状态。";
}

const checks = {
  snapshot: "快照目录", playback: "播放地址格式", media: "媒体目录", space: "可用空间",
  publish: "入库硬链接", incoming: "下载目录", delivery: "交接目录",
  ffmpeg: "ffmpeg", ffprobe: "ffprobe", downloader: "下载器连接", selection: "按集选取",
  mount: "两端文件核对", search: "内置搜索", cms: "CMS 片源", indexer: "BT 索引器",
  fntv: "飞牛影视", metadata: "作品资料", favorites: "收藏列表"
};
const stages = { sync: "同步收藏", plan: "制定计划", download: "推进下载" };
const badge = (label, state) => element("span", "badge " + state, label);
const hint = text => element("p", "hint", text);
const when = unix => new Date(unix * 1000).toLocaleString("zh-CN", {
  month: "numeric", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit", hour12: false
});
const interval = seconds => seconds % 60 ? seconds + " 秒" : seconds / 60 + " 分钟";

export function showChecks(report, title) {
  const box = $("#checks");
  box.replaceChildren(element("h2", "", title));
  if (report.favorites) box.append(hint("本次读取到 " + report.favorites.count + " 条收藏。"));
  if (!report.checks?.length) box.append(hint("本次没有返回检查结果。"));
  if (report.checks?.some(row => row.state !== "ok")) {
    box.append(hint("未确认表示还缺少核对依据。已阻塞表示该项检查失败，可以先配置其他功能。"));
  }
  for (const row of report.checks || []) {
    const label = (checks[row.kind] || "服务检查") + (row.id ? " · " + row.id : "");
    const state = row.state === "ok" ? "通过" : row.state === "blocked" ? "已阻塞" : "未确认";
    const result = element("div", "result", element("strong", "", label), badge(state, row.state));
    if (row.free_bytes) result.append(hint("剩余 " + (row.free_bytes / 1073741824).toLocaleString("zh-CN", { maximumFractionDigits: 2 }) + " GiB"));
    if (row.reason) result.append(hint(reason(row.reason)));
    box.append(result);
  }
}

function stageRows(box, report, preview) {
  for (const [key, title] of Object.entries(stages)) {
    const row = report.stages?.[key];
    if (!row) continue;
    const { running, last, next, count, reason: code, interval_seconds: seconds } = row;
    const active = running || next || last;
    let status = "未确认";
    let tone = "pending";
    if (code === "disabled") {
      status = "已关闭";
      tone = "off";
    } else if (code) {
      status = next ? "等待重试" : "已阻塞";
      tone = next ? "pending" : "blocked";
    } else if (preview && seconds) {
      status = "预计开启";
      tone = "off";
    } else if (active) {
      status = running ? "检查中" : "已调度";
      tone = "ok";
    }
    const result = element("div", "result", element("strong", "", title), badge(status, tone));
    const parts = [];
    if (seconds) parts.push("每 " + interval(seconds));
    if (last) parts.push("上次 " + when(last) + "，处理 " + count + " 项");
    if (next) parts.push("下次 " + when(next));
    if (parts.length) result.append(hint(parts.join(" · ")));
    if (code && code !== "disabled") result.append(hint(reason(code)));
    box.append(result);
  }
}

export function runtime(status) {
  const same = status.revision === status.running_revision;
  const state = status.restart_required ? "部分设置需重启" : !same ? "等待服务加载" : "已读取当前配置";
  const version = $("#version");
  version.append(element("strong", "", state));
  for (const [name, key] of [["目标", "revision"], ["运行", "running_revision"]]) {
    version.append(element("div", "", name + "版本 ", element("code", "", status[key]?.slice(0, 10) || "未确认")));
  }
  const box = $("#running");
  const d = status.draft;
  box.append(element("h2", "", "当前运行状态"));
  if (status.restart_required) box.append(element("p", "note", "部分设置需重启服务。重新打开面板不会重启播放服务。"));
  else if (!same) box.append(element("p", "note", "目标版本与运行版本不同，请稍后刷新，确认新设置已加载。"));
  const hasCMS = d.cms?.some(source => !source.disabled);
  const device = d.downloaders?.find(dev => dev.id === d.default_downloader_id);
  const info = [
    d.media_root ? "媒体目录已设置" : "尚未设置媒体目录",
    hasCMS && d.serve_url ? "播放地址和片源已填写，实际播放需在播放器确认" :
      hasCMS || d.serve_url ? "在线播放还需补齐地址或片源" : "未设置在线播放",
    device ? "默认下载器为 " + (device.name || device.id) + (device.driver === "fnos" ? "，仅交接已完成文件" :
      status.verified?.includes(device.id) ? "，已记录连接验证" : "，连接待核对") : "未选择默认下载器"
  ];
  box.append(hint(info.join("。") + "。"));
  stageRows(box, status, false);
}

export function favoriteSummary(box, favorites) {
  const f = favorites;
  if (!f) {
    box.append(hint("尚无收藏记录。开启跟随后，请等首次完整同步再查看。"));
    return;
  }
  if (f.reason) box.append(hint(reason(f.reason)));
  if (f.last_success) box.append(hint("最近完整同步 " + when(f.last_success)));
  if (f.reason === "favorite_disabled") return;
  if (!f.reason || f.count || f.takeover) {
    box.append(element("p", "", "共 " + f.count + " 条收藏，" + f.ignored + " 条原有收藏尚未接管。"));
  }
  if (f.unmatched) box.append(element("p", "note", f.unmatched + " 条未匹配到已登记作品。请先让 Agent 核对作品，再确认保存范围。"));
  if (!f.takeover) return;
  const list = element("ul", "plans");
  for (const plan of f.plans || []) {
    const seasons = (plan.seasons || []).map(n => "第 " + n + " 季").join("、");
    list.append(element("li", "", "TMDB " + plan.tmdb_id + " · " + seasons));
  }
  box.append(element("strong", "", "将建立或更新 " + list.childElementCount + " 份跟随计划"), list,
    hint("仅处理允许范围内已播出的缺集。实际待补集数和所需空间尚未确认，手动决定会保留。"));
}

const names = { bt: "BT", pan: "网盘" };
const task = row => row.revoke ? "撤销凭据" : Object.keys(row).some(key =>
  ["token", "salt", "api_key", "username", "password"].includes(key)) ? "更新凭据" : "";

function describe(key, value) {
  switch (key) {
    case "saving": {
      const grants = [value.manual && "手动", value.intent && "已授权计划", value.follow && "新增收藏"].filter(Boolean);
      if (!grants.length) return "关闭向导管理的保存授权";
      const order = (value.kinds || []).map(k => names[k]).join(" → ");
      const lines = [grants.join("、"), order || "渠道待核对"];
      if (value.preferred && value.minimum) lines.push("优先 " + value.preferred + "，最低 " + value.minimum);
      lines.push(value.packs ? "允许合集选集" : "不使用合集");
      if (value.follow && value.seasons?.length) lines.push("第 " + value.seasons.join("、") + " 季" + (value.future_seasons ? "及未来新增季" : ""));
      if (value.kinds?.length === 2) lines.push(value.skip_failed_sources ? "提交前允许跳过故障渠道" : "首选渠道故障时等待");
      return lines.join(" · ");
    }
    case "schedule": {
      const parts = [value.enabled ? "开启" : "关闭", value.time_zone];
      for (const [key, title] of Object.entries(stages)) {
        const seconds = value[key + "_seconds"];
        if (seconds) parts.push(title + "每 " + interval(seconds));
      }
      return parts.filter(Boolean).join(" · ");
    }
    case "metadata": return task(value);
    case "library": return [value.base, value.sync ? "同步" : "停止同步", task(value)].filter(Boolean).join(" · ");
    case "search_permissions": {
      const disabled = value.disabled || [];
      const enabled = (value.approved || []).filter(id => !disabled.includes(id));
      return "已选 " + (enabled.join("、") || "无") + " · 停用 " + (disabled.join("、") || "无");
    }
    case "builtin_search": return value ? "开启" : "关闭";
    case "migrate_bt": return "拆分为独立下载器和索引器";
    default: return value;
  }
}

export function changes(box, draft) {
  const list = element("dl", "changes");
  for (const [key, value] of Object.entries(draft)) {
    list.append(element("dt", "", groups[key]));
    if (!Array.isArray(value)) {
      list.append(element("dd", "", describe(key, value)));
      continue;
    }
    const items = element("dd", "");
    for (const row of value) {
      const info = [row.name, row.id, drivers[row.driver || row.provider], row.url, row.referer, row.save_path,
        row.category, row.indexer_ids?.join("、"), row.root, row.official && "官方工具", row.account,
        row.drain && "只处理旧任务", (row.disabled || key === "indexers" && row.revoke) && "停用", task(row)];
      items.append(element("div", "", info.filter(Boolean).join(" · ")));
    }
    list.append(items);
  }
  box.append(list);
}

export function previewReport(box, draft, report, status) {
  changes(box, draft);
  const permissions = status.draft.search_permissions;
  if (draft.builtin_search && !draft.search_permissions && permissions) {
    box.append(hint("沿用已有来源授权，" + describe("search_permissions", permissions) + "。"));
  }
  if (draft.default_downloader_id) {
    const id = draft.default_downloader_id;
    const device = [...(draft.downloaders || []), ...(status.draft.downloaders || [])].find(d => d.id === id);
    const note = device?.driver === "fnos" ? "飞牛下载只支持交接已完成文件，不能自动接单。" : "";
    box.append(hint(note + "新默认值只影响新任务。请让 Agent 核对旧实例上尚未完成的任务。"));
  }
  if (draft.saving?.follow) box.append(hint("跟随新增收藏不会接管原有收藏。请在应用并完成同步后单独确认接管。"));
  if (draft.library && !draft.library.sync && status.draft.saving?.follow) box.append(element("p", "note", "停止同步将解除当前收藏跟随。"));
  if (draft.library && status.draft.library?.base && draft.library.base !== status.draft.library.base) {
    box.append(element("p", "note", "更换飞牛影视地址后，原地址的凭据将失效。请确认已为新地址授权。"));
  }
  if (report.changes?.length) box.append(hint("将更新 " + report.changes.join("、")));
  if (draft.schedule || draft.saving) {
    box.append(element("h3", "", "预计检查安排"));
    stageRows(box, report, true);
  }
  if (report.protected_rules?.length) box.append(hint("保留原有禁止保存规则，第 " + report.protected_rules.join("、") + " 条。"));
  if (report.changed_rules?.length) box.append(element("p", "note", "保存规则的优先顺序可能影响原有第 " +
    report.changed_rules.join("、") + " 条规则。请先核对。"));
  if (draft.downloaders?.length || draft.saving?.follow) box.append(hint("应用时服务将连接相应下载器或读取收藏，核实授权。"));
}
