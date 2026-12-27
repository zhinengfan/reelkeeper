# 把一集电视剧加入媒体库

本指南使用 CMS 视频源。ReelKeeper 在媒体目录里写入一个 `.strm` 文本文件。播放器打开这个文件时，`rk serve` 根据作品和集号选择播放线路。视频不会整集下载到媒体目录。

以下命令在 NAS 的 Compose 部署目录运行。第一次使用从[部署服务](compose.md)开始。若面板已配置视频源和 TMDB 密钥，可直接[匹配作品](#2-匹配作品)。只想试一集时，先[暂停定时任务](compose.md#4-开启自动追剧)。

## 1. 选定来源和目录

1. 把挂载到 `/data/media` 的 NAS 本地目录加入媒体服务器。确认容器账号可以写入，媒体服务器账号可以读取。
2. 运行 `rk panel open` 后选择「在线播放」，添加 CMS 和 TMDB 凭据。也可手工编辑部署目录的 `data/config/sources.yaml`。在 `cms` 下只保留你有权使用的站点。填写站点的 `key`、`api` 和所需的 `referer`，设置 `alive: true`。下面的地址仅作格式示例。
3. `fntv.media_root` 填容器内的媒体路径。即使用其他媒体服务器也要填这个字段。`playback.serve_url` 填播放器可以访问的服务地址。把示例主机名换成 NAS 的局域网地址。

```yaml
cms:
  - key: mysite
    name: 我的站点
    api: https://video.example/api.php/provide/vod/
    referer: https://video.example/
    alive: true
fntv:
  media_root: /data/media
  sync_user_state: false
playback:
  serve_url: http://nas.example:7570
```

修改模板中对应字段，避免重复添加同名配置段。`127.0.0.1` 在电视上指向电视自身。`0.0.0.0` 只用于监听。两者都不能填入 `playback.serve_url`。手工改完文件后校验并重启服务。通过[设置面板](compose.md#2-打开设置面板)应用时检查运行版本是否与保存版本一致。

## 2. 匹配作品

把剧名和首播年份换成实际值。匹配时会先检查 `corrections.yaml` 和已有别名。

```bash
docker compose exec reelkeeper rk match run --title '示例剧' --year 2024 --type tv
docker compose exec reelkeeper rk library list --search '示例剧'
```

核对片名，记下正整数 TMDB ID。下文用 `123` 代表这个 ID。如果结果需要确认，先用 `docker compose exec reelkeeper rk match pending` 查看候选，再按 `docker compose exec reelkeeper rk match confirm --help` 确认。确认命令也会更新 `corrections.yaml`。

## 3. 预览第一集

把下文的 `123` 换成刚才确认的 TMDB ID。下面的命令会联网查源。保留 `--dry-run`，只查看可用集号。

```bash
docker compose exec reelkeeper rk episode fetch --source cms --tmdb-id 123 --season 1 --episodes 1 --dry-run
```

核对输出中的作品 ID、`S01` 和集号。若提示本季没有可用来源，检查站点、片名和年份。预览成功仍需在写入时检查权限和播放来源。

## 4. 写入并检查

**去掉 `--dry-run` 会直接写入。** 保留 `--episodes 1`，否则默认选择全部可用集。

```bash
docker compose exec reelkeeper rk episode fetch --source cms --tmdb-id 123 --season 1 --episodes 1
docker compose exec reelkeeper rk library show --title 123 --season 1 --episodes
```

`written=1` 表示新增一集。若 `library show` 同时显示 `HAVE=1` 和 `untracked`，说明已有文件登记，但还没有分集记录。见[盘点结果](library-inventory.md#如何计数)。

`existing` 表示已有的集数。若提示文件已写入但没有登记，先[核对登记和磁盘](repair.md)。遇到权限错误时[在目标目录试写](strm-write.md)。

## 5. 在播放器上验证

从播放器所在网络访问你填写的服务地址，路径加上 `/health`。看到 `ok` 后，让媒体服务器重新扫描目录。打开第一集，核对画面、声音和集号。使用飞牛自动扫描时，优先在 NAS 本机写入。通过 SMB 写入可能无法触发扫描。

试播成功后，可以[开启自动追剧](compose.md#4-开启自动追剧)。服务会轮流检查已登记的季，补齐其他可用集。如果只想保留这一集，保持定时任务关闭即可。

新集刚写入时，如果其他集能播而新集报 `502`，可以等约半分钟再试。服务可能还缓存着更新前的站点分集列表。

如果播放器打不开文件，在仓库根目录另开终端。替换地址和 TMDB ID 后运行下面的命令。

```bash
bash scripts/smoke.sh --base http://nas.example:7570 --sample tmdb:123:tv:1:1
```

脚本请求清单并检查首个分片的 MPEG-TS 封装。它不能证明整集能播。卡顿时分别检查服务主机到清单和分片站点的网络。批量检查见[复验播放链接](artifact-verify.md)。
