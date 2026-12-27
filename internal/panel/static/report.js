import { $, button, driveDestination, element, groups, drivers } from "./editor.js";

const reasons = {
  new_service_id_required: "服务地址、类型或网盘身份已变。请添加新实例，保留旧实例以便核对。",
  deployment_managed: "部分字段由部署管理。请在部署中调整后再试。",
  migration_review_required: "请停服并按升级指南用 rk db maintenance 升级副本。先核对原下载器、目录和分类。",
  invalid_setup: "配置未通过校验。请核对目录、地址、实例 ID、时区和授权范围。",
  external_sources: "服务使用外部配置文件。请先在部署中改回受管配置，再通过向导修改。",
  review_routes: "新的保存规则会影响已有规则，请核对下面的编号。",
  review_account: "收藏账号或清单与确认内容不符。请重新预览并确认更换账号。",
  verification_record_failed: "设置已保存，但下载器验证结果未记录。请检查服务私有目录的写权限。",
  config_audit_failed: "设置已保存，但审计记录未完成。请检查审计目录。",
  credential_retirement_failed: "新设置已保存，但旧凭据未清除。请检查服务私有目录。",
  favorite_setup_pending: "收藏设置尚未生效，请检查登记库与账号授权后刷新。",
  favorite_review_required: "收藏清单或账号需要重新核对。请刷新状态，重新预览。",
  favorite_identity_unverified: "无法确认收藏账号。请检查飞牛影视地址、签名凭据与同步开关。",
  sync_incomplete: "未完整读取飞牛影视的收藏和播放记录。已保存成功读取的部分，下轮继续同步。",
  favorite_incomplete: "收藏列表不完整。等同步成功后再试，原有记录会保留。",
  favorite_unavailable: "无法读取收藏，请检查飞牛影视连接与授权。",
  favorite_disabled: "未开启收藏跟随。",
  favorite_baseline_pending: "正在等待首次完整同步。原有收藏不会自动补下。",
  favorite_sync_required: "需要重新同步以验证账号。请稍后刷新状态。",
  favorite_removal_unconfirmed: "尚不能确认取消收藏，等待下一次完整同步。",
  snapshot_lock_or_xattr: "快照目录不支持所需的锁或扩展属性，或无写权限。",
  no_snapshot: "还没有可用的登记库快照。",
  snapshot_overdue: "超过一天没有成功创建快照。",
  snapshot_budget: "新旧快照同时存放会超过容量上限。",
  estimate_unavailable: "无法估算下一份快照的大小。",
  disk_full: "磁盘可用空间不足。",
  snapshot_locked: "其他任务正在使用快照目录。",
  snapshot_protected: "旧快照仍在保护期，暂不能轮换。",
  snapshot_permissions: "服务没有访问快照目录的权限。",
  snapshot_failed: "快照创建失败，请检查存储和权限。",
  registry_missing: "尚未找到登记库。",
  registry_unreadable: "无法读取登记库。",
  health_history_unavailable: "无法读取以往的检查记录。",
  probes_unavailable: "无法读取来源检查记录。",
  waiting_jobs_unavailable: "无法读取等待中的任务。",
  probe_stale: "已超过两个检查周期，旧结果可能已失效。",
  probe_failed: "来源检查失败。",
  stage_failed: "本轮检查失败。",
  maintenance_failed: "部分作品未能完成日常维护。",
  account_changed: "账号已改变，需重新确认授权。",
  setup_pending: "设置尚未生效。",
  source_timeout: "连接来源超时。",
  deadline_exceeded: "本次检查超时。",
  budget_exhausted: "本轮检查时间已用完。",
  episode_date_pending: "尚不能确认分集播出日期。",
  episode_dates_missing: "缺少分集播出日期，暂时无法安排保存。",
  tmdb_key_missing: "作品识别还没配置 TMDB 密钥。",
  tmdb_no_record: "TMDB 没有返回这一季的分集资料。",
  tmdb_no_date: "TMDB 暂未提供部分集数的播出日期。",
  season_required: "补充分集资料需要指定季号。",
  tmdb_timeout: "查询 TMDB 超时。",
  tmdb_unavailable: "暂时无法读取 TMDB 的分集资料。",
  metadata_pending: "正在等候分集资料。",
  metadata_budget: "本轮查询已达上限，剩余资料留到下轮补充。",
  episode_dates_deferred: "部分播出日期尚未更新。",
  episode_dates_write_failed: "未能将播出日期写入登记库。",
  verification: "本地文件尚未通过验片。",
  episode_unregistered: "分集尚未登记。",
  metadata_failed: "未能读取作品资料。",
  no_source: "没有可用来源。",
  no_candidate: "没有符合条件的文件。",
  delivery_missing: "尚未收到已完成的文件。",
  quality_unknown: "无法确认文件画质。",
  submission_review: "下载器多次拒绝接单。请检查下载器配置，再重试原任务。",
  verification_review: "多次无法读取视频信息。请检查验片工具和暂存文件，再重试原任务。",
  invalid_media: "媒体文件未通过检查。",
  staging_changed: "暂存文件已变化。",
  publish_failed: "正片未能发布到媒体目录。",
  partial: "仅部分来源完成了检查。",
  access_denied: "来源拒绝访问，已停止自动重试。请核对访问权限。",
  eof: "来源在返回完整结果前断开了连接。",
  network: "未能连接到来源。",
  timeout: "等待来源返回结果超时。",
  upstream_failed: "来源暂时不可用，仍会使用其他可用来源。",
  protocol: "无法识别来源的回复。",
  http_status: "来源返回请求错误。",
  rate_limited: "来源限制了请求频率。",
  network_restricted: "网络访问受限。",
  invalid_response: "来源返回的内容无法识别。",
  unsafe_target: "已阻止访问不安全的目标地址。",
  drive_search_failed: "网盘搜索未完成。",
  drive_search_partial: "只收到部分网盘来源的结果。",
  drive_search_progress: "网盘来源较多，将在下一轮继续搜索。",
  drive_ambiguous: "多个网盘文件可能匹配，需要核对。",
  transfer_unknown: "转存结果未确认，请先核对原任务。",
  fetch_unknown: "取件结果未确认，请先核对原任务。",
  add_unknown: "尚不能确认下载器是否接单，请勿重复提交。",
  write_test_required: "尚未允许写入测试文件。勾选本次路径测试后再测。",
  player_address_required: "请使用播放器可访问的非回环地址。",
  media_directory_unavailable: "请检查媒体目录是否存在、可访问且与配置目录分开。",
  space_unavailable: "未能确认可用空间。请检查 Linux 容量检测和剩余空间。",
  hardlink_unavailable: "请检查暂存目录与媒体库是否可写，并位于支持硬链接的同一文件系统。",
  directory_unreadable_or_overlapping: "请检查读取权限，并将交接目录与配置、媒体目录分开。",
  executable_unavailable: "服务无法运行此工具，请检查安装和执行权限。",
  connection_or_login_failed: "连接或登录失败。请检查驱动、地址及授权。",
  fnos_cli_unavailable: "无法使用 fnos-cli，请检查工具安装和已授权的 Profile。",
  manual_delivery_required: "下载器无法自动接单。请先完成下载，再交接文件。",
  drive_authorization: "登录已失效、被撤销或账号不符。请用原账号重新授权，更换账号需新增实例。",
  drive_confirmation: "官方工具要求再次确认，请重新发起授权并核对提示。",
  drive_isolation: "当前环境未隔离工具的敏感参数。请检查部署，或使用目录交接。",
  drive_quota: "网盘剩余空间不足，请先释放空间。",
  drive_busy: "官方工具正在处理其他任务，请稍后检查授权。",
  drive_unavailable: "无法使用官方工具。请检查服务内的安装、版本和私有目录权限，或改用目录交接。",
  drive_evidence: "无法核实网盘文件或账号，请核对目录与授权。",
  drive_capability: "无法确认读取、转存和下载能力。请检查目标目录、工具版本和授权。",
  selection_unavailable: "尚不能按集选择文件，请勿使用合集自动下载。",
  no_completed_comparison: "没有可供核对的完成文件，尚不能证明两端看到同一份文件。",
  directory_unavailable: "服务无法打开下载目录。请检查挂载。",
  path_mismatch: "下载器与服务看到的文件不一致。请核对两端的绝对路径。",
  search_partial: "本次只检查了部分来源，或有来源没有正常返回。",
  search_failed: "未能完成搜索，请检查地址、网络与授权。",
  source_approval_required: "请先核对并允许至少一个可用来源。",
  search_worker_missing: "内置搜索组件不可用，请检查安装。",
  search_worker_busy: "已有搜索在进行，请稍后重试。",
  search_timeout: "搜索超时，请稍后重试。",
  cms_required: "在线播放需要至少一个已启用的 CMS 片源。请在资源与账号中添加或启用。",
  cms_unavailable: "片源不可用，请检查服务地址与访问权限。",
  library_authorization_required: "请检查飞牛影视地址、登录令牌和两项签名凭据。",
  metadata_key_unavailable: "无法查询作品资料，请检查 API 密钥和网络。",
  disabled: "已关闭",
  schedule_disabled: "当前没有可运行的定时任务。请先检查保存规则、周期和部署设置。",
  sync_user_state_disabled: "未开启飞牛影视同步。",
  auto_interval_zero: "启动参数把自动检查间隔设为零。请在部署中调整。",
  download_interval_zero: "启动参数把下载间隔设为零。请在部署中调整。",
  download_auto_disabled: "没有开启自动保存。",
  sources_invalid: "来源设置无效，请检查服务配置。",
  rules_invalid: "保存规则无效，请检查现有规则。",
  registry_busy: "登记库正在写入，服务会自动重试。",
  registry_unavailable: "无法打开登记库，请检查文件权限。",
  sync_registry_unavailable: "无法打开同步所需的登记库。",
  fntv_authorization_required: "请检查飞牛影视授权。",
  sync_disabled: "同步已关闭。",
  sync_not_configured: "请先配置飞牛影视同步。",
  sync_failed: "上次同步失败，请检查网络和授权。",
  sync_no_result: "上次同步没有返回可确认的结果。",
  download_config_invalid: "无法启动下载，请检查渠道、默认下载器及挂载目录。",
  downloader_required: "请为允许的渠道配置默认下载器或网盘交接目录。",
  plan_failed: "上次生成计划时出错。可让 Agent 查询具体原因。",
  download_failed: "上次推进下载时出错。可让 Agent 核对原任务。",
  recovery_failed: "旧任务恢复失败。请先核对原服务的接单记录，避免重复提交。"
};

