#!/bin/bash
# deveco 渠道 accessToken 自动恢复（按需触发，非定时）
#
# 用法：
#   bash ha/bin/deveco-autorefresh.sh <6506|7306|9226|3633> [--verify-gateway]
#   bash ha/bin/deveco-autorefresh.sh DECode_7306
#
# 触发方式（两条路，都会落到本脚本）：
#   1) deveco-watchdog.sh 每 15 分钟检测到「4016/凭证失效类失败」→ 先调本脚本，
#      成功即静默；失败才飞书告警（用户要求：token 有问题优先用隔离目录刷新，
#      刷不出来再告警）。
#   2) relay 层 4016/401 命中后写请求文件 ha/logs/deveco-autorefresh.req/<渠道ID>，
#      看门狗下一轮（≤15 分钟）优先处理，不受 24h 冷却限制。
#
# 与 deveco-refresh-once.sh 的区别（用户 2026-11-30 指示「用隔离目录恢复」）：
#   - 只用 Windows 隔离目录 C:/Users/Administrator/.deveco-<snap>，不读、不写 CLI 默认
#     目录 .config/deveco，也不把默认目录登录态拷进隔离目录（once 脚本步骤 1）；
#     所以默认目录登录的是别的账号也不会 ACCOUNT_MISMATCH，不会污染任何登录态。
#   - 直连上游验证用非流式端点 /no-stream/chat/completions：4016 同样是 HTTP 200 + 裸
#     JSON，能抓到，但不会像流式那样因首包慢而吃满 curl 超时（2026-11-30 3633 实测）。
#   - 验证通过才写渠道 key / 网关 yaml（once 脚本是先写后验）。
#   - --verify-gateway 额外做一次真实网关 /v1/chat/completions 自测；看门狗调用时不开，
#     由后续 4016 请求文件作为闭环证据。
#
# 退出码：0 已恢复 1 通用失败(含 PUT/yaml) 2 账号/凭证需人工 3 隔离目录不可用
#         4 网络类失败(可下轮重试) 5 渠道 key 与预期不符(被覆盖) 6 上游验证失败
#         75 同渠道已有刷新在跑（flock 占用） 64 参数错误
# 本轮结论同时写入 stderr（错误行，看门狗对 <snap> 日志取尾行做 2a 判定）与
# ha/logs/deveco-autorefresh.log（审计用，成功/失败都记）。
#
# 约束：不修改网关服务代码、不部署、不切流；只走 Admin API 改渠道配置（与现有 cron 一致）。
# 凭据全程不回显：只输出长度与 md5 前 8 位。
set -uo pipefail

ROOT="/work/spk-os/soft/basic/new-api"
ADMIN="Authorization: Bearer 99da79052d7de01cc6ef74b968568bdf"
API="http://localhost:3500/api/channel/"
CFG_API="http://localhost:3500/api/admin/gateway/config"
WIN_HOME="C:/Users/Administrator"
WIN_SCRIPT="$WIN_HOME/AppData/Local/Temp/deveco-get-access.js"
UPSTREAM="https://cn.devecostudio.huawei.com/sse/codeGenie/maas/v2/no-stream/chat/completions"
UPSTREAM_MODEL="GLM-5.3"
GATEWAY_MODEL="hw_glm-5.3"
LOG_DIR="$ROOT/ha/logs"
AUTOLOG="$LOG_DIR/deveco-autorefresh.log"
REQ_DIR="$LOG_DIR/deveco-autorefresh.req"
LOCK_DIR="$LOG_DIR/deveco-autorefresh.lock"
UPSTREAM_MAX_TIME=120

# ---- 参数与渠道映射（与 deveco-refresh-once.sh 保持一致）----
INPUT=${1:-}
VERIFY_GATEWAY=0
[[ "${2:-}" == "--verify-gateway" ]] && VERIFY_GATEWAY=1
if [[ -z "$INPUT" ]]; then
  echo "用法：bash ha/bin/deveco-autorefresh.sh <6506|7306|9226|3633> [--verify-gateway]" >&2
  exit 64
