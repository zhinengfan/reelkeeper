# 把一集电视剧加入媒体库

本指南使用 CMS 视频源。ReelKeeper 在媒体目录里写入一个 `.strm` 文本文件。播放器打开这个文件时，`rk serve` 根据作品和集号选择播放线路。视频不会整集下载到媒体目录。

先完成[本机试用](../README.md#快速开始)，按 `Ctrl+C` 停止试用服务。以下命令沿用该终端的 `work`、`PATH` 和 `RK_CONFIG`。如果换了终端，先[恢复工作目录设置](configuration.md#配置目录)。

## 1. 选定来源和目录

1. 在 NAS 上准备一个空的本地目录。把它加入支持 `.strm` 的媒体服务器。确认运行 `rk` 的账号可以写入，媒体服务器账号可以读取。
2. 打开 `$RK_CONFIG/sources.yaml`。在 `cms` 下只保留你有权使用的站点。填写站点的 `key`、`api` 和所需的 `referer`，设置 `alive: true`。下面的地址仅作格式示例。
3. 将 `fntv.media_root` 设为 `rk` 看到的媒体目录绝对路径。将 `playback.serve_url` 设为播放器可以访问的服务地址。请替换示例中的路径和主机名。

```yaml
cms:
  - key: mysite
    name: 我的站点
    api: https://video.example/api.php/provide/vod/
    referer: https://video.example/
    alive: true
fntv:
  media_root: /srv/media
  sync_user_state: false
playback:
  serve_url: http://nas.example:7570
```

若沿用模板，修改相应字段，避免重复添加同名配置段。模板中 `discover` 下的 CMS 项也要改用同一个站点键，或移除不用的发现项。

```bash
rk rules validate
```

先处理地址警告。`127.0.0.1` 在电视上指向电视自身。`0.0.0.0` 只用于监听。两者都不能填入 `playback.serve_url`。

## 2. 匹配作品

匹配时会先检查 `corrections.yaml` 和已有别名。检查模板中的纠错示例，移除不适用的条目。

在当前终端设置环境变量 `TMDB_API_KEY`。下面的 Bash 命令会隐藏输入。把剧名和首播年份换成实际值。

```bash
read -rs -p 'TMDB API key: ' TMDB_API_KEY
printf '\n'
export TMDB_API_KEY
rk match run --title '示例剧' --year 2024 --type tv
```

匹配命令会在配置目录创建或打开 `registry.db`。如果结果需要确认，用 `rk match pending` 查看候选。核对候选后按 `rk match confirm --help` 确认。确认命令也会更新 `corrections.yaml`。

用 `rk library list --search '示例剧'` 核对片名，记下正整数 TMDB ID。下文用 `123` 代表这个 ID。

## 3. 预览第一集

下面的命令会联网查源。保留 `--dry-run`，只查看可用集号。

```bash
rk episode fetch --source cms --tmdb-id 123 --season 1 --episodes 1 --dry-run
```

核对输出中的作品 ID、`S01` 和集号。若提示本季没有可用来源，检查站点、片名和年份。预览成功仍需在写入时检查权限和播放来源。

## 4. 写入并检查

**去掉 `--dry-run` 会直接写入。** 保留 `--episodes 1`，否则默认选择全部可用集。

```bash
rk episode fetch --source cms --tmdb-id 123 --season 1 --episodes 1
rk library show --title 123 --season 1 --episodes
```

`written=1` 表示新增一集。若 `library show` 同时显示 `HAVE=1` 和 `untracked`，说明已有文件登记，但还没有分集记录。见[盘点结果](library-inventory.md#如何计数)。

`existing` 表示已有的集数。若提示文件已写入但没有登记，先[核对登记和磁盘](repair.md)。遇到权限错误时[在目标目录试写](strm-write.md)。

## 5. 在播放器上验证

只在可信网络内开放端口。下例监听所有 IPv4 接口，继续关闭定时任务。

```bash
rk serve --addr 0.0.0.0:7570 --auto-interval 0 --download-interval 0
```

从播放器所在网络访问你填写的服务地址，路径加上 `/health`。看到 `ok` 后，让媒体服务器重新扫描目录。打开第一集，核对画面、声音和集号。使用飞牛自动扫描时，优先在 NAS 本机写入。通过 SMB 写入可能无法触发扫描。

如果播放器打不开文件，在仓库根目录另开终端。替换地址和 TMDB ID 后运行下面的命令。

```bash
bash scripts/smoke.sh --base http://nas.example:7570 --sample tmdb:123:tv:1:1
```

脚本请求清单并检查首个分片的 MPEG-TS 封装。它不能证明整集能播。卡顿时分别检查服务主机到清单和分片站点的网络。批量检查见[复验播放链接](artifact-verify.md)。