export function reason(code, stage) {
  if (code === "verification" && stage === "maintenance") return "有分集未通过验播。";
  return Object.hasOwn(reasons, code) ? reasons[code] : "服务未确认结果，请检查配置后刷新状态。";
}

const checks = {
  snapshot: "快照目录", playback: "播放地址格式", media: "媒体目录", space: "可用空间",
  publish: "入库硬链接", incoming: "下载目录", delivery: "交接目录",
  ffmpeg: "ffmpeg", ffprobe: "ffprobe", downloader: "下载器连接", selection: "按集选取",
  mount: "两端文件核对", search: "内置搜索", cms: "CMS 片源", indexer: "BT 索引器",
  fntv: "飞牛影视", metadata: "作品资料", favorites: "收藏列表",
  drive: "网盘转存与下载", execution: "自动接单"
};
const stages = { sync: "同步收藏", plan: "制定计划", download: "推进下载" };

export function enabledStages(report) {
  return Object.keys(stages).filter(key => report.stages?.[key]?.interval_seconds > 0).map(key => stages[key]);
}
const badge = (label, state) => element("span", "badge " + state, label);
const hint = text => element("p", "hint", text);
const when = unix => new Date(unix * 1000).toLocaleString("zh-CN", {
  month: "numeric", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit", hour12: false
});
const interval = seconds => seconds % 60 ? seconds + " 秒" : seconds / 60 + " 分钟";

