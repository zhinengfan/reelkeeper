# 把电视剧保存为本地视频

**收藏只表示你喜欢这部剧。** 你可以用 `rk episode fetch --source bt` 授权一次下载，或用 `rk library save enable` 授权持续保存。下面的示例使用飞牛收藏筛选作品。Prowlarr 负责搜索，qBittorrent 负责下载，不依赖网盘挂载。

```mermaid
flowchart TD
	A["同步收藏"] --> B["查看已登记的电视剧"]
	B --> C{"授权范围"}
	C -->|未授权| D["保留收藏"]
	C -->|仅这次| E["指定季和集"]
	C -->|持续保存| F["自动任务检查保存计划"]
	E --> G["检查路由、播出时间和已有视频"]
	F --> G
	G --> H["核对种子文件清单和集号"]
	H --> I["检查空间，向下载器提交选集"]
	I --> J["逐集验片并登记视频"]
```

## 准备运行环境

1. 在 Linux 上运行 `rk`。确认 `ffprobe -version` 和 `ffmpeg -version` 能执行。[镜像](../Dockerfile)已安装这两个程序。非 Linux 环境无法通过下载执行器的磁盘空间检查。
2. 新部署先[复制配置模板](compose.md#1-分开存放源码与配置)，再按下文调整挂载。已有部署保留原配置，升级前先[备份](operations.md#下载登记库升级)。
3. 在 [sources.yaml](../configs/sources.example.yaml) 的 `bt` 段填写 Prowlarr 和 qBittorrent 地址。给 qBittorrent 设置专用分类。配置相同的分类和保存路径。
4. 在运行 `rk` 的环境设置 `PROWLARR_API_KEY`、`QB_USERNAME`、`QB_PASSWORD`。即使 qBittorrent 允许匿名访问，也需要设置账号和密码。
5. 准备足够的空间，计入下载预分配、在途任务、暂存副本和规则要求的剩余空间。检查同一个包时下载预留只计算一次。相邻文件可能因共用分块而占用少量空间。

### 配置挂载

`rk` 和 qBittorrent 必须能通过相同的绝对路径访问同一份下载文件。`rk` 只需读取下载源文件。它还需要读写配置目录、暂存目录和媒体根。

`downloads/staging` 和媒体根之间必须支持硬链接。即使在同一块磁盘上，分开挂载也可能阻止建立硬链接。下例替换 [Compose 模板](../docker-compose.example.yaml) 中的 `volumes`，并在服务下设置 `command` 和 `environment.RK_CONFIG`。合并环境变量时保留原有凭据设置。

```yaml
volumes:
  - /srv/reelkeeper:/work
  - /srv/torrents:/data/download:ro
environment:
  RK_CONFIG: /work/config
command: ["serve", "--config", "/work/config", "--addr", "0.0.0.0:7570", "--auto-interval", "0"]
```

- 在宿主机的 `/srv/reelkeeper/config` 放置配置。已有部署先确认这里是正确的登记库，避免误建空库。
- 把 `fntv.media_root` 设为 `/work/media`，把 `bt[].downloader.save_path` 设为 `/data/download`。预先创建这两个目录。
- 给 qBittorrent 可写挂载 `/srv/torrents`，容器内路径为 `/data/download`。让媒体服务器只扫描 `/srv/reelkeeper/media` 对应的目录。

以下命令都在 `rk` 的运行环境中执行。使用这个容器示例时，后续命令用 `docker compose exec reelkeeper rk` 替换开头的 `rk`。

## 预览一集

先[登记电视剧](streaming.md#2-匹配作品)。跳过串流写入步骤。再设置[飞牛连接和签名](configuration.md#飞牛连接和签名)。在 [rules.yaml](../configs/rules.example.yaml) 中修改以下字段，保留其他下载限制和验片设置。

路由只使用第一条命中规则。将收藏规则放在地区和标签规则之前，收藏作品就会优先走 BT。这条规则要求本地已同步该剧的收藏状态。

```yaml
routing:
  - when: {favorited: true}
    action: download
    prefer: [bt]
    target_quality: 1080p
download:
  auto: false
  kinds: [bt]
  allow_pack: manual
  quality_upgrade: manual
```

```bash
rk rules validate
rk library sync
rk library state --favorited --json
```

确认目标剧已出现在收藏中。将下文的 `123` 换成这部剧的 TMDB ID。首次匹配可能只登记了剧名。BT 下载还要求目标集已登记，且播出日期已知并已到。保留 `TMDB_API_KEY`，先预览第一季的日期。

```bash
rk episode dates --title 123 --season 1
```

确认作品和季号后，写入该季有日期的分集。已有完整分集记录时，只需运行第二条命令。

```bash
rk episode dates --title 123 --season 1 --apply
rk library show --title 123 --season 1 --episodes
```

确认第 12 集有记录且已经播出。缺少记录时会显示 `episode_unregistered`，未播或日期未知时会显示 `episode_unaired_or_unknown`。

下面的下载预览会查询索引、读取种子元数据，必要时还会查询下载器能力。它不会创建任务、添加种子或记录下载决定。

```bash
rk episode fetch --source bt --tmdb-id 123 --season 1 --episodes 12 --dry-run --json
```

检查 `candidates[].confirmed` 和 `candidates[].selected`。即使候选是整季合集，本例也只应选择第 12 集。若没有可用候选，先检查下列条件。

- `download.kinds: []` 关闭下载。`allow_pack: false` 仅允许单集，`manual` 允许手动选包，`auto` 还允许有效的持续保存计划选包。布尔值 `true` 不会启用选包。
- 合集需要 qBittorrent 报告的 Web API 版本在 2.8.2 到 2.17.x 之间。`rk` 还会核对停止状态、文件路径、大小、编号和优先级。
- 单集和合集都需要 v1 种子的真实文件清单。仅有磁链且无法读取清单时会显示 `manifest_unavailable`。有种子文件和磁链时优先读取文件并核对哈希。
- 混合种子、一个视频包含多集、单集被拆开或集号不明确时都会跳过。只有 `EP12.mkv` 这样的文件名时，还要从目录核实季号。

## 授权一次下载

确认目标和文件选择后，去掉 `--dry-run`。以下命令会创建或复用任务并等待入库。

```bash
rk episode fetch --source bt --tmdb-id 123 --season 1 --episodes 12 --wait
```

`--wait` 默认等待 30 分钟，超时不会取消任务。不加 `--wait` 时，命令返回任务或跳过原因。用 `rk download run --once` 推进一轮，也可以交给常驻执行器。

`--episodes` 可填 `12`、`8-14`、`8,10,12-14` 或 `all`。`all` 只处理本次已登记的本季剧集，跳过未播、已排除和已有正片的集。已有 `.strm` 时仍可补视频，原链接保留。多个包覆盖同一集时只选一次，验片确认损坏后才为失败的集换源。

## 持续保存

1. 在 `sources.yaml` 填写播放器可访问的 `playback.serve_url`。
2. 把 `download.auto` 改为 `true`。需要从合集补集时，将 `allow_pack` 改为 `auto`。
3. 确认要授权的范围。以下命令为第一季启用保存计划，并显示计划编号和当前版本。

```bash
rk library save enable --tmdb 123 --season 1 --quality 1080p
rk library save status --tmdb 123 --json
```

`rk auto --download` 会运行完整的自动任务，可能处理其他作品和来源。需要持续追剧时，给现有 `rk serve` 设置 `--auto-interval 30m --download-interval 15s`。前者定期检查保存计划，后者推进已有任务。只开后者不会定期为新集建单。

暂停新任务用 `rk library save pause --id 7 --revision 1`。把编号和版本换成 `save status` 显示的值。取消收藏会影响路由，已授权的计划仍保留。

## 升级已有视频

已有视频默认跳过。只升级一集时，先预览更高的目标画质。

```bash
rk episode fetch --source bt --tmdb-id 123 --season 1 --episodes 12 --upgrade 2160p --dry-run
```

确认后把 `--dry-run` 换成 `--wait`。`quality_upgrade: auto` 会对所有符合条件的持续计划启用升级。普通手动命令仍需明确指定 `--upgrade`。

`rk` 会核对原入库记录、文件摘要和实测分辨率。若旧记录没有实测画质、归属不明或新旧路径相同，保留原版。新版实测画质须高于原版并达到目标。`rk` 先用硬链接备份旧版，登记新版后才撤下可核实的旧路径。`*.rollback` 备份不会自动删除。做种源文件保留。

## 查询或取消任务

```bash
rk download why --tmdb 123 --season 1 --episode 12 --json
rk download list --tmdb 123 --json
```

`why` 只读本地记录。`current` 是当前收藏和授权，`rounds` 是历史决定，`last_search` 是最近一次实际搜索，`jobs` 是各次尝试和入库结果。`no_history` 表示没有历史记录。只有查询完整且返回零条才显示 `no_results`。遇到 `partial` 先检查失败、遗漏或过期提示。

默认显示最近 3 轮，`--limit` 最大为 10。把 `next_before` 传给 `--before` 翻页。每轮同一季最多记录 128 集、24 条查询和 48 个候选的细节，选中项优先。全库保留最近 512 轮搜索明细。更早的记录保留决定和数量。

取消前核对任务编号。例如 `rk download cancel --job-id 42` 会取消指定任务，保留种子和文件。持续计划仍有效时，该集以后可能重新安排。`rk` 只调整可核实归属且未被手工干预的共享种子。若 `selection_pending` 为 `true`，本地需求已撤销，但下载器可能还在运行。到 qBittorrent 核对任务。手工暂停的任务不会自动恢复。
