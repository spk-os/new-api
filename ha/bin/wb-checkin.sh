#!/bin/bash
# wb 渠道账号每日自动签到：每天 0 点后随机挑一个小时窗口，窗口内随机时刻自动签到，失败告警。
#
# 用法：
#   bash ha/bin/wb-checkin.sh            # cron 入口：到今天的计划时刻才执行，否则静默退出
#   bash ha/bin/wb-checkin.sh --now      # 立即签到（忽略计划时刻，失败照样告警）
#   bash ha/bin/wb-checkin.sh --check    # 只诊断：查各账号今日签到状态，不提交、不告警
#   bash ha/bin/wb-checkin.sh --plan     # 只显示今天的计划时刻（不存在则生成）
#
# 签到接口（对照 buddy-switch crates/buddy-switch-core/src/modules/checkin.rs）：
#   状态  POST {base}/v2/billing/meter/checkin-activity-status   （回退 /checkin-status）
#   提交  POST {base}/v2/billing/meter/daily-checkin             body {}
#   鉴权  Authorization: Bearer <accessToken> + X-User-Id + X-Domain
#   响应  code 0/200 成功；提交返回「已签到」/repeat 按 already 成功处理
#   base 用渠道 key 的 domain（www.workbuddy.cn）；codebuddy.cn 同接口亦通
#
# 调度：cron 每 5 分钟唤醒一次，脚本读状态文件判断是否到点。每天 0 点后首次唤醒时
#   生成今天的计划时刻 = 随机小时(0-23) + 随机分钟(0-59)，即「随机一小时窗口内的随机时刻」。
#   失败后每 30 分钟重试，最多 3 次；3 次全失败才告警，当天不再重试。
#
# 签到对象：全部 type=61 渠道（**不论启用/禁用**——签到领的是账号积分，与渠道可用性无关；
#   wb_9227 账号聊天被风控封禁但签到照常成功）。
#
# 退出码：0 成功/已签到/未到点；1 有账号签到失败（已告警）；64 参数错误
# 凭据全程不回显：只输出 HTTP 码、业务 code 与结果分类。
# 用 sh/dash 调用时自动改回 bash。
if [ -z "${BASH_VERSION:-}" ]; then exec bash "$0" "$@"; fi
set -uo pipefail

ROOT="/work/spk-os/soft/basic/new-api"
LOG_DIR="$ROOT/ha/logs"
CKLOG="$LOG_DIR/wb-checkin.log"
STATE="${WB_CHECKIN_STATE:-$LOG_DIR/wb-checkin.state.json}"

# 告警出口与 wb-watchdog.sh 同款：先入统一告警中心，失败才飞书直推兜底。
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

MAX_ATTEMPTS=3
MODE=auto
case "${1:-}" in
  --now)   MODE=now;;
  --check) MODE=check;;
  --plan)  MODE=plan;;
  -h|--help) sed -n '2,26p' "${BASH_SOURCE[0]}"; exit 0;;
  "") ;;
  *) echo "无法识别参数 '$1'（支持 --now / --check / --plan）" >&2; exit 64;;
esac

log() { printf '[wb-checkin] %s %s\n' "$(date '+%F %T')" "$*" >> "$CKLOG"; }

# 告警：标题+明细入告警中心（2xx 即止），失败回落飞书；失败回落只记日志。
alert() {
  local cid="$1" title="$2" detail="$3" atype body http stitle
  detail=$(printf '%s' "$detail" | tr -d '\000' | tr '\n\r' '  ' | tr -d '"\\' | head -c 400)
  stitle=$(printf '%s' "$title" | tr -d '\000' | tr '\n\r' '  ' | tr -d '"\\' | head -c 200)
  atype="workbuddy_checkin_failed"
  body="{\"source\":\"new-api\",\"type\":\"$atype\",\"severity\":\"warning\",\"status\":\"firing\",\"title\":\"$stitle\",\"message\":\"$detail\",\"labels\":{\"service_id\":\"new-api\",\"channel_id\":\"$cid\"},\"fingerprint\":\"new-api:$atype:ch$cid\",\"request_analysis\":false}"
  if [[ -n "$ALARM_CENTER_URL" ]]; then
    http=$(curl -sS -m 5 -o /dev/null -w '%{http_code}' -X POST "$ALARM_CENTER_URL/api/alarms/events" \
      -H "Content-Type: application/json" -d "$body" 2>/dev/null) || true
    [[ -z "$http" ]] && http=0
    if [[ "$http" == 20* ]]; then
      log "ALERT via alarm-center: $stitle"
      return 0
    fi
    log "ALERT ingest 失败 http=$http，回落飞书直推"
  fi
  if [[ -z "$WEBHOOK" ]]; then
    log "ALERT feishu webhook 未配置，直推兜底禁用: $stitle"
    return 1
  fi
  http=$(curl -sS -m 10 -o /dev/null -w '%{http_code}' -X POST "$WEBHOOK" \
    -H "Content-Type: application/json" \
    -d "{\"msg_type\":\"text\",\"content\":{\"text\":\"$stitle\n$detail\"}}" 2>/dev/null || echo 0)
  if [[ "$http" == 20* ]]; then
    log "ALERT via feishu: $stitle"; return 0
  fi
  log "ALERT 发送失败 http=$http: $stitle"
  return 1
}

