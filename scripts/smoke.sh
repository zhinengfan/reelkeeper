#!/bin/bash
# ReelKeeper 部署后冒烟（只读）
#
# 用法:
#   bash scripts/smoke.sh [--base http://<rk-host>:7570] [--sample <spec>]... \
#                         [--fail-on-no-source] [--allow-foreign-segments]
#
#   <spec> 有两种，可重复混用：
#     tmdb:<id>:<movie|tv>:<season>:<ep>   新版 strm 的聚合入口（rk auto / backfill 写的）
#
# 只做 GET，不写任何东西：不碰媒体库、不碰 registry.db、不改配置，也不需要
# TMDB / 飞牛 / 下载器的凭据。目标是复核一个**已经起来的** rk 是否真的给出了
# 首片内容符合格式的样本，而不是「HTTP 200 就算过」。
#
# 为什么要看分片内容（本脚本存在的理由）：
#   生产实测过「清单 200、分片 200，但分片整条都是 JPEG 图片」的线路（站点把
#   整集切成 index0.jpeg…indexN.jpeg，上游还谎报 Content-Type: video/mp2t）。
#   播放器会黑屏/报错，而只看状态码会判成通过。所以第一个分片要按字节内容判定，
#   并且**按 RK 的实际支持范围**判定，不是按「像视频」判定。
#
# RK 的支持范围（代码依据，见 internal/play）：
#   - 分片是 MPEG-TS（AES-128 或明文），/seg.ts 统一回 Content-Type: video/mp2t；
#   - 清单里的 EXT-X-KEY 由代理剥离并解密；
#   - **EXT-X-MAP / fMP4 不在支持范围**：Rewrite 原样透传该标签、也不重写其 URI，
#     fMP4 分片（styp/moof）字节也不做封装校验。所以只要清单里出现 EXT-X-MAP，
#     这个样本一律按「超出范围」报（退出码 4）——即便碰巧首片是合法 TS，也不能
#     算通过。
#   - 分片地址契约：/hls 把每个分片改写成「本服务绝对同源 /seg.ts?…」（selfBase
#     取请求的 scheme/host，并尊重 X-Forwarded-Proto/Host）。所以脚本默认只读
#     与 --base 同源、路径以 /seg.ts 结尾的分片地址；别的地址一律不请求、直接判
#     不符合，避免「手册说只连 RK、实际去读了任意地址」。生产若确有例外（例如
#     --base 是内网名而反代把 X-Forwarded-Host 设成外网名），显式加
#     --allow-foreign-segments 并在记录里写明 —— 该开关**只**放宽「另一个
#     HTTP(S) origin」这一条；非绝对 URL、非 http(s)、没有合法 host、路径不是
#     /seg.ts 仍然一律拒绝且不请求。
#   - 所有请求都以 curl 的 `--proto '=http,https' -g -- <url>` 发出：只允许
#     HTTP(S) 协议、关闭 URL glob，并用 `--` 结束选项，避免清单里的地址被当作
#     curl 选项。
#   - RK 自己不处理 Range（始终 200 全量回包）；部署机前面若挂支持 Range 的反向
#     代理，分片可能回 206 —— 两者都是合法答案，脚本都接受。
#
# 参数校验（先校验、后请求）：--base 必须是 http(s)://host[:port][/path]（不带
# query/fragment/凭据），--sample 必须严格匹配上面两种形态（正整数、类型只有
# movie|tv、字段数不多不少）。任何一个不合法都直接退出 64，并且**不发任何请求**，
# 既不会把参数拼进查询串造成错位，也不会让上一次的响应被下一次复用。
#
# 判定与退出码:
#   0  健康检查通过，且每个样本的首片都是 MPEG-TS（内容符合格式），无 EXT-X-MAP
#   1  健康检查失败（服务不可达 / 不返回 ok）
#   2  清单可解析但首片内容不符合格式（图片 / 文本 / 伪 TS / 未知），
#      或分片地址违反同源 /seg.ts 契约
#   3  样本取不到可播源（通常 502 + 明确原因；加 --fail-on-no-source 时并入 2）
#   4  超出 RK 验证范围或证据不足（清单含 EXT-X-MAP、fMP4、分片太短），需人工确认
#   64 参数错误（base / sample / flag；此时不会发出任何请求）
#
# 能力边界（别把退出码 0 当播放验收）：
#   本脚本只回答「首片字节是否符合 MPEG-TS 封装」。它不解码、不判音画同步、
#   不判时长与集号是否正确，也不替媒体服务器与电视端签字。电视端验收仍然要人
#   在播放器上做。
#
# 副作用：脚本只发 GET，但被调的 rk 会照常记录诊断事件（例如 502 对应
# play.failed）。这是服务的正常工作方式，不是脚本写库。

