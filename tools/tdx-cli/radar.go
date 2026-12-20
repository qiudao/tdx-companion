package main

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// RadarConfig defines Wyckoff cost anchors, position plan, and sector peer linkage for real-time L2 monitoring.
type RadarConfig struct {
	FocusCode     string   `json:"focus_code"`
	FocusName     string   `json:"focus_name"`
	AutoTrackTdx  bool     `json:"auto_track_tdx"`
	BasePosLayers float64  `json:"base_pos_layers"`
	MaxPosLayers  float64  `json:"max_pos_layers"`
	CostVWAP      float64  `json:"cost_vwap"`     // e.g. 23.47 (12.04 真开板建仓均价)
	IceLine       float64  `json:"ice_line"`      // e.g. 22.60 (12.04 最低价铁底 / -5%档)
	DeepDipLine   float64  `json:"deep_dip_line"` // e.g. 22.15 (-7% 深水大长腿档)
	BoxAVWAP      float64  `json:"box_avwap"`     // e.g. 24.46 (6日区间 AVWAP 转强线)
	TrapVWAP      float64  `json:"trap_vwap"`     // e.g. 25.12 (前一日套牢均价解放线)
	PeerCodes     []string `json:"peer_codes"`    // 板块联动核心股
	BigOrderWan   float64  `json:"big_order_wan"` // 默认 100 万
	HugeSweepWan  float64  `json:"huge_sweep_wan"`// 默认 500 万
}

func defaultRadarConfig() RadarConfig {
	return RadarConfig{
		FocusCode:     "000158",
		FocusName:     "常山北明",
		AutoTrackTdx:  true,
		BasePosLayers: 1.0,
		MaxPosLayers:  3.0,
		CostVWAP:      23.47,
		IceLine:       22.60,
		DeepDipLine:   22.15,
		BoxAVWAP:      24.46,
		TrapVWAP:      25.12,
		PeerCodes:     []string{"002261", "600839", "600410", "002197", "002642"},
		BigOrderWan:   100.0,
		HugeSweepWan:  500.0,
	}
}

func radarConfigPath() string {
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".tdx_local_data")
	_ = os.MkdirAll(dir, 0755)
	return filepath.Join(dir, "radar_config.json")
}

func loadRadarConfig() RadarConfig {
	cfg := defaultRadarConfig()
	raw, err := os.ReadFile(radarConfigPath())
	if err == nil && len(raw) > 2 {
		_ = json.Unmarshal(raw, &cfg)
	}
	if cfg.BigOrderWan <= 0 {
		cfg.BigOrderWan = 100
	}
	if cfg.HugeSweepWan <= 0 {
		cfg.HugeSweepWan = 500
	}
	return cfg
}

func saveRadarConfig(cfg RadarConfig) error {
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(radarConfigPath(), b, 0644)
}

// WatchlistQuote represents a real-time 5-level snapshot for one stock on Watchlist Page 1.
type WatchlistQuote struct {
	Key           string  `json:"key"`
	Code          string  `json:"code"`
	Name          string  `json:"name"`
	Kind          string  `json:"kind"`
	IsPeer        bool    `json:"is_peer"`
	IsFocus       bool    `json:"is_focus"`
	Time          string  `json:"time"`
	TimeSec       int     `json:"time_sec"`
	Price         float64 `json:"price"`
	PreClose      float64 `json:"pre_close"`
	Open          float64 `json:"open"`
	High          float64 `json:"high"`
	Low           float64 `json:"low"`
	Pct           float64 `json:"pct"`
	VWAP          float64 `json:"vwap"`
	AmtYi         float64 `json:"amt_yi"`
	TurnPct       float64 `json:"turn_pct"`
	LimitUp       float64 `json:"limit_up"`
	LimitDown     float64 `json:"limit_down"`
	Bid1Px        float64 `json:"bid1_px"`
	Bid1Hands     int64   `json:"bid1_hands"`
	Ask1Px        float64 `json:"ask1_px"`
	Ask1Hands     int64   `json:"ask1_hands"`
	Bid5TotalWan  float64 `json:"bid5_total_wan"`
	Ask5TotalWan  float64 `json:"ask5_total_wan"`
	SealType      string  `json:"seal_type"`        // "UP", "DOWN", or ""
	SealYi        float64 `json:"seal_yi"`          // 涨停封单或跌停压单金额(亿)
	SealChg15sPct float64 `json:"seal_chg_15s_pct"` // 15秒封单变化%
	Delta30sPct   float64 `json:"delta_30s_pct"`    // 30秒涨速%
	Tag           string  `json:"tag,omitempty"`
}

type ReconstructedSweep struct {
	Time       string  `json:"time"`
	TimeSec    int     `json:"time_sec"`
	Side       string  `json:"side"` // "B" or "S"
	PriceFrom  float64 `json:"price_from"`
	PriceTo    float64 `json:"price_to"`
	Hands      int64   `json:"hands"`
	AmtWan     float64 `json:"amt_wan"`
	Fills      int     `json:"fills"`
	Seq        uint32  `json:"seq"`
}

type LargeCancelEvent struct {
	Time      string  `json:"time"`
	TimeSec   int     `json:"time_sec"`
	Side      string  `json:"side"` // "B" or "S"
	Price     float64 `json:"price"`
	Hands     uint32  `json:"hands"`
	AmtWan    float64 `json:"amt_wan"`
	CancelSec uint16  `json:"cancel_sec"`
	Seq       uint32  `json:"seq"`
}

type FocusL2Metrics struct {
	Stock             string               `json:"stock"`
	Code              string               `json:"code"`
	Time              string               `json:"time"`
	Price             float64              `json:"price"`
	PreClose          float64              `json:"pre_close"`
	Pct               float64              `json:"pct"`
	High              float64              `json:"high"`
	Low               float64              `json:"low"`
	VWAP              float64              `json:"vwap"`
	TotalTicks        int                  `json:"total_ticks"`
	TotalOrders       int                  `json:"total_orders"`
	TickCacheHit      bool                 `json:"tick_cache_hit"`
	OrderCacheHit     bool                 `json:"order_cache_hit"`
	AgentScanMs       int64                `json:"agent_scan_ms"`
	// 15s & 60s rolling order-ID reconstructed big orders
	Net15sBigWan      float64              `json:"net_15s_big_wan"`
	Buy15sBigWan      float64              `json:"buy_15s_big_wan"`
	Sell15sBigWan     float64              `json:"sell_15s_big_wan"`
	Net60sBigWan      float64              `json:"net_60s_big_wan"`
	Buy60sBigWan      float64              `json:"buy_60s_big_wan"`
	Sell60sBigWan     float64              `json:"sell_60s_big_wan"`
	ActiveNet60sWan   float64              `json:"active_net_60s_wan"`
	SellToBuyRatio60s float64              `json:"sell_to_buy_ratio_60s"`
	FastCancel60sPct  float64              `json:"fast_cancel_60s_pct"`
	BidCancel30sWan   float64              `json:"bid_cancel_30s_wan"`
	AskCancel30sWan   float64              `json:"ask_cancel_30s_wan"`
	DistToIcePct      float64              `json:"dist_to_ice_pct"`
	DistToAVWAPPct    float64              `json:"dist_to_avwap_pct"`
	GearLabel         string               `json:"gear_label"`
	RecentSweeps      []ReconstructedSweep `json:"recent_sweeps"`
	RecentCancels     []LargeCancelEvent   `json:"recent_cancels"`
}

type SectorSummary struct {
	PeerCount       int     `json:"peer_count"`
	AvgPct          float64 `json:"avg_pct"`
	UpCount         int     `json:"up_count"`
	DownCount       int     `json:"down_count"`
	LimitUpCount    int     `json:"limit_up_count"`
	LimitDownCount  int     `json:"limit_down_count"`
	LimitDownSealYi float64 `json:"limit_down_seal_yi"`
	CrackPeers      string  `json:"crack_peers,omitempty"` // 跌停松动/翘板标的
	Mood            string  `json:"mood"`
}

type RadarSignal struct {
	ID        string  `json:"id"`
	Time      string  `json:"time"`
	TimeSec   int     `json:"time_sec"`
	Level     string  `json:"level"`  // "BUY", "STRONG_BUY", "SELL", "WARN", "INFO"
	Code      string  `json:"code"`
	Stock     string  `json:"stock"`
	Price     float64 `json:"price"`
	Pct       float64 `json:"pct"`
	Title     string  `json:"title"`
	Action    string  `json:"action"` // e.g. "低吸 +1成 (1→2成)" / "高抛老1成做正T" / "严禁左侧补仓"
	Reason    string  `json:"reason"`
}

type RadarStateResp struct {
	OK          bool             `json:"ok"`
	Mode        string           `json:"mode"` // "live" or "replay"
	ReplayDate  string           `json:"replay_date,omitempty"`
	ClockTime   string           `json:"clock_time"`
	ClockSec    int              `json:"clock_sec"`
	ElapsedMs   int64            `json:"elapsed_ms"`
	TdxStock    string           `json:"tdx_stock"`
	TdxOnline   bool             `json:"tdx_online"`
	Config      RadarConfig      `json:"config"`
	Sector      SectorSummary    `json:"sector"`
	Focus       FocusL2Metrics   `json:"focus"`
	Watchlist   []WatchlistQuote `json:"watchlist"`
	Signals     []RadarSignal    `json:"signals"`
	ReplayDates []string         `json:"replay_dates,omitempty"`
}

type quoteSnapPoint struct {
	sec    int
	pct    float64
	sealYi float64
}

type liveTickItem struct {
	Idx         int     `json:"idx"`
	Time        string  `json:"time"`
	TimeSec     uint16  `json:"time_sec"`
	Price       float64 `json:"price"`
	VolHands    uint32  `json:"vol_hands"`
	OddShares   uint8   `json:"odd_shares"`
	TotalShares uint64  `json:"total_shares"`
	BSFlag      string  `json:"bs_flag"`
	BuySeq      uint32  `json:"buy_seq"`
	SellSeq     uint32  `json:"sell_seq"`
}

