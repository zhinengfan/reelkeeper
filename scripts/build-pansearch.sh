#!/usr/bin/env bash
# Run the build tool on the host even when the child is cross-compiled.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
export GOWORK=off GOTOOLCHAIN=go1.25.11
target_os=${GOOS:-$(go env GOOS)}
target_arch=${GOARCH:-$(go env GOARCH)}
unset GOOS GOARCH
exec go -C "$root/tools/pansou" run -mod=readonly . -os "$target_os" -arch "$target_arch" "$@"
