#!/bin/bash
# deveco 渠道健康看门狗：静默失败 + refresh cron 失败 → 飞书告警
# 背景：2026-10-29 ch23 accessToken 过期后，上游把 4016 invalid accessToken 包在
#   HTTP 200 + SSE 流里返回，网关重试/切换/熔断/告警全链路无感知，4 笔请求静默失败
#   且误计费 ¥321（troubleshoot.md 问题 26）。refresh cron 的 ACCOUNT_MISMATCH 也只写
#   日志文件无告警出口。本脚本以 15 分钟粒度兜底检测，不用改网关代码。
# 检测 3 个信号：
#   1) 静默失败特征：consume log 中 is_stream && completion_tokens=0 && prompt>1000
#      && use_time<=2 —— 4016 空流族/流中断族的统一签名（每脚本运行都会以 GIN 200 收场）
#   2) refresh cron 失败：各 deveco-refresh*.log 的最后一行命中错误标记
#   3) cron 停摆：日志 mtime 超 13h 未更新（cron 周期 12h + 1h 容差）
# 告警：spk-os-alarm 飞书 webhook（与网关 service/token_alarm.go DefaultFeishuAlarmWebhook
#   同一地址，无签名）。同类告警 60 分钟静默，状态存 ha/logs/deveco-watchdog.<kind>.state。
# 安装：root crontab "7,22,37,52 * * * *"，日志 ha/logs/deveco-watchdog.log
# 测试：bash deveco-watchdog.sh --test  （发一条测试消息验证 webhook 可达）
set -uo pipefail

WEBHOOK="https://open.feishu.cn/open-apis/bot/v2/hook/de3f09c4-e7da-472d-b668-151ba44aa8ee"
LOG_DIR="/work/spk-os/soft/basic/new-api/ha/logs"
ALERT_INTERVAL=3600
NOW=$(date +%s)

if [[ "${1:-}" == "--test" ]]; then
  R=$(curl -sS -m 10 -X POST "$WEBHOOK" -H "Content-Type: application/json" \
    -d '{"msg_type":"text","content":{"text":"[deveco-watchdog] 测试消息\n看门狗 webhook 链路验证，请忽略"}}')
  echo "[deveco-watchdog] test send: $R"
  exit 0
fi

alert() {
  local kind="$1" title="$2" detail="$3"
  local state="$LOG_DIR/deveco-watchdog.$kind.state"
  local last=0
  [[ -f "$state" ]] && last=$(cat "$state" 2>/dev/null || echo 0)
  if (( NOW - last < ALERT_INTERVAL )); then
    echo "[deveco-watchdog] $(date '+%F %T') suppressed ($kind, 同类 60 分钟内已告警)"
    return
  fi
  # JSON 安全化：压平换行、去双引号与反斜杠
  detail=$(printf '%s' "$detail" | tr '\n' ' ' | tr -d '"\\' | head -c 400)
  local http
  http=$(curl -sS -m 10 -o /dev/null -w '%{http_code}' -X POST "$WEBHOOK" \
    -H "Content-Type: application/json" \
    -d "{\"msg_type\":\"text\",\"content\":{\"text\":\"$title\n$detail\"}}" || echo 0)
  if [[ "$http" == 20* ]]; then
    echo "$NOW" > "$state"
    echo "[deveco-watchdog] $(date '+%F %T') ALERT($kind): $title"
  else
    echo "[deveco-watchdog] $(date '+%F %T') ALERT($kind) 发送失败 http=$http: $title"
  fi
}

# ── 1) 静默失败特征（近 40 分钟窗口，覆盖 15 分钟检测周期 + 余量）──
SILENT=$(docker exec spk-pg-prod psql -U spk -d new-api -t -A -c "
  SELECT string_agg(DISTINCT channel_id::text, ',') FROM logs
  WHERE type=2 AND is_stream AND completion_tokens=0 AND prompt_tokens>1000 AND use_time<=2
    AND created_at > extract(epoch from now()) - 2400;" 2>/dev/null || true)
if [[ -n "$SILENT" ]]; then
  alert silent "⚠ deveco 渠道疑似静默失败（流式零输出）" \
    "近40分钟渠道[$SILENT]出现 completion=0 的流式请求，疑似上游把错误包在 HTTP 200 流里(如 accessToken 过期 4016)。请检查该渠道凭证：bash /work/spk-os/soft/basic/new-api/ha/bin/deveco-refresh-<id>.sh"
fi

# ── 2) refresh cron 失败（每个日志的最后一行；每次运行恰好以一行收场）──
for f in "$LOG_DIR"/deveco-refresh*.log; do
  [[ -s "$f" ]] || continue
  last=$(tail -1 "$f" 2>/dev/null || true)
  if [[ "$last" =~ ACCOUNT_MISMATCH|CHECK_FALSE|"PUT failed"|"yaml PUT failed"|"unexpected output"|"尚未登录"|"无法同步"|"补传失败" ]]; then
    alert cron "⚠ deveco refresh cron 失败: $(basename "$f")" "$last"
  fi
done

# ── 3) cron 停摆（mtime > 13h）──
for f in "$LOG_DIR"/deveco-refresh*.log; do
  [[ -f "$f" ]] || continue
  mtime=$(stat -c %Y "$f" 2>/dev/null || echo "$NOW")
  if (( NOW - mtime > 46800 )); then
    alert stale "⚠ deveco refresh 日志长时间未更新: $(basename "$f")" \
      "已 $(( (NOW - mtime) / 3600 )) 小时无新记录，cron 可能停摆（crontab -l | grep deveco）"
  fi
done

echo "[deveco-watchdog] $(date '+%F %T') check done (silent=$SILENT)"
