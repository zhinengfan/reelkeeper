# ReelKeeper · 影库管家

**平时用播放链接追剧。想留下的集数，再保存成视频。**

ReelKeeper 在 NAS 上运行。初次安装时打开设置面板，选择播放、保存或两者都用。配好后可以关闭面板，继续用媒体服务器看剧，用自己的 Agent 查询进度、调整画质或切换下载器。

[安装与配对](docs/compose.md) · [加入第一集](docs/streaming.md) · [收藏与下载](docs/bt.md) · [接入 Agent](docs/agent.md) · [备份与升级](docs/db-maintenance.md)

## 要准备什么

只装 ReelKeeper 就能打开面板。每项功能按需配置，可以分几次完成。

| 我想做什么 | 需要准备什么 |
| --- | --- |
| 在电视上看剧 | 可写的媒体目录、播放器能访问的地址、获准使用的 CMS 视频源和支持 `.strm` 的播放器或媒体服务器。按剧名在线匹配时需要 TMDB 密钥 |
| 接收已下载的视频 | 已登记的作品、允许保存的季集，以及夸克、百度、阿里网盘或下载工具可交付文件的目录。可保留现有下载方式 |
| 搜索网盘资源 | 启用[内置搜索](docs/pansearch.md)，选择获准访问的来源。无需单独部署 PanSou。搜索和转存分开授权 |
| 让网盘取回指定文件 | 夸克、百度需要在服务运行环境装好对应工具并授权。能力不足时使用目录交件。阿里网盘目前使用目录交件 |
| 通过 BT 下载 | 选择下载器和路径。自动搜索可接 Prowlarr、Jackett 或 Torznab。有种子文件可跳过搜索服务 |
| 在飞牛影视点收藏后自动保存 | 配置飞牛影视同步、跟随范围、保存渠道及定时执行。先核对账号和已登记季。已有收藏需另外确认接管 |

ReelKeeper 不提供片源。请只访问和保存你有权使用的内容。qBittorrent、Transmission、飞牛下载可按实例配置，默认选择可改。前两者支持受控提交。飞牛下载目前支持探测和文件交接，不能承诺自动下单。飞牛影视与飞牛下载分别授权。

## 快速开始

### 1. 启动服务

新安装在源码目录按[部署指南](docs/compose.md)创建数据目录并启动服务。无需先填一套配置文件。已有安装先看[升级检查](docs/db-maintenance.md)，保留原目录。

在部署目录使用交互终端打开面板。NAS 容器管理器的终端里直接运行 `rk panel open`。

```bash
docker compose exec reelkeeper rk panel open
```

用浏览器打开终端显示的地址，输入一次性码。模板中的 `127.0.0.1:7571` 只供宿主机访问。[从电脑访问另一台 NAS](docs/compose.md#从另一台设备访问)时，先设置受保护的连接。

### 2. 匹配并登记第一部剧

选择「在线播放」，媒体目录填 `/data/media`。填入播放器能访问的地址、CMS 视频源和 TMDB 密钥。点击「测试连接与环境」，核对「预览更改」，确认并应用。只想收文件时，可直接看[本地保存指南](docs/bt.md)。

将示例剧名和年份换成实际值。

```bash
docker compose exec reelkeeper rk match run --title '示例剧' --year 2024 --type tv
```

核对结果，记下 `tmdb_id`。如果返回 `queued`，先[确认候选作品](docs/streaming.md#2-匹配作品)。

### 3. 写入首集并试播

把 `123` 换成刚才的 `tmdb_id`。保留 `--episodes 1`，只写入第一集的链接。要先预览，可在命令末尾加 `--dry-run`。

```bash
docker compose exec reelkeeper rk episode fetch --source cms --tmdb-id 123 --season 1 --episodes 1
```

看到 `written=1` 后，让媒体服务器扫描 `data/media`，打开第一集检查画面和声音。播放时，服务会为这集选择可用线路。若无法播放，先[检查服务地址和片源](docs/streaming.md#5-在播放器上验证)。

### 4. 让后台继续工作

点「完成并关闭」可关闭设置端口，播放和定时任务会继续运行。默认每 15 分钟检查已登记电视剧，按作品和季轮流补缺集。自动保存默认关闭。开启跟随收藏后，后台只处理授权范围内已经播出、尚缺本地视频的集数。

```bash
docker compose exec reelkeeper rk status --json
docker compose exec reelkeeper rk agent status --json
```

`/health` 用来检查进程是否还在运行。要知道某一集为什么没下载，查看[任务诊断](docs/bt.md#查询或取消任务)和 `business_health`。如果只想试播一集，请先[暂停自动追剧](docs/compose.md#4-开启自动追剧)。

## 鸣谢

感谢 [fish2018/PanSou](https://github.com/fish2018/pansou) 及其贡献者。内置网盘搜索基于 [PanSou 固定版本](https://github.com/fish2018/pansou/tree/221665fb2c9279f22af4684ea2d8c0c331eac1cc)，随包保留 [MIT 许可与版权声明](tools/pansou/LICENSE) 和第三方依赖声明。请在获得授权的范围内使用各搜索来源。详见[来源清单、启用和更新方法](docs/pansearch.md)与[第三方许可](THIRD_PARTY.md)。

---

[缺集盘点](docs/library-inventory.md) · [补集与修复](docs/repair.md) · [备份与升级](docs/operations.md) · [参与开发](CONTRIBUTING.md) · [MIT 许可证](LICENSE)
