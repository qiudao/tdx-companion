package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

const (
	defaultServer = "wss://hongjing2.aimusic.win/ws"
	defaultAgent  = "k@desktop-voldii2"
)

type Message struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Action  string          `json:"action,omitempty"`
	From    string          `json:"from"`
	To      string          `json:"to,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

type Quote struct {
	Market    string  `json:"market"`
	Code      string  `json:"code"`
	Name      string  `json:"name"`
	Now       float64 `json:"now"`
	PrevClose float64 `json:"prev_close"`
	LimitUp   float64 `json:"limit_up"`
	LimitDown float64 `json:"limit_down"`
}

// Daily local cache for stock name -> code & fixed daily limit_up/limit_down (<1ms hit)
type dailyQuoteCache struct {
	Date     string            `json:"date"`
	ByCode   map[string]*Quote `json:"by_code"`
	NameCode map[string]string `json:"name_code"`
}

func cacheFilePath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	dir := filepath.Join(home, ".cache", "tdx-trade")
	_ = os.MkdirAll(dir, 0755)
	return filepath.Join(dir, "quotes_"+time.Now().Format("20060102")+".json")
}

func loadDailyCache() *dailyQuoteCache {
	c := &dailyQuoteCache{
		Date:     time.Now().Format("20060102"),
		ByCode:   map[string]*Quote{},
		NameCode: map[string]string{},
	}
	p := cacheFilePath()
	if p == "" {
		return c
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return c
	}
	var parsed dailyQuoteCache
	if json.Unmarshal(raw, &parsed) == nil && parsed.Date == c.Date {
		if parsed.ByCode == nil {
			parsed.ByCode = map[string]*Quote{}
		}
		if parsed.NameCode == nil {
			parsed.NameCode = map[string]string{}
		}
		return &parsed
	}
	return c
}

func saveDailyCache(c *dailyQuoteCache) {
	p := cacheFilePath()
	if p == "" {
		return
	}
	raw, err := json.Marshal(c)
	if err == nil {
		_ = os.WriteFile(p, raw, 0644)
	}
}

var qCache = loadDailyCache()

func lookupCachedQuote(query string) *Quote {
	q := strings.TrimSpace(query)
	if isSixDigits(q) {
		return qCache.ByCode[q]
	}
	if code, ok := qCache.NameCode[q]; ok {
		return qCache.ByCode[code]
	}
	return nil
}

func storeCachedQuote(query string, quote *Quote) {
	if quote == nil || quote.Code == "" {
		return
	}
	qCache.ByCode[quote.Code] = quote
	if quote.Name != "" {
		qCache.NameCode[quote.Name] = quote.Code
	}
	if q := strings.TrimSpace(query); q != "" && !isSixDigits(q) {
		qCache.NameCode[q] = quote.Code
	}
	saveDailyCache(qCache)
}

type Client struct {
	server string
	agent  string
	name   string
	token  string
	conn   *websocket.Conn
}

func genID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func resolveServer() string {
	if s := strings.TrimSpace(os.Getenv("HONGJING_SERVER")); s != "" {
		return s
	}
	return defaultServer
}

func resolveAgent() string {
	if a := strings.TrimSpace(os.Getenv("TDX_TRADE_AGENT")); a != "" {
		return a
	}
	return defaultAgent
}

func resolveToken() string {
	if t := strings.TrimSpace(os.Getenv("HONGJING_CTL_TOKEN")); t != "" {
		return t
	}
	if home, err := os.UserHomeDir(); err == nil {
		if data, err := os.ReadFile(filepath.Join(home, ".config", "hongjing", "ctl.token")); err == nil {
			return strings.TrimSpace(string(data))
		}
	}
	return ""
}

func newClient(server, agent string) *Client {
	return &Client{
		server: server,
		agent:  agent,
		name:   "tdx-trade-" + genID()[:6],
		token:  resolveToken(),
	}
}

func (c *Client) Connect(ctx context.Context) error {
	if c.conn != nil {
		return nil
	}
	var opts *websocket.DialOptions
	if c.token != "" {
		opts = &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": []string{"Bearer " + c.token}},
		}
	}
	conn, _, err := websocket.Dial(ctx, c.server, opts)
	if err != nil {
		return fmt.Errorf("connect %s failed: %w", c.server, err)
	}
	conn.SetReadLimit(16 << 20)

	regPayload, _ := json.Marshal(map[string]string{
		"role": "controller",
		"name": c.name,
	})
	reg := Message{
		ID:      genID(),
		Type:    "request",
		Action:  "register",
		From:    c.name,
		Payload: regPayload,
	}
	if err := wsjson.Write(ctx, conn, reg); err != nil {
		_ = conn.CloseNow()
		return fmt.Errorf("register write failed: %w", err)
	}
	var ack Message
	if err := wsjson.Read(ctx, conn, &ack); err != nil {
		_ = conn.CloseNow()
		return fmt.Errorf("register ack failed: %w", err)
	}
	c.conn = conn
	return nil
}

func (c *Client) Close() {
	if c.conn != nil {
		_ = c.conn.CloseNow()
		c.conn = nil
	}
}

func (c *Client) Call(ctx context.Context, action string, payload any, timeout time.Duration) (map[string]any, error) {
	if err := c.Connect(ctx); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	id := genID()
	req := Message{
		ID:      id,
		Type:    "request",
		Action:  action,
		From:    c.name,
		To:      c.agent,
		Payload: raw,
	}
	if err := wsjson.Write(ctx, c.conn, req); err != nil {
		// Reconnect once
		c.Close()
		if err2 := c.Connect(ctx); err2 != nil {
			return nil, err2
		}
		if err2 := wsjson.Write(ctx, c.conn, req); err2 != nil {
			c.Close()
			return nil, err2
		}
	}

	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		var resp Message
		if err := wsjson.Read(rctx, c.conn, &resp); err != nil {
			if rctx.Err() == context.DeadlineExceeded {
				return nil, fmt.Errorf("timeout (%s) waiting for %s", timeout, action)
			}
			c.Close()
			return nil, err
		}
		if resp.ID == id {
			out := map[string]any{}
			if len(resp.Payload) > 0 {
				_ = json.Unmarshal(resp.Payload, &out)
			}
			return out, nil
		}
	}
}

// Stock resolution & real-time quote (Tencent Finance API, <150ms)

func isSixDigits(s string) bool {
	if len(s) != 6 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func marketForCode(code string) string {
	switch {
	case strings.HasPrefix(code, "6"), strings.HasPrefix(code, "5"):
		return "sh"
	case strings.HasPrefix(code, "8"), strings.HasPrefix(code, "4"), strings.HasPrefix(code, "9"):
		return "bj"
	default:
		return "sz"
	}
}

func resolveStockCodeViaEastmoney(q string) (market, code, name string, err error) {
	u := "https://searchapi.eastmoney.com/api/suggest/get?input=" + url.QueryEscape(q) + "&type=14&token=D43BF722C8E33BDC906FB84D85E326E8&count=5"
	hc := &http.Client{Timeout: 2500 * time.Millisecond}
	req, _ := http.NewRequest("GET", u, nil)
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := hc.Do(req)
	if err != nil {
		return "", "", "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", "", "", err
	}
	var parsed struct {
		QuotationCodeTable struct {
			Data []struct {
				Code         string `json:"Code"`
				Name         string `json:"Name"`
				SecurityType string `json:"SecurityTypeName"`
				MktNum       string `json:"MktNum"`
			} `json:"Data"`
		} `json:"QuotationCodeTable"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", "", "", err
	}
	for _, it := range parsed.QuotationCodeTable.Data {
		if isSixDigits(it.Code) && (strings.Contains(it.SecurityType, "A") || it.SecurityType == "沪A" || it.SecurityType == "深A" || it.SecurityType == "京A") {
			if it.Name == q {
				return marketForCode(it.Code), it.Code, it.Name, nil
			}
		}
	}
	for _, it := range parsed.QuotationCodeTable.Data {
		if isSixDigits(it.Code) {
			return marketForCode(it.Code), it.Code, it.Name, nil
		}
	}
	return "", "", "", fmt.Errorf("eastmoney: no match for %q", q)
}