fi
SNAP=$(printf '%s' "$INPUT" | grep -oE '[0-9]{4}' | head -1 || true)
# ACCOUNT：登录指引里写给用户看的账号标识（2026-12-12 用户要求：告警必须
# 说清「登录哪个账号」，渠道名 DECode_xxxx 对用户无意义）
case "$SNAP" in
  6506) CHANNEL_ID=25; USER_ID="450086000000005386"; ACCOUNT="大****（6506）";     CHANLOG="$LOG_DIR/deveco-refresh.log";;
  9226) CHANNEL_ID=26; USER_ID="20086000973714746";  ACCOUNT="hid843****（9226）"; CHANLOG="$LOG_DIR/deveco-refresh-9226.log";;
  7306) CHANNEL_ID=23; USER_ID="260086000075131897"; ACCOUNT="wei2****（7306）";    CHANLOG="$LOG_DIR/deveco-refresh-7306.log";;
  3633) CHANNEL_ID=24; USER_ID="10086000939986213";  ACCOUNT="真知棒****（3633）";  CHANLOG="$LOG_DIR/deveco-refresh-3633.log";;
  *) echo "[deveco-autorefresh] 无法识别渠道 '$INPUT'（支持 6506/7306/9226/3633）" >&2; exit 64;;
esac
PROVIDER="DECode_$SNAP"
WIN_DIR="$WIN_HOME/.deveco-$SNAP"

mkdir -p "$LOCK_DIR" "$REQ_DIR"
# 同渠道串行：看门狗每 15 分钟一轮，而一轮刷新（含两次 ssh + 上游验证）可能超过
# 15 分钟；拿不到锁直接 75 退出，看门狗不告警不写退避（原实例会自己记录结论）。
exec 9>"$LOCK_DIR/$SNAP.lock"
if ! flock -n 9; then
  echo "[deveco-autorefresh] $SNAP 已有刷新进程在跑，跳过本轮"
  exit 75
fi

TMP=$(mktemp -d /tmp/deveco-autorefresh.XXXXXX)
trap 'rm -rf "$TMP"' EXIT
# Windows 侧全部走 ssh，网络抖动时一个连接就能卡 2 分钟以上、让看门狗 15 分钟周期被吃满；
# 统一加连接/保活超时。ssh_win 把 stdout+stderr 一并收在 SSH_OUT（调用方后续经 $(...) 拿到），
# 原始 stderr 另存 SSH_ERR 供失败定性。注意：winbox 的默认 shell 是 PowerShell，远端命令写成功时
# exit 码恒为 0（node 断言失败也只输出 Node.js 堆栈），所以「存在性判定」不能只看 ssh 退出码，
# 要在远端回显 $LASTEXITCODE（2026-11-30 实测）
SSH_OPTS=(-o ConnectTimeout=15 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 -o BatchMode=yes)
SSH_OUT=""
SSH_ERR=""
ssh_win() {
  : > "$TMP/ssh.out"; SSH_ERR=""
  SSH_ERR=$(ssh "${SSH_OPTS[@]}" winbox "$@" 2>&1 >"$TMP/ssh.out")
  local rc=$?
  SSH_OUT=$(cat "$TMP/ssh.out")$'\n'$SSH_ERR
  printf '%s' "$SSH_OUT"
  return $rc
}
# 远端 node 存在性探测：回显 LASTEXITCODE，输出末行须为 node_rc=0。
# 同时把远端 stdout 的报错行（含「文件不存在」与「ssh 不通」两类）落到 SSH_ERR，
# 供 scp 失败时给出准确原因——scp 自身只在 stderr 写 "No such file or directory"，
# 失败根因（ENOENT / 兼容性提示 / 连接失败）已经在这一步的 SSH_ERR 里
ssh_file_exists() {
  local out clean rc
  out=$(ssh_win "node -e \"require('fs').accessSync(process.argv[1]); require('process').exit(0)\" $1; echo node_rc=\$LASTEXITCODE" || true)
  rc=$?
  clean=$(printf '%s\n' "$out" | tr -d '\r')
  printf '%s\n' "$clean" | grep -av '^\s*$' | tail -1 | grep -q 'node_rc=0$'
  local ok=$?
  # 只保留能定性的一行，不含 token 类内容（node 报错只带路径）
  SSH_ERR=$(printf '%s\n' "$clean" | grep -aoE '(Error: .*|ENOENT: .*|Node\.js v.*|ssh: .*)$' | head -1)
  [[ -n "$SSH_ERR" ]] || SSH_ERR=$(printf '%s\n' "$clean" | grep -av '^\s*$' | head -1 | cut -c1-160)
  (( rc != 0 )) && SSH_ERR="${SSH_ERR:-ssh 退出码 $rc}"
  return $ok
}
ssh_last_err() {
  local e
  e=$(printf '%s' "$SSH_ERR" | tr -d '\r' | grep -aoE '(Error: .*|ENOENT: .*|Node\.js v.*)$' | head -1)
  [[ -n "$e" ]] || e=$(printf '%s' "$SSH_ERR" | tr -d '\r' | grep -av '^\s*$' | head -1 | cut -c1-160)
  [[ -n "$e" ]] || e="ssh 无输出（连接超时/被拒，检查 winbox 可达性）"
  printf '%s' "$e"
}

