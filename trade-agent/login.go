//go:build windows

package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
	crypt32                = syscall.NewLazyDLL("crypt32.dll")
	procCryptProtectData   = crypt32.NewProc("CryptProtectData")
	procCryptUnprotectData = crypt32.NewProc("CryptUnprotectData")
	loginKernel32          = syscall.NewLazyDLL("kernel32.dll")
	procLocalFree          = loginKernel32.NewProc("LocalFree")
	loginUser32            = syscall.NewLazyDLL("user32.dll")
	procLoginKeybdEvent    = loginUser32.NewProc("keybd_event")
)

const (
	cryptProtectUIForbidden = 0x1
	defaultGTJAExe          = `C:\GTJA\RichEZ\newVer\RichEZ\Bin\jy.exe`
	defaultGuoshengExe      = `C:\zd_gszq_gm\TdxW.exe`
)

type dataBlob struct {
	cbData uint32
	pbData *byte
}

func dpapiEncrypt(plain []byte) (string, error) {
	if len(plain) == 0 {
		return "", fmt.Errorf("empty secret")
	}
	in := dataBlob{cbData: uint32(len(plain)), pbData: &plain[0]}
	var out dataBlob
	r, _, err := procCryptProtectData.Call(
		uintptr(unsafe.Pointer(&in)),
		0, 0, 0, 0,
		cryptProtectUIForbidden,
		uintptr(unsafe.Pointer(&out)),
	)
	if r == 0 {
		return "", fmt.Errorf("CryptProtectData failed: %v", err)
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData)))
	buf := unsafe.Slice(out.pbData, out.cbData)
	cp := make([]byte, len(buf))
	copy(cp, buf)
	return base64.StdEncoding.EncodeToString(cp), nil
}

func dpapiDecrypt(b64 string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil || len(raw) == 0 {
		return "", fmt.Errorf("invalid encrypted secret")
	}
	in := dataBlob{cbData: uint32(len(raw)), pbData: &raw[0]}
	var out dataBlob
	r, _, callErr := procCryptUnprotectData.Call(
		uintptr(unsafe.Pointer(&in)),
		0, 0, 0, 0,
		cryptProtectUIForbidden,
		uintptr(unsafe.Pointer(&out)),
	)
	if r == 0 {
		return "", fmt.Errorf("CryptUnprotectData failed: %v", callErr)
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData)))
	buf := unsafe.Slice(out.pbData, out.cbData)
	return string(buf), nil
}

type BrokerCredential struct {
	PasswordDPAPI string `json:"password_dpapi_b64"`
	ExePath       string `json:"exe_path,omitempty"`
	UpdatedAt     string `json:"updated_at"`
}

type AutoLoginConfig struct {
	Enabled      bool   `json:"enabled"`
	Time         string `json:"time"`          // HH:MM local time, e.g. "08:55"
	WeekdaysOnly bool   `json:"weekdays_only"` // Mon-Fri only
}

type CredentialStoreData struct {
	AutoLogin AutoLoginConfig              `json:"auto_login"`
	Brokers   map[string]*BrokerCredential `json:"brokers"`
}

type CredentialStore struct {
	mu           sync.Mutex
	path         string
	data         CredentialStoreData
	lastAutoDate string
	lastAutoAt   string
	lastAutoRes  map[string]any
}

var credStore = newCredentialStore()

func credentialsFilePath() string {
	dir := os.Getenv("LOCALAPPDATA")
	if dir == "" {
		dir = `C:\hongjing`
	} else {
		dir = filepath.Join(dir, "trade-agent")
	}
	_ = os.MkdirAll(dir, 0755)
	return filepath.Join(dir, "credentials.json")
}

func newCredentialStore() *CredentialStore {
	cs := &CredentialStore{
		path: credentialsFilePath(),
		data: CredentialStoreData{
			AutoLogin: AutoLoginConfig{
				Enabled:      true,
				Time:         "08:55",
				WeekdaysOnly: true,
			},
			Brokers: map[string]*BrokerCredential{},
		},
	}
	cs.loadLocked()
	return cs
}

