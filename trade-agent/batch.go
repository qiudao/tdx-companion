//go:build windows

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	batchUser32           = syscall.NewLazyDLL("user32.dll")
	procBatchMoveWindow   = batchUser32.NewProc("MoveWindow")
	procBatchGetSysMetric = batchUser32.NewProc("GetSystemMetrics")
	procBatchSetDPIAware  = batchUser32.NewProc("SetProcessDPIAware")
)

const (
	smCXScreenBatch = 0
	smCYScreenBatch = 1
)

var batchOpMu sync.Mutex

// POST /layout/tile — Tile GTJA (left half) and Guosheng (right half) side by side with zero overlap.
func handleLayoutTile(w http.ResponseWriter, r *http.Request) {
	batchOpMu.Lock()
	defer batchOpMu.Unlock()

	_, _, _ = procBatchSetDPIAware.Call()
	sw, _, _ := procBatchGetSysMetric.Call(smCXScreenBatch)
	sh, _, _ := procBatchGetSysMetric.Call(smCYScreenBatch)
	if sw == 0 || sh == 0 {
		sw, sh = 1920, 1080
	}
	halfW := int(sw) / 2
	usableH := int(sh) - 44

	placed := map[string]any{}

	// Left half: GTJA jy.exe
	if pid := findProcessPID("jy.exe"); pid != 0 {
		for _, t := range findTopWindowsByPID(pid, false) {
			if strings.Contains(t.Text, "国泰海通") {
				procShowWindow.Call(t.Hwnd, swRestore)
				time.Sleep(80 * time.Millisecond)
				procBatchMoveWindow.Call(t.Hwnd, 0, 0, uintptr(halfW), uintptr(usableH), 1)
				placed["gtja"] = map[string]any{"ok": true, "hwnd": t.Hwnd, "x": 0, "y": 0, "w": halfW, "h": usableH}
				break
			}
		}
	}

	// Right half: Guosheng TdxW.exe
	if gw, ok := findGuoshengTradeWindow(); ok {
		procShowWindow.Call(gw.MainHwnd, swRestore)
		time.Sleep(80 * time.Millisecond)
		procBatchMoveWindow.Call(gw.MainHwnd, uintptr(halfW), 0, uintptr(int(sw)-halfW), uintptr(usableH), 1)
		placed["guosheng"] = map[string]any{"ok": true, "hwnd": gw.MainHwnd, "x": halfW, "y": 0, "w": int(sw) - halfW, "h": usableH}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"screen": map[string]int{"w": int(sw), "h": int(sh)},
		"placed": placed,
	})
}

type batchOrderReq struct {
	Brokers       []string `json:"brokers"` // default ["gtja", "guosheng"]
	Side          string   `json:"side"`
	Code          string   `json:"code"`
	Price         float64  `json:"price"`
	Qty           int      `json:"qty"`
	Confirm       bool     `json:"confirm"`
	ConfirmDialog bool     `json:"confirm_dialog"`
	PrefillOnly   bool     `json:"prefill_only"`
}

// gsOrderStep1: Foreground critical section — switch tab, click code box, type 6-digit code, return immediately.
func gsOrderStep1(gw GuoshengWindow, side, code string) error {
	if _, err := gsNavigate(gw, side); err != nil {
		return err
	}
	codeCtrl, ok := findVisibleCtrlByIDAndClass(gw.TradeDlg, 12005, "AfxWnd42")
	if !ok {
		return fmt.Errorf("code box (12005 AfxWnd42) not found")
	}
	cr := getRect(codeCtrl.Hwnd)
	gsClickAt((cr.Left+cr.Right)/2, (cr.Top+cr.Bottom)/2, false)
	gsSendDigits(code)
	return nil
}

