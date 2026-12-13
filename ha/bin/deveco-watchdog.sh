#!/bin/bash
# deveco 渠道健康看门狗 —— 能自动恢复的全程静默，只有「必须人工在 Windows 登录」才告警，
# 且只出一种告警（写清登录哪个账号 + 一键恢复命令）。
#
# 用户契约（2026-12-12 定稿，反复不满后收敛）：
#   1) 检测有问题 → 先尝试用 Windows 上的登录态换 token 自动修复；
#   2) 确实修不了（隔离目录与默认目录都没有该账号的有效登录态）→ 才告警；
#   3) 只出一种告警：「xx渠道 token 过期，必须在 Windows 上登录 xxxx」+ 一键恢复命令；
#   4) 网络超时/上游限流/写锁占用/PUT 失败/查询失败/刷新超时 → 一律只记日志，不告警。
#   历史上的 recover/token/silent/cron/stale/query 六种告警全部废除（都是噪声或看不懂）。
#
# 检测信号（近 SCAN_SEC 窗口）：
#   A) key 回滚巡检（2026-12-12 事故真因）：Windows 浏览器里的网关管理页整份保存 yaml 时，
#      用的是页面加载时的旧快照，正向同步会把旧 key 刷回 channels.key → 集体 4016。
#      autorefresh 每次成功换发都写 <snap>.keymd5 指纹；本脚本每轮比对 DB key 的 md5，
#      不一致即判定被外部回滚，立即重刷（不受任何冷却限制，也不需要等失败请求出现）。
#   B) 凭证类失败/重试历史含 4016：只认 admin_info.error_reason 与 retry_attempts[] /
#      request_policy[] 里的 error_reason，**绝不扫 upstream_response_body**——后者会把
#      会话正文里出现的 "4016" 字样当成证据（2026-12-12 实测 ch10 大量误命中）。
#      归因到**每一个** error_reason 含 4016 的重试渠道，不是只归因首条（旧实现漏检）。
#   C) 流式异常结束（timeout/scanner_error/ping_fail/panic/handler_stop）：只记日志并尝试
#      恢复，不告警（client_gone 是客户端主动断开，不算）。
#
# 冷却口径（修掉 2026-12-12 21:22 的盲区）：旧实现用 <snap>.ok 一刀切冷却 1 小时，
#   导致「20:40 恢复过 → 21:22 key 被回滚、证据确凿却不恢复」。现在改为按时间比较：
#   只有当证据行的 created_at <= 上次成功恢复时刻，才认定是窗口里的旧证据而跳过；
#   比恢复时刻新的证据一律触发恢复。回滚巡检（A）完全绕过冷却。
#
# 恢复入口统一走 deveco-recover.sh（含「默认目录登录态按 userId 匹配后整套复制到隔离
#   目录」的回退——用户在客户端登录只落 .config/deveco，隔离目录仍是旧快照）。
# 安装：root crontab "*/5 * * * * /usr/bin/flock -n /tmp/deveco-watchdog.lock <本脚本>"
#   （周期从 15 分钟收紧到 5 分钟：外部回滚后最多 5 分钟自愈；flock 防上一轮未跑完重叠）
# 测试：bash deveco-watchdog.sh --test     只读探测告警中心 /api/alarms/stats
#       （不向中心 POST 测试事件），并按 webhook 配置发一条测试消息验证可达
#       bash deveco-watchdog.sh --dry-run  只打印本轮判定，不恢复、不告警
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
RECOVER="$BIN_DIR/deveco-recover.sh"
LOCK_DIR="$LOG_DIR/deveco-autorefresh.lock"
REQ_DIR="$LOG_DIR/deveco-autorefresh.req"
ALERT_INTERVAL=3600          # 同一渠道「需登录」告警 60 分钟去重
LOGIN_RETRY_SEC=900          # 需登录的渠道每 15 分钟再试一次（用户登录后尽快自愈）
FAIL_RETRY_SEC=600           # 网络/网关类失败 10 分钟后再试
RECOVER_TIMEOUT=900          # 单渠道恢复上限 15 分钟
SCAN_SEC=2400                # 扫描窗口 40 分钟
NOW=$(date +%s)
DRY=0
[[ "${1:-}" == "--dry-run" ]] && DRY=1

