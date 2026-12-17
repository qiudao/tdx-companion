#!/usr/bin/env bash
# Remote Windows (hongjing) L2 Watchlist Page-1 Capture & Pull Sync
# Usage:
#   ./tools/remote-l2-capture.sh              # deploy + capture on remote Windows + pull to local GoogleDrive archive
#   ./tools/remote-l2-capture.sh capture      # run capture only on remote Windows (saves to C:\tdx_l2_cache)
#   ./tools/remote-l2-capture.sh pull [DATE]  # pull C:\tdx_l2_cache\<DATE>_*.csv.gz back to local Mac archive

set -euo pipefail

SCRIPT_REAL="$(python3 -c 'import os,sys; print(os.path.realpath(sys.argv[1]))' "$0")"
REPO_ROOT="$(cd "$(dirname "${SCRIPT_REAL}")/.." && pwd)"
HJ_CTL="${HONGJING_CTL:-${HOME}/work/hongjing/bin/hongjing-ctl}"
HJ_SERVER="${HONGJING_SERVER:-wss://hongjing2.aimusic.win/ws}"
HJ_AGENT="${HONGJING_AGENT:-k@desktop-voldii2}"
REMOTE_CACHE_DIR='C:\tdx_l2_cache'

if [[ -d "${HOME}/GoogleDrive/AntigravityArchive/02-Trading-and-Research/tdx_l2_cache" ]]; then
  LOCAL_CACHE_DIR="${TDX_L2_CACHE_DIR:-${HOME}/GoogleDrive/AntigravityArchive/02-Trading-and-Research/tdx_l2_cache}"
else
  LOCAL_CACHE_DIR="${TDX_L2_CACHE_DIR:-${HOME}/.tdx_local_data/l2_cache}"
fi

MODE="${1:-all}"
DATE_FILTER="${2:-$(date +%Y%m%d)}"

build_win64() {
  echo "==> 编译 windows/amd64 版 tdx-agent.exe 与 tdx-cli.exe..."
  (cd "${REPO_ROOT}/win-agent" && GOOS=windows GOARCH=amd64 go build -ldflags="-s -w -H=windowsgui" -o tdx-agent-amd64.exe .)
  (cd "${REPO_ROOT}/tools/tdx-cli" && GOOS=windows GOARCH=amd64 go build -ldflags="-s -w" -o tdx-cli-amd64.exe .)
}

deploy_remote() {
  REL_BASE="https://file.aimusic.win/gemma"
  echo "==> [1/3] 从 CDN (${REL_BASE}) 下发采集组件至 ${HJ_AGENT}..."
  "${HJ_CTL}" -server "${HJ_SERVER}" -name "l2-deploy" -timeout 90s -agent "${HJ_AGENT}" \
    -action win.shell.exec \
    -payload "{\"cmd\":\"Stop-Process -Name tdx-agent -Force -EA SilentlyContinue; curl.exe -L -f -sS --max-time 60 -o C:\\\\new_tdx\\\\tdx-agent.exe ${REL_BASE}/tdx-agent-amd64.exe; curl.exe -L -f -sS --max-time 60 -o C:\\\\new_tdx\\\\tdx-cli.exe ${REL_BASE}/tdx-cli-amd64.exe; Get-Item C:\\\\new_tdx\\\\tdx-agent.exe,C:\\\\new_tdx\\\\tdx-cli.exe | Select-Object Name,Length\",\"timeout_sec\":80}"

  # Sync latest zxg.blk from local TDX VM if reachable
  if "${HOME}/.local/bin/tdx-cli" health >/dev/null 2>&1; then
    TMP_ZXG="$(mktemp)"
    VM_IP="$(/usr/local/bin/prlctl list -a -f 2>/dev/null | awk '/running/ && /Windows/ {print $3; exit}')"
    if [[ -n "${VM_IP}" ]] && curl -fsS "http://${VM_IP}:19876/file?name=zxg.blk" -o "${TMP_ZXG}"; then
      "${HJ_CTL}" -server "${HJ_SERVER}" -name "l2-deploy" -timeout 30s -agent "${HJ_AGENT}" \
        -push "${TMP_ZXG}" -remote 'C:\new_tdx\T0002\blocknew\zxg.blk'
    fi
    rm -f "${TMP_ZXG}"
  fi
}

