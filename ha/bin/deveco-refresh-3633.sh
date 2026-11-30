#!/bin/bash
# deveco 渠道 24 (DECode_3633) accessToken 自动续期
# 账号身份：3633 = 真知棒**** = userId 10086000939986213（2026-10-28 解 jwt 确认）
# 背景：渠道 24 原存 jwtToken（1572 字符，服务器侧 token.go 自动续期），2026-10-28 其 jwtToken
#       刷新被华为拒绝 → 进入 cooldown，所有打到 ch24 的请求在 setup header 阶段直接 500：
#         "setup request header failed: deveco auth: deveco token refresh recently failed, in cooldown"
#       迁移为 accessToken 模式（与 ch23/25/26 一致）：Windows 侧重新登录后换出 accessToken 回填。
#       accessToken 无绑定（约 24h 有效），jwtToken 被风控绑定登录环境（仅 Windows+node 可过
#       jwToken/check），故经 ssh winbox 在 Windows 端换出。
# 凭证目录：C:\Users\Administrator\.deveco-3633（2026-10-28 从 CLI 默认目录 .config\deveco 快照）
#       ⚠ 注意：.config\deveco 是"默认登录位"，会被后续登录的其他华为账号覆盖。3633 已快照到
#       独立目录，脚本只读 .deveco-3633，不受默认目录后续登录影响。
#       若该目录凭证过期，需在 Windows 端登录 3633 账号（真知棒****）后重新快照到 .deveco-3633。
# 依赖：root 免密 ssh winbox；winbox:Temp/deveco-get-access.js（与 ha/bin/deveco-get-access.js 同步，
#       Windows Temp 目录可能被清理丢失，脚本自动检测并重新 scp）
# 注意：
#   1. PUT /api/channel/ 的 body 不得含 status 字段（UpdateChannel 校验拒绝），只传 id+key。
#   2. 网关 SaveConfig/config-sync 会用 yaml 的 key 覆盖渠道 key（正向同步），因此新 token
#      必须同时回写网关 yaml（DECode_3633 块），否则下次配置保存会把渠道 key 回写成旧 token。
set -euo pipefail

ADMIN="Authorization: Bearer 99da79052d7de01cc6ef74b968568bdf"
API="http://localhost:3500/api/channel/"
CFG_API="http://localhost:3500/api/admin/gateway/config"
LOCAL_SCRIPT="/work/spk-os/soft/basic/new-api/ha/bin/deveco-get-access.js"
WIN_SCRIPT="C:/Users/Administrator/AppData/Local/Temp/deveco-get-access.js"
WIN_CONFIG_DIR="C:/Users/Administrator/.deveco-3633"
PROVIDER_NAME="DECode_3633"
CHANNEL_ID=24
EXPECTED_USER_ID="10086000939986213"

# Windows Temp 下的脚本可能被清理丢失（2026-10-24 实际发生过），先检测再自动补传
if ! ssh -o ConnectTimeout=15 -o BatchMode=yes winbox "node -e \"require('fs').accessSync(process.argv[1])\" $WIN_SCRIPT" 2>/dev/null; then
  scp -o ConnectTimeout=15 -o BatchMode=yes "$LOCAL_SCRIPT" "winbox:$WIN_SCRIPT" || {
    echo "[deveco-refresh-3633] 无法同步 $WIN_SCRIPT 到 winbox" >&2
    exit 4
  }
fi

# 华为 jwToken/check 端点偶发连接超时（2026-10-31 6506 cron 曾因此被误报成
# "尚未登录"）：网络类失败重试 3 次，仍失败按网络问题退出而非误报凭证丢失。
# 注意须对 ssh 的完整输出分类——Node 报错堆栈末行是 "Node.js vX.Y.Z"，
# tail -1 后不再含 UND_ERR_CONNECT_TIMEOUT 字样
RAW=""
NET_FAIL=0
for i in 1 2 3; do
  RAW=$(ssh -o ConnectTimeout=15 -o BatchMode=yes winbox "node $WIN_SCRIPT $WIN_CONFIG_DIR $EXPECTED_USER_ID" 2>&1 || true)
  if [[ "$RAW" == *UND_ERR_CONNECT_TIMEOUT* || "$RAW" == *ETIMEDOUT* || "$RAW" == *ECONNRESET* || "$RAW" == *ECONNREFUSED* ]]; then
    NET_FAIL=1
    echo "[deveco-refresh-3633] check 端点网络超时（$i/3），10s 后重试…" >&2
    sleep 10
    continue
  fi
  NET_FAIL=0
  break
