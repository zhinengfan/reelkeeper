# 关闭自动保存或解除单个文件的收藏保留

在能访问登记库的管理员终端执行以下命令。受限的 `rk agent` 不提供这两项操作。`off` 和 `release` 默认只读预览，确认后加 `--apply`。

[跟随收藏](bt.md)默认关闭。授权后只跟随新增收藏。接管已有收藏需要另行确认。

## 持续关闭自动保存

先查同一作品的手动决定。下面用 TMDB 编号 `123` 代表一部剧。选择一个范围预览。

```bash
rk library save list --tmdb 123 --json
rk library save off --tmdb 123
rk library save off --tmdb 123 --season 2
rk library save off --tmdb 123 --season 2 --episode 3
```

电影用 `--media-type movie`，只支持整部。手动决定优先于收藏跟随。单集优先于季，季优先于整部。整部关闭会结束该作品的活动跟随计划，预览中的 `ends_follow_id` 是将结束的计划编号。已有同范围的手动决定或暂停记录时，命令会拒绝覆盖。

要持续关闭第 2 季第 3 集，执行下面的命令。

```bash
rk library save off --tmdb 123 --season 2 --episode 3 --apply
```

`mode=off` 且 `state=active` 表示关闭决定生效。重新收藏也不会自动保存这一集。已提交的下载可能仍在进行，已有文件和保留标记不变。

`rk download cancel` 只取消一笔下载，不会记录长期关闭决定。`rk library save pause` 暂停一份计划，收藏同步不会恢复它。`rk library save cancel` 结束一份决定，之后可能由更大范围的计划或再次收藏授权。

要撤销关闭决定，先在 `list` 中核对范围，再把下面的编号和版本换成该行的 `id` 和 `revision`。

```bash
rk library save cancel --id 7 --revision 1
```

## 解除一份已入库文件的保留

取消收藏后，跟随保存的文件仍受保护。先按作品查看文件编号、季集和写入当前文件的任务号。输出不含媒体路径。

```bash
rk library save release --tmdb 123 --json
```

- `verified=false` 表示无法核实入库记录，不能解除。命令不读取媒体内容。
- `protected_after_release=true` 表示即使解除该文件的保留，这一集仍有其他保存保护，例如活动计划或在途入库。
- `protected_after_release=false` 表示以后清理时可能处理该文件。清理仍会重新检查条件。

把 `7` 和 `42` 换成同一行的 `artifact_id` 和 `job_id`。核对 `tmdb_id`、`season` 和 `episode` 后再执行第二条命令。

```bash
rk library save release --artifact-id 7 --job-id 42
rk library save release --artifact-id 7 --job-id 42 --apply
```

升级可能沿用文件编号并更换任务号。核对失败时重新预览。解除只移除该文件的收藏保留标记，不删除媒体、不运行清理，也不取消保存计划。
