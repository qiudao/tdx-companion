package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed oms.html
var omsHTML []byte

// ---------------- Persistent tdx-trade --rpc Bridge ----------------

type omsRPCBridge struct {
	mu      sync.Mutex
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	scanner *bufio.Scanner
	ready   bool
	lastErr string
}

func newOMSRPCBridge() *omsRPCBridge {
	return &omsRPCBridge{}
}

func findTdxTradeBin() string {
	if p := strings.TrimSpace(os.Getenv("TDX_TRADE_BIN")); p != "" {
		return p
	}
	if home, err := os.UserHomeDir(); err == nil {
		cand := filepath.Join(home, ".local", "bin", "tdx-trade")
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	if p, err := exec.LookPath("tdx-trade"); err == nil {
		return p
	}
	return "tdx-trade"
}

func (b *omsRPCBridge) ensureStartedLocked() error {
	if b.cmd != nil && b.cmd.Process != nil && b.stdin != nil && b.scanner != nil {
		return nil
	}
	bin := findTdxTradeBin()
	cmd := exec.Command(bin, "--rpc")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		b.lastErr = err.Error()
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		b.lastErr = err.Error()
		return err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		b.lastErr = err.Error()
		return fmt.Errorf("启动 tdx-trade --rpc 失败 (%s): %w", bin, err)
	}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	// Read initial ready banner
	if sc.Scan() {
		b.ready = true
	}
	b.cmd = cmd
	b.stdin = stdin
	b.scanner = sc
	b.lastErr = ""
	return nil
}

func (b *omsRPCBridge) resetLocked() {
	if b.stdin != nil {
		_ = b.stdin.Close()
	}
	if b.cmd != nil && b.cmd.Process != nil {
		_ = b.cmd.Process.Kill()
		_, _ = b.cmd.Process.Wait()
	}
	b.cmd = nil
	b.stdin = nil
	b.scanner = nil
	b.ready = false
}

func omsGenID() string {
	var buf [6]byte
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

func (b *omsRPCBridge) Call(req map[string]any, timeout time.Duration) (map[string]any, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if err := b.ensureStartedLocked(); err != nil {
		return nil, err
	}
	reqID := omsGenID()
	req["id"] = reqID
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if _, err := b.stdin.Write(append(raw, '\n')); err != nil {
		b.resetLocked()
		if err2 := b.ensureStartedLocked(); err2 != nil {
			return nil, err2
		}
		if _, err2 := b.stdin.Write(append(raw, '\n')); err2 != nil {
			b.resetLocked()
			return nil, err2
		}
	}

	type readRes struct {
		line string
		ok   bool
		err  error
	}
	ch := make(chan readRes, 1)
	go func(sc *bufio.Scanner) {
		for sc.Scan() {
			txt := strings.TrimSpace(sc.Text())
			if txt == "" {
				continue
			}
			ch <- readRes{line: txt, ok: true}
			return
		}
		ch <- readRes{ok: false, err: sc.Err()}
	}(b.scanner)

	select {
	case rr := <-ch:
		if !rr.ok {
			b.resetLocked()
			if rr.err != nil {
				return nil, rr.err
			}
			return nil, fmt.Errorf("tdx-trade --rpc 连接中断")
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(rr.line), &out); err != nil {
			return nil, fmt.Errorf("解析 RPC 响应失败: %w", err)
		}
		return out, nil
	case <-time.After(timeout):
		b.resetLocked()
		return nil, fmt.Errorf("调用 %v 超时 (%s)", req["op"], timeout)
	}
}

// ---------------- Persistent OMS State & Cross-Market Accounts ----------------

type OMSRiskConfig struct {
	MaxSingleAmount float64 `json:"max_single_amount"`
	CooldownSec     int     `json:"cooldown_sec"`
	RequireConfirm  bool    `json:"require_confirm"`
	GlobalBuyLocked bool    `json:"global_buy_locked"`
	FXUsdCny        float64 `json:"fx_usd_cny"`
	FXHkdCny        float64 `json:"fx_hkd_cny"`
}

type BrokerOverride struct {
	TotalAssets   float64 `json:"total_assets"`
	AvailableCash float64 `json:"available_cash"`
	MarketValue   float64 `json:"market_value"`
	Note          string  `json:"note,omitempty"`
}

type ExternalAccount struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	Market    string  `json:"market"`   // 美港股 | 加密 | 链上 | 银行/现金 | 其他A股
	Currency  string  `json:"currency"` // CNY | USD | HKD
	Balance   float64 `json:"balance"`
	Source    string  `json:"source"`            // manual | hyperliquid
	Address   string  `json:"address,omitempty"` // optional read-only 0x address for Hyperliquid
	Note      string  `json:"note,omitempty"`
	UpdatedAt string  `json:"updated_at,omitempty"`
	LastErr   string  `json:"last_err,omitempty"`
}