func resolveStockCode(query string) (market, code, name string, err error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return "", "", "", fmt.Errorf("stock code or name required")
	}
	if isSixDigits(q) {
		return marketForCode(q), q, "", nil
	}
	if cachedCode, ok := qCache.NameCode[q]; ok && isSixDigits(cachedCode) {
		return marketForCode(cachedCode), cachedCode, q, nil
	}
	// Primary: Eastmoney suggest (fast & reliable); Fallback: Tencent smartbox
	if m, c, n, e := resolveStockCodeViaEastmoney(q); e == nil {
		return m, c, n, nil
	}
	// Fallback: Tencent smartbox
	u := "https://smartbox.gtimg.cn/s3/?v=2&t=gp&c=1&q=" + url.QueryEscape(q)
	hc := &http.Client{Timeout: 2500 * time.Millisecond}
	resp, err := hc.Get(u)
	if err != nil {
		return "", "", "", fmt.Errorf("lookup %q failed: %w", q, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", "", "", err
	}
	s := string(body)
	start := strings.Index(s, `"`)
	end := strings.LastIndex(s, `"`)
	if start < 0 || end <= start {
		return "", "", "", fmt.Errorf("stock %q not found", q)
	}
	val := s[start+1 : end]
	// Unescape \uXXXX via JSON string unmarshal
	var unescaped string
	if err := json.Unmarshal([]byte(`"`+val+`"`), &unescaped); err == nil {
		val = unescaped
	}
	if val == "" || val == "N" {
		return "", "", "", fmt.Errorf("stock %q not found", q)
	}

	type cand struct{ mkt, code, name string }
	var cands []cand
	for _, item := range strings.Split(val, "^") {
		parts := strings.Split(item, "~")
		if len(parts) < 5 {
			continue
		}
		mkt, cd, nm, typ := parts[0], parts[1], parts[2], parts[4]
		if (mkt == "sh" || mkt == "sz" || mkt == "bj") && isSixDigits(cd) && strings.HasPrefix(typ, "GP-A") {
			cands = append(cands, cand{mkt, cd, nm})
		}
	}
	if len(cands) == 0 {
		// Fallback to any sh/sz/bj 6-digit symbol
		for _, item := range strings.Split(val, "^") {
			parts := strings.Split(item, "~")
			if len(parts) >= 3 && (parts[0] == "sh" || parts[0] == "sz" || parts[0] == "bj") && isSixDigits(parts[1]) {
				cands = append(cands, cand{parts[0], parts[1], parts[2]})
			}
		}
	}
	if len(cands) == 0 {
		return "", "", "", fmt.Errorf("no A-share match for %q", q)
	}
	// Exact name match first
	for _, c := range cands {
		if c.name == q {
			return c.mkt, c.code, c.name, nil
		}
	}
	return cands[0].mkt, cands[0].code, cands[0].name, nil
}

