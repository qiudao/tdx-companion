#!/usr/bin/env bash
# Remote Windows (hongjing) L2 Watchlist Page-1 Capture & Pull Sync
# Usage:
#   ./tools/remote-l2-capture.sh              # deploy (if needed) + capture on remote Windows + pull to local GoogleDrive archive
#   ./tools/remote-l2-capture.sh capture      # run capture only on remote Windows (saves to C:\tdx_l2_cache)
#   ./tools/remote-l2-capture.sh pull [DATE]  # pull C:\tdx_l2_cache\<DATE>_*.csv.gz back to local Mac archive

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
HJ_CTL="${HONGJING_CTL:-$HOME/work/hongjing/bin/hongjing-ctl}"
HJ_SERVER="${HONGJING_SERVER:-wss://hongjing2.aimusic.win/ws}"
HJ_AGENT="${HONGJING_AGENT:-k@desktop-voldii2}"
REMOTE_CACHE_DIR='C:\tdx_l2_cache'

if [[ -d "$HOME/GoogleDrive/AntigravityArchive/02-Trading-and-Research/tdx_l2_cache" ]]; then
  LOCAL_CACHE_DIR="${TDX_L2_CACHE_DIR:-$HOME/GoogleDrive/AntigravityArchive/02-Trading-and-Research/tdx_l2_cache}"
else
  LOCAL_CACHE_DIR="${TDX_L2_CACHE_DIR:-$HOME/.tdx_local_data/l2_cache}"
fi

MODE="${1:-all}"
DATE_FILTER="${2:-$(date +%Y%m%d)}"

build_win64() {
  echo "==> [1/4] 编译 windows/amd64 版 tdx-agent.exe 与 tdx-cli.exe..."
  (cd "$REPO_ROOT/win-agent" && GOOS=windows GOARCH=amd64 go build -ldflags="-s -w -H=windowsgui" -o tdx-agent-amd64.exe .)
  (cd "$REPO_ROOT/tools/tdx-cli" && GOOS=windows GOARCH=amd64 go build -ldflags="-s -w" -o tdx-cli-amd64.exe .)
}

deploy_remote() {
  build_win64
  echo "==> [2/4] 推送 tdx-agent.exe 与 tdx-cli.exe 至 $HJ_AGENT..."
  "$HJ_CTL" -server "$HJ_SERVER" -name "l2-deploy" -timeout 180s -agent "$HJ_AGENT" \
    -push "$REPO_ROOT/win-agent/tdx-agent-amd64.exe" -remote 'C:\new_tdx\tdx-agent.exe'
  "$HJ_CTL" -server "$HJ_SERVER" -name "l2-deploy" -timeout 180s -agent "$HJ_AGENT" \
    -push "$REPO_ROOT/tools/tdx-cli/tdx-cli-amd64.exe" -remote 'C:\new_tdx\tdx-cli.exe'

  # Sync latest zxg.blk from local TDX VM if reachable
  if "$HOME/.local/bin/tdx-cli" health >/dev/null 2>&1; then
    TMP_ZXG="$(mktemp)"
    VM_IP="$(/usr/local/bin/prlctl list -a -f 2>/dev/null | awk '/running/ && /Windows/ {print $3; exit}')"
    if [[ -n "$VM_IP" ]] && curl -fsS "http://$VM_IP:19876/file?name=zxg.blk" -o "$TMP_ZXG"; then
      "$HJ_CTL" -server "$HJ_SERVER" -name "l2-deploy" -timeout 30s -agent "$HJ_AGENT" \
        -push "$TMP_ZXG" -remote 'C:\new_tdx\T0002\blocknew\zxg.blk'
    fi
    rm -f "$TMP_ZXG"
  fi
}

run_remote_capture() {
  echo "==> [3/4] 在远程机器 $HJ_AGENT 启动本地采集（保存目录: $REMOTE_CACHE_DIR）..."
  "$HJ_CTL" -server "$HJ_SERVER" -name "l2-run" -timeout 30s -agent "$HJ_AGENT" \
    -action win.shell.exec \
    -payload '{"cmd":"New-Item -ItemType Directory -Path C:\\tdx_l2_cache -Force | Out-Null; if (-not (Get-Process tdx-agent -EA SilentlyContinue)) { Start-Process -FilePath C:\\new_tdx\\tdx-agent.exe -WorkingDirectory C:\\new_tdx; Start-Sleep -Seconds 2 }; (Invoke-WebRequest -Uri http://127.0.0.1:19876/health -UseBasicParsing -TimeoutSec 5).Content","timeout_sec":20}'

  # Launch tdx-cli.exe l2 --zxg asynchronously on remote Windows logging to C:\tdx_l2_cache\capture.log
  "$HJ_CTL" -server "$HJ_SERVER" -name "l2-run" -timeout 20s -agent "$HJ_AGENT" \
    -action win.shell.exec \
    -payload '{"cmd":"$env:TDX_L2_CACHE_DIR=\"C:\\tdx_l2_cache\"; $env:TDX_AGENT_HOST=\"127.0.0.1\"; Start-Process -FilePath C:\\new_tdx\\tdx-cli.exe -ArgumentList \"l2\",\"--zxg\" -WorkingDirectory C:\\new_tdx -RedirectStandardOutput C:\\tdx_l2_cache\\capture.log -RedirectStandardError C:\\tdx_l2_cache\\capture.err -NoNewWindow","timeout_sec":12}'

  echo "==> 远程后台采集已启动，轮询进度（日志: C:\\tdx_l2_cache\\capture.log）..."
  while true; do
    sleep 15
    OUT="$("$HJ_CTL" -server "$HJ_SERVER" -name "l2-poll" -timeout 20s -agent "$HJ_AGENT" \
      -action win.shell.exec \
      -payload '{"cmd":"$p = Get-Process tdx-cli -EA SilentlyContinue; Write-Output (\"RUNNING=\" + ($null -ne $p)); if (Test-Path C:\\tdx_l2_cache\\capture.log) { Get-Content C:\\tdx_l2_cache\\capture.log -Tail 6 }","timeout_sec":12}' || true)"
    echo "$OUT" | python3 -c 'import sys,json; s=sys.stdin.read(); i=s.find("{"); print(json.loads(s[i:])["payload"]["stdout"].strip()) if i>=0 else print(s)' || true
    if echo "$OUT" | grep -q "RUNNING=False"; then
      echo "==> 远程采集已完成！"
      break
    fi
  done
}

pull_archives() {
  echo "==> [4/4] 从远程 $REMOTE_CACHE_DIR 增量回传 ${DATE_FILTER}_*.csv.gz 至本机 $LOCAL_CACHE_DIR ..."
  "$HJ_CTL" -server "$HJ_SERVER" -name "l2-pull" -timeout 600s -agent "$HJ_AGENT" \
    -remote "$REMOTE_CACHE_DIR" \
    -pull-pattern "${DATE_FILTER}_*.csv.gz" \
    -local-dir "$LOCAL_CACHE_DIR"
}

case "$MODE" in
  deploy)  deploy_remote ;;
  capture) run_remote_capture ;;
  pull)    pull_archives ;;
  all)
    deploy_remote
    run_remote_capture
    pull_archives
    ;;
  *)
    echo "用法: $0 [all|deploy|capture|pull] [YYYYMMDD]"
    exit 1
    ;;
esac