type OMSChildResult struct {
	Broker    string `json:"broker"`
	Name      string `json:"name,omitempty"`
	Qty       int    `json:"qty"`
	Amount    float64 `json:"amount"`
	OK        bool   `json:"ok"`
	Submitted bool   `json:"submitted"`
	ElapsedMs int64  `json:"elapsed_ms"`
	Err       string `json:"err,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

type OMSHistoryItem struct {
	ID            string           `json:"id"`
	Time          string           `json:"time"`
	Op            string           `json:"op"` // buy | sell | cancel | login
	Code          string           `json:"code,omitempty"`
	Name          string           `json:"name,omitempty"`
	Price         float64          `json:"price,omitempty"`
	AllocMode     string           `json:"alloc_mode,omitempty"`
	PrefillOnly   bool             `json:"prefill_only,omitempty"`
	TotalQty      int              `json:"total_qty,omitempty"`
	TotalAmount   float64          `json:"total_amount,omitempty"`
	OK            bool             `json:"ok"`
	TotalMs       int64            `json:"total_ms"`
	Children      []OMSChildResult `json:"children"`
	FailedBrokers []string         `json:"failed_brokers,omitempty"`
	Note          string           `json:"note,omitempty"`
}

type OMSPersistState struct {
	Risk             OMSRiskConfig             `json:"risk"`
	BrokerOverrides  map[string]BrokerOverride `json:"broker_overrides"`
	ExternalAccounts []ExternalAccount         `json:"external_accounts"`
	History          []OMSHistoryItem          `json:"history"`
}

type OMSBrokerView struct {
	ID             string  `json:"id"`
	Name           string  `json:"name"`
	Online         bool    `json:"online"`
	Configured     bool    `json:"configured"`
	OrderMode      string  `json:"order_mode"`
	CancelMode     string  `json:"cancel_mode"`
	Hwnd           int64   `json:"hwnd"`
	TotalAssets    float64 `json:"total_assets"`
	NetAssets      float64 `json:"net_assets"`
	MarketValue    float64 `json:"market_value"`
	AvailableCash  float64 `json:"available_cash"`
	FundsSource    string  `json:"funds_source"` // live | override | none
	UpdatedAt      string  `json:"updated_at"`
	AccountLabel   string  `json:"account_label,omitempty"`
	RawSummaryText string  `json:"raw_summary_text,omitempty"`
}

type OMSEngine struct {
	mu           sync.Mutex
	rpc          *omsRPCBridge
	statePath    string
	state        OMSPersistState
	lastOrderAt  time.Time
	cachedBroker []OMSBrokerView
	cachedAt     time.Time
	httpClient   *http.Client
}

func newOMSEngine() *OMSEngine {
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".tdx_local_data")
	_ = os.MkdirAll(dir, 0755)
	eng := &OMSEngine{
		rpc:        newOMSRPCBridge(),
		statePath:  filepath.Join(dir, "oms_state.json"),
		httpClient: &http.Client{Timeout: 8 * time.Second},
	}
	eng.loadStateLocked()
	return eng
}

func (e *OMSEngine) loadStateLocked() {
	def := OMSPersistState{
		Risk: OMSRiskConfig{
			MaxSingleAmount: 200000,
			CooldownSec:     3,
			RequireConfirm:  true,
			GlobalBuyLocked: false,
			FXUsdCny:        7.25,
			FXHkdCny:        0.93,
		},
		BrokerOverrides: map[string]BrokerOverride{},
		ExternalAccounts: []ExternalAccount{
			{ID: "ibkr", Name: "盈透证券 (IBKR)", Market: "美港股", Currency: "USD", Balance: 0, Source: "manual", Note: "可随时在右上角更新余额"},
			{ID: "binance", Name: "币安 (Binance)", Market: "加密", Currency: "USD", Balance: 0, Source: "manual", Note: "USDT / 现货总估值"},
			{ID: "hyperliquid", Name: "Hyperliquid", Market: "链上", Currency: "USD", Balance: 0, Source: "manual", Note: "填入 0x 地址可自动实时读链上净值"},
			{ID: "hsbc_hk", Name: "香港汇丰 One", Market: "银行/现金", Currency: "HKD", Balance: 0, Source: "manual", Note: "港币/美元活期折合"},
		},
		History: []OMSHistoryItem{},
	}
	raw, err := os.ReadFile(e.statePath)
	if err != nil {
		e.state = def
		e.saveStateLocked()
		return
	}
	var loaded OMSPersistState
	if err := json.Unmarshal(raw, &loaded); err != nil {
		e.state = def
		return
	}
	if loaded.Risk.MaxSingleAmount <= 0 {
		loaded.Risk.MaxSingleAmount = def.Risk.MaxSingleAmount
	}
	if loaded.Risk.FXUsdCny <= 0 {
		loaded.Risk.FXUsdCny = 7.25
	}
	if loaded.Risk.FXHkdCny <= 0 {
		loaded.Risk.FXHkdCny = 0.93
	}
	if loaded.BrokerOverrides == nil {
		loaded.BrokerOverrides = map[string]BrokerOverride{}
	}
	if loaded.ExternalAccounts == nil {
		loaded.ExternalAccounts = def.ExternalAccounts
	}
	if loaded.History == nil {
		loaded.History = []OMSHistoryItem{}
	}
	e.state = loaded
}

func (e *OMSEngine) saveStateLocked() {
	if len(e.state.History) > 100 {
		e.state.History = e.state.History[:100]
	}
	raw, err := json.MarshalIndent(e.state, "", "  ")
	if err == nil {
		_ = os.WriteFile(e.statePath, raw, 0644)
	}
}

var (
	reTotalAsset = regexp.MustCompile(`总资产[:：]\s*([0-9,]+\.?[0-9]*)`)
	reNetAsset   = regexp.MustCompile(`净资产[:：]\s*([0-9,]+\.?[0-9]*)`)
	reMktVal     = regexp.MustCompile(`市值[:：]\s*([0-9,]+\.?[0-9]*)`)
	reAvailCash  = regexp.MustCompile(`可用[:：]\s*([0-9,]+\.?[0-9]*)`)
)

func parseCommaFloat(s string) float64 {
	s = strings.ReplaceAll(strings.TrimSpace(s), ",", "")
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

func extractRegexFloat(re *regexp.Regexp, txt string) float64 {
	m := re.FindStringSubmatch(txt)
	if len(m) == 2 {
		return parseCommaFloat(m[1])
	}
	return 0
}

func (e *OMSEngine) refreshBrokers(force bool) ([]OMSBrokerView, string) {
	e.mu.Lock()
	if !force && len(e.cachedBroker) > 0 && time.Since(e.cachedAt) < 12*time.Second {
		cp := append([]OMSBrokerView(nil), e.cachedBroker...)
		e.mu.Unlock()
		return cp, ""
	}
	overrides := map[string]BrokerOverride{}
	for k, v := range e.state.BrokerOverrides {
		overrides[k] = v
	}
	e.mu.Unlock()

	brRes, err1 := e.rpc.Call(map[string]any{"op": "brokers"}, 10*time.Second)
	fnRes, _ := e.rpc.Call(map[string]any{"op": "funds"}, 10*time.Second)

	if err1 != nil {
		e.mu.Lock()
		cp := append([]OMSBrokerView(nil), e.cachedBroker...)
		e.mu.Unlock()
		return cp, err1.Error()
	}

	var views []OMSBrokerView
	if list, ok := brRes["brokers"].([]any); ok {
		for _, it := range list {
			m, ok := it.(map[string]any)
			if !ok {
				continue
			}
			id := fmt.Sprint(m["id"])
			v := OMSBrokerView{
				ID:          id,
				Name:        fmt.Sprint(m["name"]),
				Online:      asBool(m["online"]),
				Configured:  asBool(m["configured"]),
				OrderMode:   fmt.Sprint(m["order_mode"]),
				CancelMode:  fmt.Sprint(m["cancel_mode"]),
				Hwnd:        int64(asFloat(m["hwnd"])),
				FundsSource: "none",
			}

			// Extract live funds from trade.summary payload
			if fnRes != nil {
				if bm, ok := fnRes[id].(map[string]any); ok {
					if u, ok := fnRes[id+"_updated_at"].(string); ok {
						v.UpdatedAt = u
					}
					if sm, ok := bm["summary"].(map[string]any); ok {
						if txts, ok := sm["texts"].([]any); ok {
							var joined []string
							for _, t := range txts {
								s := strings.TrimSpace(fmt.Sprint(t))
								if s != "" {
									joined = append(joined, s)
								}
							}
							allTxt := strings.Join(joined, " ")
							v.RawSummaryText = allTxt
							v.TotalAssets = extractRegexFloat(reTotalAsset, allTxt)
							v.NetAssets = extractRegexFloat(reNetAsset, allTxt)
							v.MarketValue = extractRegexFloat(reMktVal, allTxt)
							v.AvailableCash = extractRegexFloat(reAvailCash, allTxt)
							if v.TotalAssets > 0 || v.AvailableCash > 0 {
								v.FundsSource = "live"
							}
						}
					}
					if fm, ok := bm["form"].(map[string]any); ok {
						if acc, ok := fm["account"].(string); ok && acc != "" {
							v.AccountLabel = acc
						}
						if av, ok := fm["avail_cash"].(string); ok && strings.TrimSpace(av) != "" {
							if avf := parseCommaFloat(av); avf > 0 {
								v.AvailableCash = avf
								v.FundsSource = "live"
							}
						}
					}
				}
			}

			// Apply manual override fallback when broker UI doesn't expose full equity
			if ov, ok := overrides[id]; ok {
				if v.TotalAssets <= 0 && ov.TotalAssets > 0 {
					v.TotalAssets = ov.TotalAssets
					if v.FundsSource == "none" {
						v.FundsSource = "override"
					}
				}
				if v.AvailableCash <= 0 && ov.AvailableCash > 0 {
					v.AvailableCash = ov.AvailableCash
					if v.FundsSource == "none" {
						v.FundsSource = "override"
					}
				}
				if v.MarketValue <= 0 && ov.MarketValue > 0 {
					v.MarketValue = ov.MarketValue
				}
			}
			if v.NetAssets <= 0 && v.TotalAssets > 0 {
				v.NetAssets = v.TotalAssets
			}
			views = append(views, v)
		}
	}

	e.mu.Lock()
	e.cachedBroker = views
	e.cachedAt = time.Now()
	e.mu.Unlock()
	return views, ""
}

func (e *OMSEngine) fetchHyperliquidEquity(addr string) (float64, error) {
	payload := map[string]any{"type": "clearinghouseState", "user": strings.TrimSpace(addr)}
	b, _ := json.Marshal(payload)
	req, err := http.NewRequest(http.MethodPost, "https://api.hyperliquid.xyz/info", bytes.NewReader(b))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var res struct {
		MarginSummary struct {
			AccountValue string `json:"accountValue"`
		} `json:"marginSummary"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return 0, err
	}
	perpVal, _ := strconv.ParseFloat(res.MarginSummary.AccountValue, 64)

	// Also check spot USDC balance on Hyperliquid L1
	spotPayload := map[string]any{"type": "spotClearinghouseState", "user": strings.TrimSpace(addr)}
	sb, _ := json.Marshal(spotPayload)
	spotVal := 0.0
	if sreq, err := http.NewRequest(http.MethodPost, "https://api.hyperliquid.xyz/info", bytes.NewReader(sb)); err == nil {
		sreq.Header.Set("Content-Type", "application/json")
		if sresp, err := e.httpClient.Do(sreq); err == nil {
			var sres struct {
				Balances []struct {
					Coin  string `json:"coin"`
					Total string `json:"total"`
				} `json:"balances"`
			}
			if json.NewDecoder(sresp.Body).Decode(&sres) == nil {
				for _, bal := range sres.Balances {
					if strings.EqualFold(bal.Coin, "USDC") || strings.EqualFold(bal.Coin, "USDT") {
						v, _ := strconv.ParseFloat(bal.Total, 64)
						spotVal += v
					}
				}
			}
			sresp.Body.Close()
		}
	}
	return math.Round((perpVal+spotVal)*100) / 100, nil
}

