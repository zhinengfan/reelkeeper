# 配置与命令行参考

## 配置目录

`rk` 按顺序选择 `--config`、环境变量 `RK_CONFIG`、默认目录 `/var/lib/reelkeeper`。Docker 镜像将 `RK_CONFIG` 设为 `/config`。命令行参数只在当前进程生效。

使用 [Compose 模板](compose.md)时，宿主机的 `data/config/` 对应容器的 `/data/config`，由模板指定 `RK_CONFIG`。可以先在面板完成设置，按需调整下表中的文件。其他指南中的 `rk` 命令可以在部署目录加上 `docker compose exec reelkeeper` 前缀。例如，检查当前配置可以运行下面的命令。

```bash
docker compose exec reelkeeper rk rules validate
```

`--config` 也接受 YAML 文件路径。读取来源的命令使用该文件，其他配置和登记库仍取自同一目录。支持 `--sources` 的命令优先使用它指定的来源文件。

| 文件或目录 | 用途 |
| --- | --- |
| [sources.yaml](../configs/sources.example.yaml) | 来源、发现列表、下载器、媒体目录和播放地址。 |
| [rules.yaml](../configs/rules.example.yaml) | 匹配、来源选择、下载许可、容量和清理策略。路由按顺序只采用第一条命中规则。 |
| [corrections.yaml](../configs/corrections.example.yaml) | 片名与作品 ID 的纠错记录。 |
| [hooks.yaml](../configs/hooks.example.yaml) | 事件通知的接收端。模板没有启用订阅。 |
| [selection.cms.yaml](../configs/selection.cms.example.yaml)、[selection.bt.yaml](../configs/selection.bt.example.yaml)、[selection.pan.yaml](../configs/selection.pan.example.yaml) | 各类来源的候选筛选规则。 |
| `registry.db` | SQLite 登记库，记录作品、分集、文件、任务和事件。 |
| `downloads/` | 下载任务的私有文件和锁。待验片文件与视频升级回退文件放在[媒体目录旁的暂存区](bt.md#配置挂载)。 |
| `credentials/` | 服务私有凭据和工具账号。配置文件中仅引用标识。单独保护和备份此目录。 |
| `agent/`、`control/` | 受限 Agent 和管理员各自的本地套接字。只向 Agent 分享前者。 |
| `db-snapshots/`、`runtime-health/` | 自动快照和业务健康记录。 |

`rk rules validate` 检查配置。警告不会改变退出码。缺少 `registry.db` 时，先核对配置目录和容器挂载。`rk db check` 只检查已有数据库，不创建或升级数据库。

### 共享配置目录

新建凭据、下载私有文件和备份时，`rk` 默认请求文件权限 `0600`、目录权限 `0700`。你可以按需让其他设备或服务访问。系统允许读写时，`rk` 不会因为权限数字不同而拒绝运行，也不会自动改回默认值。

日志中的 `storage.permissions` 会提示文件类别和实际权限。例如，NAS 把文件建成 `0700`，多出的执行权限只属于文件所有者。设为 `0777` 则可能允许其他账号读取凭据或修改配置，请确认共享范围符合你的意图。普通 YAML 和运行中的登记库允许 `0644` 只读共享。共享目录不会授予面板管理权，文件类型、内容摘要和账号归属仍会按原规则核对。

## 来源与播放地址

| 配置 | 含义 |
| --- | --- |
| `fntv.media_root` | 运行 `rk` 的进程看到的媒体根目录。容器中使用容器内的绝对路径。 |
| `--addr` | `rk serve` 的监听地址，默认为 `:7570`。 |
| `playback.serve_url` | 写入 `.strm` 的服务地址，必须能从播放器访问，例如 `http://nas.example:7570`。 |
| `cms` | CMS 视频站点列表。手动查源可用 `--site` 限定一个已启用的站点。 |
| `builtin_search`、`search_permissions` | 先用 `rk source catalog` 查看内置目录，只启用获准访问的来源。 |
| `pan` | 可选的外部 PanSou 搜索服务。搜索只登记私有引用。 |
| `drives` | 夸克、百度和阿里网盘的交件目录。旧 `transfer.qas` 和 `pan[].mount_root` 已停用。 |
| `indexers`、`downloaders`、`default_downloader_id` | 分开设置 BT 搜索、下载和默认实例。新任务使用当前默认值。下载还需要[配置路由和授权](bt.md)。 |

播放器地址取第一个非空值，依次为 `--serve-url`、`RK_SERVE_URL`、`playback.serve_url`。无效值会阻止写入。地址不能含凭据、查询参数或片段。回环地址、通配监听地址和简写 IPv4 地址也无效。单独传给 `rk serve` 的参数不会传给其他命令。

`rk episode backfill` 和 `rk library reconcile --rebuild` 在缺少地址时可能显示已有文件中的地址。命令最多检查前三条登记，每份文件最多读取 4 KiB。地址一致且通过校验时只显示协议、主机和端口。命令不会访问或采用该地址。执行前仍需显式配置。

## 来源地址与限流

[来源模板](../configs/sources.example.yaml)中的 `.example` 地址只展示格式。CMS 示例默认关闭，网盘搜索和 Classic RSS 示例已注释。

| 功能 | 配置 |
| --- | --- |
| CMS | 填写 `cms[].api` 和站点要求的 `referer`，再设置 `alive: true`。镜像共享同一个站点的 `api_policy`。其中 `playback` 限制播放请求，`background` 限制后台请求。未配置的用途只受单个接口的限流约束。 |
| 网盘搜索 | 可在面板启用内置搜索并选择来源，也可在 `pan[].base` 填写外部 PanSou 服务根地址。 |
| Classic RSS | 设置环境变量 `MIKAN_BASE`，填写服务根地址。程序自动追加 `/RSS/Classic`。`rk discover pull` 优先使用 `--mikan-base`。`--source all` 在没有地址时跳过这项。 |

## 网盘文件交件

在面板给每个网盘设置一个本地可读目录。目录与媒体库、配置目录分开。例如把已完成的文件放在示例实例 `personal` 的根目录，检查作品和集号后运行下列命令。

```bash
rk episode fetch --source pan --tmdb-id 123 --season 1 --episodes 2 --instance personal --file S01E02.mp4
```

命令按单集建任务。执行器核对文件、验片并登记，保留原文件。只查分享时，传 `--title` 并省略 `--episodes`。已有可用的官方工具授权时，可把选定结果中的 `source_id` 传给 `--share-id`，同时指定作品和季集。私有分享地址和提取码不进入命令输出。

## 定时任务

| `rk serve` 参数 | 默认值 | 行为 |
| --- | --- | --- |
| `--auto-interval` | `15m` | 定期处理作品，可能联网并写入媒体库。显式 `0` 还会暂停自动收藏同步和新建保存计划。配置了 `discover` 来源或指定 `--auto-discover` 时，每轮先拉取列表。 |
| `--download-interval` | 读取持久设置 | 未开自动保存时默认停用。显式 `0` 停止保存规划和下载执行，正值覆盖执行周期。 |

`--download-save-path` 和 `--download-category` 分别覆盖所有 BT 下载器的目录和分类。面板把这些值标成「由部署管理」。已有实例保留原配置，新建实例会将部署给出的值用作初始配置。改动目录或分类后，请在面板重新核对挂载。已有任务仍认原来的目标。

在面板开启定时保存后，`automation.enabled` 为真。默认每 15 分钟同步收藏、每 15 分钟规划、每分钟推进任务，可分别调整。关闭面板不会暂停服务。使用 `rk panel open` 检查实际周期、阻塞原因和受部署管理的字段。启动参数优先于面板。

只启用飞牛媒体库同步时，服务按 `--auto-interval` 的周期同步，面板单独显示同步结果。开启定时保存后，改用单独设置的同步周期。

单次运行 `rk auto` 会推进作品状态。`--discover` 启用发现，`--download` 推进已获准的保存计划和任务。启用收藏跟随后，`rk auto --download` 会先同步飞牛收藏和观看进度。同步失败时暂停跟随，手动计划仍按授权执行。`--dry-run` 跳过收藏同步和下载，预览其他步骤时仍可能联网。示例规则默认关闭下载。

## 飞牛连接和签名

`rk library sync` 同步收藏和观看进度。`rk scan trigger` 请求扫描，省略 `--library` 时请求全库扫描。在设置面板填写飞牛地址、登录令牌和当前客户端的两个签名参数。也可通过 `FNTV_BASE`、`FNTV_TOKEN`、`FNTV_AUTHX_SALT` 和 `FNTV_AUTHX_API_KEY` 注入。环境变量优先，同一数据目录下的命令可以复用面板保存的凭据。换地址后需为新服务器单独授权。

跟随收藏时，更新登录信息的预览会连接飞牛，核对账号和收藏列表。同一个账号续期会保留跟随计划。换账号时，请核对新的收藏数量并确认。旧账号的跟随计划会停止，手动计划和正片保留。新账号原有的收藏需要另行接管。

| 命令 | 飞牛地址的查找顺序 |
| --- | --- |
| `rk library sync` | `--base`、`FNTV_BASE`、`sources.yaml` 的 `fntv.base`。 |
| `rk scan trigger` | `--base`、`FNTV_BASE`、`sources.yaml` 的 `fntv.base`、内置默认值。 |

只填写媒体目录不会启用飞牛影视同步。配置服务地址、凭据或收藏跟随后，服务默认开启同步。没有可用令牌时，同步命令跳过同步并返回成功，主动扫描命令报错。`fntv.sync_user_state: false` 关闭服务定时同步，仍可手动同步。扫描返回 `triggered: true` 仅表示请求已受理。进度和结果以媒体服务器为准。

## 输出与退出码

帮助和提示使用英文。片名、路径、备注和原始日志保留原文。`rk status` 会检查已配置的飞牛服务，`-v` 展开设置、来源和最近事件。`library list`、`artifact verify` 和 `episode backfill` 也支持 `-v`。

`--json` 把结构化结果写到标准输出。警告和提示写到标准错误。两个输出流应分开读取。若命令在生成报告前被拒绝，标准输出可能为空。报告已说明错误时，标准错误也可能为空。

| 退出码 | 通常含义 |
| --- | --- |
| `0` | 命令或预览已完成。仍需检查报告中的失败和跳过项。 |
| `1` | 执行失败或部分失败。已完成的操作可能仍然有效。 |
| `2` | 参数或配置无效。 |

`discover pull --source all --json` 可能在部分来源失败时返回 `0`，失败信息在 `errors`。`auto --json` 另有 `failed` 和维护结果。[播放复验](artifact-verify.md)和[撤下与恢复](cli-contract.md#退出码与批量结果)有各自的结果字段。

`rk version` 和 `rk --version` 显示版本、提交、构建时工作树状态及目标平台。缺少构建信息时，版本可能显示 `dev`，提交和改动状态显示 `unknown`。`rk version --json` 用 `null` 表示未知的 `dirty`。