set -u

BASE="${RK_SMOKE_BASE:-http://127.0.0.1:7570}"
FAIL_ON_NO_SOURCE=0
ALLOW_FOREIGN=0
SAMPLES=()
PARAM_ERRORS=()

usage() {
  # Everything from line 2 up to (but excluding) the first non-comment line.
  sed -n '2,/^set -u/{/^set -u/d;p;}' "$0" | sed 's/^# \{0,1\}//'
}

param_error() { PARAM_ERRORS+=("$1"); }

# show_value <raw> — safe to print in an error: escapes control characters so a
# multi-line argument cannot forge extra output lines.
show_value() { printf '%q' "$1"; }

# redact_url <raw> — strip any userinfo before a value is echoed, so a rejected
# base like http://user:pw@host never prints the credential.
redact_url() {
  local u="$1" scheme rest
  case "$u" in
    *://*) scheme="${u%%://*}"; rest="${u#*://}" ;;
    *) printf '%s' "$u"; return ;;
  esac
  case "$rest" in
    *@*) printf '%s://<redacted>@%s' "$scheme" "${rest##*@}" ;;
    *) printf '%s' "$u" ;;
  esac
}

while [ $# -gt 0 ]; do
  case "$1" in
    --base)
      if [ $# -lt 2 ]; then param_error "--base 缺少取值"; shift; else BASE="$2"; shift 2; fi
      ;;
    --sample)
      if [ $# -lt 2 ]; then param_error "--sample 缺少取值"; shift; else SAMPLES+=("$2"); shift 2; fi
      ;;
    --fail-on-no-source) FAIL_ON_NO_SOURCE=1; shift ;;
    --allow-foreign-segments) ALLOW_FOREIGN=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) param_error "未知参数: $1"; shift ;;
  esac
done

for tool in curl od head tr grep wc mktemp awk sed; do
  command -v "$tool" >/dev/null 2>&1 || { echo "缺少依赖: $tool" >&2; exit 64; }
done

valid_host_port() {
  local pattern='^([A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?|\[[0-9A-Fa-f:]+\])(:([0-9]{1,5}))?$'
  [[ "$1" =~ $pattern ]] && [ "${BASH_REMATCH[4]:-0}" -le 65535 ]
}

# validate_base <value> — http(s)://host[:port][/path], with no query, fragment,
# credentials or whitespace. RK is addressed the way a player addresses it, so a
# base carrying a query would silently produce /hls?...&...
validate_base() {
  local b="$1" shown rest
  shown="$(redact_url "$b")"
  case "$b" in
    "") echo "base 不能为空" >&2; return 1 ;;
    *[[:space:]]*) echo "base 不能含空白（含换行/制表符）" >&2; return 1 ;;
  esac
  case "$b" in
    *"@"*) echo "base 不能带凭据（不回显原值）" >&2; return 1 ;;
  esac
  case "$b" in
    *\?*|*\#*) echo "base 不能带 query/fragment: $shown" >&2; return 1 ;;
  esac
  rest="${b#*://}"
  if ! [[ "$b" == http://* || "$b" == https://* ]] || ! valid_host_port "${rest%%/*}"; then
    echo "base 必须是 http(s)://host[:port][/path]: $shown" >&2
    return 1
  fi
  return 0
}

# positive_int <value> — digits only, no sign, not all zeros (TMDB id / vod / ep).
positive_int() {
  case "$1" in
    ""|*[!0-9]*) return 1 ;;
  esac
  [ "${#1}" -le 18 ] || return 1
  [ "$1" != "0" ] || return 1
  # reject leading-zero spellings so the query string stays canonical
  case "$1" in
    0*) return 1 ;;
  esac
  return 0
}

