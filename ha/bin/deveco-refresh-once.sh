#!/bin/bash
# deveco 渠道 token 一键刷新（Windows 登录后使用）
#
# 用法：
#   bash ha/bin/deveco-refresh-once.sh 6506
#   bash ha/bin/deveco-refresh-once.sh DECode_6506
#   bash ha/bin/deveco-refresh-once.sh 9226
#
# 流程：校验渠道名 → 同步 Windows 默认目录登录态到该渠道隔离目录（先备份、校验账号身份）
#       → 换出 accessToken → PUT 渠道 key → 回写网关 yaml → 双重验证（上游流式 + 真实网关）
#       → 控制台打印成功/失败，失败给出具体原因与退出码。
#
# 约束：不修改网关服务代码、不部署、不切流；只走 Admin API 改渠道配置（与现有 cron 脚本一致）。
# 凭据全程不回显：只输出长度与 md5 前 8 位。
set -uo pipefail

ROOT="/work/spk-os/soft/basic/new-api"
ADMIN="Authorization: Bearer 99da79052d7de01cc6ef74b968568bdf"
API="http://localhost:3500/api/channel/"
CFG_API="http://localhost:3500/api/admin/gateway/config"
WIN_USER="Administrator"
WIN_HOME="C:/Users/$WIN_USER"
WIN_SCRIPT="E:/tools/deveco-get-access.js"
WIN_DEFAULT_DIR="$WIN_HOME/.config/deveco"
UPSTREAM="https://cn.devecostudio.huawei.com/sse/codeGenie/maas/v2/chat/completions"
GATEWAY_MODEL="hw_glm-5.3"
UPSTREAM_MODEL="GLM-5.3"
TMP=$(mktemp -d /tmp/deveco-once.XXXXXX)
trap 'rm -rf "$TMP"' EXIT

log()  { printf '[deveco-once] %s\n' "$*"; }
fail() { printf '[deveco-once] 失败：%s\n' "$1" >&2; printf '[deveco-once] 结论：失败（%s）\n' "$1" >&2; exit "${2:-1}"; }
md5()  { printf '%s' "$1" | md5sum | cut -c1-8; }
win_ps() {
  local script="$1" tmp_remote out
  tmp_remote="C:/Users/$WIN_USER/AppData/Local/Temp/deveco-once-$(date +%s%N).ps1"
  scp -o ConnectTimeout=15 -o BatchMode=yes "$script" "winbox:$tmp_remote" >/dev/null 2>&1 \
    || { printf 'SCP_FAILED\n'; return 1; }
  out=$(ssh -o ConnectTimeout=30 -o BatchMode=yes winbox \
    "powershell -NoProfile -ExecutionPolicy Bypass -File \"$tmp_remote\"" 2>&1 || true)
  printf '%s\n' "$out" | iconv -f GBK -t UTF-8 2>/dev/null || printf '%s\n' "$out"
  ssh -o ConnectTimeout=15 -o BatchMode=yes winbox \
    "powershell -NoProfile -Command \"Remove-Item -LiteralPath '$tmp_remote' -Force -ErrorAction SilentlyContinue\"" >/dev/null 2>&1 || true
}

# ---- 参数与渠道映射 ----
INPUT=${1:-}
if [[ -z "$INPUT" ]]; then
  cat >&2 <<'USAGE'
用法：bash ha/bin/deveco-refresh-once.sh <渠道名称>
支持：6506 | 9226 | 7306 | 3633（也接受 DECode_6506 / DevEco Code_6506 等写法）
示例：bash ha/bin/deveco-refresh-once.sh 6506
USAGE
  exit 64
fi
SNAP=$(printf '%s' "$INPUT" | grep -oE '[0-9]{4}' | head -1 || true)
case "$SNAP" in
  6506) CHANNEL_ID=25; USER_ID="450086000000005386"; LOG="$ROOT/ha/logs/deveco-refresh.log";;
  9226) CHANNEL_ID=26; USER_ID="20086000973714746";  LOG="$ROOT/ha/logs/deveco-refresh-9226.log";;
  7306) CHANNEL_ID=23; USER_ID="260086000075131897"; LOG="$ROOT/ha/logs/deveco-refresh-7306.log";;
  3633) CHANNEL_ID=24; USER_ID="10086000939986213";  LOG="$ROOT/ha/logs/deveco-refresh-3633.log";;
  *) fail "无法识别渠道名称 '$INPUT'（支持 6506/9226/7306/3633）" 64;;
