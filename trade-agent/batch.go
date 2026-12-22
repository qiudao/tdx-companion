//go:build windows

package main

import (
	"encoding/json"
	"fmt"
	"math"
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

var (
	batchOpMu sync.Mutex
	fgMu      sync.Mutex // Fine-grained foreground micro-lock for brokers needing brief focus/typing
)

// GET /brokers — List all registered brokerage adapters, execution modes, and live online status.
func handleBrokersList(w http.ResponseWriter, r *http.Request) {
	list := make([]map[string]any, 0)
	for _, b := range allRegisteredBrokers() {
		_, _, credErr := credStore.GetBroker(b.ID())
		list = append(list, map[string]any{
			"id":          b.ID(),
			"name":        b.DisplayName(),
			"aliases":     b.Aliases(),
			"order_mode":  b.OrderMode().String(),
			"cancel_mode": b.CancelMode().String(),
			"online":      b.IsOnline(),
			"hwnd":        b.MainHwnd(),
			"configured":  credErr == nil,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "brokers": list})
}

// POST /layout/tile — Dynamic N-grid zero-overlap tiling for all online registered brokers
// (1: fullscreen, 2: 2x1 side-by-side, 3-4: 2x2 quad, 5-6: 3x2, N: ceil(sqrt(N)) grid).
func handleLayoutTile(w http.ResponseWriter, r *http.Request) {
	batchOpMu.Lock()
	defer batchOpMu.Unlock()

	_, _, _ = procBatchSetDPIAware.Call()
	sw, _, _ := procBatchGetSysMetric.Call(smCXScreenBatch)
	sh, _, _ := procBatchGetSysMetric.Call(smCYScreenBatch)
	if sw == 0 || sh == 0 {
		sw, sh = 1920, 1080
	}
	screenW := int(sw)
	usableH := int(sh) - 44

	type winItem struct {
		id   string
		hwnd uintptr
	}
	var items []winItem
	for _, b := range allRegisteredBrokers() {
		if h := b.MainHwnd(); h != 0 {
			items = append(items, winItem{id: b.ID(), hwnd: h})
		}
	}

	n := len(items)
	cols, rows := 1, 1
	if n == 2 {
		cols, rows = 2, 1
	} else if n > 2 {
		cols = int(math.Ceil(math.Sqrt(float64(n))))
		rows = int(math.Ceil(float64(n) / float64(cols)))
	}

	placed := map[string]any{}
	for idx, it := range items {
		col := idx % cols
		row := idx / cols
		cellW := screenW / cols
		cellH := usableH / rows
		x := col * cellW
		y := row * cellH
		cw := cellW
		if col == cols-1 {
			cw = screenW - x
		}
		ch := cellH
		if row == rows-1 {
			ch = usableH - y
		}
		procShowWindow.Call(it.hwnd, swRestore)
		time.Sleep(40 * time.Millisecond)
		procBatchMoveWindow.Call(it.hwnd, uintptr(x), uintptr(y), uintptr(cw), uintptr(ch), 1)
		placed[it.id] = map[string]any{"ok": true, "hwnd": it.hwnd, "x": x, "y": y, "w": cw, "h": ch}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"screen": map[string]int{"w": screenW, "h": int(sh)},
		"grid":   map[string]int{"cols": cols, "rows": rows, "count": n},
		"placed": placed,
	})
}

type batchOrderReq struct {
	Brokers       []string `json:"brokers"` // default all online/configured brokers
	Side          string   `json:"side"`
	Code          string   `json:"code"`
	Price         float64  `json:"price"`
	Qty           int      `json:"qty"`
	Confirm       bool     `json:"confirm"`
	ConfirmDialog bool     `json:"confirm_dialog"`
	PrefillOnly   bool     `json:"prefill_only"`
}

// gsOrderStep1: Minimal foreground critical section — switch tab (pure BG first!), click code box, type 6-digit code.
func gsOrderStep1(gw GuoshengWindow, side, code string) error {
	if _, err := gsNavigateBGFirst(gw, side); err != nil {
		return err
	}
	codeCtrl, ok := findVisibleCtrlByIDAndClass(gw.TradeDlg, 12005, "AfxWnd42")
	wantBtn := "买入"
	if side == "sell" {
		wantBtn = "卖出"
	}
	btnMatches := func() bool {
		if btn, okB := findVisibleCtrlByIDAndClass(gw.TradeDlg, 2010, "Button"); okB {
			compact := strings.ReplaceAll(strings.TrimSpace(btn.Text), " ", "")
			return strings.Contains(compact, wantBtn)
		}
		return false
	}
	if !ok || !btnMatches() {
		// Force-reload TDX form by bouncing through another tab if stuck on stale/bond panel (e.g. "出库下单")
		bounceTab := "sell"
		if side == "sell" {
			bounceTab = "buy"
		}
		_, _ = gsNavigate(gw, bounceTab)
		time.Sleep(60 * time.Millisecond)
		if _, err := gsNavigate(gw, side); err != nil {
			return err
		}
		time.Sleep(100 * time.Millisecond)
		codeCtrl, ok = findVisibleCtrlByIDAndClass(gw.TradeDlg, 12005, "AfxWnd42")
		if !ok {
			return fmt.Errorf("code box (12005 AfxWnd42) not found")
		}
		if !btnMatches() {
			return fmt.Errorf("guosheng panel mismatch: submit button 2010 does not contain %q", wantBtn)
		}
	}
	gsForceForegroundFast(gw.MainHwnd)
	cr := getRect(codeCtrl.Hwnd)
	gsClickAtFast((cr.Left+cr.Right)/2, (cr.Top+cr.Bottom)/2)
	gsSendDigitsFast(code)
	return nil
}

// gsOrderStep2BG: 100% pure background Win32 (zero mouse/focus stealing!) —
// poll until quote price populates, WM_SETTEXT price & qty, BM_CLICK submit, dismiss dialogs in background.
func gsOrderStep2BG(gw GuoshengWindow, price float64, qty int, doSubmit, confirmDialog bool) map[string]any {
	t0 := time.Now()
	// Wait up to 500ms (polling every 20ms) for TDX to populate quote price into 12006
	deadline := time.Now().Add(500 * time.Millisecond)
	time.Sleep(45 * time.Millisecond)
	for time.Now().Before(deadline) {
		if priceCtrl, okP := findVisibleCtrlByIDAndClass(gw.TradeDlg, 12006, "Edit"); okP {
			if strings.TrimSpace(getWindowText(priceCtrl.Hwnd)) != "" {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}

	if price > 0 {
		if priceCtrl, okP := findVisibleCtrlByIDAndClass(gw.TradeDlg, 12006, "Edit"); okP {
			setWindowText(priceCtrl.Hwnd, fmt.Sprintf("%.2f", price))
			time.Sleep(15 * time.Millisecond)
		}
	}
	if qty > 0 {
		if qtyCtrl, okQ := findVisibleCtrlByIDAndClass(gw.TradeDlg, 12007, "Edit"); okQ {
			setWindowText(qtyCtrl.Hwnd, strconv.Itoa(qty))
			time.Sleep(15 * time.Millisecond)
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
			waitMax := 320 * time.Millisecond
			if i > 0 {
				waitMax = 220 * time.Millisecond
			}
			dlDeadline := time.Now().Add(waitMax)
			for time.Now().Before(dlDeadline) {
				dlgs = findVisibleDialogs(gw.PID)
				if len(dlgs) > 0 {
					break
				}
				time.Sleep(20 * time.Millisecond)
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
				time.Sleep(45 * time.Millisecond)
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

// gsCancelStep2BG: Pure background Win32 cancel (refresh -> select all -> cancel -> confirm dialogs).
func gsCancelStep2BG(gw GuoshengWindow, confirmDialog bool) map[string]any {
	tg := time.Now()
	if refBtn, okR := findVisibleCtrlByIDAndClass(gw.TradeDlg, 1140, "Button"); okR {
		clickButton(refBtn.Hwnd)
		time.Sleep(140 * time.Millisecond)
	}
	if selAll, okS := findVisibleCtrlByIDAndClass(gw.TradeDlg, 14, "Button"); okS {
		clickButton(selAll.Hwnd)
		time.Sleep(60 * time.Millisecond)
	}
	var cancelBtn WinNode
	var okC bool
	dlBtn := time.Now().Add(220 * time.Millisecond)
	for time.Now().Before(dlBtn) {
		cancelBtn, okC = findVisibleCtrlByIDAndClass(gw.TradeDlg, 1136, "Button")
		if okC {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !okC {
		return map[string]any{"ok": false, "broker": "guosheng", "err": "cancel button (1136) not found"}
	}
	clickButton(cancelBtn.Hwnd)
	var dialogs []any
	for i := 0; i < 2; i++ {
		var dlgs []WinNode
		dlDeadline := time.Now().Add(280 * time.Millisecond)
		for time.Now().Before(dlDeadline) {
			dlgs = findVisibleDialogs(gw.PID)
			if len(dlgs) > 0 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if len(dlgs) == 0 {
			break
		}
		if confirmDialog {
			snap, act := dismissDialog(dlgs[0], true)
			dialogs = append(dialogs, map[string]any{"dialog": snap, "action": act})
			time.Sleep(45 * time.Millisecond)
		} else {
			snap, _ := inspectDialog(dlgs[0])
			dialogs = append(dialogs, map[string]any{"dialog": snap, "action": "left_open"})
			break
		}
	}
	return map[string]any{"ok": true, "broker": "guosheng", "dialogs": dialogs, "elapsed_ms": time.Since(tg).Milliseconds()}
}

// POST /batch/order — Scalable N-broker cooperative concurrent execution:
//   - ExecPureBG brokers start & finish immediately in parallel goroutines (0ms foreground wait).
//   - ExecFullFG brokers run Step1 first on fgMu so their quotes load while ExecSplitFG brokers run Step1.
//   - ExecSplitFG brokers immediately launch Step2 in pure BG as soon as Step1 finishes.
//   - ExecFullFG brokers run Step2 on fgMu in parallel with all BG Step2 goroutines.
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

	targets, unknown := resolveTargetBrokers(req.Brokers)
	results := map[string]any{}
	var resMu sync.Mutex
	setResult := func(id string, v map[string]any) {
		resMu.Lock()
		results[id] = v
		resMu.Unlock()
	}
	for _, u := range unknown {
		setResult(u, map[string]any{"ok": false, "broker": u, "err": "unknown broker adapter: " + u})
	}

	spec := BrokerOrderSpec{
		Side:          side,
		Code:          code,
		Price:         req.Price,
		Qty:           req.Qty,
		DoSubmit:      doSubmit,
		ConfirmDialog: req.ConfirmDialog,
	}

	// Phase 0: Parallel pre-flight (popup cleanup / auto-login if offline)
	var preWG sync.WaitGroup
	var readyMu sync.Mutex
	ready := make([]BrokerAdapter, 0, len(targets))
	for _, b := range targets {
		b := b
		preWG.Add(1)
		go func() {
			defer preWG.Done()
			if err := b.PreFlight(); err != nil {
				setResult(b.ID(), map[string]any{"ok": false, "broker": b.ID(), "err": err.Error()})
				return
			}
			readyMu.Lock()
			ready = append(ready, b)
			readyMu.Unlock()
		}()
	}
	preWG.Wait()

	// Partition ready brokers by execution mode
	var pureBG, splitFG, fullFG []BrokerAdapter
	for _, b := range ready {
		switch b.OrderMode() {
		case ExecPureBG:
			pureBG = append(pureBG, b)
		case ExecSplitFG:
			splitFG = append(splitFG, b)
		default:
			fullFG = append(fullFG, b)
		}
	}

	var wg sync.WaitGroup

	// 1) PureBG brokers fire IMMEDIATELY in parallel (zero foreground contention)
	for _, b := range pureBG {
		b := b
		wg.Add(1)
		go func() {
			defer wg.Done()
			tb := time.Now()
			st, err := b.OrderStep1(spec)
			if err != nil {
				setResult(b.ID(), map[string]any{"ok": false, "broker": b.ID(), "err": err.Error(), "elapsed_ms": time.Since(tb).Milliseconds()})
				return
			}
			res := b.OrderStep2(st, spec)
			res["total_ms"] = time.Since(tb).Milliseconds()
			setResult(b.ID(), res)
		}()
	}

	// 2) Interleaved Foreground Phase 1: FullFG first (so their quotes load during SplitFG Step1!),
	//    then SplitFG (each immediately spawns its pure-BG Step2 goroutine!)
	type fgState struct {
		b     BrokerAdapter
		state any
		t0    time.Time
	}
	var fullFGReady []fgState

	fgMu.Lock()
	for _, b := range fullFG {
		tb := time.Now()
		st, err := b.OrderStep1(spec)
		if err != nil {
			setResult(b.ID(), map[string]any{"ok": false, "broker": b.ID(), "err": err.Error(), "elapsed_ms": time.Since(tb).Milliseconds()})
			continue
		}
		fullFGReady = append(fullFGReady, fgState{b: b, state: st, t0: tb})
	}
	for _, b := range splitFG {
		tb := time.Now()
		st, err := b.OrderStep1(spec)
		if err != nil {
			setResult(b.ID(), map[string]any{"ok": false, "broker": b.ID(), "err": err.Error(), "elapsed_ms": time.Since(tb).Milliseconds()})
			continue
		}
		// Immediately launch pure-BG Step2 while foreground moves on!
		bCopy, stCopy, tbCopy := b, st, tb
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := bCopy.OrderStep2(stCopy, spec)
			res["total_ms"] = time.Since(tbCopy).Milliseconds()
			setResult(bCopy.ID(), res)
		}()
	}
	fgMu.Unlock()

	// 3) FullFG Step2 runs on fgMu concurrently with all PureBG + SplitFG Step2 goroutines!
	if len(fullFGReady) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fgMu.Lock()
			defer fgMu.Unlock()
			for _, item := range fullFGReady {
				res := item.b.OrderStep2(item.state, spec)
				res["total_ms"] = time.Since(item.t0).Milliseconds()
				setResult(item.b.ID(), res)
			}
		}()
	}

	wg.Wait()

	allOK := len(unknown) == 0 && len(results) > 0
	for _, v := range results {
		if m, ok := v.(map[string]any); ok {
			if okVal, _ := m["ok"].(bool); !okVal {
				allOK = false
			}
		}
	}
	if doSubmit {
		riskMgr.LogAudit("batch_order", allOK, map[string]any{
			"side": side, "code": code, "price": req.Price, "qty": req.Qty,
			"brokers": len(targets), "elapsed_ms": time.Since(t0).Milliseconds(),
		}, "")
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

// POST /batch/cancel — Scalable N-broker concurrent cancel.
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

	targets, unknown := resolveTargetBrokers(req.Brokers)
	results := map[string]any{}
	var resMu sync.Mutex
	setResult := func(id string, v map[string]any) {
		resMu.Lock()
		results[id] = v
		resMu.Unlock()
	}
	for _, u := range unknown {
		setResult(u, map[string]any{"ok": false, "broker": u, "err": "unknown broker adapter: " + u})
	}

	spec := BrokerCancelSpec{
		Scope:         req.Scope,
		ConfirmDialog: req.ConfirmDialog,
	}

	var wg sync.WaitGroup
	var splitFG, fullFG []BrokerAdapter

	// 1) PureBG cancel brokers run 100% concurrently immediately!
	for _, b := range targets {
		switch b.CancelMode() {
		case ExecPureBG:
			b := b
			wg.Add(1)
			go func() {
				defer wg.Done()
				tb := time.Now()
				st, err := b.CancelStep1(spec)
				if err != nil {
					setResult(b.ID(), map[string]any{"ok": false, "broker": b.ID(), "err": err.Error(), "elapsed_ms": time.Since(tb).Milliseconds()})
					return
				}
				res := b.CancelStep2(st, spec)
				res["total_ms"] = time.Since(tb).Milliseconds()
				setResult(b.ID(), res)
			}()
		case ExecSplitFG:
			splitFG = append(splitFG, b)
		default:
			fullFG = append(fullFG, b)
		}
	}

	// 2) SplitFG brokers do quick CancelStep1 under fgMu (zero mouse conflict!), then immediately run CancelStep2 in pure BG!
	if len(splitFG) > 0 {
		fgMu.Lock()
		for _, b := range splitFG {
			tb := time.Now()
			st, err := b.CancelStep1(spec)
			if err != nil {
				setResult(b.ID(), map[string]any{"ok": false, "broker": b.ID(), "err": err.Error(), "elapsed_ms": time.Since(tb).Milliseconds()})
				continue
			}
			bCopy, stCopy, tbCopy := b, st, tb
			wg.Add(1)
			go func() {
				defer wg.Done()
				res := bCopy.CancelStep2(stCopy, spec)
				res["total_ms"] = time.Since(tbCopy).Milliseconds()
				setResult(bCopy.ID(), res)
			}()
		}
		fgMu.Unlock()
	}

	// 3) FullFG cancel brokers run under fgMu concurrently with all PureBG + SplitFG CancelStep2 goroutines!
	if len(fullFG) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fgMu.Lock()
			defer fgMu.Unlock()
			for _, b := range fullFG {
				tb := time.Now()
				st, err := b.CancelStep1(spec)
				if err != nil {
					setResult(b.ID(), map[string]any{"ok": false, "broker": b.ID(), "err": err.Error(), "elapsed_ms": time.Since(tb).Milliseconds()})
					continue
				}
				res := b.CancelStep2(st, spec)
				res["total_ms"] = time.Since(tb).Milliseconds()
				setResult(b.ID(), res)
			}
		}()
	}

	wg.Wait()

	allOK := len(unknown) == 0 && len(results) > 0
	for _, v := range results {
		if m, ok := v.(map[string]any); ok {
			if okVal, _ := m["ok"].(bool); !okVal {
				allOK = false
			}
		}
	}
	riskMgr.LogAudit("batch_cancel", allOK, map[string]any{"scope": req.Scope, "brokers": len(targets), "elapsed_ms": time.Since(t0).Milliseconds()}, "")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         allOK,
		"elapsed_ms": time.Since(t0).Milliseconds(),
		"results":    results,
	})
}
