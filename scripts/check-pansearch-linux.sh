#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
test "$(go env GOOS)" = linux
work=$(mktemp -d)
name="rk-search-check-$$"
cleanup() {
  docker image rm "$name:base" "$name:full" >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

echo "arch=$(go env GOARCH) host_cpus=$(nproc) cpus=2 memory=2g"
GOTOOLCHAIN=go1.25.11 go -C tools/pansou test -mod=readonly -count=1 ./...
bash scripts/build-pansearch.sh -test
bash scripts/build-pansearch.sh -fixture "$work/check"
CGO_ENABLED=0 go test -mod=readonly -tags panload -trimpath -c -o "$work/check/playback" ./internal/source/pan
CGO_ENABLED=0 go test -mod=readonly -tags ffmpeg -trimpath -c -o "$work/check/media" ./internal/download
CGO_ENABLED=0 go test -mod=readonly -tags ffmpeg -trimpath -c -o "$work/check/follow" ./cmd/rk

docker build --target runtime -t "$name:base" .
docker build -t "$name:full" .
base=$(docker image inspect --format '{{.Size}}' "$name:base")
full=$(docker image inspect --format '{{.Size}}' "$name:full")
test "$full" -gt "$base"
echo "image_bytes=$full image_increment_bytes=$((full-base))"
limits=(--rm --network none --cpus 2 --memory 2g --pids-limit 256 --read-only --tmpfs /tmp:rw,nosuid,nodev,size=128m)
docker run "${limits[@]}" --entrypoint sh "$name:full" -ec '
  test "$(id -u)" != 0
  test -x /usr/local/bin/rk-pansearch
  test -s /usr/share/licenses/rk-pansearch/pansou/LICENSE
  test -s /usr/share/licenses/rk-pansearch/dependencies.tsv
  rk version
  ffmpeg -version >/dev/null
  ffprobe -version >/dev/null
'
RK_TEST_SETUP_IMAGE="$name:full" go test -mod=readonly -v -count=1 ./scripts -run '^TestContainerSetup$'
chmod 755 "$work/check"
mkdir -p "$work/config/downloads/staging" "$work/data"/{.rk-staging,download,media,seed}
docker run "${limits[@]}" -e GOMAXPROCS=2 -e RK_TEST_PUBLISH_BINDS=1 \
  --user "$(id -u):$(id -g)" -v "$work/check:/check:ro" -v "$work/data:/data" \
  -v "$work/data/seed:/data/download:ro" -v "$work/config:/config" \
  -v "$work/data/.rk-staging:/config/downloads/staging" \
  --entrypoint /check/media "$name:full" -test.timeout=120s -test.v \
  -test.run '^TestFFmpegBindPublication$'
docker run "${limits[@]}" -e GOMAXPROCS=2 -v "$work/check:/check:ro" \
  --entrypoint /check/media "$name:full" -test.timeout=120s -test.v \
  -test.run '^TestFFmpegDriveHandoff$'
docker run "${limits[@]}" -e GOMAXPROCS=2 -v "$work/check:/check:ro" \
  --entrypoint /check/follow "$name:full" -test.timeout=160s -test.v \
  -test.run '^TestFFmpegServeFavoriteFollow$'
docker run "${limits[@]}" -e GOMAXPROCS=2 -v "$work/check:/check:ro" \
  --entrypoint /check/playback "$name:full" -test.timeout=120s -test.v \
  -test.run '^Test(InstalledPanSearchCatalog|PlaybackDuringPanSearch)$' \
  -pan-installed /usr/local/bin/rk-pansearch -pan-fixture /check/rk-pansearch-fixture
