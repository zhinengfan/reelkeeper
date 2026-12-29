# 用 Docker Compose 安装 ReelKeeper

以下步骤适合**新安装**。已有作品、配置或下载任务时，先[核对原版本和备份](db-maintenance.md)。切换到空目录会让已有记录看起来像消失了。

## 1. 启动一个容器

在装有 Docker Engine 和 Compose 的 Linux 主机上，用有权运行 Docker 的普通用户进入解压后的项目目录。首次构建需要联网。宿主机无需安装 Go、FFmpeg 或 PanSou。

下面的命令会在当前目录创建 `compose.yaml`、`.env` 和 `data/`。如果已存在同名文件或目录，先核对原安装，避免混用。

```bash
(
  set -euC
  mkdir data
  mkdir data/media data/incoming
  mkdir -m 700 data/config
  cat docker-compose.example.yaml > compose.yaml
  printf 'RK_UID=%s\nRK_GID=%s\n' "$(id -u)" "$(id -g)" > .env
  docker compose up -d --build reelkeeper
)
```

`.env` 只记录运行账号。使用 NAS 的图形管理器时，可以手动创建同样的目录，把[示例](../docker-compose.example.yaml)中的用户和组改成能写入这些目录的账号。在项目目录检查运行情况。

```bash
docker compose ps
docker compose exec reelkeeper rk version
curl -fsS http://127.0.0.1:7570/health
```

播放端口 `7570` 只应对可信网络开放。`/health` 可达说明服务已启动。此时不需要播放源或下载器。首次配置前若提示尚无登记库，先完成面板设置，再查看 `rk status --json`。

| 宿主机目录 | 面板填写的容器路径 | 谁需要访问 |
| --- | --- | --- |
| `data/media` | `/data/media` | ReelKeeper 写入，媒体服务器读取。只将这个目录加入片库 |
| `data/incoming` | `/data/incoming` | 按下载器或网盘建子目录。交付者写入自己的子目录，ReelKeeper 读取 |
| `data/.rk-staging` | 自动使用媒体目录旁的 `.rk-staging` | ReelKeeper 暂存待验片文件并保留视频升级时的回退文件。勿加入片库 |
| `data/config` | `/data/config` | 服务私有。包含配置、凭据、数据库和快照 |

保留 `./data:/data`，让暂存区和媒体库共用这一次挂载。已有的独立配置挂载可以保留。若运行账号不能在 `data` 下创建目录，请预先建好可写的 `data/.rk-staging`。下载器只需挂载自己的子目录。不要将整个 `data` 交给媒体服务器、下载器或 Agent。更新源码时保留这个数据目录和部署文件。