function size(bytes) {
  let n = bytes;
  let unit = "B";
  for (const next of ["KiB", "MiB", "GiB", "TiB", "PiB"]) {
    if (n < 1024) break;
    n /= 1024;
    unit = next;
  }
  return n.toLocaleString("zh-CN", { maximumFractionDigits: 2 }) + " " + unit;
}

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
    const state = row.reason === "manual_delivery_required" ? "只读交接" :
      row.state === "ok" ? "通过" : row.state === "blocked" ? "已阻塞" : "未确认";
    const result = element("div", "result", element("strong", "", label), badge(state, row.state));
    if (row.free_bytes) result.append(hint("剩余 " + size(row.free_bytes)));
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
    if (["disabled", "sync_disabled", "sync_user_state_disabled", "download_auto_disabled"].includes(code)) {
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

export function waitingForApply(status, revision) {
  if (status.revision !== revision || status.reason || status.restart_required) return false;
  if (status.running_revision !== revision) return true;
  if (status.stages?.sync?.interval_seconds > 0 &&
      ["favorite_sync_required", "favorite_syncing", "favorite_baseline_pending"].includes(status.favorites?.reason)) return true;
  const snapshot = status.business_health?.snapshot;
  return !snapshot?.last_attempt_at &&
    (snapshot?.state === "missing" || snapshot?.inventory_error === "snapshot_locked");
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
      status.verified?.includes(device.id) ? "，连接和挂载已核对" : "，连接或挂载待核对") : "未选择默认下载器"
  ];
  box.append(hint(info.join("。") + "。"));
  stageRows(box, status, false);
  if (status.business_health) businessHealth(box, status.business_health);
}

