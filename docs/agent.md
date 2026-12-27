# 把日常操作交给 Agent

用户在面板设置账号、目录、保存范围和可选下载器。之后可以关掉面板。Agent harness 只需能够执行 `rk agent` 并读写自己的工作目录。模型由你使用的 harness 提供，ReelKeeper 不需要模型密钥。

## 只开放受限入口

让服务先启动，等 `data/config/agent/rk.sock` 出现。给运行 Agent 工具的独立容器安装相同版本的 `rk`，只读挂载 **agent 子目录**。下面是给工具容器增加的 Compose 字段，路径以[部署模板](compose.md)为例。

```yaml
volumes:
  - type: bind
    source: ./data/config/agent
    target: /limited/agent
    read_only: true
    bind:
      create_host_path: false
environment:
  RK_CONFIG: /limited
```

默认仅服务 UID 可连接。可让隔离的工具容器使用相同的数字 UID，或在服务启动前为 `agent` 目录指定专用组、服务账号为所有者、权限为 `0750`。使用专用组时服务账号也需属于该组，套接字会设为 `0660`。挂载目录而非单个套接字文件，方便服务重启时重新连接。

不要共享 `control/`、主数据库、凭据、备份、服务环境、宿主终端或 Docker 套接字。挂载只读可防文件被改写，通过套接字仍能发起获准操作。如果 Agent 已有宿主管理权限，这个隔离不成立。远程 CI 只有在受控的本地执行器能连接该套接字时才能使用这些操作。不要把管理端口改成公网 API。

## 先让它解释一集

以下命令在受限工具环境里运行。`123` 代表已登记电视剧的 TMDB ID。

```bash
rk agent status --json
rk agent preview --action why --tmdb 123 --season 2 --episode 3 --json
```

状态包含 `revision`、`running_revision`、已验证下载器列表及 `business_health`。配置修订与任务版本分别保护不同的操作。服务不可达、版本不一致、`reason` 提示维护或重载失败时，先查清原因。

单集查询先看 `why.reason` 和 `why.next_step`。有任务时还会返回 `job_id`、`version` 和 `state`。如果已绑定下载器或网盘，按 `why.instance_id` 找原实例，不能根据当前默认下载器猜测去向。

例如用户把默认下载器从书房切到客厅，之前有一集还没有回执。`why.attempt_id` 标记这次尝试。看到 `why.submission_state` 为 `unknown`，应在原实例核对是否接单，避免再提交一份。若有 `why.last_seen_at` 或 `why.next_check_at`，分别表示上次确认外部状态和下次计划核对的时间，单位为 Unix 秒。没有时间证据时不要承诺自动完成。

## 核对未匹配的收藏

飞牛只返回片名或作品还未登记时，可以从已同步的清单查询原因。

```bash
rk agent preview --action unmatched --json
```

有未匹配的收藏时，`count` 给出总条数，`unmatched` 最多列出 100 条。每条的 `ref` 对应管理面板里的八位短码。Agent 看不到片名、飞牛内部编号和匹配确认凭据。短码只供这次核对，重启或换号后请重新查询。

