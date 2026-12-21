#!/usr/bin/env bash
# Deploy & apply custom Tongdaxin pads + LAN reverse bridge config to desktop-voldii2 over LAN HTTP.
# Usage:
#   ./apply-vold.sh l2-boards    # Apply 10-20 stock L2 + right LimitUp/Turnover layout (zbsc.sp) and activate
#   ./apply-vold.sh multiblock   # Regenerate custom blocks from mark.dat + 2x3 multi-block pad (bktl.sp)
#   ./apply-vold.sh bridge       # Update C:\new_tdx\bridge.txt on vold to current Mac en0 IP:19879
#   ./apply-vold.sh all          # Apply bridge + multiblock + l2-boards

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
HJ_CTL="${HONGJING_CTL:-${HOME}/work/hongjing/bin/hongjing-ctl}"
HJ_SERVER="${HONGJING_SERVER:-wss://hongjing2.aimusic.win/ws}"
HJ_AGENT="${HONGJING_AGENT:-k@desktop-voldii2}"
MODE="${1:-l2-boards}"

MAC_IP="$(ipconfig getifaddr en0 2>/dev/null || ifconfig en0 | awk '/inet / {print $2; exit}')"
if [[ -z "${MAC_IP}" ]]; then
  echo "无法获取本机 en0 局域网 IP" >&2
  exit 1
fi

TMP_DIR="$(mktemp -d)"
HTTP_PORT=19886
cleanup() {
  [[ -n "${HTTP_PID:-}" ]] && kill "${HTTP_PID}" 2>/dev/null || true
  rm -rf "${TMP_DIR}"
}
trap cleanup EXIT

# Prepare UTF-8 with BOM copies of .ps1 for Windows PowerShell 5.1
python3 - "${SCRIPT_DIR}" "${TMP_DIR}" <<'PY'
import os, sys, shutil
src, dst = sys.argv[1], sys.argv[2]
shutil.copy2(os.path.join(src, "config.json"), os.path.join(dst, "config.json"))
for name in ("setup_l2_boards.ps1", "setup_multiblock.ps1"):
    raw = open(os.path.join(src, name), "rb").read()
    if not raw.startswith(b"\xef\xbb\xbf"):
        raw = b"\xef\xbb\xbf" + raw
    open(os.path.join(dst, name), "wb").write(raw)
PY

python3 -m http.server "${HTTP_PORT}" --bind 0.0.0.0 --directory "${TMP_DIR}" >/dev/null 2>&1 &
HTTP_PID=$!
sleep 0.3

run_remote() {
  local cmd="$1"
  "${HJ_CTL}" -server "${HJ_SERVER}" -name "vold-pads" -timeout 35s -agent "${HJ_AGENT}" \
    -action win.shell.exec \
    -payload "$(python3 -c 'import json,sys; print(json.dumps({"cmd":sys.argv[1],"timeout_sec":30}))' "${cmd}")"
}

echo "==> Mac LAN IP: ${MAC_IP} | Target: ${HJ_AGENT} | Mode: ${MODE}"

case "${MODE}" in
  bridge)
    run_remote "Set-Content -Path C:\\new_tdx\\bridge.txt -Value '${MAC_IP}:19879' -Encoding ASCII; Get-Content C:\\new_tdx\\bridge.txt"
    ;;
  multiblock)
    run_remote "curl.exe -f -sS --max-time 8 -o C:\\new_tdx\\vold_pads_config.json http://${MAC_IP}:${HTTP_PORT}/config.json; curl.exe -f -sS --max-time 8 -o C:\\new_tdx\\setup_multiblock.ps1 http://${MAC_IP}:${HTTP_PORT}/setup_multiblock.ps1; powershell.exe -NoProfile -ExecutionPolicy Bypass -File C:\\new_tdx\\setup_multiblock.ps1"
    ;;
  l2-boards)
    run_remote "curl.exe -f -sS --max-time 8 -o C:\\new_tdx\\vold_pads_config.json http://${MAC_IP}:${HTTP_PORT}/config.json; curl.exe -f -sS --max-time 8 -o C:\\new_tdx\\setup_l2_boards.ps1 http://${MAC_IP}:${HTTP_PORT}/setup_l2_boards.ps1; powershell.exe -NoProfile -ExecutionPolicy Bypass -File C:\\new_tdx\\setup_l2_boards.ps1 -Activate"
    ;;
  all)
    run_remote "Set-Content -Path C:\\new_tdx\\bridge.txt -Value '${MAC_IP}:19879' -Encoding ASCII; curl.exe -f -sS --max-time 8 -o C:\\new_tdx\\vold_pads_config.json http://${MAC_IP}:${HTTP_PORT}/config.json; curl.exe -f -sS --max-time 8 -o C:\\new_tdx\\setup_multiblock.ps1 http://${MAC_IP}:${HTTP_PORT}/setup_multiblock.ps1; curl.exe -f -sS --max-time 8 -o C:\\new_tdx\\setup_l2_boards.ps1 http://${MAC_IP}:${HTTP_PORT}/setup_l2_boards.ps1; powershell.exe -NoProfile -ExecutionPolicy Bypass -File C:\\new_tdx\\setup_multiblock.ps1; powershell.exe -NoProfile -ExecutionPolicy Bypass -File C:\\new_tdx\\setup_l2_boards.ps1 -Activate"
    ;;
  *)
    echo "用法: $0 [l2-boards|multiblock|bridge|all]" >&2
    exit 1
    ;;
esac
