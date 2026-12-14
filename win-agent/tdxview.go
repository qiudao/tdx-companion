//go:build windows

package main

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var (
	procGetMenu          = user32.NewProc("GetMenu")
	procGetSubMenu       = user32.NewProc("GetSubMenu")
	procGetMenuItemCount = user32.NewProc("GetMenuItemCount")
	procGetMenuState     = user32.NewProc("GetMenuState")
	procGetMenuStringW   = user32.NewProc("GetMenuStringW")
	procGetWindowRect    = user32.NewProc("GetWindowRect")
	procGetDlgCtrlID     = user32.NewProc("GetDlgCtrlID")
	procGetWindowLongW   = user32.NewProc("GetWindowLongW")
)

const (
	mfByPosition = 0x00000400
	mfChecked    = 0x00000008
	wmInitMenu   = 0x0116
)

type winRect struct {
	Left, Top, Right, Bottom int32
}

type childWinInfo struct {
	Class  string `json:"class"`
	Text   string `json:"text"`
	CtrlID int    `json:"ctrl_id"`
	W      int32  `json:"w"`
	H      int32  `json:"h"`
	X      int32  `json:"x"`
	Y      int32  `json:"y"`
}

func getWinText(hwnd uintptr) string {
	var buf [256]uint16
	n, _, _ := procGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n == 0 {
		return ""
	}
	return strings.TrimSpace(syscall.UTF16ToString(buf[:n]))
}

func getWinClass(hwnd uintptr) string {
	var buf [128]uint16
	n, _, _ := procGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:n])
}

func collectCheckedMenus(hMenu uintptr, prefix string, depth int, out *[]string) {
	if hMenu == 0 || depth > 4 {
		return
	}
	cntRaw, _, _ := procGetMenuItemCount.Call(hMenu)
	cnt := int(int32(cntRaw))
	if cnt <= 0 || cnt > 200 {
		return
	}
	var buf [128]uint16
	for i := 0; i < cnt; i++ {
		n, _, _ := procGetMenuStringW.Call(hMenu, uintptr(i), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), mfByPosition)
		label := ""
		if n > 0 {
			label = strings.TrimSpace(syscall.UTF16ToString(buf[:n]))
		}
		full := label
		if prefix != "" && label != "" {
			full = prefix + " > " + label
		}
		state, _, _ := procGetMenuState.Call(hMenu, uintptr(i), mfByPosition)
		if state != 0xFFFFFFFF && (state&mfChecked) != 0 && full != "" {
			*out = append(*out, full)
		}
		sub, _, _ := procGetSubMenu.Call(hMenu, uintptr(i))
		if sub != 0 {
			collectCheckedMenus(sub, full, depth+1, out)
		}
	}
}

func collectVisibleChildren(root uintptr, maxNodes int) []childWinInfo {
	var out []childWinInfo
	queue := []uintptr{root}
	for len(queue) > 0 && len(out) < maxNodes {
		cur := queue[0]
		queue = queue[1:]
		var ch uintptr
		for {
			ch, _, _ = procFindWindowExW.Call(cur, ch, 0, 0)
			if ch == 0 {
				break
			}
			vis, _, _ := procIsWindowVisible.Call(ch)
			if vis == 0 {
				continue
			}
			var r winRect
			procGetWindowRect.Call(ch, uintptr(unsafe.Pointer(&r)))
			w := r.Right - r.Left
			h := r.Bottom - r.Top
			if w > 0 && h > 0 {
				cid, _, _ := procGetDlgCtrlID.Call(ch)
				out = append(out, childWinInfo{
					Class:  getWinClass(ch),
					Text:   getWinText(ch),
					CtrlID: int(int32(cid)),
					W:      w,
					H:      h,
					X:      r.Left,
					Y:      r.Top,
				})
				if len(out) >= maxNodes {
					break
				}
			}
			queue = append(queue, ch)
		}
	}
	return out
}

