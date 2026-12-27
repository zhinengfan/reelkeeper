#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
bash scripts/build-pansearch.sh -fixture "$tmp/child" "$@"
GOMAXPROCS=2 go test -mod=readonly -tags panload -timeout=120s -count=1 -v -trimpath \
  -run '^TestPlaybackDuringPanSearch$' ./internal/source/pan \
  -args -pan-fixture "$tmp/child/rk-pansearch-fixture"
