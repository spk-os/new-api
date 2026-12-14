#!/bin/bash
# deveco 渠道一键恢复（用户按告警在 Windows 登录对应账号后，只需跑这一条命令）
#
# 用法：
#   bash ha/bin/deveco-recover.sh              # 恢复全部四个渠道（默认）
#   bash ha/bin/deveco-recover.sh 6506         # 只恢复指定渠道（snap / DECode_6506 / 渠道ID 25 均可）
#   bash ha/bin/deveco-recover.sh 6506 9226    # 恢复多个
#   bash ha/bin/deveco-recover.sh --check      # 只诊断不写：登录态/账号归属/key 是否被回滚
#
# 它做什么（每渠道）：
#   1) 调 deveco-autorefresh.sh：Windows 隔离目录换 accessToken → 直连上游验证 →
#      写渠道 key + 网关 yaml（跨渠道全局写锁）→ 写后回读校验。
#   2) 若隔离目录登录态失效（CHECK_FALSE / 缺文件），自动走「默认目录回退」：
#      用户在 Windows DevEco 客户端登录时，登录态只落 CLI 默认目录 .config/deveco，
#      隔离目录 .deveco-<snap> 仍是旧快照。本脚本按 userId 匹配默认目录，命中则整套
#      复制 token.enc + token.dek + keys/ 到隔离目录后重试（2026-12-12 ch26 判例）。
#   3) 汇总每渠道结果：✅ 正常 / 🔧 已恢复 / ❌ 需登录（写清登录哪个账号）。
#
# 退出码：0 全部正常或已恢复；2 有渠道需人工在 Windows 登录（含「渠道当前仍可用但续期
#   登录态已失效」——--check 会区分这两种，前者是现在就要登录，后者是下次续期才需要）；
#   1 其它失败（网络/网关）
# 凭据全程不回显：只输出长度与 md5 前 8 位。
# 用 sh/dash 调用时自动改回 bash：dash 不支持 set -o pipefail 与数组，
# 直接 `sh deveco-recover.sh` 会在第 23 行报 Illegal option -o pipefail。
if [ -z "${BASH_VERSION:-}" ]; then exec bash "$0" "$@"; fi
set -uo pipefail

ROOT="/work/spk-os/soft/basic/new-api"
BIN_DIR="$ROOT/ha/bin"
LOG_DIR="$ROOT/ha/logs"
LOCK_DIR="$LOG_DIR/deveco-autorefresh.lock"
AUTOLOG="$LOG_DIR/deveco-autorefresh.log"
AUTOREFRESH="$BIN_DIR/deveco-autorefresh.sh"
WIN_HOME="C:/Users/Administrator"
WIN_SCRIPT="$WIN_HOME/AppData/Local/Temp/deveco-get-access.js"
LOCAL_SCRIPT="$BIN_DIR/deveco-get-access.js"
DEFAULT_DIR="$WIN_HOME/.config/deveco"
SSH_OPTS=(-o ConnectTimeout=15 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 -o BatchMode=yes)

CHECK_ONLY=0
SNAPS=()
for a in "$@"; do
  case "$a" in
    --check) CHECK_ONLY=1;;
    -h|--help) sed -n '2,22p' "${BASH_SOURCE[0]}"; exit 0;;
    *)
      s=$(printf '%s' "$a" | grep -oE '[0-9]{4}' | head -1 || true)
      # 也接受渠道 ID（23/24/25/26）
      if [[ -z "$s" ]]; then
        case "$a" in 23) s=7306;; 24) s=3633;; 25) s=6506;; 26) s=9226;; esac
      fi
      if [[ -z "$s" ]]; then echo "无法识别参数 '$a'（支持 6506/7306/9226/3633、DECode_xxxx、渠道ID 23-26）" >&2; exit 64; fi
      SNAPS+=("$s");;
  esac
done
((${#SNAPS[@]} == 0)) && SNAPS=(7306 3633 6506 9226)

cid_of()   { case "$1" in 7306) echo 23;; 3633) echo 24;; 6506) echo 25;; 9226) echo 26;; esac; }
uid_of()   { case "$1" in 7306) echo 260086000075131897;; 3633) echo 10086000939986213;; 6506) echo 450086000000005386;; 9226) echo 20086000973714746;; esac; }
account_of() { case "$1" in 7306) echo "wei2****（7306）";; 3633) echo "真知棒****（3633）";; 6506) echo "大****（6506）";; 9226) echo "hid843****（9226）";; esac; }
md5() { printf '%s' "$1" | md5sum | cut -c1-8; }
log() { printf '[deveco-recover] %s %s\n' "$(date '+%F %T')" "$*" >> "$AUTOLOG"; }

