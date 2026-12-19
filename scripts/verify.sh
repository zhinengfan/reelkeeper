#!/bin/bash
# Also contacts Douban, Bangumi and (when MIKAN_BASE is set) Classic RSS.
set -u
cd "$(dirname "$0")/.." || exit 1
export PATH="$HOME/.local/go/bin:$PATH"
unset FNTV_BASE FLYNIU_BASE
TMP=$(mktemp -d) || exit 1
trap 'rm -rf "$TMP"' EXIT

bash scripts/check.sh || exit 1

PASS=0; FAIL=0
ok()  { echo "  ✅ $1"; PASS=$((PASS+1)); }
bad() { echo "  ❌ $1"; FAIL=$((FAIL+1)); }

echo "════════ 真实数据源（会联网）════════"
check_source() {
  local name="$1" source="$2" out count
  shift 2
  if out=$(go run -mod=readonly ./cmd/rk discover pull --source "$source" "$@" --limit 3 --config "$TMP" --json) &&
     count=$(python3 -c 'import json, sys; print(json.load(sys.stdin)["pulled"])' <<<"$out"); then
    ok "$name 拉到 $count 条"
  else
    bad "$name 失败"
  fi
}
check_source 豆瓣 douban --tag 热门
check_source Bangumi bangumi
if [[ -n "${MIKAN_BASE:-}" ]]; then
  check_source Mikan mikan
fi

echo
echo "════════ 状态总览 ════════"
if status_json=$(go run -mod=readonly ./cmd/rk status --config "$TMP" --json) && python3 -c "
import sys,json
d=json.load(sys.stdin)
print(f\"  已入库作品: {d['titles']['total']} 条\")
for s,n in d['titles']['by_state'].items():
    if n: print(f'    {s}: {n}')
" <<<"$status_json"; then
  ok "status 输出正常"
else
  bad "status 输出异常"
fi

echo
echo "════════════════════════════"
echo "  通过 $PASS / 失败 $FAIL"
echo "════════════════════════════"
if [ "$FAIL" -gt 0 ]; then
  echo "结论: 有问题，见上面 ❌"
  exit 1
fi
echo "结论: 代码层面可用"