run_remote_capture() {
  echo "==> [2/3] 在远程机器 ${HJ_AGENT} 启动本地采集 (保存目录: ${REMOTE_CACHE_DIR})..."
  "${HJ_CTL}" -server "${HJ_SERVER}" -name "l2-run" -timeout 30s -agent "${HJ_AGENT}" \
    -action win.shell.exec \
    -payload '{"cmd":"New-Item -ItemType Directory -Path C:\\tdx_l2_cache -Force | Out-Null; if (-not (Get-Process tdx-agent -EA SilentlyContinue)) { Start-Process -FilePath C:\\new_tdx\\tdx-agent.exe -WorkingDirectory C:\\new_tdx; Start-Sleep -Seconds 2 }; (Invoke-WebRequest -Uri http://127.0.0.1:19876/health -UseBasicParsing -TimeoutSec 5).Content","timeout_sec":20}'

  # Launch tdx-cli.exe l2 --zxg detached on remote Windows logging to C:\tdx_l2_cache\capture.log
  "${HJ_CTL}" -server "${HJ_SERVER}" -name "l2-run" -timeout 20s -agent "${HJ_AGENT}" \
    -action win.shell.exec \
    -payload '{"cmd":"Start-Process -FilePath powershell.exe -WindowStyle Hidden -WorkingDirectory C:\\new_tdx -ArgumentList \"-NoProfile\",\"-Command\",\"[Console]::OutputEncoding=[System.Text.Encoding]::UTF8; Set-Item Env:TDX_L2_CACHE_DIR C:\\tdx_l2_cache; Set-Item Env:TDX_AGENT_HOST 127.0.0.1; C:\\new_tdx\\tdx-cli.exe l2 --zxg *>&1 | Out-File -FilePath C:\\tdx_l2_cache\\capture.log -Encoding utf8\"","timeout_sec":12}'

  echo "==> 远程后台采集已启动，轮询进度 (日志: C:\\tdx_l2_cache\\capture.log)..."
  while true; do
    sleep 15
    OUT="$("${HJ_CTL}" -server "${HJ_SERVER}" -name "l2-poll" -timeout 20s -agent "${HJ_AGENT}" \
      -action win.shell.exec \
      -payload '{"cmd":"[Console]::OutputEncoding=[System.Text.Encoding]::UTF8; $p = Get-Process tdx-cli -EA SilentlyContinue; Write-Output (\"RUNNING=\" + ($null -ne $p)); if (Test-Path C:\\tdx_l2_cache\\capture.log) { Get-Content -Encoding UTF8 C:\\tdx_l2_cache\\capture.log -Tail 6 }","timeout_sec":12}' || true)"
    echo "${OUT}" | python3 -c 'import sys,json; s=sys.stdin.read(); i=s.find("{"); print(json.loads(s[i:])["payload"]["stdout"].strip()) if i>=0 else print(s)' || true
    if echo "${OUT}" | grep -q "RUNNING=False"; then
      echo "==> 远程采集已完成！"
      break
    fi
  done
}