func (cs *CredentialStore) loadLocked() {
	raw, err := os.ReadFile(cs.path)
	if err != nil {
		return
	}
	var d CredentialStoreData
	if json.Unmarshal(raw, &d) == nil {
		if d.Brokers == nil {
			d.Brokers = map[string]*BrokerCredential{}
		}
		if strings.TrimSpace(d.AutoLogin.Time) == "" {
			d.AutoLogin.Time = "08:55"
		}
		cs.data = d
	}
}

func (cs *CredentialStore) saveLocked() error {
	raw, err := json.MarshalIndent(cs.data, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(cs.path, raw, 0600)
}

func normalizeBrokerName(b string) string {
	switch strings.ToLower(strings.TrimSpace(b)) {
	case "gtja", "guotai", "fuyi", "jy":
		return "gtja"
	case "guosheng", "gs", "gsr":
		return "guosheng"
	default:
		return strings.ToLower(strings.TrimSpace(b))
	}
}

func defaultExeForBroker(b string) string {
	switch b {
	case "gtja":
		return defaultGTJAExe
	case "guosheng":
		return defaultGuoshengExe
	default:
		return ""
	}
}

func (cs *CredentialStore) SetBroker(broker, password, exePath string) error {
	b := normalizeBrokerName(broker)
	if b != "gtja" && b != "guosheng" {
		return fmt.Errorf("unsupported broker %q (supported: gtja, guosheng)", broker)
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cur := cs.data.Brokers[b]
	if cur == nil {
		cur = &BrokerCredential{ExePath: defaultExeForBroker(b)}
	}
	if strings.TrimSpace(password) != "" {
		enc, err := dpapiEncrypt([]byte(strings.TrimSpace(password)))
		if err != nil {
			return err
		}
		cur.PasswordDPAPI = enc
	}
	if strings.TrimSpace(exePath) != "" {
		cur.ExePath = strings.TrimSpace(exePath)
	}
	if cur.ExePath == "" {
		cur.ExePath = defaultExeForBroker(b)
	}
	if cur.PasswordDPAPI == "" {
		return fmt.Errorf("password required")
	}
	cur.UpdatedAt = time.Now().Format(time.RFC3339)
	cs.data.Brokers[b] = cur
	return cs.saveLocked()
}

func (cs *CredentialStore) GetBroker(broker string) (password string, exePath string, err error) {
	b := normalizeBrokerName(broker)
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cur := cs.data.Brokers[b]
	if cur == nil || cur.PasswordDPAPI == "" {
		return "", defaultExeForBroker(b), fmt.Errorf("no saved password for %s", b)
	}
	pw, err := dpapiDecrypt(cur.PasswordDPAPI)
	if err != nil {
		return "", cur.ExePath, err
	}
	exe := cur.ExePath
	if exe == "" {
		exe = defaultExeForBroker(b)
	}
	return pw, exe, nil
}

func (cs *CredentialStore) SetAutoLogin(enabled *bool, timeStr string, weekdaysOnly *bool) error {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if enabled != nil {
		cs.data.AutoLogin.Enabled = *enabled
	}
	if t := strings.TrimSpace(timeStr); t != "" {
		if _, err := time.Parse("15:04", t); err != nil {
			return fmt.Errorf("invalid time %q, expected HH:MM", t)
		}
		cs.data.AutoLogin.Time = t
	}
	if weekdaysOnly != nil {
		cs.data.AutoLogin.WeekdaysOnly = *weekdaysOnly
	}
	return cs.saveLocked()
}

func (cs *CredentialStore) Status() map[string]any {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	brokers := map[string]any{}
	for _, b := range []string{"gtja", "guosheng"} {
		if cur, ok := cs.data.Brokers[b]; ok && cur != nil {
			brokers[b] = map[string]any{
				"configured": cur.PasswordDPAPI != "",
				"exe_path":   cur.ExePath,
				"updated_at": cur.UpdatedAt,
			}
		} else {
			brokers[b] = map[string]any{
				"configured": false,
				"exe_path":   defaultExeForBroker(b),
				"updated_at": "",
			}
		}
	}
	return map[string]any{
		"store_path":     cs.path,
		"encryption":     "windows_dpapi_current_user",
		"auto_login":     cs.data.AutoLogin,
		"brokers":        brokers,
		"last_auto_date": cs.lastAutoDate,
		"last_auto_at":   cs.lastAutoAt,
		"last_auto_res":  cs.lastAutoRes,
	}
}

func sendEnterKey() {
	const vkReturn = 0x0D
	const keyeventfKeyUp = 0x0002
	_, _, _ = procLoginKeybdEvent.Call(vkReturn, 0, 0, 0)
	time.Sleep(30 * time.Millisecond)
	_, _, _ = procLoginKeybdEvent.Call(vkReturn, 0, keyeventfKeyUp, 0)
}

func sendVK(vk uintptr, holdShift bool) {
	const vkShift = 0x10
	const keyeventfKeyUp = 0x0002
	if holdShift {
		_, _, _ = procLoginKeybdEvent.Call(vkShift, 0, 0, 0)
		time.Sleep(15 * time.Millisecond)
	}
	_, _, _ = procLoginKeybdEvent.Call(vk, 0, 0, 0)
	time.Sleep(25 * time.Millisecond)
	_, _, _ = procLoginKeybdEvent.Call(vk, 0, keyeventfKeyUp, 0)
	if holdShift {
		time.Sleep(15 * time.Millisecond)
		_, _, _ = procLoginKeybdEvent.Call(vkShift, 0, keyeventfKeyUp, 0)
	}
}

func clearPasswordField() {
	const vkEnd = 0x23
	const vkBack = 0x08
	sendVK(vkEnd, false)
	time.Sleep(20 * time.Millisecond)
	for i := 0; i < 16; i++ {
		sendVK(vkBack, false)
		time.Sleep(15 * time.Millisecond)
	}
}

func sendPasswordKeys(pw string) {
	// Prefer native Win32 keybd_event with steady inter-key delay so broker
	// security password controls (e.g. TdxW) never drop digits.
	allAlnum := true
	for _, ch := range pw {
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')) {
			allAlnum = false
			break
		}
	}
	if allAlnum {
		for _, ch := range pw {
			switch {
			case ch >= '0' && ch <= '9':
				sendVK(uintptr(ch), false)
			case ch >= 'a' && ch <= 'z':
				sendVK(uintptr(ch-'a'+'A'), false)
			case ch >= 'A' && ch <= 'Z':
				sendVK(uintptr(ch), true)
			}
			time.Sleep(45 * time.Millisecond)
		}
		return
	}
	// Fallback for passwords containing punctuation: SendKeys
	var b strings.Builder
	for _, ch := range pw {
		switch ch {
		case '+', '^', '%', '~', '(', ')', '{', '}', '[', ']':
			b.WriteByte('{')
			b.WriteRune(ch)
			b.WriteByte('}')
		default:
			b.WriteRune(ch)
		}
	}
	escaped := strings.ReplaceAll(b.String(), "'", "''")
	ps := fmt.Sprintf("Add-Type -AssemblyName System.Windows.Forms; [System.Windows.Forms.SendKeys]::SendWait('%s')", escaped)
	cmd := exec.Command("powershell", "-NoProfile", "-Command", ps)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	_ = cmd.Run()
}

func launchProcess(exePath string) error {
	if exePath == "" {
		return fmt.Errorf("exe_path is empty")
	}
	if _, err := os.Stat(exePath); err != nil {
		return fmt.Errorf("exe not found: %s", exePath)
	}
	const (
		createNewProcessGroup  = 0x00000200
		createBreakawayFromJob = 0x01000000
	)
	cmd := exec.Command(exePath)
	cmd.Dir = filepath.Dir(exePath)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: createNewProcessGroup | createBreakawayFromJob,
	}
	if err := cmd.Start(); err != nil {
		// Fallback without breakaway flag if parent job disallows breakaway
		cmd2 := exec.Command(exePath)
		cmd2.Dir = filepath.Dir(exePath)
		cmd2.SysProcAttr = &syscall.SysProcAttr{
			CreationFlags: createNewProcessGroup,
		}
		return cmd2.Start()
	}
	return nil
}

