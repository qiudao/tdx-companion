#!/usr/bin/env bash
# Daily automated Level-2 逐笔委托 archiver for Tongdaxin Watchlist Page 1 (stocks & ETFs, excluding indices).
# Stores .csv.gz directly in ~/GoogleDrive/AntigravityArchive/02-Trading-and-Research/tdx_l2_cache/
set -euo pipefail

export PATH="$HOME/.local/bin:/usr/local/bin:/usr/bin:/bin:$PATH"
LOG_FILE="$HOME/Library/Logs/tdx-l2-daily.log"
mkdir -p "$(dirname "$LOG_FILE")"

log() {
  local msg="[$(date '+%Y-%m-%d %H:%M:%S')] $*"
  echo "$msg" | tee -a "$LOG_FILE"
}

# Check win-agent & Tongdaxin online status first
HEALTH_JSON="$(tdx-cli health 2>/dev/null || true)"
if ! echo "$HEALTH_JSON" | grep -q '"tdx_online": true'; then
  log "跳过归档：未检测到运行中的 Parallels Windows 通达信客户端 (tdx_online != true)。"
  exit 0
fi

log "开始执行自选股首页 L2 逐笔委托自动归档..."
if tdx-cli l2 --zxg "$@" 2>&1 | tee -a "$LOG_FILE"; then
  log "自选股首页 L2 逐笔委托归档完成。"
  osascript -e 'display notification "自选股首页股票与ETF逐笔委托已同步至 Google Drive" with title "通达信 L2 自动归档完成"' >/dev/null 2>&1 || true
else
  rc=$?
  log "归档过程中出现错误 (exit=$rc)。"
  exit $rc
fi