md5() { printf '%s' "$1" | md5sum | cut -c1-8; }
NOW_STAMP() { date '+%F %T'; }
# 本轮结论：统一落 autorefresh.log、对应渠道 cron 日志（替代 key updated/once 行，
# 让看门狗 2b「最后成功时间」也覆盖自动恢复）与 stderr（看门狗 2a 取尾行）
finish() {
  local code="$1" msg="$2"
  printf '[deveco-autorefresh] %s 渠道 %s (id=%s): %s\n' "$(NOW_STAMP)" "$PROVIDER" "$CHANNEL_ID" "$msg" >> "$AUTOLOG"
  # cron 包装脚本已把 stderr 重定向进同一份渠道日志，再写一次会出现重复行
  if [[ "${DEVECO_NO_CHANLOG:-0}" != 1 ]]; then
    printf '[deveco-autorefresh] %s 渠道 %s (id=%s) 自动刷新%s：%s\n' "$(NOW_STAMP)" "$PROVIDER" "$CHANNEL_ID" \
      "$([[ $code == 0 ]] && echo 成功 || echo 失败)" "$msg" >> "$CHANLOG"
  fi
  printf '[deveco-autorefresh] %s 渠道 %s (id=%s) 自动刷新%s：%s\n' "$(NOW_STAMP)" "$PROVIDER" "$CHANNEL_ID" \
    "$([[ $code == 0 ]] && echo 成功 || echo 失败)" "$msg" >&2
  # 失败类（非网络/非并发）写退避，避免看门狗 15 分钟一轮反复打 Windows 端
  if [[ $code != 0 && $code != 4 && $code != 75 ]]; then
    date +%s > "$LOCK_DIR/$SNAP.backoff"
  fi
  if [[ $code == 0 ]]; then
    date +%s > "$LOCK_DIR/$SNAP.ok"
    # 本次换发 key 的指纹（只存 md5，不存凭据）。看门狗每轮拿 DB 里的 key md5 与它
    # 比对：不一致 = key 被外部写入者回滚（2026-12-12 事故真因是 Windows 浏览器
    # 管理页整份保存旧 yaml 快照，正向同步把旧 key 刷回 channels.key），立即重刷，
    # 不受 .ok 冷却限制——冷却只用于压制「旧证据行」，不能压制「key 真的变了」。
    printf '%s %s\n' "$(md5 "${AT:-}")" "$(date +%s)" > "$LOCK_DIR/$SNAP.keymd5"
  fi
  rm -f "$REQ_DIR/$CHANNEL_ID"
  exit "$code"
}
note() { printf '[deveco-autorefresh] %s\n' "$*" >> "$AUTOLOG"; }