const healthStates = {
  setup_required: "待初始化", in_progress: "查询中",
  ok: "正常", idle: "暂无待办", disabled: "已关闭", unknown: "待检查", stale: "已过期", degraded: "有异常",
  failed: "失败", unavailable: "不可用", missing: "暂无快照", unauthorized: "未授权", incomplete: "检查不完整",
  no_results: "无结果", timeout: "超时", missing_metadata: "缺少资料", capacity: "容量不足",
  verification_failed: "验片失败", registration_failed: "入库登记失败", pending_review: "待核对"
};
const healthStages = {
  ...stages, maintenance: "日常维护", cms: "CMS 片源", bt_search: "BT 搜索", pan_search: "网盘搜索",
  "bt-indexer": "BT 索引器", "bt-downloader": "BT 下载器", "pan-search": "网盘搜索", "pan-mount": "网盘挂载",
  indexer: "BT 索引器", downloader: "下载器", drive: "网盘"
};
const nextSteps = {
  inspect_stage: "检查该阶段", check_source: "检查来源设置", check_scheduler: "检查后台定时器",
  check_authorization: "检查账号授权", check_space: "检查剩余空间", check_media: "核对文件与画质",
  review_evidence: "核对任务记录", back_up_and_move_older_copies: "备份后移走较早的快照",
  check_registry_and_snapshots: "核对登记库和快照", check_registry: "检查登记库",
  check_owner_and_permissions: "检查目录所有者和权限", check_snapshot_schedule: "检查快照定时任务",
  check_snapshot_storage: "检查快照存储", check_tmdb_key: "在第一步展开「作品识别」检查授权",
  check_episode_dates: "核对季号和分集播出日期", check_playback: "核对分集匹配与播放列表是否可用"
};

function healthBadge(state, stage) {
  if (stage === "maintenance" && state === "verification_failed") return badge("验播失败", "blocked");
  const label = Object.hasOwn(healthStates, state) ? healthStates[state] : "待核对";
  if (state === "ok" || state === "idle") return badge(label, "ok");
  if (state === "setup_required" || state === "disabled" || state === "no_results") return badge(label, "off");
  return badge(label, ["failed", "unauthorized", "verification_failed", "registration_failed"].includes(state) ? "blocked" : "pending");
}