esac
PROVIDER="DECode_$SNAP"
WIN_DIR="$WIN_HOME/.deveco-$SNAP"
log "开始：渠道 $PROVIDER (id=$CHANNEL_ID)，账号 userId=$USER_ID"

# ---- 步骤 1：同步 Windows 登录态（默认目录 → 隔离目录）----
log "步骤 1/6：检查 Windows 登录态并同步到隔离目录 $WIN_DIR"
cat > "$TMP/sync.ps1" <<PSEOF
\$ErrorActionPreference = 'Stop'
\$src = '$WIN_DEFAULT_DIR'
\$dst = '$WIN_DIR'
\$bak = '$WIN_DIR.bak-' + (Get-Date -Format 'yyyyMMdd')
\$enc = 'token.enc'
if (-not (Test-Path (Join-Path \$src \$enc))) { Write-Output 'RESULT=NO_TOKEN_ENC'; exit 0 }
if (-not (Test-Path (Join-Path \$src 'token.dek'))) { Write-Output 'RESULT=NO_TOKEN_DEK'; exit 0 }
if (-not (Test-Path (Join-Path \$src 'keys')))    { Write-Output 'RESULT=NO_KEYS'; exit 0 }
\$probe = 'C:\Users\Administrator\AppData\Local\Temp\deveco-once-probe.js'
\$js = @'
const fs = require('fs');
const path = require('path');
const crypto = require('crypto');
const d = process.argv[2];
const wrapped = JSON.parse(fs.readFileSync(path.join(d, 'token.dek'), 'utf8'));
const kek = fs.readFileSync(path.join(d, 'keys', wrapped.kekId + '.bin'));
const c = crypto.createDecipheriv('aes-256-gcm', kek, Buffer.from(wrapped.iv, 'base64'));
c.setAuthTag(Buffer.from(wrapped.authTag, 'base64'));
const dek = Buffer.concat([c.update(Buffer.from(wrapped.encryptedDek, 'base64')), c.final()]);
const blob = JSON.parse(fs.readFileSync(path.join(d, 'token.enc'), 'utf8'));
const b = crypto.createDecipheriv('aes-256-gcm', dek, Buffer.from(blob.iv, 'base64'));
b.setAuthTag(Buffer.from(blob.authTag, 'base64'));
const jwt = Buffer.concat([b.update(Buffer.from(blob.ciphertext, 'base64')), b.final()]).toString('utf8');
const p = jwt.split('.')[1];
console.log(p ? Buffer.from(p, 'base64url').toString('utf8') : 'NO_JWT');
'@
[System.IO.File]::WriteAllText(\$probe, \$js, (New-Object System.Text.UTF8Encoding \$false))
\$claims = & node \$probe \$src 2>&1 | Out-String
if (\$claims -match 'NO_JWT' -or \$claims -match 'Error' -or \$claims -notmatch 'userId') { Write-Output 'RESULT=JWT_UNREADABLE'; exit 0 }
\$claimUid = ''
if (\$claims -match '"userId"\s*:\s*"?([0-9]+)"?') { \$claimUid = \$Matches[1] }
if (\$claimUid -ne '$USER_ID') { Write-Output 'RESULT=ACCOUNT_MISMATCH'; exit 0 }
if (-not (Test-Path \$dst)) { New-Item -ItemType Directory -Path \$dst | Out-Null }
\$s = (Get-FileHash (Join-Path \$src \$enc) -Algorithm MD5).Hash
\$d = if (Test-Path (Join-Path \$dst \$enc)) { (Get-FileHash (Join-Path \$dst \$enc) -Algorithm MD5).Hash } else { '' }
if (\$s -eq \$d) { Write-Output 'RESULT=UNCHANGED'; exit 0 }
if (-not (Test-Path \$bak)) { Copy-Item -LiteralPath \$dst -Destination \$bak -Recurse -ErrorAction Stop }
Copy-Item -LiteralPath (Join-Path \$src \$enc) -Destination (Join-Path \$dst \$enc) -Force
Copy-Item -LiteralPath (Join-Path \$src 'token.dek') -Destination (Join-Path \$dst 'token.dek') -Force
\$kd = Join-Path \$dst 'keys'
if (-not (Test-Path \$kd)) { New-Item -ItemType Directory -Path \$kd | Out-Null }
Get-ChildItem (Join-Path \$src 'keys') -Filter '*.bin' -File | ForEach-Object { Copy-Item -LiteralPath \$_.FullName -Destination (Join-Path \$kd \$_.Name) -Force }
Write-Output ('RESULT=COPIED BAK=' + \$bak)
PSEOF
SYNC=$(win_ps "$TMP/sync.ps1") || fail "无法把辅助脚本传到 Windows（scp winbox 失败，检查 SSH 免密与网络）" 4
SYNC_CLEAN=$(printf '%s' "$SYNC" | tr -d '\r\n')
if   [[ "$SYNC_CLEAN" == *"RESULT=NO_TOKEN_ENC"* ]]; then fail "Windows 默认目录缺少 token.enc（登录未完成或 token 尚未落盘）：请在 Windows 端登录 $PROVIDER 对应账号后稍等几秒再执行" 3
elif [[ "$SYNC_CLEAN" == *"RESULT=NO_TOKEN_DEK"* ]]; then fail "Windows 默认目录缺少 token.dek：登录态不完整，请在 Windows 端重新登录" 3
elif [[ "$SYNC_CLEAN" == *"RESULT=NO_KEYS"* ]];      then fail "Windows 默认目录缺少 keys/*.bin：登录态不完整，请在 Windows 端重新登录" 3
elif [[ "$SYNC_CLEAN" == *"RESULT=JWT_UNREADABLE"* ]]; then fail "Windows 默认目录 token.enc 无法解密或不含 userId（登录态损坏）：请在 Windows 端重新登录 $PROVIDER 账号" 3
elif [[ "$SYNC_CLEAN" == *"RESULT=ACCOUNT_MISMATCH"* ]]; then fail "账号不匹配：Windows 默认目录当前登录的不是 $PROVIDER 账号（期望 userId=$USER_ID），请先在 Windows 端登录该账号再执行本脚本" 2
elif [[ "$SYNC_CLEAN" == *"RESULT=COPIED"* ]];      then log "登录态已同步（旧目录已备份：$(printf '%s' "$SYNC_CLEAN" | grep -aoE 'BAK=[^ ]+' | head -1 | cut -d= -f2-)）"
elif [[ "$SYNC_CLEAN" == *"RESULT=UNCHANGED"* ]];   then log "隔离目录凭据与默认目录一致，无需复制"
else fail "同步 Windows 登录态失败：$(printf '%s' "$SYNC_CLEAN" | cut -c1-200)" 4
fi

