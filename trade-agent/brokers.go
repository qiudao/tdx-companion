//go:build windows

package main

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// BrokerExecMode describes how much foreground focus a broker client requires.
// PureBG brokers run 100% concurrently with zero foreground lock;
// SplitFG brokers only hold fgMu briefly in Step1 (e.g. typing 6-digit code) then run Step2 in pure BG;
// FullFG brokers hold fgMu in both Step1 and Step2 (e.g. Qt/CEF UIA clients).
type BrokerExecMode int

const (
	ExecPureBG BrokerExecMode = iota
	ExecSplitFG
	ExecFullFG
)

func (m BrokerExecMode) String() string {
	switch m {
	case ExecPureBG:
		return "pure_bg"
	case ExecSplitFG:
		return "split_fg"
	case ExecFullFG:
		return "full_fg"
	default:
		return "unknown"
	}
}

type BrokerOrderSpec struct {
	Side          string
	Code          string
	Price         float64
	Qty           int
	DoSubmit      bool
	ConfirmDialog bool
}

type BrokerCancelSpec struct {
	Scope         string // all | buy | sell
	ConfirmDialog bool
}

// BrokerAdapter is the extensible contract every brokerage client implements.
// Adding broker #3, #4, #5... only requires implementing this interface and calling registerBroker().
type BrokerAdapter interface {
	ID() string
	DisplayName() string
	Aliases() []string
	OrderMode() BrokerExecMode
	CancelMode() BrokerExecMode
	IsOnline() bool
	MainHwnd() uintptr
	PreFlight() error
	OrderStep1(spec BrokerOrderSpec) (any, error)
	OrderStep2(state any, spec BrokerOrderSpec) map[string]any
	CancelStep1(spec BrokerCancelSpec) (any, error)
	CancelStep2(state any, spec BrokerCancelSpec) map[string]any
}

var (
	registryMu      sync.RWMutex
	registeredList  []BrokerAdapter
	registeredByID  = map[string]BrokerAdapter{}
	registeredAlias = map[string]string{}
)

func registerBroker(b BrokerAdapter) {
	registryMu.Lock()
	defer registryMu.Unlock()
	id := strings.ToLower(strings.TrimSpace(b.ID()))
	if _, exists := registeredByID[id]; !exists {
		registeredList = append(registeredList, b)
	}
	registeredByID[id] = b
	registeredAlias[id] = id
	for _, a := range b.Aliases() {
		ak := strings.ToLower(strings.TrimSpace(a))
		if ak != "" {
			registeredAlias[ak] = id
		}
	}
}

func resolveBrokerID(raw string) (string, bool) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	k := strings.ToLower(strings.TrimSpace(raw))
	id, ok := registeredAlias[k]
	return id, ok
}

func allRegisteredBrokers() []BrokerAdapter {
	registryMu.RLock()
	defer registryMu.RUnlock()
	out := make([]BrokerAdapter, len(registeredList))
	copy(out, registeredList)
	return out
}

// resolveTargetBrokers resolves requested broker names ("all", "both", or explicit list).
// For "all"/"both"/empty, selects all brokers that are currently online OR configured with credentials.
func resolveTargetBrokers(requested []string) ([]BrokerAdapter, []string) {
	registryMu.RLock()
	defer registryMu.RUnlock()

	wantAll := len(requested) == 0
	for _, r := range requested {
		k := strings.ToLower(strings.TrimSpace(r))
		if k == "" || k == "all" || k == "both" {
			wantAll = true
			break
		}
	}

	if wantAll {
		var out []BrokerAdapter
		for _, b := range registeredList {
			if b.IsOnline() {
				out = append(out, b)
				continue
			}
			// Include offline brokers that have saved DPAPI credentials so pre-flight auto-login can bring them up
			if _, _, err := credStore.GetBroker(b.ID()); err == nil {
				out = append(out, b)
			}
		}
		if len(out) == 0 {
			// Fallback to gtja + guosheng so caller gets clear offline errors
			for _, id := range []string{"gtja", "guosheng"} {
				if b, ok := registeredByID[id]; ok {
					out = append(out, b)
				}
			}
		}
		return out, nil
	}

	seen := map[string]bool{}
	var out []BrokerAdapter
	var unknown []string
	for _, r := range requested {
		for _, piece := range strings.Split(r, ",") {
			p := strings.ToLower(strings.TrimSpace(piece))
			if p == "" {
				continue
			}
			id, ok := registeredAlias[p]
			if !ok {
				unknown = append(unknown, piece)
				continue
			}
			if !seen[id] {
				seen[id] = true
				out = append(out, registeredByID[id])
			}
		}
	}
	return out, unknown
}

// =========================================================================
// Adapter 1: Guotai Haitong (GTJA RichEZ Qt5 jy.exe)
// =========================================================================

