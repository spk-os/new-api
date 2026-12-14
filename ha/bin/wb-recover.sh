#!/bin/bash
# wb 渠道一键登录刷新（用户按告警在 Windows buddy-switch 登录对应账号后，只需跑这一条命令）
#
# 用法：
#   bash ha/bin/wb-recover.sh                # 恢复全部五个渠道（默认）
#   bash ha/bin/wb-recover.sh 44             # 只恢复指定渠道（渠道ID / wb_8873 / 8873 均可）
#   bash ha/bin/wb-recover.sh 44 35          # 恢复多个
#   bash ha/bin/wb-recover.sh --enable 44    # 恢复指定渠道，且渠道处于禁用态时先自动启用
#   bash ha/bin/wb-recover.sh --check        # 只诊断不写：refresh 活性 / 渠道状态 / buddy-switch 侧凭据
#
# 它做什么（每渠道）：
#   1) 调 wb-refresh.sh：渠道现有凭据先试 refresh（有效即短路）→ buddy-switch
#      accounts.json 按 uid 取凭据轮换（一级）→ WorkBuddy 客户端导出回落（二级）→
#      聊天端点验证（403 11140=账号风控封禁，轮换救不回）→ PUT 渠道 key + yaml 自动同步。
#   2) 渠道被禁用（status=2 手动停用 / 3 自动禁用）时默认跳过只报告——禁用往往是
#      有意的（如 9227 被风控封禁后手动停用、2026-12-14 wb 全渠道被临时停用）；
#      --enable 才先重新启用再刷新。
#   3) 汇总每渠道结果：✅ 正常 / 🔧 已恢复 / ❌ 需登录（写清在 buddy-switch 登录哪个账号）。
#
# 退出码：0 全部正常或已恢复；2 有渠道需人工在 Windows buddy-switch 登录
#   （或账号被风控封禁需申诉/换号）；1 其它失败（网络/网关/PUT）
# 凭据全程不回显：只输出长度与 md5 前 8 位。
# 用 sh/dash 调用时自动改回 bash：dash 不支持 set -o pipefail 与数组。
if [ -z "${BASH_VERSION:-}" ]; then exec bash "$0" "$@"; fi
set -uo pipefail

ROOT="/work/spk-os/soft/basic/new-api"
BIN_DIR="$ROOT/ha/bin"
LOG_DIR="$ROOT/ha/logs"
WBLOG="$LOG_DIR/wb-recover.log"
REFRESH="$BIN_DIR/wb-refresh.sh"
REFRESH_URL='https://www.workbuddy.cn/v2/plugin/auth/token/refresh'
BS_ACCOUNTS_WIN='C:/Users/Administrator/.buddy-switch/accounts.json'
SSH_OPTS=(-o ConnectTimeout=15 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 -o BatchMode=yes)

# 渠道 ID → provider 名 / 账号 uid / 脱敏账号名（告警文案用；与 wb-refresh.sh、
# wb-watchdog.sh 的映射保持同步，新增 wb 渠道三处都要加）
cid_provider() { case "$1" in 34) echo wb_3633;; 35) echo wb_7306;; 41) echo wb_6506;; 42) echo wb_9227;; 44) echo wb_8873;; esac; }
cid_uid()      { case "$1" in 34) echo 6e43df36-068c-4e2b-bf5c-b939ad17bbc5;; 35) echo 0d88ac13-caeb-45b8-8cf9-57cb2a4a0d6e;; 41) echo 669e856e-10e3-4c23-b242-5dab2558e1ec;; 42) echo ced4877c-64d0-45a9-bc4e-f8ddd479188a;; 44) echo c6bd7025-66a1-4847-9eca-e912213da3c6;; esac; }
cid_account()  { case "$1" in 34) echo "wechat（wb_3633）";; 35) echo "小韦（wb_7306）";; 41) echo "伊万小傻瓜（wb_6506）";; 42) echo "hid843****（wb_9227，2026-12-04 起被上游风控封禁，需申诉/换号）";; 44) echo "小肉宝（wb_8873）";; esac; }
md5() { printf '%s' "$1" | md5sum | cut -c1-8; }
log() { printf '[wb-recover] %s %s\n' "$(date '+%F %T')" "$*" >> "$WBLOG"; }

db_field() { docker exec spk-pg-prod psql -U spk -d new-api -t -A -c "SELECT $1 FROM channels WHERE id=$2;" 2>/dev/null | tr -d '\r\n'; }

# 渠道状态：1 启用 / 2 手动禁用 / 3 自动禁用
db_status() { db_field status "$1"; }

# 启用渠道（专用端点：PUT /api/channel/ body 含 status 会被拒）
enable_channel() {
  curl -sS -m 15 -o /dev/null -w '%{http_code}' -X POST "http://localhost:3500/api/channel/$1/status" \
    -H "Authorization: Bearer 99da79052d7de01cc6ef74b968568bdf" \
    -H "Content-Type: application/json" -d '{"status":1}' 2>/dev/null || echo 000
}