var loginOpMu sync.Mutex

func loginGTJA(overridePassword string) map[string]any {
	loginOpMu.Lock()
	defer loginOpMu.Unlock()

	pw := strings.TrimSpace(overridePassword)
	var exePath string
	var err error
	if pw == "" {
		pw, exePath, err = credStore.GetBroker("gtja")
		if err != nil {
			return map[string]any{"ok": false, "broker": "gtja", "err": err.Error()}
		}
	} else {
		_, exePath, _ = credStore.GetBroker("gtja")
		if exePath == "" {
			exePath = defaultGTJAExe
		}
	}

	// Check if already logged in
	if isGTJALoggedIn() {
		return map[string]any{"ok": true, "broker": "gtja", "already_logged_in": true}
	}

	// Find or launch jy.exe login window
	findLoginWin := func() (WinNode, bool) {
		pid := findProcessPID("jy.exe")
		if pid == 0 {
			return WinNode{}, false
		}
		for _, w := range findTopWindowsByPID(pid, false) {
			if strings.Contains(w.Text, "登录") {
				return w, true
			}
		}
		return WinNode{}, false
	}

	loginWin, ok := findLoginWin()
	if !ok {
		if err := launchProcess(exePath); err != nil {
			return map[string]any{"ok": false, "broker": "gtja", "err": "launch failed: " + err.Error()}
		}
		deadline := time.Now().Add(18 * time.Second)
		for time.Now().Before(deadline) {
			if isGTJALoggedIn() {
				return map[string]any{"ok": true, "broker": "gtja", "already_logged_in": true}
			}
			if w, found := findLoginWin(); found {
				loginWin = w
				ok = true
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		if !ok {
			return map[string]any{"ok": false, "broker": "gtja", "err": "gtja login window not found after launch"}
		}
	}

	focusWindow(loginWin.Hwnd)
	time.Sleep(250 * time.Millisecond)
	rc := getRect(loginWin.Hwnd)
	w := float64(rc.Right - rc.Left)
	h := float64(rc.Bottom - rc.Top)

	// Password box (approx 430/700, 190/430)
	pwX := int32(float64(rc.Left) + w*0.614)
	pwY := int32(float64(rc.Top) + h*0.442)
	gsClickAt(pwX, pwY, false)
	time.Sleep(150 * time.Millisecond)
	clearPasswordField()
	time.Sleep(80 * time.Millisecond)
	sendPasswordKeys(pw)
	time.Sleep(300 * time.Millisecond)

	// Login button (approx 480/700, 365/430)
	btnX := int32(float64(rc.Left) + w*0.686)
	btnY := int32(float64(rc.Top) + h*0.849)
	gsClickAt(btnX, btnY, false)
	time.Sleep(400 * time.Millisecond)
	sendEnterKey()

	// Wait for main window & dismiss post-login notice dialogs ("提示")
	dismissed := 0
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		pid := findProcessPID("jy.exe")
		if pid != 0 {
			tops := findTopWindowsByPID(pid, false)
			hasMain := false
			for _, t := range tops {
				if t.Text == "国泰海通交易" {
					hasMain = true
				}
			}
			for _, t := range tops {
				if t.Text == "提示" {
					focusWindow(t.Hwnd)
					time.Sleep(120 * time.Millisecond)
					sendEnterKey()
					dismissed++
					time.Sleep(400 * time.Millisecond)
				}
			}
			if hasMain {
				// One more brief check for delayed notice dialog
				time.Sleep(800 * time.Millisecond)
				for _, t := range findTopWindowsByPID(pid, false) {
					if t.Text == "提示" {
						focusWindow(t.Hwnd)
						time.Sleep(120 * time.Millisecond)
						sendEnterKey()
						dismissed++
					}
				}
				riskMgr.LogAudit("gtja_login", true, map[string]any{"dismissed_dialogs": dismissed}, "")
				return map[string]any{"ok": true, "broker": "gtja", "logged_in": true, "dismissed_dialogs": dismissed}
			}
		}
		time.Sleep(600 * time.Millisecond)
	}
	riskMgr.LogAudit("gtja_login", false, nil, "timeout waiting for main window")
	return map[string]any{"ok": false, "broker": "gtja", "err": "timeout waiting for 国泰海通交易 main window"}
}

func isGTJALoggedIn() bool {
	pid := findProcessPID("jy.exe")
	if pid == 0 {
		return false
	}
	for _, w := range findTopWindowsByPID(pid, false) {
		if w.Text == "国泰海通交易" {
			return true
		}
	}
	return false
}

func loginGuosheng(overridePassword string) map[string]any {
	loginOpMu.Lock()
	defer loginOpMu.Unlock()

	pw := strings.TrimSpace(overridePassword)
	var exePath string
	var err error
	if pw == "" {
		pw, exePath, err = credStore.GetBroker("guosheng")
		if err != nil {
			return map[string]any{"ok": false, "broker": "guosheng", "err": err.Error()}
		}
	} else {
		_, exePath, _ = credStore.GetBroker("guosheng")
		if exePath == "" {
			exePath = defaultGuoshengExe
		}
	}

	if _, online := findGuoshengTradeWindow(); online {
		return map[string]any{"ok": true, "broker": "guosheng", "already_logged_in": true}
	}

	findGSLoginWin := func() (WinNode, bool) {
		for _, w := range findAllTopWindows(false) {
			if strings.Contains(w.Text, "国盛睿") && w.Class == "#32770" {
				return w, true
			}
		}
		return WinNode{}, false
	}

	loginWin, ok := findGSLoginWin()
	if !ok {
		if err := launchProcess(exePath); err != nil {
			return map[string]any{"ok": false, "broker": "guosheng", "err": "launch failed: " + err.Error()}
		}
		deadline := time.Now().Add(18 * time.Second)
		for time.Now().Before(deadline) {
			if _, online := findGuoshengTradeWindow(); online {
				return map[string]any{"ok": true, "broker": "guosheng", "already_logged_in": true}
			}
			if w, found := findGSLoginWin(); found {
				loginWin = w
				ok = true
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		if !ok {
			return map[string]any{"ok": false, "broker": "guosheng", "err": "guosheng login window not found after launch"}
		}
	}

	// Dismiss any leftover login error popup (e.g. "登录交易失败!") before typing
	for _, t := range findAllTopWindows(false) {
		if t.Class == "#32770" && (strings.Contains(t.Text, "登录交易失败") || strings.Contains(t.Text, "消息标题") || strings.Contains(t.Text, "提示")) {
			focusWindow(t.Hwnd)
			time.Sleep(120 * time.Millisecond)
			sendEnterKey()
			time.Sleep(300 * time.Millisecond)
		}
	}

	focusWindow(loginWin.Hwnd)
	time.Sleep(300 * time.Millisecond)
	rc := getRect(loginWin.Hwnd)
	w := float64(rc.Right - rc.Left)
	h := float64(rc.Bottom - rc.Top)

	// Password box (approx 500/784, 200/425)
	pwX := int32(float64(rc.Left) + w*0.638)
	pwY := int32(float64(rc.Top) + h*0.471)
	gsClickAt(pwX, pwY, false)
	time.Sleep(180 * time.Millisecond)
	clearPasswordField()
	time.Sleep(80 * time.Millisecond)
	sendPasswordKeys(pw)
	time.Sleep(300 * time.Millisecond)

	// Login button (approx 456/784, 312/425)
	btnX := int32(float64(rc.Left) + w*0.582)
	btnY := int32(float64(rc.Top) + h*0.734)
	gsClickAt(btnX, btnY, false)

	dismissed := 0
	deadline := time.Now().Add(22 * time.Second)
	for time.Now().Before(deadline) {
		// Dismiss announcement dialog if popped up (e.g. "消息标题:国盛证券股份有限公司")
		for _, t := range findAllTopWindows(false) {
			if t.Class == "#32770" && (strings.Contains(t.Text, "消息标题") || strings.Contains(t.Text, "国盛证券")) {
				focusWindow(t.Hwnd)
				time.Sleep(120 * time.Millisecond)
				sendEnterKey()
				dismissed++
				time.Sleep(450 * time.Millisecond)
			}
		}
		if gw, online := findGuoshengTradeWindow(); online {
			// Pre-open the buy order form (12005) & close news toast so first order never hits the welcome screen
			time.Sleep(250 * time.Millisecond)
			_, _ = gsNavigateBGFirst(gw, "buy")
			riskMgr.LogAudit("gs_login", true, map[string]any{"pid": gw.PID, "dismissed_dialogs": dismissed}, "")
			return map[string]any{"ok": true, "broker": "guosheng", "logged_in": true, "pid": gw.PID, "dismissed_dialogs": dismissed}
		}
		time.Sleep(600 * time.Millisecond)
	}
	riskMgr.LogAudit("gs_login", false, nil, "timeout waiting for guosheng trade panel")
	return map[string]any{"ok": false, "broker": "guosheng", "err": "timeout waiting for guosheng trade panel"}
}

func loginAllConfigured() map[string]any {
	results := map[string]any{}
	allOK := true
	for _, b := range []string{"gtja", "guosheng"} {
		if _, _, err := credStore.GetBroker(b); err != nil {
			results[b] = map[string]any{"skipped": true, "reason": "not configured"}
			continue
		}
		var r map[string]any
		switch b {
		case "gtja":
			r = loginGTJA("")
		case "guosheng":
			r = loginGuosheng("")
		}
		if okVal, _ := r["ok"].(bool); !okVal {
			allOK = false
		}
		results[b] = r
	}
	return map[string]any{"ok": allOK, "results": results}
}

func startDailyAutoLoginLoop() {
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			now := time.Now()
			today := now.Format("2006-01-02")

			credStore.mu.Lock()
			cfg := credStore.data.AutoLogin
			alreadyRan := (credStore.lastAutoDate == today)
			credStore.mu.Unlock()

			if !cfg.Enabled || alreadyRan {
				continue
			}
			if cfg.WeekdaysOnly && (now.Weekday() == time.Saturday || now.Weekday() == time.Sunday) {
				continue
			}
			targetHM := strings.TrimSpace(cfg.Time)
			if targetHM == "" {
				targetHM = "08:55"
			}
			nowHM := now.Format("15:04")
			// Trigger within a 30-minute window starting at targetHM (e.g. 08:55..09:25)
			tParsed, err := time.Parse("15:04", targetHM)
			if err != nil {
				continue
			}
			targetToday := time.Date(now.Year(), now.Month(), now.Day(), tParsed.Hour(), tParsed.Minute(), 0, 0, now.Location())
			if now.Before(targetToday) || now.After(targetToday.Add(30*time.Minute)) {
				_ = nowHM
				continue
			}

			res := loginAllConfigured()
			credStore.mu.Lock()
			credStore.lastAutoDate = today
			credStore.lastAutoAt = time.Now().Format(time.RFC3339)
			credStore.lastAutoRes = res
			credStore.mu.Unlock()
		}
	}()
}

// HTTP handlers

func handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "auth": credStore.Status()})
}