type gtjaAdapter struct{}

func (gtjaAdapter) ID() string          { return "gtja" }
func (gtjaAdapter) DisplayName() string { return "国泰海通" }
func (gtjaAdapter) Aliases() []string   { return []string{"gtja", "guotai", "gtht", "国泰", "国泰海通"} }
func (gtjaAdapter) OrderMode() BrokerExecMode  { return ExecFullFG }
func (gtjaAdapter) CancelMode() BrokerExecMode { return ExecFullFG }
func (gtjaAdapter) IsOnline() bool             { return isGTJALoggedIn() }

func (gtjaAdapter) MainHwnd() uintptr {
	pid := findProcessPID("jy.exe")
	if pid == 0 {
		return 0
	}
	for _, t := range findTopWindowsByPID(pid, false) {
		if strings.Contains(t.Text, "国泰海通") && !strings.Contains(t.Text, "登录") {
			return t.Hwnd
		}
	}
	return 0
}

func (gtjaAdapter) PreFlight() error {
	if !isGTJALoggedIn() {
		r := loginGTJA("")
		if ok, _ := r["ok"].(bool); !ok {
			return fmt.Errorf("gtja auto-login failed: %v", r["err"])
		}
	}
	gtjaDismissModalsWin32()
	return nil
}

func (gtjaAdapter) OrderStep1(spec BrokerOrderSpec) (any, error) {
	fk, navLabel, btnName := "{F1}", "普通买入(F1)", "普通买入"
	if spec.Side == "sell" {
		fk, navLabel, btnName = "{F2}", "普通卖出(F2)", "普通卖出"
	}
	payload := map[string]any{
		"op":        "order_step1",
		"side":      spec.Side,
		"fk":        fk,
		"nav_label": navLabel,
		"btn_name":  btnName,
		"code":      spec.Code,
	}
	r1, err := gtjaW.Call(payload, 10*time.Second)
	if err != nil || func() bool { okV, _ := r1["ok"].(bool); return !okV }() {
		_ = gtjaKeepalivePing()
		r1, err = gtjaW.Call(payload, 10*time.Second)
	}
	if err != nil {
		return nil, err
	}
	if okV, _ := r1["ok"].(bool); !okV {
		return nil, fmt.Errorf("%v", r1["err"])
	}
	return btnName, nil
}

func (gtjaAdapter) OrderStep2(state any, spec BrokerOrderSpec) map[string]any {
	btnName, _ := state.(string)
	if btnName == "" {
		btnName = "普通买入"
		if spec.Side == "sell" {
			btnName = "普通卖出"
		}
	}
	priceStr := ""
	if spec.Price > 0 {
		priceStr = fmt.Sprintf("%.2f", spec.Price)
	}
	qtyStr := ""
	if spec.Qty > 0 {
		qtyStr = strconv.Itoa(spec.Qty)
	}
	r2, err := gtjaW.Call(map[string]any{
		"op":             "order_step2",
		"side":           spec.Side,
		"btn_name":       btnName,
		"code":           spec.Code,
		"price":          priceStr,
		"qty":            qtyStr,
		"do_submit":      spec.DoSubmit,
		"confirm_dialog": spec.ConfirmDialog,
	}, 12*time.Second)
	if err != nil {
		return map[string]any{"ok": false, "broker": "gtja", "err": err.Error()}
	}
	return r2
}

func (gtjaAdapter) CancelStep1(spec BrokerCancelSpec) (any, error) {
	gtjaDismissModalsWin32()
	btnLabel := "全撤(/)"
	switch strings.ToLower(strings.TrimSpace(spec.Scope)) {
	case "buy":
		btnLabel = "撤买([)"
	case "sell":
		btnLabel = "撤卖(])"
	}
	return btnLabel, nil
}

func (gtjaAdapter) CancelStep2(state any, spec BrokerCancelSpec) map[string]any {
	btnLabel, _ := state.(string)
	if btnLabel == "" {
		btnLabel = "全撤(/)"
	}
	res, err := gtjaW.Call(map[string]any{
		"op":             "cancel",
		"btn_label":      btnLabel,
		"confirm_dialog": spec.ConfirmDialog,
	}, 12*time.Second)
	if err != nil {
		return map[string]any{"ok": false, "broker": "gtja", "err": err.Error()}
	}
	return res
}

// =========================================================================
// Adapter 2: Guosheng Rui (TDX V6 embedded trade panel)
// =========================================================================

type guoshengAdapter struct{}

func (guoshengAdapter) ID() string               { return "guosheng" }
func (guoshengAdapter) DisplayName() string      { return "国盛睿" }
func (guoshengAdapter) Aliases() []string        { return []string{"gs", "guosheng", "国盛", "国盛睿"} }
func (guoshengAdapter) OrderMode() BrokerExecMode  { return ExecSplitFG }
func (guoshengAdapter) CancelMode() BrokerExecMode { return ExecSplitFG }