# validate_sample <spec> — exact, field-count-exact grammar. No field can carry
# a separator or an ampersand, so nothing can be injected into the query.
validate_sample() {
  local spec="$1" kind rest colons id a b c d shown
  shown="$(show_value "$spec")"
  case "$spec" in
    "") echo "样本不能为空" >&2; return 1 ;;
    # whitespace covers newlines/tabs: one --sample is one sample, never several.
    *[[:space:]]*) echo "样本不能含空白/换行（一次 --sample 只给一个样本）: $shown" >&2; return 1 ;;
  esac
  kind="${spec%%:*}"
  rest="${spec#*:}"
  case "$kind" in
    tmdb)
      # tmdb:<id>:<movie|tv>:<season>:<ep> — the remainder must hold exactly 3
      # colons, so a trailing colon ("tmdb:1:tv:1:1:") cannot slip through `read`.
      colons="${rest//[^:]/}"
      if [ "${#colons}" -ne 3 ]; then
        echo "样本字段数不对（应为 tmdb:<id>:<movie|tv>:<season>:<ep>）: $shown" >&2
        return 1
      fi
      IFS=':' read -r id a b c d <<<"$rest"
      if [ -n "${d:-}" ]; then
        echo "样本字段数不对（多了字段）: $shown" >&2
        return 1
      fi
      positive_int "${id:-}" || { echo "tmdb id 必须是正整数: $shown" >&2; return 1; }
      case "${a:-}" in
        movie|tv) : ;;
        *) echo "类型只能是 movie 或 tv: $shown" >&2; return 1 ;;
      esac
      positive_int "${b:-}" || { echo "season 必须是正整数: $shown" >&2; return 1; }
      positive_int "${c:-}" || { echo "ep 必须是正整数: $shown" >&2; return 1; }
      if [ "$a" = "movie" ] && { [ "$b" != "1" ] || [ "$c" != "1" ]; }; then
        echo "movie 的 season 和 ep 均须为 1: $shown" >&2
        return 1
      fi
      ;;
    *)
      echo "样本必须以 tmdb: 开头: $shown" >&2
      return 1
      ;;
  esac
  return 0
}

# ------------------------------------------------- 0. 参数校验（先校验后请求）
if ! base_err="$(validate_base "$BASE" 2>&1)"; then
  PARAM_ERRORS+=("$base_err")
fi
if [ "${#SAMPLES[@]}" -gt 0 ]; then
  for spec in "${SAMPLES[@]}"; do
    # An empty --sample is a mistake, not "no samples": reject it explicitly.
    [ -n "$spec" ] || { param_error "--sample 取值为空（要省略就整条不写）"; continue; }
    if ! spec_err="$(validate_sample "$spec" 2>&1)"; then
      PARAM_ERRORS+=("$spec_err")
    fi
  done
fi
if [ "${#PARAM_ERRORS[@]}" -gt 0 ]; then
  echo "参数错误（未发出任何请求）：" >&2
  for e in "${PARAM_ERRORS[@]}"; do echo "  - $e" >&2; done
  exit 64
fi

BASE="${BASE%/}"
TMP="$(mktemp -d)" || exit 1
trap 'rm -rf "$TMP"' EXIT

PASS=0
BAD=0
OUT_OF_SCOPE=0
NOSOURCE=0
HEALTH_OK=0

