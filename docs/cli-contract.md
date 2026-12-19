# 撤下与恢复命令参考 v1

操作步骤见[撤下作品或解除撤下标记](withdraw.md)。查找作品见[作品与分集盘点](library-inventory.md)。

文本预览用 `Preview only` 标明未执行，列出删除或保护原因和已知字节数。`planned_items` 包含只清登记的操作，`planned_bytes` 只统计计划删除的文件。恢复预览列出预计剩余标记。脚本按状态和原因码判断结果。

`rk library withdraw` 撤下整部作品或单集。`rk library restore` 解除指定范围的撤下标记。恢复保留历史记录，不补回文件。

## 命令模式

两个命令默认预览。**只有 `--apply` 允许修改媒体库或登记库。** 指定目标或计划后，加上 `--apply` 会立即执行。

命令不读取标准输入 `stdin`，也不等待确认。v1 不接受 `--yes`。

| 操作 | 命令示例 | `mode` |
| --- | --- | --- |
| 预览撤下 | `rk library withdraw --tmdb-ids 72896,12345` | `preview` |
| 预览恢复 | `rk library restore --title 72896 --season 1 --episode 3` | `preview` |
| 立即撤下 | `rk library withdraw --tmdb-ids 72896,12345 --apply` | `apply` |
| 立即恢复 | `rk library restore --tmdb-ids 72896,12345 --apply` | `apply` |
| 预览并保存计划 | `rk library withdraw --title 72896 --plan-out p.json` | `preview` |
| 检查已保存的计划 | `rk library withdraw --plan p.json` | `plan` |
| 执行已保存的计划 | `rk library withdraw --plan p.json --apply` | `apply` |
| 列出所有有效标记 | `rk library withdraw --list` | `list` |
| 列出一部作品的有效标记 | `rk library restore --list --title 72896` | `list` |

### 目标选择

一个目标是一部作品或其中一集。直接指定目标时，`--title` 和 `--tmdb-ids` 二选一。

| 参数 | 取值和限制 |
| --- | --- |
| `--title` | 单部作品的正整数 `tmdb_id`，或唯一匹配的完整中文名或英文名。片名含空格、`!` 或 `?` 时，数字 ID 可避免 shell 解释这些字符。 |
| `--media-type` | 仅与 `--title` 同用。取值为 `tv` 或 `movie`，须与登记类型一致。 |
| `--season`、`--episode` | 仅适用于 `--title` 指定的电视剧。两者必须同时提供，均为十进制正整数。`--episode 010` 表示第 10 集。省略两者表示整部作品。 |
| `--tmdb-ids` | 用英文逗号分隔的十进制正整数。只处理整部作品。不能与单部参数同用。 |
| `--list` | 两个命令列出相同的有效标记。除全局选项外，只接受可选的 `--title` 筛选。 |

`rk` 去除每个 ID 两端的空白，按数值去重，保留首次出现的顺序。空项、零和越界值均无效。

缺少参数值、重复指定同一业务参数或参数冲突都会导致整批拒绝。命令也不接受未知选项和多余的位置参数。

### 撤下参数

这些参数仅适用于 `rk library withdraw` 直接指定的目标。

| 参数 | 行为 |
| --- | --- |
| `--note` | 在撤下标记中记录备注。 |
| `--media-root` | 指定本机可访问的媒体根目录。默认使用 `sources.yaml` 中的 `fntv.media_root`。 |
| `--stored-root` | 指定登记路径使用的根目录。`rk` 将该前缀替换为本机媒体根目录。省略时沿用登记路径。 |
| `--plan-out` | 将预览计划写入新文件。不能与 `--apply` 或 `--plan` 同用。 |

配置、登记和本机路径都使用 `/data/media` 时，无需指定两个根目录参数。恢复不需要媒体根目录。

### `--plan` 与 `--plan-out`

`--plan` 只适用于撤下。目标、备注和根目录均来自计划文件。命令行不能覆盖这些值。

计划文件使用 v3 格式。单部计划为 JSON 对象，批量计划为 JSON 数组。计划可能包含带签名的播放地址。报告和日志不输出这些地址或原始文件内容。

`--plan-out` 以 `0600` 权限独占创建文件。路径已有文件、目录或符号链接时，命令返回 `plan_exists`，退出码为 2。悬空链接和其他进程抢先创建的文件也受保护。写入失败时，命令只清理自己创建的不完整文件。

如果预览已完成，但父目录不存在或没有写入权限，导出会失败。命令保留预览结果，返回 `partial` 并退出 1。媒体和登记不变。

## 校验与执行