func (guoshengAdapter) IsOnline() bool {
	_, ok := findGuoshengTradeWindow()
	return ok
}

func (guoshengAdapter) MainHwnd() uintptr {
	if gw, ok := findGuoshengTradeWindow(); ok {
		return gw.MainHwnd
	}
	return 0
}

func (guoshengAdapter) PreFlight() error {
	if gw, ok := findGuoshengTradeWindow(); !ok {
		r := loginGuosheng("")
		if okV, _ := r["ok"].(bool); !okV {
			return fmt.Errorf("guosheng auto-login failed: %v", r["err"])
		}
	} else {
		gsDismissAnyDialogs(gw.PID)
		_, _ = gsUnlockIfLocked(gw)
	}
	return nil
}

func (guoshengAdapter) OrderStep1(spec BrokerOrderSpec) (any, error) {
	gw, ok := findGuoshengTradeWindow()
	if !ok {
		return nil, fmt.Errorf("guosheng trade panel not found")
	}
	if err := gsOrderStep1(gw, spec.Side, spec.Code); err != nil {
		return nil, err
	}
	return gw, nil
}

func (guoshengAdapter) OrderStep2(state any, spec BrokerOrderSpec) map[string]any {
	gw, ok := state.(GuoshengWindow)
	if !ok {
		return map[string]any{"ok": false, "broker": "guosheng", "err": "missing guosheng window state"}
	}
	return gsOrderStep2BG(gw, spec.Price, spec.Qty, spec.DoSubmit, spec.ConfirmDialog)
}

func (guoshengAdapter) CancelStep1(spec BrokerCancelSpec) (any, error) {
	gw, ok := findGuoshengTradeWindow()
	if !ok {
		return nil, fmt.Errorf("guosheng trade panel not found")
	}
	if _, err := gsNavigateBGFirst(gw, "cancel"); err != nil {
		return nil, err
	}
	return gw, nil
}

func (guoshengAdapter) CancelStep2(state any, spec BrokerCancelSpec) map[string]any {
	gw, ok := state.(GuoshengWindow)
	if !ok {
		return map[string]any{"ok": false, "broker": "guosheng", "err": "missing guosheng window state"}
	}
	return gsCancelStep2BG(gw, spec.ConfirmDialog)
}

// =========================================================================
// Adapter 3: Tonghuashun Standalone (xiadan.exe — pure background Win32!)
// =========================================================================

type xiadanAdapter struct{}

func (xiadanAdapter) ID() string               { return "xiadan" }
func (xiadanAdapter) DisplayName() string      { return "同花顺独立下单" }
func (xiadanAdapter) Aliases() []string        { return []string{"xiadan", "ths", "citic", "同花顺", "中信"} }
func (xiadanAdapter) OrderMode() BrokerExecMode  { return ExecPureBG }
func (xiadanAdapter) CancelMode() BrokerExecMode { return ExecPureBG }

func (xiadanAdapter) IsOnline() bool {
	pid := findProcessPID(xiadanExe)
	if pid == 0 {
		return false
	}
	_, ok := findMainXiadanWindow(pid)
	return ok
}

func (xiadanAdapter) MainHwnd() uintptr {
	pid := findProcessPID(xiadanExe)
	if pid == 0 {
		return 0
	}
	if w, ok := findMainXiadanWindow(pid); ok {
		return w.Hwnd
	}
	return 0
}

func (xiadanAdapter) PreFlight() error {
	pid := findProcessPID(xiadanExe)
	if pid == 0 {
		return fmt.Errorf("xiadan.exe not running")
	}
	for i := 0; i < 3; i++ {
		dlgs := findVisibleDialogs(pid)
		if len(dlgs) == 0 {
			break
		}
		_, _ = dismissDialog(dlgs[0], true)
		time.Sleep(60 * time.Millisecond)
	}
	return nil
}

func (xiadanAdapter) OrderStep1(spec BrokerOrderSpec) (any, error) {
	pid := findProcessPID(xiadanExe)
	mainWin, ok := findMainXiadanWindow(pid)
	if !ok {
		return nil, fmt.Errorf("xiadan window not found")
	}
	navKey := "F1"
	if spec.Side == "sell" {
		navKey = "F2"
	}
	_ = sendNavKey(mainWin.Hwnd, navKey)
	time.Sleep(140 * time.Millisecond)
	return struct {
		pid  uint32
		hwnd uintptr
	}{pid: pid, hwnd: mainWin.Hwnd}, nil
}

