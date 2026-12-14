#!/usr/bin/env bash
# Self-healing daily Level-2 archiver supervisor for Tongdaxin Watchlist Page 1 (stocks & ETFs, excluding indices).
# Features:
#   1. Zero-disturb pre-check: exits in <1s without touching Tongdaxin if all targets are already 100% archived.
#   2. Single-instance PID mutex + stale-hang watchdog: prevents overlapping runs from fighting over UI focus,
#      while automatically killing & taking over if a prior run froze for >8 minutes.
#   3. Mid-way fault recovery: calls win-agent /recover-tdx to dismiss unexpected #32770 popups, auto-relaunch
#      TdxW.exe if closed/crashed, and wait if the user manually restarts Tongdaxin mid-batch.
#   4. 3-round convergence retry: automatically sweeps up any stock interrupted by mouse clicks or delayed zst_cache .img downloads.
set -euo pipefail

export PATH="$HOME/.local/bin:/usr/local/bin:/usr/bin:/bin:$PATH"
LOG_FILE="$HOME/Library/Logs/tdx-l2-daily.log"
LOCK_FILE="/tmp/tdx-l2-daily.lock"
STALE_SEC=480   # 8 minutes without log progress => treat prior run as hung
MAX_ROUNDS=3
mkdir -p "$(dirname "$LOG_FILE")"

log() {
  local msg="[$(date '+%Y-%m-%d %H:%M:%S')] $*"
  echo "$msg" | tee -a "$LOG_FILE"
}

notify() {
  local title="$1"
  local body="$2"
  osascript -e "display notification \"${body}\" with title \"${title}\"" >/dev/null 2>&1 || true
}

# 1. Single-instance lock with stale-hang watchdog
if [[ -f "$LOCK_FILE" ]]; then
  OLD_PID="$(cat "$LOCK_FILE" 2>/dev/null || true)"
  if [[ -n "$OLD_PID" ]] && kill -0 "$OLD_PID" 2>/dev/null; then
    NOW_TS="$(date +%s)"
    LOG_MTIME="$(stat -f %m "$LOG_FILE" 2>/dev/null || echo "$NOW_TS")"
    IDLE_SEC=$(( NOW_TS - LOG_MTIME ))
    if (( IDLE_SEC < STALE_SEC )); then
      log "跳过触发：已有归档进程正在正常推进 (PID=$OLD_PID, 最近活动 ${IDLE_SEC}s 前)。"
      exit 0
    fi
    log "⚠️ 看门狗告警：旧归档进程 (PID=$OLD_PID) 已停滞 ${IDLE_SEC}s，自动清理并接管断点续传..."
    pkill -9 -P "$OLD_PID" 2>/dev/null || true
    kill -9 "$OLD_PID" 2>/dev/null || true
    pkill -9 -f "tdx-cli l2 --zxg" 2>/dev/null || true
    sleep 1
  fi
fi

echo "$$" > "$LOCK_FILE"
cleanup() {
  if [[ -f "$LOCK_FILE" ]] && [[ "$(cat "$LOCK_FILE" 2>/dev/null || true)" == "$$" ]]; then
    rm -f "$LOCK_FILE"
  fi
}
trap cleanup EXIT INT TERM

# Helper: count remaining pending items via local/fast --dry-run (-1 if VM/agent offline)
check_pending_count() {
  local out
  out="$(tdx-cli l2 --zxg --dry-run "$@" 2>/dev/null || true)"
  if [[ -z "$out" ]]; then
    echo "-1"
    return
  fi
  local pend
  pend="$(echo "$out" | sed -n 's/.*待拉取\/补齐=\([0-9][0-9]*\) 只.*/\1/p' | tail -n 1)"
  if [[ -z "$pend" ]]; then
    echo "-1"
  else
    echo "$pend"
  fi
}

recover_and_verify_tdx() {
  local vm_ip
  vm_ip="$(/usr/local/bin/prlctl list -a -f 2>/dev/null | awk '/running/ {for(i=1;i<=NF;i++) if ($i ~ /^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$/) {print $i; exit}}' || true)"
  if [[ -z "$vm_ip" ]]; then
    return 1
  fi
  # Ask win-agent to close modal popups, relaunch TdxW.exe if crashed, and enter min chart view
  curl -s -m 35 "http://${vm_ip}:19876/recover-tdx?relaunch=1" >/dev/null 2>&1 || true
  local health
  health="$(tdx-cli health 2>/dev/null || true)"
  if echo "$health" | grep -q '"tdx_online": true'; then
    return 0
  fi
  return 1
}

# 2. Fast zero-disturb pre-check (if user hasn't passed --force)
HAS_FORCE=0
for arg in "$@"; do
  if [[ "$arg" == "--force" || "$arg" == "-force" ]]; then
    HAS_FORCE=1
  fi
done

if (( HAS_FORCE == 0 )); then
  INIT_PEND="$(check_pending_count "$@")"
  if [[ "$INIT_PEND" == "0" ]]; then
    log "巡检通过：今日自选股首页全部标的已 100% 满表归档，无需重复操作。"
    exit 0
  fi
fi

# 3. Verify VM & Tongdaxin (with auto-recover / relaunch attempt)
if ! recover_and_verify_tdx; then
  log "跳过归档：Parallels Windows 虚拟机未运行或通达信未能上线。"
  exit 0
fi

# 4. Multi-round self-healing convergence loop (up to MAX_ROUNDS)
FINAL_PEND="-1"
for (( round=1; round<=MAX_ROUNDS; round++ )); do
  log ">>> 开始第 ${round}/${MAX_ROUNDS} 轮自选股首页 L2 自动归档..."
  if (( round > 1 )); then
    # Wait up to 45s in case user is mid-restart of Tongdaxin, then auto-recover UI state
    for (( w=1; w<=3; w++ )); do
      if recover_and_verify_tdx; then
        break
      fi
      log "   等待通达信恢复在线 (${w}/3)..."
      sleep 15
    done
  fi

  tdx-cli l2 --zxg "$@" 2>&1 | tee -a "$LOG_FILE" || log "⚠️ 第 ${round} 轮执行返回非零状态，准备校验缺口..."

  FINAL_PEND="$(check_pending_count "$@")"
  if [[ "$FINAL_PEND" == "0" ]]; then
    log "✅ 自选股首页 L2 归档 100% 满表收敛完成（共执行 ${round} 轮，待补齐=0）。"
    notify "通达信 L2 自动归档完成" "自选股首页全部股票与 ETF 四表已 100% 同步至 Google Drive"
    exit 0
  fi

  if (( round < MAX_ROUNDS )); then
    log "🔄 第 ${round} 轮后仍有 ${FINAL_PEND} 只标的待补齐（可能中途切窗或超盘文件延迟落盘），15s 后自动自愈补抓..."
    sleep 15
  fi
done

log "⚠️ 已完成 ${MAX_ROUNDS} 轮归档，仍有 ${FINAL_PEND} 只标的待补齐（将在下一兜底窗口继续自动补齐）。"
notify "通达信 L2 归档部分完成" "剩余 ${FINAL_PEND} 只待下一巡检窗口自动补齐"
exit 0
