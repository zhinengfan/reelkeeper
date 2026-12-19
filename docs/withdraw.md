# 撤下作品或解除撤下标记

撤下会阻止 ReelKeeper 再次补入指定作品或单集。执行时还会删除能核实归属的 `.strm` 文件，清理对应登记和因此变空的作品目录。它会保留 MP4、收藏和观看进度。

## 预览范围

先用 [`rk library list`](library-inventory.md) 查找作品。把示例 ID 换成实际值。以下命令分别预览整部、单集和多部作品。

```bash
rk library withdraw --title 72896
rk library withdraw --title 72896 --season 1 --episode 3
rk library withdraw --tmdb-ids 72896,12345
```

单部可以使用唯一匹配的完整中文名或英文名。单集需要同时指定季号和集号。批量只撤整部。重复 ID 只处理一次。任何 ID 格式错误或未登记时，先修正整批输入。

## 核对目录

若登记和本机都使用配置中的媒体根，省略路径参数。若容器登记的是 `/data/media`，宿主机挂载在 `/mnt/media`，使用以下命令预览。执行或保存计划时保留这两个参数。

```bash
rk library withdraw --title 72896 --stored-root /data/media --media-root /mnt/media
```

核对作品、季集、路径、文件大小和保留原因。计划只允许清理登记时，若文件重新出现，命令会保留文件和登记。

## 按计划撤下

计划可能包含签名地址。将它放在仓库外的私有目录中。`rk` 使用 `0600` 权限创建计划，不覆盖已有文件。

```bash
plans=$(mktemp -d "$HOME/rk-plans.XXXXXXXX") || exit 1
rk library withdraw --title 72896 --plan-out "$plans/withdraw.json" &&
	rk library withdraw --plan "$plans/withdraw.json"
```

确认检查结果后，执行保存的计划。目标、备注和路径来自计划。已过期的计划需要重新预览。

```bash
rk library withdraw --plan "$plans/withdraw.json" --apply
```

也可以直接在指定目标的预览命令后加 `--apply`。**直接执行会重新生成计划，立即撤下，不再询问。** 不要使用 `--yes`。

查看最后一行 `summary:`。局部失败时命令可能继续处理其他目标。已完成的操作不会回滚。脚本应检查退出码、`status`、`results` 和 `errors`。只有 `busy` 允许自动重试。详见[批量结果与中断处理](cli-contract.md#退出码与批量结果)。

## 解除标记

先列出当前标记，再预览恢复范围。

```bash
rk library withdraw --list
rk library restore --title 72896
```

单集标记要加上原来的 `--season` 和 `--episode`。批量恢复整部可用 `--tmdb-ids`。确认预览后，在原命令上加 `--apply`。以下示例仅解除整部标记。

```bash
rk library restore --title 72896 --apply
rk library show --title 72896 --history
```

整部和单集标记彼此独立。任何仍生效的标记都可阻止对应集再次入库。恢复不会重建文件。需要补回时，先[预览修复](repair.md)。再次撤下时要生成新计划。