func detectTdxChartType(hwnd uintptr, title string) string {
	lb := strings.LastIndex(title, "[")
	rb := strings.LastIndex(title, "]")
	inner := ""
	if lb >= 0 && rb > lb {
		inner = strings.TrimSpace(title[lb+1 : rb])
	}
	if strings.Contains(inner, "行情报价") || strings.Contains(inner, "综合排名") {
		return "quote"
	}
	if strings.Contains(inner, "基本资料") || strings.Contains(strings.ToUpper(inner), "F10") {
		return "f10"
	}
	if strings.Contains(inner, "分时") {
		return "min"
	}
	if !strings.Contains(inner, "分析图表") {
		return "other"
	}
	// Inside "[分析图表-...]", Tongdaxin shows different bottom CFQS_SwitchEx controls:
	//   K-line view:  ctrl_id 216 / 217 visible (no 215/4045)
	//   Intraday min: ctrl_id 215 / 4045 visible (no 216/217)
	if hwnd != 0 {
		children := collectVisibleChildren(hwnd, 80)
		hasKlineCtrl := false
		hasMinCtrl := false
		for _, c := range children {
			if c.Class != "CFQS_SwitchEx" {
				continue
			}
			if c.CtrlID == 216 || c.CtrlID == 217 {
				hasKlineCtrl = true
			} else if c.CtrlID == 215 || c.CtrlID == 4045 {
				hasMinCtrl = true
			}
		}
		if hasKlineCtrl && !hasMinCtrl {
			return "kline"
		}
		if hasMinCtrl && !hasKlineCtrl {
			return "min"
		}
		if !hasKlineCtrl && !hasMinCtrl {
			return "super_min"
		}
	}
	return "kline"
}

func isETFTdxKey(key string) bool {
	if len(key) != 7 {
		return false
	}
	code := key[1:]
	switch key[0] {
	case '1':
		return strings.HasPrefix(code, "51") || strings.HasPrefix(code, "56") || strings.HasPrefix(code, "58") || strings.HasPrefix(code, "50")
	case '0':
		return strings.HasPrefix(code, "159") || strings.HasPrefix(code, "16")
	}
	return false
}

func tapTdxKey(vk uintptr) {
	procKeybdEventL2.Call(vk, 0, 0, 0)
	time.Sleep(18 * time.Millisecond)
	procKeybdEventL2.Call(vk, 0, 0x0002, 0)
}

// ensureTdxMinChartView guarantees Tongdaxin is inside a stock's normal intraday (分时图, "min") view
// rather than [行情报价-自选股] ("quote"), K-line ("kline"), or 超盘回放 ("super_min").
func ensureTdxMinChartView(hwnd uintptr) string {
	if hwnd == 0 {
		return ""
	}
	_, title := findTdxWindow()
	ct := detectTdxChartType(hwnd, title)
	if ct == "min" {
		return ct
	}
	procSetForegroundWindowL2.Call(hwnd)
	time.Sleep(80 * time.Millisecond)

	for try := 0; try < 3; try++ {
		_, title = findTdxWindow()
		ct = detectTdxChartType(hwnd, title)
		if ct == "min" {
			return ct
		}
		switch ct {
		case "quote", "other":
			// Pressing Enter on Watchlist/Quote grid opens [分析图表-...]
			tapTdxKey(0x0D) // VK_RETURN
			time.Sleep(420 * time.Millisecond)
		case "f10":
			tapTdxKey(0x1B) // VK_ESCAPE exits F10 back to chart
			time.Sleep(350 * time.Millisecond)
		case "super_min":
			// Inside 超盘回放: toggle 超盘 button off on top-right toolbar ctrl_id 218
			toggled := false
			for _, c := range collectVisibleChildren(hwnd, 90) {
				if c.Class == "CFQS_SwitchEx" && c.CtrlID == 218 && c.Y < 80 && c.W >= 220 && c.W <= 650 {
					clickScreenPoint(c.X+int32(float64(c.W)*0.25), c.Y+c.H/2)
					toggled = true
					time.Sleep(420 * time.Millisecond)
					break
				}
			}
			if !toggled {
				tapTdxKey(0x74) // VK_F5 fallback
				time.Sleep(420 * time.Millisecond)
			}
		case "kline":
			// Click cell 0 ("分时") on chart's top-left toolbar ctrl_id 213, or press F5 fallback
			clicked := false
			for _, c := range collectVisibleChildren(hwnd, 90) {
				if c.Class == "CFQS_SwitchEx" && c.CtrlID == 213 && c.Y < 80 && c.W >= 350 && c.W <= 1600 {
					clickScreenPoint(c.X+18, c.Y+c.H/2)
					clicked = true
					time.Sleep(420 * time.Millisecond)
					break
				}
			}
			_, title2 := findTdxWindow()
			if !clicked || detectTdxChartType(hwnd, title2) != "min" {
				tapTdxKey(0x74) // VK_F5 toggles K-line <-> Intraday chart in Tongdaxin
				time.Sleep(420 * time.Millisecond)
			}
		}
	}
	_, title = findTdxWindow()
	return detectTdxChartType(hwnd, title)
}