# ---- 步骤 2：换出 accessToken（显式分类所有已知失败形态）----
log "步骤 2/6：在 Windows 端调用 jwToken/check 换出 accessToken"
RAW=""
NET_FAIL=0
for i in 1 2 3; do
  RAW=$(ssh -o ConnectTimeout=15 -o BatchMode=yes winbox \
    "node $WIN_SCRIPT $WIN_DIR $USER_ID" 2>&1 || true)
  if printf '%s' "$RAW" | grep -aqE 'UND_ERR_CONNECT_TIMEOUT|ETIMEDOUT|ECONNRESET|ECONNREFUSED'; then
    NET_FAIL=1; log "check 端点网络超时（$i/3），10s 后重试…"; sleep 10; continue
  fi
  NET_FAIL=0; break
done
[[ $NET_FAIL == 1 ]] && fail "华为 jwToken/check 连续 3 次网络超时（非凭证问题），稍后重试" 4
[[ -z "$RAW" ]] && fail "Windows 端刷新脚本无输出（检查 $WIN_SCRIPT 是否存在、ssh winbox 是否可用）" 4
AT=$(printf '%s\n' "$RAW" | tr -d '\r' | grep -aE '^DgEAA[A-Za-z0-9+/=]+' | head -1 || true)
if [[ -z "$AT" ]]; then
  if   printf '%s' "$RAW" | grep -aq 'ACCOUNT_MISMATCH'; then REASON="账号不匹配：默认目录当前登录的不是 $PROVIDER 账号（userId=$USER_ID），请在 Windows 端登录正确账号";
  elif printf '%s' "$RAW" | grep -aq 'CHECK_FALSE';      then REASON="Windows 端 jwToken/check 返回 false：本地 jwtToken 已失效，请在 Windows 端重新登录该账号";
  elif printf '%s' "$RAW" | grep -aq 'ENOENT';           then REASON="隔离目录缺少凭证文件（token.enc/token.dek/keys），同步环节异常";
  elif printf '%s' "$RAW" | grep -aq 'Assertion failed'; then REASON="Node 客户端异常（仅见断言错误，未换出 token），多半是本地 jwtToken 失效，请在 Windows 端重新登录";
  else REASON="未识别的刷新输出：$(printf '%s' "$RAW" | tr '\n' ' ' | cut -c1-200)"; fi
  fail "$REASON" 2