say() { printf '%s\n' "$*"; }

transfer_failure() {
  case "$1" in
    ""|000) printf '无响应（curl %s）' "$2" ;;
    *) printf 'HTTP %s，传输失败（curl %s）' "$1" "$2" ;;
  esac
}

# byte_at <file> <offset> — one lowercase hex byte, empty when out of range.
byte_at() {
  od -An -tx1 -j"$2" -N1 "$1" 2>/dev/null | tr -d ' \n'
}

# printable_ratio <file> — share of the first 188 bytes in the ASCII printable
# range. A whole TS packet being printable is not a thing; a text body repeated
# as "G" (0x47) would otherwise satisfy the sync-byte cadence by accident.
printable_ratio() {
  od -An -tu1 -N188 "$1" 2>/dev/null | tr -s ' ' '\n' \
    | awk 'NF{b++; if($1>=32 && $1<=126) p++} END{if(b==0) print "0.00"; else printf "%.2f", p/b}'
}

# ts_cadence <file> — check the real MPEG-TS invariant over everything we read:
# a 0x47 sync byte at every 188-byte packet boundary (188-byte framing; the
# 192/204-byte M2TS/FEC variants are out of scope and would fail here).
# Echo: "ok <packets>" | "mismatch <bad_count> <first_bad_offset>" | "short <packets>".
ts_cadence() {
  od -An -tu1 -v -N262144 "$1" 2>/dev/null | awk '
    { for (i = 1; i <= NF; i++) {
        v = $i
        if (n % 188 == 0) { sync++; if (v != 71) { bad++; if (bad == 1) firstbad = n } }
        n++
      } }
    END {
      if (bad > 0) printf "mismatch %d %d\n", bad, firstbad
      else printf "ok %d\n", sync
    }'
}

# classify_segment <file> — verdict on the first bytes, aligned with RK's
# actual support range (MPEG-TS), not with "looks like video".
#
# MPEG-TS is validated by its real invariant: a 0x47 sync byte **at every**
# 188-byte boundary of the bytes we read. A single leading 0x47 is not enough —
# "G" (0x47) is an ASCII letter and random bytes start with it often enough to
# matter. Fewer than three packet boundaries is reported as inconclusive
# rather than passed.
classify_segment() {
  local f="$1" checks hex4
  [ -s "$f" ] || { echo "empty"; return; }

  if awk -v r="$(printable_ratio "$f")" 'BEGIN{exit !(r+0 >= 0.95)}'; then
    echo "text"
    return
  fi

  if [ "$(byte_at "$f" 0)" = "47" ]; then
    local cadence verdict a b
    cadence="$(ts_cadence "$f")"
    verdict="${cadence%% *}"
    case "$verdict" in
      mismatch)
        a="${cadence#mismatch }"; b="${a#* }"
        echo "ts-sync-mismatch ${b}"
        ;;
      ok)
        checks="${cadence#ok }"
        if [ "$checks" -ge 3 ]; then
          echo "ts"
        else
          echo "ts-partial"
        fi
        ;;
      *)
        echo "ts-partial"
        ;;
    esac
    return
  fi

  hex4="$(od -An -tx1 -N4 "$f" 2>/dev/null | tr -d ' \n' | cut -c1-4)"
  case "$hex4" in
    ffd8) echo "jpeg"; return ;;
    8950) echo "png"; return ;;
    3c21|3c68|3c3f|3c64) echo "html"; return ;;
    7b22) echo "json"; return ;;
  esac

  # ISO-BMFF (fMP4): first box type at offset 4. styp/moof carry media segments,
  # ftyp/moov an init segment; RK does not verify or serve these as TS.
  local box
  box="$(od -An -c -j4 -N4 "$f" 2>/dev/null | tr -d ' \n')"
  case "$box" in
    styp|moof|moov|ftyp|sidx|emsg|mdat|free) echo "fmp4"; return ;;
  esac

  echo "unknown"
}