func isEightDigits(s string) bool {
	if len(s) != 8 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func hasThreeDecimals(raw string) bool {
	s := strings.TrimSpace(raw)
	dot := strings.IndexByte(s, '.')
	return dot >= 0 && len(s)-dot-1 >= 3
}

func isETFSymbol(code string) bool {
	for _, pfx := range []string{"15", "16", "50", "51", "52", "56", "58"} {
		if strings.HasPrefix(code, pfx) {
			return true
		}
	}
	return false
}

func inferPriceScale(code, rawPrev, rawUp string) float64 {
	if hasThreeDecimals(rawPrev) || hasThreeDecimals(rawUp) || isETFSymbol(code) {
		return 1000.0
	}
	return 100.0
}

func inferLimitRatio(mkt, code, name string, oldPrev, oldUp float64) float64 {
	if oldPrev > 0 && oldUp > oldPrev {
		raw := (oldUp - oldPrev) / oldPrev
		tiers := []float64{0.05, 0.10, 0.20, 0.30}
		best := 0.0
		bestDiff := 1.0
		for _, t := range tiers {
			if d := math.Abs(raw - t); d < bestDiff {
				bestDiff = d
				best = t
			}
		}
		if best > 0 && bestDiff <= 0.025 {
			return best
		}
	}
	if mkt == "bj" {
		return 0.30
	}
	if strings.HasPrefix(code, "30") || strings.HasPrefix(code, "68") {
		return 0.20
	}
	if strings.Contains(strings.ToUpper(name), "ST") {
		return 0.05
	}
	return 0.10
}

func calcLimitPrices(mkt string, prevClose, ratio, scale float64) (limitUp, limitDown float64) {
	if mkt == "bj" {
		limitUp = math.Floor(prevClose*(1.0+ratio)*scale+1e-9) / scale
		limitDown = math.Ceil(prevClose*(1.0-ratio)*scale-1e-9) / scale
		return
	}
	limitUp = math.Floor(prevClose*(1.0+ratio)*scale+0.5+1e-9) / scale
	limitDown = math.Floor(prevClose*(1.0-ratio)*scale+0.5+1e-9) / scale
	return
}

// parseTencentQuote parses a single qt.gtimg.cn payload for `today` (YYYYMMDD).
// Before 09:15 call auction, qt.gtimg.cn still serves the previous trading day's packet
// (parts[30] < today), where parts[3] (Now) is the previous day's close (= today's true PrevClose)
// while parts[4]/parts[47]/parts[48] are two-days-ago prev_close and yesterday's limits.
// In that window we roll PrevClose -> Now, recompute today's LimitUp/LimitDown, and return
// cacheable=false so 09:15+ orders immediately fetch and cache the exchange's live packet.
func parseTencentQuote(mkt, code, name, payload, today string) (q *Quote, cacheable bool, err error) {
	parts := strings.Split(payload, "~")
	if len(parts) < 49 {
		return nil, false, fmt.Errorf("unexpected quote payload for %s%s", mkt, code)
	}
	parseF := func(idx int) float64 {
		v, _ := strconv.ParseFloat(strings.TrimSpace(parts[idx]), 64)
		return v
	}
	if name == "" {
		name = code
	}
	nowPx := parseF(3)
	oldPrev := parseF(4)
	oldUp := parseF(47)
	oldDn := parseF(48)
	scale := inferPriceScale(code, parts[4], parts[47])

	quoteTS := strings.TrimSpace(parts[30])
	isStaleSession := len(quoteTS) >= 8 && isEightDigits(quoteTS[:8]) && today != "" && quoteTS[:8] < today

	q = &Quote{
		Market:    mkt,
		Code:      code,
		Name:      name,
		Now:       nowPx,
		PrevClose: oldPrev,
		LimitUp:   oldUp,
		LimitDown: oldDn,
	}

	if isStaleSession && nowPx > 0 {
		ratio := inferLimitRatio(mkt, code, name, oldPrev, oldUp)
		up, dn := calcLimitPrices(mkt, nowPx, ratio, scale)
		q.PrevClose = nowPx
		q.LimitUp = up
		q.LimitDown = dn
		return q, false, nil
	}

	if (q.LimitUp <= 0 || q.LimitDown <= 0) && q.PrevClose > 0 {
		ratio := inferLimitRatio(mkt, code, name, oldPrev, oldUp)
		q.LimitUp, q.LimitDown = calcLimitPrices(mkt, q.PrevClose, ratio, scale)
	}
	return q, !isStaleSession, nil
}

func fetchQuote(query string) (*Quote, error) {
	mkt, code, name, err := resolveStockCode(query)
	if err != nil {
		return nil, err
	}
	hc := &http.Client{Timeout: 5 * time.Second}
	resp, err := hc.Get(fmt.Sprintf("http://qt.gtimg.cn/q=%s%s", mkt, code))
	if err != nil {
		return nil, fmt.Errorf("quote fetch failed: %w", err)
	}
	defer resp.Body.Close()
	rawBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	q, cacheable, err := parseTencentQuote(mkt, code, name, string(rawBytes), time.Now().Format("20060102"))
	if err != nil {
		return nil, err
	}
	if cacheable {
		storeCachedQuote(query, q)
	} else if q.Code != "" {
		// Cache only name -> code mapping; do not freeze pre-09:15 derived limit prices for the day.
		if q.Name != "" {
			qCache.NameCode[q.Name] = q.Code
		}
		if qTrim := strings.TrimSpace(query); qTrim != "" && !isSixDigits(qTrim) {
			qCache.NameCode[qTrim] = q.Code
		}
		saveDailyCache(qCache)
	}
	return q, nil
}

func getQuoteForOrder(query, priceArg string) (*Quote, bool, error) {
	a := strings.ToLower(strings.TrimSpace(priceArg))
	needLiveNow := (a == "现价" || a == "市价" || a == "now" || a == "last" || a == "xj")
	if !needLiveNow {
		if cq := lookupCachedQuote(query); cq != nil && cq.LimitUp > 0 && cq.LimitDown > 0 {
			return cq, true, nil
		}
	}
	q, err := fetchQuote(query)
	return q, false, err
}

func parsePriceArg(arg string, q *Quote) (float64, string, error) {
	a := strings.ToLower(strings.TrimSpace(arg))
	switch a {
	case "跌停", "跌停价", "dt", "down", "limit_down", "limitdown":
		if q.LimitDown <= 0 {
			return 0, "", fmt.Errorf("invalid limit_down price from quote")
		}
		return q.LimitDown, "跌停价", nil
	case "涨停", "涨停价", "zt", "up", "limit_up", "limitup":
		if q.LimitUp <= 0 {
			return 0, "", fmt.Errorf("invalid limit_up price from quote")
		}
		return q.LimitUp, "涨停价", nil
	case "现价", "市价", "now", "last", "xj":
		if q.Now <= 0 {
			return 0, "", fmt.Errorf("invalid current price from quote")
		}
		return q.Now, "现价", nil
	default:
		v, err := strconv.ParseFloat(a, 64)
		if err != nil || v <= 0 {
			return 0, "", fmt.Errorf("invalid price %q (use 跌停|涨停|现价 or number)", arg)
		}
		return v, "限价", nil
	}
}

func parseBrokers(b string) ([]string, error) {
	raw := strings.ToLower(strings.TrimSpace(b))
	switch raw {
	case "", "both", "all", "双", "全部":
		return []string{"all"}, nil
	}
	var out []string
	seen := map[string]bool{}
	for _, piece := range strings.Split(raw, ",") {
		p := strings.TrimSpace(piece)
		if p == "" {
			continue
		}
		var norm string
		switch p {
		case "gtja", "guotai", "gtht", "国泰", "国泰海通", "富易":
			norm = "gtja"
		case "gs", "guosheng", "国盛", "国盛睿":
			norm = "guosheng"
		case "ths", "xiadan", "citic", "同花顺", "中信":
			norm = "xiadan"
		default:
			// Forward any future registered broker ID directly to trade-agent
			norm = p
		}
		if !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("unknown broker %q (use all|both|gtja|gs|ths|...)", b)
	}
	return out, nil
}

func printUsage() {
	fmt.Println(`tdx-trade — 本机极速远程下单客户端 (默认直连 vold，支持多券商并发)

用法:
  tdx-trade buy  <股票名|代码> <跌停|涨停|现价|价格> <股数> [-b all|gtja|gs|ths|gtja,gs] [--prefill] [--dry]
  tdx-trade sell <股票名|代码> <跌停|涨停|现价|价格> <股数> [-b all|gtja|gs|ths|gtja,gs] [--prefill] [--dry]
  tdx-trade cancel [-b all|gtja|gs|ths] [-s all|buy|sell]
  tdx-trade brokers                            查看已注册的所有券商适配器/模式/在线状态
  tdx-trade funds                              查看账户实时资金/状态
  tdx-trade login                              一键自动登录已配置券商
  tdx-trade tile                               一键网格平铺摆放所有在线券商窗口
  tdx-trade quote <股票名|代码>                 快速查现价/涨停/跌停
  tdx-trade passwd <gtja|gs> <新密码>           更新 Windows DPAPI 加密密码
  tdx-trade autologin <on|off> [HH:MM]         设置每日自动登录开关与时间
  tdx-trade doctor                             一键体检(网络/版本/保活/登录状态)
  tdx-trade                                    进入交互式极速长连接模式 (免握手)

示例:
  tdx-trade buy 中国银行 跌停 100
  tdx-trade buy 常山北明 21.35 100 -b gtja
  tdx-trade sell 000158 涨停 200 --prefill
  tdx-trade cancel`)
}

func runCommand(ctx context.Context, c *Client, args []string) error {
	if len(args) == 0 {
		printUsage()
		return nil
	}
	cmd := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]

	switch cmd {
	case "help", "-h", "--help":
		printUsage()
		return nil

	case "brokers", "ls":
		t0 := time.Now()
		res, err := c.Call(ctx, "trade.brokers", map[string]any{}, 10*time.Second)
		if err != nil {
			return err
		}
		if list, ok := res["brokers"].([]any); ok {
			for _, it := range list {
				if m, ok := it.(map[string]any); ok {
					fmt.Printf("  %-10s %-12s online=%-5v mode=%-8s cancel=%-8s configured=%-5v hwnd=%v\n",
						m["id"], m["name"], m["online"], m["order_mode"], m["cancel_mode"], m["configured"], m["hwnd"])
				}
			}
		} else {
			b, _ := json.MarshalIndent(res, "", "  ")
			fmt.Println(string(b))
		}
		fmt.Printf("(%dms)\n", time.Since(t0).Milliseconds())
		return nil

	case "quote", "q":
		if len(rest) < 1 {
			return fmt.Errorf("usage: quote <股票名|代码>")
		}
		t0 := time.Now()
		q, err := fetchQuote(rest[0])
		if err != nil {
			return err
		}
		fmt.Printf("%s (%s%s)  现价: %.2f  昨收: %.2f  涨停: %.2f  跌停: %.2f  (%dms)\n",
			q.Name, q.Market, q.Code, q.Now, q.PrevClose, q.LimitUp, q.LimitDown, time.Since(t0).Milliseconds())
		return nil

	case "buy", "b", "买入", "sell", "s", "卖出":
		side := "buy"
		sideCN := "买入"
		if cmd == "sell" || cmd == "s" || cmd == "卖出" {
			side = "sell"
			sideCN = "卖出"
		}
		brokerFlag := "both"
		dry := false
		prefillOnly := false
		noDialog := false
		var pos []string
		for i := 0; i < len(rest); i++ {
			a := rest[i]
			switch {
			case a == "-b" || a == "--broker":
				if i+1 < len(rest) {
					brokerFlag = rest[i+1]
					i++
				}
			case strings.HasPrefix(a, "-b="):
				brokerFlag = strings.TrimPrefix(a, "-b=")
			case strings.HasPrefix(a, "--broker="):
				brokerFlag = strings.TrimPrefix(a, "--broker=")
			case a == "--gtja":
				brokerFlag = "gtja"
			case a == "--gs":
				brokerFlag = "gs"
			case a == "--both":
				brokerFlag = "both"
			case a == "--dry":
				dry = true
			case a == "--prefill":
				prefillOnly = true
			case a == "--no-dialog" || a == "--fast":
				noDialog = true
			default:
				pos = append(pos, a)
			}
		}
		if len(pos) < 3 {
			return fmt.Errorf("usage: %s <股票名|代码> <跌停|涨停|现价|价格> <股数> [-b both|gtja|gs]", side)
		}
		brokers, err := parseBrokers(brokerFlag)
		if err != nil {
			return err
		}
		qty, err := strconv.Atoi(strings.TrimSuffix(pos[2], "股"))
		if err != nil || qty <= 0 || qty%100 != 0 {
			return fmt.Errorf("invalid qty %q (must be positive multiple of 100)", pos[2])
		}

		t0 := time.Now()
		q, fromCache, err := getQuoteForOrder(pos[0], pos[1])
		if err != nil {
			return err
		}
		price, priceTag, err := parsePriceArg(pos[1], q)
		if err != nil {
			return err
		}
		modeTag := "实盘提交"
		if dry {
			modeTag = "DRY-RUN"
		} else if prefillOnly {
			modeTag = "仅填单(不提交)"
		}
		cacheTag := fmt.Sprintf("查价 %dms", time.Since(t0).Milliseconds())
		if fromCache {
			cacheTag = "缓存命中 0ms"
		}
		fmt.Printf("[%s] %s %s(%s) | %s %.2f × %d股 = %.2f元 | 账户: %v  (%s)\n",
			modeTag, sideCN, q.Name, q.Code, priceTag, price, qty, price*float64(qty), brokers, cacheTag)
		if dry {
			return nil
		}

		useBatch := len(brokers) > 1 || (len(brokers) == 1 && (brokers[0] == "all" || (brokers[0] != "gtja" && brokers[0] != "guosheng")))
		if useBatch {
			tb := time.Now()
			reqBrokers := brokers
			if len(brokers) == 1 && brokers[0] == "all" {
				reqBrokers = nil // let server execute all online/configured brokers
			}
			res, err := c.Call(ctx, "trade.batch.order", map[string]any{
				"brokers":        reqBrokers,
				"side":           side,
				"code":           q.Code,
				"price":          price,
				"qty":            qty,
				"confirm":        !prefillOnly,
				"confirm_dialog": !prefillOnly && !noDialog,
				"prefill_only":   prefillOnly,
			}, 25*time.Second)
			if err != nil {
				fmt.Printf("  [batch] ERROR (%dms): %v\n", time.Since(tb).Milliseconds(), err)
			} else {
				if rmap, ok := res["results"].(map[string]any); ok {
					keys := make([]string, 0, len(rmap))
					for k := range rmap {
						keys = append(keys, k)
					}
					sort.Strings(keys)
					for _, b := range keys {
						if bm, ok := rmap[b].(map[string]any); ok {
							fmt.Printf("  [%s] ok=%v submitted=%v step2=%vms total=%vms dialogs=%v err=%v\n",
								b, bm["ok"], bm["submitted"], bm["elapsed_ms"], bm["total_ms"], bm["dialogs"], bm["err"])
						}
					}
				}
				fmt.Printf("服务端并发总耗时: %vms | 端到端总耗时: %dms\n", res["elapsed_ms"], time.Since(t0).Milliseconds())
			}
			return nil
		}

		for _, b := range brokers {
			tb := time.Now()
			var action string
			payload := map[string]any{
				"side":           side,
				"code":           q.Code,
				"price":          price,
				"qty":            qty,
				"confirm":        !prefillOnly,
				"confirm_dialog": !prefillOnly && !noDialog,
				"fast":           true,
			}
			if b == "gtja" {
				if prefillOnly {
					action = "trade.gtja.prefill"
				} else {
					action = "trade.gtja.submit"
				}
			} else {
				if prefillOnly {
					action = "trade.gs.prefill"
				} else {
					action = "trade.gs.submit"
				}
			}
			res, err := c.Call(ctx, action, payload, 25*time.Second)
			if err != nil {
				fmt.Printf("  [%s] ERROR (%dms): %v\n", b, time.Since(tb).Milliseconds(), err)
				continue
			}
			okVal, _ := res["ok"].(bool)
			if !okVal {
				fmt.Printf("  [%s] FAIL  (%dms): %v\n", b, time.Since(tb).Milliseconds(), res["err"])
			} else {
				fmt.Printf("  [%s] OK    (%dms): submitted=%v dialogs=%v\n",
					b, time.Since(tb).Milliseconds(), !prefillOnly, res["dialogs"])
			}
		}
		fmt.Printf("总耗时: %dms\n", time.Since(t0).Milliseconds())
		return nil

	case "cancel", "c", "撤单":
		brokerFlag := "both"
		scope := "all"
		for i := 0; i < len(rest); i++ {
			a := rest[i]
			switch a {
			case "-b", "--broker":
				if i+1 < len(rest) {
					brokerFlag = rest[i+1]
					i++
				}
			case "-s", "--scope":
				if i+1 < len(rest) {
					scope = rest[i+1]
					i++
				}
			case "--gtja":
				brokerFlag = "gtja"
			case "--gs":
				brokerFlag = "gs"
			}
		}
		brokers, err := parseBrokers(brokerFlag)
		if err != nil {
			return err
		}
		t0 := time.Now()
		useBatch := len(brokers) > 1 || (len(brokers) == 1 && (brokers[0] == "all" || (brokers[0] != "gtja" && brokers[0] != "guosheng")))
		if useBatch {
			reqBrokers := brokers
			if len(brokers) == 1 && brokers[0] == "all" {
				reqBrokers = nil
			}
			res, err := c.Call(ctx, "trade.batch.cancel", map[string]any{
				"brokers":        reqBrokers,
				"scope":          scope,
				"confirm":        true,
				"confirm_dialog": true,
			}, 20*time.Second)
			if err != nil {
				fmt.Printf("  [batch] CANCEL ERROR (%dms): %v\n", time.Since(t0).Milliseconds(), err)
			} else {
				if rmap, ok := res["results"].(map[string]any); ok {
					keys := make([]string, 0, len(rmap))
					for k := range rmap {
						keys = append(keys, k)
					}
					sort.Strings(keys)
					for _, b := range keys {
						if bm, ok := rmap[b].(map[string]any); ok {
							fmt.Printf("  [%s] CANCEL ok=%v elapsed=%vms total=%vms dialogs=%v err=%v\n",
								b, bm["ok"], bm["elapsed_ms"], bm["total_ms"], bm["dialogs"], bm["err"])
						}
					}
				}
				fmt.Printf("服务端并发撤单耗时: %vms | 端到端总耗时: %dms\n", res["elapsed_ms"], time.Since(t0).Milliseconds())
			}
			return nil
		}

		for _, b := range brokers {
			tb := time.Now()
			action := "trade.gtja.cancel"
			if b == "guosheng" {
				action = "trade.gs.cancel"
			}
			res, err := c.Call(ctx, action, map[string]any{
				"scope":          scope,
				"confirm":        true,
				"confirm_dialog": true,
			}, 20*time.Second)
			if err != nil {
				fmt.Printf("  [%s] CANCEL ERROR (%dms): %v\n", b, time.Since(tb).Milliseconds(), err)
				continue
			}
			fmt.Printf("  [%s] CANCEL ok=%v (%dms) dialogs=%v err=%v\n",
				b, res["ok"], time.Since(tb).Milliseconds(), res["dialogs"], res["err"])
		}
		fmt.Printf("总耗时: %dms\n", time.Since(t0).Milliseconds())
		return nil

	case "funds", "status", "f", "资金":
		t0 := time.Now()
		sum, err := c.Call(ctx, "trade.summary", map[string]any{}, 8*time.Second)
		if err != nil {
			return err
		}
		raw, _ := json.MarshalIndent(sum, "", "  ")
		fmt.Printf("%s\n(%dms)\n", string(raw), time.Since(t0).Milliseconds())
		return nil

	case "login", "l", "登录":
		t0 := time.Now()
		res, err := c.Call(ctx, "trade.auth.login_all", map[string]any{}, 50*time.Second)
		if err != nil {
			return err
		}
		raw, _ := json.MarshalIndent(res, "", "  ")
		fmt.Printf("%s\n(%dms)\n", string(raw), time.Since(t0).Milliseconds())
		return nil

	case "tile", "layout", "分屏":
		t0 := time.Now()
		res, err := c.Call(ctx, "trade.layout.tile", map[string]any{}, 10*time.Second)
		if err != nil {
			return err
		}
		raw, _ := json.MarshalIndent(res, "", "  ")
		fmt.Printf("%s\n(%dms)\n", string(raw), time.Since(t0).Milliseconds())
		return nil

	case "ready", "prepare", "就绪":
		t0 := time.Now()
		fmt.Println("1/3 正在自动登录/解锁全部券商...")
		lres, err := c.Call(ctx, "trade.auth.login_all", map[string]any{}, 55*time.Second)
		if err != nil {
			return err
		}
		fmt.Println("2/3 正在左右分屏置顶窗口...")
		tres, _ := c.Call(ctx, "trade.layout.tile", map[string]any{}, 10*time.Second)
		fmt.Println("3/3 正在核对在线状态...")
		gtja, _ := c.Call(ctx, "trade.gtja.health", map[string]any{}, 10*time.Second)
		gs, _ := c.Call(ctx, "trade.gs.health", map[string]any{}, 10*time.Second)
		out := map[string]any{"login": lres, "tile": tres, "gtja_online": gtja["online"], "gs_online": gs["online"]}
		raw, _ := json.MarshalIndent(out, "", "  ")
		fmt.Printf("%s\n总耗时: %dms\n", string(raw), time.Since(t0).Milliseconds())
		return nil

	case "passwd", "password", "改密":
		if len(rest) < 2 {
			return fmt.Errorf("usage: passwd <gtja|gs> <新密码>")
		}
		res, err := c.Call(ctx, "trade.auth.set", map[string]any{
			"broker":   rest[0],
			"password": rest[1],
		}, 10*time.Second)
		if err != nil {
			return err
		}
		fmt.Printf("密码已通过 Windows DPAPI 加密更新: broker=%v ok=%v\n", res["broker"], res["ok"])
		return nil

	case "autologin", "自动登录":
		if len(rest) < 1 {
			res, err := c.Call(ctx, "trade.auth.status", map[string]any{}, 10*time.Second)
			if err != nil {
				return err
			}
			raw, _ := json.MarshalIndent(res, "", "  ")
			fmt.Println(string(raw))
			return nil
		}
		en := (strings.ToLower(rest[0]) == "on" || rest[0] == "true" || rest[0] == "1")
		payload := map[string]any{"enabled": en}
		if len(rest) >= 2 {
			payload["time"] = rest[1]
		}
		res, err := c.Call(ctx, "trade.auth.config", payload, 10*time.Second)
		if err != nil {
			return err
		}
		raw, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(raw))
		return nil

	case "doctor", "check", "体检":
		t0 := time.Now()
		ping, err := c.Call(ctx, "win.ping", map[string]any{}, 8*time.Second)
		if err != nil {
			return fmt.Errorf("vold unreachable: %w", err)
		}
		fmt.Printf("1. Host: %v (hongjing %v, pid=%v)\n", ping["hostname"], ping["version"], ping["pid"])
		th, err := c.Call(ctx, "trade.health", map[string]any{}, 8*time.Second)
		if err != nil {
			return fmt.Errorf("trade-agent unreachable: %w", err)
		}
		fmt.Printf("2. trade-agent: v%v | keepalive=%v\n", th["version"], th["keepalive"])
		auth, _ := c.Call(ctx, "trade.auth.status", map[string]any{}, 8*time.Second)
		if am, ok := auth["auth"].(map[string]any); ok {
			fmt.Printf("3. DPAPI auth: auto_login=%v brokers=%v\n", am["auto_login"], am["brokers"])
		}
		gtja, _ := c.Call(ctx, "trade.gtja.health", map[string]any{}, 10*time.Second)
		fmt.Printf("4. 国泰海通: online=%v title=%v summary=%v\n", gtja["online"], gtja["title"], gtja["summary"])
		gs, _ := c.Call(ctx, "trade.gs.health", map[string]any{}, 10*time.Second)
		fmt.Printf("5. 国盛睿:   online=%v title=%v\n", gs["online"], gs["main_title"])
		fmt.Printf("体检耗时: %dms\n", time.Since(t0).Milliseconds())
		return nil

	default:
		return fmt.Errorf("unknown command %q (run 'tdx-trade help')", cmd)
	}
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	c := newClient(resolveServer(), resolveAgent())
	defer c.Close()

	if len(os.Args) > 1 {
		if os.Args[1] == "--rpc" {
			runRPC(ctx, c)
			return
		}
		if err := runCommand(ctx, c, os.Args[1:]); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	// Interactive persistent-WSS REPL mode
	fmt.Printf("tdx-trade 极速长连接模式 -> %s (agent: %s)\n", c.server, c.agent)
	if err := c.Connect(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "connect error: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("已连接。输入例如: buy 中国银行 跌停 100 | sell 常山北明 涨停 100 | cancel | funds | quote 中国银行 | exit")
	sc := bufio.NewScanner(os.Stdin)
	for {
		fmt.Print("trade> ")
		if !sc.Scan() {
			break
		}
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if line == "exit" || line == "quit" || line == "q" {
			break
		}
		fields := strings.Fields(line)
		if err := runCommand(ctx, c, fields); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
		}
	}
}