// gsOrderStep2BG: Pure background Win32 (zero mouse/focus stealing!) —
// poll until price box populates, WM_SETTEXT price & qty, BM_CLICK submit, dismiss dialogs in background.
func gsOrderStep2BG(gw GuoshengWindow, price float64, qty int, doSubmit, confirmDialog bool) map[string]any {
	t0 := time.Now()
	// Wait up to 650ms for TDX to populate quote price into 12006
	deadline := time.Now().Add(650 * time.Millisecond)
	time.Sleep(120 * time.Millisecond)
	for time.Now().Before(deadline) {
		if priceCtrl, okP := findVisibleCtrlByIDAndClass(gw.TradeDlg, 12006, "Edit"); okP {
			if strings.TrimSpace(getWindowText(priceCtrl.Hwnd)) != "" {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}

	if price > 0 {
		if priceCtrl, okP := findVisibleCtrlByIDAndClass(gw.TradeDlg, 12006, "Edit"); okP {
			setWindowText(priceCtrl.Hwnd, fmt.Sprintf("%.2f", price))
			time.Sleep(40 * time.Millisecond)
		}
	}
	if qty > 0 {
		if qtyCtrl, okQ := findVisibleCtrlByIDAndClass(gw.TradeDlg, 12007, "Edit"); okQ {
			setWindowText(qtyCtrl.Hwnd, strconv.Itoa(qty))
			time.Sleep(40 * time.Millisecond)
		}
	}

	var dialogs []any
	var contractNo string
	submitted := false
	if doSubmit {
		btn, okB := findVisibleCtrlByIDAndClass(gw.TradeDlg, 2010, "Button")
		if !okB {
			return map[string]any{"ok": false, "broker": "guosheng", "err": "submit button (2010) not found"}
		}
		clickButton(btn.Hwnd)
		submitted = true
		for i := 0; i < 2; i++ {
			var dlgs []WinNode
			waitMax := 400 * time.Millisecond
			if i > 0 {
				waitMax = 300 * time.Millisecond
			}
			dlDeadline := time.Now().Add(waitMax)
			for time.Now().Before(dlDeadline) {
				dlgs = findVisibleDialogs(gw.PID)
				if len(dlgs) > 0 {
					break
				}
				time.Sleep(40 * time.Millisecond)
			}
			if len(dlgs) == 0 {
				break
			}
			if confirmDialog {
				snap, act := dismissDialog(dlgs[0], true)
				dialogs = append(dialogs, map[string]any{"dialog": snap, "action": act})
				if cn := extractContractNo(snap.Texts); cn != "" {
					contractNo = cn
				}
				time.Sleep(100 * time.Millisecond)
			} else {
				snap, _ := inspectDialog(dlgs[0])
				dialogs = append(dialogs, map[string]any{"dialog": snap, "action": "left_open"})
				break
			}
		}
	}

	return map[string]any{
		"ok":          true,
		"broker":      "guosheng",
		"submitted":   submitted,
		"dialogs":     dialogs,
		"contract_no": contractNo,
		"elapsed_ms":  time.Since(t0).Milliseconds(),
	}
}

// POST /batch/order — Cooperative interleaved execution across GTJA + Guosheng.
func handleBatchOrder(w http.ResponseWriter, r *http.Request) {
	batchOpMu.Lock()
	defer batchOpMu.Unlock()

	t0 := time.Now()
	var req batchOrderReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "err": "invalid json: " + err.Error()})
		return
	}
	side := strings.ToLower(strings.TrimSpace(req.Side))
	if side == "" {
		side = "buy"
	}
	if side != "buy" && side != "sell" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "err": "side must be buy or sell"})
		return
	}
	code := strings.TrimSpace(req.Code)
	if len(code) != 6 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "err": "code must be 6 digits"})
		return
	}
	doSubmit := !req.PrefillOnly
	if doSubmit && !req.Confirm {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "err": "confirm=true is required to submit orders"})
		return
	}
	if doSubmit {
		if err := riskMgr.CheckPrefill(side, code, req.Price, req.Qty, ""); err != nil {
			writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "err": "risk rejected: " + err.Error()})
			return
		}
	}

	wantGTJA, wantGS := false, false
	if len(req.Brokers) == 0 {
		wantGTJA, wantGS = true, true
	} else {
		for _, b := range req.Brokers {
			switch normalizeBrokerName(b) {
			case "gtja":
				wantGTJA = true
			case "guosheng":
				wantGS = true
			}
		}
	}

	fk := "{F1}"
	navLabel := "普通买入(F1)"
	btnName := "普通买入"
	if side == "sell" {
		fk = "{F2}"
		navLabel = "普通卖出(F2)"
		btnName = "普通卖出"
	}
	priceStr := ""
	if req.Price > 0 {
		priceStr = fmt.Sprintf("%.2f", req.Price)
	}
	qtyStr := ""
	if req.Qty > 0 {
		qtyStr = strconv.Itoa(req.Qty)
	}

	results := map[string]any{}
	gtjaStep1OK := false
	gsStep1OK := false
	var gsWin GuoshengWindow

	// === PRE-FLIGHT AUTO-LOGIN (zero overhead when already logged in) ===
	if wantGTJA && !isGTJALoggedIn() {
		_ = loginGTJA("")
	}
	if wantGS {
		if gw, ok := findGuoshengTradeWindow(); !ok {
			_ = loginGuosheng("")
		} else {
			gsDismissAnyDialogs(gw.PID)
			_, _ = gsUnlockIfLocked(gw)
		}
	}

	// === PHASE 1 (Interleaved foreground code entry — zero idle sleep!) ===
	if wantGTJA {
		step1Payload := map[string]any{
			"op":        "order_step1",
			"side":      side,
			"fk":        fk,
			"nav_label": navLabel,
			"btn_name":  btnName,
			"code":      code,
		}
		r1, err := gtjaW.Call(step1Payload, 10*time.Second)
		if err != nil || func() bool { okV, _ := r1["ok"].(bool); return !okV }() {
			// Auto-heal (unlock / dismiss lingering modal) and retry step1 once!
			_ = gtjaKeepalivePing()
			r1, err = gtjaW.Call(step1Payload, 10*time.Second)
		}
		if err != nil {
			results["gtja"] = map[string]any{"ok": false, "broker": "gtja", "err": err.Error()}
		} else if okVal, _ := r1["ok"].(bool); !okVal {
			results["gtja"] = r1
		} else {
			gtjaStep1OK = true
		}
	}

	if wantGS {
		gw, ok := findGuoshengTradeWindow()
		if !ok {
			results["guosheng"] = map[string]any{"ok": false, "broker": "guosheng", "err": "guosheng trade panel not found"}
		} else if err := gsOrderStep1(gw, side, code); err != nil {
			results["guosheng"] = map[string]any{"ok": false, "broker": "guosheng", "err": err.Error()}
		} else {
			gsWin = gw
			gsStep1OK = true
		}
	}

	// === PHASE 2 (True parallel: GTJA foreground + Guosheng pure background Win32!) ===
	var wg sync.WaitGroup
	var resMu sync.Mutex

	if gsStep1OK {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r2 := gsOrderStep2BG(gsWin, req.Price, req.Qty, doSubmit, req.ConfirmDialog)
			resMu.Lock()
			results["guosheng"] = r2
			resMu.Unlock()
		}()
	}

	if gtjaStep1OK {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r2, err := gtjaW.Call(map[string]any{
				"op":             "order_step2",
				"side":           side,
				"btn_name":       btnName,
				"code":           code,
				"price":          priceStr,
				"qty":            qtyStr,
				"do_submit":      doSubmit,
				"confirm_dialog": req.ConfirmDialog,
			}, 12*time.Second)
			resMu.Lock()
			if err != nil {
				results["gtja"] = map[string]any{"ok": false, "broker": "gtja", "err": err.Error()}
			} else {
				results["gtja"] = r2
			}
			resMu.Unlock()
		}()
	}

	wg.Wait()

	allOK := true
	for _, v := range results {
		if m, ok := v.(map[string]any); ok {
			if okVal, _ := m["ok"].(bool); !okVal {
				allOK = false
			}
		}
	}
	if doSubmit {
		riskMgr.LogAudit("batch_order", allOK, map[string]any{"side": side, "code": code, "price": req.Price, "qty": req.Qty, "elapsed_ms": time.Since(t0).Milliseconds()}, "")
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         allOK,
		"elapsed_ms": time.Since(t0).Milliseconds(),
		"results":    results,
	})
}

