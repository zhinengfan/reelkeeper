# 备份、恢复与停用 ReelKeeper

以下命令使用[当前配置目录](configuration.md#配置目录)。如果只是想让某部剧重新入库，见[解除撤下标记](withdraw.md#解除标记)。`rk library restore` 不恢复数据库。

## 保存登记库快照

先确认 `RK_CONFIG` 指向目标配置目录。容器部署时，在容器内执行 `rk` 命令，或使用 `docker compose exec reelkeeper rk`。

```bash
rk db check
rk db snapshot --list
```

`db check` 只读检查 SQLite 完整性，包括已提交的预写日志。缺库时命令报错，不建库也不升级。检查通过仍需核对数据库版本和媒体文件。

确认有足够空间后，创建快照。

```bash
rk db snapshot --json
```

检查退出码。成功时，`created.path` 指向这次生成的独立副本。把副本复制到另一处受保护的存储。`db-snapshots/` 与原库位于同一配置目录，无法防止整块磁盘损坏。

快照可在服务运行时创建。`rk` 使用 SQLite 在线备份接口，检查副本完整性后才发布。不要直接复制运行中的 `registry.db`。部分提交可能还在 `registry.db-wal` 中。运行中不要移动或删除 `-wal` 和 `-shm` 文件。

### 查看业务和快照状态

用 `rk source check --site bt` 测试已配置的索引器和下载器。也可以把 `bt` 换成单个服务 ID。检查会向索引器发送测试查询、向下载器读取状态，不会添加任务。用 `rk status --verbose` 或 `rk status --json` 的 `sources.bt` 查看各实例上次检查结果和时间。索引器和下载器的编号相同时，按 `role` 区分两者。

运行 `rk status --json`，查看 `business_health`。即使关闭面板，也能从本地读取这些记录。`/health` 返回 HTTP 200 只表示进程存活。

- `setup_required` 表示首次启动，登记库尚未建立。完成配置后，登记库就绪时会自动备份。已有数据库、快照、配置或检查历史的目录仍会报告登记库异常。
- `stages` 按阶段、来源和账号列出最近尝试、最近成功、最近一次完整检查、连续失败次数和恢复时间。`idle` 表示检查完整且没有新待办。超过两个检查周期没有更新时，`stale` 为 `true`。缺少周期的历史来源探测按默认 15 分钟计算。
- `sync_incomplete` 表示飞牛影视的收藏、播放记录中只有一项读取成功。成功的部分仍会更新。可用 `rk library sync --json` 再次同步，分别查看 `favorites_read` 与 `playback_read`。收藏未读全时，不会据此判定用户取消了收藏。
- 规划阶段出现 `missing_metadata` 时，先看 `reason`。`tmdb_key_missing` 表示需要在面板第一步的「作品识别」里配置 TMDB 密钥。若缺少某一集的播出日期，先核对季号和分集资料。已确认播出的其他集仍可保存。
- 日常维护出现 `verification_failed` 和 `verification` 时，有分集未通过验播。核对该集的播放列表与分集匹配。维护阶段的 `next_retry_at` 给出最早重试时间，等待重试的轮次不会重复计入失败。
- CMS 片源退避期间，未发起请求的轮次不增加失败次数。遇到 `access_denied` 时，请先检查该来源的访问权限。
- `oldest_waiting` 给出最早创建的等待任务。`next_retry_at` 给出等待队列中最早的重试时间。时间戳使用 Unix 秒。
- `snapshot` 显示副本数量、最近成功时间和副本年龄。出现 `inventory_error` 时无法确认数量。`missing` 表示当前没有副本，`first_copy_failed` 表示还没成功创建第一份，`overdue` 表示最近一次成功已超过 24 小时。创建失败后查看 `reason`、`next_step` 和 `next_retry_at`。登记库不可用时命令仍返回非零退出码。

### 处理空间和轮换问题

- 先用 `rk db snapshot --list --json` 查看时间、字节数、配额和可用空间。列表只读。创建命令可能更新源库旁的 SQLite 辅助文件。
- 快照最多保留 3 份。已有 3 份时，最旧一份至少保留 2 小时。先检查新旧文件同时存在时是否超过 1 GiB。三旧一新各 256 MiB 刚好用完额度，各 257 MiB 就会超额。`business_health.snapshot.peak_bytes` 计入下一份副本的预计大小，`capacity_reason` 说明当前限制。
- 使用支持目录锁、扩展属性和硬链接的 Linux 或 macOS 本地文件系统。快照目录应归运行服务的账号所有。新建时默认请求目录权限 `0700`、文件权限 `0600`，可以按需[调整共享权限](configuration.md#共享配置目录)。不要往目录里放其他文件。
- 创建时只有一个进程能持有目录锁。遇到锁竞争先等当前操作完成。若创建中断，下次创建时会核对文件身份与摘要，再恢复或清理。遇到不明文件或摘要不符时，保留现场，先确认文件归属。
- 自动任务启动时检查副本，随后按最近一次成功的时间每 24 小时创建一份。手动创建成功也会重置这段时间。失败后从 1 分钟起加倍退避，最长 6 小时。命令失败时，不要把列表里已有的文件当成本次结果。
- 快照只含登记库。程序不会自动恢复。配置、凭据、私有数据、下载目录和媒体需单独备份，恢复后还要核对外部任务。

### 直接备份到其他磁盘

已安装 SQLite 命令行工具时，也可以用 `.backup` 直接生成独立副本。下例在已挂载且可写的备份目录中创建新目录。先替换示例路径。确认 `RK_CONFIG` 是目录，当前账号有权读写登记库。部分系统在打开数据库时需要创建 SQLite 辅助文件。

```bash
(
	cd "${RK_CONFIG:?先指定配置目录}" || exit 1
	rk db check --config . || exit 1
	backup=$(mktemp -d /mnt/backup/reelkeeper.XXXXXXXX) || exit 1
	sqlite3 'file:registry.db?mode=rw' ".backup '$backup/registry.db'" &&
		rk db check --config "$backup"
)
```

## 升级前检查来源设置

如果旧版依靠内置地址或按站点名自动限流，升级前先检查 [sources.yaml](configuration.md#来源地址与限流)。保留原来的站点键，已有播放链接可能引用它。

- 需要按站限流时，把[示例配置](../configs/sources.example.yaml)中的 `api_policy` 段复制到对应的 CMS 站点，取消注释。原先自动生效的严格限流参数与示例相同。
- 使用[内置网盘搜索](pansearch.md)时选择获准的来源。继续使用外置搜索时填写 `pan[].base`。旧 QAS 转存和挂载扫描已停止，改用[按集交付](bt.md)。
- 使用 `source: mikan` 时，给服务设置 `MIKAN_BASE`。不用时，删除对应的发现项。

## 下载登记库升级

本版使用 SQLite 登记库 v4。遇到 v1 到 v3 时，服务会在启动前停止，提示运行 `rk db preflight`。配置写入也会暂停。只有离线升级命令能在独立副本上迁移旧库。原任务、历史、授权和文件引用会保留。升级后先核对旧任务绑定的下载器，再恢复服务。

1. 确认原程序版本和可恢复的安装包。停止服务、定时器和所有会写入的命令。
2. 按[停机备份和升级流程](db-maintenance.md)先做预检，保存配套配置、数据库、规则备份和整个 `downloads/`。单独备份凭据、媒体目录和媒体目录旁的 `.rk-staging`。暂存区可能含有唯一的已验片文件。
3. 在隔离目录验证备份和迁移结果。按原实例核对下载器、网盘回执及已发布文件，解除派发限制后再启动。保留旧目录以便配套回退。
4. 用 `rk db check`、`rk library list`、`rk download list` 核对结果。部署命令中的 `--download-interval=0` 会关闭新任务规划及执行。未确认账号、实例与路径前保持停用。

## 恢复登记库

**恢复数据库不会撤销下载器任务或磁盘上的改动。** 先核对备份时间、媒体目录和下载器状态。回退版本时，使用升级前的程序、配置、登记库和 `downloads/`。

下文仅用于检查或恢复独立快照。存在在途下载、外部回执或版本变更时，优先使用[配套恢复和核对流程](db-maintenance.md)。

### 1. 在临时目录验证副本

在有 `rk` 的机器上操作。把 `bak` 换成已保存的独立 SQLite 副本路径。不要在原库上试恢复。

```bash
bak=/mnt/backup/reelkeeper.ABC12345/registry.db
verify=$(mktemp -d) || exit 1
cp "$bak" "$verify/registry.db" &&
	rk db check --config "$verify" &&
	rk library list --config "$verify"
```

只在检查通过且作品符合预期时继续。若当前程序读不了旧格式，先换回相应版本。有 SQLite 命令行工具时，也可记录 `title` 和 `artifact` 表的行数，供恢复后比较。

### 2. 停写并保留原库

1. 停止服务和所有写入进程。Compose 部署运行 `docker compose stop reelkeeper`。确认服务已停止后再操作文件。
2. 在目标配置目录中创建一个新的归档子目录。先确认目标路径和挂载。若本应存在的原库不见了，停止操作。
3. 把 `registry.db` 及同目录下已有的 `registry.db-wal`、`registry.db-shm` 一起移入归档目录。任何一步失败都保持停机。原位置不能残留旧辅助文件。
4. 把验证过的独立备份复制为配置目录下的 `registry.db`。核对服务账号的读写权限。需要恢复配套数据时，先保留现有配置和 `downloads/`，再放回同一时间点的版本。

### 3. 核对后启动

1. 用目标版本执行 `rk db check` 和 `rk library list`。Compose 服务停机时，可在部署目录运行 `docker compose run --rm --no-deps reelkeeper db check`，同样执行 `library list`。
2. 核对作品、任务和文件登记数量。若与备份不符，先检查配置目录和卷挂载。不要直接运行清理或修复命令。
3. 启动服务。Compose 配置未变时运行 `docker compose start reelkeeper`。检查 `rk status`，再[验证一条旧播放链接](artifact-verify.md)并在播放器上打开。
4. 确认恢复结果前，保留原库归档和外部备份。

## 停用服务

前台运行时按 `Ctrl+C`。Compose 部署在部署目录运行 `docker compose stop reelkeeper`。配置和媒体文件保留。依赖 `rk serve` 的 `.strm` 会停止播放。外部下载器的任务可能继续。

若要移除容器，先备份并核对挂载。保留容器直到核对结束。下面的命令只显示挂载信息。

```bash
docker inspect "$(docker compose ps -aq reelkeeper)" --format \
	'{{range .Mounts}}{{.Type}} {{.Name}} {{.Source}} -> {{.Destination}}{{"\n"}}{{end}}'
```

逐项对照 Compose 文件里的源目录和容器路径。媒体库、共享目录和下载目录可能由其他服务使用。不能只凭卷名前缀判断归属。

确认该 Compose 项目可以整体停用后，运行 `docker compose down`。不要加 `-v`，以免删除数据卷。单独保管宿主机目录、命名卷和备份。仅在确认归属且不再需要时，逐项移除。