if [[ "${1:-}" == "--test" ]]; then
  # 只读探测告警中心（不打测试事件，避免留下 firing 告警）
  code=$(curl -sS -m 2 -o /dev/null -w '%{http_code}' \
    "$ALARM_CENTER_URL/api/alarms/stats" 2>/dev/null) || true
  # curl 连接失败时 -w 仍输出 000，归一化为 0（与告警中心不可达口径一致）
  [[ -z "$code" || "$code" == "000" ]] && code=0
  echo "[deveco-watchdog] alarm-center: http=$code"
  if [[ -n "$WEBHOOK" ]]; then
    R=$(curl -sS -m 10 -X POST "$WEBHOOK" -H "Content-Type: application/json" \
      -d '{"msg_type":"text","content":{"text":"[deveco-watchdog] 测试消息\n看门狗 webhook 链路验证，请忽略"}}')
    echo "[deveco-watchdog] test send: $R"
  else
    echo "[deveco-watchdog] feishu webhook 未配置"
  fi
  exit 0
fi

# ── 唯一告警出口：需人工登录 ──
# 文案必须让用户一眼知道「做什么、在哪做、做完怎么办」，不含渠道名/目录名/堆栈。
alert_login() {
  local cid="$1" acct="$2"
  local state="$LOG_DIR/deveco-watchdog.login.$cid.state"
  local last=0
  [[ -f "$state" ]] && last=$(cat "$state" 2>/dev/null || echo 0)
  if (( NOW - last < ALERT_INTERVAL )); then
    echo "[deveco-watchdog] $(date '+%F %T') suppressed (login cid=$cid, 60 分钟内已告警)"
    return
  fi
  local title="⚠ deveco 渠道 token 过期，必须在 Windows 上登录 $acct"
  local detail="该渠道自动续期已尝试但登录态失效，无法自动恢复。请在 Windows 的 DevEco 客户端登录 $acct（浏览器先退出其它华为账号），登录后运行：bash $RECOVER  即可一键恢复全部渠道。"
  if [[ $DRY == 1 ]]; then
    echo "[deveco-watchdog] DRY-ALERT(login): $title"
    return
  fi
  # JSON 安全化：裸 \r 与 NUL 都会让飞书回 400（2026-11 共 180 次发送失败全是这个）
  detail=$(printf '%s' "$detail" | tr -d '\000' | tr '\n\r' '  ' | tr -d '"\\' | head -c 400)
  # title 同样安全化后拼进 ingest body（限 200）
  local stitle
  stitle=$(printf '%s' "$title" | tr -d '\000' | tr '\n\r' '  ' | tr -d '"\\' | head -c 200)
  local body
  body="{\"source\":\"new-api\",\"type\":\"deveco_login_required\",\"severity\":\"warning\",\"status\":\"firing\",\"title\":\"$stitle\",\"message\":\"$detail\",\"labels\":{\"service_id\":\"new-api\",\"channel_id\":\"$cid\",\"account\":\"$acct\"},\"fingerprint\":\"new-api:deveco_login_required:ch$cid\",\"request_analysis\":false}"
  local http
  # 1) 先入统一告警中心（2 秒超时，2xx 即止）
  if [[ -n "$ALARM_CENTER_URL" ]]; then
    http=$(curl -sS -m 2 -o /dev/null -w '%{http_code}' -X POST "$ALARM_CENTER_URL/api/alarms/events" \
      -H "Content-Type: application/json" -d "$body" 2>/dev/null) || true
    [[ -z "$http" ]] && http=0
    if [[ "$http" == 20* ]]; then
      echo "$NOW" > "$state"
      echo "[deveco-watchdog] $(date '+%F %T') ALERT(login) via alarm-center: $title"
      return
    fi
    echo "[deveco-watchdog] $(date '+%F %T') ingest 失败 http=$http，回落飞书直推"
  fi
  # 2) ingest 失败 → 飞书直推兜底
  if [[ -z "$WEBHOOK" ]]; then
    echo "[deveco-watchdog] $(date '+%F %T') ALERT(login) feishu webhook 未配置，直推兜底禁用: $title"
    return
  fi
  http=$(curl -sS -m 10 -o /dev/null -w '%{http_code}' -X POST "$WEBHOOK" \
    -H "Content-Type: application/json" \
    -d "{\"msg_type\":\"text\",\"content\":{\"text\":\"$stitle\n$detail\"}}" 2>/dev/null || echo 0)
  if [[ "$http" == 20* ]]; then
    echo "$NOW" > "$state"
    echo "[deveco-watchdog] $(date '+%F %T') ALERT(login): $title"
  else
    echo "[deveco-watchdog] $(date '+%F %T') ALERT(login) 发送失败 http=$http: $title"
  fi
}