type liveOrderItem struct {
	Idx         int     `json:"idx"`
	Time        string  `json:"time"`
	TimeSec     uint16  `json:"time_sec"`
	Price       float64 `json:"price"`
	VolHands    uint32  `json:"vol_hands"`
	OddShares   uint8   `json:"odd_shares"`
	TotalShares uint64  `json:"total_shares"`
	Flag        string  `json:"flag"`
	Side        string  `json:"side"`
	OrderType   string  `json:"order_type"`
	CancelSec   uint16  `json:"cancel_sec"`
	Seq         uint32  `json:"seq"`
}

type l2LiveResp struct {
	OK            bool            `json:"ok"`
	Stock         string          `json:"stock"`
	Title         string          `json:"title"`
	ChartType     string          `json:"chart_type"`
	TotalTicks    int             `json:"total_ticks"`
	TotalOrders   int             `json:"total_orders"`
	TickCacheHit  bool            `json:"tick_cache_hit"`
	OrderCacheHit bool            `json:"order_cache_hit"`
	ElapsedMs     int64           `json:"elapsed_ms"`
	Ticks         []liveTickItem  `json:"ticks"`
	Orders        []liveOrderItem `json:"orders"`
}

// ReplayDataset caches a full day's archived 4-table data in memory for <3ms random-access replay & full-day backtest.
type replayBookFrame struct {
	sec       int
	timeStr   string
	price     float64
	cumVolSh  float64
	cumAmt    float64
	b1Px      float64
	b1Hands   int64
	a1Px      float64
	a1Hands   int64
	bid5Wan   float64
	ask5Wan   float64
}

type replayStockBook struct {
	code      string
	name      string
	key       string
	preClose  float64
	limitUp   float64
	limitDown float64
	frames    []replayBookFrame
}

type ReplayDataset struct {
	date       string
	focusStock string
	focusCode  string
	preClose   float64
	ticks      []liveTickItem
	orders     []liveOrderItem
	books      map[string]*replayStockBook // keyed by stock name
}

type RadarEngine struct {
	mu            sync.Mutex
	client        *Client
	httpFast      *http.Client
	lanHTTP       *http.Client
	cfg           RadarConfig
	keyToName     map[string]string
	nameToKey     map[string]string
	watchTargets  []batchTarget
	lastWatchLoad time.Time
	quoteHist     map[string][]quoteSnapPoint
	liveSignals   []RadarSignal
	cooldowns     map[string]int // signalKey -> lastTimeSec
	replayCache   map[string]*ReplayDataset
	lastLiveSnap  *RadarStateResp
	lastLiveAt    time.Time
}

func NewRadarEngine(c *Client) *RadarEngine {
	keyToName, nameToKey := c.LoadSymbols()
	return &RadarEngine{
		client:      c,
		httpFast:    &http.Client{Timeout: 3500 * time.Millisecond, Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 8}},
		lanHTTP:     &http.Client{Timeout: 2500 * time.Millisecond, Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 4}},
		cfg:         loadRadarConfig(),
		keyToName:   keyToName,
		nameToKey:   nameToKey,
		quoteHist:   make(map[string][]quoteSnapPoint),
		cooldowns:   make(map[string]int),
		replayCache: make(map[string]*ReplayDataset),
	}
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func calcLimitPrices(code string, preClose float64) (up, down float64) {
	if preClose <= 0 {
		return 0, 0
	}
	ratio := 0.10
	if strings.HasPrefix(code, "30") || strings.HasPrefix(code, "68") {
		ratio = 0.20
	} else if strings.HasPrefix(code, "8") || strings.HasPrefix(code, "4") || strings.HasPrefix(code, "92") {
		ratio = 0.30
	}
	up = math.Round(preClose*(1.0+ratio)*100+1e-6) / 100
	down = math.Round(preClose*(1.0-ratio)*100+1e-6) / 100
	return up, down
}

func clockStrToSecSince0600(s string) int {
	s = strings.TrimSpace(s)
	parts := strings.Split(s, ":")
	if len(parts) < 2 {
		return 12600 // 09:30:00
	}
	h, _ := strconv.Atoi(parts[0])
	m, _ := strconv.Atoi(parts[1])
	sec := 0
	if len(parts) >= 3 {
		sec, _ = strconv.Atoi(parts[2])
	}
	if h < 6 {
		h = 9
	}
	return (h-6)*3600 + m*60 + sec
}

func secSince0600ToClock(sec int) string {
	tot := sec + 6*3600
	if tot < 0 {
		tot = 0
	}
	return fmt.Sprintf("%02d:%02d:%02d", tot/3600, (tot%3600)/60, tot%60)
}

func (re *RadarEngine) ensureWatchlistTargets() []batchTarget {
	if len(re.watchTargets) > 0 && time.Since(re.lastWatchLoad) < 30*time.Second {
		return re.watchTargets
	}
	keys, err := re.client.ReadBlockKeys("zxg.blk")
	if err != nil || len(keys) == 0 {
		// Fallback to focus + configured peers
		var fb []batchTarget
		codes := append([]string{re.cfg.FocusCode}, re.cfg.PeerCodes...)
		seen := map[string]bool{}
		for _, code := range codes {
			code = strings.TrimSpace(code)
			if len(code) != 6 || seen[code] {
				continue
			}
			seen[code] = true
			mkt := "0"
			if strings.HasPrefix(code, "6") || strings.HasPrefix(code, "5") {
				mkt = "1"
			} else if strings.HasPrefix(code, "8") || strings.HasPrefix(code, "4") || strings.HasPrefix(code, "92") {
				mkt = "2"
			}
			k := mkt + code
			fb = append(fb, batchTarget{Key: k, Code: code, Name: re.keyToName[k], Kind: "股票"})
		}
		re.watchTargets = fb
		re.lastWatchLoad = time.Now()
		return fb
	}
	maxRows := 35
	if maxRows > len(keys) {
		maxRows = len(keys)
	}
	seen := map[string]bool{}
	var targets []batchTarget
	for _, k := range keys[:maxRows] {
		if seen[k] {
			continue
		}
		seen[k] = true
		kind := classifyWatchlistKey(k)
		if kind == "" {
			continue
		}
		targets = append(targets, batchTarget{
			Key:  k,
			Code: k[1:],
			Name: re.keyToName[k],
			Kind: kind,
		})
	}
	// Ensure focus & peers are included even if scrolled below row 35
	for _, code := range append([]string{re.cfg.FocusCode}, re.cfg.PeerCodes...) {
		code = strings.TrimSpace(code)
		if len(code) != 6 {
			continue
		}
		mkt := "0"
		if strings.HasPrefix(code, "6") || strings.HasPrefix(code, "5") {
			mkt = "1"
		}
		k := mkt + code
		if !seen[k] {
			seen[k] = true
			targets = append(targets, batchTarget{
				Key:  k,
				Code: code,
				Name: re.keyToName[k],
				Kind: "股票",
			})
		}
	}
	re.watchTargets = targets
	re.lastWatchLoad = time.Now()
	return targets
}

func tdxKeyToTencentSym(key string) string {
	if len(key) != 7 {
		return ""
	}
	switch key[0] {
	case '1':
		return "sh" + key[1:]
	case '0':
		return "sz" + key[1:]
	case '2':
		return "bj" + key[1:]
	default:
		return ""
	}
}