type batchCancelReq struct {
	Brokers       []string `json:"brokers"`
	Scope         string   `json:"scope"`
	Confirm       bool     `json:"confirm"`
	ConfirmDialog bool     `json:"confirm_dialog"`
}

// POST /batch/cancel — Interleaved parallel cancel: Guosheng runs pure background Win32 while GTJA runs foreground.
func handleBatchCancel(w http.ResponseWriter, r *http.Request) {
	batchOpMu.Lock()
	defer batchOpMu.Unlock()

	t0 := time.Now()
	var req batchCancelReq
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	if !req.Confirm {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "err": "confirm=true is required to cancel orders"})
		return
	}

	wantGTJA, wantGS := false, false
	if len(req.Brokers) == 0 {
		wantGTJA, wantGS = true, true
	} else {
		for _, b := range req.Brokers {
			switch normalizeBrokerName(b) {
			case "gtja":
				wantGTJA = true
			case "guosheng":
				wantGS = true
			}
		}
	}

	results := map[string]any{}
	var gsWin GuoshengWindow
	gsReady := false

	// Quick foreground switch for Guosheng cancel tab first (~150ms)
	if wantGS {
		gw, ok := findGuoshengTradeWindow()
		if !ok {
			results["guosheng"] = map[string]any{"ok": false, "broker": "guosheng", "err": "guosheng trade panel not found"}
		} else if _, err := gsNavigate(gw, "cancel"); err != nil {
			results["guosheng"] = map[string]any{"ok": false, "broker": "guosheng", "err": err.Error()}
		} else {
			gsWin = gw
			gsReady = true
		}
	}

	var wg sync.WaitGroup
	var resMu sync.Mutex

	// Background Goroutine: Guosheng refresh -> select all -> cancel -> confirm dialogs (pure Win32 BM_CLICK!)
	if gsReady {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tg := time.Now()
			if refBtn, okR := findVisibleCtrlByIDAndClass(gsWin.TradeDlg, 1140, "Button"); okR {
				clickButton(refBtn.Hwnd)
				time.Sleep(220 * time.Millisecond)
			}
			if selAll, okS := findVisibleCtrlByIDAndClass(gsWin.TradeDlg, 14, "Button"); okS {
				clickButton(selAll.Hwnd)
				time.Sleep(120 * time.Millisecond)
			}
			cancelBtn, okC := findVisibleCtrlByIDAndClass(gsWin.TradeDlg, 1136, "Button")
			if !okC {
				resMu.Lock()
				results["guosheng"] = map[string]any{"ok": false, "broker": "guosheng", "err": "cancel button (1136) not found"}
				resMu.Unlock()
				return
			}
			clickButton(cancelBtn.Hwnd)
			var dialogs []any
			for i := 0; i < 2; i++ {
				var dlgs []WinNode
				dlDeadline := time.Now().Add(360 * time.Millisecond)
				for time.Now().Before(dlDeadline) {
					dlgs = findVisibleDialogs(gsWin.PID)
					if len(dlgs) > 0 {
						break
					}
					time.Sleep(40 * time.Millisecond)
				}
				if len(dlgs) == 0 {
					break
				}
				if req.ConfirmDialog {
					snap, act := dismissDialog(dlgs[0], true)
					dialogs = append(dialogs, map[string]any{"dialog": snap, "action": act})
					time.Sleep(100 * time.Millisecond)
				} else {
					snap, _ := inspectDialog(dlgs[0])
					dialogs = append(dialogs, map[string]any{"dialog": snap, "action": "left_open"})
					break
				}
			}
			resMu.Lock()
			results["guosheng"] = map[string]any{"ok": true, "broker": "guosheng", "dialogs": dialogs, "elapsed_ms": time.Since(tg).Milliseconds()}
			resMu.Unlock()
		}()
	}

	// Foreground Goroutine: GTJA cancel simultaneously!
	if wantGTJA {
		wg.Add(1)
		go func() {
			defer wg.Done()
			btnLabel := "全撤(/)"
			switch strings.ToLower(strings.TrimSpace(req.Scope)) {
			case "buy":
				btnLabel = "撤买([)"
			case "sell":
				btnLabel = "撤卖(])"
			}
			res, err := gtjaW.Call(map[string]any{
				"op":             "cancel",
				"btn_label":      btnLabel,
				"confirm_dialog": req.ConfirmDialog,
			}, 12*time.Second)
			resMu.Lock()
			if err != nil {
				results["gtja"] = map[string]any{"ok": false, "broker": "gtja", "err": err.Error()}
			} else {
				results["gtja"] = res
			}
			resMu.Unlock()
		}()
	}

	wg.Wait()

	allOK := true
	for _, v := range results {
		if m, ok := v.(map[string]any); ok {
			if okVal, _ := m["ok"].(bool); !okVal {
				allOK = false
			}
		}
	}
	riskMgr.LogAudit("batch_cancel", allOK, map[string]any{"scope": req.Scope, "elapsed_ms": time.Since(t0).Milliseconds()}, "")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         allOK,
		"elapsed_ms": time.Since(t0).Milliseconds(),
		"results":    results,
	})
}