note "开始：$PROVIDER (id=$CHANNEL_ID) verify_gateway=$VERIFY_GATEWAY 触发=$(basename "$(cat /proc/$PPID/comm 2>/dev/null)")"

# ---- Windows 辅助脚本存在性（Temp 可能被清理，与 cron 脚本一致：缺则补传）----
LOCAL_SCRIPT="$ROOT/ha/bin/deveco-get-access.js"
if ! ssh_file_exists "$WIN_SCRIPT"; then
  if ! scp "${SSH_OPTS[@]}" "$LOCAL_SCRIPT" "winbox:$WIN_SCRIPT" >/dev/null 2>&1; then
    # 探测失败可能是 ssh 不通（退出码 255 有 stderr），也可能是 winbox 上该文件确实不存在
    finish 4 "无法把 deveco-get-access.js 同步到 winbox（ssh/scp 不可用）：$(ssh_last_err)"
  fi
fi

# ---- 1) 隔离目录换 accessToken（网络类失败重试 3 次）----
RAW=""
NET_FAIL=0
for i in 1 2 3; do
  RAW=$(ssh_win "node $WIN_SCRIPT $WIN_DIR $USER_ID" || true)
  if printf '%s' "$RAW" | grep -aqE 'UND_ERR_CONNECT_TIMEOUT|ETIMEDOUT|ECONNRESET|ECONNREFUSED|EAI_AGAIN'; then
    NET_FAIL=1; note "check 端点网络超时（$i/3），10s 后重试"; sleep 10; continue
  fi
  NET_FAIL=0; break
