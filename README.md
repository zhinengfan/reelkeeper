# ReelKeeper · 影库管家

**新集自动进片库，平时只存 `.strm` 链接，想留的剧再按需下载。**

ReelKeeper 是 NAS 上的自动追剧服务，以 Docker 容器常驻后台。它定时从你配置的 CMS 片源查找更新，按剧名、季和集号整理成 `.strm` 文件，点播时由 NAS 上的本地代理选择播放线路。你照常在飞牛影视等客户端选剧、播放和续看，需要保存时再按集或按季授权 BT 下载。

[快速开始](#快速开始) · [Docker 部署](docs/compose.md) · [配置参考](docs/configuration.md) · [本地保存](docs/bt.md)

## 工作方式

### 按剧或片单自动入库

按剧名添加一次并开启自动追更，新集就会陆续加入片库。也可以接入豆瓣韩剧榜、Bangumi 放送日历等片单，自动发现新剧。

### `.strm` 指向本地代理，换源不换入口

每集的 `.strm` 文件只存一行指向 NAS 的播放地址。旧线路失效后，重新打开这一集，ReelKeeper 会重新检测已配置的片源，选择可用线路，无需逐集修改链接。

### 先看后存，按需下载到本地

平时追剧只存链接，不用为整季视频预留硬盘空间。想重看的几集可以单独下载。想保留整季，可以开启持续保存，让后续新集自动通过 BT 下载。

## 功能参数与使用条件

| 功能 | 默认参数与行为 | 使用条件与限制 |
| --- | --- | --- |
| **自动追更** | 每 15 分钟一轮，每轮最多检查 8 部已入库的剧 | 开启定时任务，配置可写的媒体目录。自动补集目前仅限第一季 |
| **串流选线** | 检测播放清单和首个分片，在 8 秒内最多测试 12 条线路 | 片源在线，播放器能访问 `playback.serve_url`（默认端口 `7570`） |
| **榜单发现** | 支持 TMDB、豆瓣、Bangumi 和 CMS 片单 | 在 `sources.yaml` 中配置 `discover` 并开启定时任务 |
| **飞牛影视同步** | 同步收藏和观看进度，优先检查已登记的收藏作品 | 配置[飞牛连接和签名](docs/configuration.md#飞牛连接和签名)，开启定时任务和 `fntv.sync_user_state` |
| **缺集盘点** | 按剧名、季和集号离线查询 | 仅读取本地 `registry.db` 记录，不扫描磁盘 |
| **本地保存** | BT 下载默认关闭，点收藏不会触发下载 | 在 Linux 上接入 Prowlarr 和 qBittorrent，完成[挂载配置与下载授权](docs/bt.md) |

## 快速开始

> **使用前提**
>
> 装有 Docker Compose 的 NAS、支持 `.strm` 的媒体服务器、TMDB API 密钥和有权使用的 CMS 视频源。ReelKeeper 不提供片源。

### 1. 启动服务

按 [Docker Compose 部署指南](docs/compose.md) 的前 3 步启动容器。首次部署使用空的本地媒体目录，暂时关闭定时任务。看到 `/health` 返回 `ok` 后，就可以添加第一部剧。

### 2. 匹配并登记第一部剧

容器内已装好管理工具 `rk`。在部署目录执行以下命令，记得换成实际的剧名和首播年份。

```bash
docker compose exec reelkeeper rk \
  match run --title '示例剧' \
  --year 2024 --type tv
```

核对匹配结果，记下 `tmdb_id`。如果返回 `queued`，先[确认候选作品](docs/streaming.md#2-匹配作品)。

### 3. 写入首集并试播

把 `123` 换成刚才的 `tmdb_id`。保留 `--episodes 1`，只写入第一集的链接。要先预览，可在命令末尾加 `--dry-run`。

```bash
docker compose exec reelkeeper rk \
  episode fetch --tmdb-id 123 \
  --episodes 1
```

看到 `written=1` 后，让媒体服务器扫描目录。等这部剧出现在片库后，用播放器打开第一集，确认画面和声音正常。若无法播放，先[检查服务地址和片源](docs/streaming.md#5-在播放器上验证)。

### 4. 开启自动追更（可选）

试播成功后，按[部署指南第 4 步](docs/compose.md#4-开启自动追剧)恢复定时任务，并让媒体服务器定期扫描。保留 `discover: []` 就只追自己添加的剧。

服务启动 15 分钟后开始首轮检查，分批查找已登记剧集第一季的缺集，有可用片源就补上链接。

<details>
<summary>不想等第一轮，立即检查更新</summary>

`rk auto` 会处理整个登记库，可能一次为多部剧写入多集播放链接。

```bash
docker compose exec reelkeeper rk auto
```

</details>

## 鸣谢

感谢 [fish2018/PanSou](https://github.com/fish2018/pansou) 及其贡献者。内置网盘搜索基于 [PanSou 固定版本](https://github.com/fish2018/pansou/tree/221665fb2c9279f22af4684ea2d8c0c331eac1cc)，随包保留 [MIT 许可与版权声明](tools/pansou/LICENSE) 和第三方依赖声明。请在获得授权的范围内使用各搜索来源。详见[来源清单、启用和更新方法](docs/pansearch.md)与[第三方许可](THIRD_PARTY.md)。

---

[缺集盘点](docs/library-inventory.md) · [补集与修复](docs/repair.md) · [备份与升级](docs/operations.md) · [参与开发](CONTRIBUTING.md) · [MIT 许可证](LICENSE)