### 只读范围

预览、检查计划和列出标记都不修改媒体、登记或外部业务状态。命令不创建目录、登记库、锁文件、缓存或历史记录。登记库缺失或版本不兼容时，命令报错，不建库也不迁移。显式指定 `--plan-out` 时，预览只写指定的计划文件。

### 整批校验

命令按以下顺序校验整批目标。任一目标无效，整批请求都会被拒绝。

1. `rk` 检查参数和计划格式。`--tmdb-ids` 格式有误时，命令一次报告所有错误位置，不打开登记库。
2. 命令只读查询登记库，核对作品、类型、范围和标记历史。报告按输入顺序列出全部未登记的 ID。在整批通过前，命令不访问媒体根目录，不输出作品预览，也不创建计划文件。
3. 撤下命令检查媒体根目录和文件。直接执行时，命令先为全部目标生成一份内存计划。使用 `--plan` 时，命令只检查计划中已有的操作。
4. 只有指定 `--apply` 时，`rk` 才获取数据目录写锁。命令在锁内复核整批执行条件，持锁到执行结束。

检查已有计划时，`rk` 核对版本、范围、重复目标、根目录身份、标记历史和每条明细的现状。检查不会增加文件或更新授权。写入前发现任一目标的计划已过期，整批拒绝。

### 撤下

登记库校验通过后，文件仍可能发生变化。撤下命令逐个处理目标。

1. `rk` 在同一事务中复核撤下历史并写入标记。
2. 每次删除前，命令核对有效标记、媒体根目录、目录身份、路径、文件归属、登记和文件内容。
3. 只有计划允许删除且能确认归属的 `.strm` 文件才会被删除。
4. 清理登记前，命令再次检查登记是否仍与计划匹配。
5. 清理目录时，命令只删除计划允许清理且因本次删除变空的目录。

如果计划只允许清理登记，命令不会删除文件。文件重新出现时，命令保留登记并报告失败。MP4 和非空目录按规则保留，不计为失败。

### 恢复

整部标记和单集标记相互独立。解除整部标记会保留单集标记。解除单集标记后，如果整部标记仍有效，该集仍不能补入。

恢复报告说明哪些标记仍会阻止补入。预览的 `would_remain` 列出预计剩余的标记。执行结果的 `remaining` 列出实际剩余的标记。

## 退出码与批量结果

| 退出码 | `status` | 条件 |
| --- | --- | --- |
| 0 | `preview` | 预览或检查计划成功。 |
| 0 | `success` | 列表查询成功，包括空列表。 |
| 0 | `success` | 执行成功且有改动。 |
| 0 | `unchanged` | 所有目标都已满足要求，无需改动。 |
| 1 | `failed` | 运行失败，没有已完成的目标，也没有改动。 |
| 1 | `partial` | 运行失败，已有目标完成或已有实际改动。 |
| 2 | `rejected` | 参数、目标或计划无效，计划过期，或导出路径已存在。 |
| 130 | `partial` | 命令收到 `SIGINT` 并有序停止。 |
| 143 | `partial` | 命令收到 `SIGTERM` 并有序停止。 |

中断优先于整批拒绝，整批拒绝优先于运行失败。执行时，只有 `succeeded` 和 `unchanged` 算已完成。执行前的内部预览不算完成。只读模式按已完成的预览或检查计数。

### 继续或停止

局部失败只影响当前目标。命令停止该目标中已不满足执行条件的操作，继续处理其他安全目标。删除失败、解除标记失败和执行中的单个目标变化都属于此类。

写锁超时、执行中媒体根目录变化或登记库无法可靠读写会停止整批操作。已完成的改动不回滚。两个目标之间停止时，命令不会把下一个目标记为失败。

下表以 27 部作品中第 12 部执行时发生故障为例。

| 故障 | `succeeded` | `failed` | `not_run` |
| --- | ---: | ---: | ---: |
| 只有第 12 部删除失败，其余全部成功 | 26 | 1 | 0 |
| 前 11 部成功，第 12 部执行时媒体根目录变化 | 11 | 1 | 15 |

### 中断

执行或检查期间收到首个 `SIGINT` 或 `SIGTERM` 后，命令不再开始新操作。命令记录当前操作的结果并释放写锁。即使尚无改动，命令也按信号退出。

操作结束后，命令确定结果和退出码，再输出报告。如果此时收到信号，命令会继续写完报告，保留已确定的退出码。通过管道调用时，持续读取输出直到文件末尾。