type rpcRequest struct {
	ID           string         `json:"id"`
	Op           string         `json:"op"`
	Query        string         `json:"query,omitempty"`
	Side         string         `json:"side,omitempty"`
	Code         string         `json:"code,omitempty"`
	PriceArg     string         `json:"price_arg,omitempty"`
	Price        float64        `json:"price,omitempty"`
	Qty          int            `json:"qty,omitempty"`
	Brokers      []string       `json:"brokers,omitempty"`
	PerBrokerQty map[string]int `json:"per_broker_qty,omitempty"`
	Scope        string         `json:"scope,omitempty"`
	PrefillOnly  bool           `json:"prefill_only,omitempty"`
	NoDialog     bool           `json:"no_dialog,omitempty"`
	Broker       string         `json:"broker,omitempty"`
	Password     string         `json:"password,omitempty"`
	Enabled      *bool          `json:"enabled,omitempty"`
	Time         string         `json:"time,omitempty"`
}

func emitRPC(v map[string]any) {
	b, _ := json.Marshal(v)
	fmt.Println(string(b))
}

func runRPC(ctx context.Context, c *Client) {
	// Pre-connect WSS in background so GUI starts instantly
	go func() {
		_ = c.Connect(ctx)
	}()
	emitRPC(map[string]any{"type": "ready", "server": c.server, "agent": c.agent})

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			emitRPC(map[string]any{"id": "", "ok": false, "err": "bad json: " + err.Error()})
			continue
		}
		t0 := time.Now()
		res := handleRPC(ctx, c, req)
		res["id"] = req.ID
		res["op"] = req.Op
		res["total_ms"] = time.Since(t0).Milliseconds()
		emitRPC(res)
	}
}