func (re *RadarEngine) fetchLiveWatchlistQuotes(targets []batchTarget, focusCode string, peerSet map[string]bool) ([]WatchlistQuote, int) {
	if len(targets) == 0 {
		return nil, 0
	}
	var syms []string
	symToTarget := make(map[string]batchTarget, len(targets))
	for _, t := range targets {
		s := tdxKeyToTencentSym(t.Key)
		if s != "" {
			syms = append(syms, s)
			symToTarget[s] = t
		}
	}
	if len(syms) == 0 {
		return nil, 0
	}
	reqURL := "https://qt.gtimg.cn/q=" + strings.Join(syms, ",")
	resp, err := re.httpFast.Get(reqURL)
	if err != nil {
		return nil, 0
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, 0
	}

	nowWallSec := func() int {
		now := time.Now()
		return (now.Hour()-6)*3600 + now.Minute()*60 + now.Second()
	}()

	byCode := make(map[string]WatchlistQuote, len(targets))
	maxSec := 0
	for _, rawLine := range strings.Split(string(body), ";") {
		rawLine = strings.TrimSpace(rawLine)
		eq := strings.IndexByte(rawLine, '=')
		if eq < 2 {
			continue
		}
		lhs := rawLine[:eq]
		sym := strings.TrimPrefix(lhs, "v_")
		t, ok := symToTarget[sym]
		if !ok {
			continue
		}
		val := strings.Trim(rawLine[eq+1:], "\"")
		f := strings.Split(val, "~")
		if len(f) < 49 {
			continue
		}
		price, _ := strconv.ParseFloat(f[3], 64)
		preClose, _ := strconv.ParseFloat(f[4], 64)
		openPx, _ := strconv.ParseFloat(f[5], 64)
		volHands, _ := strconv.ParseFloat(f[6], 64)
		pct, _ := strconv.ParseFloat(f[32], 64)
		highPx, _ := strconv.ParseFloat(f[33], 64)
		lowPx, _ := strconv.ParseFloat(f[34], 64)
		amtWan, _ := strconv.ParseFloat(f[37], 64)
		turnPct, _ := strconv.ParseFloat(f[38], 64)
		limitUp, _ := strconv.ParseFloat(f[47], 64)
		limitDown, _ := strconv.ParseFloat(f[48], 64)

		exactAmt := amtWan * 10000.0
		if pva := strings.Split(f[35], "/"); len(pva) == 3 {
			if a, err := strconv.ParseFloat(pva[2], 64); err == nil && a > 0 {
				exactAmt = a
			}
		}
		vwap := price
		if volHands > 0 && exactAmt > 0 {
			vwap = exactAmt / (volHands * 100.0)
		}

		b1Px, _ := strconv.ParseFloat(f[9], 64)
		b1H, _ := strconv.ParseInt(f[10], 10, 64)
		a1Px, _ := strconv.ParseFloat(f[19], 64)
		a1H, _ := strconv.ParseInt(f[20], 10, 64)

		var bid5Wan, ask5Wan float64
		for lv := 0; lv < 5; lv++ {
			bp, _ := strconv.ParseFloat(f[9+lv*2], 64)
			bh, _ := strconv.ParseFloat(f[10+lv*2], 64)
			ap, _ := strconv.ParseFloat(f[19+lv*2], 64)
			ah, _ := strconv.ParseFloat(f[20+lv*2], 64)
			bid5Wan += bp * bh * 100.0 / 10000.0
			ask5Wan += ap * ah * 100.0 / 10000.0
		}

		tmStr := ""
		tSec := nowWallSec
		if len(f[30]) >= 14 {
			hh := f[30][8:10]
			mm := f[30][10:12]
			ss := f[30][12:14]
			tmStr = hh + ":" + mm + ":" + ss
			tSec = clockStrToSecSince0600(tmStr)
		}
		if tSec > maxSec {
			maxSec = tSec
		}

		sealType := ""
		sealYi := 0.0
		if limitUp > 0 && math.Abs(price-limitUp) < 0.005 && a1H == 0 && b1H > 0 {
			sealType = "UP"
			sealYi = float64(b1H) * 100.0 * limitUp / 1e8
		} else if limitDown > 0 && math.Abs(price-limitDown) < 0.005 && b1H == 0 && a1H > 0 {
			sealType = "DOWN"
			sealYi = float64(a1H) * 100.0 * limitDown / 1e8
		}

		// Sliding history for 15s seal change & 30s momentum
		hist := re.quoteHist[t.Code]
		// Use monotonic local poll clock when market is live
		snapSec := nowWallSec
		hist = append(hist, quoteSnapPoint{sec: snapSec, pct: pct, sealYi: sealYi})
		if len(hist) > 90 {
			hist = hist[len(hist)-90:]
		}
		re.quoteHist[t.Code] = hist

		var delta30s, sealChg15s float64
		for i := len(hist) - 1; i >= 0; i-- {
			age := snapSec - hist[i].sec
			if age >= 25 && age <= 45 {
				delta30s = round2(pct - hist[i].pct)
				break
			}
		}
		for i := len(hist) - 1; i >= 0; i-- {
			age := snapSec - hist[i].sec
			if age >= 12 && age <= 25 && hist[i].sealYi > 0.05 {
				sealChg15s = round2((sealYi - hist[i].sealYi) / hist[i].sealYi * 100.0)
				break
			}
		}

		tag := ""
		if sealType == "UP" {
			tag = fmt.Sprintf("封涨停 %.2f亿", sealYi)
			if sealChg15s <= -25 {
				tag += fmt.Sprintf(" ⚠️撤封%.0f%%", sealChg15s)
			}
		} else if sealType == "DOWN" {
			tag = fmt.Sprintf("封跌停 %.2f亿", sealYi)
			if sealChg15s <= -20 {
				tag += fmt.Sprintf(" 🔥翘板松动%.0f%%", sealChg15s)
			}
		} else if delta30s >= 1.6 {
			tag = fmt.Sprintf("⚡30s急拉 %+.2f%%", delta30s)
		} else if delta30s <= -1.6 {
			tag = fmt.Sprintf("💧30s急杀 %+.2f%%", delta30s)
		}

		name := t.Name
		if name == "" {
			name = t.Code
		}
		byCode[t.Code] = WatchlistQuote{
			Key:           t.Key,
			Code:          t.Code,
			Name:          name,
			Kind:          t.Kind,
			IsPeer:        peerSet[t.Code],
			IsFocus:       t.Code == focusCode,
			Time:          tmStr,
			TimeSec:       tSec,
			Price:         price,
			PreClose:      preClose,
			Open:          openPx,
			High:          highPx,
			Low:           lowPx,
			Pct:           pct,
			VWAP:          round2(vwap),
			AmtYi:         round2(exactAmt / 1e8),
			TurnPct:       turnPct,
			LimitUp:       limitUp,
			LimitDown:     limitDown,
			Bid1Px:        b1Px,
			Bid1Hands:     b1H,
			Ask1Px:        a1Px,
			Ask1Hands:     a1H,
			Bid5TotalWan:  round2(bid5Wan),
			Ask5TotalWan:  round2(ask5Wan),
			SealType:      sealType,
			SealYi:        round2(sealYi),
			SealChg15sPct: sealChg15s,
			Delta30sPct:   delta30s,
			Tag:           tag,
		}
	}

	out := make([]WatchlistQuote, 0, len(targets))
	for _, t := range targets {
		if q, ok := byCode[t.Code]; ok {
			out = append(out, q)
		}
	}
	return out, maxSec
}

func summarizeSector(quotes []WatchlistQuote) SectorSummary {
	var s SectorSummary
	var sumPct float64
	var cracks []string
	for _, q := range quotes {
		if !q.IsPeer && !q.IsFocus {
			continue
		}
		if q.IsFocus {
			continue
		}
		s.PeerCount++
		sumPct += q.Pct
		if q.Pct > 0 {
			s.UpCount++
		} else if q.Pct < 0 {
			s.DownCount++
		}
		if q.SealType == "UP" {
			s.LimitUpCount++
		} else if q.SealType == "DOWN" {
			s.LimitDownCount++
			s.LimitDownSealYi += q.SealYi
			if q.SealChg15sPct <= -20 {
				cracks = append(cracks, fmt.Sprintf("%s(封单%.0f%%)", q.Name, q.SealChg15sPct))
			}
		}
	}
	if s.PeerCount > 0 {
		s.AvgPct = round2(sumPct / float64(s.PeerCount))
	}
	s.LimitDownSealYi = round2(s.LimitDownSealYi)
	s.CrackPeers = strings.Join(cracks, ", ")
	switch {
	case s.LimitDownCount >= 2 && s.CrackPeers == "":
		s.Mood = fmt.Sprintf("❄️ 板块退潮冰点 (%d只封跌停 压单%.2f亿)", s.LimitDownCount, s.LimitDownSealYi)
	case s.CrackPeers != "":
		s.Mood = "🔥 跌停翘板松动: " + s.CrackPeers
	case s.LimitUpCount >= 1 && s.AvgPct >= 1.5:
		s.Mood = fmt.Sprintf("🚀 板块强势共振 (%d只涨停 均%+0.2f%%)", s.LimitUpCount, s.AvgPct)
	case s.AvgPct >= 0.3:
		s.Mood = fmt.Sprintf("🟢 板块温和修复 (均%+0.2f%%)", s.AvgPct)
	case s.AvgPct <= -3.0:
		s.Mood = fmt.Sprintf("⚠️ 板块分歧承压 (均%+0.2f%%)", s.AvgPct)
	default:
		s.Mood = fmt.Sprintf("⚖️ 板块分化震荡 (均%+0.2f%%)", s.AvgPct)
	}
	return s
}