# ── 主体：门控 + 签到 + 状态写回，全部在 python 内完成（只输出结果行，不回显凭据）──
SUMMARY=$(MODE="$MODE" STATE="$STATE" python3 -I - <<'PYEOF'
import json, os, random, subprocess, sys, time, urllib.error, urllib.request

MODE = os.environ['MODE']
STATE = os.environ['STATE']
PREFIX = '/v2/billing/meter'
REFRESH_PATH = '/v2/plugin/auth/token/refresh'
UA = 'CLI/2.63.2 CodeBuddy/2.63.2'
MAX_ATTEMPTS = 3
RETRY_GAP = 1800  # 失败后 30 分钟再试

def db(sql):
    return subprocess.run(['docker', 'exec', 'spk-pg-prod', 'psql', '-U', 'spk', '-d', 'new-api',
                           '-t', '-A', '-c', sql], capture_output=True, text=True).stdout.strip()

def load_state():
    try:
        with open(STATE) as f:
            return json.load(f)
    except Exception:
        return {}

def save_state(st):
    tmp = STATE + '.tmp'
    with open(tmp, 'w') as f:
        json.dump(st, f, ensure_ascii=False)
    os.replace(tmp, STATE)

def today():
    return time.strftime('%Y-%m-%d')

def now_hm():
    return time.strftime('%H:%M')

def plan_for_today(st):
    """今天还没有计划 → 随机小时 + 随机分钟（0 点后的随机一小时窗口内）。"""
    if st.get('date') != today() or not st.get('plan'):
        st = {'date': today(), 'plan': '%02d:%02d' % (random.randint(0, 23), random.randint(0, 59)),
              'attempts': 0, 'alerted': False, 'done': False}
        save_state(st)
    return st

def post(url, headers, timeout=30):
    req = urllib.request.Request(url, data=b'{}', method='POST', headers=headers)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            return r.status, json.loads(r.read())
    except urllib.error.HTTPError as e:
        try:
            return e.code, json.loads(e.read())
        except Exception:
            return e.code, {}
    except Exception as e:
        return 0, {'_err': str(e)[:120]}

def auth_headers(at, uid, domain):
    return {'Authorization': 'Bearer ' + at, 'Accept': 'application/json',
            'Content-Type': 'application/json', 'X-User-Id': uid, 'X-Domain': domain}

def refresh_token(rt, base):
    """accessToken 被拒时用 refreshToken 换新（只在本轮内存用，不写回渠道 key，
    避免与 wb-refresh.sh / wb-watchdog.sh 争写）。上游 refresh 非严格轮换，
    渠道 key 里的旧 refreshToken 仍有宽限。"""
    code, body = post(base + REFRESH_PATH,
                      {'X-Refresh-Token': rt, 'User-Agent': UA, 'Origin': base, 'Referer': base + '/'})
    if code == 200 and isinstance(body, dict) and (body.get('data') or {}).get('accessToken'):
        return body['data']['accessToken']
    return None

def checkin_one(cid, name, submit=True):
    """返回 (分类, 明细)。分类：success / already / error。submit=False 时只查状态不提交。"""
    raw = db('SELECT key FROM channels WHERE id=%d;' % cid)
    try:
        k = json.loads(raw)
    except Exception:
        return 'error', '渠道 key 解析失败'
    at, rt, uid = k.get('accessToken', ''), k.get('refreshToken', ''), k.get('uid', '')
    domain = k.get('domain') or 'www.workbuddy.cn'
    if not at or not uid:
        return 'error', '渠道 key 缺 accessToken/uid'
    base = 'https://' + domain

    def status(at_now):
        code, body = post(base + PREFIX + '/checkin-activity-status', auth_headers(at_now, uid, domain))
        if code != 200:
            code, body = post(base + PREFIX + '/checkin-status', auth_headers(at_now, uid, domain))
        return code, body

    def call(at_now, path):
        return post(base + PREFIX + path, auth_headers(at_now, uid, domain))

    code, body = status(at)
    # 401/403 或业务码 401/403 → 刷新一次重试
    biz = body.get('code') if isinstance(body, dict) else None
    if code in (401, 403) or biz in (401, 403):
        new_at = refresh_token(rt, base) if rt else None
        if not new_at:
            return 'error', 'accessToken 被拒且 refreshToken 刷新失败（HTTP=%s code=%s），需跑 wb-recover.sh' % (code, biz)
        at = new_at
        code, body = status(at)
    if code != 200 or biz not in (0, 200, None):
        msg = (body.get('msg') or body.get('message') or body.get('_err') or '') if isinstance(body, dict) else ''
        return 'error', '状态查询失败 HTTP=%s code=%s %s' % (code, biz, str(msg)[:80])
    data = body.get('data') or {}
    if data.get('today_checked_in') or data.get('todayCheckedIn'):
        return 'already', '今日已签到（streak=%s）' % data.get('streak_days')
    if not submit:
        return 'pending', '今日未签到（streak=%s daily=%s）' % (data.get('streak_days'), data.get('daily_credit'))

    code, body = call(at, '/daily-checkin')
    biz = body.get('code') if isinstance(body, dict) else None
    if code == 200 and biz in (0, 200):
        d = body.get('data') or {}
        return 'success', '签到成功 +%s（streak=%s）' % (d.get('credit') or d.get('daily_credit'), d.get('streak_days'))
    msg = (body.get('msg') or body.get('message') or body.get('_err') or '') if isinstance(body, dict) else ''
    if '已签到' in str(msg) or 'repeat' in str(msg).lower():
        return 'already', '上游判定已签到'
    return 'error', '提交失败 HTTP=%s code=%s %s' % (code, biz, str(msg)[:80])

rows = db("SELECT id, name FROM channels WHERE type=61 ORDER BY id;")
channels = [line.split('|') for line in rows.splitlines() if '|' in line]

# ── 只诊断：查状态不提交 ──
if MODE == 'check':
    for cid, name in channels:
        cls, detail = checkin_one(int(cid), name, submit=False)
        print('ROW|%s|%s|%s|%s' % (cid, name, cls, detail))
    sys.exit(0)

st = plan_for_today(load_state())
if MODE == 'plan':
    print('PLAN|%s|%s' % (st['date'], st['plan']))
    sys.exit(0)

# ── 门控（cron 入口）：未到点 / 今天已完成 / 已告警 → 静默退出 ──
if MODE == 'auto':
    if st.get('done') or st.get('alerted'):
        sys.exit(0)
    if now_hm() < st['plan']:
        sys.exit(0)
    if st.get('attempts', 0) >= MAX_ATTEMPTS:
        sys.exit(0)
    # 失败重试间隔：上次尝试后 30 分钟内不再试
    last = st.get('last_attempt', 0)
    if last and time.time() - last < RETRY_GAP:
        sys.exit(0)

st['attempts'] = st.get('attempts', 0) + 1
st['last_attempt'] = int(time.time())
failed = []
for cid, name in channels:
    cls, detail = checkin_one(int(cid), name)
    print('ROW|%s|%s|%s|%s' % (cid, name, cls, detail))
    if cls == 'error':
        failed.append((cid, name, detail))
if not failed:
    st['done'] = True
    st['alerted'] = False
    save_state(st)
    print('RESULT|ok|%d' % st['attempts'])
else:
    # 到重试上限才告警；未到上限留给下一轮 cron 重试
    if st['attempts'] >= MAX_ATTEMPTS:
        st['alerted'] = True
        save_state(st)
        print('RESULT|alert|%d' % st['attempts'])
        for cid, name, detail in failed:
            print('FAIL|%s|%s|%s' % (cid, name, detail))
    else:
        save_state(st)
        print('RESULT|retry|%d' % st['attempts'])
PYEOF
)
rc=$?