有序中断时，`--json` 仍输出一份完整结果。`errors[]` 中的 `code` 为 `interrupted`，`signal` 记录信号。进程在命令开始处理信号前就被终止、收到 `SIGKILL`、再次遭强制终止、崩溃或输出管道断开时，无法保证结果完整。

### 重试与重复执行

只有写锁竞争超时会返回 `busy` 和 `retryable=true`。此时所有目标均未开始。调用方可延迟后用原参数重试。命令会重新校验，重试仍可能失败。

其他失败的 `retryable` 均为 `false`。权限错误和锁机制故障不会返回 `busy`。

目标或根目录发生变化时，`next_action` 为 `repreview`。标记已恢复时的 `intent_restored` 和标记冲突时的 `intent_conflict` 也要求重新预览。脚本不得自动生成并执行新计划。

| 重复执行的条件 | 结果 |
| --- | --- |
| 已撤下，没有待清理的文件或登记 | `status` 为 `unchanged`，`reason_code` 为 `already_withdrawn`，退出 0。 |
| 已写入标记，仍有可安全清理的文件或登记 | 命令复核后继续清理，按实际结果计数。已删除的文件不重复计数。 |
| 作品已登记，指定范围已无撤下标记 | 恢复返回 `unchanged` 和 `marker_missing`，退出 0。 |
| 撤下后已恢复，再次执行原撤下计划 | 整批返回 `rejected`，目标原因为 `intent_restored`，退出 2。命令不重建标记，也不删除补回的文件。 |

## 文本输出

`--help` 分别说明默认行为、执行方式和出错后的行为。

文本报告保留作品、季集、路径、大小、判断依据、保护原因、失败原因和剩余标记。直接执行时，同一份预览只显示一次。预览报告只描述预计变化。

最后一行以 `summary:` 开头，区分预览、完成、无需操作、拒绝、失败、部分完成和中断。

## JSON 输出

指定 `--json` 后，标准输出 `stdout` 只包含一份 UTF-8 JSON 文档。参数解析失败、校验失败、写锁超时和有序中断也遵守这条规则。日志和警告写入标准错误 `stderr`。`--help` 单独输出帮助文本。

### 顶层字段

每份结果都包含下列字段。空数组写作 `[]`。适用的计数字段即使为零也保留。