func computeFocusMetricsAndSignals(
	cfg RadarConfig,
	focusQuote WatchlistQuote,
	ticks []liveTickItem,
	orders []liveOrderItem,
	sector SectorSummary,
	watchlist []WatchlistQuote,
	clockSec int,
	cooldowns map[string]int,
) (FocusL2Metrics, []RadarSignal) {
	m := FocusL2Metrics{
		Stock:       focusQuote.Name,
		Code:        focusQuote.Code,
		Time:        secSince0600ToClock(clockSec),
		Price:       focusQuote.Price,
		PreClose:    focusQuote.PreClose,
		Pct:         focusQuote.Pct,
		High:        focusQuote.High,
		Low:         focusQuote.Low,
		VWAP:        focusQuote.VWAP,
		TotalTicks:  len(ticks),
		TotalOrders: len(orders),
	}
	if len(ticks) > 0 {
		lastTk := ticks[len(ticks)-1]
		if lastTk.Price > 0 {
			m.Price = lastTk.Price
			m.Time = lastTk.Time
			if m.PreClose > 0 {
				m.Pct = round2((m.Price/m.PreClose - 1.0) * 100.0)
			}
		}
	}
	if cfg.IceLine > 0 && m.Price > 0 {
		m.DistToIcePct = round2((m.Price/cfg.IceLine - 1.0) * 100.0)
	}
	if cfg.BoxAVWAP > 0 && m.Price > 0 {
		m.DistToAVWAPPct = round2((m.Price/cfg.BoxAVWAP - 1.0) * 100.0)
	}
	switch {
	case m.Pct <= -8.5:
		m.GearLabel = "🚨 跌停磁吸极险区 (<-8.5%)"
	case m.Pct <= -6.3:
		m.GearLabel = "🎯 -7% 深水大长腿狙击档"
	case m.Pct <= -4.3 || (cfg.IceLine > 0 && math.Abs(m.Price-cfg.IceLine)/cfg.IceLine <= 0.008):
		m.GearLabel = "🛡️ -5% / 冰线成本防守档"
	case m.Pct <= -2.4:
		m.GearLabel = "👀 -3% 10日线浅分歧档"
	case cfg.BoxAVWAP > 0 && m.Price >= cfg.BoxAVWAP:
		m.GearLabel = "🚀 站上 6日AVWAP 强势区"
	default:
		m.GearLabel = "⚖️ 箱体中枢博弈区"
	}

	// Reconstruct order-ID aggressive sweeps & dumps over 60s and 15s windows
	type seqAgg struct {
		side      string
		firstSec  int
		firstTime string
		pFrom     float64
		pTo       float64
		shares    uint64
		amt       float64
		fills     int
		seq       uint32
	}

	buyOrders60 := make(map[uint32]*seqAgg, 512)
	sellOrders60 := make(map[uint32]*seqAgg, 512)
	allBuySeq60 := make(map[uint32]float64, 1024)
	allSellSeq60 := make(map[uint32]float64, 1024)

	var activeBuy60, activeSell60 float64
	var low5m, high5m, high2m, low2m float64 = 1e9, 0, 0, 1e9
	for i := len(ticks) - 1; i >= 0; i-- {
		tk := ticks[i]
		ts := int(tk.TimeSec)
		if ts > clockSec {
			continue
		}
		age := clockSec - ts
		if age > 300 {
			break
		}
		if tk.Price > 0 {
			if tk.Price < low5m {
				low5m = tk.Price
			}
			if tk.Price > high5m {
				high5m = tk.Price
			}
			if age <= 120 {
				if tk.Price > high2m {
					high2m = tk.Price
				}
				if tk.Price < low2m {
					low2m = tk.Price
				}
			}
		}
		if age > 60 {
			continue
		}
		amt := tk.Price * float64(tk.TotalShares)
		if tk.BuySeq > 0 {
			allBuySeq60[tk.BuySeq] += amt
		}
		if tk.SellSeq > 0 {
			allSellSeq60[tk.SellSeq] += amt
		}
		if tk.BSFlag == "B" {
			activeBuy60 += amt
			if tk.BuySeq > 0 {
				ag := buyOrders60[tk.BuySeq]
				if ag == nil {
					ag = &seqAgg{side: "B", firstSec: ts, firstTime: tk.Time, pFrom: tk.Price, pTo: tk.Price, seq: tk.BuySeq}
					buyOrders60[tk.BuySeq] = ag
				}
				ag.firstSec = ts
				ag.firstTime = tk.Time
				ag.pFrom = tk.Price // iterating backwards
				ag.shares += tk.TotalShares
				ag.amt += amt
				ag.fills++
			}
		} else if tk.BSFlag == "S" {
			activeSell60 += amt
			if tk.SellSeq > 0 {
				ag := sellOrders60[tk.SellSeq]
				if ag == nil {
					ag = &seqAgg{side: "S", firstSec: ts, firstTime: tk.Time, pFrom: tk.Price, pTo: tk.Price, seq: tk.SellSeq}
					sellOrders60[tk.SellSeq] = ag
				}
				ag.firstSec = ts
				ag.firstTime = tk.Time
				ag.pFrom = tk.Price
				ag.shares += tk.TotalShares
				ag.amt += amt
				ag.fills++
			}
		}
	}
	m.ActiveNet60sWan = round2((activeBuy60 - activeSell60) / 10000.0)

	if len(allBuySeq60) > 0 && len(allSellSeq60) > 0 {
		var totB, totS float64
		for _, v := range allBuySeq60 {
			totB += v
		}
		for _, v := range allSellSeq60 {
			totS += v
		}
		avgB := totB / float64(len(allBuySeq60))
		avgS := totS / float64(len(allSellSeq60))
		if avgB > 0 {
			m.SellToBuyRatio60s = round2(avgS / avgB)
		}
	}

	bigThreshYuan := cfg.BigOrderWan * 10000.0
	if bigThreshYuan <= 0 {
		bigThreshYuan = 1000000.0
	}
	var sweeps []ReconstructedSweep
	var hugeBuy20sWan, hugeSell20sWan float64
	for _, ag := range buyOrders60 {
		if ag.amt >= bigThreshYuan {
			w := ag.amt / 10000.0
			m.Buy60sBigWan += w
			if clockSec-ag.firstSec <= 15 {
				m.Buy15sBigWan += w
			}
			if clockSec-ag.firstSec <= 25 && w >= cfg.HugeSweepWan*0.6 {
				hugeBuy20sWan += w
			}
			sweeps = append(sweeps, ReconstructedSweep{
				Time: ag.firstTime, TimeSec: ag.firstSec, Side: "B",
				PriceFrom: ag.pFrom, PriceTo: ag.pTo,
				Hands: int64(ag.shares / 100), AmtWan: round2(w), Fills: ag.fills, Seq: ag.seq,
			})
		}
	}
	for _, ag := range sellOrders60 {
		if ag.amt >= bigThreshYuan {
			w := ag.amt / 10000.0
			m.Sell60sBigWan += w
			if clockSec-ag.firstSec <= 15 {
				m.Sell15sBigWan += w
			}
			if clockSec-ag.firstSec <= 25 && w >= cfg.HugeSweepWan*0.6 {
				hugeSell20sWan += w
			}
			sweeps = append(sweeps, ReconstructedSweep{
				Time: ag.firstTime, TimeSec: ag.firstSec, Side: "S",
				PriceFrom: ag.pFrom, PriceTo: ag.pTo,
				Hands: int64(ag.shares / 100), AmtWan: round2(w), Fills: ag.fills, Seq: ag.seq,
			})
		}
	}
	m.Buy15sBigWan = round2(m.Buy15sBigWan)
	m.Sell15sBigWan = round2(m.Sell15sBigWan)
	m.Net15sBigWan = round2(m.Buy15sBigWan - m.Sell15sBigWan)
	m.Buy60sBigWan = round2(m.Buy60sBigWan)
	m.Sell60sBigWan = round2(m.Sell60sBigWan)
	m.Net60sBigWan = round2(m.Buy60sBigWan - m.Sell60sBigWan)

	sort.Slice(sweeps, func(i, j int) bool {
		if sweeps[i].TimeSec != sweeps[j].TimeSec {
			return sweeps[i].TimeSec > sweeps[j].TimeSec
		}
		return sweeps[i].AmtWan > sweeps[j].AmtWan
	})
	if len(sweeps) > 12 {
		sweeps = sweeps[:12]
	}
	m.RecentSweeps = sweeps

	// Analyze L2 orders (cancels, fast fake resting orders, seal pull warnings)
	var cancelCnt60, fastCancelCnt60 int
	var bidCancel30, askCancel30 float64
	var cancels []LargeCancelEvent
	for i := len(orders) - 1; i >= 0; i-- {
		od := orders[i]
		ts := int(od.TimeSec)
		if ts > clockSec {
			continue
		}
		age := clockSec - ts
		if age > 60 {
			break
		}
		if od.OrderType != "cancel" {
			continue
		}
		cancelCnt60++
		if od.CancelSec > 0 && od.CancelSec <= 3 {
			fastCancelCnt60++
		}
		amtW := od.Price * float64(od.TotalShares) / 10000.0
		if age <= 30 {
			if od.Side == "B" {
				bidCancel30 += amtW
			} else {
				askCancel30 += amtW
			}
		}
		if amtW >= 200.0 {
			cancels = append(cancels, LargeCancelEvent{
				Time: od.Time, TimeSec: ts, Side: od.Side, Price: od.Price,
				Hands: od.VolHands, AmtWan: round2(amtW), CancelSec: od.CancelSec, Seq: od.Seq,
			})
		}
	}
	if cancelCnt60 > 0 {
		m.FastCancel60sPct = round2(float64(fastCancelCnt60) / float64(cancelCnt60) * 100.0)
	}
	m.BidCancel30sWan = round2(bidCancel30)
	m.AskCancel30sWan = round2(askCancel30)
	if len(cancels) > 10 {
		cancels = cancels[:10]
	}
	m.RecentCancels = cancels

	// --- Strategy Signal Rules ---
	var newSigs []RadarSignal
	canFire := func(key string, minGapSec int) bool {
		if prev, ok := cooldowns[key]; ok && clockSec-prev >= 0 && clockSec-prev < minGapSec {
			return false
		}
		cooldowns[key] = clockSec
		return true
	}

	if m.Price > 0 && clockSec >= 12605 { // after 09:30:05
		// 1. Deep Dip / Cost-Anchor Spring Absorption (深水大长腿 / 成本带主力抢筹破底翻)
		inDeepOrCostZone := m.Pct <= -6.2 ||
			(cfg.IceLine > 0 && m.Low > 0 && m.Low <= cfg.IceLine+0.05 && m.Price >= cfg.IceLine && math.Abs(m.Price-cfg.IceLine)/cfg.IceLine <= 0.025) ||
			(cfg.CostVWAP > 0 && m.Low > 0 && m.Low <= cfg.CostVWAP && math.Abs(m.Price-cfg.CostVWAP)/cfg.CostVWAP <= 0.018)
		notSealedDown := focusQuote.LimitDown == 0 || m.Price > focusQuote.LimitDown+0.08
		if inDeepOrCostZone && notSealedDown && (hugeBuy20sWan >= cfg.HugeSweepWan || m.Net60sBigWan >= 1200) && m.Sell15sBigWan < 300 {
			if low5m < 1e8 && m.Price >= low5m*1.004 && canFire("DEEP_SPRING_BUY", 240) {
				peerNote := ""
				if sector.CrackPeers != "" {
					peerNote = " + 板块翘板共振(" + sector.CrackPeers + ")"
				}
				newSigs = append(newSigs, RadarSignal{
					ID:      fmt.Sprintf("%d_DEEP_SPRING", clockSec),
					Time:    m.Time,
					TimeSec: clockSec,
					Level:   "STRONG_BUY",
					Code:    m.Code,
					Stock:   m.Stock,
					Price:   m.Price,
					Pct:     m.Pct,
					Title:   "🟢🔥 深水/成本线主力扫单承接 (Spring破底翻)" + peerNote,
					Action:  fmt.Sprintf("右侧低吸 +1成 (仓位 %.0f→%.0f成，冲高可做正T)", cfg.BasePosLayers, math.Min(cfg.MaxPosLayers, cfg.BasePosLayers+1)),
					Reason:  fmt.Sprintf("现价%.2f(%+.2f%%)于低点%.2f止跌勾头，60s大单净买%+.0f万(近25s大买扫单%.0f万)，卖压枯竭", m.Price, m.Pct, m.Low, m.Net60sBigWan, hugeBuy20sWan),
				})
			}
		}

		// 2. -5% / IceLine Standard Support Hold (冰线止跌低吸做正T)
		nearExplicitIce := cfg.IceLine > 0 && m.Price >= cfg.IceLine-0.05 && m.Price <= cfg.IceLine+0.25
		nearMinus5Gear := m.Pct <= -4.5 && m.Pct > -6.2
		if (nearExplicitIce || nearMinus5Gear) && m.Net60sBigWan >= 900 && m.Sell15sBigWan == 0 && low2m < 1e8 && m.Price >= low2m+0.08 {
			if canFire("ICE_SUPPORT_BUY", 300) {
				anchorDesc := fmt.Sprintf("回踩 -5%% 心理支撑档(现%.2f, %+.2f%%)", m.Price, m.Pct)
				if nearExplicitIce {
					anchorDesc = fmt.Sprintf("回踩冰线%.2f获支撑(现%.2f, %+.2f%%)", cfg.IceLine, m.Price, m.Pct)
				}
				newSigs = append(newSigs, RadarSignal{
					ID:      fmt.Sprintf("%d_ICE_BUY", clockSec),
					Time:    m.Time,
					TimeSec: clockSec,
					Level:   "BUY",
					Code:    m.Code,
					Stock:   m.Stock,
					Price:   m.Price,
					Pct:     m.Pct,
					Title:   "🟢 -5% / 冰线支撑企稳勾头",
					Action:  fmt.Sprintf("低吸 +1成做正T (%.0f→%.0f成，反抽阻力区T出老仓)", cfg.BasePosLayers, math.Min(cfg.MaxPosLayers, cfg.BasePosLayers+1)),
					Reason:  fmt.Sprintf("%s，15s零大单砸盘，60s大单净流入%+.0f万", anchorDesc, m.Net60sBigWan),
				})
			}
		}

		// 3. Wyckoff UT Trap / Bull-Trap Distribution Warning (冲高诱多背离高抛)
		inResistZone := m.Pct >= 2.2 || (cfg.BoxAVWAP > 0 && high5m >= cfg.BoxAVWAP && m.PreClose <= cfg.BoxAVWAP+0.2)
		sectorWeak := sector.AvgPct <= -0.5 || sector.LimitDownCount >= 1
		distribFlow := (m.SellToBuyRatio60s >= 1.50 && m.Sell60sBigWan >= 800) || m.Net60sBigWan <= -1400
		pullingBack := (high5m > 0 && m.Price <= high5m*0.990) || (m.VWAP > 0 && high5m > m.VWAP*1.008 && m.Price < m.VWAP)
		if inResistZone && distribFlow && pullingBack && (sectorWeak || m.FastCancel60sPct >= 25) {
			if canFire("UT_TRAP_SELL", 240) {
				newSigs = append(newSigs, RadarSignal{
					ID:      fmt.Sprintf("%d_UT_SELL", clockSec),
					Time:    m.Time,
					TimeSec: clockSec,
					Level:   "SELL",
					Code:    m.Code,
					Stock:   m.Stock,
					Price:   m.Price,
					Pct:     m.Pct,
					Title:   "🟠 威科夫 UT 冲高诱多/派发背离",
					Action:  "高抛 T 出 1 成可卖老仓锁利降成本（防冲高回落闷杀）",
					Reason:  fmt.Sprintf("冲高%.2f回落至%.2f，60s卖/买均笔比%.2fx，大单净流%+.0f万，板块均%+0.2f%%(%d只跌停)", high5m, m.Price, m.SellToBuyRatio60s, m.Net60sBigWan, sector.AvgPct, sector.LimitDownCount),
				})
			}
		}

		// 4. Aggressive Institutional Dump / Ice-Break Cascade Warning (主力连续万手核砸预警)
		if (hugeSell20sWan >= cfg.HugeSweepWan*1.8 || m.Net60sBigWan <= -2200) && (m.VWAP == 0 || m.Price < m.VWAP) && low2m < 1e8 && m.Price <= low2m+0.06 {
			if canFire("DUMP_WARN", 180) {
				iceNote := "严禁左侧补仓接飞刀，等止跌双底"
				if cfg.IceLine > 0 && m.Price < cfg.IceLine {
					iceNote = fmt.Sprintf("⚠️已跌穿冰线%.2f！严禁补仓，谨防破冰杀向-7%%/-10%%", cfg.IceLine)
				}
				newSigs = append(newSigs, RadarSignal{
					ID:      fmt.Sprintf("%d_DUMP_WARN", clockSec),
					Time:    m.Time,
					TimeSec: clockSec,
					Level:   "WARN",
					Code:    m.Code,
					Stock:   m.Stock,
					Price:   m.Price,
					Pct:     m.Pct,
					Title:   "🔴 主力连续大单主动核砸跳水",
					Action:  iceNote,
					Reason:  fmt.Sprintf("现价%.2f(%+.2f%%)运行于均线%.2f下方，60s大单净砸%.0f万(近25s核砸%.0f万)", m.Price, m.Pct, m.VWAP, m.Net60sBigWan, hugeSell20sWan),
				})
			}
		}

		// 5. True Wyckoff AVWAP / Intraday High Strong Breakout (真卡位弱转强放量突破)
		crossAVWAP := cfg.BoxAVWAP > 0 && m.PreClose < cfg.BoxAVWAP+0.15 && m.Price >= cfg.BoxAVWAP
		intradaySurge := m.Pct >= 2.0 && (m.VWAP == 0 || m.Price >= m.VWAP*1.005)
		if (crossAVWAP || intradaySurge) && (m.VWAP == 0 || m.Price >= m.VWAP) && m.Net60sBigWan >= 2600 &&
			(m.SellToBuyRatio60s == 0 || m.SellToBuyRatio60s <= 1.35) && sector.AvgPct > -1.0 {
			if canFire("AVWAP_BREAKOUT", 300) {
				titleStr := "🚀 主力万手扫货日内放量强突破"
				keyDesc := fmt.Sprintf("站稳分时均线%.2f上方", m.VWAP)
				if crossAVWAP {
					titleStr = "🚀 放量真突破 6日AVWAP 强弱线"
					keyDesc = fmt.Sprintf("突破站上AVWAP %.2f及均线%.2f", cfg.BoxAVWAP, m.VWAP)
				}
				newSigs = append(newSigs, RadarSignal{
					ID:      fmt.Sprintf("%d_BREAKOUT", clockSec),
					Time:    m.Time,
					TimeSec: clockSec,
					Level:   "STRONG_BUY",
					Code:    m.Code,
					Stock:   m.Stock,
					Price:   m.Price,
					Pct:     m.Pct,
					Title:   titleStr,
					Action:  fmt.Sprintf("右侧确认加 +1成 (站稳解放线可打满%.0f成，注意板块跟随度)", cfg.MaxPosLayers),
					Reason:  fmt.Sprintf("%s，60s主力大单净扫%+.0f万，卖/买均笔比%.2fx", keyDesc, m.Net60sBigWan, m.SellToBuyRatio60s),
				})
			}
		}

		// 6. Focus Limit-Up Seal Pull Escape Warning (涨停大额撤封单防炸板秒逃)
		if focusQuote.LimitUp > 0 && math.Abs(m.Price-focusQuote.LimitUp) < 0.02 && (m.BidCancel30sWan >= 1500 || focusQuote.SealChg15sPct <= -28) {
			if canFire("LIMIT_UP_PULL", 60) {
				newSigs = append(newSigs, RadarSignal{
					ID:      fmt.Sprintf("%d_SEAL_PULL", clockSec),
					Time:    m.Time,
					TimeSec: clockSec,
					Level:   "SELL",
					Code:    m.Code,
					Stock:   m.Stock,
					Price:   m.Price,
					Pct:     m.Pct,
					Title:   "🚨 涨停板主力大额撤封单 (炸板逃顶预警)",
					Action:  "准备撤排板买单 / 持仓防炸板秒砸止盈",
					Reason:  fmt.Sprintf("涨停价%.2f处30s买撤%.0f万，15s封单变化%+.0f%%(剩余%.2f亿)", focusQuote.LimitUp, m.BidCancel30sWan, focusQuote.SealChg15sPct, focusQuote.SealYi),
				})
			}
		}
	}

	// 7. Sector Watchlist Peer Limit-Down Crack / Rocket Alert
	for _, wq := range watchlist {
		if wq.IsFocus || !wq.IsPeer {
			continue
		}
		if wq.SealType == "DOWN" && wq.SealChg15sPct <= -28 && wq.SealYi >= 0.30 && canFire("PEER_CRACK_"+wq.Code, 300) {
			newSigs = append(newSigs, RadarSignal{
				ID:      fmt.Sprintf("%d_CRACK_%s", clockSec, wq.Code),
				Time:    m.Time,
				TimeSec: clockSec,
				Level:   "INFO",
				Code:    wq.Code,
				Stock:   wq.Name,
				Price:   wq.Price,
				Pct:     wq.Pct,
				Title:   fmt.Sprintf("🔥 板块风向标【%s】跌停压单骤减翘板", wq.Name),
				Action:  "板块恐慌松动信号，重点观察主盯龙头是否同步勾头买点",
				Reason:  fmt.Sprintf("%s 跌停压单15s骤减%.0f%% (现余%.2f亿)", wq.Name, wq.SealChg15sPct, wq.SealYi),
			})
		} else if wq.Delta30sPct >= 2.2 && canFire("PEER_ROCKET_"+wq.Code, 120) {
			newSigs = append(newSigs, RadarSignal{
				ID:      fmt.Sprintf("%d_ROCKET_%s", clockSec, wq.Code),
				Time:    m.Time,
				TimeSec: clockSec,
				Level:   "INFO",
				Code:    wq.Code,
				Stock:   wq.Name,
				Price:   wq.Price,
				Pct:     wq.Pct,
				Title:   fmt.Sprintf("⚡ 板块联动股【%s】30秒点火急拉 %+.2f%%", wq.Name, wq.Delta30sPct),
				Action:  "板块资金回流点火，观察主盯股跟风强度",
				Reason:  fmt.Sprintf("%s 现价%.2f(%+.2f%%)，成交%.2f亿", wq.Name, wq.Price, wq.Pct, wq.AmtYi),
			})
		}
	}

	return m, newSigs
}