fi
if [[ ${#AT} -lt 100 ]]; then fail "换出的 token 长度异常（len=${#AT}），拒绝写入渠道" 2; fi
log "accessToken 换出成功（len=${#AT}, md5=$(md5 "$AT")）"

# ---- 步骤 3：PUT 渠道 key ----
log "步骤 3/6：写入渠道 $CHANNEL_ID 的 key"
HTTP=$(curl -sS -o "$TMP/put.json" -w '%{http_code}' -X PUT "$API" \
  -H "$ADMIN" -H "Content-Type: application/json" \
  -d "{\"id\":$CHANNEL_ID,\"key\":\"$AT\"}" || true)
[[ "$HTTP" != "200" ]] && fail "PUT /api/channel/ 返回 HTTP $HTTP：$(head -c 200 "$TMP/put.json")" 5

# ---- 步骤 4：回写网关 yaml ----
log "步骤 4/6：同步网关 yaml（防止下次保存配置用旧 key 覆盖）"
curl -sS "$CFG_API" -H "$ADMIN" -o "$TMP/cfg.json" || fail "GET /api/admin/gateway/config 失败" 5
NEW_YAML=$(TMP_CFG="$TMP/cfg.json" PROVIDER="$PROVIDER" NEWKEY="$AT" python3 -I - <<'PY' || true
import json, os
cfg = json.load(open(os.environ['TMP_CFG']))
y = cfg.get('data', cfg)['yaml']
name, key = os.environ['PROVIDER'], os.environ['NEWKEY']
i = y.find('name: ' + name)
if i < 0: raise SystemExit('provider not found')
j = y.find('\n    key: ', i)
if j < 0 or j - i > 400: raise SystemExit('key line not near provider')
end = y.find('\n', j + 1)
print(json.dumps({"yaml": y[:j] + '\n    key: ' + key + y[end:]}, ensure_ascii=False))
PY
)
[[ -z "$NEW_YAML" ]] && fail "构造 yaml 失败（provider $PROVIDER 不在网关配置中）" 5
HTTP2=$(curl -sS -o "$TMP/cfg-put.json" -w '%{http_code}' -X PUT "$CFG_API" \
  -H "$ADMIN" -H "Content-Type: application/json" -d "$NEW_YAML" || true)
[[ "$HTTP2" != "200" ]] && fail "PUT 网关 yaml 返回 HTTP $HTTP2：$(head -c 200 "$TMP/cfg-put.json")" 5

# ---- 步骤 5：双重验证 ----
log "步骤 5/6：等待配置同步并验证（上游流式 + 真实网关）"
sleep 12
# 5a 库内 key 直连上游流式端点（能抓出 200 SSE 流内的 4016/403）
DBKEY=$(docker exec spk-pg-prod psql -U spk -d new-api -t -A -c \
  "SELECT key FROM channels WHERE id=$CHANNEL_ID;" 2>/dev/null | tr -d '\r\n')
DBSTATUS=$(docker exec spk-pg-prod psql -U spk -d new-api -t -A -c \
  "SELECT status FROM channels WHERE id=$CHANNEL_ID;" 2>/dev/null | tr -d '\r\n')
[[ "$DBSTATUS" == "2" ]] && fail "渠道 $CHANNEL_ID 当前被手动禁用（status=2），请先在新-api 管理页面重新启用该渠道后再执行（本脚本不会自动改渠道开关）" 2
[[ "$DBSTATUS" == "3" ]] && fail "渠道 $CHANNEL_ID 当前被自动禁用（status=3，连续失败熔断），请先排查上游失败原因并启用后再执行" 2
[[ ${#DBKEY} -lt 100 ]] && fail "库内渠道 key 读取失败或长度异常（len=${#DBKEY}）" 6
[[ "$(md5 "$DBKEY")" != "$(md5 "$AT")" ]] && fail "库内 key 与本次写入不一致（DB=$(md5 "$DBKEY") vs 本次=$(md5 "$AT")），可能被配置同步覆盖" 6
CID=$(openssl rand -hex 16)
SSE=$(curl -sS -m 60 -X POST "$UPSTREAM" \
  -H "Authorization: Bearer $DBKEY" -H "Content-Type: application/json" \
  -H "Accept: text/event-stream" -H "lang: en" -H "Chat-Id: $CID" \
  -H "X-DevEco-Improvement-Enabled: false" \
  -d "{\"model\":\"$UPSTREAM_MODEL\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"max_tokens\":20}" 2>&1 || true)
if   printf '%s' "$SSE" | grep -aq '4016'; then fail "上游流式返回 4016 invalid accessToken：token 无效" 6;
elif printf '%s' "$SSE" | grep -aqE 'ModelServiceRateLimit|server is busy|"errorCode":403'; then fail "上游流式返回 403 限流（账号级限流），token 本身有效但当前不可用" 6;
elif ! printf '%s' "$SSE" | grep -aq '"content"'; then fail "上游流式无 content 输出（响应 $(printf '%s' "$SSE" | head -c 160)）" 6; fi
# 5b 真实网关 /v1/chat/completions（确认 new-api 原有基本功能正常）
GTOKEN=$(docker exec spk-pg-prod psql -U spk -d new-api -t -A -c \
  "SELECT key FROM tokens WHERE id=1 AND status=1;" 2>/dev/null | tr -d '\r\n')
[[ -z "$GTOKEN" ]] && fail "网关自测 token（tokens.id=1）不可用" 6
GH=$(curl -sS -m 90 -o "$TMP/gw.json" -w '%{http_code}' "http://localhost:3500/v1/chat/completions" \
  -H "Authorization: Bearer $GTOKEN" -H "Content-Type: application/json" \
  -d "{\"model\":\"$GATEWAY_MODEL\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"max_tokens\":20,\"stream\":false}" || true)
if [[ "$GH" != "200" ]]; then fail "真实网关 /v1/chat/completions 返回 HTTP $GH：$(head -c 200 "$TMP/gw.json")" 6; fi
if ! grep -aq '"choices"' "$TMP/gw.json"; then fail "真实网关响应缺少 choices 字段：$(head -c 200 "$TMP/gw.json")" 6; fi

# ---- 步骤 6：成功输出 + 按 cron 方式写日志尾（清 watchdog 规则 2a）----
MSG="[deveco-once] $(date '+%F %T') 渠道 $PROVIDER (id=$CHANNEL_ID) 刷新成功：key len=${#AT} md5=$(md5 "$AT")，上游流式正常，网关自测 HTTP 200"
log "步骤 6/6：写入日志尾 $LOG"
printf '%s\n' "$MSG" >> "$LOG"
printf '%s\n' "$MSG"
printf '[deveco-once] 结论：成功 ✅\n'
exit 0
