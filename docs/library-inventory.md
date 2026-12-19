# 作品与分集盘点参考

`rk library list` 列出作品。`rk library show` 显示一部作品的分集和撤下标记。两者只读[配置目录](configuration.md#配置目录)中的 `registry.db`，不联网、不扫描媒体目录。缺库或格式不兼容时直接报错。

登记只说明 ReelKeeper 记录过文件。核对实际文件见[补集与修复](repair.md)，检查可播性见[播放复验](artifact-verify.md)。

## 作品筛选

```bash
rk library list --search '示例' --limit 10
rk library list --origin CN,KR --type tv --state Watching,Finished --sort missing
rk library list --season 2 --favorited --missing --exclude-withdrawn --json
rk library list --season 1 --partial
rk library list --withdrawn
```

默认列出所有作品和所有季。各类筛选条件须同时满足。

| 参数 | 取值与行为 |
| --- | --- |
| `--search` | 在中英文片名中查找连续文字，忽略大小写。去掉首尾空格后不能为空。 |
| `--origin`、`--state` | 地区代码和作品状态。每项可重复或用逗号分隔，同一参数内满足任一值即可。 |
| `--type`、`--favorited` | 类型为 `tv` 或 `movie`。收藏筛选只包含已同步为收藏的作品。 |
| `--season` | 正整数。只列该季有分集、文件登记或有效单集标记的剧。整部标记仍然有效。 |
| `--missing` | 至少缺一集的剧。默认先列部分缺集的剧，再列范围内全空的剧。各组按 ID 升序排列。 |
| `--partial`、`--empty` | 分别限定部分缺集或范围内全空。两者互斥，均可单用或搭配 `--missing`。 |
| `--withdrawn`、`--exclude-withdrawn` | 前者选中有任一有效撤下标记的作品，后者只排除整部撤下的作品。两者互斥。 |
| `--sort` | `tmdb` 按 ID 升序，`missing` 按缺集数降序，`updated` 按更新时间降序。同值按 ID 升序。显式排序会取消缺集分组。 |
| `--limit` | 返回前几部，须为正整数。先筛选、统计、排序，最后截取。省略时不限。 |

文本 `shown` 和 JSON 的 `rows` 长度表示返回数量。文本 `titles` 和 JSON 的 `total` 表示全部匹配数量。`-v` 展开统计，JSON 始终包含完整汇总。

## 单部作品

```bash
rk library show --title 72896 --history --json
rk library show --title '示例剧' --season 1 --episodes
rk library show --title 72896 --episodes --only missing --range 500-557 --limit 10
```

`--title` 接受正整数 TMDB ID 或唯一匹配的完整中文名或英文名。英文 ASCII 字母忽略大小写。纯数字按 ID 处理。片名重复时使用 ID。未匹配作品的负数临时 ID 无效。

| 参数 | 行为 |
| --- | --- |
| `--season` | 限定一季，电影不接受此参数。 |
| `--history` | 包含已解除的标记。文本按创建时间倒序，显示 `active` 或 `restored` 及备注。 |
| `--episodes` | 展开集号、状态和播出日期。 |
| `--only` | 只显示 `missing`、`withdrawn`、`unaired`、`registered` 或 `anomaly` 中的一类。 |
| `--range` | 每季分别按集号取闭区间，两端均为正整数。 |
| `--limit` | 按季号和集号升序，截取过滤后的前几条分集记录。 |

最后三项要求同时指定 `--episodes`，只影响明细。作品、季汇总和标记仍覆盖所选季的全部记录。

## 如何计数

| 列 | 含义 |
| --- | --- |
| `TMDB` | 用于指定作品的 ID。 |
| `STATUS` | 优先显示整部撤下、未追踪、全空或部分缺集，其余显示作品状态。 |
| `EPS` | 已登记分集数。 |
| `HAVE` | 有文件登记的季集数。同一集同时有播放链接和视频也只计一次。 |
| `MISS` | 缺集数。整部撤下、未追踪和电影显示 `-`。 |
| `markers` | 有效单集撤下标记数。 |

分集按以下顺序判断。选定季内没有分集记录的剧为 `untracked`。电影显示 `not_applicable`。

1. 整部或该集有有效撤下标记时为 `withdrawn`。
2. 有文件登记时为 `registered`。
3. 播出日期晚于本地当天时为 `unaired`。
4. 其余为 `missing`。未知或无效的日期显示 `air=unknown`，仍可能算缺集。

排除撤下和明确未播的集后，部分集有文件登记、部分集没有，称为部分缺集。至少有一集符合条件且这些集都没有文件登记，称为范围内全空。未追踪或没有符合条件的集时，两类都不计入。缺集不代表找不到来源。

范围行只显示非空项，每项最多显示前三段。`...` 表示还有更多。缺集范围例如 `S01E02-E03,S01E06`。完整值在 `rows[].ranges` 或 `title.ranges`。

| 异常范围 | 含义 |
| --- | --- |
| `materialized_without_artifact` | 分集状态为已写入，缺少文件登记。有效撤下标记会暂时排除这项异常。 |
| `artifact_without_materialized` | 已有文件登记，分集状态未标为已写入。 |
| `episode_missing` | 有文件登记，缺少对应的分集记录。计入 `HAVE`，不计入 `EPS` 或 `MISS`。 |

例如，手动写入第一集后可能同时看到 `EPS=0`、`HAVE=1` 和 `untracked`。此时 `--episodes` 没有分集可列。先用 `rk library check` 核对登记，避免重复写入。

## JSON v1

成功时标准输出为一个对象，`version` 为 `1`。时间戳使用 Unix 秒。`air_date` 保留原值或 `null`，有效日期格式为 `YYYYMMDD`。未同步的收藏或进度为 `null`。

- `list` 的 `summary` 汇总全部匹配作品的分集、文件、缺集、未播、日期未知、异常和撤下记录。`partial_titles` 加 `empty_titles` 等于 `missing_titles`。`untracked_titles` 单列未追踪部数。
- `artifacts.total` 按登记行统计，`strm` 和 `mp4` 分列。`with_artifacts` 按作品、季、集去重。`eligible_with_artifacts` 只计算符合条件的分集。日期未知和异常可与其他分类重叠。
- `show` 的 `title` 为作品盘点行。`episodes` 按季集升序排列，含 `state`、`availability`、`artifacts`、`episode_withdrawn` 和 `anomaly`。正常时 `anomaly` 为空字符串。
- `active` 列出有效标记。加 `--history` 后，`history` 按标记 ID 升序列出范围内全部标记。`restored_at` 为 `null` 表示仍生效。没有记录的数组为 `[]`。
- `rk status --json` 的 `withdrawals` 按有效标记统计 `total`、`titles` 和 `episodes`。`artifacts` 包含未关联作品的登记。`status` 可能访问飞牛服务。
