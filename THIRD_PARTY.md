# 第三方依赖

ReelKeeper 的 [MIT 许可证](LICENSE)只适用于项目自身的代码。这个源码仓库通过 [go.mod](go.mod) 引用 Go 模块，未将第三方模块源码打包进仓库。

## 编译 rk 用到的模块

下表合并了 Linux、macOS、Windows 上 `amd64` 架构、`CGO_ENABLED=0` 的依赖。具体版本见 `go.mod`。许可证以对应版本的文件为准。

| 许可 | 模块 |
| --- | --- |
| Apache-2.0 | `github.com/spf13/cobra`、`github.com/inconshreveable/mousetrap` |
| MIT | `github.com/dustin/go-humanize`、`github.com/mattn/go-isatty`、`github.com/ncruces/go-strftime` |
| BSD-3-Clause | `github.com/google/uuid`、`github.com/remyoudompheng/bigfft`、`github.com/spf13/pflag`、`golang.org/x/sys`、`modernc.org/mathutil` |
| MIT 和 Apache-2.0，按文件区分 | `gopkg.in/yaml.v3`，另见模块中的 `NOTICE` |
| BSD-3-Clause，另有随附声明 | `modernc.org/libc`、`modernc.org/memory`、`modernc.org/sqlite` |

`libc` 含 Go、musl 和 netdb 代码，另见 `LICENSE-GO`、`COPYRIGHT-MUSL` 和 `honnef.co/go/netdb/LICENSE`。`memory` 另有 `LICENSE-GO` 和 `LICENSE-MMAP-GO`。`sqlite` 模块的许可与 SQLite 引擎的公有领域声明不同，见 `SQLITE-LICENSE`。

## 复核和分发

更新依赖或改变构建目标后，在仓库根目录核对实际编入的模块。下面的命令同时列出版本和本机缓存目录，便于查看许可原文。

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go list -mod=readonly -deps \
  -f '{{if and .Module (not .Module.Main)}}{{.Module.Path}} {{.Module.Version}} {{.Module.Dir}}{{end}}' \
  ./cmd/rk | sort -u
```

分发二进制文件时，按实际构建产物收集 Go 运行时和各依赖要求保留的版权、许可原文及通知。分发镜像时另行核对基础镜像、FFmpeg 及系统包。上表只说明源码引用的模块。