func (e *OMSEngine) refreshExternalAccounts() {
	e.mu.Lock()
	accs := append([]ExternalAccount(nil), e.state.ExternalAccounts...)
	e.mu.Unlock()

	changed := false
	for i := range accs {
		if accs[i].Source == "hyperliquid" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(accs[i].Address)), "0x") {
			val, err := e.fetchHyperliquidEquity(accs[i].Address)
			if err != nil {
				accs[i].LastErr = err.Error()
			} else {
				accs[i].Balance = val
				accs[i].Currency = "USD"
				accs[i].UpdatedAt = time.Now().Format("2006-01-02 15:04:05")
				accs[i].LastErr = ""
				changed = true
			}
		}
	}
	if changed {
		e.mu.Lock()
		e.state.ExternalAccounts = accs
		e.saveStateLocked()
		e.mu.Unlock()
	}
}

func (e *OMSEngine) toCNY(amount float64, ccy string, risk OMSRiskConfig) float64 {
	switch strings.ToUpper(strings.TrimSpace(ccy)) {
	case "USD", "USDT", "USDC":
		return amount * risk.FXUsdCny
	case "HKD":
		return amount * risk.FXHkdCny
	default:
		return amount
	}
}

func (e *OMSEngine) fetchLiveQuote(query string, c *Client) (map[string]any, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, fmt.Errorf("请输入股票代码或简称")
	}
	code := ""
	mkt := ""
	if len(q) == 6 && isAllDigits(q) {
		code = q
	} else if len(q) == 7 && isAllDigits(q) {
		code = q[1:]
	} else if c != nil {
		_, nameToKey := c.LoadSymbols()
		if k, ok := nameToKey[q]; ok && len(k) == 7 {
			code = k[1:]
		} else {
			// Fuzzy prefix/contains match in local symbols
			for nm, k := range nameToKey {
				if strings.Contains(nm, q) && len(k) == 7 {
					code = k[1:]
					break
				}
			}
		}
	}
	if code == "" {
		// Fallback via tdx-trade RPC quote resolver (supports any A-share name online)
		if res, err := e.rpc.Call(map[string]any{"op": "quote", "query": q}, 8*time.Second); err == nil {
			if qm, ok := res["quote"].(map[string]any); ok {
				code = fmt.Sprint(qm["code"])
			}
		}
	}
	if len(code) != 6 || !isAllDigits(code) {
		return nil, fmt.Errorf("未识别的股票: %s", q)
	}
	if strings.HasPrefix(code, "6") || strings.HasPrefix(code, "5") {
		mkt = "sh"
	} else if strings.HasPrefix(code, "8") || strings.HasPrefix(code, "4") || strings.HasPrefix(code, "92") {
		mkt = "bj"
	} else {
		mkt = "sz"
	}

	resp, err := e.httpClient.Get("http://qt.gtimg.cn/q=" + mkt + code)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	rawGBK, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	txt, err := decodeGB18030(rawGBK)
	if err != nil {
		txt = string(rawGBK)
	}
	i1 := strings.Index(txt, `"`)
	i2 := strings.LastIndex(txt, `"`)
	if i1 < 0 || i2 <= i1 {
		return nil, fmt.Errorf("未获取到行情: %s", code)
	}
	parts := strings.Split(txt[i1+1:i2], "~")
	if len(parts) < 49 {
		return nil, fmt.Errorf("行情字段不足: %s", code)
	}
	pf := func(idx int) float64 {
		if idx >= len(parts) {
			return 0
		}
		v, _ := strconv.ParseFloat(strings.TrimSpace(parts[idx]), 64)
		return v
	}
	name := parts[1]
	now := pf(3)
	prevClose := pf(4)
	pct := pf(32)
	bid1 := pf(9)
	bid1Vol := int(pf(10))
	ask1 := pf(19)
	ask1Vol := int(pf(20))
	limitUp := pf(47)
	limitDown := pf(48)
	if limitUp <= 0 && prevClose > 0 {
		ratio := 0.10
		if strings.HasPrefix(code, "30") || strings.HasPrefix(code, "688") {
			ratio = 0.20
		} else if strings.HasPrefix(code, "8") || strings.HasPrefix(code, "4") || strings.HasPrefix(code, "92") {
			ratio = 0.30
		}
		limitUp = math.Round(prevClose*(1+ratio)*100) / 100
		limitDown = math.Round(prevClose*(1-ratio)*100) / 100
	}
	amtYi := pf(37) / 10000.0 // parts[37] is 万元

	return map[string]any{
		"ok":         true,
		"market":     mkt,
		"code":       code,
		"name":       name,
		"now":        now,
		"prev_close": prevClose,
		"pct":        pct,
		"limit_up":   limitUp,
		"limit_down": limitDown,
		"bid1":       bid1,
		"bid1_vol":   bid1Vol,
		"ask1":       ask1,
		"ask1_vol":   ask1Vol,
		"amount_yi":  math.Round(amtYi*100) / 100,
	}, nil
}

func asBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func asFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case string:
		return parseCommaFloat(x)
	}
	return 0
}

// ---------------- HTTP Routes Registration ----------------

func registerOMSRoutes(mux *http.ServeMux, c *Client) *OMSEngine {
	eng := newOMSEngine()

	mux.HandleFunc("/oms", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(omsHTML)
	})

	mux.HandleFunc("/api/oms/quote", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		res, err := eng.fetchLiveQuote(q, c)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(res)
	})

	mux.HandleFunc("/api/oms/state", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		force := r.URL.Query().Get("refresh") == "1"
		if force {
			eng.refreshExternalAccounts()
		}
		brokers, rpcErr := eng.refreshBrokers(force)

		eng.mu.Lock()
		risk := eng.state.Risk
		extAccs := append([]ExternalAccount(nil), eng.state.ExternalAccounts...)
		hist := append([]OMSHistoryItem(nil), eng.state.History...)
		overrides := map[string]BrokerOverride{}
		for k, v := range eng.state.BrokerOverrides {
			overrides[k] = v
		}
		eng.mu.Unlock()

		var aShareTotal, aShareAvail, aShareMkt float64
		onlineCnt := 0
		for _, b := range brokers {
			if b.Online {
				onlineCnt++
			}
			aShareTotal += b.TotalAssets
			aShareAvail += b.AvailableCash
			aShareMkt += b.MarketValue
		}

		marketTotals := map[string]float64{"A股券商": aShareTotal}
		extTotalCNY := 0.0
		type extView struct {
			ExternalAccount
			CNYValue float64 `json:"cny_value"`
		}
		extViews := make([]extView, 0, len(extAccs))
		for _, a := range extAccs {
			cny := math.Round(eng.toCNY(a.Balance, a.Currency, risk)*100) / 100
			extTotalCNY += cny
			mk := a.Market
			if mk == "" {
				mk = "其他"
			}
			marketTotals[mk] += cny
			extViews = append(extViews, extView{ExternalAccount: a, CNYValue: cny})
		}

		grandCNY := math.Round((aShareTotal+extTotalCNY)*100) / 100
		grandUSD := 0.0
		if risk.FXUsdCny > 0 {
			grandUSD = math.Round((grandCNY/risk.FXUsdCny)*100) / 100
		}

		type mktSlice struct {
			Market string  `json:"market"`
			CNY    float64 `json:"cny"`
			Pct    float64 `json:"pct"`
		}
		var breakdown []mktSlice
		for mk, val := range marketTotals {
			pct := 0.0
			if grandCNY > 0 {
				pct = math.Round((val/grandCNY)*1000) / 10.0
			}
			breakdown = append(breakdown, mktSlice{Market: mk, CNY: math.Round(val*100) / 100, Pct: pct})
		}
		sort.Slice(breakdown, func(i, j int) bool { return breakdown[i].CNY > breakdown[j].CNY })

		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":                true,
			"clock":             time.Now().Format("15:04:05"),
			"rpc_err":           rpcErr,
			"brokers":           brokers,
			"brokers_online":    onlineCnt,
			"broker_overrides":  overrides,
			"external_accounts": extViews,
			"risk":              risk,
			"history":           hist,
			"summary": map[string]any{
				"a_share_total_cny": math.Round(aShareTotal*100) / 100,
				"a_share_avail_cny": math.Round(aShareAvail*100) / 100,
				"a_share_mkt_cny":   math.Round(aShareMkt*100) / 100,
				"external_cny":      math.Round(extTotalCNY*100) / 100,
				"grand_total_cny":   grandCNY,
				"grand_total_usd":   grandUSD,
				"breakdown":         breakdown,
			},
		})
	})

	mux.HandleFunc("/api/oms/order", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Side         string         `json:"side"` // buy | sell
			Code         string         `json:"code"`
			Name         string         `json:"name"`
			Price        float64        `json:"price"`
			PriceArg     string         `json:"price_arg"`
			AllocMode    string         `json:"alloc_mode"`
			PerBrokerQty map[string]int `json:"per_broker_qty"`
			PrefillOnly  bool           `json:"prefill_only"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
			return
		}
		side := strings.ToLower(strings.TrimSpace(req.Side))
		if side != "buy" && side != "sell" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "side 必须是 buy 或 sell"})
			return
		}
		if len(req.PerBrokerQty) == 0 {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "请至少勾选一个账户并指定有效股数"})
			return
		}

		// Risk checks
		eng.mu.Lock()
		risk := eng.state.Risk
		sinceLast := time.Since(eng.lastOrderAt)
		if !req.PrefillOnly {
			if side == "buy" && risk.GlobalBuyLocked {
				eng.mu.Unlock()
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "全局买入锁已开启，请先解锁后再买入"})
				return
			}
			if risk.CooldownSec > 0 && sinceLast < time.Duration(risk.CooldownSec)*time.Second {
				eng.mu.Unlock()
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": fmt.Sprintf("防连点冷却中，请 %ds 后重试", risk.CooldownSec)})
				return
			}
		}
		eng.mu.Unlock()

		// Validate qty & max amount per broker
		totalQty := 0
		for b, q := range req.PerBrokerQty {
			if q <= 0 || q%100 != 0 {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": fmt.Sprintf("账户 %s 股数 %d 不是 100 的整数倍", b, q)})
				return
			}
			if !req.PrefillOnly && req.Price > 0 && risk.MaxSingleAmount > 0 && float64(q)*req.Price > risk.MaxSingleAmount {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": fmt.Sprintf("账户 %s 单笔金额 %.0f 元超过风控上限 %.0f 元", b, float64(q)*req.Price, risk.MaxSingleAmount)})
				return
			}
			totalQty += q
		}

		if !req.PrefillOnly {
			eng.mu.Lock()
			eng.lastOrderAt = time.Now()
			eng.mu.Unlock()
		}

		t0 := time.Now()
		res, err := eng.rpc.Call(map[string]any{
			"op":             "split_order",
			"side":           side,
			"code":           req.Code,
			"price":          req.Price,
			"price_arg":      req.PriceArg,
			"per_broker_qty": req.PerBrokerQty,
			"prefill_only":   req.PrefillOnly,
		}, 35*time.Second)

		elapsedMs := time.Since(t0).Milliseconds()
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
			return
		}

		finalPrice := asFloat(res["price"])
		if finalPrice <= 0 {
			finalPrice = req.Price
		}
		stkCode := req.Code
		stkName := req.Name
		if qm, ok := res["quote"].(map[string]any); ok {
			if c2, ok := qm["code"].(string); ok && c2 != "" {
				stkCode = c2
			}
			if n2, ok := qm["name"].(string); ok && n2 != "" {
				stkName = n2
			}
		}

		var children []OMSChildResult
		var failed []string
		resMap, _ := res["results"].(map[string]any)
		keys := make([]string, 0, len(req.PerBrokerQty))
		for k := range req.PerBrokerQty {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		allOK := true
		for _, bk := range keys {
			q := req.PerBrokerQty[bk]
			cr := OMSChildResult{
				Broker: bk,
				Qty:    q,
				Amount: math.Round(float64(q)*finalPrice*100) / 100,
			}
			if bm, ok := resMap[bk].(map[string]any); ok {
				cr.OK = asBool(bm["ok"])
				cr.Submitted = asBool(bm["submitted"]) || (cr.OK && !req.PrefillOnly)
				cr.ElapsedMs = int64(asFloat(bm["total_ms"]))
				if cr.ElapsedMs == 0 {
					cr.ElapsedMs = int64(asFloat(bm["elapsed_ms"]))
				}
				if bm["err"] != nil && fmt.Sprint(bm["err"]) != "" && fmt.Sprint(bm["err"]) != "<nil>" {
					cr.Err = fmt.Sprint(bm["err"])
				}
				if bm["dialogs"] != nil {
					cr.Detail = fmt.Sprint(bm["dialogs"])
				}
			} else {
				cr.OK = false
				cr.Err = fmt.Sprint(res["err"])
			}
			if !cr.OK {
				allOK = false
				failed = append(failed, bk)
			}
			children = append(children, cr)
		}

		item := OMSHistoryItem{
			ID:            omsGenID(),
			Time:          time.Now().Format("15:04:05"),
			Op:            side,
			Code:          stkCode,
			Name:          stkName,
			Price:         finalPrice,
			AllocMode:     req.AllocMode,
			PrefillOnly:   req.PrefillOnly,
			TotalQty:      totalQty,
			TotalAmount:   math.Round(float64(totalQty)*finalPrice*100) / 100,
			OK:            allOK,
			TotalMs:       elapsedMs,
			Children:      children,
			FailedBrokers: failed,
		}
		eng.mu.Lock()
		eng.state.History = append([]OMSHistoryItem{item}, eng.state.History...)
		eng.saveStateLocked()
		eng.cachedAt = time.Time{} // invalidate funds cache after order
		eng.mu.Unlock()

		_ = json.NewEncoder(w).Encode(map[string]any{"ok": allOK, "item": item, "raw": res})
	})

	mux.HandleFunc("/api/oms/cancel", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Brokers []string `json:"brokers"`
			Scope   string   `json:"scope"` // all | buy | sell
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
		scope := strings.TrimSpace(req.Scope)
		if scope == "" {
			scope = "all"
		}
		brokers := req.Brokers
		if len(brokers) == 0 {
			brokers = []string{"all"}
		}

		t0 := time.Now()
		res, err := eng.rpc.Call(map[string]any{
			"op":      "cancel",
			"brokers": brokers,
			"scope":   scope,
		}, 25*time.Second)
		elapsedMs := time.Since(t0).Milliseconds()
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
			return
		}

		var children []OMSChildResult
		var failed []string
		allOK := asBool(res["ok"])
		if resMap, ok := res["results"].(map[string]any); ok {
			for bk, bv := range resMap {
				cr := OMSChildResult{Broker: bk}
				if bm, ok := bv.(map[string]any); ok {
					cr.OK = asBool(bm["ok"])
					cr.ElapsedMs = int64(asFloat(bm["total_ms"]))
					if cr.ElapsedMs == 0 {
						cr.ElapsedMs = int64(asFloat(bm["elapsed_ms"]))
					}
					if bm["err"] != nil && fmt.Sprint(bm["err"]) != "" && fmt.Sprint(bm["err"]) != "<nil>" {
						cr.Err = fmt.Sprint(bm["err"])
					}
				}
				if !cr.OK {
					allOK = false
					failed = append(failed, bk)
				}
				children = append(children, cr)
			}
			sort.Slice(children, func(i, j int) bool { return children[i].Broker < children[j].Broker })
		}

		item := OMSHistoryItem{
			ID:            omsGenID(),
			Time:          time.Now().Format("15:04:05"),
			Op:            "cancel",
			Note:          fmt.Sprintf("撤单范围: %s", scope),
			OK:            allOK,
			TotalMs:       elapsedMs,
			Children:      children,
			FailedBrokers: failed,
		}
		eng.mu.Lock()
		eng.state.History = append([]OMSHistoryItem{item}, eng.state.History...)
		eng.saveStateLocked()
		eng.cachedAt = time.Time{}
		eng.mu.Unlock()

		_ = json.NewEncoder(w).Encode(map[string]any{"ok": allOK, "item": item, "raw": res})
	})

	mux.HandleFunc("/api/oms/action", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Action   string           `json:"action"`
			Risk     *OMSRiskConfig   `json:"risk,omitempty"`
			BrokerID string           `json:"broker_id,omitempty"`
			Override *BrokerOverride  `json:"override,omitempty"`
			Account  *ExternalAccount `json:"account,omitempty"`
			ExtID    string           `json:"ext_id,omitempty"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
			return
		}

		switch req.Action {
		case "login":
			res, err := eng.rpc.Call(map[string]any{"op": "login"}, 55*time.Second)
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
				return
			}
			eng.mu.Lock()
			eng.cachedAt = time.Time{}
			eng.mu.Unlock()
			_ = json.NewEncoder(w).Encode(res)

		case "tile":
			res, err := eng.rpc.Call(map[string]any{"op": "tile"}, 12*time.Second)
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
				return
			}
			_ = json.NewEncoder(w).Encode(res)

		case "doctor":
			res, err := eng.rpc.Call(map[string]any{"op": "doctor"}, 18*time.Second)
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
				return
			}
			_ = json.NewEncoder(w).Encode(res)

		case "risk":
			if req.Risk == nil {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "missing risk"})
				return
			}
			eng.mu.Lock()
			eng.state.Risk = *req.Risk
			if eng.state.Risk.FXUsdCny <= 0 {
				eng.state.Risk.FXUsdCny = 7.25
			}
			if eng.state.Risk.FXHkdCny <= 0 {
				eng.state.Risk.FXHkdCny = 0.93
			}
			eng.saveStateLocked()
			eng.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "risk": eng.state.Risk})

		case "broker_override":
			if req.BrokerID == "" || req.Override == nil {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "missing broker_id/override"})
				return
			}
			eng.mu.Lock()
			eng.state.BrokerOverrides[req.BrokerID] = *req.Override
			eng.cachedAt = time.Time{}
			eng.saveStateLocked()
			eng.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})

		case "ext_upsert":
			if req.Account == nil || strings.TrimSpace(req.Account.Name) == "" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "账户名称不能为空"})
				return
			}
			acc := *req.Account
			if acc.ID == "" {
				acc.ID = "ext_" + omsGenID()
			}
			if acc.Currency == "" {
				acc.Currency = "USD"
			}
			if acc.Market == "" {
				acc.Market = "美港股"
			}
			if acc.Source == "" {
				acc.Source = "manual"
			}
			acc.UpdatedAt = time.Now().Format("2006-01-02 15:04:05")
			if acc.Source == "hyperliquid" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(acc.Address)), "0x") {
				if val, err := eng.fetchHyperliquidEquity(acc.Address); err == nil {
					acc.Balance = val
					acc.Currency = "USD"
					acc.LastErr = ""
				} else {
					acc.LastErr = err.Error()
				}
			}
			eng.mu.Lock()
			found := false
			for i := range eng.state.ExternalAccounts {
				if eng.state.ExternalAccounts[i].ID == acc.ID {
					eng.state.ExternalAccounts[i] = acc
					found = true
					break
				}
			}
			if !found {
				eng.state.ExternalAccounts = append(eng.state.ExternalAccounts, acc)
			}
			eng.saveStateLocked()
			eng.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "account": acc})

		case "ext_delete":
			eng.mu.Lock()
			var kept []ExternalAccount
			for _, a := range eng.state.ExternalAccounts {
				if a.ID != req.ExtID {
					kept = append(kept, a)
				}
			}
			eng.state.ExternalAccounts = kept
			eng.saveStateLocked()
			eng.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})

		case "clear_history":
			eng.mu.Lock()
			eng.state.History = []OMSHistoryItem{}
			eng.saveStateLocked()
			eng.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})

		default:
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "unknown action: " + req.Action})
		}
	})

	return eng
}