// LiveSnapshot builds a complete real-time radar frame from Tencent batch 5-level quotes + win-agent /data/l2-live concurrently.
func (re *RadarEngine) LiveSnapshot() RadarStateResp {
	t0 := time.Now()
	re.mu.Lock()
	cfg := re.cfg
	targets := re.ensureWatchlistTargets()
	// Check last known pre_close for price band guard
	var lastPreClose float64
	re.mu.Unlock()

	peerSet := make(map[string]bool, len(cfg.PeerCodes))
	for _, pc := range cfg.PeerCodes {
		peerSet[strings.TrimSpace(pc)] = true
	}

	var (
		wg          sync.WaitGroup
		watchlist   []WatchlistQuote
		maxQuoteSec int
		liveRes     l2LiveResp
		tdxOnline   bool
		tdxStock    string
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		q := url.Values{}
		q.Set("tail_ticks", "3000")
		q.Set("tail_orders", "3500")
		if lastPreClose > 0 {
			q.Set("min_p", fmt.Sprintf("%.2f", lastPreClose*0.68))
			q.Set("max_p", fmt.Sprintf("%.2f", lastPreClose*1.35))
		}
		resp, err := re.lanHTTP.Get(re.client.BaseURL + "/data/l2-live?" + q.Encode())
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if json.Unmarshal(body, &liveRes) == nil && liveRes.OK {
				tdxOnline = true
				tdxStock = strings.TrimSpace(liveRes.Stock)
			}
		}
	}()

	go func() {
		defer wg.Done()
		re.mu.Lock()
		watchlist, maxQuoteSec = re.fetchLiveWatchlistQuotes(targets, cfg.FocusCode, peerSet)
		re.mu.Unlock()
	}()
	wg.Wait()

	if tdxOnline && cfg.AutoTrackTdx && tdxStock != "" {
		if k, ok := re.nameToKey[tdxStock]; ok && len(k) == 7 {
			cfg.FocusCode = k[1:]
			cfg.FocusName = tdxStock
			for i := range watchlist {
				watchlist[i].IsFocus = (watchlist[i].Code == cfg.FocusCode)
			}
		}
	}

	var focusQuote WatchlistQuote
	for _, wq := range watchlist {
		if wq.Code == cfg.FocusCode {
			focusQuote = wq
			break
		}
	}
	if focusQuote.Code == "" {
		focusQuote = WatchlistQuote{Code: cfg.FocusCode, Name: cfg.FocusName}
	}
	// Discard liveRes ticks/orders if Tongdaxin is currently viewing a different stock than locked FocusName
	if !cfg.AutoTrackTdx && tdxStock != "" && focusQuote.Name != "" && tdxStock != focusQuote.Name {
		liveRes.Ticks = nil
		liveRes.Orders = nil
	}

	clockSec := maxQuoteSec
	if len(liveRes.Ticks) > 0 {
		lastTS := int(liveRes.Ticks[len(liveRes.Ticks)-1].TimeSec)
		if lastTS > clockSec {
			clockSec = lastTS
		}
	}
	if clockSec <= 0 {
		now := time.Now()
		clockSec = (now.Hour()-6)*3600 + now.Minute()*60 + now.Second()
	}

	sector := summarizeSector(watchlist)

	re.mu.Lock()
	focusMetrics, newSigs := computeFocusMetricsAndSignals(
		cfg, focusQuote, liveRes.Ticks, liveRes.Orders, sector, watchlist, clockSec, re.cooldowns,
	)
	focusMetrics.TotalTicks = liveRes.TotalTicks
	focusMetrics.TotalOrders = liveRes.TotalOrders
	focusMetrics.TickCacheHit = liveRes.TickCacheHit
	focusMetrics.OrderCacheHit = liveRes.OrderCacheHit
	focusMetrics.AgentScanMs = liveRes.ElapsedMs

	if len(newSigs) > 0 {
		re.liveSignals = append(newSigs, re.liveSignals...)
		if len(re.liveSignals) > 60 {
			re.liveSignals = re.liveSignals[:60]
		}
	}
	sigsCopy := append([]RadarSignal(nil), re.liveSignals...)
	re.mu.Unlock()

	res := RadarStateResp{
		OK:          true,
		Mode:        "live",
		ClockTime:   secSince0600ToClock(clockSec),
		ClockSec:    clockSec,
		ElapsedMs:   time.Since(t0).Milliseconds(),
		TdxStock:    tdxStock,
		TdxOnline:   tdxOnline,
		Config:      cfg,
		Sector:      sector,
		Focus:       focusMetrics,
		Watchlist:   watchlist,
		Signals:     sigsCopy,
		ReplayDates: listArchivedDates(),
	}
	re.mu.Lock()
	resCopy := res
	re.lastLiveSnap = &resCopy
	re.lastLiveAt = time.Now()
	re.mu.Unlock()
	return res
}