func handleRPC(ctx context.Context, c *Client, req rpcRequest) map[string]any {
	switch req.Op {
	case "brokers":
		r, err := c.Call(ctx, "trade.brokers", map[string]any{}, 10*time.Second)
		if err != nil {
			return map[string]any{"ok": false, "err": err.Error()}
		}
		return r

	case "quote":
		q, err := fetchQuote(req.Query)
		if err != nil {
			return map[string]any{"ok": false, "err": err.Error()}
		}
		return map[string]any{"ok": true, "quote": q}

	case "split_order":
		if len(req.PerBrokerQty) == 0 {
			return map[string]any{"ok": false, "err": "per_broker_qty 不能为空"}
		}
		query := req.Code
		if query == "" {
			query = req.Query
		}
		price := req.Price
		var quote *Quote
		fromCache := false
		if price <= 0 {
			var err error
			quote, fromCache, err = getQuoteForOrder(query, req.PriceArg)
			if err != nil {
				return map[string]any{"ok": false, "err": err.Error()}
			}
			p, _, err := parsePriceArg(req.PriceArg, quote)
			if err != nil {
				return map[string]any{"ok": false, "err": err.Error()}
			}
			price = p
		} else {
			if cq := lookupCachedQuote(query); cq != nil {
				quote = cq
				fromCache = true
			} else if isSixDigits(query) {
				quote = &Quote{Code: query, Name: query}
			} else {
				var err error
				quote, err = fetchQuote(query)
				if err != nil {
					return map[string]any{"ok": false, "err": err.Error()}
				}
			}
		}

		// Group brokers by identical qty so equal-qty slices still execute concurrently in 1 batch!
		qtyGroups := map[int][]string{}
		var qtyOrder []int
		for b, q := range req.PerBrokerQty {
			b = strings.TrimSpace(b)
			if b == "" || q <= 0 || q%100 != 0 {
				return map[string]any{"ok": false, "err": fmt.Sprintf("账户 %s 股数(%d)必须是 100 的正整数倍", b, q)}
			}
			if _, seen := qtyGroups[q]; !seen {
				qtyOrder = append(qtyOrder, q)
			}
			qtyGroups[q] = append(qtyGroups[q], b)
		}
		sort.Ints(qtyOrder)

		mergedResults := map[string]any{}
		allOK := true
		var lastErr string
		for _, q := range qtyOrder {
			bs := qtyGroups[q]
			sort.Strings(bs)
			r, err := c.Call(ctx, "trade.batch.order", map[string]any{
				"brokers":        bs,
				"side":           req.Side,
				"code":           quote.Code,
				"price":          price,
				"qty":            q,
				"confirm":        !req.PrefillOnly,
				"confirm_dialog": !req.PrefillOnly && !req.NoDialog,
				"prefill_only":   req.PrefillOnly,
			}, 25*time.Second)
			if err != nil {
				allOK = false
				lastErr = err.Error()
				for _, b := range bs {
					mergedResults[b] = map[string]any{"ok": false, "err": err.Error(), "qty": q}
				}
				continue
			}
			if resMap, ok := r["results"].(map[string]any); ok {
				for bk, bv := range resMap {
					if bm, ok := bv.(map[string]any); ok {
						bm["qty"] = q
						if okv, _ := bm["ok"].(bool); !okv {
							allOK = false
						}
						mergedResults[bk] = bm
					} else {
						mergedResults[bk] = bv
					}
				}
			} else if okv, _ := r["ok"].(bool); !okv {
				allOK = false
				lastErr = fmt.Sprint(r["err"])
			}
		}
		return map[string]any{
			"ok":         allOK,
			"err":        lastErr,
			"quote":      quote,
			"price":      price,
			"from_cache": fromCache,
			"results":    mergedResults,
		}

	case "order":
		brokers := req.Brokers
		if len(brokers) == 0 {
			brokers = []string{"gtja", "guosheng"}
		}
		if req.Qty <= 0 || req.Qty%100 != 0 {
			return map[string]any{"ok": false, "err": "股数必须是 100 的正整数倍"}
		}
		query := req.Code
		if query == "" {
			query = req.Query
		}
		price := req.Price
		var quote *Quote
		fromCache := false
		if price <= 0 {
			var err error
			quote, fromCache, err = getQuoteForOrder(query, req.PriceArg)
			if err != nil {
				return map[string]any{"ok": false, "err": err.Error()}
			}
			p, _, err := parsePriceArg(req.PriceArg, quote)
			if err != nil {
				return map[string]any{"ok": false, "err": err.Error()}
			}
			price = p
		} else {
			if cq := lookupCachedQuote(query); cq != nil {
				quote = cq
				fromCache = true
			} else if isSixDigits(query) {
				quote = &Quote{Code: query, Name: query}
			} else {
				var err error
				quote, err = fetchQuote(query)
				if err != nil {
					return map[string]any{"ok": false, "err": err.Error()}
				}
			}
		}

		if len(brokers) > 1 || (len(brokers) == 1 && (brokers[0] == "all" || (brokers[0] != "gtja" && brokers[0] != "guosheng"))) {
			reqBrokers := brokers
			if len(brokers) == 1 && brokers[0] == "all" {
				reqBrokers = nil
			}
			r, err := c.Call(ctx, "trade.batch.order", map[string]any{
				"brokers":        reqBrokers,
				"side":           req.Side,
				"code":           quote.Code,
				"price":          price,
				"qty":            req.Qty,
				"confirm":        !req.PrefillOnly,
				"confirm_dialog": !req.PrefillOnly && !req.NoDialog,
				"prefill_only":   req.PrefillOnly,
			}, 25*time.Second)
			if err != nil {
				return map[string]any{"ok": false, "err": err.Error()}
			}
			r["quote"] = quote
			r["price"] = price
			r["qty"] = req.Qty
			r["from_cache"] = fromCache
			return r
		}

		b := brokers[0]
		action := "trade.gtja.submit"
		if b == "gtja" && req.PrefillOnly {
			action = "trade.gtja.prefill"
		} else if b != "gtja" && req.PrefillOnly {
			action = "trade.gs.prefill"
		} else if b != "gtja" {
			action = "trade.gs.submit"
		}
		r, err := c.Call(ctx, action, map[string]any{
			"side":           req.Side,
			"code":           quote.Code,
			"price":          price,
			"qty":            req.Qty,
			"confirm":        !req.PrefillOnly,
			"confirm_dialog": !req.PrefillOnly && !req.NoDialog,
			"fast":           true,
		}, 25*time.Second)
		if err != nil {
			return map[string]any{"ok": false, "err": err.Error()}
		}
		return map[string]any{
			"ok":         r["ok"],
			"quote":      quote,
			"price":      price,
			"qty":        req.Qty,
			"from_cache": fromCache,
			"results":    map[string]any{b: r},
		}

	case "cancel":
		brokers := req.Brokers
		if len(brokers) == 0 {
			brokers = []string{"gtja", "guosheng"}
		}
		scope := req.Scope
		if scope == "" {
			scope = "all"
		}
		if len(brokers) > 1 || (len(brokers) == 1 && (brokers[0] == "all" || (brokers[0] != "gtja" && brokers[0] != "guosheng"))) {
			reqBrokers := brokers
			if len(brokers) == 1 && brokers[0] == "all" {
				reqBrokers = nil
			}
			r, err := c.Call(ctx, "trade.batch.cancel", map[string]any{
				"brokers":        reqBrokers,
				"scope":          scope,
				"confirm":        true,
				"confirm_dialog": !req.NoDialog,
			}, 20*time.Second)
			if err != nil {
				return map[string]any{"ok": false, "err": err.Error()}
			}
			return r
		}
		b := brokers[0]
		action := "trade.gtja.cancel"
		if b != "gtja" {
			action = "trade.gs.cancel"
		}
		r, err := c.Call(ctx, action, map[string]any{
			"scope":          scope,
			"confirm":        true,
			"confirm_dialog": !req.NoDialog,
		}, 20*time.Second)
		if err != nil {
			return map[string]any{"ok": false, "err": err.Error()}
		}
		return map[string]any{"ok": r["ok"], "results": map[string]any{b: r}}

	case "funds":
		r, err := c.Call(ctx, "trade.summary", map[string]any{}, 8*time.Second)
		if err != nil {
			return map[string]any{"ok": false, "err": err.Error()}
		}
		return r

	case "doctor":
		ping, err := c.Call(ctx, "win.ping", map[string]any{}, 8*time.Second)
		if err != nil {
			return map[string]any{"ok": false, "err": "vold 不可达: " + err.Error()}
		}
		th, _ := c.Call(ctx, "trade.health", map[string]any{}, 8*time.Second)
		auth, _ := c.Call(ctx, "trade.auth.status", map[string]any{}, 8*time.Second)
		gtja, _ := c.Call(ctx, "trade.gtja.health", map[string]any{}, 10*time.Second)
		gs, _ := c.Call(ctx, "trade.gs.health", map[string]any{}, 10*time.Second)
		return map[string]any{
			"ok":     true,
			"ping":   ping,
			"health": th,
			"auth":   auth,
			"gtja":   gtja,
			"gs":     gs,
		}

	case "login":
		r, err := c.Call(ctx, "trade.auth.login_all", map[string]any{}, 50*time.Second)
		if err != nil {
			return map[string]any{"ok": false, "err": err.Error()}
		}
		return r

	case "tile":
		r, err := c.Call(ctx, "trade.layout.tile", map[string]any{}, 10*time.Second)
		if err != nil {
			return map[string]any{"ok": false, "err": err.Error()}
		}
		return r

	case "ready":
		lres, err := c.Call(ctx, "trade.auth.login_all", map[string]any{}, 55*time.Second)
		if err != nil {
			return map[string]any{"ok": false, "err": err.Error()}
		}
		tres, _ := c.Call(ctx, "trade.layout.tile", map[string]any{}, 10*time.Second)
		gtja, _ := c.Call(ctx, "trade.gtja.health", map[string]any{}, 10*time.Second)
		gs, _ := c.Call(ctx, "trade.gs.health", map[string]any{}, 10*time.Second)
		allOK := false
		if g1, _ := gtja["online"].(bool); g1 {
			if g2, _ := gs["online"].(bool); g2 {
				allOK = true
			}
		}
		return map[string]any{
			"ok":    allOK,
			"login": lres,
			"tile":  tres,
			"gtja":  gtja,
			"gs":    gs,
		}

	case "passwd":
		r, err := c.Call(ctx, "trade.auth.set", map[string]any{
			"broker":   req.Broker,
			"password": req.Password,
		}, 10*time.Second)
		if err != nil {
			return map[string]any{"ok": false, "err": err.Error()}
		}
		return r

	case "autologin":
		payload := map[string]any{}
		if req.Enabled != nil {
			payload["enabled"] = *req.Enabled
		}
		if req.Time != "" {
			payload["time"] = req.Time
		}
		r, err := c.Call(ctx, "trade.auth.config", payload, 10*time.Second)
		if err != nil {
			return map[string]any{"ok": false, "err": err.Error()}
		}
		return r

	default:
		return map[string]any{"ok": false, "err": "unknown rpc op: " + req.Op}
	}
}
