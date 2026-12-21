//go:build windows

package main

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const agentVersion = "2.7.0"

var startTime = time.Now()

var (
	user32                 = syscall.NewLazyDLL("user32.dll")
	procFindWindowExW      = user32.NewProc("FindWindowExW")
	procGetWindowTextW     = user32.NewProc("GetWindowTextW")
	procGetClassNameW      = user32.NewProc("GetClassNameW")
	procIsWindowVisible    = user32.NewProc("IsWindowVisible")
	procRegisterWindowMsgW = user32.NewProc("RegisterWindowMessageW")
	procPostMessageW       = user32.NewProc("PostMessageW")
	uwmStock               uintptr
)

const tdxRoot = `C:\new_tdx\T0002`

func init() {
	ptr, _ := syscall.UTF16PtrFromString("Stock")
	uwmStock, _, _ = procRegisterWindowMsgW.Call(uintptr(unsafe.Pointer(ptr)))
}

func findTdxWindow() (uintptr, string) {
	var hwnd uintptr
	var fallbackHwnd uintptr
	var fallbackTitle string
	var titleBuf [256]uint16
	var classBuf [128]uint16

	for {
		hwnd, _, _ = procFindWindowExW.Call(0, hwnd, 0, 0)
		if hwnd == 0 {
			return fallbackHwnd, fallbackTitle
		}
		vis, _, _ := procIsWindowVisible.Call(hwnd)
		if vis == 0 {
			continue
		}
		cn, _, _ := procGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&classBuf[0])), uintptr(len(classBuf)))
		cls := ""
		if cn > 0 {
			cls = syscall.UTF16ToString(classBuf[:cn])
		}
		n, _, _ := procGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&titleBuf[0])), uintptr(len(titleBuf)))
		title := ""
		if n > 0 {
			title = syscall.UTF16ToString(titleBuf[:n])
		}
		// Exact match on official Tongdaxin terminal (excluding broker TdxW clients like 国盛 when co-hosted on trading VM)
		if cls == "TdxW_MainFrame_Class" {
			if strings.Contains(title, "通达信金融终端") {
				return hwnd, title
			}
			if fallbackHwnd == 0 && !strings.Contains(title, "国盛") && !strings.Contains(title, "网上交易") {
				fallbackHwnd = hwnd
				fallbackTitle = title
			}
			continue
		}
		if fallbackHwnd == 0 && strings.Contains(title, "通达信金融终端") {
			fallbackHwnd = hwnd
			fallbackTitle = title
		}
	}
}

func extractStockName(title string) string {
	lb := strings.LastIndex(title, "[")
	rb := strings.LastIndex(title, "]")
	if lb < 0 || rb <= lb {
		return ""
	}
	inner := strings.TrimSpace(title[lb+1 : rb])
	// Handle "分析图表-文投控股" or "分时图-九阳股份"
	if dash := strings.Index(inner, "-"); dash >= 0 {
		prefix := inner[:dash]
		if strings.Contains(prefix, "行情报价") || strings.Contains(prefix, "综合排名") {
			return ""
		}
		return strings.TrimSpace(inner[dash+1:])
	}
	return ""
}

func handleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	hwnd, title := findTdxWindow()
	resp := map[string]any{
		"ok":         hwnd != 0,
		"title":      title,
		"stock":      extractStockName(title),
		"chart_type": detectTdxChartType(hwnd, title),
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func handleSwitch(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	if len(key) != 7 {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "invalid 7-char key"})
		return
	}
	codeNum, err := strconv.ParseInt(key[1:], 10, 64)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "invalid code"})
		return
	}
	var wParam int64
	switch key[0] {
	case '1':
		wParam = 7000000 + codeNum
	case '0':
		wParam = 6000000 + codeNum
	case '2':
		wParam = 4000000 + codeNum
	default:
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "unknown market"})
		return
	}

	hwnd, title := findTdxWindow()
	if hwnd == 0 {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "TdxW window not found"})
		return
	}
	ensureMin := r.URL.Query().Get("ensure_min") == "1"
	ret, _, _ := procPostMessageW.Call(hwnd, uwmStock, uintptr(wParam), 0)
	if ensureMin {
		ct := detectTdxChartType(hwnd, title)
		if ct != "min" {
			time.Sleep(180 * time.Millisecond)
			ensureTdxMinChartView(hwnd)
			ret, _, _ = procPostMessageW.Call(hwnd, uwmStock, uintptr(wParam), 0)
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": ret != 0, "wparam": wParam})
}

func handleFile(w http.ResponseWriter, r *http.Request) {
	name := filepath.Base(strings.TrimSpace(r.URL.Query().Get("name")))
	allow := map[string]string{
		"zxg.blk":              filepath.Join(tdxRoot, "blocknew", "zxg.blk"),
		"LSNG.blk":             filepath.Join(tdxRoot, "blocknew", "LSNG.blk"),
		"shs.tnf":              filepath.Join(tdxRoot, "hq_cache", "shs.tnf"),
		"szs.tnf":              filepath.Join(tdxRoot, "hq_cache", "szs.tnf"),
		"bjs.tnf":              filepath.Join(tdxRoot, "hq_cache", "bjs.tnf"),
		"tdxhy.cfg":            filepath.Join(tdxRoot, "hq_cache", "tdxhy.cfg"),
		"tdxzs3.cfg":           filepath.Join(tdxRoot, "hq_cache", "tdxzs3.cfg"),
		"infoharbor_block.dat": filepath.Join(tdxRoot, "hq_cache", "infoharbor_block.dat"),
	}
	path, ok := allow[name]
	if !ok {
		http.Error(w, "file not allowed", http.StatusForbidden)
		return
	}
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		raw, err := os.ReadFile(path)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Encoding", "gzip")
		gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
		_, _ = gz.Write(raw)
		_ = gz.Close()
		return
	}
	http.ServeFile(w, r, path)
}

func handleWriteBlk(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	var safe strings.Builder
	for _, ch := range name {
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' {
			safe.WriteRune(ch)
		}
	}
	if safe.Len() == 0 {
		http.Error(w, "invalid block name", http.StatusBadRequest)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	dst := filepath.Join(tdxRoot, "blocknew", safe.String()+".blk")
	if err := os.WriteFile(dst, body, 0644); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "path": dst})
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	hwnd, title := findTdxWindow()
	latestDate, modTime := latestIndexInfo()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":               true,
		"version":          agentVersion,
		"uptime_sec":       int(time.Since(startTime).Seconds()),
		"tdx_online":       hwnd != 0,
		"tdx_title":        title,
		"tdx_stock":        extractStockName(title),
		"lday_latest_date": latestDate,
		"lday_updated_at":  modTime.Format(time.RFC3339),
		"bridge":           getReverseBridgeStatus(),
	})
}

func main() {
	// Prevent Windows VM idle display blanking / sleep from stalling Tongdaxin UI & L2 lazy-load
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	procSetThreadExecutionState := kernel32.NewProc("SetThreadExecutionState")
	procSetThreadExecutionState.Call(0x80000003) // ES_CONTINUOUS | ES_SYSTEM_REQUIRED | ES_DISPLAY_REQUIRED

	startHongjingRegisterLoop("tdx", agentVersion, 19876)
	startReverseBridgeLoop("127.0.0.1:19876")
	mux := http.NewServeMux()
	// Hongjing plugin endpoint
	mux.HandleFunc("/message", handleHongjingMessage)
	// Control & file primitives
	mux.HandleFunc("/health", handleHealth)
	mux.HandleFunc("/status", handleStatus)
	mux.HandleFunc("/recover-tdx", handleRecoverTdx)
	mux.HandleFunc("/debug/tdx-view", handleDebugTdxView)
	mux.HandleFunc("/switch", handleSwitch)
	mux.HandleFunc("/file", handleFile)
	mux.HandleFunc("/blk", handleWriteBlk)

	// Pure data primitives (zero business logic)
	mux.HandleFunc("/data/bars", handleBars)
	mux.HandleFunc("/data/cross-section", handleCrossSection)
	mux.HandleFunc("/data/blocks", handleListBlocks)
	mux.HandleFunc("/data/l2-orders", handleL2Orders)
	mux.HandleFunc("/data/l2-book", handleL2Book)
	mux.HandleFunc("/data/l2-ticks", handleL2Ticks)
	mux.HandleFunc("/data/l2-live", handleL2Live)
	mux.HandleFunc("/pad/l2-matrix", handlePadL2Matrix)
	mux.HandleFunc("/data/l2-matrix", handleDataL2Matrix)
	mux.HandleFunc("/stream/l2-matrix", handleStreamL2Matrix)

	_ = http.ListenAndServe("0.0.0.0:19876", mux)
}