func listArchivedDates() []string {
	entries, err := os.ReadDir(l2CacheDir())
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var dates []string
	for _, e := range entries {
		nm := e.Name()
		if len(nm) > 12 && strings.HasSuffix(nm, "_ticks.csv.gz") {
			d := nm[:8]
			if !seen[d] {
				seen[d] = true
				dates = append(dates, d)
			}
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(dates)))
	return dates
}

// --- Historical 4-Table Replay & Full-Day Backtest Loader ---

func (re *RadarEngine) loadReplayDataset(dateStr, focusName string) (*ReplayDataset, error) {
	cacheKey := dateStr + "_" + focusName
	re.mu.Lock()
	if ds, ok := re.replayCache[cacheKey]; ok {
		re.mu.Unlock()
		return ds, nil
	}
	re.mu.Unlock()

	dir := l2CacheDir()
	safeFocus := sanitizeStockFilename(focusName)
	focusCode := re.cfg.FocusCode
	if k, ok := re.nameToKey[focusName]; ok && len(k) == 7 {
		focusCode = k[1:]
	}

	ds := &ReplayDataset{
		date:       dateStr,
		focusStock: focusName,
		focusCode:  focusCode,
		books:      make(map[string]*replayStockBook),
	}

	// 1. Load focus _ticks.csv.gz
	ticksPath := filepath.Join(dir, fmt.Sprintf("%s_%s_ticks.csv.gz", dateStr, safeFocus))
	if f, err := os.Open(ticksPath); err == nil {
		gz, errGz := gzip.NewReader(f)
		if errGz == nil {
			sc := bufio.NewScanner(gz)
			sc.Buffer(make([]byte, 64*1024), 1024*1024)
			first := true
			for sc.Scan() {
				if first {
					first = false
					continue
				}
				p := strings.Split(sc.Text(), ",")
				if len(p) < 9 {
					continue
				}
				idx, _ := strconv.Atoi(p[0])
				px, _ := strconv.ParseFloat(p[2], 64)
				vh, _ := strconv.ParseUint(p[3], 10, 32)
				odd, _ := strconv.ParseUint(p[4], 10, 8)
				totSh, _ := strconv.ParseUint(p[5], 10, 64)
				bSeq, _ := strconv.ParseUint(p[7], 10, 32)
				sSeq, _ := strconv.ParseUint(p[8], 10, 32)
				tSec := clockStrToSecSince0600(p[1])
				ds.ticks = append(ds.ticks, liveTickItem{
					Idx: idx, Time: p[1], TimeSec: uint16(tSec), Price: px,
					VolHands: uint32(vh), OddShares: uint8(odd), TotalShares: totSh,
					BSFlag: p[6], BuySeq: uint32(bSeq), SellSeq: uint32(sSeq),
				})
			}
			_ = gz.Close()
		}
		_ = f.Close()
	}

	// 2. Load focus orders (.csv.gz) — keep cancel orders + large orders >= 100w to keep RAM compact & blazing fast
	ordersPath := filepath.Join(dir, fmt.Sprintf("%s_%s.csv.gz", dateStr, safeFocus))
	if f, err := os.Open(ordersPath); err == nil {
		gz, errGz := gzip.NewReader(f)
		if errGz == nil {
			sc := bufio.NewScanner(gz)
			sc.Buffer(make([]byte, 64*1024), 1024*1024)
			first := true
			for sc.Scan() {
				if first {
					first = false
					continue
				}
				p := strings.Split(sc.Text(), ",")
				if len(p) < 12 {
					continue
				}
				otype := p[8]
				px, _ := strconv.ParseFloat(p[2], 64)
				totSh, _ := strconv.ParseUint(p[5], 10, 64)
				if otype != "cancel" && px*float64(totSh) < 500000 {
					continue
				}
				idx, _ := strconv.Atoi(p[0])
				vh, _ := strconv.ParseUint(p[3], 10, 32)
				csec, _ := strconv.ParseUint(p[10], 10, 16)
				seq, _ := strconv.ParseUint(p[11], 10, 32)
				tSec := clockStrToSecSince0600(p[1])
				ds.orders = append(ds.orders, liveOrderItem{
					Idx: idx, Time: p[1], TimeSec: uint16(tSec), Price: px,
					VolHands: uint32(vh), TotalShares: totSh, Flag: p[6],
					Side: p[7], OrderType: otype, CancelSec: uint16(csec), Seq: uint32(seq),
				})
			}
			_ = gz.Close()
		}
		_ = f.Close()
	}

	// 3. Load all archived stocks for that date (_trades.csv.gz for exact pre_close + _book.csv.gz for 3s 10-level book)
	entries, _ := os.ReadDir(dir)
	prefix := dateStr + "_"
	stockNames := map[string]bool{}
	for _, e := range entries {
		nm := e.Name()
		if !strings.HasPrefix(nm, prefix) {
			continue
		}
		if strings.HasSuffix(nm, "_trades.csv.gz") {
			sn := strings.TrimSuffix(strings.TrimPrefix(nm, prefix), "_trades.csv.gz")
			stockNames[sn] = true
		} else if strings.HasSuffix(nm, "_book.csv.gz") {
			sn := strings.TrimSuffix(strings.TrimPrefix(nm, prefix), "_book.csv.gz")
			stockNames[sn] = true
		}
	}

	for sn := range stockNames {
		key := re.nameToKey[sn]
		code := ""
		if len(key) == 7 {
			code = key[1:]
		}
		sb := &replayStockBook{code: code, name: sn, key: key}

		// Read pre_close (and fallback frames if _book is absent, e.g. 荣联科技) from _trades.csv.gz
		trPath := filepath.Join(dir, fmt.Sprintf("%s_%s_trades.csv.gz", dateStr, sn))
		var tradeFrames []replayBookFrame
		if f, err := os.Open(trPath); err == nil {
			gz, errGz := gzip.NewReader(f)
			if errGz == nil {
				sc := bufio.NewScanner(gz)
				first := true
				var cumSh, cumAmt float64
				for sc.Scan() {
					if first {
						first = false
						continue
					}
					p := strings.Split(sc.Text(), ",")
					if len(p) < 9 {
						continue
					}
					if sb.preClose == 0 {
						sb.preClose, _ = strconv.ParseFloat(p[8], 64)
					}
					if p[7] == "pre_auction" {
						continue
					}
					px, _ := strconv.ParseFloat(p[2], 64)
					sh, _ := strconv.ParseFloat(p[5], 64)
					cumSh += sh
					cumAmt += px * sh
					tradeFrames = append(tradeFrames, replayBookFrame{
						sec: clockStrToSecSince0600(p[1]), timeStr: p[1],
						price: px, cumVolSh: cumSh, cumAmt: cumAmt,
					})
				}
				_ = gz.Close()
			}
			_ = f.Close()
		}

		// Read 3s book frames from _book.csv.gz
		bkPath := filepath.Join(dir, fmt.Sprintf("%s_%s_book.csv.gz", dateStr, sn))
		if f, err := os.Open(bkPath); err == nil {
			gz, errGz := gzip.NewReader(f)
			if errGz == nil {
				sc := bufio.NewScanner(gz)
				sc.Buffer(make([]byte, 64*1024), 1024*1024)
				first := true
				for sc.Scan() {
					if first {
						first = false
						continue
					}
					p := strings.Split(sc.Text(), ",")
					if len(p) < 52 {
						continue
					}
					px, _ := strconv.ParseFloat(p[2], 64)
					cumVol, _ := strconv.ParseFloat(p[4], 64) // shares in _book
					cumAmt, _ := strconv.ParseFloat(p[5], 64)
					b1p, _ := strconv.ParseFloat(p[12], 64)
					b1v, _ := strconv.ParseFloat(p[13], 64) // shares in _book
					a1p, _ := strconv.ParseFloat(p[32], 64)
					a1v, _ := strconv.ParseFloat(p[33], 64)
					var bid5W, ask5W float64
					for lv := 0; lv < 5; lv++ {
						bp, _ := strconv.ParseFloat(p[12+lv*2], 64)
						bv, _ := strconv.ParseFloat(p[13+lv*2], 64)
						ap, _ := strconv.ParseFloat(p[32+lv*2], 64)
						av, _ := strconv.ParseFloat(p[33+lv*2], 64)
						bid5W += bp * bv / 10000.0
						ask5W += ap * av / 10000.0
					}
					// Detect if _book vol is in hands or shares by comparing cumAmt / max(cumVol,1) vs px
					volMul := 1.0
					if cumVol > 0 && px > 0 && (cumAmt/cumVol) > px*20 {
						volMul = 100.0
					}
					b1Hands := int64(b1v * volMul / 100.0)
					a1Hands := int64(a1v * volMul / 100.0)
					sb.frames = append(sb.frames, replayBookFrame{
						sec:      clockStrToSecSince0600(p[1]),
						timeStr:  p[1],
						price:    px,
						cumVolSh: cumVol * volMul,
						cumAmt:   cumAmt,
						b1Px:     b1p,
						b1Hands:  b1Hands,
						a1Px:     a1p,
						a1Hands:  a1Hands,
						bid5Wan:  bid5W * volMul,
						ask5Wan:  ask5W * volMul,
					})
				}
				_ = gz.Close()
			}
			_ = f.Close()
		}
		if len(sb.frames) == 0 {
			sb.frames = tradeFrames
		}
		if sb.preClose > 0 && sb.code != "" {
			sb.limitUp, sb.limitDown = calcLimitPrices(sb.code, sb.preClose)
		}
		if sn == focusName && sb.preClose > 0 {
			ds.preClose = sb.preClose
		}
		ds.books[sn] = sb
	}

	if len(ds.ticks) == 0 && len(ds.books) == 0 {
		return nil, fmt.Errorf("未找到日期 %s 股票 %s 的云盘 L2 归档数据", dateStr, focusName)
	}

	re.mu.Lock()
	re.replayCache[cacheKey] = ds
	re.mu.Unlock()
	return ds, nil
}

