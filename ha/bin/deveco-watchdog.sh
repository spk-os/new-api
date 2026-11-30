#!/bin/bash
# deveco 渠道健康看门狗：凭证失效 → 先自动恢复，恢复不了才告警；refresh cron 失败 → 告警
# 背景：2026-10-29 ch23 accessToken 过期后，上游把 4016 invalid accessToken 包在
#   HTTP 200 + SSE 流里返回，网关重试/切换/熔断/告警全链路无感知，4 笔请求静默失败
#   且误计费 ¥321（troubleshoot.md 问题 26）。refresh cron 的 ACCOUNT_MISMATCH 也只写
#   日志文件无告警出口。本脚本以 15 分钟粒度兜底检测，不用改网关代码。
#
# 自动恢复（2026-11-30 用户要求：token 有问题优先用隔离目录刷新，刷不出来再告警）：
#   每轮按证据逐渠道调 deveco-autorefresh.sh，用 Windows 隔离目录 .deveco-<snap> 换
#   accessToken（直连上游验证通过才写渠道 + 网关 yaml）。
#   成功：写 "[deveco-autorefresh] <ts> ... 自动刷新成功" 到渠道日志，不告警；
#   失败：立即飞书告警（不延后下一轮），并按 autorefresh 内部退避（10 分钟起，最长 2h）。
#   渠道 → 账号快照目录的映射无法由数据库推断，只维护在 autorefresh.sh 里。
#
# 检测信号（近 40 分钟窗口，覆盖 15 分钟检测周期 + 余量；只看 channels.type=60）：
#   1) 失败类 consume log（网关为每个请求只落一行汇总日志；content 前缀「请求失败」）
#        a) 凭证类：other 里任一 error_reason 含 4016 / HTTP 401 / invalid accessToken
#        b) 其它失败：非 200 等，恢复后仍出现才算真问题
#      —— 空流签名在其它渠道（BS_qoder 空账号池、WorkBuddy 400 重试）同样成立，
#      不过滤会误报（2026-10-31 silent=40 全来自 BS_qoder）。
#      2026-11-30 修正：重试成功的请求主渠道列是**最后尝试**的渠道、首条重试是**最初**
#      尝试的渠道，4016 实际发生在最初尝试的那个渠道（id 547723: 主 23、首条重试 24），
#      所以归属渠道取重试历史首条（SQL 已取好 a1 列）；1a 直接用该渠道做恢复。
#      旧 SQL 引用了不存在的列 prompt_tokens_details，2>/dev/null 吞错致测试永远为空。
#   1') 流式异常：other 里 stream_status.end_reason ∈ timeout/scanner_error/ping_fail/
#      panic/handler_stop。client_gone（"context canceled"）= 客户端主动断开，不算。
#      不要按 completion_tokens=0 判——正常小请求、非流式成功行都是 0（24h 实测 10778
#      条成功行里 6 条无 stream_status 全是正常非流式，12 条 client_gone 是用户中断）
#   1'') 成功但重试历史含 4016（partial4016）：仅汇总展示，不触发恢复：避免成功请求
#      把刚恢复的渠道反复刷新；若该渠道确实失效，下一笔请求会以失败行命中 1a
#   2) refresh cron 失败：各 deveco-refresh*.log 的尾行命中错误标记（登录态失效、
#      账号不符、回填失败——需要人工配合的才是告警），或最近一次成功距今 > STALE_SEC
#      （连续两轮未成功）。成功行 = cron "key updated" / once "刷新成功" / autorefresh
#      "自动刷新成功"。已移除「按日志 mtime 判 cron 停摆」（2026-11-28 用户明确否定）。
# 告警：spk-os-alarm 飞书 webhook（与网关 service/token_alarm.go DefaultFeishuAlarmWebhook
#   同一地址，无签名）。同类告警 60 分钟静默，状态存 ha/logs/deveco-watchdog.<kind>.state。
# 安装：root crontab "7,22,37,52 * * * *"，日志 ha/logs/deveco-watchdog.log
# 测试：bash deveco-watchdog.sh --test  （发一条测试消息验证 webhook 可达）
#       bash deveco-watchdog.sh --dry-run （只打印本轮判定，不恢复、不告警）
set -uo pipefail

