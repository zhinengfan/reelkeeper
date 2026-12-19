# 检查播放清单和首个分片

当媒体库里已有 `.strm`，但播放器打不开时，用 `rk artifact verify` 请求文件中的地址。先确认这些地址可信。默认只报告结果，不更新复验记录。播放服务仍可能记录诊断事件。

## 选定作品和集号

用 `rk library list` 查到作品的 TMDB ID。把示例 ID 换成实际值，也可以使用唯一匹配的完整片名。

```bash
rk artifact verify --title 123 --episodes 33-37
rk artifact verify --title 123 --season 2 --episodes 2,4
rk artifact verify --title 123 --episodes 2,4,8-12 --depth first-segment
```

指定集号时，默认检查第一季。指定 `--title` 和 `--season`，省略 `--episodes` 可检查整季。集号必须为正整数，区间包含两端。筛选使用登记的季集号。没有匹配项时命令给出警告。

容器登记路径与本机不同，先限定一条检查。以下命令将登记路径的 `/data/media` 前缀映射到本机 `/mnt/media`，保留原登记路径。

```bash
rk artifact verify --stored-root /data/media --media-root /mnt/media --limit 1 --json
```

本机媒体根默认取 `fntv.media_root`。已经位于本机根下的路径直接使用，相对路径从根开始。检查拒绝越界、根目录下的符号链接和已被替换的媒体根。

## 判断是否通过

- 默认 `--depth manifest` 检查清单能否解析。`--depth first-segment` 还会抽查首个分片的媒体格式。主清单或空清单缺少可抽查的分片时，首片检查会跳过。
- 用 `-v` 查看全部条目。`--json` 包含登记路径、逐项结果、上次验证时间和覆盖范围。默认报告重点列出失败、跳过和未成功写回的项目。
- 退出码 `0` 表示本轮执行完成。检查 `failed`、`skipped` 和 `items`。跳过的文件不计入通过率，包括 MP4。确认画面、声音和集号仍需要实际播放。
- 遇到 HTTP 5xx 或超时，命令等待 100 毫秒后重试一次。`--timeout` 限制每次尝试。`--budget` 包含重试和等待时间。只统计最终结果。

## 记录复验结果

确认需要更新登记库时，在原命令上加 `--apply`。保留原来的筛选和挂载参数。

成功时更新 `verified_at`，失败时记录 `artifact.verify_failed` 事件。跳过的项目两者都不写。核对两种写入的实际数量。探测后文件或登记已变化时，不会写入旧结果的时间戳。`items[].applied` 只表示时间戳是否更新成功。

## 分批检查全库

省略 `--title` 或指定 `--title 0` 会检查全库。默认优先检查从未验证或较久未验证的条目。需要接着上次的位置检查时，按 ID 排序。

```bash
rk artifact verify --order id --limit 100 --json
```

候选数包括截取前所有匹配项。保持相同筛选条件，将 `coverage.next` 传给下一次的 `--after`。看到 `coverage.cycle_complete` 为 `true` 时停止。
