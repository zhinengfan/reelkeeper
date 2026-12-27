# 离线升级或退回登记库

先停止服务、定时器和其他写入命令。保留原程序，记下它的 `rk version` 版本号。开发版用具体提交号。另存凭据卷、部署环境和媒体目录。**旧版程序可能不认识维护标记，核对结束前不要启动它。**

以下示例中的 `./data` 是原配置目录，`/srv/media` 是原媒体挂载。把 `v1.2.3` 换成原程序标识。每个 `--to` 必须是尚不存在的新目录，放在原数据、媒体、私有卷和备份目录之外。

## 保存和检查备份

```bash
rk db preflight --config ./data --media-root /srv/media --json
rk db maintenance backup --config ./data --to ./backup \
	--program-version v1.2.3 --media-root /srv/media --json
```

单独记下输出的 `migration_id` 和 `backup_time`。把编号赋给下面的 `id`。核对作品、任务、尝试、文件绑定数量和 `external_work` 中的原实例。

```bash
id='替换为本次迁移编号'
rk db maintenance verify --config ./backup --migration "$id" --json
```

备份包含独立 SQLite 副本、配置、规则备份和 `downloads/`，其中可能有正片和敏感数据。目录权限为 `0700`，文件权限为 `0600`。复制到其他磁盘时保留隐藏文件、权限和硬链接。清单记录凭据引用和摘要，凭据内容由单独的 `credentials/` 卷提供。此备份不参与[日常快照轮换](operations.md)，请单独预留空间。

## 在新目录升级或退回

按需要选择一条命令。示例中的 `./vault/credentials/` 存放原凭据。没有凭据引用时可以省略 `--keys-from`。

```bash
rk db maintenance upgrade --config ./backup --to ./upgraded \
	--migration "$id" --program-version v1.2.3 --media-root /srv/media --keys-from ./vault

rk db maintenance restore --config ./backup --to ./restored \
	--migration "$id" --program-version v1.2.3 --media-root /srv/media --keys-from ./vault
```

`upgrade` 在副本上迁至 v4。`restore` 保留原库格式和配置，退回时使用配套的原程序。两者都先暂停派发。中断后保留现场，从已验证的备份另选新目录重做。不要删掉 `.rk-maintenance` 或手动复制放行记录。

## 核对外部工作

以下以退回为例。升级时把 `./restored` 换成 `./upgraded`。

```bash
rk db check --config ./restored
rk db maintenance verify --config ./restored --migration "$id" --json
```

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