WEBHOOK="https://open.feishu.cn/open-apis/bot/v2/hook/de3f09c4-e7da-472d-b668-151ba44aa8ee"
ROOT="/work/spk-os/soft/basic/new-api"
BIN_DIR="$ROOT/ha/bin"
LOG_DIR="$ROOT/ha/logs"
AUTOREFRESH="$BIN_DIR/deveco-autorefresh.sh"
ALERT_INTERVAL=3600
STALE_SEC=$((26 * 3600))
AUTOREFRESH_BACKOFF_MIN=600      # 最小退避 10 分钟
AUTOREFRESH_BACKOFF_MAX=7200     # 最大退避 2h
AUTOREFRESH_TIMEOUT=900          # 单次恢复上限 15 分钟
REQ_DIR="$LOG_DIR/deveco-autorefresh.req"
SCAN_SEC=2400                    # 扫描窗口 40 分钟
NOW=$(date +%s)
DRY=0
[[ "${1:-}" == "--dry-run" ]] && DRY=1

if [[ "${1:-}" == "--test" ]]; then
  R=$(curl -sS -m 10 -X POST "$WEBHOOK" -H "Content-Type: application/json" \
    -d '{"msg_type":"text","content":{"text":"[deveco-watchdog] 测试消息\n看门狗 webhook 链路验证，请忽略"}}')
  echo "[deveco-watchdog] test send: $R"
  exit 0
fi

alert() {
  local kind="$1" title="$2" detail="$3"
  if [[ $DRY == 1 ]]; then
    echo "[deveco-watchdog] DRY-ALERT($kind): $title | $detail" | tr -d '\000' | tr '\n\r' '  ' | cut -c1-300
    return
  fi
  local state="$LOG_DIR/deveco-watchdog.$kind.state"
  local last=0
  [[ -f "$state" ]] && last=$(cat "$state" 2>/dev/null || echo 0)
  if (( NOW - last < ALERT_INTERVAL )); then
    echo "[deveco-watchdog] $(date '+%F %T') suppressed ($kind, 同类 60 分钟内已告警)"
    return
  fi
  # JSON 安全化：压平换行、去双引号与反斜杠；\r 必须一并压平——Windows 侧输出
  # 带 CRLF，裸 \r 是 JSON 非法控制字符，飞书直接回 400、告警发不出去且不写
  # state（2026-11-11/12/28 共 180 次「发送失败 http=400」全是这个原因）
  # 所有 NUL 一并剔除：Windows 侧被截断的输出可能夹 NUL，同样会让飞书回 400
  detail=$(printf '%s' "$detail" | tr -d '\000' | tr '\n\r' '  ' | tr -d '"\\' | head -c 400)
  local http
  http=$(curl -sS -m 10 -o /dev/null -w '%{http_code}' -X POST "$WEBHOOK" \
    -H "Content-Type: application/json" \
    -d "{\"msg_type\":\"text\",\"content\":{\"text\":\"$title\n$detail\"}}" 2>/dev/null || echo 0)
  if [[ "$http" == 20* ]]; then
    echo "$NOW" > "$state"
    echo "[deveco-watchdog] $(date '+%F %T') ALERT($kind): $title"
  else
    echo "[deveco-watchdog] $(date '+%F %T') ALERT($kind) 发送失败 http=$http: $title"
  fi
}