function facts(parts) {
  return element("p", "facts hint", ...parts.map(part => element("span", "", part)));
}

function healthHistory(row, sample) {
  const times = [];
  for (const [key, title] of [["last_attempt_at", "上次尝试"], ["last_success_at", "上次成功"],
    ["last_complete_at", "完整检查"], ["recovered_at", "恢复"], ["oldest_waiting_at", "最早等待"]]) {
    if (sample[key]) times.push(title + " " + when(sample[key]));
  }
  if (sample.remaining) times.push("待查来源 " + sample.remaining + " 个");
  if (sample.login_required) times.push("需登录查看 " + sample.login_required + " 条");
  if (sample.manifest_unavailable) times.push("磁链缺少文件清单 " + sample.manifest_unavailable + " 条");
  if (sample.consecutive_failures) times.push("连续失败 " + sample.consecutive_failures + " 次");
  if (times.length) row.append(facts(times));
  const next = [];
  if (sample.next_retry_at) next.push("下次重试 " + when(sample.next_retry_at));
  else if (sample.next_at) next.push("下次计划 " + when(sample.next_at));
  else if (sample.retryable) next.push("可重试");
  if (Object.hasOwn(nextSteps, sample.next_step)) next.push(nextSteps[sample.next_step]);
  if (next.length) row.append(facts(next));
}

function snapshotHealth(box, s) {
  const row = element("div", "result", element("strong", "", "登记库快照"), healthBadge(s.state));
  const status = [];
  if (!s.inventory_error) status.push("保留 " + s.count + " 份");
  if (s.age_seconds != null) {
    const age = s.age_seconds;
    status.push("距上次成功 " + (age < 60 ? age + " 秒" : age < 3600 ? Math.floor(age / 60) + " 分钟" : Math.floor(age / 3600) + " 小时"));
  }
  if (status.length) row.append(facts(status));
  const issues = new Set([s.reason, s.inventory_error, s.capacity_reason, s.overdue && "snapshot_overdue"]);
  if (s.missing && !s.first_copy_failed) issues.add("no_snapshot");
  const messages = [...issues].filter(Boolean).map(code => code === "verification_failed" ? "快照校验失败。" : reason(code));
  if (s.first_copy_failed) messages.unshift("首份快照创建失败。");
  if (messages.length) row.append(element("p", "issue", messages.join("")));
  if (!s.inventory_error && s.budget_bytes) {
    const space = ["已用 " + size(s.used_bytes), "上限 " + size(s.budget_bytes), "磁盘可用 " + size(s.available_bytes)];
    if (s.next_bytes) space.push("预计新增 " + size(s.next_bytes));
    if (s.peak_bytes) space.push("轮换峰值 " + size(s.peak_bytes));
    row.append(facts(space));
  }
  healthHistory(row, s);
  box.append(row);
}

