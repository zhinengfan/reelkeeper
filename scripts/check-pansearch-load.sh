#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
bash scripts/build-pansearch.sh -fixture "$tmp/child" "$@"
flags=(-trimpath)
case "$(go env GOOS)/$(go env GOVERSION)" in
  darwin/go1.22*) flags+=(-ldflags=-linkmode=external) ;;
esac
GOMAXPROCS=2 go test -mod=readonly -tags panload -timeout=120s -count=1 -v "${flags[@]}" \
  -run '^TestPlaybackDuringPanSearch$' ./internal/source/pan \
  -args -pan-fixture "$tmp/child/rk-pansearch-fixture"
