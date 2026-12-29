# 离线升级或退回登记库

先停止服务、定时器和其他写入命令。保留原程序，记下它的 `rk version` 版本号。开发版用具体提交号。另存凭据卷、部署环境和媒体目录。**旧版程序可能不认识维护标记，核对结束前不要启动它。**

如果 `registry.db` 缺失或为空，目录中却还有数据库辅助文件、快照、非空的下载目录或维护标记，程序会暂停写入。先核对配置卷是否挂载正确，再恢复配套的登记库。保留这些文件，避免丢失已提交任务的记录。

管理面板不能拆分旧版 BT 配置。旧任务的下载器归属要和配置一起核对，只有离线升级命令会同时处理两者。

以下示例中的 `./data` 是原配置目录，`/srv/media` 是原媒体挂载。把 `v1.2.3` 换成原程序标识。每个 `--to` 必须是尚不存在的新目录，放在原数据、媒体、私有卷和备份目录之外。

## 保存和检查备份

```bash
rk db preflight --config ./data --media-root /srv/media --json
rk db maintenance backup --config ./data --to ./backup \
	--program-version v1.2.3 --media-root /srv/media --json
```

先看预检报告。预检会列出缺键和重复键，不登录服务，也不需要账号变量。发现冲突时预检仍可返回 0。若有 `legacy_bt_issues`，按 `bt[0]`、`bt[1]` 等位置核对原配置，处理冲突后再升级。

单独记下备份输出的 `migration_id` 和 `backup_time`。把编号赋给下面的 `id`。核对作品、任务、尝试、文件绑定数量和 `external_work` 中的原实例。

```bash
id='替换为本次迁移编号'
rk db maintenance verify --config ./backup --migration "$id" --json
```