db_key() { docker exec spk-pg-prod psql -U spk -d new-api -t -A -c "SELECT key FROM channels WHERE id=$1;" 2>/dev/null | tr -d '\r\n'; }

# 网关真实请求测试（admin token 单一信源＝autorefresh，不在此重复硬编码凭据）
ADMIN_HDR=$(grep -m1 '^ADMIN=' "$AUTOREFRESH" | cut -d'"' -f2)
gw_test() {
  [[ -n "$ADMIN_HDR" ]] || return 1
  curl -sS -m 90 "http://localhost:3500/api/channel/test/$1?model=deepseek-v4.1-flash" \
    -H "$ADMIN_HDR" 2>/dev/null | grep -aq '"success":true'
}

# Windows 侧执行（winbox 默认 shell 是 PowerShell，远端 exit 码恒 0，判定只看输出文本）
ssh_win() { ssh "${SSH_OPTS[@]}" winbox "$@" 2>&1 | tr -d '\r'; }

# 目录身份探测：传 expectedUserId=0 必定走 ACCOUNT_MISMATCH 分支，只输出 userId，
# 不触发 jwToken/check、不输出任何凭据。缺文件时 node 报 ENOENT。
dir_userid() {
  local out
  out=$(ssh_win "node $WIN_SCRIPT $1 0" || true)
  if printf '%s' "$out" | grep -aq 'ACCOUNT_MISMATCH'; then
    printf '%s' "$out" | grep -aoE 'actual=[0-9]+' | head -1 | cut -d= -f2
  elif printf '%s' "$out" | grep -aqE 'ENOENT|no such file'; then
    printf 'MISSING'
  else
    printf 'UNKNOWN'
  fi
}

# 隔离目录登录态是否可用：跑真实 check（成功会输出 accessToken，此处只分类不回显）
dir_state() {
  local out
  out=$(ssh_win "node $WIN_SCRIPT $1 $2" || true)
  if   printf '%s' "$out" | grep -aqE '^DgEAA[A-Za-z0-9+/=]{80,}'; then echo VALID
  elif printf '%s' "$out" | grep -aq 'ACCOUNT_MISMATCH';            then echo WRONG_ACCOUNT
  elif printf '%s' "$out" | grep -aq 'CHECK_FALSE';                 then echo EXPIRED
  elif printf '%s' "$out" | grep -aqE 'ENOENT|no such file';        then echo MISSING
  elif printf '%s' "$out" | grep -aqE 'UND_ERR_CONNECT_TIMEOUT|ETIMEDOUT|ECONNRESET|ECONNREFUSED|EAI_AGAIN'; then echo NETWORK
  else echo UNKNOWN; fi
}

# 默认目录 → 隔离目录整套复制（token.enc + token.dek + keys/）。只读默认目录，不改它。
sync_from_default() {
  local dst="$1" out
  out=$(ssh_win "Copy-Item -Force $DEFAULT_DIR\\token.enc $dst\\token.enc; Copy-Item -Force $DEFAULT_DIR\\token.dek $dst\\token.dek; Copy-Item -Recurse -Force $DEFAULT_DIR\\keys $dst\\; echo COPY_DONE" || true)
  printf '%s' "$out" | grep -aq 'COPY_DONE'
}

# Windows 辅助脚本就位（Temp 可能被清理）：每次覆盖上传，保证与仓库版本一致
if ! scp "${SSH_OPTS[@]}" "$LOCAL_SCRIPT" "winbox:$WIN_SCRIPT" >/dev/null 2>&1; then
  echo "❌ 无法连接 winbox 或上传辅助脚本失败（检查 ssh winbox 免密与网络）" >&2
  exit 1
fi

NEED_LOGIN=()
RENEW_RISK=()
OTHER_FAIL=()
OK_LIST=()
echo "=== deveco 渠道一键恢复 $(date '+%F %T')$([[ $CHECK_ONLY == 1 ]] && echo '（--check 只诊断）') ==="