# build_sample <spec> — request URL plus a human label. Callers validated the
# spec first, so this only assembles.
build_sample() {
  local spec="$1" kind rest
  kind="${spec%%:*}"
  rest="${spec#*:}"
  case "$kind" in
    tmdb)
      local id mtype season ep
      IFS=':' read -r id mtype season ep <<<"$rest"
      SAMPLE_URL="$BASE/hls?tmdb=$id&type=$mtype&season=$season&ep=$ep"
      SAMPLE_LABEL="tmdb=$id $mtype s${season}e${ep}"
      ;;
  esac
}

# segment_contract <seg_url> — is this the absolute same-origin /seg.ts address
# that /hls is supposed to emit? Echoes "ok" or a reason.
segment_contract() {
  local u="$1" proto rest host path bproto brest bhost
  case "$u" in
    /*) echo "relative 分片地址是相对路径"; return ;;
    *://*) : ;;
    *) echo "not-absolute 分片地址不是绝对 URL"; return ;;
  esac
  proto="${u%%://*}"
  case "$proto" in
    http|https) : ;;
    *) echo "scheme 分片地址只接受 http(s)，得到 ${proto}"; return ;;
  esac
  rest="${u#*://}"
  host="${rest%%/*}"
  [ -n "$host" ] || { echo "bad-host 分片地址没有 host"; return; }
  valid_host_port "$host" || { echo "bad-host 分片地址 host 不合法（不回显原值）"; return; }
  case "$rest" in
    */*) path="/${rest#*/}" ;;
    *) path="/" ;;
  esac
  path="${path%%\?*}"
  case "$path" in
    */seg.ts) : ;;
    *) echo "path 分片路径不是 /seg.ts：${path}"; return ;;
  esac

  bproto="${BASE%%://*}"
  brest="${BASE#*://}"
  bhost="${brest%%/*}"
  if [ "$proto" != "$bproto" ] || [ "$(printf '%s' "$host" | tr 'A-Z' 'a-z')" != "$(printf '%s' "$bhost" | tr 'A-Z' 'a-z')" ]; then
    echo "origin 分片 origin ${proto}://${host} 与 base 不同"
    return
  fi
  echo "ok"
}

# ---------------------------------------------------------------- 1. 健康检查
say "════════ 1. 健康检查 ════════"
say "  base=$BASE"
: >"$TMP/health"
hcode="$(curl -sS -g --proto '=http,https' --max-time 10 -o "$TMP/health" -w '%{http_code}' -- "$BASE/health" 2>"$TMP/health.err")"
health_rc=$?
hbody="$(tr -d '\r\n' < "$TMP/health" 2>/dev/null | head -c 64)"
if [ "$health_rc" -ne 0 ]; then
  say "  ❌ /health → $(transfer_failure "$hcode" "$health_rc")"
  sed 's/^/     /' "$TMP/health.err" | head -3
elif [ "$hcode" = "200" ] && [ "$hbody" = "ok" ]; then
  say "  ✅ /health → 200 ok"
  HEALTH_OK=1
else
  say "  ❌ /health → ${hcode:-<无响应>} body=${hbody:-<空>}"
fi

# ------------------------------------------------------------------ 2. 样本
say
say "════════ 2. 播放样本 ════════"
if [ "${#SAMPLES[@]}" -eq 0 ]; then
  say "  （未指定样本；用 --sample tmdb:<id>:<type>:<season>:<ep>）"
fi

