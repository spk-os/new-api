#!/bin/bash
# wb 渠道（type 61, www.workbuddy.cn）凭据恢复：优先 buddy-switch 账号库，回落 WorkBuddy 客户端
#
# 用法：
#   bash ha/bin/wb-refresh.sh <34|35|41|42|44|wb_3633|wb_7306|wb_6506|wb_9227|wb_8873> [--verify-gateway]
#
# 背景（2026-12-02 第三次集体复发）：
#   WorkBuddy 客户端升级/重登会吊销网关存的整族 token（12153 invalid_grant）。
#   Windows 侧 buddy-switch（qoder-trae-workbuddy-switch）维护着 4 个账号的
#   明文凭据库 C:/Users/Administrator/.buddy-switch/accounts.json（access_token /
#   refresh_token 明文，自家保活任务每天刷新、refreshExpiresAt 约 30 天），且
#   buddy-switch 的 refresh 与网关互不干扰（上游 refresh 非严格轮换，旧 token 有宽限，
#   2026-12-02 实测：buddy-switch 旧 refresh 在网关轮换后仍可用）。
#
# 取凭据两级优先（用户 2026-12-02 要求：buddy 有可用的优先用 buddy，没有再从
# workbuddy 客户端取）：
#   1) buddy-switch accounts.json：按渠道 uid 匹配账号 → 用其 refresh_token 打
#      /v2/plugin/auth/token/refresh 换新（HTTP 200 才算可用；401 12153 = 该账号
#      在 buddy 侧也死了，试下一级）。全程经 ssh winbox，凭据不回显。
#   2) WorkBuddy 客户端：仅当客户端当前登录账号与渠道 uid 一致时可用——
#      wb-export-credential.mjs 用 versions/<ver>/WorkBuddy-app.exe（5.12.2 起
#      WorkBuddy.exe 是 launcher stub，-e 不执行）解 workbuddy-desktop.info。
#      uid 不匹配或导出失败 → 报「需人工在 Windows 客户端切换登录」。
#
# 验证通过才写渠道 key（PUT /api/channel/ 只传 id+key）+ 网关 yaml（防正向同步
# 覆盖），写后回读复核。退出码：
#   0 已恢复 1 PUT/yaml 失败 2 凭据不可用需人工 3 Windows 侧不可达
#   4 网络类失败(可重试) 5 写后被覆盖 6 上游验证失败 64 参数错误
# 凭据全程不回显：只输出长度与 md5 前 8 位。
set -uo pipefail

ROOT="/work/spk-os/soft/basic/new-api"
ADMIN="Authorization: Bearer 99da79052d7de01cc6ef74b968568bdf"
API="http://localhost:3500/api/channel/"
CFG_API="http://localhost:3500/api/admin/gateway/config"
BS_ACCOUNTS_WIN='C:/Users/Administrator/.buddy-switch/accounts.json'
WB_INFO_WIN='C:/Users/Administrator/AppData/Local/CodeBuddyExtension/Data/Public/auth/workbuddy-desktop.info'
WB_VER_DIR_WIN='D:/Program Files/WorkBuddy/versions'
WIN_SCRIPT_DIR='E:/root/share/tmp/wb-export'   # 共享盘，Linux 侧 /root/share/tmp/wb-export
REFRESH_URL='https://www.workbuddy.cn/v2/plugin/auth/token/refresh'
LOG_DIR="$ROOT/ha/logs"
WBLOG="$LOG_DIR/wb-refresh.log"
UPSTREAM_MAX_TIME=60

INPUT=${1:-}
VERIFY_GATEWAY=0
[[ "${2:-}" == "--verify-gateway" ]] && VERIFY_GATEWAY=1
[[ -z "$INPUT" ]] && { echo "用法：bash ha/bin/wb-refresh.sh <34|35|41|42|44|wb_3633|wb_7306|wb_6506|wb_9227|wb_8873> [--verify-gateway]" >&2; exit 64; }

