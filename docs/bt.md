# 把电视剧保存为本地视频

ReelKeeper 将每一集分别排队、验片和登记。文件可以来自网盘、BT 或已完成的本地交件。原件和已有的 `.strm` 保留。只使用有权下载和保存的内容。

## 准备运行环境

先[安装服务](compose.md)、[登记电视剧](streaming.md#2-匹配作品)。无需先写入播放链接。以下命令在服务环境中运行。使用 Compose 时，可将 `rk` 换成 `docker compose exec reelkeeper rk`。

打开 `rk panel open`，选择「保存到本地」。在「资源与账号」里按需设置来源和下载器，在「什么时候保存？」里选择授权方式、允许的渠道、偏好画质和最低画质。测试连接和目录后预览并应用。无需同时启用多种渠道。

| 现有条件 | 最少配置 |
| --- | --- |
| 已有完整视频 | 选择一条[目录交件](#目录交件)路径，允许对应渠道手动保存 |
| 已有种子文件 | 支持提交和选集的下载器，允许 BT。跳过索引器 |
| 希望自动搜索 BT | 一个或多个 Prowlarr、Torznab 或 Jackett 入口，以及下载器 |
| 希望自动查网盘 | 选择[内置搜索来源](pansearch.md)或配置外置 PanSou。自动转存还需对应账号的工具和授权 |
| 只想让新增收藏自动保存 | 配好至少一条可执行路径，再按[跟随飞牛影视收藏](#跟随飞牛影视收藏)设置 |

### 配置挂载

[镜像](../Dockerfile)提供 `ffprobe` 和 `ffmpeg`。使用本地磁盘，空间需能容纳下载预分配、待验片文件、正片和策略要求的剩余空间。打开「测试连接与环境」验证可读、写入和硬链接条件。缺工具、目录不可读或空间不足时请先修复环境。

新安装模板用一个挂载容纳 `/data/config/downloads/staging` 和 `/data/media`。二者必须能建立硬链接。为每个交付者设置独立的收件目录。比如在宿主机新建 `data/incoming/home`，让 BT 下载器和 ReelKeeper 都通过 `/data/incoming/home` 看到同一份文件。下载器只需写入自己的目录。请勿授予它整个媒体库和服务私有目录。

### 选择下载器与索引器

多个实例平级，默认实例由用户选择。每个实例有独立的 ID、位置和专用分类。新任务使用当时的默认值。切换默认值后，已排队、已提交和待核对的任务继续找原实例。替换服务器、账号或路径时新建实例，等旧任务处理完再停用旧实例。

如果新默认实例缺少登录凭据，原机已绑定的任务仍能继续。需要默认实例的 BT 新单会等待配置恢复，系统不会代选另一台机器。仅配置了 BT 时，面板会显示规划已暂停，下载检查继续运行。

- **qBittorrent** 使用 Web API 地址、用户名、密码、保存路径和分类。合集要能停止添加、按文件选集并回读。若版本或能力检测失败，不启动整包。
- **Transmission** 使用 RPC 地址及对应授权。支持的路径需要 RPC 17 的标签能力，能停止添加并核对所选文件和任务归属。
- **飞牛下载** 按[飞牛的安装说明](https://github.com/fnnas-labs/fnos-cli-skill)准备 `fnos-cli`，让服务账号能在 `PATH` 中找到它，并使用与实例 ID 同名、已授权的配置。当前可探测和交接完成的文件。尚不能可靠确认新任务归属时，由用户在飞牛下载，按下节交件。探测通过不会自动取得下单权限。

索引器和下载器分别配置。Prowlarr 按启用的索引器查询，某一来源超时会保留其他结果。Jackett 使用 Torznab 入口。遇到 `partial` 查看未完成的来源，`search_failed` 表示整次搜索失败。下载器可以不接搜索服务。

## 目录交件

夸克、百度和阿里网盘都可使用本地目录。将已完成的单集放入对应实例根目录。例如 `personal` 指向 `/data/incoming/personal`。核对文件归属后，指定相对于该目录的文件名。

```bash
rk episode fetch --source pan --tmdb-id 123 --season 1 --episodes 12 \
  --instance personal --file S01E12.1080p.mp4
rk download run --once
```

若视频来自飞牛下载等下载工具，使用 `--source bt` 和对应下载器实例 ID。一次交付一集，避免用未写完的文件。执行器会分步推进。没有开启定时执行时，按任务状态继续运行 `rk download run --once`。

已授权的网盘保存计划也可读取完成清单。文件完整落地后才写入实例根目录下的 `.rk-ready/123-s1-e12.json`。先写临时文件，再在同一目录改名发布。以下仅为结构示例，字节数、文件名和 64 位十六进制 SHA-256 必须对应实际文件。清单不能代替保存授权。

```json
{
  "drive": "personal",
  "tmdb": 123,
  "season": 1,
  "episode": 12,
  "file": "S01E12.1080p.mp4",
  "bytes": 123456789,
  "sha256": "替换为完成文件的实际摘要",
  "quality": "1080p"
}
```

## 网盘搜索和转存

搜索不会赋予下载权限。用 `rk source catalog --json` 查看内置清单，先在面板选中有权访问的来源。`rk source search --query '示例剧' --json` 可检查搜索进度。需要可引用的分享结果时，使用以下命令。

```bash
rk episode fetch --source pan --title '示例剧' --json
```

先核对结果中的 `provider` 和 `source_id`。需要查询下一批时，按[续查说明](pansearch.md#手动续查)使用 `search.next_cursor`。

- 百度和夸克已授权对应工具时，可以使用 `rk episode fetch --source pan --tmdb-id 123 --season 1 --episodes 12 --share-id 7 --instance personal`，把 `7` 和 `personal` 换成实际编号和对应的授权实例。
- 阿里网盘使用[目录交件](#目录交件)。先用已有工具取得完整文件，再用 `--instance` 和 `--file` 指定它。阿里网盘的搜索编号不能用于 `--share-id`。

分享地址和提取码保留在服务私有目录。只选择符合目标作品、季集和保存要求的文件。自动搜索时仍需有有效的保存授权。

**工具授权是可选项。** 默认镜像不随附下表的工具。管理员需要在 `rk serve` 所在的环境安装兼容的工具，并让服务用户可执行。工具目录可只读挂载。当前适配器会检查以下版本和能力。

| 网盘 | 工具与默认目录 | 可覆盖的环境变量 |
| --- | --- | --- |
| [百度网盘](https://github.com/baidu-netdisk/bdpan-storage) | `bdpan` 3.9 或更新的 3.x 版本。`/opt/reelkeeper/skills/baidu-drive` 的 `VERSION` 为 `v1.7.8` | `RK_BAIDU_EXECUTABLE`、`RK_BAIDU_SKILL_DIR` |
| [夸克网盘](https://github.com/quark-clouddrive/quarkclouddrive_offical) | Node.js 16 或更高。`/opt/reelkeeper/skills/quarkclouddrive`，`SKILL.md` 标注 `1.0.26`，含 `scripts/quark-drive.cjs` | `RK_QUARK_EXECUTABLE`、`RK_QUARK_SKILL_DIR` |
| 阿里网盘 | 用已授权的客户端交付完整文件 | 无需额外工具配置 |

只用[目录交件](#目录交件)时可以跳过这些工具和网盘登录。需要转存时，在服务所在的容器或主机里检查安装。把工具装到聊天用的电脑上，NAS 不会自动获得它们。

- 百度的[登录脚本](https://github.com/baidu-netdisk/bdpan-storage/blob/main/skills/baidu-drive/scripts/login.sh)需要 `/bin/bash`，以及 `python3` 或 `node` 中的一种。请把解释器装在 `bdpan` 所在目录、`/usr/bin` 或 `/bin`。可执行文件名必须为 `bdpan`。
- 夸克的 `RK_QUARK_EXECUTABLE` 指向 `node`。两个网盘的 `_SKILL_DIR` 都指向含有对应版本文件和 `scripts/` 的目录。更新工具后先在面板重新测试。

覆盖路径必须是容器内绝对路径。只在服务进程参数与其他用户、Agent 和日志采集端隔离的环境中显式开启 `RK_DRIVE_PRIVATE_ARGS=1`。部分工具会通过进程参数接收私有分享信息。无法隔离时使用目录交件。

在面板里选择账号并按界面提示授权，检查目标目录和工具能力。不要将个人登录信息写进示例或命令行。每个实例使用单独的服务私有目录。工具缺失、版本不符、账号失效或无法确认目标身份时，查看面板给出的待处理项。转存和取件分别记录回执。回执不明时先在原账号核对，不重发同一请求。原有 QAS 转存、挂载扫描和自动删除逻辑已停用。

## 预览一集

开启「允许手动指定作品、季或单集」，勾选 BT 渠道。先确认目标剧已登记。将下文的 `123` 换成实际 TMDB ID。新登记的作品可能只有剧名。保存时需要对应的集号和已到的播出日期。配置 TMDB 凭据后可预览第一季日期。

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
- 使用 qBittorrent 下载合集时，要求其报告的 Web API 版本在 2.8.2 到 2.17.x 之间。`rk` 还会核对停止状态、文件路径、大小、编号和优先级。
- 单集和合集都需要 v1 种子的真实文件清单。仅有磁链且无法读取清单时会显示 `manifest_unavailable`。有种子文件和磁链时优先读取文件并核对哈希。
- 混合种子、一个视频包含多集、单集被拆开或集号不明确时都会跳过。只有 `EP12.mkv` 这样的文件名时，还要从目录核实季号。

手头已有 v1 种子文件时，可以跳过索引器。先放入只有服务可以读取的路径，下面以容器内的示例路径演示。

```bash
rk episode fetch --source bt --tmdb-id 123 --season 1 --episodes 12 \
  --torrent /data/incoming/example.torrent --dry-run --json
```

核对文件清单、集号和来源。仅在愿意接受做种人数未知时，去掉 `--dry-run` 并加上 `--accept-unknown-seeders`。这个选项只对本次文件生效。没有可核对的文件清单时，不会先下载整季再筛选。

## 授权一次下载

确认目标和文件选择后，去掉 `--dry-run`。以下命令会创建或复用任务并等待入库。

```bash
rk episode fetch --source bt --tmdb-id 123 --season 1 --episodes 12 --wait
```

`--wait` 默认等待 30 分钟，超时不会取消任务。不加 `--wait` 时，命令返回任务或跳过原因。用 `rk download run --once` 推进一轮，也可以交给常驻执行器。

`--episodes` 可填 `12`、`8-14`、`8,10,12-14` 或 `all`。`all` 只处理本次已登记的本季剧集，跳过未播、已排除和已有正片的集。已有 `.strm` 时仍可补视频，原链接保留。多个包覆盖同一集时只选一次，验片确认损坏后才为失败的集换源。

## 跟随飞牛影视收藏

1. 在面板设置飞牛影视地址、令牌和签名参数，启用用户状态同步。点击测试，确认当前账号的收藏列表完整可读。飞牛影视授权与飞牛下载工具分开。
2. 在保存选项里开启「跟随飞牛影视新增收藏」，选季、渠道和画质。希望优先 4K、能接受 1080p 时，偏好填 `2160p`，最低填 `1080p`。只接受 4K 时，两项都填 `2160p`。若允许自动从合集中选择，启用对应选项。
3. 开启定时执行，确认同步、规划、执行三个周期均未被命令行停用。检查预览列出的旧规则和冲突，确认后应用。已有禁止项和播放规则保留。
4. 首次可信的全量同步只记录基线。需要补已有收藏时，另行预览并确认接管。先核对作品、所选季、待补集数和去向。容量根据同季已验片样本估算，没有样本时显示未知。没有匹配作品或分集记录时先完成登记。
5. 此后新收藏触发跟随计划。后台只安排允许的已播缺集。手动设置优先。可靠确认的取消收藏会结束对应跟随，已发布正片仍受保护。账号变化、结果缺页或身份无法确认时，先检查同步状态。

飞牛只提供片名时，打开「测试与应用」里的「收藏跟随」，展开「核对未匹配的收藏」，选择同一部已登记剧集。核对作品名、年份、TMDB 编号和影响的季，点击「预览匹配」后确认。服务会再次检查账号和收藏列表。新收藏按已有授权处理，原有收藏只记录对应关系，需要再确认接管才会跟随。

如果飞牛已给出 TMDB 编号，但本地未登记，先登记对应作品并重新同步。可让 [Agent 查询未匹配条目](agent.md#核对未匹配的收藏)，按面板短码定位。

新增收藏后，以下命令分别检查本地收藏、保存授权和某一集为何未下载。

```bash
rk library state --favorited --json
rk library save status --tmdb 123 --json
rk download why --tmdb 123 --season 1 --episode 12 --json
```

看到保存授权后仍未排队，检查分集日期、保存规则、渠道及旧任务。旧部署要特别检查 `--download-interval=0` 和 `--auto-interval=0`。缺 TMDB 元数据、未证实的新收藏或仅播放的路由均不会自动扩权。

要长期关闭某一集的自动保存，或取消某份文件的收藏保留，见[管理员预览与确认](save-decisions.md)。两项操作都不会删除现有文件。

## 持续保存

也可以不依赖收藏，单独为一季建立计划。先启用「自动补齐已授权的保存计划」和定时执行。用下面的命令授权第一季，记下计划编号和当前版本。

```bash
rk library save enable --tmdb 123 --season 1 --quality 1080p
rk library save status --tmdb 123 --json
```

暂停新任务用 `rk library save pause --id 7 --revision 1`。把编号和版本换成实际值。取消收藏不会取消这类手动计划。

面板管理的保存路由使用 `purpose: save`，区分单次 `manual`、手动计划 `intent` 和跟随 `follow_favorite`。`download.kinds` 列出允许渠道，`download.auto_grants` 限制自动授权。`preferred_quality` 是偏好，`min_quality` 是下限。旧 `target_quality` 仍可读取。影片实测尺寸和其他独立硬性要求仍需通过。

只改偏好时，原有跟随计划会继续生效，新集和新收藏按新偏好选片。已经排队或下载中的任务保留原偏好。更换账号、改变授权季、最低画质或许可渠道时，面板会提示重新建立收藏基线。请检查已收藏的作品，按需重新接管。已保存的文件仍会保留。

一次性运行 `rk auto --download` 会检查整个登记库并推进已授权任务。常驻服务使用[各阶段周期](configuration.md#定时任务)。不要同时用多个进程定时执行同一登记库。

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

取消前核对任务编号。例如 `rk download cancel --job-id 42` 会取消指定任务，保留种子和文件。持续计划仍有效时，该集以后可能重新安排。`rk` 只调整可核实归属且未被手工干预的共享种子。若 `selection_pending` 为 `true`，本地需求已撤销，但下载器可能还在运行。到原下载器核对任务。手工暂停的任务不会自动恢复。

### 下载器上已有任务或回执丢失

先用 `rk download show --job-id 42 --json` 查原实例、尝试编号和版本。遇到未知外部结果时，新尝试会被拦住。先在原设备或账号确认任务是否已受理、是否仍在执行。已发布却登记失败的文件要保留现场，避免重新下载。媒体扫描发出后仍需到媒体服务器核对是否已入库。

只有管理员掌握独立证据时才可使用 `rk download resolve --attempt 9 --if-version 3 --outcome not_sent`，替换为实际尝试编号和任务版本。`not_sent` 表示确认从未发出，`ended` 表示确认外部动作已经结束。这会释放对应占位，不会停止外部任务或删除文件。证据不足时保持等待。

已入库剧集用过的 BT 合集即使在原机上查不到，也仍绑定原机。确认原机任务已结束并移除后，用每集对应的 BT 尝试编号和任务当前版本分别执行 `rk download resolve --attempt 9 --if-version 3 --outcome ended`。如果这集的 BT 文件验片失败，后来从网盘补齐，`--attempt` 仍填原来的 BT 尝试编号。同一包中仍有任务在跑、回执待核对或文件待登记时，请先处理这些任务。解除最后一条绑定后，新集才可在另一台下载器使用同一个包。已完成任务的回执、正片和登记都会保留。

处理跟随收藏的任务时，单独运行 `rk download run --once`、`rk download reconcile` 或 `rk download retry` 会向飞牛重新核对收藏。无法确认账号或清单时，跟随任务暂停派发，独立的手动任务仍可继续。查询、取消和核对回执无需刷新收藏。

如果下载器明确未接单，或验片工具无法读出结果，ReelKeeper 会逐次延长等待时间。连续失败达到 `max_attempts` 后，任务分别显示 `submission_review` 或 `verification_review`，重启也不会自动再试。用 `rk download show --job-id 42` 查看原因和次数。修好下载器、验片工具或文件读取权限后，用 `rk download retry --job-id 42` 恢复原步骤。验片会复查保留的暂存件，无需再次下载。回执不明的请求仍要先向原设备核对。

已失败的任务经核对后，可以用 `rk download retry --job-id 42` 重试，替换为原任务号。重试会保留旧回执，按原来允许的渠道重新选择。取件曾经中断时，如果同一账号已确认转存该版本，会先向网盘复核目标文件，身份和版本都吻合才重新取件。目标发生变化会停止取件。
