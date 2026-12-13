#!/bin/bash
# wb 渠道健康看门狗：refresh 失效/请求失败 → 先自动恢复（Windows buddy-switch 优先，
# WorkBuddy 客户端回落），恢复不了才告警。
#
# 背景（2026-12-10 wb_3633 停摆 12 小时无人知）：WorkBuddy 客户端升级/重登会吊销
#   网关整族 token（refresh 401 code=12153 invalid_grant，历史上 11-24/11-28/12-01/
#   12-08/12-10 五次复发）。wb-refresh.sh 本身已具备两级恢复能力（buddy-switch
#   accounts.json 明文库优先 → 客户端导出回落），但从未接入 cron，出问题只能等
#   用户手跑。本脚本补上自动触发。
#
# 检测（每轮两路信号，只针对启用中的 wb 渠道）：
#   1) 主动探测：渠道 DB 的 refreshToken 直打上游 refresh 端点。401/12153 = 会话
#      被吊销（注意 "context canceled" 是请求被取消的表象，真信号是 refresh 401，
#      12-10 实测：日志里只看到 context canceled，refresh 探测直接 401）。
#      账号级风控封禁（403 11140，9227 判例）refresh 端点仍 200，探测不出——由
#      信号 2 的请求失败证据兜底。
#   2) 请求失败证据：近窗口 wb 渠道（type=61）失败行 content 含 workbuddy auth /
#      token refresh 字样（网关侧 token 刷新失败的统一标记，含 cooldown 状态）。
#
# 恢复：bash ha/bin/wb-refresh.sh <id>（自带两级 Windows 取凭据 + 聊天端点验证 +
#   PUT 渠道 + DB/yaml 双复核；403 11140 账号封禁、401 会话吊销两级都死等情况
#   以非零退出码区分）。成功不告警；失败按退出码语义飞书告警。
#   手动禁用渠道（status=2，如 9227 封禁）跳过：不探测、不恢复、不告警。
#
# 退避：恢复失败的渠道 30 分钟内不重试（网络类 exit 4 是 10 分钟），状态文件
#   ha/logs/wb-watchdog.<id>.backoff。探测本身每轮都做（便宜且无副作用）。
# 告警：先入统一告警中心（ALARM_CENTER_URL），失败才飞书直推兜底（webhook 三级
#   解析：env FEISHU_WEBHOOK_URL → 环境文件 → 空=禁用直推）。同类告警 60 分钟
#   静默，状态存 ha/logs/wb-watchdog.<kind>.state。
# 安装：root crontab "3,18,33,48 * * * *"（flock 防并发），日志 ha/logs/wb-watchdog.log
# 测试：bash wb-watchdog.sh --test  （只读探测告警中心 /api/alarms/stats，并按
#       webhook 配置发测试消息；不向中心 POST 测试事件）
#       bash wb-watchdog.sh --dry-run （只打印本轮判定，不恢复、不告警）
set -uo pipefail

# 告警出口：先入统一告警中心，失败才飞书直推兜底。
# 飞书 webhook 三级解析：env FEISHU_WEBHOOK_URL → 环境文件 → 空（直推兜底禁用）。
ALARM_CENTER_URL="${ALARM_CENTER_URL-http://127.0.0.1:8090}"
ALARM_CENTER_URL="${ALARM_CENTER_URL%/}"
FEISHU_WEBHOOK_ENV_FILE="${FEISHU_WEBHOOK_ENV_FILE:-/etc/spk/feishu-webhook.env}"
WEBHOOK="${FEISHU_WEBHOOK_URL:-}"
if [[ -z "$WEBHOOK" && -r "$FEISHU_WEBHOOK_ENV_FILE" ]]; then
  WEBHOOK=$(grep -aE '^[[:space:]]*(export[[:space:]]+)?FEISHU_WEBHOOK_URL=' "$FEISHU_WEBHOOK_ENV_FILE" 2>/dev/null \
    | tail -1 | tr -d '\r' \
    | sed -e 's/^[[:space:]]*export[[:space:]]*//' -e 's/^FEISHU_WEBHOOK_URL=//' \
          -e 's/^["'\'']//' -e 's/["'\'']$//')