function businessHealth(box, health) {
  box.append(element("h2", "row", "业务健康", healthBadge(health.state)));
  if (health.state === "setup_required") {
    box.append(hint("首次配置完成并建立登记库后，服务会自动创建第一份快照。"));
    return;
  }
  const warnings = new Set(health.warnings || []);
  warnings.delete(health.snapshot?.capacity_reason);
  if (warnings.size) box.append(element("p", "issue", [...warnings].map(reason).join("")));
  if (health.snapshot) snapshotHealth(box, health.snapshot);
  const waiting = health.oldest_waiting;
  const jobs = [];
  if (waiting) jobs.push("最早等待的任务 #" + waiting.id + "，创建于 " + when(waiting.created_at));
  if (health.next_retry_at) jobs.push("下次重试 " + when(health.next_retry_at));
  if (jobs.length) box.append(hint(jobs.join(" · ")));

  const accounts = new Map();
  const attention = [], normal = [];
  for (const s of health.stages || []) {
    const title = [Object.hasOwn(healthStages, s.stage) ? healthStages[s.stage] : "服务检查"];
    if (s.source) title.push(s.source !== s.account && /^[\p{L}\p{N}_.-]{1,100}$/u.test(s.source) ? s.source : "来源已隐藏");
    if (s.account) {
      if (!accounts.has(s.account)) accounts.set(s.account, accounts.size + 1);
      title.push("账号 " + accounts.get(s.account));
    }
    const row = element("div", "result", element("strong", "", title.join(" · ")), healthBadge(s.state, s.stage));
    if (s.reason && s.reason !== s.state) row.append(hint(reason(s.reason, s.stage)));
    if (s.stale && s.reason !== "probe_stale") row.append(hint(reason("probe_stale")));
    healthHistory(row, s);
    const quiet = !s.stale && ["ok", "idle", "disabled", "no_results", "in_progress"].includes(s.state);
    (quiet ? normal : attention).push(row);
  }
  if (!attention.length && !normal.length) {
    box.append(hint("暂无阶段和来源的检查记录。"));
    return;
  }
  const summary = element("summary", "", "阶段与来源",
    element("span", "", attention.length + " / " + (attention.length + normal.length) + " 项需关注"));
  const rows = element("div", "health-rows", ...attention, ...normal);
  rows.tabIndex = 0;
  const details = element("details", "health", summary, rows);
  details.open = !!attention.length;
  box.append(details);
}

const skipped = {
  episode_dates_missing: "缺少播出日期", episode_unaired: "尚未播出", local_present: "已有正片",
  active_job: "已有任务", manual_decision: "保留手动决定", withdrawal: "已撤下", exclusion: "已排除",
  favorite_season_not_allowed: "不在允许的季内", favorite_season_unknown: "季号未知",
  favorite_special: "特别篇暂不支持自动保存", favorite_unmatched: "未匹配作品", favorite_unregistered: "作品未登记", favorite_movie: "电影暂不支持自动保存",
  route_permission: "规则未授权", channel_not_allowed: "渠道未获授权",
  capacity: "空间不足", capacity_unknown: "无法读取媒体目录剩余空间",
  downloader_required: "所选渠道缺少可用下载器或网盘", download_config_invalid: "下载设置无效",
  automation_disabled: "自动任务已关闭", upgrade_only: "仅可升级画质"
};

function favoriteEstimate(box, estimate) {
  if (!estimate) {
    box.append(hint("实际待补集数和所需空间尚未确认。"));
    return;
  }
  const { episodes, unknown, bytes, estimated, destination, blocked } = estimate;
  const lines = element("div", "inset", element("strong", "", "本次可补 " + episodes + " 集"));
  if (unknown) lines.append(element("p", "", "另有 " + unknown + " 部作品的缺集数未知。"));
  if (estimated && bytes >= 0) {
    lines.append(element("p", "", "已知缺集的正片预计约 " + size(bytes) + "。"),
      hint("按同剧同季已入库的达标正片估算，不含未知集数和临时空间。"));
  } else {
    lines.append(hint("缺少估算依据，暂时无法确认所需空间。"));
  }
  lines.append(element("p", "", "入库目录 " + (destination || "尚未确认")));
  const counts = new Map();
  for (const [code, count] of Object.entries(blocked || {})) {
    const label = Object.hasOwn(skipped, code) ? skipped[code] : "其他待核对原因";
    if (count > 0) counts.set(label, (counts.get(label) || 0) + count);
  }
  if (counts.size) lines.append(hint("暂不处理 · " + [...counts].map(([label, n]) => label + " " + n + " 项").join("、")));
  box.append(lines);
}

function favoriteTitle(row) {
  const year = row.year ? "（" + row.year + "）" : "";
  return (row.title && row.title !== "Untitled" ? row.title : "未命名作品") + year + (row.tmdb_id ? " · TMDB " + row.tmdb_id : "");
}

