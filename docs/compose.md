# 用 Docker Compose 部署串流服务

在 NAS 上用 Docker Compose 启动 ReelKeeper。第一次先用一个空目录试播，确认电视能播放后再让它定时追剧。已有部署请先看[备份与升级](operations.md)。若要直接保存本地视频，先看 [BT 挂载要求](bt.md#配置挂载)。

准备一个支持 `.strm` 的媒体服务器、TMDB API 密钥和一个有权使用的 CMS 视频源。把项目源码下载到 NAS 并解压。Compose 会用仓库里的 [Dockerfile](../Dockerfile) 构建镜像，首次需要联网。宿主机无需安装 Go。

## 1. 分开存放源码与配置

在包含 [docker-compose.example.yaml](../docker-compose.example.yaml) 的源码目录中打开 Bash，运行以下命令。记下输出的**部署目录**。配置、密钥和登记库都保存在这里，以后重新打开终端也要先进入这里运行 `docker compose`。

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

在部署目录新建 `.env`，输入 `TMDB_API_KEY=`，在等号后填入自己的密钥。不要把这个文件放进源码仓库。端口 `7570` 只向可信网络开放。

首次只追自己选的剧，在**刚复制的模板**中做以下调整。

| 文件 | 怎么改 |
| --- | --- |
| `config/sources.yaml` | 按[串流配置](streaming.md#1-选定来源和目录)填写视频源、容器内路径和电视能访问的地址。把整个 `discover` 列表替换为 `discover: []`，避免开启定时任务后跟着示例榜单添加其他作品。 |
| `config/rules.yaml` | 把整个 `routing` 列表替换为 `routing: []`，先用默认串流方式。保留下载和清理的关闭设置。 |
| `config/corrections.yaml` | 把示例内容替换为 `corrections: []`，避免示例片名覆盖实际匹配结果。 |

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

看到 `ok` 表示服务已启动。接下来可以[匹配并登记第一部剧](../README.md#2-匹配并登记第一部剧)或[只试播第一集](streaming.md#2-匹配作品)。容器已在后台运行，关掉终端也能播放。

## 4. 开启自动追剧

试播成功后，确认 `discover: []` 仍然保留。从 `compose.yaml` 删除第 2 步添加的整行 `command`，在部署目录执行以下命令。

```bash
docker compose up -d reelkeeper
docker compose logs --tail 50 reelkeeper
```

日志出现 `auto timer on` 和 `discover=false`，说明服务会定时处理登记库中的作品。默认启动 15 分钟后跑第一轮，之后每 15 分钟一轮，分批检查已登记电视剧的第一季。找到符合规则的新集时，服务会新增播放链接。让媒体服务器监控这个目录或定期扫描，电视上才能看到新集。

想按榜单添加新作品，可以在 `discover` 中只保留需要的条目，见[来源模板](../configs/sources.example.yaml)。修改挂载的配置文件后运行 `docker compose restart reelkeeper` 重新加载。修改 `.env` 或 `compose.yaml` 后运行 `docker compose up -d reelkeeper`。

只想暂停自动更新，可以恢复第 2 步的 `command` 后重新运行 `docker compose up -d reelkeeper`。执行 `docker compose stop reelkeeper` 会停掉整个服务，指向它的 `.strm` 也会暂停播放。