fi
ROOT="/work/spk-os/soft/basic/new-api"
BIN_DIR="$ROOT/ha/bin"
LOG_DIR="$ROOT/ha/logs"
WBLOG="$LOG_DIR/wb-watchdog.log"
REFRESH_URL='https://www.workbuddy.cn/v2/plugin/auth/token/refresh'
ALERT_INTERVAL=3600
BACKOFF_SEC=1800          # 恢复失败退避 30 分钟
BACKOFF_NET_SEC=600       # 网络类失败退避 10 分钟
RECOVER_TIMEOUT=300       # 单次恢复上限 5 分钟（buddy-switch 正常 <1 分钟）
SCAN_SEC=2400             # 失败证据扫描窗口 40 分钟
NOW=$(date +%s)
DRY=0
[[ "${1:-}" == "--dry-run" ]] && DRY=1

if [[ "${1:-}" == "--test" ]]; then
  # 只读探测告警中心（不打测试事件，避免留下 firing 告警）
  code=$(curl -sS -m 2 -o /dev/null -w '%{http_code}' \
    "$ALARM_CENTER_URL/api/alarms/stats" 2>/dev/null) || true
  # curl 连接失败时 -w 仍输出 000，归一化为 0（与告警中心不可达口径一致）
  [[ -z "$code" || "$code" == "000" ]] && code=0
  echo "[wb-watchdog] alarm-center: http=$code"
  if [[ -n "$WEBHOOK" ]]; then
    R=$(curl -sS -m 10 -X POST "$WEBHOOK" -H "Content-Type: application/json" \
      -d '{"msg_type":"text","content":{"text":"[wb-watchdog] 测试消息\nwb 看门狗 webhook 链路验证，请忽略"}}')
    echo "[wb-watchdog] test send: $R"
  else
    echo "[wb-watchdog] feishu webhook 未配置"
  fi
  exit 0
fi

log() { printf '[wb-watchdog] %s %s\n' "$(date '+%F %T')" "$*" >> "$WBLOG"; }
# kind → 告警中心事件 type 与指纹后缀（与冻结契约一致）
alert_type() { case "$1" in cred) echo workbuddy_credential_unavailable;; upstream) echo workbuddy_upstream_rejected;; win) echo workbuddy_windows_unreachable;; recover) echo workbuddy_recover_failed;; unknown) echo workbuddy_channel_unmapped;; esac; }
alert() {
  local kind="$1" cid="$2" title="$3" detail="$4"
  if [[ $DRY == 1 ]]; then
    echo "[wb-watchdog] DRY-ALERT($kind): $title | $detail" | tr -d '\000' | tr '\n\r' '  ' | cut -c1-300
    return
  fi
  local state="$LOG_DIR/wb-watchdog.$kind.state"
  local last=0
  [[ -f "$state" ]] && last=$(cat "$state" 2>/dev/null || echo 0)
  if (( NOW - last < ALERT_INTERVAL )); then
    log "suppressed ($kind, 同类 60 分钟内已告警)"
    return
  fi
  # JSON 安全化：压平换行、去双引号反斜杠、剔 NUL/CRLF（deveco-watchdog 的 400 教训）
  detail=$(printf '%s' "$detail" | tr -d '\000' | tr '\n\r' '  ' | tr -d '"\\' | head -c 400)
  # title 同样安全化后拼进 ingest body（限 200）
  local stitle atype
  stitle=$(printf '%s' "$title" | tr -d '\000' | tr '\n\r' '  ' | tr -d '"\\' | head -c 200)
  atype=$(alert_type "$kind")
  local body
  body="{\"source\":\"new-api\",\"type\":\"$atype\",\"severity\":\"warning\",\"status\":\"firing\",\"title\":\"$stitle\",\"message\":\"$detail\",\"labels\":{\"service_id\":\"new-api\",\"channel_id\":\"$cid\"},\"fingerprint\":\"new-api:$atype:ch$cid\",\"request_analysis\":false}"
  local http
  # 1) 先入统一告警中心（2 秒超时，2xx 即止）
  if [[ -n "$ALARM_CENTER_URL" ]]; then
    http=$(curl -sS -m 2 -o /dev/null -w '%{http_code}' -X POST "$ALARM_CENTER_URL/api/alarms/events" \
      -H "Content-Type: application/json" -d "$body" 2>/dev/null) || true
    [[ -z "$http" ]] && http=0
    if [[ "$http" == 20* ]]; then
      echo "$NOW" > "$state"
      log "ALERT($kind) via alarm-center: $title"
      return
    fi
    log "ALERT($kind) ingest 失败 http=$http，回落飞书直推"
  fi
  # 2) ingest 失败 → 飞书直推兜底
  if [[ -z "$WEBHOOK" ]]; then
    log "ALERT($kind) feishu webhook 未配置，直推兜底禁用: $title"
    return
  fi
  http=$(curl -sS -m 10 -o /dev/null -w '%{http_code}' -X POST "$WEBHOOK" \
    -H "Content-Type: application/json" \
    -d "{\"msg_type\":\"text\",\"content\":{\"text\":\"$stitle\n$detail\"}}" 2>/dev/null || echo 0)
  if [[ "$http" == 20* ]]; then
    echo "$NOW" > "$state"
    log "ALERT($kind): $title"
  else
    log "ALERT($kind) 发送失败 http=$http: $title"
  fi
}