pull_archives() {
  echo "==> [3/3] 从远程 ${REMOTE_CACHE_DIR} 增量回传 ${DATE_FILTER}_*.csv.gz 至本机 ${LOCAL_CACHE_DIR} ..."
  mkdir -p "${LOCAL_CACHE_DIR}"
  RELAY_SSH="${TDX_RELAY_SSH:-ubuntu@tengxun_kanglei}"
  RELAY_IP="${TDX_RELAY_IP:-$(ssh -G "${RELAY_SSH}" 2>/dev/null | awk '/^hostname / {print $2; exit}')}"

  if [[ -n "${RELAY_IP}" ]] && ssh -o BatchMode=yes -o ConnectTimeout=5 "${RELAY_SSH}" "true" >/dev/null 2>&1; then
    RUN_ID="$(date +%s)_$$"
    TMP_DIR="$(mktemp -d)"
    cleanup_relay() {
      ssh -o BatchMode=yes -o ConnectTimeout=5 "${RELAY_SSH}" \
        "sed -i '/l2-ephemeral-${RUN_ID}/d' ~/.ssh/authorized_keys; rm -f /tmp/l2_relay_${RUN_ID}.tar" >/dev/null 2>&1 || true
      "${HJ_CTL}" -server "${HJ_SERVER}" -name "l2-clean" -timeout 15s -agent "${HJ_AGENT}" \
        -action win.shell.exec \
        -payload "{\"cmd\":\"Remove-Item -Force 'C:\\\\tdx_l2_cache\\\\_rk_${RUN_ID}','C:\\\\tdx_l2_cache\\\\_sync_${RUN_ID}.tar' -EA SilentlyContinue\",\"timeout_sec\":10}" >/dev/null 2>&1 || true
      rm -rf "${TMP_DIR}"
    }
    trap cleanup_relay RETURN EXIT

    ssh-keygen -q -t ed25519 -N "" -C "l2-ephemeral-${RUN_ID}" -f "${TMP_DIR}/id_ed25519"
    PUB_KEY="$(cat "${TMP_DIR}/id_ed25519.pub")"
    ssh -o BatchMode=yes "${RELAY_SSH}" \
      "mkdir -p ~/.ssh && chmod 700 ~/.ssh && printf 'command=\"cat > /tmp/l2_relay_${RUN_ID}.tar\",restrict %s\n' '${PUB_KEY}' >> ~/.ssh/authorized_keys"

    "${HJ_CTL}" -server "${HJ_SERVER}" -name "l2-key" -timeout 20s -agent "${HJ_AGENT}" \
      -push "${TMP_DIR}/id_ed25519" -remote "C:\\tdx_l2_cache\\_rk_${RUN_ID}"

    echo "==> 通过国内中转节点 (${RELAY_IP}:22 一次性受限通道) 打包上传 ${DATE_FILTER}_*.csv.gz ..."
    "${HJ_CTL}" -server "${HJ_SERVER}" -name "l2-push-tar" -timeout 300s -agent "${HJ_AGENT}" \
      -action win.shell.exec \
      -payload "{\"cmd\":\"Set-Location C:\\\\tdx_l2_cache; icacls C:\\\\tdx_l2_cache\\\\_rk_${RUN_ID} /inheritance:r /grant:r \\\"\$(\$env:USERNAME):R\\\" | Out-Null; \$names = @(Get-ChildItem -File -Filter '${DATE_FILTER}_*.csv.gz' | Where-Object { \$_.Name -notlike '*.tmp*' } | Select-Object -ExpandProperty Name); if (\$names.Count -eq 0) { throw 'no matching archives' }; C:\\\\Windows\\\\System32\\\\tar.exe -cf _sync_${RUN_ID}.tar @names; cmd.exe /c \\\"C:\\\\Windows\\\\System32\\\\OpenSSH\\\\ssh.exe -i C:\\\\tdx_l2_cache\\\\_rk_${RUN_ID} -o StrictHostKeyChecking=accept-new -o BatchMode=yes ubuntu@${RELAY_IP} sink < C:\\\\tdx_l2_cache\\\\_sync_${RUN_ID}.tar\\\"; Write-Output ('UPLOADED_FILES=' + \$names.Count + ' TAR_BYTES=' + (Get-Item _sync_${RUN_ID}.tar).Length)\",\"timeout_sec\":280}"

    if aws configure get aws_access_key_id --profile r2 >/dev/null 2>&1; then
      echo "==> 从中转节点经 Cloudflare R2 (4路并发) 高速拉取至本机 ${LOCAL_CACHE_DIR} ..."
      RUN_ID="${RUN_ID}" RELAY_SSH="${RELAY_SSH}" LOCAL_CACHE_DIR="${LOCAL_CACHE_DIR}" python3 - <<'PY'
import datetime, hashlib, hmac, os, shutil, subprocess, tempfile, urllib.parse

run_id = os.environ["RUN_ID"]
relay_ssh = os.environ["RELAY_SSH"]
dst_dir = os.environ["LOCAL_CACHE_DIR"]
ak = subprocess.check_output(["aws", "configure", "get", "aws_access_key_id", "--profile", "r2"], text=True).strip()
sk = subprocess.check_output(["aws", "configure", "get", "aws_secret_access_key", "--profile", "r2"], text=True).strip()
host = "49fa5eb275c2d7d176a3cb606890f63e.r2.cloudflarestorage.com"

def presign_put(key_path, expires=1800):
    now = datetime.datetime.now(datetime.timezone.utc)
    amz_date = now.strftime("%Y%m%dT%H%M%SZ")
    datestamp = now.strftime("%Y%m%d")
    cred_scope = f"{datestamp}/auto/s3/aws4_request"
    params = [
        ("X-Amz-Algorithm", "AWS4-HMAC-SHA256"),
        ("X-Amz-Credential", f"{ak}/{cred_scope}"),
        ("X-Amz-Date", amz_date),
        ("X-Amz-Expires", str(expires)),
        ("X-Amz-SignedHeaders", "host"),
    ]
    qs = "&".join(f"{urllib.parse.quote(k, safe='')}={urllib.parse.quote(v, safe='')}" for k, v in params)
    canon_req = f"PUT\n{key_path}\n{qs}\nhost:{host}\n\nhost\nUNSIGNED-PAYLOAD"
    sts = f"AWS4-HMAC-SHA256\n{amz_date}\n{cred_scope}\n{hashlib.sha256(canon_req.encode()).hexdigest()}"
    def sign(k, m): return hmac.new(k, m.encode(), hashlib.sha256).digest()
    k_sign = sign(sign(sign(sign(("AWS4"+sk).encode(), datestamp), "auto"), "s3"), "aws4_request")
    sig = hmac.new(k_sign, sts.encode(), hashlib.sha256).hexdigest()
    return f"https://{host}{key_path}?{qs}&X-Amz-Signature={sig}"

parts = [f"_l2_{run_id}.p{i}" for i in range(4)]
urls = [presign_put(f"/public/gemma/{p}") for p in parts]
tmp_dir = tempfile.mkdtemp(prefix="l2_r2_")
try:
    remote_sh = f"""set -e
rm -f /tmp/l2_p_{run_id}_*
split -n 4 -d -a 1 /tmp/l2_relay_{run_id}.tar /tmp/l2_p_{run_id}_
curl -f -sS --retry 3 --max-time 900 -T /tmp/l2_p_{run_id}_0 '{urls[0]}' & p0=$!
curl -f -sS --retry 3 --max-time 900 -T /tmp/l2_p_{run_id}_1 '{urls[1]}' & p1=$!
curl -f -sS --retry 3 --max-time 900 -T /tmp/l2_p_{run_id}_2 '{urls[2]}' & p2=$!
curl -f -sS --retry 3 --max-time 900 -T /tmp/l2_p_{run_id}_3 '{urls[3]}' & p3=$!
wait $p0 $p1 $p2 $p3
rm -f /tmp/l2_p_{run_id}_* /tmp/l2_relay_{run_id}.tar
"""
    subprocess.run(["ssh", "-o", "BatchMode=yes", relay_ssh, remote_sh], check=True)
    tar_path = os.path.join(tmp_dir, "all.tar")
    procs, pfiles = [], []
    for i, p in enumerate(parts):
        pf = os.path.join(tmp_dir, f"p{i}")
        pfiles.append(pf)
        procs.append(subprocess.Popen(["curl", "-f", "-sS", "--retry", "3", "-o", pf, f"https://file.aimusic.win/gemma/{p}"]))
    for pr in procs:
        if pr.wait() != 0:
            raise RuntimeError("R2 CDN download failed")
    with open(tar_path, "wb") as out_f:
        for pf in pfiles:
            with open(pf, "rb") as in_f:
                shutil.copyfileobj(in_f, out_f, 1024*1024)
            os.remove(pf)
    ext_dir = os.path.join(tmp_dir, "ext")
    os.makedirs(ext_dir, exist_ok=True)
    subprocess.run(["tar", "-xf", tar_path, "-C", ext_dir], check=True)
    os.remove(tar_path)
    for nm in sorted(os.listdir(ext_dir)):
        src_f, dst_f = os.path.join(ext_dir, nm), os.path.join(dst_dir, nm)
        shutil.copy2(src_f, dst_f + ".tmp")
        os.replace(dst_f + ".tmp", dst_f)
    print(f"Synced {len(os.listdir(ext_dir))} files into {dst_dir}")
finally:
    for p in parts:
        subprocess.run(["aws", "s3", "--profile", "r2", "--endpoint-url", f"https://{host}", "rm", f"s3://public/gemma/{p}"],
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)
    shutil.rmtree(tmp_dir, ignore_errors=True)
PY
    else
      echo "==> 从中转节点流式解包至本机 ${LOCAL_CACHE_DIR} ..."
      ssh -o BatchMode=yes "${RELAY_SSH}" "cat /tmp/l2_relay_${RUN_ID}.tar" | tar -xvf - -C "${LOCAL_CACHE_DIR}"
    fi
    trap - RETURN EXIT
    cleanup_relay
    return 0
  fi

  "${HJ_CTL}" -server "${HJ_SERVER}" -name "l2-pull" -timeout 3600s -agent "${HJ_AGENT}" \
    -remote "${REMOTE_CACHE_DIR}" \
    -pull-pattern "${DATE_FILTER}_*.csv.gz" \
    -local-dir "${LOCAL_CACHE_DIR}"
}

case "${MODE}" in
  build)   build_win64 ;;
  deploy)  deploy_remote ;;
  capture) run_remote_capture ;;
  pull)    pull_archives ;;
  all)
    deploy_remote
    run_remote_capture
    pull_archives
    ;;
  *)
    echo "用法: $0 [all|build|deploy|capture|pull] [YYYYMMDD]"
    exit 1
    ;;
esac