- `can_match=true` 表示飞牛没有提供这部剧的作品编号。请管理员在[收藏跟随](bt.md#跟随飞牛影视收藏)中核对剧名、年份和 TMDB 编号，预览后确认。
- `favorite_unregistered` 表示已有作品编号，先完成作品登记并重新同步。不能改绑到其他编号。
- `authorized=false` 表示尚未授权跟随。匹配原有收藏后，仍需另行预览并确认接管。

查询不访问飞牛。服务尚未取得可信的收藏清单时，先查看 `reason` 和同步状态。受限 Agent 不能提交匹配、接管原有收藏或解除文件保留。

## 预览和提交

例如用户说「以后新任务用书房的下载器」。先从 `downloaders` 找到对应的实例 ID。把下面的 `office` 和 `rev` 替换为本次查询结果。`req` 是这一次变更的唯一编号。预览不会联系下载器。应用切换时，服务会用已保存的凭据重新检查目标连接和挂载。登录失败或发现目录不符时，保留原默认值。没有已完成文件可比对时，面板会提示路径待核对。该实例仍可由管理员设置。Agent 只能切换到已核对挂载的实例。有完成文件后，勾选该设备的「重新核对并保存连接和挂载结果」，再预览并应用。

```bash
rev='填入当前完整修订号'
req='change-42'
printf '%s\n' '{"default_downloader_id":"office"}' > change.json
rk agent preview --base-revision "$rev" --request-id "$req" --stdin --json < change.json
```

核对预览结果与用户要求一致后，提交同一份草稿。

```bash
rk agent apply --base-revision "$rev" --request-id "$req" --stdin --json < change.json
rk agent status --json
```

草稿是一个 JSON 对象，最多 4096 字节。文件放在 Agent 自己的工作目录，写入文件不会触发执行。也可以用 `--downloader office` 替换 `--stdin` 和输入重定向。默认下载器的切换只影响新任务。

想让服务现在检查一次时，把草稿内容改为 `{"action":"check"}`，获取最新修订号并使用新的请求号。预览返回 `check_ready`，确认后返回 `check_queued`。后台会合并同时到达的请求。稍后从 `rk agent status --json` 查看各阶段结果。若没有可运行的阶段，会返回 `schedule_disabled`。

切换时，先看预览中的 `previous_downloader`。其中 `instance_id` 是原下载器，`count` 是仍依赖它的任务总数，`job_ids` 按任务号列出前 100 个。暂停和回执待核对的任务也在内。应用时会再查一次，重复同一请求号会返回首次保存的结果。只要还有任务，就让原下载器保持可用。

| 用户要求 | 单个草稿示例 | 限制 |
| --- | --- | --- |
| 立即检查 | `{"action":"check"}` | 只唤醒已启用的同步、规划和下载阶段。可能访问已授权服务并执行保存任务。关闭的阶段保持关闭 |
| 查看未匹配的收藏 | `{"action":"unmatched"}` | 只可预览，显示面板短码和原因 |
| 解释进度 | `{"action":"why","tmdb":123,"season":2,"episode":3}` | 只可预览 |
| 补一集 | `{"action":"submit","tmdb":123,"season":2,"episode":3}` | 省略 `episode` 时逐集检查这一季。已有决定的集数按原计划处理，保留暂停与排除。其他集数仅在允许手动指定时提交 |
| 暂停 | `{"action":"pause","job_id":7,"if_version":2}` | 只限尚未提交的排队或搜索任务 |
| 重试 | `{"action":"retry","job_id":7,"if_version":3}` | 恢复失败、由 Agent 暂停或等待人工核对的任务。遇到 `submission_review` 或 `verification_review`，先修好下载器或验片工具，再重试原任务。仍需原授权、当前保存规则许可及可用的下载定时器 |
| 修改偏好 | `{"action":"preference","preferred":"1080p"}` | 仅更新面板管理的保存偏好。新任务按新偏好选片。已有任务、收藏授权和最低画质要求保持不变 |

修改画质偏好时，先核对预览中的 `preference`。`previous` 列出原有偏好，`preferred` 是新偏好，`new_jobs_only` 为 `true` 表示只影响之后创建的任务。例如从 2160p 调到 1080p，已在排队的任务仍按原来的画质要求执行。

有种子文件时，管理员可单独开放受限收件目录。以文件 SHA-256 的 64 位小写十六进制值为文件名，后缀 `.torrent`，放到服务的 `inbox/`。提交草稿的 `inbox_id` 填摘要。仅在获准接受未知做种人数时加入 `"accept_unknown_seeders":true`。预览只读本地清单和授权。申请整季时，跳过已暂停或关闭的集数。如果种子无法覆盖其余符合条件的集数，返回 `torrent_selection_invalid`，本次不建单。可指定 `episode` 单独提交。执行前还会检查下载器的选集能力。分享链接、令牌、账号及目录不进入草稿。

同一次提交丢失响应时先查状态。已完成的原请求可用原编号、原修订和完全相同的草稿取回结果。编号与内容冲突或请求中断时，先核对当前任务和外部回执。不要用新编号盲目重发。配置被别人改过时重新读取版本、重新预览。