function favoritePicker(favorites, onMatch) {
  const pending = favorites.pending;
  const targets = favorites.targets || [];
  const source = element("select", "");
  for (const item of pending) {
    source.append(element("option", "", favoriteTitle(item) + " · " + item.id.slice(0, 8)));
  }
  const target = element("select", "", element("option", "", "请选择同一部剧集"));
  for (const row of targets) target.append(element("option", "", favoriteTitle(row)));
  const selected = () => pending[source.selectedIndex];
  const choice = () => targets[target.selectedIndex - 1];
  const help = hint("");
  help.setAttribute("aria-live", "polite");
  const confirm = button("预览匹配", () => {
    if (selected().can_match && choice()) onMatch({ id: selected().id, tmdb_id: choice().tmdb_id });
  });
  const label = element("label", "", "对应的已登记剧集", target);
  const update = () => {
    const row = selected();
    const scope = row.authorized ? "已授权跟随" : "尚未授权跟随";
    const advice = row.media_type === "movie" ? skipped.favorite_movie : row.can_match ? (targets.length ? "飞牛未提供作品编号，请手动核对。" : "请先登记对应剧集，再刷新状态。") :
      row.reason === "favorite_unregistered" ? "飞牛已提供作品编号。请先登记该作品，再同步收藏。" :
      (skipped[row.reason] || "当前无法手动匹配。");
    help.textContent = scope + "。" + advice;
    label.hidden = confirm.hidden = !row.can_match || !targets.length;
    target.selectedIndex = 0;
    confirm.disabled = true;
  };
  source.onchange = update;
  target.onchange = () => { confirm.disabled = !choice(); };
  update();
  const fields = element("fieldset", "", element("label", "", "飞牛收藏", source), help, label, confirm);
  fields.id = "favorite-choice";
  return element("details", "", element("summary", "", "核对未匹配的收藏", element("span", "", pending.length + " 条")), fields);
}

export function matchReview(favorites, selection) {
  const match = favorites?.match;
  const item = favorites?.pending?.find(row => row.id === selection.id);
  const target = favorites?.targets?.find(row => row.tmdb_id === selection.tmdb_id);
  if (!item?.can_match || !target || !match?.confirm || match.id !== selection.id ||
      match.tmdb_id !== selection.tmdb_id || match.authorized !== item.authorized) return;
  const body = element("div", "",
    element("p", "", "飞牛收藏 · " + favoriteTitle(item) + " · " + item.id.slice(0, 8)),
    element("p", "", "对应剧集 · " + favoriteTitle(target)));
  if (match.action === "none") {
    const effect = match.reason === "favorite_takeover_required" ? "原有收藏仍需单独接管。" :
      match.reason ? (skipped[match.reason] || reason(match.reason)) : "保留现有设置。";
    body.append(element("p", "note", "仅记录匹配，不改变保存计划。" + effect));
  } else {
    if (!match.authorized || !match.seasons?.length || !["create", "update"].includes(match.action)) return;
    const operation = match.action === "create" ? "建立" : "更新";
    body.append(element("p", "note", "将" + operation + "跟随计划，保存第 " + match.seasons.join("、") + " 季已播出的缺集。"));
  }
  body.append(hint("确认时会重新读取收藏并核对账号。作品或账号已变时，请刷新后重试。"));
  return body;
}