idx=0
for spec in ${SAMPLES[@]+"${SAMPLES[@]}"}; do
  idx=$((idx + 1))
  build_sample "$spec"
  label="[$SAMPLE_LABEL]"

  # Every request gets its own files: a failed or partial fetch must never be
  # answered with the previous sample's playlist or segment bytes.
  : >"$TMP/playlist"
  : >"$TMP/hdr"
  : >"$TMP/seg"
  : >"$TMP/curl.err"
  : >"$TMP/seg.err"

  code="$(curl -sS -g --proto '=http,https' --max-time 40 -o "$TMP/playlist" -w '%{http_code}' -- "$SAMPLE_URL" 2>"$TMP/curl.err")"
  playlist_rc=$?
  if [ "$playlist_rc" -ne 0 ]; then
    say "  ❌ #$idx $label → $(transfer_failure "$code" "$playlist_rc")"
    sed 's/^/     /' "$TMP/curl.err" | head -2
    BAD=$((BAD + 1))
    continue
  fi

  if [ "$code" != "200" ]; then
    reason="$(tr -d '\r' < "$TMP/playlist" 2>/dev/null | head -1 | cut -c1-140)"
    case "$code" in
      502) say "  ⚠️  #$idx $label → 502 无可播源：${reason:-<空>}"; NOSOURCE=$((NOSOURCE + 1)) ;;
      *) say "  ❌ #$idx $label → HTTP $code：${reason:-<空>}"; BAD=$((BAD + 1)) ;;
    esac
    continue
  fi

  firstline="$(head -1 "$TMP/playlist" | tr -d '\r')"
  if [ "$firstline" != "#EXTM3U" ]; then
    say "  ❌ #$idx $label → 200 但 body 不是 m3u8（首行: ${firstline:0:40}）"
    BAD=$((BAD + 1))
    continue
  fi
  segs="$(grep -c '^#EXTINF' "$TMP/playlist" 2>/dev/null || true)"
  if grep -q '^#EXT-X-MAP:' "$TMP/playlist"; then
    say "  ⚠️  #$idx $label → 清单 $segs 片且含 EXT-X-MAP"
    say "     超出 RK 的验证范围（fmp4 初始化段未改写），未请求首片"
    OUT_OF_SCOPE=$((OUT_OF_SCOPE + 1))
    continue
  fi
  seg_url="$(grep -v '^#' "$TMP/playlist" | tr -d '\r' | grep -m1 . || true)"
  if [ -z "$seg_url" ]; then
    say "  ❌ #$idx $label → 清单里没有分片"
    BAD=$((BAD + 1))
    continue
  fi

  contract="$(segment_contract "$seg_url")"
  ckind="${contract%% *}"
  cdetail=""
  [ "$ckind" = "$contract" ] || cdetail="${contract#* }"
  case "$ckind" in
    ok) : ;;
    origin)
      if [ "$ALLOW_FOREIGN" -eq 0 ]; then
        say "  ❌ #$idx $label → 分片地址不符合 RK 的同源 /seg.ts 契约（${cdetail}）"
        say "     未请求该地址；若生产确有例外，显式加 --allow-foreign-segments 并在记录里写明"
        BAD=$((BAD + 1))
        continue
      fi
      say "  ⚠️  #$idx $label → 分片地址非同源（${cdetail}），按 --allow-foreign-segments 继续"
      ;;
    *)
      # --allow-foreign-segments 只放宽「另一个 HTTP(S) origin」这一条；非绝对、
      # 非 http(s)、没有合法 host、路径不是 /seg.ts 一律照旧拒绝且不请求。
      say "  ❌ #$idx $label → 分片地址不符合 RK 的 /seg.ts 契约（${ckind}: ${cdetail}）"
      say "     未请求该地址；--allow-foreign-segments 只放宽 origin，不放宽这一项"
      BAD=$((BAD + 1))
      continue
      ;;
  esac

  # 只读分片前 256KiB：有的 CDN 忽略 Range，所以按流截断（head 关管道让 curl 报 23，属正常）。
  # 不用 --max-filesize：curl 看到 Content-Length 超限会直接中止，body 一个字节都不留。
  curl -sS -g --proto '=http,https' --max-time 30 -H 'Range: bytes=0-131071' -D "$TMP/hdr" -- "$seg_url" 2>"$TMP/seg.err" \
    | head -c 262144 >"$TMP/seg"
  curlrc=${PIPESTATUS[0]}
  # 200（RK 自己，忽略 Range）和 206（前面挂了 Range-aware 代理）都是合法答案。
  scode="$(tr -d '\r' <"$TMP/hdr" 2>/dev/null | grep -E '^HTTP/' | tail -1 | awk '{print $2}')"
  if [ "$curlrc" != "0" ] && [ "$curlrc" != "23" ]; then
    say "  ❌ #$idx $label → 清单 $segs 片，但首片 $(transfer_failure "$scode" "$curlrc")"
    BAD=$((BAD + 1))
    continue
  fi
  ssize="$(wc -c < "$TMP/seg" | tr -d '[:space:]')"
  case "$scode" in
    200|206) : ;;
    *)
      say "  ❌ #$idx $label → 清单 $segs 片，但首片 HTTP ${scode:-<无响应>}"
      BAD=$((BAD + 1))
      continue
      ;;
  esac

  verdict="$(classify_segment "$TMP/seg")"
  vkind="${verdict%% *}"
  case "$vkind" in
    ts)
      say "  ✅ #$idx $label → 清单 $segs 片，首片 MPEG-TS（$scode, ${ssize}B）"
      PASS=$((PASS + 1))
      ;;
    fmp4|ts-partial)
      say "  ⚠️  #$idx $label → 清单 $segs 片，首片 ${verdict}（$scode, ${ssize}B）"
      say "     超出 RK 的验证范围（RK 只验/只发 MPEG-TS；EXT-X-MAP 不重写），需人工确认"
      OUT_OF_SCOPE=$((OUT_OF_SCOPE + 1))
      ;;
    ts-sync-mismatch*)
      say "  ❌ #$idx $label → 清单 $segs 片，首片以 0x47 开头但 188 字节包边界不成立（首个异常偏移 ${verdict#ts-sync-mismatch }，$scode, ${ssize}B）"
      BAD=$((BAD + 1))
      ;;
    text)
      say "  ❌ #$idx $label → 清单 $segs 片，首片是文本（不是 MPEG-TS 包）（$scode, ${ssize}B）"
      BAD=$((BAD + 1))
      ;;
    *)
      say "  ❌ #$idx $label → 清单 $segs 片，首片不是 MPEG-TS：${verdict}（$scode, ${ssize}B）"
      BAD=$((BAD + 1))
      ;;
  esac