func handleAuthSet(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Broker   string `json:"broker"`
		Password string `json:"password"`
		ExePath  string `json:"exe_path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "err": "invalid json: " + err.Error()})
		return
	}
	if err := credStore.SetBroker(req.Broker, req.Password, req.ExePath); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "err": err.Error()})
		return
	}
	riskMgr.LogAudit("auth_set", true, map[string]any{"broker": normalizeBrokerName(req.Broker)}, "")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"broker":  normalizeBrokerName(req.Broker),
		"updated": true,
		"auth":    credStore.Status(),
	})
}

func handleAuthConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enabled      *bool  `json:"enabled"`
		Time         string `json:"time"`
		WeekdaysOnly *bool  `json:"weekdays_only"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "err": "invalid json: " + err.Error()})
		return
	}
	if err := credStore.SetAutoLogin(req.Enabled, req.Time, req.WeekdaysOnly); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "err": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "auth": credStore.Status()})
}

func handleGTJALogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	res := loginGTJA(req.Password)
	st := http.StatusOK
	if okVal, _ := res["ok"].(bool); !okVal {
		st = http.StatusInternalServerError
	}
	writeJSON(w, st, res)
}

func handleGSLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	res := loginGuosheng(req.Password)
	st := http.StatusOK
	if okVal, _ := res["ok"].(bool); !okVal {
		st = http.StatusInternalServerError
	}
	writeJSON(w, st, res)
}

func handleAuthLoginAll(w http.ResponseWriter, r *http.Request) {
	res := loginAllConfigured()
	writeJSON(w, http.StatusOK, res)
}