export function favoriteSummary(box, favorites, onMatch) {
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
  if (onMatch && f.pending?.length && !f.reason) {
    box.append(favoritePicker(f, onMatch));
  } else if (f.unmatched) {
    box.append(element("p", "note", f.unmatched + " 条收藏尚未匹配，不会自动保存。"));
  }
  if (!f.takeover) return;
  const list = element("ul", "plans");
  for (const plan of f.plans || []) {
    const seasons = (plan.seasons || []).map(n => "第 " + n + " 季").join("、");
    list.append(element("li", "", "TMDB " + plan.tmdb_id + " · " + seasons));
  }
  favoriteEstimate(box, f.estimate);
  box.append(element("strong", "", "将建立或更新 " + list.childElementCount + " 份跟随计划"), list,
    hint("仅处理允许范围内已播出的缺集，保留手动决定。"));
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
    case "library": return [value.base, value.sync ? "同步" : "停止同步",
      value.scan_library ? "入库后扫描库 " + value.scan_library : "不主动扫描", task(value)].filter(Boolean).join(" · ");
    case "search_permissions": {
      const disabled = value.disabled || [];
      const enabled = (value.approved || []).filter(id => !disabled.includes(id));
      return "已选 " + (enabled.join("、") || "无") + " · 停用 " + (disabled.join("、") || "无");
    }
    case "builtin_search": return value ? "开启" : "关闭";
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
        row.category, row.indexer_ids?.join("、"), row.root,
        row.official && ("官方工具 · " + driveDestination(row)),
        row.driver === "fnos" && "只读交接",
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
  if (draft.downloaders?.length) {
    if (draft.downloaders.some(row => !row.revoke && !row.drain)) {
      box.append(hint("应用时会核对接收新任务的下载器连接和挂载，并保存核对结果。"));
    }
    const target = status.download_overrides;
    if (target) {
      const fields = [target.save_path && "目录 " + target.save_path, target.category && "分类 " + target.category];
      box.append(hint("由部署管理的下载设置会用于所有实例。新增实例的初始值也会采用这些设置。" + fields.filter(Boolean).join("，")));
    }
  }
  if (draft.default_downloader_id) {
    const id = draft.default_downloader_id;
    const device = [...(draft.downloaders || []), ...(status.draft.downloaders || [])].find(d => d.id === id);
    const note = device?.driver === "fnos" ? "飞牛下载只支持交接已完成文件，不能自动接单。" : "";
    box.append(hint(note + "新默认值只影响新任务。"));
    const old = report.previous_downloader;
    if (old) {
      const jobs = old.job_ids || [];
      box.append(hint(old.count
        ? "仍有 " + old.count + " 个任务依赖 " + old.instance_id + "，请保留这台下载器。"
        : "当前没有任务依赖 " + old.instance_id + "。"));
      if (jobs.length) {
        const label = jobs.length < old.count ? "查看前 " + jobs.length + " 个任务号" : "查看任务号";
        box.append(element("details", "", element("summary", "", label), hint(jobs.join("、"))));
      }
    }
  }
  switch (report.follow_change) {
    case "enable":
      box.append(hint("首次同步只记录现有收藏。若要保存这些作品，请在同步后单独确认接管。"));
      break;
    case "reset":
      box.append(element("p", "note", "授权范围已变。原有跟随计划将停止，现有收藏需要重新确认接管。已保存的正片会保留。"));
      break;
    case "check_account":
      box.append(hint("已核实是原账号。更新登录后保留原有跟随计划和收藏记录。"));
      break;
    case "switch_account":
      box.append(element("p", "note", "新登录属于另一个账号。确认后将停止原账号的跟随计划，保留手动计划和已保存的正片。"));
      box.append(hint("新账号有 " + report.favorites.count + " 条收藏。首次同步只记录已有收藏，若要保存这些作品，请另行确认接管。"));
      if (!draft.saving && status.draft.saving?.follow) {
        box.append(hint("新账号沿用当前保存设置。" + describe("saving", status.draft.saving)));
      }
      break;
    case "disable":
      if (status.draft.saving?.follow) box.append(element("p", "note", "将停止当前收藏跟随，保留已保存的正片。"));
      break;
    case "preference":
      box.append(hint("新任务按新偏好选片。已有任务和收藏授权保持不变。"));
  }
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
  if (draft.drives?.some(row => row.official && !row.disabled)) box.append(hint("应用时会检查网盘授权和工具能力，不会发起转存。"));
  if (["enable", "reset", "check_account", "switch_account"].includes(report.follow_change)) {
    box.append(hint("应用时会读取收藏，核对飞牛账号和收藏清单。"));
  }
}