done

# ---------------------------------------------------------------- 3. 结论
say
say "════════════════════════════"
say "  格式符合 $PASS / 不符合 $BAD / 超范围或证据不足 $OUT_OF_SCOPE / 无可播源 $NOSOURCE"

rc=0
if [ "$HEALTH_OK" -eq 0 ]; then
  say "  结论: 服务不可用"; rc=1
elif [ "$BAD" -gt 0 ]; then
  say "  结论: 有样本首片内容不符合格式或地址违约 —— 不能当作可播"; rc=2
elif [ "$NOSOURCE" -gt 0 ] && [ "$FAIL_ON_NO_SOURCE" -eq 1 ]; then
  say "  结论: 有样本取不到可播源（--fail-on-no-source）"; rc=2
elif [ "$OUT_OF_SCOPE" -gt 0 ]; then
  say "  结论: 通过项之外还有超出 RK 验证范围的样本（EXT-X-MAP / fMP4 / 证据不足），需人工确认"; rc=4
elif [ "$NOSOURCE" -gt 0 ]; then
  say "  结论: 服务可用；有样本取不到可播源（见上面 502 明细）"; rc=3
elif [ "$PASS" -gt 0 ]; then
  say "  结论: 通过（仅表示首片字节符合 MPEG-TS 封装）"
else
  say "  结论: 未提供样本，只验证了健康检查"
fi
say "  边界: 不解码、不验音画/时长/集号，也不等于媒体服务器与电视端可播"
say "════════════════════════════"
exit "$rc"