done
if [[ $NET_FAIL == 1 ]]; then
  echo "[deveco-refresh-3633] check 端点连续网络超时（UND_ERR_CONNECT_TIMEOUT 等），非凭证问题，下轮 cron 自动重试" >&2
  exit 4
fi
AT=$(printf '%s\n' "$RAW" | tail -1)
# 目录未登录/不存在（node 读 token.dek 崩溃）或账号不符时的兜底提示
if [[ -z "$AT" || "$AT" == *ENOENT* || "$AT" == *"no such file"* || "$AT" == Node.js* ]]; then
  echo "[deveco-refresh-3633] 凭证目录 $WIN_CONFIG_DIR 尚未登录（Windows 端：登录真知棒****账号后重新快照到该目录）" >&2
  exit 3
fi
# 隔离目录里的 jwtToken 过期/被吊销时，check 端点首行是 CHECK_FALSE，随后
# Node 退出崩溃；tail -1 只剩断言行，会被下面误判成 "unexpected output"。
# 这是需要人工在 Windows 端重新登录的信号，单独给出可执行的提示。
if [[ "$RAW" == *CHECK_FALSE* ]]; then
  echo "[deveco-refresh-3633] CHECK_FALSE：凭证目录 $WIN_CONFIG_DIR 登录态已失效（jwToken/check 不通过），渠道现用 accessToken 随时可能失效。需在 Windows 端 PowerShell 执行：\$env:DEVECO_CONFIG_DIR='$WIN_CONFIG_DIR'; deveco login（浏览器先退出其它华为账号，再用 3633 账号登录）" >&2
  exit 3
fi
if [[ "$AT" == ACCOUNT_MISMATCH* ]]; then
  echo "[deveco-refresh-3633] $AT (目录已被其他账号覆盖，请在 Windows 端重新登录 3633 账号并快照)" >&2
  exit 2
fi
if [[ ! "$AT" =~ ^DgEAA ]] || [[ ${#AT} -lt 100 ]]; then
  echo "[deveco-refresh-3633] unexpected output: $AT" >&2
  exit 1
fi

HTTP_CODE=$(curl -sS -o /tmp/deveco-refresh-3633-resp.json -w '%{http_code}' -X PUT "$API" \
  -H "$ADMIN" -H "Content-Type: application/json" \
  -d "{\"id\":$CHANNEL_ID,\"key\":\"$AT\"}")
if [[ "$HTTP_CODE" != "200" ]]; then
  echo "[deveco-refresh-3633] PUT failed HTTP $HTTP_CODE: $(cat /tmp/deveco-refresh-3633-resp.json)" >&2
  exit 1
fi

# 回写网关 yaml（防止下次 config 保存用旧 key 覆盖渠道）
curl -sS "$CFG_API" -H "$ADMIN" -o /tmp/deveco-refresh-3633-cfg.json
NEW_YAML=$(PROVIDER="$PROVIDER_NAME" NEWKEY="$AT" python3 - << 'PYEOF'
import json, os
cfg = json.load(open('/tmp/deveco-refresh-3633-cfg.json'))
yaml_str = cfg.get('data', cfg)['yaml']
name, key = os.environ['PROVIDER'], os.environ['NEWKEY']
i = yaml_str.find('name: ' + name)
assert i > 0, f"provider {name} not in yaml"
j = yaml_str.find('\n    key: ', i)
assert j > 0 and j - i < 400, "key line not near provider block"
end = yaml_str.find('\n', j + 1)
yaml_str = yaml_str[:j] + '\n    key: ' + key + yaml_str[end:]
print(json.dumps({"yaml": yaml_str}, ensure_ascii=False))
PYEOF
)
HTTP2=$(curl -sS -o /tmp/deveco-refresh-3633-cfg-resp.json -w '%{http_code}' -X PUT "$CFG_API" \
  -H "$ADMIN" -H "Content-Type: application/json" -d "$NEW_YAML")
if [[ "$HTTP2" != "200" ]]; then
  echo "[deveco-refresh-3633] yaml PUT failed HTTP $HTTP2: $(head -c 300 /tmp/deveco-refresh-3633-cfg-resp.json)" >&2
  exit 1
fi

# 同步等待 SYNC_FREQUENCY 后测试
sleep 12
TEST=$(curl -sS -m 90 "http://localhost:3500/api/channel/test/$CHANNEL_ID?model=hw_glm-5.3" -H "$ADMIN")
echo "[deveco-refresh-3633] $(date '+%F %T') key updated (len=${#AT}, yaml synced), test: $TEST"