CHECK_ONLY=0
ENABLE_DISABLED=0
CIDS=()
for a in "$@"; do
  case "$a" in
    --check) CHECK_ONLY=1;;
    --enable) ENABLE_DISABLED=1;;
    -h|--help) sed -n '2,23p' "${BASH_SOURCE[0]}"; exit 0;;
    *)
      # 接受渠道 ID / wb_xxxx / 纯尾号
      c=""
      case "$a" in
        34|35|41|42|44) c="$a";;
        wb_3633) c=34;; wb_7306) c=35;; wb_6506) c=41;; wb_9227) c=42;; wb_8873) c=44;;
        3633) c=34;; 7306) c=35;; 6506) c=41;; 9227) c=42;; 8873) c=44;;
      esac
      if [[ -z "$c" ]]; then echo "无法识别参数 '$a'（支持渠道ID 34/35/41/42/44 或 wb_3633/7306/6506/9227/8873）" >&2; exit 64; fi
      CIDS+=("$c");;
  esac
done
((${#CIDS[@]} == 0)) && CIDS=(34 35 41 42 44)

# --check 模式：buddy-switch 侧凭据活性一次拉取（明文只落临时目录，用后即删）
BS_TMP=""
fetch_bs() {
  [[ -n "$BS_TMP" ]] && return 0
  BS_TMP=$(mktemp -d /tmp/wb-recover.XXXXXX)
  if ! scp "${SSH_OPTS[@]}" "winbox:$BS_ACCOUNTS_WIN" "$BS_TMP/bs.json" >/dev/null 2>&1; then
    rm -rf "$BS_TMP"; BS_TMP=""; return 1
  fi
  return 0
}
cleanup_bs() { [[ -n "$BS_TMP" ]] && rm -rf "$BS_TMP"; }
trap cleanup_bs EXIT

# buddy-switch 侧该账号 refresh token 探测：输出 OK / DEAD / MISSING / （空=库不可达）
bs_state() {
  local uid="$1" out
  out=$(BS_DIR="$BS_TMP" PYUID="$uid" python3 -I - <<'PYEOF' 2>/dev/null
import json, os, sys, urllib.request
accs = json.load(open(os.path.join(os.environ['BS_DIR'], 'bs.json')))
a = next((x for x in accs if x.get('uid') == os.environ['PYUID']), None)
if not a or not (a.get('refresh_token') or '').strip():
    print('MISSING'); sys.exit(0)
req = urllib.request.Request('https://www.workbuddy.cn/v2/plugin/auth/token/refresh', method='POST', data=b'',
    headers={'X-Refresh-Token': a['refresh_token'], 'User-Agent': 'CLI/2.63.2 CodeBuddy/2.63.2',
             'Origin': 'https://www.workbuddy.cn', 'Referer': 'https://www.workbuddy.cn/'})
try:
    r = urllib.request.urlopen(req, timeout=30)
    print('OK' if r.status == 200 else 'DEAD')
except Exception:
    print('DEAD')
PYEOF
  ) || true
  printf '%s' "$out"
}

# 渠道 DB 现有凭据 refresh 活性：OK / DEAD / NOKEY
db_state() {
  local cid="$1" key rt http
  key=$(db_field key "$cid")
  [[ -z "$key" ]] && { printf 'NOKEY'; return; }
  rt=$(printf '%s' "$key" | python3 -c "import json,sys; print(json.loads(sys.stdin.read()).get('refreshToken',''))" 2>/dev/null || true)
  [[ -z "$rt" ]] && { printf 'NOKEY'; return; }
  http=$(curl -sS --max-time 30 -o /dev/null -w '%{http_code}' -X POST "$REFRESH_URL" \
    -H "X-Refresh-Token: $rt" -H "User-Agent: CLI/2.63.2 CodeBuddy/2.63.2" \
    -H "Origin: https://www.workbuddy.cn" -H "Referer: https://www.workbuddy.cn/" 2>/dev/null || echo 000)
  [[ "$http" == 200 ]] && printf 'OK' || printf 'DEAD'
}

NEED_LOGIN=()
OTHER_FAIL=()
SKIP_LIST=()
OK_LIST=()
echo "=== wb 渠道一键恢复 $(date '+%F %T')$([[ $CHECK_ONLY == 1 ]] && echo '（--check 只诊断）') ==="

for cid in "${CIDS[@]}"; do
  provider=$(cid_provider "$cid"); acct=$(cid_account "$cid"); uid=$(cid_uid "$cid")
  printf '\n── %s（渠道 %s，账号 %s）\n' "$provider" "$cid" "$acct"

  if [[ $CHECK_ONLY == 1 ]]; then
    st=$(db_status "$cid")
    printf '   渠道状态: %s\n' "$([[ $st == 1 ]] && echo '启用中' || echo "禁用（status=$st）")"
    printf '   渠道现有凭据 refresh: %s\n' "$(db_state "$cid")"
    if fetch_bs; then
      printf '   buddy-switch 侧凭据: %s\n' "$(bs_state "$uid")"
    else
      printf '   buddy-switch 侧凭据: 无法拉取（winbox 不可达）\n'
    fi
    # 分类：渠道凭据 OK 即健康；DEAD 但 buddy OK = 重跑本脚本即可恢复；都 DEAD = 需登录
    ds=$(db_state "$cid"); bs=$(fetch_bs && bs_state "$uid" || echo UNREACH)
    if [[ "$ds" == "OK" ]]; then
      OK_LIST+=("$cid")
    elif [[ "$bs" == "OK" ]]; then
      printf '   → 渠道凭据已失效但 buddy-switch 有活凭据，跑「bash ha/bin/wb-recover.sh %s」即可恢复\n' "$cid"
      NEED_LOGIN+=("$cid")   # 只诊断不写，标记为待恢复
    else
      NEED_LOGIN+=("$cid")
    fi
    continue
  fi

  # 恢复模式：禁用渠道默认跳过（禁用往往是有意的：封禁渠道停用、临时停用），
  # --enable 才先启用再刷新（wb-refresh 写 key 前会拒 status=2/3）
  st=$(db_status "$cid")
  if [[ "$st" == "2" || "$st" == "3" ]]; then
    if [[ "$ENABLE_DISABLED" != 1 ]]; then
      printf '   ⚠ 渠道当前禁用（status=%s），默认跳过——确认要启用请用：bash ha/bin/wb-recover.sh --enable %s\n' "$st" "$cid"
      SKIP_LIST+=("$cid"); log "$provider 禁用中(status=$st) 默认跳过"; continue
    fi
    printf '   渠道当前禁用（status=%s），--enable 已指定，先重新启用…\n' "$st"
    ec=$(enable_channel "$cid")
    if [[ "$ec" != 200 ]]; then
      printf '   ⚠ 启用失败（HTTP=%s），跳过本渠道\n' "$ec"
      OTHER_FAIL+=("$cid"); log "$provider 启用失败 HTTP=$ec"; continue
    fi
    log "$provider 已重新启用（原 status=$st）"
  fi

  out=$(bash "$REFRESH" "$cid" 2>&1); rc=$?
  lastline=$(printf '%s\n' "$out" | grep -a 'wb-refresh' | tail -1 | tr -d '\000' | cut -c1-200)
  case "$rc" in
    0)
      printf '   🔧 %s\n' "$lastline"
      OK_LIST+=("$cid"); log "$provider 恢复成功: $lastline";;
    2)
      printf '   ❌ 需登录：%s\n' "$lastline"
      NEED_LOGIN+=("$cid"); log "$provider 需人工登录";;
    3)
      printf '   ❌ Windows 侧不可达：%s\n' "$lastline"
      NEED_LOGIN+=("$cid"); log "$provider winbox 不可达";;
    4)
      printf '   ⚠ 网络类失败（可重试）：%s\n' "$lastline"
      OTHER_FAIL+=("$cid"); log "$provider 网络失败";;
    6)
      printf '   ❌ 上游拒绝（账号风控封禁或鉴权失败，轮换救不回）：%s\n' "$lastline"
      NEED_LOGIN+=("$cid"); log "$provider 上游拒绝 rc=6";;
    *)
      printf '   ⚠ 其他失败（rc=%s）：%s\n' "$rc" "$lastline"
      OTHER_FAIL+=("$cid"); log "$provider 失败 rc=$rc";;
  esac
done

echo
echo "=== 汇总 ==="
((${#OK_LIST[@]}))    && echo "✅ 正常/已恢复: $(printf '%s ' "${OK_LIST[@]}" | sed 's/ $//')"
((${#SKIP_LIST[@]}))  && echo "⏭ 禁用跳过（默认不动禁用渠道，需要时加 --enable）: $(printf '%s ' "${SKIP_LIST[@]}" | sed 's/ $//')"
((${#OTHER_FAIL[@]})) && echo "⚠ 可重试（网络/网关）: $(printf '%s ' "${OTHER_FAIL[@]}" | sed 's/ $//') —— 稍后重跑 bash ha/bin/wb-recover.sh"
if ((${#NEED_LOGIN[@]})); then
  echo "❌ 必须在 Windows 上登录以下账号（buddy-switch 切到对应账号重新登录）："
  for c in "${NEED_LOGIN[@]}"; do echo "   - $(cid_account "$c")"; done
  echo "   登录完成后直接重跑：bash ha/bin/wb-recover.sh"
  exit 2
fi
((${#OTHER_FAIL[@]})) && exit 1
exit 0