case "$INPUT" in
  34|wb_3633) CHANNEL_ID=34; PROVIDER=wb_3633; UID_WB='6e43df36-068c-4e2b-bf5c-b939ad17bbc5';;
  35|wb_7306) CHANNEL_ID=35; PROVIDER=wb_7306; UID_WB='0d88ac13-caeb-45b8-8cf9-57cb2a4a0d6e';;
  41|wb_6506) CHANNEL_ID=41; PROVIDER=wb_6506; UID_WB='669e856e-10e3-4c23-b242-5dab2558e1ec';;
  42|wb_9227) CHANNEL_ID=42; PROVIDER=wb_9227; UID_WB='ced4877c-64d0-45a9-bc4e-f8ddd479188a';;
  44|wb_8873) CHANNEL_ID=44; PROVIDER=wb_8873; UID_WB='c6bd7025-66a1-4847-9eca-e912213da3c6';;
  *) echo "[wb-refresh] 无法识别渠道 '$INPUT'（支持 34/35/41/42/44 或 wb_3633/7306/6506/9227/8873）" >&2; exit 64;;
esac

TMP=$(mktemp -d /tmp/wb-refresh.XXXXXX)
trap 'rm -rf "$TMP"' EXIT
SSH_OPTS=(-o ConnectTimeout=15 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 -o BatchMode=yes)
md5() { printf '%s' "$1" | md5sum | cut -c1-8; }
NOW_STAMP() { date '+%F %T'; }
log()  { printf '[wb-refresh] %s\n' "$*" >> "$WBLOG"; }
finish() {
  local code="$1" msg="$2"
  printf '[wb-refresh] %s 渠道 %s (id=%s): %s\n' "$(NOW_STAMP)" "$PROVIDER" "$CHANNEL_ID" "$msg" | tee -a "$WBLOG" >&2
  exit "$code"
}
log "开始：$PROVIDER (id=$CHANNEL_ID) verify=$VERIFY_GATEWAY"

# ---- 0) 先取渠道 DB 当前凭据，直接试 refresh：渠道 key 本身还有效就不用动 ----
DB_KEY=$(docker exec spk-pg-prod psql -U spk -d new-api -t -A -c \
  "SELECT key FROM channels WHERE id=$CHANNEL_ID;" 2>/dev/null | tr -d '\r\n')
DB_RT=$(python3 -c "import json,sys; print(json.loads(sys.argv[1]).get('refreshToken',''))" "$DB_KEY" 2>/dev/null || true)
if [[ -n "$DB_RT" ]]; then
  HTTP=$(curl -sS --max-time "$UPSTREAM_MAX_TIME" -o "$TMP/db-probe.json" -w '%{http_code}' -X POST "$REFRESH_URL" \
    -H "X-Refresh-Token: $DB_RT" -H "User-Agent: CLI/2.63.2 CodeBuddy/2.63.2" \
    -H "Origin: https://www.workbuddy.cn" -H "Referer: https://www.workbuddy.cn/" || true)
  if [[ "$HTTP" == 200 ]]; then
    finish 0 "渠道现有凭据仍有效（refresh 200），无需恢复"
  fi
  log "渠道现有凭据 refresh HTTP=$HTTP，进入恢复流程"
fi

# ---- 1) buddy-switch 账号库取凭据 ----
# 拉取 accounts.json（含明文凭据，只落 $TMP，不回显）
if ! scp "${SSH_OPTS[@]}" "winbox:$BS_ACCOUNTS_WIN" "$TMP/bs-accounts.json" >/dev/null 2>&1; then
  log "buddy-switch accounts.json 不可达（scp 失败），回落 WorkBuddy 客户端"
