# ReelKeeper · 影库管家

ReelKeeper 是管理自建媒体库的命令行工具。你可以用 `rk` 匹配片名、查找缺集，把播放链接或视频文件放进媒体库。选集、播放和续播仍在你熟悉的媒体服务器里完成。

| 你想做什么 | 需要什么 |
| --- | --- |
| [把一集加入媒体库，播放时再选线路](docs/streaming.md) | 可用的 CMS 视频源、TMDB API 密钥和支持 `.strm` 的媒体服务器。播放时保持 `rk serve` 运行。 |
| [把电视剧保存为本地视频](docs/bt.md) | Linux、Prowlarr 和 qBittorrent。你可以指定一集，也可以授权持续保存。收藏本身不会触发下载。 |
| [查看已登记的作品和缺集](docs/library-inventory.md) | 一份已有的 ReelKeeper 登记库 `registry.db`。查询不需要连接媒体服务器。 |

项目不提供资源站点。请自行配置有权使用的来源。已有部署升级前，先[检查来源地址和限流设置](docs/operations.md#升级前检查来源设置)。

## 快速开始

先在本机启动服务，检查它能否响应。下面的步骤不需要 API 密钥，也不会扫描你的媒体库。

### 1. 编译命令行工具

安装 Go 1.22 或更高版本。下载源码后，在仓库根目录用 Bash 运行以下命令。首次编译可能需要下载 Go 依赖。

```bash
work=$(mktemp -d "$HOME/reelkeeper.XXXXXXXX") || exit 1
export RK_CONFIG="$work/config"
export PATH="$work:$PATH"
printf '工作目录 %s\n' "$work"
go build -o "$work/rk" ./cmd/rk && rk version
```

记下工作目录。看到 `rk` 的版本和目标平台后，继续使用当前终端。

### 2. 检查示例配置

把[配置模板](configs/)复制到新目录。已有部署请先看[备份与升级](docs/operations.md)。

```bash
mkdir "$RK_CONFIG" || exit 1
for file in configs/*.example.yaml; do
	name=${file##*/}
	cp "$file" "$RK_CONFIG/${name%.example.yaml}.yaml" || exit 1
done
rk rules validate
```

看到 `rules validate: OK` 表示配置通过检查。示例没有填写 `playback.serve_url`，首次检查可能同时提示 `serve_url is empty`。写入播放链接之前再填入播放器能访问的地址。

### 3. 检查本机服务

`rk serve` 默认每 15 分钟运行一次自动任务。试用时关闭定时任务，只监听本机。

```bash
rk serve --addr 127.0.0.1:7570 --auto-interval 0 --download-interval 0
```

在同一台电脑上打开 [http://127.0.0.1:7570/health](http://127.0.0.1:7570/health)。看到 `ok` 表示服务已启动。此时还没有登记作品，也没有测试播放。

按 `Ctrl+C` 停止试用。接下来可以[用一集检查串流播放](docs/streaming.md)，或[用 Docker Compose 部署](docs/compose.md)。

## 使用指南

| 任务 | 文档 |
| --- | --- |
| 配置来源、播放器地址或飞牛，读取命令结果 | [配置与命令行参考](docs/configuration.md) |
| 找出缺集，区分缺少文件和缺少登记 | [作品与分集盘点](docs/library-inventory.md) · [补集与修复](docs/repair.md) |
| 排查打不开的播放链接或 NAS 写入失败 | [检查播放清单和首个分片](docs/artifact-verify.md) · [检查写入权限](docs/strm-write.md) |
| 阻止某部作品或某一集再次入库 | [撤下与恢复](docs/withdraw.md) · [参数、退出码与 JSON](docs/cli-contract.md) |
| 修改配置或恢复数据 | [规则回滚](docs/rules-backups.md) · [备份、恢复与停用](docs/operations.md) |

用 `rk --help` 查看命令。用 `rk episode fetch --help` 这类子命令帮助查看参数。

## 参与开发

[贡献指南](CONTRIBUTING.md)说明如何运行测试、报告问题和提交改动。公开日志前，先删去密钥、私人地址和媒体路径。

ReelKeeper 采用 [MIT 许可证](LICENSE)。[第三方依赖](THIRD_PARTY.md)各自保留原有许可。
