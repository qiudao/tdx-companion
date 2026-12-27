#!/usr/bin/env bash
# Deploy & apply Parallels Windows Tongdaxin "板块同列" (.005 / bktl.sp) layout & managed custom blocks.
# Usage:
#   ./apply-vm.sh              # Push config.json + setup_bktl.ps1 to running Parallels Windows VM and relaunch TdxW
#   ./apply-vm.sh --no-launch  # Write blocknew.cfg + *.blk + bktl.sp without relaunching TdxW

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
PRLCTL="/usr/local/bin/prlctl"
EXTRA_PS_ARGS=""
if [[ "${1:-}" == "--no-launch" ]]; then
  EXTRA_PS_ARGS="-NoRelaunch"
fi

VM_UUID="${TDX_VM_UUID:-$("${PRLCTL}" list -a -f | awk '/running/ && /Windows/ {print $1; exit}')}"
if [[ -z "${VM_UUID}" ]]; then
  echo "未找到运行中的 Parallels Windows 虚拟机" >&2
  exit 1
fi

MAC_IP="$(ipconfig getifaddr en0 2>/dev/null || ifconfig | awk '/inet 192\.168\./{print $2; exit}')"
if [[ -z "${MAC_IP}" ]]; then
  echo "无法获取本机局域网 IP" >&2
  exit 1
fi

TMP_DIR="$(mktemp -d)"
HTTP_PORT=19888
cleanup() {
  [[ -n "${HTTP_PID:-}" ]] && kill "${HTTP_PID}" 2>/dev/null || true
  rm -rf "${TMP_DIR}"
}
trap cleanup EXIT

# Prepare UTF-8 with BOM copy of setup_bktl.ps1 for Windows PowerShell 5.1
python3 - "${SCRIPT_DIR}" "${TMP_DIR}" <<'PY'
import os, sys, shutil
src, dst = sys.argv[1], sys.argv[2]
shutil.copy2(os.path.join(src, "config.json"), os.path.join(dst, "config.json"))
raw = open(os.path.join(src, "setup_bktl.ps1"), "rb").read()
if not raw.startswith(b"\xef\xbb\xbf"):
    raw = b"\xef\xbb\xbf" + raw
open(os.path.join(dst, "setup_bktl.ps1"), "wb").write(raw)
PY

python3 -m http.server "${HTTP_PORT}" --bind 0.0.0.0 --directory "${TMP_DIR}" >/dev/null 2>&1 &
HTTP_PID=$!
sleep 0.3

echo "==> Mac IP: ${MAC_IP} | Parallels VM: ${VM_UUID}"
"${PRLCTL}" exec "${VM_UUID}" --current-user cmd.exe /c \
  "curl.exe -f -sS --max-time 8 -o C:\new_tdx\vm_pads_config.json http://${MAC_IP}:${HTTP_PORT}/config.json && curl.exe -f -sS --max-time 8 -o C:\new_tdx\setup_bktl.ps1 http://${MAC_IP}:${HTTP_PORT}/setup_bktl.ps1 && powershell.exe -NoProfile -ExecutionPolicy Bypass -File C:\new_tdx\setup_bktl.ps1 ${EXTRA_PS_ARGS} && del /q C:\new_tdx\setup_bktl.ps1"