从旧版切换时，先核对下载队列、未结入库和旧 `downloads/staging`。有在途任务时先在原部署结清，保留回退文件。确认旧暂存挂载已空且无任务引用后，才移除这个额外挂载。新版本用 `docker compose exec reelkeeper rk library check-write --publish` [试写入库](bt.md#配置挂载)。

## 2. 打开设置面板

在部署目录执行下列命令。若已进入 NAS 的容器终端，只运行 `rk panel open`。需要交互终端，不能重定向输出或加 `--json`。

```bash
docker compose exec reelkeeper rk panel open
```

终端会显示网址和 8 位一次性码，有效期 5 分钟。在**同一台宿主机**打开显示的网址，输入配对码。不要把码交给 Agent、写进网址或贴到聊天里。重复打开会让原配对码和登录失效。

### 从另一台设备访问

`127.0.0.1` 总是指浏览器所在设备。用户坐在电脑前、服务运行在 NAS 上时，从下面选一种方式。

- **已有 SSH 访问权限**时，可在电脑上临时运行 `ssh -N -L 127.0.0.1:7571:127.0.0.1:7571 user@nas.example`，换成自己的登录信息。保持窗口打开，浏览器访问 `http://127.0.0.1:7571`。完成后结束转发。
- **已有 HTTPS 反向代理**时，让代理通过私有网络直连容器 `7571`，移除宿主的 `7571` 端口映射及 `RK_PANEL_HOST_GATEWAY`。保留 `RK_PANEL_ADDR: 0.0.0.0:7571`，设置 `RK_PANEL_ORIGIN: https://setup.example` 和 `RK_PANEL_TRUSTED_PROXY`，后者填写容器实际看到的单个代理 IP。代理保留公开 `Host`，覆盖 `X-Forwarded-Proto` 为 `https`，清除 `Forwarded`，清除 `X-Forwarded-Host` 或使其与公开主机及端口一致。代理不能开放给不受信任的访问者。
- **直接使用 HTTPS**时，移除 `RK_PANEL_HOST_GATEWAY`，将 `7571` 仅映射到指定的局域网地址。将可信证书链和私钥只读挂入容器，在 `RK_PANEL_CERT`、`RK_PANEL_KEY` 填容器内路径。`RK_PANEL_ORIGIN` 填证书覆盖的实际地址，例如 `https://nas.example:7571`。不再设置受信代理。

修改 Compose 后运行 `docker compose up -d reelkeeper`，再打开面板。地址要精确匹配协议、主机和端口，不能含子路径。遇到拒绝连接先查 `rk panel status`。默认的 `RK_PANEL_HOST_GATEWAY: docker` 只适用于宿主回环映射和可识别的私有 IPv4 网关。若网络模式不符，改用 HTTPS。使用较早的 Docker Engine 时请留意[官方关于 28.0.0 之前回环端口的提示](https://docs.docker.com/engine/network/port-publishing/)。

## 3. 只填写需要的项目

1. 选择「在线播放」「保存到本地」或两者都选。媒体目录使用 `/data/media`。
2. 播放时填电视能访问的地址，例如 `http://nas.example:7570`，添加获准使用的 CMS 来源。在线匹配剧名再填 TMDB 密钥。保存时选[下载器或网盘](bt.md)。可以先只设置文件交接。
3. 在「测试与应用」核对检查范围。只选在线播放时，面板不会联系下载器或检查验片工具。展开「作品识别」或「飞牛影视」可单独检查授权。点击「测试连接与环境」。检查写入能力时需勾选本次允许创建临时文件。核对「预览更改」，再点「确认并应用」。检查受阻的具体项目，已保存配置不代表外部服务已通过测试。
4. 点「完成并关闭」。也可以在终端执行 `rk panel close`。仅关浏览器标签时，面板会在连续 15 分钟无请求后关闭。关停会撤销登录，未完成的绑定也会取消。重启后不会自动开放管理端口。

```bash
docker compose exec reelkeeper rk panel status
docker compose exec reelkeeper rk agent status --json
```

即使 Docker 仍列出 `7571` 映射，关闭后也不能访问设置页。再次运行 `rk panel open` 即可修改。面板应用的配置会由服务重新加载。若提示重启或版本冲突，先重新读取状态。部署指定的字段需改启动参数或环境变量。

## 4. 开启自动追剧

模板默认每 15 分钟检查已登记作品。按[第一集试播](streaming.md)登记作品。媒体服务器应监控媒体目录或定期扫描。无需自动发现新作品时，保持 `discover` 为空。

只试一集或准备暂停定时任务时，先在 `compose.yaml` 的 `services.reelkeeper` 下设置与 `build` 同级的字段。

```yaml
command: ["serve", "--addr", "0.0.0.0:7570", "--auto-interval", "0", "--download-interval", "0"]
```

运行 `docker compose up -d reelkeeper` 生效。恢复时删除这行再运行同一命令。显式的零会覆盖面板设置，参见[定时任务](configuration.md#定时任务)。外部下载器已经接到的任务可能继续执行。`docker compose stop reelkeeper` 会停止整个服务，包括播放。

后续可用[受限 Agent](agent.md)查询进度和提交已经授权的操作。运维请看[业务健康与快照](operations.md)。
