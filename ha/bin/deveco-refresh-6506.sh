#!/bin/bash
# deveco 渠道 25 (DECode_6506) accessToken 定时续期 —— 薄包装，实现在 deveco-autorefresh.sh
# 账号身份：6506 = 大**** = userId 450086000000005386（与旧 9227 同一账号；
#   .deveco-9227 是旧归档，勿再用于本渠道。9226/hid843 是另一账号）。
# 凭证目录：C:\Users\Administrator\.deveco-6506（独立快照目录，与默认目录互不影响）。
#
# 为什么改成薄包装（2026-12-12 事故后）：
#   四个 cron 脚本原先各自实现「GET 整份网关 yaml → 只改本渠道 key → 整份 PUT」且
#   完全没有写锁，与 autorefresh 一起构成多写入者竞争：后写者用旧快照把先写者刚换的
#   key 覆盖回旧值，表现为「刷新日志全成功、几分钟后集体 4016」。同时同一个分支
#   （CHECK_FALSE/网络重试/账号指引）修一个漏三个。统一到 autorefresh 后只有一处实现：
#   跨渠道全局写锁 + 锁内重新 GET + 先直连上游验证再写 + 写后回读 + keymd5 指纹。
#
# 退出码沿用 autorefresh：0 已恢复 1 通用/PUT/yaml 失败 2 凭证需人工登录
#   3 隔离目录不可用 4 网络可重试 5 写后回读不一致 6 上游验证失败 75 同渠道刷新在跑
# 日志：cron 把 stderr 重定向进 ha/logs/deveco-refresh.log，故置 DEVECO_NO_CHANLOG=1
#   避免 autorefresh 再往同一份日志写一遍重复行。
set -uo pipefail
DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export DEVECO_NO_CHANLOG=1
exec bash "$DIR/deveco-autorefresh.sh" 6506