func buildReplayWatchlistAt(ds *ReplayDataset, cfg RadarConfig, clockSec int) ([]WatchlistQuote, WatchlistQuote) {
	peerSet := make(map[string]bool, len(cfg.PeerCodes))
	for _, pc := range cfg.PeerCodes {
		peerSet[strings.TrimSpace(pc)] = true
	}

	var list []WatchlistQuote
	var focusQ WatchlistQuote
	for _, sb := range ds.books {
		if len(sb.frames) == 0 {
			continue
		}
		// Binary search latest frame <= clockSec
		idx := sort.Search(len(sb.frames), func(i int) bool { return sb.frames[i].sec > clockSec }) - 1
		if idx < 0 {
			idx = 0
		}
		fr := sb.frames[idx]
		var highPx, lowPx, openPx float64 = 0, 1e9, 0
		for i := 0; i <= idx; i++ {
			p := sb.frames[i].price
			if p <= 0 {
				continue
			}
			if openPx == 0 && sb.frames[i].sec >= 12300 {
				openPx = p
			}
			if p > highPx {
				highPx = p
			}
			if p < lowPx {
				lowPx = p
			}
		}
		if lowPx > 1e8 {
			lowPx = fr.price
		}
		pct := 0.0
		if sb.preClose > 0 && fr.price > 0 {
			pct = round2((fr.price/sb.preClose - 1.0) * 100.0)
		}
		vwap := fr.price
		if fr.cumVolSh > 0 && fr.cumAmt > 0 {
			vwap = round2(fr.cumAmt / fr.cumVolSh)
		}

		sealAt := func(f replayBookFrame) (string, float64) {
			if sb.limitUp > 0 && math.Abs(f.price-sb.limitUp) < 0.005 && f.a1Hands == 0 && f.b1Hands > 0 {
				return "UP", float64(f.b1Hands) * 100.0 * sb.limitUp / 1e8
			}
			if sb.limitDown > 0 && math.Abs(f.price-sb.limitDown) < 0.005 && f.b1Hands == 0 && f.a1Hands > 0 {
				return "DOWN", float64(f.a1Hands) * 100.0 * sb.limitDown / 1e8
			}
			return "", 0
		}
		sealType, sealYi := sealAt(fr)

		// Look back 30s & 15s
		var delta30s, sealChg15s float64
		idx30 := sort.Search(idx+1, func(i int) bool { return sb.frames[i].sec >= clockSec-30 })
		if idx30 <= idx && sb.preClose > 0 && sb.frames[idx30].price > 0 {
			pct30 := (sb.frames[idx30].price/sb.preClose - 1.0) * 100.0
			delta30s = round2(pct - pct30)
		}
		idx15 := sort.Search(idx+1, func(i int) bool { return sb.frames[i].sec >= clockSec-15 })
		if idx15 <= idx {
			_, prevSeal := sealAt(sb.frames[idx15])
			if prevSeal > 0.05 {
				sealChg15s = round2((sealYi - prevSeal) / prevSeal * 100.0)
			}
		}

		tag := ""
		if sealType == "UP" {
			tag = fmt.Sprintf("封涨停 %.2f亿", sealYi)
			if sealChg15s <= -25 {
				tag += fmt.Sprintf(" ⚠️撤封%.0f%%", sealChg15s)
			}
		} else if sealType == "DOWN" {
			tag = fmt.Sprintf("封跌停 %.2f亿", sealYi)
			if sealChg15s <= -20 {
				tag += fmt.Sprintf(" 🔥翘板松动%.0f%%", sealChg15s)
			}
		} else if delta30s >= 1.6 {
			tag = fmt.Sprintf("⚡30s急拉 %+.2f%%", delta30s)
		} else if delta30s <= -1.6 {
			tag = fmt.Sprintf("💧30s急杀 %+.2f%%", delta30s)
		}

		isFocus := sb.name == ds.focusStock || (sb.code != "" && sb.code == ds.focusCode)
		wq := WatchlistQuote{
			Key:           sb.key,
			Code:          sb.code,
			Name:          sb.name,
			Kind:          "股票",
			IsPeer:        peerSet[sb.code],
			IsFocus:       isFocus,
			Time:          fr.timeStr,
			TimeSec:       fr.sec,
			Price:         fr.price,
			PreClose:      sb.preClose,
			Open:          openPx,
			High:          highPx,
			Low:           lowPx,
			Pct:           pct,
			VWAP:          vwap,
			AmtYi:         round2(fr.cumAmt / 1e8),
			LimitUp:       sb.limitUp,
			LimitDown:     sb.limitDown,
			Bid1Px:        fr.b1Px,
			Bid1Hands:     fr.b1Hands,
			Ask1Px:        fr.a1Px,
			Ask1Hands:     fr.a1Hands,
			Bid5TotalWan:  round2(fr.bid5Wan),
			Ask5TotalWan:  round2(fr.ask5Wan),
			SealType:      sealType,
			SealYi:        round2(sealYi),
			SealChg15sPct: sealChg15s,
			Delta30sPct:   delta30s,
			Tag:           tag,
		}
		if isFocus {
			focusQ = wq
		}
		list = append(list, wq)
	}

	sort.Slice(list, func(i, j int) bool {
		if list[i].IsFocus != list[j].IsFocus {
			return list[i].IsFocus
		}
		if list[i].IsPeer != list[j].IsPeer {
			return list[i].IsPeer
		}
		return list[i].AmtYi > list[j].AmtYi
	})
	if focusQ.Name == "" {
		focusQ = WatchlistQuote{Code: ds.focusCode, Name: ds.focusStock, PreClose: ds.preClose}
	}
	return list, focusQ
}