# 渠道 ID → 名称（wb-refresh.sh 同一映射；9227 被风控封禁已手动禁用，仍在表内：
# status=2 时跳过，重新启用后自动纳入看护）
wb_name() { case "$1" in 34) echo wb_3633;; 35) echo wb_7306;; 41) echo wb_6506;; 42) echo wb_9227;; 44) echo wb_8873;; *) echo "";; esac; }
has_backoff() { [[ -f "$LOG_DIR/wb-watchdog.$1.backoff" ]]; }
backoff_sec() { cat "$LOG_DIR/wb-watchdog.$1.backoff.sec" 2>/dev/null || echo "$BACKOFF_SEC"; }

# ── 收集需要恢复的渠道：主动探测 + 失败证据 ──
declare -A NEED=()   # cid=1 表示需恢复
declare -A SKIP=()   # 本轮跳过（禁用/退避中）

ENABLED_IDS=$(docker exec spk-pg-prod psql -U spk -d new-api -t -A -c \
  "SELECT id FROM channels WHERE type=61 AND status=1 ORDER BY id;" 2>/dev/null | tr -d '\r' | grep -aE '^[0-9]+$')
[[ -z "$ENABLED_IDS" ]] && { log "无启用中的 wb 渠道"; exit 0; }
ID_LIST=$(printf '%s,' $ENABLED_IDS | sed 's/,$//')

# 1) 主动探测 refreshToken（全程不回显 token，只输出 HTTP/错误码）
for cid in $ENABLED_IDS; do
  name=$(wb_name "$cid")
  [[ -z "$name" ]] && { alert unknown "$cid" "⚠ wb 渠道不在看门狗映射内: id=$cid" "请更新 wb-watchdog.sh 的 wb_name 映射"; continue; }
  RT=$(docker exec spk-pg-prod psql -U spk -d new-api -t -A -c \
    "SELECT key FROM channels WHERE id=$cid;" 2>/dev/null \
    | python3 -c "import json,sys; print(json.loads(sys.stdin.read()).get('refreshToken',''))" 2>/dev/null || true)
  if [[ -z "$RT" ]]; then
    NEED[$cid]=1; log "ch$cid $name: key 无 refreshToken，需恢复"
    continue
  fi
  HTTP=$(curl -sS --max-time 30 -o /tmp/wb-wd-$cid.json -w '%{http_code}' -X POST "$REFRESH_URL" \
    -H "X-Refresh-Token: $RT" -H "User-Agent: CLI/2.63.2 CodeBuddy/2.63.2" \
    -H "Origin: https://www.workbuddy.cn" -H "Referer: https://www.workbuddy.cn/" || true)
  CODE=$(grep -aoE '"code":[0-9]+' /tmp/wb-wd-$cid.json 2>/dev/null | head -1)
  rm -f /tmp/wb-wd-$cid.json
  if [[ "$HTTP" == 200 ]]; then
    log "ch$cid $name: refresh 200，健康"
  else
    NEED[$cid]=1; log "ch$cid $name: refresh HTTP=$HTTP $CODE，需恢复"
  fi
done