备份包含独立 SQLite 副本、配置、规则备份和 `downloads/`，其中可能有正片和敏感数据。新建时默认请求目录权限 `0700`、文件权限 `0600`。[共享权限](configuration.md#共享配置目录)本身不会导致备份验证失败。复制到其他磁盘时保留隐藏文件、权限和硬链接。清单记录凭据引用和摘要，凭据内容由单独的 `credentials/` 卷提供。如果飞牛影视地址由 `FNTV_BASE` 提供，执行维护命令时也请设置相同的地址，以便校验凭据归属。此备份不参与[日常快照轮换](operations.md)，请单独预留空间。

媒体目录旁的 `.rk-staging` 在配置目录之外。停写后请连同媒体库单独备份，保留隐藏文件和硬链接关系。确认旧 `downloads/staging` 没有待处理任务或回退文件后，再按[挂载说明](compose.md)切换。

## 核对旧版 BT 配置

如果 `sources.yaml` 里仍有 `bt[]`，升级前逐项检查。

1. 对照原部署核实每个 `key`、Prowlarr 和 qBittorrent 地址、下载目录及分类。检查原启动参数是否覆盖了路径或分类。离线命令无法推断临时覆盖值，也无法确认某个地址背后仍是原设备。
2. 升级或核对恢复库的未绑定任务时，提供原环境变量。每项的 `apikey_env`、`username_env` 和 `password_env` 都要指向非空变量。省略变量名时依次使用 `PROWLARR_API_KEY`、`QB_USERNAME` 和 `QB_PASSWORD`。只在配置里写变量名，别把凭据值或 `${变量}` 写进旧条目。
3. 核对在途任务。已有绑定保持原样。有尝试记录时，实例、目录和分类必须与记录一致。没有尝试记录时，只有能确认尚未发送且原配置恰好有一个可核实的旧实例，升级才补绑定。多个候选或只有新版默认值时，保持停机。

只有 `upgrade` 会把每项拆为一个索引器和一个下载器，分别写入 `indexers[]` 和 `downloaders[]`。两者沿用原 `key`，下载器驱动为 `qbittorrent`。全部旧项可用时，原顺序中的第一项继续接新单。

缺键、重复键、多个键指向同一设备、账号缺失或新旧配置混用都会阻止升级。旧版空键曾回退到 `bt`，升级和日常派发均须先确认它属于哪台机器。保留现场，核实原部署后重新备份。不要靠调整顺序、删除其他实例或改默认值让旧任务换机。

## 在新目录升级或退回

按需要选择一条命令。示例中的 `./vault/credentials/` 存放原凭据。没有凭据引用时可以省略 `--keys-from`。

```bash
rk db maintenance upgrade --config ./backup --to ./upgraded \
	--migration "$id" --program-version v1.2.3 --media-root /srv/media --keys-from ./vault

rk db maintenance restore --config ./backup --to ./restored \
	--migration "$id" --program-version v1.2.3 --media-root /srv/media --keys-from ./vault
```

`upgrade` 在副本上迁至 v4。配置变更记录和数据库升级事件使用同一个 `migration_id`。核对新配置里的实例和 `default_downloader_id`。在 `--json` 报告中检查 `registry.unbound_jobs`。

新任务用文件名 `<SHA-256>.payload` 引用当前配置目录下的 `downloads/private/` 文件。即使任务还没有尝试记录，备份和验证也会核对手动种子、目录交接和网盘分享的私有输入。文件缺失、链接指向其他文件、摘要不符或引用指向别处时，检查会失败。

`upgrade` 只在升级副本中转换旧路径。核实文件后，程序把指向原私有目录的 BT 尝试和手动种子的绝对引用改为文件名，保留原下载器、选集和任务历史。已完成任务也会转换。放行后再次备份时，把 `--config` 指向升级目录，`--program-version` 换成新程序版本，并为 `--to` 选择新目录。

`restore` 保留原库格式和配置，退回时使用配套的原程序。两种操作都先暂停派发。中断后保留现场，从已验证的备份另选新目录重做。不要删掉 `.rk-maintenance` 或手动复制放行记录。

## 核对外部工作

以下以退回为例。升级时把 `./restored` 换成 `./upgraded`。

```bash
rk db check --config ./restored
rk db maintenance verify --config ./restored --migration "$id" --json
```

**退回时先核实挂载。** `restore` 不改路径，`verify` 只核实副本内容。v4 的相对引用可在新目录使用。只要还有绝对引用，包括尚未发出的手动种子，就要在隔离环境中把恢复副本挂到原配置目录的路径，否则 `reconcile` 会拒绝放行。用挂载后的路径替换下面的 `./restored`，启动原程序时也使用该路径。不要覆盖原库或借用原库的私有文件。v3 及更早的程序只识别绝对引用，遇到相对引用时保持停机。

恢复数据库 v3 时，旧表没有 `route` 列，核对后 `registry.unbound_jobs` 仍显示原计数。核对只记录放行结果，不改旧库历史。有未绑定任务时，先确认以下条件。

- 原 `bt[]` 只有一个可核实的实例。其他在途任务的实例、保存目录和分类也与它一致。
- 每笔未绑定任务都没有尝试记录，且 `attempt_no` 为 0。搜索失败也可能增加次数。次数非零且缺少尝试记录时，仍无法确认未发送。
- 任务还在请求或搜索阶段，或因空间不足、同集冲突而等待恢复到这些阶段。同集冲突仍存在时，继续停机。

逐项核对以下内容。特别检查备份时间之后的操作，旧库里可能完全没有这些记录。

- 在原下载器逐笔核对接单、实例、目录和任务归属。
- 在原网盘账号核对转存与取件回执。
- 检查未完成的选集、暂停和用户改选。
- 比较暂存文件、已发布文件和入库记录。抽查媒体文件及旧绝对路径的挂载。

有已接单但未处理的任务、未知结果、旧版无法识别的渠道或路径不符时，保持停机。维护命令不会查询或重发外部请求。只有全部查清、确认不会重复执行后，才能记录四项 `clear`。

```bash
rk db maintenance reconcile --config ./restored --migration "$id" \
	--program-version v1.2.3 --media-root /srv/media \
	--downloaders clear --drives clear --selections clear --files clear
```

若程序仍报告冲突，先处理原实例、同集任务或未决入库。保留原记录，不要直接改已验证的副本。放行命令不会替换原目录、启动服务或恢复外部任务。
