# 内置网盘搜索

`rk` 按需启动同目录的 `rk-pansearch`。子进程从标准输入读一条查询，向标准输出写一份结果后退出，不监听端口。NAS 运行期间无需拉取或执行上游代码。使用外置 PanSou 时，仍由 `rk` 直接请求管理员指定的地址。两条路径都不会自动改用其他服务。

## 能查哪些来源

[固定版本](../tools/pansou/upstream.lock)的[来源清单](../internal/source/pan/panwire/sources.tsv)有 186 行数据。上游 `main.go` 实际导入 75 个插件，部署示例启用了其中 71 个。把示例频道和 Go 配置默认值去重后，共有 111 个频道。每行记录一种来源的审查结论。清单中的可选状态只表示适配器提供了相应的免个人凭据功能。

| 分类 | 数量 | 处理方式 |
| --- | ---: | --- |
| `anonymous / search` | 插件 44、频道 111 | 只请求已核对的搜索和详情入口 |
| `guest_session / search` | 插件 1 | 查询时建立临时游客会话，禁用启动预热，不读个人 Cookie |
| `anonymous / direct` | 插件 3 | 只取现成分享，禁止保存、转存和生成分享的 POST |
| `anonymous / titles` | 插件 1 | 只取游客能看的标题，详情需要登录 |
| `anonymous / magnet` | 插件 11 | 只给出磁链线索，缺文件清单时不可直接下载 |
| `login` | 插件 4 | 依赖个人账号、密钥或会话，未编入 |
| `challenge` | 插件 7 | 涉及验证或访问挑战，未编入 |
| `protected_links` | 插件 3 | 受保护链接的访问依据待核，未编入 |
| `duplicate` | 插件 1 | `plugin:afd464e6b3e1a0f7` 与 `plugin:913996092942d5be` 查询同一来源，保留后者 |

**访问许可待核。** 上游代码和示例不能证明第三方允许自动访问。全部 171 个可选入口初始都没有访问授权。维护方须按具体来源、操作和部署用途核实服务条款或取得许可，只向调用方提供有依据的 ID。无法确定时保持关闭。受限的 15 个入口无法通过配置放行。清单和模拟测试也无法证明某个站点在线或能返回有效分享。

在「资源与账号」里展开「内置网盘搜索」，按手头的资料选择一种方法。

- **已有 PanSou 配置**。每次粘贴一行 `ENABLED_PLUGINS=` 或 `CHANNELS=` 开头的名称清单，名称用英文逗号分隔。浏览器按固定版本的规则匹配，显示名称和对应 ID。不要粘贴整个配置文件、网址或登录信息。
- **已有获准的来源 ID**。用空格或逗号分隔后粘贴。可用 `rk source catalog --json` 离线查看完整编号和限制。

全部匹配且均可选时，点「勾选清单」。有未知、受限或已停用的项时，先逐项核实，再只粘贴已获准且可选的项。重复项会合并，第二次选择不会清空第一次的选择。确认访问权限、启用搜索并预览更改。面板只提交选中的 ID，原始名称留在当前页面。确认应用后才会生效。

