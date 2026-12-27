# syntax=docker/dockerfile:1

# Use docker-compose.example.yaml for a new installation.
ARG GO_VERSION=1.25.11
FROM golang:${GO_VERSION}-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION
ARG COMMIT
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w -X 'main.buildVersion=${VERSION}' -X 'main.buildCommit=${COMMIT}'" -o /out/rk ./cmd/rk

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS pansearch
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
 && adduser -D -u 1000 rk \
 && mkdir -m 0700 /config && chown rk:rk /config
COPY --from=build /out/rk /usr/local/bin/rk

# 默认非 root；实际部署时用 user: "UID:GID" 覆盖成能读写媒体库的那个用户。
ENV RK_CONFIG=/config
USER rk
EXPOSE 7570 7571

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s \
  CMD wget -qO- http://127.0.0.1:7570/health >/dev/null || exit 1

ENTRYPOINT ["rk"]
CMD ["serve", "--addr", "0.0.0.0:7570"]

FROM runtime AS reelkeeper
COPY --from=pansearch /bundle/rk-pansearch /usr/local/bin/rk-pansearch
COPY --from=pansearch /bundle/licenses/ /usr/share/licenses/rk-pansearch/