# 2) 失败证据：近窗口 wb 渠道失败行（token 刷新失败的统一标记）
FAIL_ROWS=$(docker exec spk-pg-prod psql -U spk -d new-api -t -A -F'|' -c "
  SELECT DISTINCT channel_id FROM logs
  WHERE type=2 AND created_at > extract(epoch from now()) - $SCAN_SEC
    AND channel_id IN ($ID_LIST)
    AND (content LIKE '%workbuddy auth%' OR content LIKE '%token refresh%' OR content LIKE '%workbuddy%');" 2>/dev/null | tr -d '\r' | grep -aE '^[0-9]+')
for row in $FAIL_ROWS; do
  cid="${row%%|*}"
  [[ "$cid" =~ ^[0-9]+$ ]] || continue
  NEED[$cid]=1; log "ch$cid: 窗口内存在 workbuddy 失败证据"
done

# ── 恢复（先 Windows 修复，修不了才告警）──
RECOVER_OK=""   # 本轮恢复成功
for cid in "${!NEED[@]}"; do
  name=$(wb_name "$cid")
  [[ $DRY == 1 ]] && { echo "[wb-watchdog] DRY: 需恢复 ch$cid $name"; continue; }
  if has_backoff "$cid"; then
    elapsed=$(( NOW - $(cat "$LOG_DIR/wb-watchdog.$cid.backoff" 2>/dev/null || echo 0) ))
    if (( elapsed < $(backoff_sec "$cid") )); then
      SKIP[$cid]=1; log "ch$cid $name: 退避中（${elapsed}s/$($(echo) && backoff_sec "$cid")s），跳过"
      continue
    fi
    rm -f "$LOG_DIR/wb-watchdog.$cid.backoff" "$LOG_DIR/wb-watchdog.$cid.backoff.sec"
  fi
  out=$(timeout -k 30 "$RECOVER_TIMEOUT" bash "$BIN_DIR/wb-refresh.sh" "$cid" 2>&1)
  rc=$?
  lastline=$(printf '%s\n' "$out" | grep -a 'wb-refresh' | tail -1 | tr -d '\000' | cut -c1-200)
  log "ch$cid $name: wb-refresh rc=$rc | $lastline"
  case "$rc" in
    0) RECOVER_OK+=" $cid";;
    4) # 网络类失败可重试：短退避，不告警（下轮自动再试；连续失败由 stale 信号兜底）
       date +%s > "$LOG_DIR/wb-watchdog.$cid.backoff"
       echo "$BACKOFF_NET_SEC" > "$LOG_DIR/wb-watchdog.$cid.backoff.sec"
       log "ch$cid $name: 网络类失败，${BACKOFF_NET_SEC}s 后重试";;
    2) alert cred "$cid" "⚠ wb 渠道凭据不可用需人工: $name (id=$cid)" \
         "buddy-switch 与 WorkBuddy 客户端两级都取不到可用凭据。需人工在 Windows 端登录/切换该账号后执行: bash $BIN_DIR/wb-refresh.sh $cid。$lastline"
       date +%s > "$LOG_DIR/wb-watchdog.$cid.backoff";;
    6) alert upstream "$cid" "⚠ wb 渠道上游拒绝（账号异常/风控）: $name (id=$cid)" \
         "新凭据聊天端点验证未通过（401/403，403 11140=账号被风控封禁，轮换无法恢复，需人工申诉/换账号）。$lastline"
       date +%s > "$LOG_DIR/wb-watchdog.$cid.backoff";;
    3) alert win "$cid" "⚠ Windows 侧不可达，wb 渠道无法自动恢复: $name (id=$cid)" \
         "ssh winbox 失败。需人工检查 Windows 机器状态。$lastline"
       date +%s > "$LOG_DIR/wb-watchdog.$cid.backoff";;
    *) alert recover "$cid" "⚠ wb 渠道自动恢复失败: $name (id=$cid, rc=$rc)" "$lastline"
       date +%s > "$LOG_DIR/wb-watchdog.$cid.backoff";;
  esac
done

echo "[wb-watchdog] $(date '+%F %T') check done (enabled=$(printf '%s' "$ENABLED_IDS" | tr '\n' ' ')need=$(printf ' %s' "${!NEED[@]}" | cut -c2-) ok=$RECOVER_OK skip=$(printf ' %s' "${!SKIP[@]}" | cut -c2-))"
exit 0