// ReplaySnapshot evaluates the exact real-time radar engine at historical timestamp `clockStr` (HH:MM:SS).
func (re *RadarEngine) ReplaySnapshot(dateStr, stockName, clockStr string) (RadarStateResp, error) {
	t0 := time.Now()
	re.mu.Lock()
	cfg := re.cfg
	re.mu.Unlock()

	if stockName == "" {
		stockName = cfg.FocusName
	}
	if dateStr == "" {
		dates := listArchivedDates()
		if len(dates) > 0 {
			dateStr = dates[0]
		} else {
			dateStr = latestTradingDateStr()
		}
	}
	ds, err := re.loadReplayDataset(dateStr, stockName)
	if err != nil {
		return RadarStateResp{OK: false}, err
	}
	cfg.FocusName = ds.focusStock
	cfg.FocusCode = ds.focusCode

	clockSec := clockStrToSecSince0600(clockStr)
	watchlist, focusQ := buildReplayWatchlistAt(ds, cfg, clockSec)
	sector := summarizeSector(watchlist)

	// Binary search tick & order slices <= clockSec (last 3500 records)
	tEnd := sort.Search(len(ds.ticks), func(i int) bool { return int(ds.ticks[i].TimeSec) > clockSec })
	tStart := tEnd - 3500
	if tStart < 0 {
		tStart = 0
	}
	oEnd := sort.Search(len(ds.orders), func(i int) bool { return int(ds.orders[i].TimeSec) > clockSec })
	oStart := oEnd - 3500
	if oStart < 0 {
		oStart = 0
	}

	// Accumulate signals from 09:30:05 up to clockSec at 15s intervals + exact clockSec so the signal feed reflects everything fired up to T
	cd := make(map[string]int)
	var allSigs []RadarSignal
	stepStart := 12610
	if clockSec < stepStart {
		stepStart = clockSec
	}
	for s := stepStart; s < clockSec; s += 15 {
		wlS, fqS := buildReplayWatchlistAt(ds, cfg, s)
		secS := summarizeSector(wlS)
		te := sort.Search(tEnd, func(i int) bool { return int(ds.ticks[i].TimeSec) > s })
		ts0 := te - 2500
		if ts0 < 0 {
			ts0 = 0
		}
		oe := sort.Search(oEnd, func(i int) bool { return int(ds.orders[i].TimeSec) > s })
		os0 := oe - 2500
		if os0 < 0 {
			os0 = 0
		}
		_, sigs := computeFocusMetricsAndSignals(cfg, fqS, ds.ticks[ts0:te], ds.orders[os0:oe], secS, wlS, s, cd)
		if len(sigs) > 0 {
			allSigs = append(sigs, allSigs...)
		}
	}
	focusM, curSigs := computeFocusMetricsAndSignals(
		cfg, focusQ, ds.ticks[tStart:tEnd], ds.orders[oStart:oEnd], sector, watchlist, clockSec, cd,
	)
	focusM.TotalTicks = tEnd
	focusM.TotalOrders = oEnd
	if len(curSigs) > 0 {
		allSigs = append(curSigs, allSigs...)
	}
	if len(allSigs) > 60 {
		allSigs = allSigs[:60]
	}

	return RadarStateResp{
		OK:          true,
		Mode:        "replay",
		ReplayDate:  dateStr,
		ClockTime:   secSince0600ToClock(clockSec),
		ClockSec:    clockSec,
		ElapsedMs:   time.Since(t0).Milliseconds(),
		TdxStock:    ds.focusStock,
		TdxOnline:   true,
		Config:      cfg,
		Sector:      sector,
		Focus:       focusM,
		Watchlist:   watchlist,
		Signals:     allSigs,
		ReplayDates: listArchivedDates(),
	}, nil
}

// BacktestDay scans an entire archived session (09:30:05 ~ 15:00:00) at 5-second resolution.
func (re *RadarEngine) BacktestDay(dateStr, stockName string) ([]RadarSignal, int64, error) {
	t0 := time.Now()
	re.mu.Lock()
	cfg := re.cfg
	re.mu.Unlock()
	if stockName == "" {
		stockName = cfg.FocusName
	}
	if dateStr == "" {
		dates := listArchivedDates()
		if len(dates) > 0 {
			dateStr = dates[0]
		}
	}
	ds, err := re.loadReplayDataset(dateStr, stockName)
	if err != nil {
		return nil, 0, err
	}
	cfg.FocusName = ds.focusStock
	cfg.FocusCode = ds.focusCode

	cd := make(map[string]int)
	var out []RadarSignal
	// Morning 09:30:05..11:30:00 (12605..19800) & Afternoon 13:00:05..15:00:00 (25205..32400)
	windows := [][2]int{{12605, 19800}, {25205, 32400}}
	for _, win := range windows {
		for s := win[0]; s <= win[1]; s += 5 {
			wl, fq := buildReplayWatchlistAt(ds, cfg, s)
			sec := summarizeSector(wl)
			te := sort.Search(len(ds.ticks), func(i int) bool { return int(ds.ticks[i].TimeSec) > s })
			ts0 := te - 2500
			if ts0 < 0 {
				ts0 = 0
			}
			oe := sort.Search(len(ds.orders), func(i int) bool { return int(ds.orders[i].TimeSec) > s })
			os0 := oe - 2500
			if os0 < 0 {
				os0 = 0
			}
			_, sigs := computeFocusMetricsAndSignals(cfg, fq, ds.ticks[ts0:te], ds.orders[os0:oe], sec, wl, s, cd)
			out = append(out, sigs...)
		}
	}
	return out, time.Since(t0).Milliseconds(), nil
}

// registerRadarRoutes attaches /api/radar/* endpoints to the L2 web console mux (port 19878).
func registerRadarRoutes(mux *http.ServeMux, c *Client) *RadarEngine {
	eng := NewRadarEngine(c)

	mux.HandleFunc("/api/radar/state", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		q := r.URL.Query()
		mode := strings.ToLower(strings.TrimSpace(q.Get("mode")))
		if mode == "replay" {
			tm := strings.TrimSpace(q.Get("time"))
			if tm == "" {
				tm = "14:57:00"
			}
			res, err := eng.ReplaySnapshot(q.Get("date"), q.Get("stock"), tm)
			if err != nil {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
				return
			}
			_ = json.NewEncoder(w).Encode(res)
			return
		}
		res := eng.LiveSnapshot()
		_ = json.NewEncoder(w).Encode(res)
	})

	mux.HandleFunc("/api/radar/config", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if r.Method == http.MethodPost {
			var next RadarConfig
			if err := json.NewDecoder(r.Body).Decode(&next); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
				return
			}
			eng.mu.Lock()
			if next.FocusCode != "" && next.FocusName == "" {
				for k, nm := range eng.keyToName {
					if len(k) == 7 && k[1:] == next.FocusCode {
						next.FocusName = nm
						break
					}
				}
			}
			eng.cfg = next
			eng.watchTargets = nil // force refresh
			eng.cooldowns = make(map[string]int)
			eng.mu.Unlock()
			_ = saveRadarConfig(next)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "config": next})
			return
		}
		eng.mu.Lock()
		cfg := eng.cfg
		eng.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "config": cfg})
	})

	mux.HandleFunc("/api/radar/backtest", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		q := r.URL.Query()
		sigs, ms, err := eng.BacktestDay(q.Get("date"), q.Get("stock"))
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":         true,
			"count":      len(sigs),
			"elapsed_ms": ms,
			"signals":    sigs,
		})
	})
	return eng
}

func cmdRadar(c *Client, args []string) error {
	fs := flag.NewFlagSet("radar", flag.ContinueOnError)
	backtestDate := fs.String("backtest", "", "对指定历史归档日期(如 20261211)执行全天逐5秒实时策略信号回测")
	stock := fs.String("stock", "", "回测或主盯股票名称（默认 常山北明）")
	watch := fs.Bool("watch", false, "终端实时刷新盯盘模式（每 1 秒刷新一次）")
	asJSON := fs.Bool("json", false, "JSON 格式输出")
	if err := fs.Parse(args); err != nil {
		return err
	}

	eng := NewRadarEngine(c)
	if *stock != "" {
		eng.mu.Lock()
		eng.cfg.FocusName = *stock
		if k, ok := eng.nameToKey[*stock]; ok && len(k) == 7 {
			eng.cfg.FocusCode = k[1:]
		}
		eng.cfg.AutoTrackTdx = false
		eng.mu.Unlock()
	}

	if *backtestDate != "" {
		sigs, ms, err := eng.BacktestDay(*backtestDate, *stock)
		if err != nil {
			return err
		}
		if *asJSON {
			b, _ := json.MarshalIndent(sigs, "", "  ")
			fmt.Println(string(b))
			return nil
		}
		fmt.Printf("=== %s %s 全天 L2 实时策略回测 (%d 条信号 | 耗时 %dms) ===\n",
			*backtestDate, eng.cfg.FocusName, len(sigs), ms)
		for i, s := range sigs {
			fmt.Printf("[%02d] %s | %-6s %6.2f (%+6.2f%%) | %s\n     👉 操作: %s\n     📊 依据: %s\n",
				i+1, s.Time, s.Stock, s.Price, s.Pct, s.Title, s.Action, s.Reason)
		}
		return nil
	}

	printSnap := func(st RadarStateResp) {
		fmt.Printf("[%s] 主盯: %s(%s) %.2f (%+.2f%% | 均%.2f) | %s | L2扫描:%dms(tickHit=%v,ordHit=%v)\n",
			st.ClockTime, st.Focus.Stock, st.Focus.Code, st.Focus.Price, st.Focus.Pct, st.Focus.VWAP,
			st.Focus.GearLabel, st.Focus.AgentScanMs, st.Focus.TickCacheHit, st.Focus.OrderCacheHit)
		fmt.Printf("  60s大单净流: %+.0f万 (买%.0f万 / 卖%.0f万) | 卖/买均笔比: %.2fx | 快撤率: %.1f%% | %s\n",
			st.Focus.Net60sBigWan, st.Focus.Buy60sBigWan, st.Focus.Sell60sBigWan,
			st.Focus.SellToBuyRatio60s, st.Focus.FastCancel60sPct, st.Sector.Mood)
		if len(st.Signals) > 0 {
			latest := st.Signals[0]
			fmt.Printf("  🔔 最新信号 [%s]: %s -> %s\n", latest.Time, latest.Title, latest.Action)
		}
	}

	if !*watch {
		st := eng.LiveSnapshot()
		if *asJSON {
			b, _ := json.MarshalIndent(st, "", "  ")
			fmt.Println(string(b))
			return nil
		}
		printSnap(st)
		return nil
	}

	for {
		st := eng.LiveSnapshot()
		printSnap(st)
		time.Sleep(1 * time.Second)
	}
}
