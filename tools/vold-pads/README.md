# Vold 通达信版面与局域网实时 L2 直连配置 (`tools/vold-pads`)

将 `desktop-voldii2` 通达信（`C:\new_tdx`）的自定义版面配置、自定义板块同步与局域网反向直连桥配置固化到仓库，便于随时修改股票池或一键重建。

## 配置文件
- `config.json`：统一管理：
  - `bridge_target`：Mac 局域网反向桥地址（默认 `192.168.1.5:19879`）
  - `l2_boards_stocks`：**主板双创（`.004` / `zbsc.sp`）** 左侧实时 L2 逐笔委托股票池（支持 1～20 只，默认 10 只）
  - `custom_blocks_from_mark`：**板块同列（`.005` / `bktl.sp`）** 从 `mark.dat` 自动提取生成的 10 个自定义板块

## 一键下发（走局域网直传，不卡公网）
```bash
cd ~/work/tdx_qt/tdx-companion/tools/vold-pads

./apply-vold.sh l2-boards    # 更新「主板双创」L2 + 右侧涨停榜/成交额榜并切换打开
./apply-vold.sh multiblock   # 从 mark.dat 重新生成 10 个自定义板块 + 2x3「板块同列」
./apply-vold.sh bridge       # 自动把本机当前 en0 IP:19879 写入 vold 的 C:\new_tdx\bridge.txt（5秒热重连）
./apply-vold.sh all          # 全部一键同步
```

## Mac 端实时接流与控制（绕过 VPN，RTT ~6ms）
只要本机运行着 `tdx-cli l2 --serve`（或 `tdx-cli bridge`），`vold` 会自动反向连入 `0.0.0.0:19879` 并映射为本机 **`http://127.0.0.1:19877`**：

```bash
# 查看局域网直连桥状态与 RTT
curl -s http://127.0.0.1:19878/api/bridge/status

# 所有 tdx-cli 命令直连 vold
TDX_AGENT_HOST=vold tdx-cli health
TDX_AGENT_HOST=vold tdx-cli status
TDX_AGENT_HOST=vold tdx-cli l2 --zxg

# 实时订阅增量 L2 逐笔流（NDJSON / SSE）
tdx-cli bridge --stream --interval 300
```

## 实测验证的通达信 `.sp` 引擎铁律（避坑备忘）
1. **单版面硬上限**：最多 **21 只独立股票**（`GPSetCode_Code1..21`，第 22 只起无效）、最多 **32 个窗格单元**（`UnitNum <= 32`）。
2. **`STEP0` 必须是 `ORDER_UNIT`**：如果把 `BIGDATA_UNIT` 或 `HQGRID_UNIT` 放 `STEP0`，通达信不会激活同页其他 `ORDER_UNIT` 的多股 L2 订阅；把 L2 放左侧从 `STEP0` 起步、右侧放 `HQGRID_AG` 涨停榜/成交额榜即可完美共存。
3. **`IsLocked` 必须为 `0`**：L2 窗格设 `IsLocked=1` 会导致不主动拉流；用单独的保留槽位（`ShowGpNo = N + 1`）绑定右侧双榜，点击榜单股票完全不会覆盖左侧 L2。
4. **修改 `blocknew.cfg` 需重启 `C:\new_tdx\tdxw.exe`**：且必须强制结束进程（避免旧内存中的空列表写回覆盖），注意勿误杀同机其他券商通达信进程。