else
  # 从 accounts.json 按 uid 取该账号的 refresh_token（输出重定向，不回显）
  BS_RT=$(python3 -c "
import json, sys
accs = json.load(open(sys.argv[1]))
a = next((x for x in accs if x.get('uid') == sys.argv[2]), None)
if a and isinstance(a.get('refresh_token'), str):
    sys.stdout.write(a['refresh_token'])
" "$TMP/bs-accounts.json" "$UID_WB" 2>/dev/null || true)
  if [[ -n "$BS_RT" ]]; then
    HTTP=$(curl -sS --max-time "$UPSTREAM_MAX_TIME" -o "$TMP/bs-rot.json" -w '%{http_code}' -X POST "$REFRESH_URL" \
      -H "X-Refresh-Token: $BS_RT" -H "User-Agent: CLI/2.63.2 CodeBuddy/2.63.2" \
      -H "Origin: https://www.workbuddy.cn" -H "Referer: https://www.workbuddy.cn/" || true)
    if [[ "$HTTP" == 200 ]]; then
      NEW_KEY=$(python3 -c "
import json, sys
d = json.load(open(sys.argv[1]))['data']
json.dump({'accessToken': d['accessToken'], 'refreshToken': d['refreshToken'],
           'uid': sys.argv[2], 'enterpriseId': '', 'domain': 'www.workbuddy.cn'},
          open(sys.argv[3], 'w'), separators=(',', ':'))
" "$TMP/bs-rot.json" "$UID_WB" "$TMP/newkey.json" 2>/dev/null || true)
      log "buddy-switch 凭据可用（refresh 200，来源=$PROVIDER）"
    else
      log "buddy-switch 凭据 refresh HTTP=$HTTP（该账号在 buddy 侧也已失效），回落 WorkBuddy 客户端"
    fi
  else
    log "buddy-switch 账号库中无 uid=$UID_WB 的明文条目，回落 WorkBuddy 客户端"
  fi
fi

# ---- 2) WorkBuddy 客户端导出（仅当 buddy 侧不可用）----
if [[ ! -s "$TMP/newkey.json" ]]; then
  # 2a) 导出脚本与探测脚本就位（共享盘两侧）
  mkdir -p "/root/share/tmp/wb-export"
  cp "$ROOT/ha/bin/wb-export-credential.mjs" "/root/share/tmp/wb-export/wb-export-credential.mjs"
  # 2b) 列 versions/ 取最新版本目录（探测脚本输出形如 latest=D:\...\5.12.2）
  cat > "$TMP/ver.ps1" <<'PSEOF'
$latest = Get-ChildItem 'D:\Program Files\WorkBuddy\versions' -Directory | Sort-Object Name -Descending | Select-Object -First 1
Write-Output ("latest=" + $latest.FullName)
Write-Output ("exe_exists=" + (Test-Path (Join-Path $latest.FullName 'WorkBuddy-app.exe')))
PSEOF
  scp "${SSH_OPTS[@]}" "$TMP/ver.ps1" winbox:C:/Windows/Temp/ver.ps1 >/dev/null 2>&1 || finish 3 "无法连接 winbox（scp ver.ps1 失败）"
  VER_OUT=$(ssh "${SSH_OPTS[@]}" winbox 'powershell -NoProfile -ExecutionPolicy Bypass -File C:\Windows\Temp\ver.ps1' 2>/dev/null | tr -d '\r')
  ssh "${SSH_OPTS[@]}" winbox 'del C:\Windows\Temp\ver.ps1' >/dev/null 2>&1
  APP_EXE=$(printf '%s\n' "$VER_OUT" | sed -n 's/^latest=//p')
  [[ -z "$APP_EXE" || "$VER_OUT" != *'exe_exists=True'* ]] && \
    finish 2 "WorkBuddy versions/ 下未找到 WorkBuddy-app.exe（客户端结构再变），需人工检查 Windows 侧"
  # 2c) 导出（stdout 无凭据）
  EXPORT_OUT=$(ssh "${SSH_OPTS[@]}" winbox "node ${WIN_SCRIPT_DIR}/wb-export-credential.mjs \"$(printf '%s' "$APP_EXE" | sed 's|/|\\\\|g')\" \"$(printf '%s' "$WB_INFO_WIN" | sed 's|/|\\\\|g')\" ${WIN_SCRIPT_DIR}/wb-refresh-export.json" 2>&1 || true)
  printf '%s\n' "$EXPORT_OUT" | grep -q 'exported ok' || finish 2 "WorkBuddy 客户端导出失败：$(printf '%s' "$EXPORT_OUT" | tr '\r\n' '  ' | cut -c1-200)"
  # 2d) 客户端当前登录账号必须与渠道一致，否则导出的是别的账号
  EXPORT_UID=$(printf '%s\n' "$EXPORT_OUT" | sed -n 's/.*accountUid=\([^;]*\);.*/\1/p')
  [[ "$EXPORT_UID" != "$UID_WB" ]] && finish 2 "客户端当前登录的是 $EXPORT_UID（需为 $UID_WB），请在 Windows 客户端切换登录该账号后重试"
  # 2e) 轮换取新 token
  scp "${SSH_OPTS[@]}" "winbox:${WIN_SCRIPT_DIR}/wb-refresh-export.json" "$TMP/wb-export.json" >/dev/null 2>&1 || finish 3 "取回导出文件失败"
  python3 - "$TMP/wb-export.json" "$TMP/newkey.json" <<'PYEOF' || finish 4 "客户端导出凭据 refresh 失败"
import json, sys, urllib.request
creds = json.load(open(sys.argv[1]))
req = urllib.request.Request('https://www.workbuddy.cn/v2/plugin/auth/token/refresh', method='POST', data=b'',
    headers={'X-Refresh-Token': creds['refreshToken'], 'User-Agent': 'CLI/2.63.2 CodeBuddy/2.63.2',
             'Origin': 'https://www.workbuddy.cn', 'Referer': 'https://www.workbuddy.cn/'})
r = urllib.request.urlopen(req, timeout=60)
d = json.loads(r.read())['data']
json.dump({'accessToken': d['accessToken'], 'refreshToken': d['refreshToken'],
           'uid': creds['uid'], 'enterpriseId': creds.get('enterpriseId', ''), 'domain': 'www.workbuddy.cn'},
          open(sys.argv[2], 'w'), separators=(',', ':'))
PYEOF
  log "WorkBuddy 客户端导出并轮换成功"
fi

# ---- 3) 新凭据上游验证（access token 直打刷新端点已 200，再验聊天端点鉴权）----
NEW_AT=$(python3 -c "import json,sys; print(json.loads(open(sys.argv[1]).read())['accessToken'])" "$TMP/newkey.json")
CHAT_HTTP=$(curl -sS --max-time "$UPSTREAM_MAX_TIME" -o "$TMP/chat-probe.out" -w '%{http_code}' -X POST \
  'https://www.workbuddy.cn/v2/chat/completions' \
  -H "Authorization: Bearer $NEW_AT" -H "Content-Type: application/json" \
  -H "User-Agent: CLI/2.63.2 CodeBuddy/2.63.2" -H "Origin: https://www.workbuddy.cn" -H "Referer: https://www.workbuddy.cn/" \
  -d '{"model":"auto","messages":[{"role":"user","content":"hi"}],"stream":true,"max_tokens":16}' || true)
if [[ "$CHAT_HTTP" == 401 ]]; then
  finish 6 "新 accessToken 聊天端点 401（上游仍拒绝），需人工检查账号状态"
elif [[ "$CHAT_HTTP" == 403 ]]; then
  # 403 code=11140 "request illegal" = 账号被上游风控封禁（refresh 权限仍活着，
  # 会骗过第 1/2 级验证，2026-12-04 ch42 wb_9227 实例），凭据轮换救不回，别写渠道
  if grep -aq '11140' "$TMP/chat-probe.out" 2>/dev/null; then
    finish 6 "账号被上游风控封禁（403 code=11140 request illegal），轮换凭据无法恢复，需人工申诉/换账号"
  fi
  finish 6 "聊天端点 403（非 11140 的其他拒绝），需人工检查账号状态"
elif [[ "$CHAT_HTTP" == 000 || -z "$CHAT_HTTP" ]]; then
  finish 4 "聊天端点验证网络超时（token 应有效），可重试"
fi
# 400/11102 等业务码 = 已过鉴权（模型权限问题），token 有效
log "聊天端点验证 HTTP=$CHAT_HTTP（非 401 即鉴权通过）"

# ---- 4) 写渠道 key ----
NEW_KEY=$(cat "$TMP/newkey.json")
STATUS=$(docker exec spk-pg-prod psql -U spk -d new-api -t -A -c \
  "SELECT status FROM channels WHERE id=$CHANNEL_ID;" 2>/dev/null | tr -d '\r\n')
[[ "$STATUS" == "2" ]] && finish 2 "渠道被手动禁用（status=2），需在管理页重新启用"
[[ "$STATUS" == "3" ]] && finish 2 "渠道被自动禁用（status=3），先确认账号可用再启用"
# 注意：ADMIN_HDR 是完整的 "Authorization: Bearer xxx" 头行，python 侧要拆开用——
# 整串塞进 headers['Authorization'] 会变成双前缀 "Authorization: Authorization: Bearer ..."，
# 鉴权层 200µs 快速拒绝 401（2026-12-02 排障实录）
HTTPP=$(CHANNEL_ID="$CHANNEL_ID" API_URL="$API" ADMIN_HDR="$ADMIN" TMP_KEY="$TMP/newkey.json" \
  python3 -I - <<'PY' 2>&1 || echo 000
import json, os, urllib.request
_, token = os.environ['ADMIN_HDR'].split(': ', 1)
body = json.dumps({'id': int(os.environ['CHANNEL_ID']), 'key': open(os.environ['TMP_KEY']).read().strip()})
req = urllib.request.Request(os.environ['API_URL'], method='PUT', data=body.encode(),
    headers={'Authorization': token, 'Content-Type': 'application/json'})
print(urllib.request.urlopen(req, timeout=30).status)
PY
)
[[ "$HTTPP" != 200 ]] && finish 1 "PUT /api/channel/ HTTP=$HTTPP"

# ---- 5) 回读复核（DB + yaml 双侧；yaml 由 PUT /api/channel/ 的 SaveConfig 钩子自动同步，
#         2026-12-02 实测确认：PUT 渠道后 yaml key 即时更新，无需手动回写——
#         手动构造 yaml key 行反而因字面量形态不符（裸 JSON 会把 yaml 值变成 map）被 400 拒绝）----
sleep 12
DBKEY=$(docker exec spk-pg-prod psql -U spk -d new-api -t -A -c \
  "SELECT key FROM channels WHERE id=$CHANNEL_ID;" 2>/dev/null | tr -d '\r\n')
[[ "$(md5 "$DBKEY")" != "$(md5 "$NEW_KEY")" ]] && finish 5 "写后回读不一致（DB=$(md5 "$DBKEY") vs 本次=$(md5 "$NEW_KEY")），可能被同步覆盖"
YKEY=$(curl -sS "$CFG_API" -H "$ADMIN" | PROVIDER="$PROVIDER" python3 -I -c '
import json, os, sys, yaml
cfg = json.load(sys.stdin)
y = cfg.get("data", cfg)["yaml"]
doc = yaml.safe_load(y)
v = doc["providers"][os.environ["PROVIDER"]]["key"]
# yaml 侧 key 是「双引号翻倍」字面量形态，剥壳后与渠道 DB 的紧凑 JSON 比对
if v.startswith("\"") and not v.startswith("{\""):
    v = v[1:-1].replace("\"\"", "\"")
sys.stdout.write(v)
' 2>/dev/null || true)
[[ -z "$YKEY" ]] && finish 1 "复核 yaml 失败（GET gateway config 或解析异常）"
[[ "$(md5 "$YKEY")" != "$(md5 "$NEW_KEY")" ]] && finish 5 "yaml 侧 key 不一致（yaml=$(md5 "$YKEY") vs 本次=$(md5 "$NEW_KEY")）"

finish 0 "已恢复（key md5=$(md5 "$NEW_KEY")，DB 与 yaml 均已更新）"
