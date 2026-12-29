# 参与 ReelKeeper 开发

## 报告问题

1. 说明你想完成的任务、预期结果和实际结果。
2. 附上 `rk version` 输出、操作系统和部署方式。涉及容器时，说明命令在宿主机还是容器内执行。
3. 提供最短的复现步骤、退出码和必要的错误信息。用虚构的目录、站点和作品复现。
4. 发布前检查正文、截图和附件。移除令牌、Cookie、签名链接、网盘分享码、内网地址和个人路径。不要上传 `.env`、完整配置、撤下计划、登记库或下载任务文件。

## 在本地拦截密钥

安装 [Gitleaks 8.30.1](https://github.com/gitleaks/gitleaks/releases/tag/v8.30.1)，确保终端能运行 `gitleaks version`。在仓库根目录执行以下命令，检查当前配置和暂存内容。

```bash
git config --get core.hooksPath
bash scripts/check-secrets.sh
```

如果没有自定义钩子，在每次克隆后执行一次 `git config --local core.hooksPath .githooks`。已有钩子时，保留原配置，在现有的 `pre-commit` 中调用 `bash scripts/check-secrets.sh || exit 1`。

提交时，[本地脚本](scripts/check-secrets.sh)检查暂存区的完整快照。缺少扫描工具、发现可疑密钥或强制加入被忽略的文件时，提交会中止。检查提示的文件和行号，修正后重新暂存。若密钥已经泄露，先让旧密钥失效。

脚本不检查旧提交、提交说明和未暂存的修改。请手动检查这些内容。测试和示例使用 `.example` 域名和虚构数据。

## 验证改动

在干净的源码目录使用 Go 1.25 或更高版本、Bash 和 Make。CI 和镜像构建固定使用 Go 1.25.11。运行竞态测试需要支持 Go 竞态检测的环境和 C 编译器。将个人配置和测试数据放在仓库外。

```bash
go build -o ./rk ./cmd/rk
./rk --help
make check
```

[本地检查脚本](scripts/check.sh)会检查格式和依赖，编译程序，运行静态检查、测试和部分竞态测试。首次运行可能需要下载依赖。测试使用临时数据和本机模拟服务。

要复测收藏到入库，先让命令行能找到 `ffmpeg` 和 `ffprobe`，再运行下面的测试。它会在临时目录生成静音样片，用模拟的飞牛影视收藏列表驱动本机服务，检查面板关闭后仍能保存、按实测画质命名，重启后不会重复提交。

```bash
go test -mod=readonly -tags ffmpeg -count=1 -run '^Test(FFmpegServeFavoriteFollow|FFmpegDriveHandoff)$' ./cmd/rk ./internal/download
```

Linux 镜像检查还会在 amd64 和 arm64 容器中执行这两项测试。`scripts/check-pansearch-linux.sh` 另用临时挂载运行 `TestFFmpegBindPublication`，复现同一目录分开挂载时的跨设备错误，再检查从只读下载目录复制、验片和重启后入库。内置搜索的清单、许可和负载检查见[网盘搜索开发说明](docs/pansearch.md)。

快照轮换的集成测试会占用较多临时空间。最大一组会同时保留一个 256 MiB 数据库和四份同等大小的副本。Linux CI 会单独执行这项检查。本机复测前请确认临时目录有足够空间。

```bash
go test -mod=readonly -tags integration -count=1 -v ./internal/store -run '^TestSnapshotLargeRotation$'
```

只在允许请求真实数据源时运行 `make verify`。它还需要 Python 3。脚本先执行本地检查，再用临时目录访问豆瓣和 Bangumi。设置了 `MIKAN_BASE` 时，脚本还会请求指定的 RSS 服务。

需要在构建时注明版本时，先设置 `VERSION`。下面两种方式都使用当前 Git 提交。Docker 构建上下文不包含 `.git`。

```bash
go build -ldflags="-X main.buildVersion=$VERSION -X main.buildCommit=$(git rev-parse HEAD)" -o rk ./cmd/rk
docker build --build-arg VERSION="$VERSION" --build-arg COMMIT="$(git rev-parse HEAD)" -t reelkeeper .
```

## 提交改动

1. 从最新的 `main` 创建分支。修复缺陷时，加入能复现问题的测试。
2. 若命令、默认行为或输出有变化，同步更新帮助、示例和相关指南。
3. 用 `git diff --cached` 检查要提交的内容。测试样本和提交说明同样需要脱敏。
4. 向 `main` 提交拉取请求。说明用户会看到什么变化、你如何验证，以及哪些环境尚未验证。