done
[[ $NET_FAIL == 1 ]] && finish 4 "jwToken/check 连续 3 次网络超时（非凭证问题），下轮由看门狗重试"
[[ -z "$RAW" ]] && finish 4 "Windows 端刷新脚本无输出（检查 $WIN_SCRIPT、ssh winbox）"
AT=$(printf '%s\n' "$RAW" | tr -d '\r' | grep -aE '^DgEAA[A-Za-z0-9+/=]+' | head -1 || true)
if [[ -z "$AT" || ${#AT} -lt 100 ]]; then
  if   printf '%s' "$RAW" | grep -aq 'ACCOUNT_MISMATCH'; then finish 2 "隔离目录 $WIN_DIR 已是其他账号的登录态（ACCOUNT_MISMATCH），需在 Windows 端退出当前华为账号、重新登录 $ACCOUNT 并快照到该目录";
  elif printf '%s' "$RAW" | grep -aq 'CHECK_FALSE';      then finish 2 "隔离目录 $WIN_DIR 的登录态已失效（CHECK_FALSE）。需人工：Windows 端打开 DevEco 客户端 → 浏览器退出其它华为账号 → 登录 $ACCOUNT → 告知我已登录，我会自动恢复渠道";
  elif printf '%s' "$RAW" | grep -aqE 'ENOENT|no such file'; then finish 3 "隔离目录 $WIN_DIR 缺少凭证文件（token.enc/token.dek/keys），尚未在该目录登录过，需在 Windows 端登录 $ACCOUNT";
  elif printf '%s' "$RAW" | grep -aq 'Assertion failed'; then finish 2 "Node 客户端断言失败（多半 jwtToken 已失效），需在 Windows 端重新登录 $ACCOUNT";
  else finish 2 "未识别的刷新输出：$(printf '%s' "$RAW" | tr '\r\n' '  ' | cut -c1-160)"; fi
fi
note "accessToken 换出成功（len=${#AT}, md5=$(md5 "$AT")）"

# ---- 2) 上游直连验证（非流式，HTTP 200 + 裸 JSON 的 4016 同样可见）----
CID=$(openssl rand -hex 16)
BODY='{"model":"'"$UPSTREAM_MODEL"'","stream":false,"messages":[{"role":"user","content":"hi"}],"max_tokens":20}'
RESP=$(curl -sS --max-time "$UPSTREAM_MAX_TIME" -w '\n__HTTP__%{http_code}' -X POST "$UPSTREAM" \
  -H "Authorization: Bearer $AT" -H "Content-Type: application/json" \
  -H "lang: en" -H "Chat-Id: $CID" -H "X-DevEco-Improvement-Enabled: false" \
  -d "$BODY" 2>&1 || true)
HTTP=$(printf '%s' "$RESP" | sed -n 's/.*__HTTP__\([0-9]*\)$/\1/p')
BODY_OUT=$(printf '%s' "$RESP" | sed 's/__HTTP__[0-9]*$//')
if printf '%s' "$BODY_OUT" | grep -aq '"errorCode":4016\|invalid accessToken'; then
  finish 2 "新 accessToken 上游仍返回 4016（华为侧吊销或账号异常），需在 Windows 端重新登录 $ACCOUNT"
elif printf '%s' "$BODY_OUT" | grep -aqE 'ModelServiceRateLimit|server is busy|"errorCode":403'; then
  # token 本身有效（已过鉴权），账号级限流属上游状态，不覆盖渠道 key
  finish 4 "新 accessToken 上游 403 限流（账号级），token 有效但当前不可用，稍后重试"
elif [[ "$HTTP" == 000 || -z "$HTTP" ]]; then
  finish 4 "上游验证请求失败（网络/超时 ${UPSTREAM_MAX_TIME}s）"
elif [[ "$HTTP" != 200 || "$BODY_OUT" != *'"choices"'* ]]; then
  finish 6 "上游验证未通过 HTTP $HTTP：$(printf '%s' "$BODY_OUT" | head -c 160)"
fi
note "上游非流式验证通过（HTTP 200）"

# ---- 2.5) 全局写锁（跨渠道串行「读 yaml → 改本渠道 key → PUT yaml」）----
# 2026-12-12 事故根因：各渠道只持自己的 <snap>.lock，看门狗一轮里并发/连续刷新
# 多个渠道时，每个进程各自 GET 一份旧 yaml、只改自己那行再整份 PUT 回去——后写者
# 的旧快照会把先写者刚换的新 key 覆盖回旧值（STEP 同步钩子再把 yaml 反刷回
# channels.key），于是刚"验证通过"的 key 几分钟内集体变成 4016。表现为刷新日志
# 全成功、DB 里 key 却对不上上游。修法：整个 GET→PUT→回读包在全局锁里，
# 并在锁内重新 GET 一次 yaml，确保写入基线是最新的。
exec 8>"$LOCK_DIR/_global.lock"
if ! flock -w 300 8; then
  finish 1 "等待全局写锁超时（300s）：其它渠道刷新长时间占用 yaml 写入，本轮放弃以免覆盖"
fi

# ---- 3) 写渠道 key（写前确认渠道没被手动禁用/自动禁用）----
STATUS=$(docker exec spk-pg-prod psql -U spk -d new-api -t -A -c \
  "SELECT status FROM channels WHERE id=$CHANNEL_ID;" 2>/dev/null | tr -d '\r\n')
[[ "$STATUS" == "2" ]] && finish 2 "渠道 $CHANNEL_ID 被手动禁用（status=2），写 key 也不会恢复，需在管理页重新启用"
[[ "$STATUS" == "3" ]] && finish 2 "渠道 $CHANNEL_ID 被自动禁用（status=3 熔断），需先排查上游失败并在管理页启用"
HTTPP=$(curl -sS -o "$TMP/put.json" -w '%{http_code}' -X PUT "$API" \
  -H "$ADMIN" -H "Content-Type: application/json" \
  -d "{\"id\":$CHANNEL_ID,\"key\":\"$AT\"}" || true)
[[ "$HTTPP" != 200 ]] && finish 1 "PUT /api/channel/ 返回 HTTP $HTTPP：$(head -c 200 "$TMP/put.json")"

# ---- 4) 回写网关 yaml（否则下次配置保存会用旧 key 覆盖渠道）----
# 必须在全局锁内重新 GET：先前读到的 cfg.json 可能已被别的渠道刷新改过，
# 用旧快照整份 PUT 会覆盖掉别人的新 key（2026-12-12 事故）。
curl -sS "$CFG_API" -H "$ADMIN" -o "$TMP/cfg.json" || finish 1 "GET /api/admin/gateway/config 失败"
NEW_YAML=$(TMP_CFG="$TMP/cfg.json" PROVIDER="$PROVIDER" NEWKEY="$AT" python3 -I - <<'PY' || true
import json, os
cfg = json.load(open(os.environ['TMP_CFG']))
y = cfg.get('data', cfg)['yaml']
name, key = os.environ['PROVIDER'], os.environ['NEWKEY']
i = y.find('\n    name: ' + name + '\n')
if i < 0: raise SystemExit('provider not found')
i += 1
# key 字段取该 provider 名之后第一条行首缩进的 key: 行，且必须在本块内（下一个
# 同级 name: 之前）；不按裸子串找（id= 是另一处 key: 前缀，provider 名也含数字）
j = y.find('\n    key: ', i)
k = y.find('\n    name: ', i + 1)
if j < 0 or j - i > 400 or (k >= 0 and k < j): raise SystemExit('key line not near provider')
end = y.find('\n', j + 1)
print(json.dumps({"yaml": y[:j] + '\n    key: ' + key + y[end:]}, ensure_ascii=False))
PY
)
[[ -z "$NEW_YAML" ]] && finish 1 "构造 yaml 失败（provider $PROVIDER 不在网关配置中）"
HTTP2=$(curl -sS -o "$TMP/cfg-put.json" -w '%{http_code}' -X PUT "$CFG_API" \
  -H "$ADMIN" -H "Content-Type: application/json" -d "$NEW_YAML" || true)
[[ "$HTTP2" != 200 ]] && finish 1 "PUT 网关 yaml 返回 HTTP $HTTP2：$(head -c 200 "$TMP/cfg-put.json")"

# ---- 5) 回读确认（PUT 被并发写覆盖是已知风险：yaml 同步、其它会话刷新同渠道）----
DBKEY=$(docker exec spk-pg-prod psql -U spk -d new-api -t -A -c \
  "SELECT key FROM channels WHERE id=$CHANNEL_ID;" 2>/dev/null | tr -d '\r\n')
[[ "$(md5 "$DBKEY")" != "$(md5 "$AT")" ]] && finish 5 "写后回读 key 不一致（DB=$(md5 "$DBKEY") vs 本次=$(md5 "$AT")），可能被 yaml 同步覆盖"

# ---- 6) 可选：真实网关自测 ----
if [[ $VERIFY_GATEWAY == 1 ]]; then
  sleep 12
  GTOKEN=$(docker exec spk-pg-prod psql -U spk -d new-api -t -A -c \
    "SELECT key FROM tokens WHERE id=1 AND status=1;" 2>/dev/null | tr -d '\r\n')
  [[ -z "$GTOKEN" ]] && finish 6 "key 已写入，但网关自测 token（tokens.id=1）不可用，无法闭环验证"
  GH=$(curl -sS -m 120 -o "$TMP/gw.json" -w '%{http_code}' "http://localhost:3500/v1/chat/completions" \
    -H "Authorization: Bearer $GTOKEN" -H "Content-Type: application/json" \
    -d "{\"model\":\"$GATEWAY_MODEL\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"max_tokens\":20,\"stream\":false}" || true)
  [[ "$GH" != 200 ]] && finish 6 "key 已写入，但网关自测 HTTP $GH：$(head -c 160 "$TMP/gw.json")"
  finish 0 "key len=${#AT} md5=$(md5 "$AT")，上游非流式正常，网关自测 HTTP 200"
fi
finish 0 "key len=${#AT} md5=$(md5 "$AT")，上游非流式验证通过，渠道与 yaml 已更新"