# ── 渠道 → 账号快照（渠道 ID 为键；与 deveco-autorefresh.sh / refresh-once.sh 一致）──
snap_of() {
  case "$1" in
    23) echo 7306;; 24) echo 3633;; 25) echo 6506;; 26) echo 9226;; *) echo "";;
  esac
}
cid_of() {
  case "$1" in 7306) echo 23;; 3633) echo 24;; 6506) echo 25;; 9226) echo 26;; *) echo "";;
  esac
}
# 拼列表：空数组→none；用 "${arr[*]:-}" 会展开成 "${arr[*]}" 字面量并被当成坏变量名
join_sp() { if (( $# == 0 )); then printf none; else local IFS=' '; printf '%s' "$*"; fi; }
has_backoff() { [[ -f "$LOG_DIR/deveco-autorefresh.lock/$1.backoff" ]]; }
backoff_ts() { cat "$LOG_DIR/deveco-autorefresh.lock/$1.backoff" 2>/dev/null || echo 0; }

# ── 1) deveco 渠道失败窗口 SQL ──
# （注意：logs.other 是 text 而不是 jsonb，只能用 substring 正则取字段；
#   PG 正则不支持带界重复 {0,N}——会直接 ERROR: invalid repetition count(s)；
#   实测（2026-11-30）以下写法会静默取空而不是报错，全部已弃用：
#     · 字面量 '{' 紧跟分组 "(...)" 被当成重复界 → invalid repetition count(s)
#     · psql 单引号串里反斜杠是字面量，'\\{' 传给 PG 仍是反斜杠+花括号
#     · substr(x, 1, strpos(x, p) - 1) 里 -1 位于分隔符字符串一个反斜杠+数字，位置被截坏
#   所以这里只取「重试历史首条 channel_id」+「整段 other」+「content 头部」，
#   其余字段（retry_count / 各条 error_reason / stream_status）全部交给 bash
#   在 raw 上按 'retry_attempts":[' 切段判定，SQL 层不再做脆弱的字符串定位）
#   channel_id 取**最初尝试**的渠道（重试历史首条），不是汇总行的 channel_id：
#   汇总行的 channel_id 是最后尝试的渠道、gateway_provider 是规划首候选，三者互不一致
#   （id 547723: channel_id=23、首条重试=24、gateway_provider=deveco3633 → 实际都是 24）。
#   只在重试历史首个对象上取，对象内字段顺序固定（channel_id 在最前），不靠位置运算
DEVE_CO_SQL="
  SELECT id,
    (regexp_match(\"other\", 'retry_attempts\":\\[\\{\"channel_id\":([0-9]+)'))[1] a1,
    channel_id, use_time, completion_tokens, is_stream,
    left(replace(content, chr(10), ' '), 40) head,
    coalesce(left(\"other\", 4000), '-') raw
  FROM logs
  WHERE type=2 AND created_at > extract(epoch from now()) - $SCAN_SEC
    AND channel_id IN (SELECT id FROM channels WHERE type = 60)"

ROWS=$(docker exec spk-pg-prod psql -U spk -d new-api -t -A -F'|' -c "$DEVE_CO_SQL" 2>&1 | tr -d '\r')
if [[ $? -ne 0 || "$ROWS" == *ERROR* ]]; then
  alert query "⚠ deveco 看门狗查询失败（静默检测失效）" "$(printf '%s' "$ROWS" | head -c 300)"
  ROWS=""
fi

declare -A CS_KEY=()   # 凭证类命中（失败行内出现 4016，需恢复；无映射也报；键 cid=<最初尝试渠道>）
declare -A SUSPECT=()  # 失败行但不是凭证类（需映射，先恢复再判）
declare -A SILENT=()   # 流式异常结束（stream_status.status=error，需映射）
declare -A PARTIAL=()  # 重试中途遇 4016 但最终成功：只记证据，不触发恢复
TOKEN_NEED=""          # 无映射的凭证类渠道号（仅告警）
# 从 other 原文里取所有 error_reason，判断是否含 401 类凭证错误（重试任一条即算）
err_is_token() {
  local raw="$1"
  [[ "$raw" == "-" || -z "$raw" ]] && return 1
  printf '%s' "$raw" | grep -aoE '"error_reason":"[^"]*"' | grep -aE '4016|HTTP 401|invalid accessToken' >/dev/null
}
# 取重试历史首条 channel_id（最初尝试的渠道），仅用于告警文案里的溯源线索
first_attempt_cid() {
  local rest="${1#*\"retry_attempts\":\[}"
  [[ "$rest" == "$1" ]] && { printf ''; return; }
  printf '%s' "$rest" | grep -aoE '^\{?"channel_id":[0-9]+' | head -1 | grep -oE '[0-9]+$'
}
# 判定规则（2026-11-30 按 logs.other 实测结构重写）：
#   · 「请求失败」前缀 = 重试耗尽的汇总失败行（顶层有 status_code/retry_count，但
#     retry_count≠0 并不代表重试成功——id 547109 失败行同样是 retry_count=4）→ 失败行
#   · 非失败行里 retry_count 只说明「曾失败过几次后成功」→ 不动作。若重试历史含 4016
#     则整账号的其它渠道可能也在抖，记 PARTIAL 证据供汇总行可见，但不触发恢复
#     （避免成功请求把刚恢复的渠道反复刷新）
#   · 无 stream_status 的非流式成功行、completion_tokens=0 的小请求都正常，不判静默
#   · 流式异常只看 stream_status.status=error（end_reason: timeout/client_gone/
#     scanner_error/eof/handler_stop/ping_fail/panic）；done 为成功
while IFS='|' read -r lid a1 cid ut ct isstr head raw; do
  [[ "$cid" =~ ^[0-9]+$ ]] || continue
  own="$cid"
  # 0) 管理页手工「模型测试」记录（content="模型测试"，sc=0）不是业务请求证据
  [[ "$head" == 模型测试* ]] && continue
  if [[ "$head" == 请求失败* ]]; then
    # 归属渠道：最初尝试的渠道（SQL 已从重试历史首条取；无重试历史则用汇总行 channel_id）
    ocid="${a1:-$own}"
    [[ "$ocid" =~ ^[0-9]+$ ]] || ocid="$own"
    if err_is_token "$raw"; then
      key="cid=$ocid"
      [[ -n "${a1:-}" && "$a1" != "$own" ]] && key+=" last=$own"
      if [[ -z "$(snap_of "$ocid")" ]]; then TOKEN_NEED+=" $key"; else CS_KEY[$key]=1; fi
    elif [[ -n "$(snap_of "$ocid")" ]]; then
      SUSPECT[$ocid]=1
    fi
    continue
  fi
  # 成功行但重试历史含 4016：证据级，不触发恢复
  if err_is_token "$raw"; then
    pcid="${a1:-$own}"
    [[ "$pcid" =~ ^[0-9]+$ ]] && PARTIAL[$pcid]=1
    continue
  fi
  # 流式异常结束：只认 end_reason=timeout（上游无响应）与 scanner_error / ping_fail /
  # panic / handler_stop（本地链路异常）。不认 client_gone（"context canceled"），
  # 那是客户端自己断开（用户中断/超时放弃），24h 实测占 error 类绝大多数，刷新 token 无意义
  if [[ "$raw" == *'"stream_status":'* ]]; then
    ss=$(printf '%s' "$raw" | grep -aoE '"stream_status":\{[^}]*\}' | head -1)
    case "$ss" in
      *'"end_reason":"timeout"'*|*'"end_reason":"scanner_error"'*|*'"end_reason":"ping_fail"'*|*'"end_reason":"panic"'*|*'"end_reason":"handler_stop"'*)
        [[ -n "$(snap_of "$own")" ]] && SILENT[$own]=1;;
    esac
  fi
done <<< "$ROWS"

# ── 2) 自动恢复 ──
RECOVER_OK=()      # 本轮已成功恢复
RECOVER_FAILED=()  # 本轮恢复失败（已发告警）
recover() {
  local cid="$1" snap="$2" why="$3" out rc start
  start=$(date +%s)
  # 超时兜底：Windows 侧 node 卡死时 15 分钟一律放弃（autorefresh 自身的 exit 75/退避
  # 文件都不写，所以这里补写一次网络类退避，避免下一轮又立刻卡住）
  out=$(timeout -k 30 "$AUTOREFRESH_TIMEOUT" bash "$AUTOREFRESH" "$snap" 2>&1)
  rc=$?
  printf '%s\n' "$out" | grep -a 'deveco-autorefresh' | tail -2 >&2
  case "$rc" in
    0) RECOVER_OK+=("$cid"); return 0;;
    75) return 0;;   # 同渠道已有刷新在跑，由那边记录结论
    124|137)
      mkdir -p "$LOG_DIR/deveco-autorefresh.lock"
      date +%s > "$LOG_DIR/deveco-autorefresh.lock/$snap.backoff"
      RECOVER_FAILED+=("$cid")
      alert recover "⚠ deveco 渠道自动恢复超时: DECode_$snap (id=$cid)" \
        "隔离目录刷新 ${AUTOREFRESH_TIMEOUT}s 未完成（Windows 端 ssh/node 卡住？），已退避至下一窗口，需人工检查 winbox"
      return 1;;
  esac
  RECOVER_FAILED+=("$cid")
  local reason
  reason=$(printf '%s\n' "$out" | grep -a '自动刷新失败' | tail -1 | cut -c1-200)
  # 本轮新发生的失败才告警；退出 75 已在上面返回，不会把上一轮结论重复报一次
  if (( $(date +%s) - start < 120 )); then
    alert recover "⚠ deveco 渠道自动恢复失败: DECode_$snap (id=$cid, rc=$rc)" \
      "隔离目录刷新未成功，需人工处理。原因: ${reason:-$out}"
  fi
}
looped() { local x; for x in "${RECOVER_FAILED[@]:-}"; do [[ "$x" == "$1" ]] && return 0; done; return 1; }

# 2a0) relay 层请求文件（可选：relay 命中 4016/401 时写 <渠道ID> 文件，见 autorefresh 头注）。
#      只对映射内渠道生效，且已完成（<30 分钟）的不重复处理——同渠道 flock 已防并发
if [[ -d "$REQ_DIR" ]]; then
  for f in "$REQ_DIR"/*; do
    [[ -e "$f" ]] || continue
    rid=$(basename "$f")
    [[ "$rid" =~ ^[0-9]+$ ]] || continue
    rsnap=$(snap_of "$rid")
    if [[ -z "$rsnap" ]]; then rm -f "$f"; continue; fi
    rage=$(( NOW - $(stat -c %Y "$f" 2>/dev/null || echo "$NOW") ))
    (( rage > 1800 )) && { echo "[deveco-watchdog] 清理陈旧请求文件 id=$rid (${rage}s)"; rm -f "$f"; continue; }
    [[ $DRY == 1 ]] && echo "[deveco-watchdog] DRY: relay 请求 id=$rid snap=$rsnap" && continue
    recover "$rid" "$rsnap" "relay"
    [[ " ${RECOVER_OK[*]:-} " == *" $rid "* ]] && CS_KEY["cid=$rid relay"]=1
  done
fi
# 2a) 凭证类命中：每次都是新的真实证据，不受退避限制；无映射直接告警
for key in "${!CS_KEY[@]}"; do
  cid=$(echo "$key" | sed -n 's/^cid=\([0-9]*\).*/\1/p')
  snap=$(snap_of "$cid")
  [[ $DRY == 1 ]] && echo "[deveco-watchdog] DRY: 凭证类命中 cid=$cid snap=$snap" && continue
  recover "$cid" "$snap" "token401"
done
if [[ -n "$TOKEN_NEED" ]]; then
  alert token "⚠ deveco 渠道凭证失效（无自动恢复映射）" \
    "近40分钟出现 4016/invalid accessToken 失败，渠道:$TOKEN_NEED 不在 autorefresh 映射内，需人工刷新"
fi
# 2b) 待定 / 静默 / 退避重试：有映射的渠道，按退避闸门
for cid in "${!SUSPECT[@]}" "${!SILENT[@]}"; do
  snap=$(snap_of "$cid")
  [[ -z "$snap" ]] && continue
  [[ " ${RECOVER_OK[*]:-} " == *" $cid "* ]] && continue
  # 静默且本窗口有凭证类证据 → 2a 已处理
  hit=0; for key in "${!CS_KEY[@]}"; do [[ "$key" == "cid=$cid"* ]] && hit=1; done
  [[ $hit == 1 ]] && continue
  ts=$(backoff_ts "$snap")
  if has_backoff "$snap"; then
    (( NOW - ts < AUTOREFRESH_BACKOFF_MAX )) && continue
  fi
  [[ $DRY == 1 ]] && echo "[deveco-watchdog] DRY: 待恢复 cid=$cid snap=$snap" && continue
  recover "$cid" "$snap" "$([[ -n "${SILENT[$cid]:-}" ]] && echo silent || echo suspect)"
done

# ── 3) 残留告警（自动恢复没兜住的才报）──
# 注意：失败汇总行在 40 分钟窗口里会一直可见，所以本轮已触发恢复（无论成败）的渠道
# 都算「已处理」，不在此重复报——恢复失败由 recover 当场告警，二者口径不重叠。
LEFT_T=""
for key in "${!CS_KEY[@]}"; do
  cid=$(printf '%s' "$key" | sed -n 's/^cid=\([0-9]*\).*/\1/p')
  snap=$(snap_of "$cid")
  [[ -z "$snap" ]] && continue
  [[ " ${RECOVER_OK[*]:-} " == *" $cid "* ]] && continue
  looped "$cid" && continue
  has_backoff "$snap" && continue
  LEFT_T+=" $cid($key)"
done
[[ -n "$LEFT_T" ]] && alert token "⚠ deveco 渠道凭证失效且自动恢复未生效" \
  "近40分钟 deveco 渠道[$LEFT_T] 出现 4016/invalid accessToken 失败。请人工检查：ssh winbox 打开 DevEco 客户端对应账号是否已登录（隔离目录 .deveco-<snap> 的登录态需由 Windows 端刷新），再执行 bash $BIN_DIR/deveco-autorefresh.sh <snap>"

LEFT_S=""
for cid in "${!SILENT[@]}" "${!SUSPECT[@]}"; do
  snap=$(snap_of "$cid")
  [[ -z "$snap" ]] && continue
  [[ " ${RECOVER_OK[*]:-} " == *" $cid "* ]] && continue
  # 2a 已恢复过的渠道（同轮恢复后又出现失败）→ 由 3)LEFT_T 口径处理，这里不重复
  hit=0; for key in "${!CS_KEY[@]}"; do [[ "$key" == "cid=$cid"* ]] && hit=1; done
  [[ $hit == 1 ]] && continue
  looped "$cid" && continue
  has_backoff "$snap" && continue
  LEFT_S+=" $cid(DECode_$snap)"
done
[[ -n "$LEFT_S" ]] && alert silent "⚠ deveco 渠道失败（非凭证类/流式超时）" \
  "近40分钟 deveco 渠道[$LEFT_S] 出现失败请求，自动恢复未生效。自动重试：bash $BIN_DIR/deveco-autorefresh.sh <snap>"

# ── 4) refresh cron 失败 ──
# 4a) 尾行命中错误标记（每次运行恰好以一行收场）。尾行可能带 CRLF、NUL 填充甚至被截成
#     二进制的 "Binary file ... matches"，先 grep -a 定位最后一条非空行，再按可读形态匹配。
#     autorefresh 的失败行同样落在渠道日志尾，已由 recover 告警覆盖，这里排除。
# 4b) 最后一次成功行距今 > STALE_SEC：覆盖连续失败（2026-10-31 12:35 渠道 24 三次网络
#     超时 exit 4，尾行不含 4a 错误标记，失败就此静默）
for f in "$LOG_DIR"/deveco-refresh*.log; do
  [[ -s "$f" ]] || continue
  last=$(grep -avP '^\x00*$' "$f" 2>/dev/null | tail -1 | tr -d '\r\000' || true)
  if [[ "$last" =~ ACCOUNT_MISMATCH|CHECK_FALSE|"PUT failed"|"yaml PUT failed"|"unexpected output"|"尚未登录"|"无法同步"|"补传失败" ]] \
     && [[ "$last" != *"自动刷新失败"* ]]; then
    alert cron "⚠ deveco refresh cron 失败: $(basename "$f")" "$last"
  fi
  # 同一日志里混有 cron 行、手动 once 行与 autorefresh 行，取「最后一次成功时间」的最大值。
  # 注意（2026-11-28 实测）：GNU grep -E 在 UTF-8 locale 下，同一模式里「ASCII 行首锚 ^
  # + 中文分支」会静默失配，所以模式只含 ASCII，中文只在最后用 grep 过滤。
  success=$( { grep -aoE '^\[[^]]+\] [0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2} key updated' "$f"
               grep -aoE '^\[deveco-once\] [0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}' "$f"
               grep -aE '^\[deveco-autorefresh\] [0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}' "$f" \
                 | grep -a '自动刷新成功' | cut -d' ' -f1-3; } 2>/dev/null \
    | grep -oE '[0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}' | sort | tail -1)
  if [[ -n "$success" && -n "$(date -d "$success" +%s 2>/dev/null)" ]]; then
    age=$(( NOW - $(date -d "$success" +%s) ))
    if (( age > STALE_SEC )); then
      alert stale "⚠ deveco 刷新连续两轮未成功（已 $(( age / 3600 )) 小时）: $(basename "$f")" "尾行: $last"
    fi
  fi
done

echo "[deveco-watchdog] $(date '+%F %T') check done (rows=$(printf '%s\n' "$ROWS" | grep -c '|') token=$(join_sp "${!CS_KEY[@]}") silent=$(join_sp "${!SILENT[@]}") suspect=$(join_sp "${!SUSPECT[@]}") partial4016=$(join_sp "${!PARTIAL[@]}") ok=$(join_sp "${RECOVER_OK[@]}") failed=$(join_sp "${RECOVER_FAILED[@]}"))"

# 解析 [[ -n "$x" ]] && cmd：循环里最后一次 [[ ]] 失败时整条循环命令返回 1 且不被 set -e
# 中断（循环本身就是命令），但**脚本最后一行**若是这种形式会以 1 退出，cron 误判失败
# 并重发告警。末尾统一 exit 0。
exit 0