snap_of() { case "$1" in 23) echo 7306;; 24) echo 3633;; 25) echo 6506;; 26) echo 9226;; *) echo "";; esac; }
account_of() {
  case "$1" in
    23|7306) echo "wei2****（7306）";;
    24|3633) echo "真知棒****（3633）";;
    25|6506) echo "大****（6506）";;
    26|9226) echo "hid843****（9226）";;
    *) echo "";;
  esac
}
join_sp() { if (( $# == 0 )); then printf none; else local IFS=' '; printf '%s' "$*"; fi; }
md5() { printf '%s' "$1" | md5sum | cut -c1-8; }
db_key() { docker exec spk-pg-prod psql -U spk -d new-api -t -A -c "SELECT key FROM channels WHERE id=$1;" 2>/dev/null | tr -d '\r\n'; }
stamp_of() { cat "$LOCK_DIR/$1" 2>/dev/null || echo 0; }

# ── A) key 回滚巡检：DB key 指纹 != 上次成功换发指纹 → 被外部写入者回滚 ──
declare -A ROLLBACK=()
for cid in 23 24 25 26; do
  snap=$(snap_of "$cid")
  [[ -f "$LOCK_DIR/$snap.keymd5" ]] || continue
  want=$(awk '{print $1}' "$LOCK_DIR/$snap.keymd5" 2>/dev/null)
  got=$(md5 "$(db_key "$cid")")
  if [[ -n "$want" && "$want" != "$got" ]]; then
    ROLLBACK[$cid]="$want→$got"
    echo "[deveco-watchdog] $(date '+%F %T') 检测到 key 回滚 cid=$snap DB=$got 期望=$want（外部整份保存旧 yaml），立即重刷"
  fi
done

# ── B/C) 请求证据：SQL 只负责取行，分类全部交给 python 按 JSON 字段判定 ──
# 只取 admin_info 里的错误字段，绝不用 other LIKE '%4016%' 当证据（会话正文会误命中）。
# left(other,16000)：admin_info 在 other 最前，retry_attempts 11 条实测 2746 字符，
# 16000 足够覆盖；万一截断，python 侧退回正则只在 retry_attempts 段内匹配。
DEVECO_SQL="
  SELECT coalesce(json_agg(t), '[]'::json) FROM (
    SELECT id, created_at, channel_id,
           left(replace(coalesce(content,''), chr(10), ' '), 40) head,
           left(\"other\", 16000) other
    FROM logs
    WHERE type=2 AND created_at > extract(epoch from now()) - $SCAN_SEC
      AND (channel_id IN (23,24,25,26) OR \"other\" LIKE '%invalid accessToken%')
    ORDER BY id DESC LIMIT 400
  ) t"

ROWS_JSON=$(docker exec spk-pg-prod psql -U spk -d new-api -t -A -c "$DEVECO_SQL" 2>/dev/null | tr -d '\r')
CLASSIFIED=""
if [[ -n "$ROWS_JSON" ]]; then
  CLASSIFIED=$(printf '%s' "$ROWS_JSON" | python3 -I -c '
import json, re, sys
try:
    rows = json.load(sys.stdin)
except Exception:
    sys.exit(0)
DEVECO = {23, 24, 25, 26}
TOKEN_SIG = ("4016", "invalid accessToken", "HTTP 401")
STREAM_BAD = ("timeout", "scanner_error", "ping_fail", "panic", "handler_stop")
best = {}   # (cid, kind) -> max created_at

def note(cid, kind, ts):
    if cid not in DEVECO:
        return
    k = (cid, kind)
    if k not in best or ts > best[k]:
        best[k] = ts

def is_token(s):
    return isinstance(s, str) and any(x in s for x in TOKEN_SIG)

for r in rows:
    cid = r.get("channel_id")
    ts = int(r.get("created_at") or 0)
    head = r.get("head") or ""
    if head.startswith("模型测试"):
        continue
    raw = r.get("other") or ""
    ai = {}
    try:
        ai = (json.loads(raw) or {}).get("admin_info", {}) or {}
    except Exception:
        # 截断兜底：只在 retry_attempts 段内取 channel_id + error_reason 配对，
        # 不碰 upstream_response_body
        seg = raw.split("\"retry_attempts\"", 1)[-1]
        seg = seg.split("\"upstream_response_body\"", 1)[0]
        for m in re.finditer(r"\{\"channel_id\":(\d+)[^{}]*?\"error_reason\":\"([^\"]*)\"", seg):
            if is_token(m.group(2)):
                note(int(m.group(1)), "token", ts)
        if is_token(re.sub(r".*\"error_reason\":\"([^\"]*)\".*", r"\1", seg)[:400]):
            note(cid if isinstance(cid, int) else -1, "token", ts)
        continue
    # 失败汇总行的顶层 error_reason：归属渠道取重试历史里所有 4016 渠道
    attempts = ai.get("retry_attempts") or []
    policy = ai.get("request_policy") or []
    hit = False
    for a in attempts:
        if isinstance(a, dict) and is_token(a.get("error_reason")):
            note(int(a.get("channel_id") or -1), "token", ts)
            hit = True
    for a in policy:
        if isinstance(a, dict) and is_token(a.get("error_reason")):
            note(int(a.get("channel_id") or -1), "token", ts)
            hit = True
    if not hit and is_token(ai.get("error_reason")):
        # 无重试历史（或历史里没有错误字段）→ 归因汇总行渠道
        note(cid if isinstance(cid, int) else -1, "token", ts)
        hit = True
    if head.startswith("请求失败") and not hit and isinstance(cid, int) and cid in DEVECO:
        note(cid, "suspect", ts)
    ss = ai.get("stream_status") or {}
    if isinstance(ss, dict) and ss.get("end_reason") in STREAM_BAD and isinstance(cid, int):
        note(cid, "silent", ts)

for (cid, kind), ts in sorted(best.items()):
    print(f"{cid}|{kind}|{ts}")
' 2>/dev/null)
fi

declare -A EVID=()      # cid -> 最新凭证类证据时间
declare -A SUSPECT=()   # cid -> 非凭证类失败时间
declare -A SILENT=()    # cid -> 流式异常时间
while IFS='|' read -r cid kind ts; do
  [[ "$cid" =~ ^[0-9]+$ ]] || continue
  case "$kind" in
    token)   EVID[$cid]=$ts;;
    suspect) SUSPECT[$cid]=$ts;;
    silent)  SILENT[$cid]=$ts;;
  esac
done <<< "$CLASSIFIED"

# ── 恢复 ──
RECOVER_OK=()
NEED_LOGIN=()
RECOVER_FAIL=()
recover() {
  local cid="$1" snap="$2" why="$3" out rc
  out=$(timeout -k 30 "$RECOVER_TIMEOUT" bash "$RECOVER" "$snap" 2>&1); rc=$?
  printf '%s\n' "$out" | grep -aE '🔧|❌|⚠|⏳' | tail -3
  case "$rc" in
    0) RECOVER_OK+=("$cid"); date +%s > "$LOCK_DIR/$snap.ok"; return 0;;
    2) NEED_LOGIN+=("$cid"); alert_login "$cid" "$(account_of "$cid")"
       date +%s > "$LOCK_DIR/$snap.needlogin"; return 1;;
    *) RECOVER_FAIL+=("$cid"); date +%s > "$LOCK_DIR/$snap.fail"
       echo "[deveco-watchdog] $(date '+%F %T') cid=$cid 恢复未成功 rc=$rc（$why），只记日志不告警，下轮重试"
       return 1;;
  esac
}

