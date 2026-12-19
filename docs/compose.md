# 用 Docker Compose 部署串流服务

在运行媒体服务器的主机上准备 Docker Compose、源码和一个空的本地媒体目录。以下步骤在仓库根目录开始。已有数据请先[备份](operations.md)。BT 下载需要[不同的挂载方式](bt.md#准备运行环境)。

## 1. 分开存放源码与配置

在 Bash 中运行以下命令。记下输出的部署目录。后续只在部署目录中保存配置、密钥和登记库。

```bash
src="$PWD"
deploy=$(mktemp -d "$HOME/reelkeeper-compose.XXXXXXXX") || exit 1
printf '部署目录 %s\n' "$deploy"
mkdir "$deploy/config" "$deploy/data" || exit 1
cp docker-compose.example.yaml "$deploy/compose.yaml" || exit 1
for file in configs/*.example.yaml; do
	name=${file##*/}
	cp "$file" "$deploy/config/${name%.example.yaml}.yaml" || exit 1
done
cd "$deploy" || exit 1
printf '源码目录 %s\n' "$src"
id -u
id -g
```

## 2. 修改服务配置

编辑 `compose.yaml` 中的 `services.reelkeeper`。保留模板已有的环境变量和健康检查。

1. 把 `build: .` 中的点换成上一步输出的源码绝对路径。构建会复制源码目录中的文件。确保其中没有个人配置、数据库或密钥。
2. 将 `user` 改为上一步显示的用户 ID 和组 ID，例如 `"1000:1000"`。确认该账号能读写配置和媒体目录。
3. 将 `/path/to/your/media` 换成宿主机媒体目录。保留容器路径 `/data/media`。登记库放在 `./config`，容器内路径为 `/config`。
4. 首次启动时，在 `build` 同级添加以下字段，关闭定时写入。

```yaml
command: ["serve", "--addr", "0.0.0.0:7570", "--auto-interval", "0", "--download-interval", "0"]
```

按[串流配置](streaming.md#1-选定来源和目录)修改 `config/sources.yaml`。设置 `fntv.media_root: /data/media`。把 `playback.serve_url` 指向播放器能访问的宿主机地址。模板会发布端口 `7570`，只允许可信网络访问。

需要匹配作品时，在部署目录的 `.env` 中设置 `TMDB_API_KEY`。不要把 `.env` 放进源码仓库。修改环境变量后，重新运行 `docker compose up -d` 让容器使用新配置。

## 3. 检查并启动

```bash
docker compose build reelkeeper &&
	docker compose run --rm --no-deps reelkeeper rules validate &&
	docker compose up -d reelkeeper
```

```bash
docker compose ps
docker compose exec reelkeeper rk version
curl -fsS http://127.0.0.1:7570/health
```

看到 `ok` 后，按[匹配作品](streaming.md#2-匹配作品)继续。跳过在宿主机输入密钥和启动 `rk serve` 的步骤。容器已运行服务。把后续 `rk` 命令改为 `docker compose exec reelkeeper rk`，例如以下命令。

```bash
docker compose exec reelkeeper rk match run --title '示例剧' --year 2024 --type tv
```

停用时在部署目录运行 `docker compose stop reelkeeper`。停用期间，指向该服务的 `.strm` 无法播放。
