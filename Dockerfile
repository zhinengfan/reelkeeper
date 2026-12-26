# syntax=docker/dockerfile:1
#
# ReelKeeper 镜像（通用版，给任何想自建的人）
#
#   docker build -t reelkeeper .
#   docker run -d --name reelkeeper -p 7570:7570 \
#     -v /your/media:/data/media -v ./config:/config \
#     -e TMDB_API_KEY=xxx reelkeeper
#
#   媒体库必须 bind mount 到**本地文件系统**。经 CIFS/SMB 写入不会触发
#   飞牛影视的 inotify，永远扫不到新内容 —— 所以容器要跑在 NAS 本机上。

FROM golang:1.22-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION
ARG COMMIT
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w -X 'main.buildVersion=${VERSION}' -X 'main.buildCommit=${COMMIT}'" -o /out/rk ./cmd/rk

FROM --platform=$BUILDPLATFORM golang:1.25.11-alpine AS pansearch
WORKDIR /src
COPY go.mod go.sum LICENSE THIRD_PARTY.md ./
COPY internal/source/pan/panwire/ internal/source/pan/panwire/
COPY tools/pansou/ tools/pansou/
ARG TARGETARCH
RUN GOWORK=off GOTOOLCHAIN=local go -C tools/pansou run -mod=readonly . -os linux -arch "$TARGETARCH" -out /bundle

FROM alpine:3.20 AS runtime
# ffmpeg/ffprobe are runtime verification tools, not build dependencies:
# internal/mediaprobe shells out to both (container probe + first-frame decode)
# and production verification is fail-closed when either is missing. Adding
# them only to the runtime stage keeps the static rk binary/build stage small.
RUN apk add --no-cache ca-certificates tzdata ffmpeg \
 && adduser -D -u 1000 rk
COPY --from=build /out/rk /usr/local/bin/rk

# 默认非 root；实际部署时用 user: "UID:GID" 覆盖成能读写媒体库的那个用户。
ENV RK_CONFIG=/config
USER rk
EXPOSE 7570

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s \
  CMD wget -qO- http://127.0.0.1:7570/health >/dev/null || exit 1

ENTRYPOINT ["rk"]
CMD ["serve", "--addr", "0.0.0.0:7570"]

FROM runtime AS reelkeeper
COPY --from=pansearch /bundle/rk-pansearch /usr/local/bin/rk-pansearch
COPY --from=pansearch /bundle/licenses/ /usr/share/licenses/rk-pansearch/
