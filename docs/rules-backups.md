# 修改规则和回滚配置

先确认 [`RK_CONFIG`](configuration.md#配置目录) 指向目标配置目录。以下示例修改 `corrections.yaml`。候选文件须与目标文件同名。

## 预览差异

在仓库外新建候选目录。把现有规则复制到该目录，再编辑副本。

```bash
candidate=$(mktemp -d "$HOME/rk-rules.XXXXXXXX") || exit 1
cp "$RK_CONFIG/corrections.yaml" "$candidate/corrections.yaml"
printf '%s\n' "$candidate/corrections.yaml"
```

编辑完成后运行以下命令。检查差异和联合校验结果。

```bash
rk rules apply --file "$candidate/corrections.yaml"
```

## 发布配置

确认变更后再加 `--apply`。实际替换时，`rk` 先保存旧版本。重启服务或下次运行 `rk auto` 时使用新配置。

```bash
rk rules apply --file "$candidate/corrections.yaml" --apply
rk rules rollback --list --file corrections.yaml
```

预览、校验失败、版本冲突或内容相同时，不轮换副本。

## 回滚配置

核对列表中的时间和文件名。复制完整备份路径，替换下面的示例值。**`--to` 会直接执行回滚。** 恢复到文件首次创建前会移除该文件。恢复空文件时保留空文件。

```bash
rk rules rollback --to '替换为列表中的完整备份路径'
rk rules validate
```

回滚前，`rk` 会联合校验配置并备份当前版本。需要撤销回滚时，重新列出备份，选择回滚前的版本。

## 处理空间或文件异常

- 检查配置目录的 `.rules-backups/`。每个文件通常保留最近 5 版。创建后 2 小时内的版本全部保留，数量可以超过 5。轮换只在实际修改配置时进行。
- 所有文件共用 64 MiB 限额。临时文件和归属不明的普通文件也占用额度。指向同一份内容的已核实标记硬链接只计算一次。
- 空间不足时，`rk` 先清理超过保护期的旧版本，每个文件至少保留最近一个可核实的既有回滚点。仍放不下时拒绝写入。等保护期结束后重试，或核对是否存入了无关文件。
- 使用支持硬链接和跨进程锁的文件系统。备份依赖隐藏硬链接来核对身份、文件名、时间、缺失状态和摘要。不要单独复制、改名或编辑它们。备份目录为符号链接时，命令拒绝发布。
- 中断后，下次写入只清理可确认归属和完整性的临时文件。缺少标记、内容不符的副本和符号链接不会被列为新回滚点，也不会自动删除。
- 配置目录顶层的旧版 `.bak-` 备份仍可列出和恢复，不参与轮换。规则轮换不清理历史记录、下载和计划。