| 字段 | 值 |
| --- | --- |
| `contract` | 固定为 `rk.library.v1`，与计划文件版本独立。 |
| `command` | `withdraw` 或 `restore`。 |
| `mode` | `preview`、`apply`、`plan` 或 `list`。无法确定模式时为 `null`。 |
| `status` | [退出码与批量结果](#退出码与批量结果)中的整批状态。 |
| `summary` | 本次请求的汇总计数。 |
| `results` | 目标结果数组。列表模式下为有效标记数组。 |
| `errors` | 只包含命令或批次错误的数组。 |

删除字段、改变字段类型或改变字段含义时，契约版本随之升级。

### 错误归属

命令或批次错误只出现在 `errors[]` 中。每条错误包含 `code`、`message` 和 `retryable`。按需附加 `signal`、`next_action` 或从 1 开始的参数位置。

目标失败只记在对应的 `results[]` 中。即使 `errors` 为空，命令也可能退出 1。判断整批成败的依据是退出码和 `status`。

### 目标结果

除列表模式外，`results[]` 按去重后的请求顺序排列。每个已知目标占一条，包括未开始的目标。无法确定目标集合时，`results` 为空数组。

| 字段 | 含义 |
| --- | --- |
| `tmdb_id` | 作品 ID。片名无法唯一匹配时为 `null`，结果保留输入的片名。 |
| `scope` | 整部为 `title`，单集为 `episode`。单集另含 `season` 和 `episode`。 |
| `outcome` | 当前目标的处理结果。 |
| `reason_code` | 目标结果的原因。成功且无特殊原因时为 `ok`。多条明细失败时取首个失败原因。 |
| `changed` | 是否实际修改了媒体或登记。写入或解除标记也算改动。 |
| `retryable` | 是否允许使用原参数重试。 |
| `items` | 明细数组。每条明细保留各自的原因。 |
| `message`、`next_action` | 可选的说明和后续操作。 |

整批停止时，受影响的目标用 `batch_stopped` 表示停止原因。具体故障只记在 `errors[]` 中。

例如，批量请求中的一个数字 ID 未登记时，命令保留该 ID，按下表报告所有目标。

| 目标 | `outcome` | `reason_code` |
| --- | --- | --- |
| 未登记的 ID | `not_run` | `title_not_found` |
| 同批已登记的 ID | `not_run` | `batch_rejected` |

### 目标计数

除列表模式外，`summary.requested` 等于 `results` 的长度，也等于各类 `outcome` 的计数之和。每种结果在 `summary` 中都有同名计数。

| 模式 | `outcome` 的取值 |
| --- | --- |
| `apply` | `succeeded`、`unchanged`、`failed`、`not_run` |
| `preview`、`plan` | `planned`、`unchanged`、`failed`、`not_run` |

### 撤下明细

`items[]` 的每条明细都有 `item_id`、`action`、`outcome` 和 `reason_code`。适用时还包含路径、登记 ID、季集、大小、判断依据和实际操作结果。

同一份计划内，目标和明细在计划中的位置共同确定 `item_id`。每条获准执行的明细在执行结果中恰好出现一次。未开始的明细记为 `not_run`。独立扫描生成的两份计划不保证逐条对应。

受保护的文件和空目录清理单独列出。v3 计划没有保存的保护明细不会在执行时重建。

### 撤下计数

每个撤下目标都包含以下计数。`summary` 按字段累加各目标的值。参数错误导致目标集合无法确定时，只返回目标计数。

| 字段 | 计数范围 |
| --- | --- |
| `planned_items` | 计划中删除文件或清理登记的明细数。 |
| `planned_bytes` | 计划生成时预计删除的文件字节数。 |
| `deleted` | 实际删除的文件数。 |
| `bytes` | 实际删除的文件字节数。 |
| `unregistered_deleted` | 已删文件中没有登记的可信文件数，已计入 `deleted`。 |
| `rows_removed` | 实际清理的登记数。 |
| `directories_removed` | 实际删除的空目录数。 |
| `protected` | 按规则保留的明细数，包括 MP4 和非空目录。 |
| `failed_items` | 执行失败的明细数，不含受保护或未开始的明细。 |

预览时，`deleted` 和 `bytes` 均为 0。`summary.failed` 统计失败的目标数，`summary.failed_items` 统计失败的明细数。

检查或重跑已保存的计划时，`planned_items` 和 `planned_bytes` 沿用原计划。即使文件已删除，这两个值仍保留。用 `deleted` 和 `bytes` 判断本次实际删除量。

例如，命令删除了一个文件，随后清理登记失败。`deleted` 为 1，`bytes` 计入已删文件的大小。`rows_removed` 为 0，`failed_items` 为 1。该目标的 `outcome` 为 `failed`，`changed` 为 `true`。即使只有一个目标，整批状态仍为 `partial`，退出码为 1。

### 标记列表

`list` 模式下，`results[]` 中的每条标记包含 `tmdb_id`、`media_type`、`scope`、`label`、`note` 和 `created_at`。单集标记另含 `season` 和 `episode`。

| `summary` 字段 | 计数范围 |
| --- | --- |
| `titles` | 去重后的作品数 |
| `markers` | 有效标记总数 |
| `title_markers` | 整部标记数 |
| `episode_markers` | 单集标记数 |

列表和恢复结果都不包含撤下计数。

### 参数错误示例

命令在确定模式前遇到未知参数，退出码为 2。

```json
{
	"contract": "rk.library.v1",
	"command": "withdraw",
	"mode": null,
	"status": "rejected",
	"summary": {
		"requested": 0,
		"succeeded": 0,
		"unchanged": 0,
		"failed": 0,
		"not_run": 0
	},
	"results": [],
	"errors": [
		{
			"code": "invalid_argument",
			"message": "Unknown flag --yes. Use --apply",
			"retryable": false
		}
	]
}
```

### 部分恢复失败示例

作品 72896 的标记已解除。作品 12345 的标记仍然有效。命令退出 1，`errors` 为空。

```json
{
	"contract": "rk.library.v1",
	"command": "restore",
	"mode": "apply",
	"status": "partial",
	"summary": {
		"requested": 2,
		"succeeded": 1,
		"unchanged": 0,
		"failed": 1,
		"not_run": 0
	},
	"results": [
		{
			"tmdb_id": 72896,
			"scope": "title",
			"outcome": "succeeded",
			"reason_code": "marker_removed",
			"changed": true,
			"retryable": false,
			"items": [],
			"remaining": []
		},
		{
			"tmdb_id": 12345,
			"scope": "title",
			"outcome": "failed",
			"reason_code": "marker_not_removed",
			"changed": false,
			"retryable": false,
			"items": [],
			"remaining": [
				{
					"tmdb_id": 12345,
					"media_type": "tv",
					"scope": "title",
					"label": "示例剧",
					"note": "",
					"created_at": 1700000000
				}
			]
		}
	],
	"errors": []
}
```