for snap in "${SNAPS[@]}"; do
  cid=$(cid_of "$snap"); uid=$(uid_of "$snap"); acct=$(account_of "$snap")
  win_dir="$WIN_HOME/.deveco-$snap"
  printf '\n── DECode_%s（渠道 %s，账号 %s）\n' "$snap" "$cid" "$acct"

  if [[ $CHECK_ONLY == 1 ]]; then
    st=$(dir_state "$win_dir" "$uid")
    dk=$(db_key "$cid")
    want=$(awk '{print $1}' "$LOCK_DIR/$snap.keymd5" 2>/dev/null || true)
    got=$(md5 "$dk")
    printf '   隔离目录登录态: %s\n' "$st"
    printf '   渠道 key md5: %s' "$got"
    if [[ -n "$want" && "$want" != "$got" ]]; then
      printf '  ⚠ 与上次换发指纹 %s 不一致 → key 已被外部写入者回滚（管理页整份保存旧 yaml）\n' "$want"
    elif [[ -n "$want" ]]; then
      printf '  （与上次换发指纹一致）\n'
    else
      printf '  （尚无换发指纹记录，下次自动续期后建立）\n'
    fi
    case "$st" in
      VALID) OK_LIST+=("$snap");;
      EXPIRED|MISSING)
        # 登录态失效 ≠ 渠道不可用：已换发的 accessToken 有自己的 TTL，仍可能在正常服务。
        # 只有网关真实请求也失败才是「现在就必须登录」，否则是「下次自动续期会失败」。
        if gw_test "$cid"; then
          printf '   渠道当前 key 仍可用（网关真实请求通过），但下次自动续期会失败\n'
          RENEW_RISK+=("$snap")
        else
          printf '   渠道当前已不可用（网关真实请求失败）\n'
          NEED_LOGIN+=("$snap")
        fi;;
      *) OTHER_FAIL+=("$snap");;
    esac
    continue
  fi

  out=$(bash "$AUTOREFRESH" "$snap" 2>&1); rc=$?
  if [[ $rc == 0 ]]; then
    printf '   🔧 已恢复：%s\n' "$(printf '%s' "$out" | grep -a '自动刷新成功' | tail -1 | sed 's/.*自动刷新成功：//' | cut -c1-120)"
    OK_LIST+=("$snap"); log "一键恢复 DECode_$snap 成功"; continue
  fi
  if [[ $rc == 75 ]]; then
    printf '   ⏳ 该渠道已有刷新在跑，稍后重跑本脚本即可\n'; OTHER_FAIL+=("$snap"); continue
  fi
  if [[ $rc != 2 && $rc != 3 ]]; then
    printf '   ⚠ 非凭证类失败（rc=%s，网络/网关/上游），稍后重跑：%s\n' "$rc" \
      "$(printf '%s' "$out" | grep -a '自动刷新失败' | tail -1 | sed 's/.*自动刷新失败：//' | cut -c1-140)"
    OTHER_FAIL+=("$snap"); log "一键恢复 DECode_$snap 非凭证失败 rc=$rc"; continue
  fi

  # 凭证类失败 → 默认目录回退（用户刚在客户端登录的账号只落默认目录）
  printf '   隔离目录登录态失效，检查默认目录是否已登录本账号…\n'
  duid=$(dir_userid "$DEFAULT_DIR")
  if [[ "$duid" == "$uid" ]]; then
    if sync_from_default "$win_dir"; then
      printf '   默认目录已是本账号，登录态整套同步到隔离目录，重试…\n'
      log "DECode_$snap 默认目录登录态同步到隔离目录（userId=$uid）"
      out=$(bash "$AUTOREFRESH" "$snap" 2>&1); rc=$?
      if [[ $rc == 0 ]]; then
        printf '   🔧 已恢复（默认目录登录态同步后）：%s\n' \
          "$(printf '%s' "$out" | grep -a '自动刷新成功' | tail -1 | sed 's/.*自动刷新成功：//' | cut -c1-120)"
        OK_LIST+=("$snap"); continue
      fi
    fi
  fi
  printf '   ❌ 需登录：默认目录当前账号 userId=%s，不是本渠道账号\n' "${duid:-未知}"
  NEED_LOGIN+=("$snap"); log "一键恢复 DECode_$snap 需人工登录 $acct"
done

echo
echo "=== 汇总 ==="
((${#OK_LIST[@]}))     && echo "✅ 正常/已恢复: ${OK_LIST[*]}"
((${#OTHER_FAIL[@]}))  && echo "⚠ 可重试（网络/网关/并发）: ${OTHER_FAIL[*]} —— 稍后重跑 bash ha/bin/deveco-recover.sh"
if ((${#RENEW_RISK[@]})); then
  echo "⚠ 续期登录态已失效，但渠道当前仍可用（下次自动续期会失败，届时才需登录）："
  for s in "${RENEW_RISK[@]}"; do echo "   - $(account_of "$s")"; done
fi
if ((${#NEED_LOGIN[@]})); then
  echo "❌ 必须在 Windows 上登录以下账号（DevEco 客户端 → 浏览器先退出其它华为账号 → 登录）："
  for s in "${NEED_LOGIN[@]}"; do echo "   - $(account_of "$s")"; done
  echo "   登录完成后直接重跑：bash ha/bin/deveco-recover.sh"
  exit 2
fi
(( ${#RENEW_RISK[@]} )) && exit 2
((${#OTHER_FAIL[@]})) && exit 1
exit 0