# ── 输出与告警 ──
printf '%s\n' "$SUMMARY" | while IFS='|' read -r tag f1 f2 f3 f4; do
  case "$tag" in
    ROW)  printf '   %-9s %-8s %s\n' "$f2" "$f3" "$f4"; log "$f2 (id=$f1): $f3 $f4";;
    PLAN) echo "今日（$f1）计划签到时刻：$f2";;
  esac
done
printf '%s\n' "$SUMMARY" | grep -q '^RESULT|ok'    && log "今日签到完成（尝试第 $(printf '%s' "$SUMMARY" | sed -n 's/^RESULT|ok|//p') 次）"
printf '%s\n' "$SUMMARY" | grep -q '^RESULT|retry' && log "有账号签到失败，未到重试上限，下一轮 cron（30 分钟后）重试"

if printf '%s\n' "$SUMMARY" | grep -q '^RESULT|alert'; then
  while IFS='|' read -r tag cid name detail; do
    [[ "$tag" == "FAIL" ]] || continue
    alert "$cid" "⚠ wb 渠道每日签到失败: $name (id=$cid)" \
      "连续 $MAX_ATTEMPTS 次签到失败（每次间隔 30 分钟）。$detail。排查：bash ha/bin/wb-checkin.sh --check；凭据失效跑 bash ha/bin/wb-recover.sh $cid"
  done < <(printf '%s\n' "$SUMMARY")
  echo "❌ 有账号签到失败（已告警），详见 $CKLOG"
  exit 1
fi

[[ "$MODE" == "check" ]] && exit 0
# 静默退出（未到点/已完成）时不输出，避免 cron 刷屏
printf '%s\n' "$SUMMARY" | grep -q '^ROW|' || exit 0
echo "✅ 今日签到完成"
exit 0