func handleDebugTdxView(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	hwnd, title := findTdxWindow()
	if hwnd == 0 {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "TdxW not found"})
		return
	}
	var checked []string
	hMenu, _, _ := procGetMenu.Call(hwnd)
	if hMenu != 0 {
		collectCheckedMenus(hMenu, "", 0, &checked)
	}
	children := collectVisibleChildren(hwnd, 60)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":            true,
		"title":         title,
		"chart_type":    detectTdxChartType(hwnd, title),
		"has_menu":      hMenu != 0,
		"checked_menus": checked,
		"children":      children,
	})
}

// dismissTdxModalPopups closes unexpected top-level #32770 modal dialogs belonging to TdxW.exe
// (e.g. disconnect alerts, ad popups, or daily notice dialogs) that could block UI automation.
func dismissTdxModalPopups(mainHwnd uintptr) int {
	if mainHwnd == 0 {
		return 0
	}
	var mainPid uint32
	procGetWindowThreadProcID.Call(mainHwnd, uintptr(unsafe.Pointer(&mainPid)))
	if mainPid == 0 {
		return 0
	}
	closed := 0
	var hw uintptr
	for {
		hw, _, _ = procFindWindowExW.Call(0, hw, 0, 0)
		if hw == 0 {
			break
		}
		if hw == mainHwnd {
			continue
		}
		vis, _, _ := procIsWindowVisible.Call(hw)
		if vis == 0 {
			continue
		}
		var pid uint32
		procGetWindowThreadProcID.Call(hw, uintptr(unsafe.Pointer(&pid)))
		if pid != mainPid {
			continue
		}
		if getWinClass(hw) == "#32770" {
			var r winRect
			procGetWindowRect.Call(hw, uintptr(unsafe.Pointer(&r)))
			// Only close floating dialog boxes (not full-width embedded bars)
			if r.Right-r.Left > 80 && r.Right-r.Left < 1100 && r.Bottom-r.Top > 60 && r.Bottom-r.Top < 750 {
				procPostMessageW.Call(hw, 0x0010, 0, 0) // WM_CLOSE
				closed++
			}
		}
	}
	return closed
}

func handleRecoverTdx(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	relaunch := r.URL.Query().Get("relaunch") != "0"
	hwnd, title := findTdxWindow()
	launched := false

	if hwnd == 0 && relaunch {
		tdxExe := filepath.Join(filepath.Dir(tdxRoot), "TdxW.exe")
		if _, err := os.Stat(tdxExe); err == nil {
			cmd := exec.Command(tdxExe)
			cmd.Dir = filepath.Dir(tdxExe)
			if err := cmd.Start(); err == nil {
				launched = true
				deadline := time.Now().Add(25 * time.Second)
				for time.Now().Before(deadline) {
					time.Sleep(1 * time.Second)
					hwnd, title = findTdxWindow()
					if hwnd != 0 {
						time.Sleep(2500 * time.Millisecond)
						break
					}
				}
			}
		}
	}

	popupsClosed := 0
	chartType := ""
	if hwnd != 0 {
		popupsClosed = dismissTdxModalPopups(hwnd)
		if popupsClosed > 0 {
			time.Sleep(350 * time.Millisecond)
		}
		chartType = ensureTdxMinChartView(hwnd)
		_, title = findTdxWindow()
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":            hwnd != 0,
		"tdx_online":    hwnd != 0,
		"launched":      launched,
		"popups_closed": popupsClosed,
		"title":         title,
		"stock":         extractStockName(title),
		"chart_type":    chartType,
	})
}