只在受控环境里查阅[上游固定源码](https://github.com/fish2018/pansou/tree/221665fb2c9279f22af4684ea2d8c0c331eac1cc)。`main_line` 对应注册导入行号，`compose_index` 对应部署示例中各自列表的位置，从 1 开始。`config_default` 记录 Go 配置中的默认项。ID 由 `plugin:` 或 `tg:` 加上“该前缀与小写上游名”的 SHA-256 前 16 个十六进制字符构成。`code` 是按文件名排序的非测试 Go 源文件内容摘要，频道共用解析代码摘要。`origins` 按协议和小写主机名（含显式端口）计算摘要，表中不保存实际地址。`methods` 只给 9 个经核查的只读查询入口放行 POST。摘要用于对应版本和检查改动，不应视为保密手段。

## 接入主程序

```go
client := pan.New(pan.Config{
    Base:            pan.BuiltinBase,
    Types:           cloudTypes,
    ApprovedSources: approvedIDs,
    DisabledSources: disabledIDs,
})
report, err := client.SearchWithStatus(ctx, keyword, limit)
```

- `pan.BuiltinSources()` 列出清单、功能、技术限制和请求方法。`Selectable` 可用于筛掉受限项。`ApprovedSources` 只能来自有权限的配置，不能把全部可选项自动转成授权。禁用项优先。未授权、通配符或未知 ID 会拒绝搜索。
- `report.Results` 按网盘类型排序。`Result.Type` 标识网盘，`Source` 标识来源。分享仍需由后续流程验证和授权。`report.Hints` 中的 `login_required` 和 `manifest_unavailable` 分别指游客标题和缺文件清单的磁链。两者均不作为转存指令。
- `report.Partial` 为真时需要显示“未搜完”。`Remaining` 统计本轮尚未尝试的授权来源，包括退避中的来源。即使返回错误，也可读取 `Sources` 中本轮或退避中的状态、最近成功时间和下次可试时间。诊断不要记录关键词、原始结果、磁链、分享口令或服务响应。
- `ErrBuiltinApproval` 表示没有可用授权或名单无效，`ErrBuiltinUnavailable` 表示子进程缺失或无法启动，`ErrBuiltinBusy` 表示已有查询，`ErrBuiltinFailed` 表示子进程异常、协议不匹配或没有来源完成且无结果。用 `errors.Is` 识别错误。现有 `Search` 保留只返回分享的接口。
- 显式外置时改为 `Base: configuredURL`，只调用该地址的 `/api/search`，禁止自动跟随重定向。外置实例自身管控来源与凭据，内置来源名单不会传给它。

## 隔离和预算

一个 `rk` 进程最多同时启动一个搜索子进程。每批最多查 4 个授权来源，每源最多 4 秒、24 个串行请求，整批最多 12 秒。调用方可设置更短的超时。来源失败后首次退避 30 秒，连续失败时翻倍，最长 32 分钟。成功后重置。退避、最近成功时间和独立探测的轮换顺序只保存在进程内。

自动保存会把搜索进度随单集任务写入登记库。重启后从下一批继续。搜索词、网盘类型、可用来源或内置清单变化时重新开始。每批都重新检查权限。还有来源待查时，面板显示“查询中”。确认所有批次都没有合格结果后，才按授权顺序转到 BT。前面某一批出错时，最后一批成功也会保留未完成提示。只有明确开启 `skip_failed_sources` 时才允许跳过故障来源。

请求不超过 16 KiB，单源累计解压后的响应不超过 2 MiB，单源最多 512 条，整轮结果不超过 8 MiB。子进程丢弃插件日志，主程序不转发标准错误。只允许清单中相应来源的目标，拒绝私网等特殊地址，连接时直接使用已检查的地址。禁止继承代理、个人凭据和伪造的转发地址，禁止自动跟随跳转。

每次使用独立临时目录，退出后回收。关闭持久缓存及异步缓存回调，配置缓存上限 32 MiB。子进程设置 `GOMAXPROCS=2`，Go 软内存目标为 128 MiB，最多使用 10 秒 CPU 和 96 个文件描述符，禁止写入普通文件内容和生成核心转储。Linux 额外设置 192 MiB 数据段限额。系统原有限额更低时沿用更低值。限额配置失败就退出。

Go 内存目标和数据段限额不能保证整个进程的峰值 RSS。临时目录也不能阻止同一系统用户读取其他可读文件。分发前仍须检查上游初始化和文件访问，在隔离的目标环境验证资源与访问边界。若播放受影响，先停用内置搜索。

## 手动续查

手动搜索用 `rk source search --query '示例剧' --json` 读 `next_cursor`。需要分享引用时用 `rk episode fetch --source pan --title '示例剧' --json` 读 `search.next_cursor`。有续查值时，重复同一命令并加上 `--cursor` 和该值。

如果整批来源超时，或者筛选规则排除了本批的所有结果，`episode fetch` 会返回退出码 1。有后续来源时，标准输出仍会给出 `search.next_cursor`。使用 `--dry-run` 时也能续查。请先查看标准错误，确认原因后再决定是否继续。

如果本机筛选规则有误，或者本批分享未能保存，命令不会给出新的续查值。修好后用原命令重试这一批。

返回了搜索报告但没有续查值时，查看报告里的 `partial` 判断本次搜索是否完整。如果最后一批失败且没有报告，请查看标准错误。各批分别返回结果，查询不保存上次的原始响应。字段 `login_required` 统计需要登录的线索，`manifest_unavailable` 统计缺少文件清单的磁链。

## 固定构建与验证

镜像用 Go 1.25.11 分别编译主程序和搜索工具。搜索构建器保留独立模块，在固定的上游代码中编译搜索入口。只解出所需 Go 文件、部署示例、模块清单和许可。不运行上游脚本、服务或测试。

以下命令需要已缓存的 Go 工具链和模块。`archive` 指向从[固定提交归档](https://codeload.github.com/fish2018/pansou/tar.gz/221665fb2c9279f22af4684ea2d8c0c331eac1cc)取得的本地文件，须用绝对路径。省略 `-archive` 时构建器只从 GitHub 下载锁定的归档。构建会同时核对压缩包 SHA-256、PAX 提交号、许可和来源清单。

```bash
work=$(mktemp -d)
export GOPROXY=off
GOTOOLCHAIN=go1.25.11 go -C tools/pansou test -mod=readonly ./...
bash scripts/build-pansearch.sh -archive "$archive" -inventory > "$work/review.tsv"
cmp "$work/review.tsv" internal/source/pan/panwire/sources.tsv
bash scripts/build-pansearch.sh -archive "$archive" -test -out "$work/native"
"$work/native/rk-pansearch" --check
for arch in amd64 arm64; do
  GOOS=linux GOARCH="$arch" bash scripts/build-pansearch.sh \
    -archive "$archive" -out "$work/linux-$arch"
done
bash scripts/check-pansearch-load.sh -archive "$archive"
```

`--check` 只检查注册表，显示提交号、清单协议摘要和数量。`-test` 在每个可选入口注入模拟限流响应，另用虚构内容验证部分实际解析器。建议在只允许回环连接的测试环境运行。`-out` 必须是尚不存在的绝对目录。构建包内含 `rk-pansearch` 和 `licenses/`，实际链接模块、版本或必需声明与[复核记录](../tools/pansou/dependencies.tsv)不符时不生成发行包。Docker 构建用独立阶段把两者复制到运行镜像。

Linux 镜像检查会在禁用网络的成品容器里运行 `rk-pansearch --check`，核对上游提交、协议、实际注册的插件和频道数量。子进程限制普通文件写入，手动检查时让输出留在终端。要留存结果，可以用 `rk-pansearch --check | tee check.json`。

负载脚本另编译仅用于测试的子进程，模拟超大响应、内存压力、崩溃、慢响应和恢复。它用本机模拟源连续请求播放清单和分片，交替测 5 组，每组对照和带搜索各 6 秒，逐次检查响应内容。比较各组全部播放请求的 p95，另报 5 轮 p95 的中位数，门槛为增幅不超过 10%、零新增播放错误、子进程峰值 RSS 不超过 256 MiB。测试用子进程不能随包分发。发布前还需在 2 核、2 GiB 的 Linux amd64 和 arm64 环境核对镜像增量、服务重启数、播放数据和峰值 RSS，再在目标 NAS 上验证。

## 更新和回退

1. 在独立分支核实上游完整提交和归档 SHA-256，更新 [upstream.lock](../tools/pansou/upstream.lock)。先检查许可、模块替换、初始化、文件读写、网络调用和访问条件。许可有变化时先单独复核。
2. 将 `-inventory` 输出重定向到临时文件，和仓库清单做 `diff -u`。提交变动会使所有行重新进入 `unreviewed`，标准错误标明待核或删除的 ID，命令以非零状态退出。不要把输出直接写回当前清单。
3. 逐项核对新增、移除、更名、默认开关、功能和访问依据，明确可用方法和最小目标集合。核实后更新清单和依赖声明，重新生成直至无差异。变更访问范围时同步复核安装方授权。更新 [THIRD_PARTY.md](../THIRD_PARTY.md)，完成两种架构和负载验证，保留已验证版本整包。
4. 单个来源异常时，将 ID 加入 `DisabledSources`。版本回退时成套恢复 `rk`、`rk-pansearch`、许可和相应的授权配置。主程序和子进程的上游提交或清单摘要不一致会在发出请求前被拒绝。也可停用内置搜索，保留已明确配置的外置地址。
