# 补集与修复登记

先确认你在使用同一个[配置目录](configuration.md#配置目录)。把示例 `72896` 换成已登记的电视剧 ID。

| 现象 | 先做什么 |
| --- | --- |
| 某些集没有文件登记 | [预览第一季补集](#预览第一季补集) |
| 磁盘有文件但查不到登记，或登记还在但文件丢失 | [核对登记和磁盘](#核对登记和磁盘) |
| 文件存在，播放器打不开 | [复验播放链接](artifact-verify.md) |
| 写入时提示权限不足 | [检查目标目录](strm-write.md) |

## 预览第一季补集

先[盘点](library-inventory.md)分集和撤下标记。补集只处理 `Available`、`Watching`、`Materialized`、`Sourced` 状态的电视剧，目前只支持第一季。

```bash
rk library show --title 72896 --season 1 --history
rk episode backfill --title 72896 -v
```

预览会联网查询 TMDB 和 CMS，不改文件或登记库。已有登记、有效撤下和明确未播的集会跳过。日期未知时仍会查源。本轮取得有效播出日期后会重新判断。若第一季没有分集记录，仍会查源。

- `plan=33-34` 表示计划补第 33、34 集。`no-source=35-40` 表示本轮没找到后续集的来源。
- `blocked` 表示已有父目录检查未通过。预览不试写，不能保证实际写入成功。
- 批量预览用 `rk episode backfill --limit 5`。默认搜索未追踪作品，以及状态为 `discovered`、`sourced` 或未知的集。只有历史失败的作品不占这个限额。
- `--title` 指定单部时也会重试 `missing`、`unverified` 和状态为 `materialized` 但没有文件登记的集。批量重试用 `rk episode backfill --retry-missing --limit 5`。

核对媒体根、站点和[播放器地址](configuration.md#来源与播放地址)。确认范围后再执行以下命令。

```bash
rk episode backfill --title 72896 --apply
```

执行时同步分集日期和来源，按配置校验并逐集新建 `.strm`。命令不覆盖已有文件，不下载视频，也不改变作品状态。每写一集就登记一次。`written` 为实际新增数，`remaining-episodes` 为剩余缺集数。

## 处理部分写入

即使命令返回非零，也可能已写入部分集。先查看 `--json` 报告中的 `titles[].episodes`。`status` 表示结果，`reason` 说明原因。

| 报告字段或状态 | 如何处理 |
| --- | --- |
| `planned_episodes`、`filled_episodes` | 对照计划和实际新增集号。预览时 `filled` 为 0。 |
| `no-source`、`unverified` | 分别检查来源和播放地址。`no_source_episodes` 列出本轮无源的集。 |
| `skipped`、`refused`、`failed` | 查看跳过、保护性拒写或失败原因。`unaired_episodes`、`withdrawn_episodes` 列出未播和撤下的集。 |
| `failed_episode`、`not_attempted` | 找到中断集和未尝试的集。 |
| `published-unregistered` | 文件已写入，登记事务失败。按 `published_unregistered` 和 `next_action` 核对路径，再预览补登记。 |

`registration` 表示登记失败。`episode_state` 表示分集状态更新失败且登记已回滚。遇到 `path_conflict` 先核对占用文件。`permission` 见[写入权限](strm-write.md)。`verification` 表示未通过校验，`write` 表示其他写入失败。

## 核对登记和磁盘

`rk library check` 检查作品、分集和文件登记是否一致，发现问题会返回非零。`rk doctor` 对照登记检查磁盘文件。两条命令默认都不修复。先保存报告。

```bash
rk library check
rk doctor
rk library reconcile --title 72896
```

若容器登记路径为 `/data/media`，本机挂载在 `/mnt/media`，给 `doctor` 和 `library reconcile` 添加 `--stored-root /data/media --media-root /mnt/media`。预览和执行保持相同的参数。

若目录看起来为空，先确认挂载。不要用 `--force` 跳过调查。单部修复也会检查全库路径占用。省略 `--title` 会处理全库。

### 只修登记

核对预览中的新增登记、失效记录和分集状态变化。若目标是补登记，先确认计划只涉及预期的集。执行后再检查。

```bash
rk library reconcile --title 72896 --apply
rk library check
```

补登记会同步更新已有的分集状态，不会把文件标为已验证或已扫描。无需播放器地址。

### 重建缺失的播放链接

配置好播放器地址后再预览重建。

```bash
rk library reconcile --title 72896 --rebuild
```

核对清单后，加 `--apply` 执行。只新建计划中缺失的 `.strm`，不覆盖文件。随后重新预览，再检查播放。

```bash
rk library reconcile --title 72896 --rebuild --apply
rk library reconcile --title 72896
rk artifact verify --title 72896 --depth first-segment
```