# 触发判定：回滚无条件触发；凭证证据只跳过「比上次成功恢复更早」的旧行；
# 需登录/失败渠道按各自重试间隔退避，避免 5 分钟一轮反复打 Windows。
declare -A TODO=()
for cid in "${!ROLLBACK[@]}"; do TODO[$cid]="rollback"; done
for cid in "${!EVID[@]}"; do
  ok_ts=$(stamp_of "$(snap_of "$cid").ok")
  if (( EVID[$cid] <= ok_ts )); then
    continue   # 窗口里的旧证据，上次恢复已覆盖
  fi
  TODO[$cid]="token4016"
done
for cid in "${!SUSPECT[@]}" "${!SILENT[@]}"; do
  [[ -n "${TODO[$cid]:-}" ]] && continue
  ok_ts=$(stamp_of "$(snap_of "$cid").ok")
  ts=${SUSPECT[$cid]:-${SILENT[$cid]:-0}}
  (( ts <= ok_ts )) && continue
  TODO[$cid]="suspect"
done

# relay 层请求文件（若存在）：同样纳入本轮
if [[ -d "$REQ_DIR" ]]; then
  for f in "$REQ_DIR"/*; do
    [[ -e "$f" ]] || continue
    rid=$(basename "$f")
    [[ "$rid" =~ ^[0-9]+$ && -n "$(snap_of "$rid")" ]] || { rm -f "$f"; continue; }
    age=$(( NOW - $(stat -c %Y "$f" 2>/dev/null || echo "$NOW") ))
    (( age > 1800 )) && { rm -f "$f"; continue; }
    TODO[$rid]="relay"
  done
fi

for cid in "${!TODO[@]}"; do
  snap=$(snap_of "$cid")
  [[ -n "$snap" ]] || continue
  why="${TODO[$cid]}"
  # 回滚是「key 真的变了」，必须立刻修，不受任何退避限制
  if [[ "$why" != rollback ]]; then
    nl=$(stamp_of "$snap.needlogin"); fl=$(stamp_of "$snap.fail")
    if (( nl > 0 && NOW - nl < LOGIN_RETRY_SEC )); then continue; fi
    if (( fl > 0 && NOW - fl < FAIL_RETRY_SEC )); then continue; fi
  fi
  if [[ $DRY == 1 ]]; then
    echo "[deveco-watchdog] DRY: 待恢复 cid=$cid snap=$snap 原因=$why"
    continue
  fi
  recover "$cid" "$snap" "$why"
done

echo "[deveco-watchdog] $(date '+%F %T') check done (rollback=$(join_sp "${!ROLLBACK[@]}") token=$(join_sp "${!EVID[@]}") suspect=$(join_sp "${!SUSPECT[@]}") silent=$(join_sp "${!SILENT[@]}") todo=$(join_sp "${!TODO[@]}") ok=$(join_sp "${RECOVER_OK[@]}") needlogin=$(join_sp "${NEED_LOGIN[@]}") fail=$(join_sp "${RECOVER_FAIL[@]}"))"
exit 0