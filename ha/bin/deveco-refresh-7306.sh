#!/bin/bash
# deveco 渠道 23 (DECode_7306) accessToken 定时续期 —— 薄包装，实现在 deveco-autorefresh.sh
# 账号身份：7306 = wei2**** = userId 260086000075131897。
# 凭证目录：C:\Users\Administrator\.deveco-7306（独立快照目录，与默认目录互不影响）。
#
# 为什么改成薄包装（2026-12-12 事故后）：四个 cron 脚本原先各自「GET 整份网关 yaml →
#   改本渠道 key → 整份 PUT」且无写锁，与 autorefresh 构成多写入者竞争，后写者的旧快照
#   会把先写者刚换的 key 覆盖回旧值（日志全成功、几分钟后集体 4016）；同一分支修一个漏
#   三个。统一到 autorefresh：跨渠道全局写锁 + 锁内重新 GET + 先验证再写 + 写后回读 +
#   keymd5 指纹（供看门狗识别外部回滚）。
#
# 退出码沿用 autorefresh：0 已恢复 1 通用/PUT/yaml 失败 2 凭证需人工登录
#   3 隔离目录不可用 4 网络可重试 5 写后回读不一致 6 上游验证失败 75 同渠道刷新在跑
# 日志：cron 把 stderr 重定向进 ha/logs/deveco-refresh-7306.log，故置 DEVECO_NO_CHANLOG=1
#   避免重复行。
set -uo pipefail
DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export DEVECO_NO_CHANLOG=1
exec bash "$DIR/deveco-autorefresh.sh" 7306