func (xiadanAdapter) OrderStep2(state any, spec BrokerOrderSpec) map[string]any {
	t0 := time.Now()
	st := state.(struct {
		pid  uint32
		hwnd uintptr
	})
	codeEdit, okC := findVisibleEditByCtrlID(st.hwnd, 1032)
	priceEdit, okP := findVisibleEditByCtrlID(st.hwnd, 1033)
	qtyEdit, okQ := findVisibleEditByCtrlID(st.hwnd, 1034)
	submitBtn, okB := findVisibleCtrlByIDAndClass(st.hwnd, 1006, "Button")
	if !okC || !okP || !okQ || !okB {
		return map[string]any{"ok": false, "broker": "xiadan", "err": "missing xiadan controls (1032/1033/1034/1006)"}
	}
	setWindowText(codeEdit.Hwnd, spec.Code)
	time.Sleep(200 * time.Millisecond)
	if spec.Price > 0 {
		setWindowText(priceEdit.Hwnd, fmt.Sprintf("%.2f", spec.Price))
		time.Sleep(40 * time.Millisecond)
	}
	if spec.Qty > 0 {
		setWindowText(qtyEdit.Hwnd, strconv.Itoa(spec.Qty))
		time.Sleep(40 * time.Millisecond)
	}
	var dialogs []any
	contractNo := ""
	submitted := false
	if spec.DoSubmit {
		clickButton(submitBtn.Hwnd)
		submitted = true
		for i := 0; i < 3; i++ {
			var dlgs []WinNode
			dl := time.Now().Add(350 * time.Millisecond)
			for time.Now().Before(dl) {
				dlgs = findVisibleDialogs(st.pid)
				if len(dlgs) > 0 {
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
			if len(dlgs) == 0 {
				break
			}
			snap, _ := inspectDialog(dlgs[0])
			if cn := extractContractNo(snap.Texts); cn != "" {
				contractNo = cn
			}
			if strings.Contains(strings.Join(snap.Texts, " "), "验证码") {
				dialogs = append(dialogs, map[string]any{"dialog": snap, "action": "stopped_captcha"})
				break
			}
			if spec.ConfirmDialog {
				_, act := dismissDialog(dlgs[0], true)
				dialogs = append(dialogs, map[string]any{"dialog": snap, "action": act})
				time.Sleep(50 * time.Millisecond)
			} else {
				dialogs = append(dialogs, map[string]any{"dialog": snap, "action": "left_open"})
				break
			}
		}
	}
	return map[string]any{
		"ok":          true,
		"broker":      "xiadan",
		"submitted":   submitted,
		"dialogs":     dialogs,
		"contract_no": contractNo,
		"elapsed_ms":  time.Since(t0).Milliseconds(),
	}
}

func (xiadanAdapter) CancelStep1(spec BrokerCancelSpec) (any, error) {
	pid := findProcessPID(xiadanExe)
	mainWin, ok := findMainXiadanWindow(pid)
	if !ok {
		return nil, fmt.Errorf("xiadan window not found")
	}
	_ = sendNavKey(mainWin.Hwnd, "F3")
	time.Sleep(150 * time.Millisecond)
	return struct {
		pid  uint32
		hwnd uintptr
	}{pid: pid, hwnd: mainWin.Hwnd}, nil
}

func (xiadanAdapter) CancelStep2(state any, spec BrokerCancelSpec) map[string]any {
	t0 := time.Now()
	st := state.(struct {
		pid  uint32
		hwnd uintptr
	})
	var btnID int32 = 30001
	switch strings.ToLower(strings.TrimSpace(spec.Scope)) {
	case "buy":
		btnID = 30002
	case "sell":
		btnID = 30003
	}
	btn, okB := findVisibleCtrlByIDAndClass(st.hwnd, btnID, "Button")
	if !okB {
		return map[string]any{"ok": false, "broker": "xiadan", "err": fmt.Sprintf("cancel button id=%d not found", btnID)}
	}
	clickButton(btn.Hwnd)
	var dialogs []any
	for i := 0; i < 2; i++ {
		var dlgs []WinNode
		dl := time.Now().Add(300 * time.Millisecond)
		for time.Now().Before(dl) {
			dlgs = findVisibleDialogs(st.pid)
			if len(dlgs) > 0 {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if len(dlgs) == 0 {
			break
		}
		if spec.ConfirmDialog {
			snap, act := dismissDialog(dlgs[0], true)
			dialogs = append(dialogs, map[string]any{"dialog": snap, "action": act})
			time.Sleep(50 * time.Millisecond)
		} else {
			snap, _ := inspectDialog(dlgs[0])
			dialogs = append(dialogs, map[string]any{"dialog": snap, "action": "left_open"})
			break
		}
	}
	return map[string]any{"ok": true, "broker": "xiadan", "dialogs": dialogs, "elapsed_ms": time.Since(t0).Milliseconds()}
}

func init() {
	registerBroker(gtjaAdapter{})
	registerBroker(guoshengAdapter{})
	registerBroker(xiadanAdapter{})
}
