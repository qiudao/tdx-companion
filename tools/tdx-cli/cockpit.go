package main

import (
	"compress/gzip"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// StrategyType enumerates the 5 tactical playbook cards.
type StrategyType string

const (
	StratVDipWave2   StrategyType = "v_dip_wave2"  // 急跌博二波 (V型 1-2-3-4)
	StratIntradayT0  StrategyType = "intraday_t0"  // 高波日内做T机 (VWAP+L2)
	StratDualBook    StrategyType = "dual_book"    // 全天候双账本 (50%趋势做T + 50%急跌重炮)
	StratSeedTrend   StrategyType = "seed_trend"   // 主线种子顺势跟进
	StratHighDefense StrategyType = "high_defense" // 高位防守退出机
)

// ExecMode defines progressive execution permission levels.
type ExecMode string

const (
	ExecSignalOnly ExecMode = "signal_only" // 仅信号提醒
	ExecSemiAuto   ExecMode = "semi_auto"   // 半自动弹窗确认
	ExecFullAuto   ExecMode = "full_auto"   // 全自动托管 (当前为模拟托管账本，后续可接实盘接口)
)

// PriceTrack represents a horizontal trigger/risk line drawn on both Web Cockpit & Qt K-line.
type PriceTrack struct {
	Label string  `json:"label"`
	Price float64 `json:"price"`
	Kind  string  `json:"kind"` // "buy", "sell", "vwap", "floor", "stop", "dev", "defense"
	Color string  `json:"color"`
	Note  string  `json:"note,omitempty"`
}

// StrategyParams holds tunable parameters across the 5 tactical cards.
type StrategyParams struct {
	// Common & structural anchors
	IronFloor       float64 `json:"iron_floor"`        // 铁底锚价 (如 22.00)
	HardStop        float64 `json:"hard_stop"`         // 证伪硬熔断线 (如 21.50)
	AVWAPLine       float64 `json:"avwap_line"`        // 10日筹码冰线 AVWAP (如 23.43)
	DefenseLine     float64 `json:"defense_line"`      // 昨日低点/防守警报线 (如 26.86)
	Dev100Line      float64 `json:"dev100_line"`       // 明100 严重异动线
	Dev200Line      float64 `json:"dev200_line"`       // 明200 严重异动线
	DevGuardPct     float64 `json:"dev_guard_pct"`     // 距异动红线 < X% 自动降仓 (默认 8%)
	MaxDailyTranche int     `json:"max_daily_tranche"` // 单日最多触发档数 (默认 1，防T+1单日打满)
	WindowDays      int     `json:"window_days"`       // 策略有效交易日窗口 (如 20)
	MinAmtYi        float64 `json:"min_amt_yi"`        // 人气最低日成交额门槛 (亿，低于则停止狙击)

	// V-type 1-2-3-4 & Crash Sniper
	Drop1Pct    float64 `json:"drop1_pct"`    // 左侧第1枪回撤% (默认 -5%)
	Drop2Pct    float64 `json:"drop2_pct"`    // 左侧第2枪急跌% (默认 -16%)
	TakeProfit1 float64 `json:"tp1_pct"`      // 一档止盈% (默认 +12%)
	TakeProfit2 float64 `json:"tp2_pct"`      // 二档止盈% (默认 +20%)
	Left1Pct    float64 `json:"left1_pct"`    // 10%
	Left2Pct    float64 `json:"left2_pct"`    // 20%
	Right3Pct   float64 `json:"right3_pct"`   // 30%
	Right4Pct   float64 `json:"right4_pct"`   // 40%

	// Intraday VWAP + L2 T+0 & Dual Book
	BaseTargetPct    float64 `json:"base_target_pct"`    // 常驻底仓目标% (默认 35%)
	TSlicePct        float64 `json:"t_slice_pct"`        // 单次做T仓位% (默认 15%)
	TBuyOffsetPct    float64 `json:"t_buy_offset_pct"`   // 正T买点相对VWAP偏离% (默认 -2.5%)
	TSellOffsetPct   float64 `json:"t_sell_offset_pct"`  // 反T卖点相对VWAP偏离% (默认 +3.5%)
	FlattenAt1450    bool    `json:"flatten_at_1450"`    // 14:50 强平当日T仓不留隔夜
	LimitUpHold      bool    `json:"limit_up_hold"`      // 涨停封死豁免不卖飞
	L2FilterEnabled  bool    `json:"l2_filter_enabled"`  // 启用L2核砸过滤
	L2BlockSmashWan  float64 `json:"l2_block_smash_wan"` // 60秒核砸阈值(万，默认500万)
	L2MinNetBigWan   float64 `json:"l2_min_net_big_wan"` // 右侧确认要求60秒大单净买门槛(万)
}

// MountedStrategy represents one stock's active playbook card & paper ledger state.
type MountedStrategy struct {
	ID            string         `json:"id"`
	Code          string         `json:"code"`
	Key           string         `json:"key"` // 7-char tdx key
	Name          string         `json:"name"`
	Strategy      StrategyType   `json:"strategy"`
	StrategyLabel string         `json:"strategy_label"`
	ExecMode      ExecMode       `json:"exec_mode"`
	Status        string         `json:"status"` // "ACTIVE", "DEFENSIVE", "KILLED", "PAUSED"
	BudgetWan     float64        `json:"budget_wan"`
	Note          string         `json:"note,omitempty"`
	Params        StrategyParams `json:"params"`

	// Paper / live tracked position state
	PosShares       int64   `json:"pos_shares"`        // 总持股数
	AvailShares     int64   `json:"avail_shares"`      // T+1 可卖股数
	AvgCost         float64 `json:"avg_cost"`          // 持仓均价
	TodayTNetShares int64   `json:"today_t_net_shares"`// 今日T+0净变动股数 (正=已正T待平, 负=已反T待接回)
	TodayTranches   int     `json:"today_tranches"`    // 今日已触发加仓档数
	RealizedPnLYuan float64 `json:"realized_pnl_yuan"` // 已实现盈亏(元)
	TodayTPnLYuan   float64 `json:"today_t_pnl_yuan"`  // 今日T+0收益(元)
	LastTradeDate   string  `json:"last_trade_date"`
	UpdatedAt       string  `json:"updated_at"`
}

// PendingAction represents a semi-auto signal awaiting user click confirmation.
type PendingAction struct {
	ID            string  `json:"id"`
	StrategyID    string  `json:"strategy_id"`
	Code          string  `json:"code"`
	Name          string  `json:"name"`
	StrategyLabel string  `json:"strategy_label"`
	Side          string  `json:"side"` // "BUY" or "SELL"
	Price         float64 `json:"price"`
	Shares        int64   `json:"shares"`
	AmountWan     float64 `json:"amount_wan"`
	Tag           string  `json:"tag"`
	Reason        string  `json:"reason"`
	L2Check       string  `json:"l2_check"`
	CreatedAt     string  `json:"created_at"`
	Status        string  `json:"status"` // "PENDING", "CONFIRMED", "REJECTED", "AUTO_FILLED"
}

// ExecutionLog records executed or blocked strategy events.
type ExecutionLog struct {
	Time   string  `json:"time"`
	Code   string  `json:"code"`
	Name   string  `json:"name"`
	Kind   string  `json:"kind"` // "BUY", "SELL", "BLOCKED", "STATE", "INFO"
	Price  float64 `json:"price"`
	Shares int64   `json:"shares"`
	Msg    string  `json:"msg"`
}

// CockpitStore is persisted to ~/.tdx_local_data/strategy_cockpit.json.
type CockpitStore struct {
	GlobalBuyPaused bool              `json:"global_buy_paused"`
	Strategies      []MountedStrategy `json:"strategies"`
	Pending         []PendingAction   `json:"pending"`
	Logs            []ExecutionLog    `json:"logs"`
}

// StrategyLiveView enriches MountedStrategy with live quote, L2 filter HUD, and horizontal price tracks.
type StrategyLiveView struct {
	MountedStrategy
	Price            float64      `json:"price"`
	PreClose         float64      `json:"pre_close"`
	Open             float64      `json:"open"`
	High             float64      `json:"high"`
	Low              float64      `json:"low"`
	Pct              float64      `json:"pct"`
	VWAP             float64      `json:"vwap"`
	VWAPDiffPct      float64      `json:"vwap_diff_pct"`
	AmtYi            float64      `json:"amt_yi"`
	TurnPct          float64      `json:"turn_pct"`
	LimitUp          float64      `json:"limit_up"`
	LimitDown        float64      `json:"limit_down"`
	PosValueWan      float64      `json:"pos_value_wan"`
	PosPct           float64      `json:"pos_pct"`
	UnrealizedPnLPct float64      `json:"unrealized_pnl_pct"`
	UnrealizedYuan   float64      `json:"unrealized_yuan"`
	DistToDev200Pct  float64      `json:"dist_to_dev200_pct"`
	DistToFloorPct   float64      `json:"dist_to_floor_pct"`
	Drop3DPct        float64      `json:"drop3d_pct"`
	Ref3DHigh        float64      `json:"ref3d_high"`
	NextTriggerHint  string       `json:"next_trigger_hint"`
	L2LiveConnected  bool         `json:"l2_live_connected"`
	L2SellBuyRatio   float64      `json:"l2_sell_buy_ratio"`
	L2NetBig60sWan   float64      `json:"l2_net_big_60s_wan"`
	L2Smash60sCount  int          `json:"l2_smash_60s_count"`
	L2FilterPass     bool         `json:"l2_filter_pass"`
	L2FilterMsg      string       `json:"l2_filter_msg"`
	Tracks           []PriceTrack `json:"tracks"`
}

// CockpitMarketHUD summarizes global market turnover & active status.
type CockpitMarketHUD struct {
	ClockTime       string  `json:"clock_time"`
	TwoMarketAmtYi  float64 `json:"two_market_amt_yi"`
	SHAmtYi         float64 `json:"sh_amt_yi"`
	SZAmtYi         float64 `json:"sz_amt_yi"`
	SHPct           float64 `json:"sh_pct"`
	SZPct           float64 `json:"sz_pct"`
	CYBPct          float64 `json:"cyb_pct"`
	TotalBudgetWan  float64 `json:"total_budget_wan"`
	TotalPosWan     float64 `json:"total_pos_wan"`
	TotalPosPct     float64 `json:"total_pos_pct"`
	TodayTPnLYuan   float64 `json:"today_t_pnl_yuan"`
	GlobalBuyPaused bool    `json:"global_buy_paused"`
	ArchivedDates   []string `json:"archived_dates"`
}

// CockpitStateResp is the full payload for GET /api/strategies/state.
type CockpitStateResp struct {
	OK         bool               `json:"ok"`
	Market     CockpitMarketHUD   `json:"market"`
	Strategies []StrategyLiveView `json:"strategies"`
	Pending    []PendingAction    `json:"pending"`
	Logs       []ExecutionLog     `json:"logs"`
}

// PrefillResp returns auto-calibrated strategy parameters from real 35-day daily bars & deviation metrics.
type PrefillResp struct {
	OK           bool           `json:"ok"`
	Code         string         `json:"code"`
	Key          string         `json:"key"`
	Name         string         `json:"name"`
	Strategy     StrategyType   `json:"strategy"`
	LastClose    float64        `json:"last_close"`
	LastDate     string         `json:"last_date"`
	High3D       float64        `json:"high_3d"`
	AvgAmp10D    float64        `json:"avg_amp_10d"`
	AVWAP10D     float64        `json:"avwap_10d"`
	MA5          float64        `json:"ma5"`
	MA10         float64        `json:"ma10"`
	PrevLow      float64        `json:"prev_low"`
	PrevAmtYi    float64        `json:"prev_amt_yi"`
	Dev10Pct     float64        `json:"dev10_pct"`
	Dev30Pct     float64        `json:"dev30_pct"`
	Next100      float64        `json:"next_100"`
	Next200      float64        `json:"next_200"`
	Params       StrategyParams `json:"params"`
	Tracks       []PriceTrack   `json:"tracks"`
}

// ReplayTrade records one simulated execution during historical L2 replay.
type ReplayTrade struct {
	Time      string  `json:"time"`
	Side      string  `json:"side"` // "BUY", "SELL", "BLOCKED"
	Price     float64 `json:"price"`
	Shares    int64   `json:"shares"`
	AmountWan float64 `json:"amount_wan"`
	Tag       string  `json:"tag"`
	Reason    string  `json:"reason"`
	PnLYuan   float64 `json:"pnl_yuan"`
	PosAfter  int64   `json:"pos_after"`
}

// ReplayPoint is one 1-minute bar for plotting in the Cockpit chart.
type ReplayPoint struct {
	Time   string  `json:"time"`
	Price  float64 `json:"price"`
	VWAP   float64 `json:"vwap"`
	AmtWan float64 `json:"amt_wan"`
}

// CockpitReplayResp is the result of backtesting a mounted strategy against an archived L2 day.
type CockpitReplayResp struct {
	OK               bool           `json:"ok"`
	Date             string         `json:"date"`
	Code             string         `json:"code"`
	Name             string         `json:"name"`
	StrategyLabel    string         `json:"strategy_label"`
	PreClose         float64        `json:"pre_close"`
	Open             float64        `json:"open"`
	High             float64        `json:"high"`
	Low              float64        `json:"low"`
	Close            float64        `json:"close"`
	VWAP             float64        `json:"vwap"`
	AmtYi            float64        `json:"amt_yi"`
	InitShares       int64          `json:"init_shares"`
	EndShares        int64          `json:"end_shares"`
	BuyCount         int            `json:"buy_count"`
	SellCount        int            `json:"sell_count"`
	BlockedCount     int            `json:"blocked_count"`
	StrategyPnLYuan  float64        `json:"strategy_pnl_yuan"`
	StrategyPnLPct   float64        `json:"strategy_pnl_pct"`
	HoldPnLYuan      float64        `json:"hold_pnl_yuan"`
	HoldPnLPct       float64        `json:"hold_pnl_pct"`
	ExcessPnLYuan    float64        `json:"excess_pnl_yuan"`
	FeeSlippageYuan  float64        `json:"fee_slippage_yuan"`
	Tracks           []PriceTrack   `json:"tracks"`
	Points           []ReplayPoint  `json:"points"`
	Trades           []ReplayTrade  `json:"trades"`
	Summary          string         `json:"summary"`
	ElapsedMs        int64          `json:"elapsed_ms"`
}

// StrategyCockpitEngine manages persistent multi-stock strategy cards, live evaluation, and L2 backtesting.
type StrategyCockpitEngine struct {
	mu           sync.Mutex
	client       *Client
	radar        *RadarEngine
	store        CockpitStore
	httpClient   *http.Client
	barMetaCache map[string]*prefillCacheItem
	lastEvalKey  map[string]int64 // cooldown per strategy+tag
}

type prefillCacheItem struct {
	fetchedAt time.Time
	high3D    float64
	avwap10D  float64
	avgAmp10D float64
	ma5       float64
	ma10      float64
	prevLow   float64
	prevAmtYi float64
	dev10Pct  float64
	dev30Pct  float64
	next100   float64
	next200   float64
	lastClose float64
	lastDate  string
}

func strategyLabel(st StrategyType) string {
	switch st {
	case StratVDipWave2:
		return "急跌博二波 V型1-2-3-4"
	case StratIntradayT0:
		return "高波日内做T机 (VWAP+L2)"
	case StratDualBook:
		return "全天候双账本 (50%T+50%重炮)"
	case StratSeedTrend:
		return "主线种子顺势跟进"
	case StratHighDefense:
		return "高位防守退出机"
	default:
		return string(st)
	}
}

func cockpitStorePath() string {
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".tdx_local_data")
	_ = os.MkdirAll(dir, 0755)
	return filepath.Join(dir, "strategy_cockpit.json")
}

func defaultCockpitStore() CockpitStore {
	now := time.Now().Format("2006-01-02 15:04:05")
	return CockpitStore{
		GlobalBuyPaused: false,
		Strategies: []MountedStrategy{
			{
				ID:            "strat_002268",
				Code:          "002268",
				Key:           "0002268",
				Name:          "电科网安",
				Strategy:      StratDualBook,
				StrategyLabel: strategyLabel(StratDualBook),
				ExecMode:      ExecSemiAuto,
				Status:        "ACTIVE",
				BudgetWan:     50,
				Note:          "未来20日铁底22，账本1吃高位震荡/慢牛，账本2锁死50%现金等急跌-20%重炮",
				Params: StrategyParams{
					IronFloor:       22.00,
					HardStop:        21.50,
					AVWAPLine:       23.43,
					DefenseLine:     26.86,
					Dev100Line:      37.54,
					Dev200Line:      34.56,
					DevGuardPct:     8.0,
					MaxDailyTranche: 1,
					WindowDays:      20,
					MinAmtYi:        15.0,
					Drop1Pct:        -5.0,
					Drop2Pct:        -16.0,
					TakeProfit1:     12.0,
					TakeProfit2:     20.0,
					Left1Pct:        10,
					Left2Pct:        20,
					Right3Pct:       30,
					Right4Pct:       40,
					BaseTargetPct:   35,
					TSlicePct:       15,
					TBuyOffsetPct:   -2.5,
					TSellOffsetPct:  3.5,
					FlattenAt1450:   true,
					LimitUpHold:     true,
					L2FilterEnabled: true,
					L2BlockSmashWan: 500,
					L2MinNetBigWan:  1000,
				},
				PosShares:   6300,
				AvailShares: 6300,
				AvgCost:     27.57,
				UpdatedAt:   now,
			},
			{
				ID:            "strat_000158",
				Code:          "000158",
				Key:           "0000158",
				Name:          "常山北明",
				Strategy:      StratVDipWave2,
				StrategyLabel: strategyLabel(StratVDipWave2),
				ExecMode:      ExecSemiAuto,
				Status:        "DEFENSIVE",
				BudgetWan:     30,
				Note:          "三连跌停后L2大单仍净卖-1.43亿，保持防守态，等L2还原大单转正再右侧介入",
				Params: StrategyParams{
					IronFloor:       18.20,
					HardStop:        17.60,
					AVWAPLine:       19.09,
					DefenseLine:     18.20,
					Dev100Line:      36.00,
					Dev200Line:      42.00,
					DevGuardPct:     8.0,
					MaxDailyTranche: 1,
					WindowDays:      15,
					MinAmtYi:        20.0,
					Drop1Pct:        -5.0,
					Drop2Pct:        -15.0,
					TakeProfit1:     10.0,
					TakeProfit2:     18.0,
					Left1Pct:        10,
					Left2Pct:        20,
					Right3Pct:       30,
					Right4Pct:       40,
					BaseTargetPct:   20,
					TSlicePct:       10,
					TBuyOffsetPct:   -2.5,
					TSellOffsetPct:  3.0,
					FlattenAt1450:   true,
					LimitUpHold:     true,
					L2FilterEnabled: true,
					L2BlockSmashWan: 500,
					L2MinNetBigWan:  1500,
				},
				UpdatedAt: now,
			},
			{
				ID:            "strat_603667",
				Code:          "603667",
				Key:           "1603667",
				Name:          "五洲新春",
				Strategy:      StratHighDefense,
				StrategyLabel: strategyLabel(StratHighDefense),
				ExecMode:      ExecSignalOnly,
				Status:        "DEFENSIVE",
				BudgetWan:     20,
				Note:          "机器人板块吸金3.09%刚转退潮，禁买，逢反抽均价线分批兑现",
				Params: StrategyParams{
					IronFloor:       56.00,
					HardStop:        59.50,
					AVWAPLine:       61.80,
					DefenseLine:     62.14,
					Dev100Line:      88.00,
					Dev200Line:      105.00,
					DevGuardPct:     8.0,
					MaxDailyTranche: 1,
					WindowDays:      10,
					MinAmtYi:        15.0,
					TSellOffsetPct:  2.5,
					FlattenAt1450:   false,
					LimitUpHold:     true,
					L2FilterEnabled: true,
					L2BlockSmashWan: 500,
				},
				UpdatedAt: now,
			},
		},
		Logs: []ExecutionLog{
			{
				Time: now,
				Code: "002268",
				Name: "电科网安",
				Kind: "INFO",
				Msg:  "策略驾驶舱初始化完成：已加载 3 张预置战术卡（半自动/信号模式，零自动发单风险）",
			},
		},
	}
}

func NewStrategyCockpitEngine(c *Client, radar *RadarEngine) *StrategyCockpitEngine {
	eng := &StrategyCockpitEngine{
		client:       c,
		radar:        radar,
		httpClient:   &http.Client{Timeout: 8 * time.Second},
		barMetaCache: make(map[string]*prefillCacheItem),
		lastEvalKey:  make(map[string]int64),
	}
	eng.loadStore()
	return eng
}

func (e *StrategyCockpitEngine) loadStore() {
	raw, err := os.ReadFile(cockpitStorePath())
	if err == nil && len(raw) > 2 {
		var st CockpitStore
		if err := json.Unmarshal(raw, &st); err == nil && len(st.Strategies) > 0 {
			for i := range st.Strategies {
				st.Strategies[i].StrategyLabel = strategyLabel(st.Strategies[i].Strategy)
			}
			e.store = st
			return
		}
	}
	e.store = defaultCockpitStore()
	_ = e.saveStoreLocked()
}

func (e *StrategyCockpitEngine) saveStoreLocked() error {
	if len(e.store.Logs) > 200 {
		e.store.Logs = e.store.Logs[:200]
	}
	if len(e.store.Pending) > 60 {
		e.store.Pending = e.store.Pending[:60]
	}
	b, err := json.MarshalIndent(e.store, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(cockpitStorePath(), b, 0644)
}

func (e *StrategyCockpitEngine) appendLogLocked(l ExecutionLog) {
	if l.Time == "" {
		l.Time = time.Now().Format("15:04:05")
	}
	e.store.Logs = append([]ExecutionLog{l}, e.store.Logs...)
	if len(e.store.Logs) > 200 {
		e.store.Logs = e.store.Logs[:200]
	}
}

func codeToTdxKey(code string) string {
	code = strings.TrimSpace(code)
	if len(code) == 7 {
		return code
	}
	if len(code) != 6 {
		return code
	}
	if strings.HasPrefix(code, "6") || strings.HasPrefix(code, "5") {
		return "1" + code
	}
	if strings.HasPrefix(code, "8") || strings.HasPrefix(code, "4") || strings.HasPrefix(code, "92") {
		return "2" + code
	}
	return "0" + code
}

func codeToTencentSym(code string) string {
	k := codeToTdxKey(code)
	return tdxKeyToTencentSym(k)
}

// buildPriceTracks computes clean horizontal lines for both Web Canvas & Qt K-line overlay.
func buildPriceTracks(s MountedStrategy, livePrice, liveVWAP, ref3DHigh float64) []PriceTrack {
	p := s.Params
	var tracks []PriceTrack
	add := func(label string, px float64, kind, color, note string) {
		if px <= 0 {
			return
		}
		tracks = append(tracks, PriceTrack{
			Label: label,
			Price: round2(px),
			Kind:  kind,
			Color: color,
			Note:  note,
		})
	}

	if p.Dev200Line > 0 {
		add("明200异动红线", p.Dev200Line, "dev", "#ef4444", fmt.Sprintf("距红线<%0.f%%自动降仓", p.DevGuardPct))
	}
	if p.Dev100Line > 0 && (p.Dev200Line <= 0 || math.Abs(p.Dev100Line-p.Dev200Line) > 0.2) {
		add("明100异动线", p.Dev100Line, "dev", "#f97316", "10日严重异动阈值")
	}

	vwapRef := liveVWAP
	if vwapRef <= 0 {
		vwapRef = livePrice
	}
	if vwapRef > 0 {
		add("实时VWAP均价", vwapRef, "vwap", "#facc15", "日内多空成本中枢")
	}

	switch s.Strategy {
	case StratIntradayT0, StratDualBook:
		if vwapRef > 0 {
			if p.TSellOffsetPct > 0 {
				add(fmt.Sprintf("反T卖区(+%.1f%%)", p.TSellOffsetPct), vwapRef*(1+p.TSellOffsetPct/100), "sell", "#ff6b6b", fmt.Sprintf("先卖%.0f%%底仓", p.TSlicePct))
			}
			if p.TBuyOffsetPct < 0 {
				add(fmt.Sprintf("正T买区(%.1f%%)", p.TBuyOffsetPct), vwapRef*(1+p.TBuyOffsetPct/100), "buy", "#22c55e", fmt.Sprintf("先买%.0f%%+L2无核砸", p.TSlicePct))
			}
		}
	case StratHighDefense:
		if vwapRef > 0 && p.TSellOffsetPct > 0 {
			add(fmt.Sprintf("反抽减仓(+%.1f%%)", p.TSellOffsetPct), vwapRef*(1+p.TSellOffsetPct/100), "sell", "#ff6b6b", "逢反弹分批兑现")
		}
	}

	if p.DefenseLine > 0 {
		add("防守警报线", p.DefenseLine, "defense", "#f59e0b", "跌破转防守态暂停买入")
	}
	if p.AVWAPLine > 0 {
		lbl := "10日AVWAP冰线"
		if s.Strategy == StratDualBook {
			lbl = "10日AVWAP(账本2第1炮)"
		} else if s.Strategy == StratVDipWave2 {
			lbl = "AVWAP核心支撑(第2枪)"
		}
		add(lbl, p.AVWAPLine, "buy", "#38bdf8", "区间热点资金成本中枢")
	}

	if (s.Strategy == StratVDipWave2 || s.Strategy == StratDualBook) && ref3DHigh > 0 {
		if p.Drop1Pct < 0 {
			p1 := ref3DHigh * (1 + p.Drop1Pct/100)
			if s.Strategy == StratVDipWave2 {
				add(fmt.Sprintf("左1试错(%.0f%%)", p.Left1Pct), p1, "buy", "#4ade80", fmt.Sprintf("3日高点%.2f回撤%.0f%%", ref3DHigh, p.Drop1Pct))
			}
		}
		if p.Drop2Pct < 0 {
			p2 := ref3DHigh * (1 + p.Drop2Pct/100)
			add(fmt.Sprintf("急跌主炮(%.0f%%)", p.Drop2Pct), p2, "buy", "#10b981", fmt.Sprintf("3日急跌%.0f%%触发区", p.Drop2Pct))
		}
	}

	if p.IronFloor > 0 {
		add("铁底狙击线", p.IronFloor, "floor", "#06b6d4", "主炮重仓/弹簧确认带")
	}
	if p.HardStop > 0 {
		add("证伪硬熔断", p.HardStop, "stop", "#dc2626", "有效跌破强制砍仓止损")
	}

	sort.Slice(tracks, func(i, j int) bool { return tracks[i].Price > tracks[j].Price })
	return tracks
}

type dailyBarSimple struct {
	Date  string
	Open  float64
	Close float64
	High  float64
	Low   float64
	AmtYi float64
	Pct   float64
}

func (e *StrategyCockpitEngine) fetchBaiduDailyBars(code string, isIndex bool, count int) ([]dailyBarSimple, error) {
	grp := "quotation_kline_ab"
	if isIndex {
		grp = "quotation_index_kline"
	}
	u := fmt.Sprintf("https://finance.pae.baidu.com/vapi/v1/getquotation?srcid=5353&all=1&pointType=string&group=%s&query=%s&code=%s&market_type=ab&new_flg=1&ktype=day&count=%d", grp, code, code, count)
	req, _ := http.NewRequest("GET", u, nil)
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Result struct {
			NewMarketData struct {
				MarketData string `json:"marketData"`
			} `json:"newMarketData"`
		} `json:"Result"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	md := parsed.Result.NewMarketData.MarketData
	if md == "" {
		return nil, fmt.Errorf("empty marketData for %s", code)
	}
	var out []dailyBarSimple
	for _, row := range strings.Split(md, ";") {
		if row == "" {
			continue
		}
		p := strings.Split(row, ",")
		if len(p) < 10 {
			continue
		}
		o, _ := strconv.ParseFloat(p[2], 64)
		c, _ := strconv.ParseFloat(p[3], 64)
		h, _ := strconv.ParseFloat(p[5], 64)
		l, _ := strconv.ParseFloat(p[6], 64)
		amt, _ := strconv.ParseFloat(p[7], 64)
		pct, _ := strconv.ParseFloat(p[9], 64)
		if c <= 0 {
			continue
		}
		out = append(out, dailyBarSimple{
			Date: p[1], Open: o, Close: c, High: h, Low: l, AmtYi: amt / 1e8, Pct: pct,
		})
	}
	return out, nil
}

func (e *StrategyCockpitEngine) getPrefillMeta(code string) *prefillCacheItem {
	e.mu.Lock()
	if item, ok := e.barMetaCache[code]; ok && time.Since(item.fetchedAt) < 10*time.Minute {
		e.mu.Unlock()
		return item
	}
	e.mu.Unlock()

	bars, err := e.fetchBaiduDailyBars(code, false, 40)
	if err != nil || len(bars) < 5 {
		return nil
	}
	n := len(bars)
	last := bars[n-1]

	// 3-day high (including latest)
	h3 := last.High
	for i := n - 3; i < n; i++ {
		if i >= 0 && bars[i].High > h3 {
			h3 = bars[i].High
		}
	}

	// 5d MA, 10d MA, 10d AVWAP, 10d Avg Amplitude
	sum5, sum10, ampSum, amtSum, pvSum := 0.0, 0.0, 0.0, 0.0, 0.0
	cnt5, cnt10, ampCnt := 0, 0, 0
	for i := n - 10; i < n; i++ {
		if i < 0 {
			continue
		}
		b := bars[i]
		sum10 += b.Close
		cnt10++
		if i >= n-5 {
			sum5 += b.Close
			cnt5++
		}
		if i > 0 && bars[i-1].Close > 0 {
			ampSum += (b.High - b.Low) / bars[i-1].Close * 100
			ampCnt++
		}
		avgP := (b.Open + b.High + b.Low + b.Close) / 4.0
		pvSum += b.AmtYi * avgP
		amtSum += b.AmtYi
	}

	item := &prefillCacheItem{
		fetchedAt: time.Now(),
		high3D:    round2(h3),
		avwap10D:  round2(last.Close),
		avgAmp10D: 6.0,
		ma5:       round2(sum5 / math.Max(1, float64(cnt5))),
		ma10:      round2(sum10 / math.Max(1, float64(cnt10))),
		prevLow:   round2(last.Low),
		prevAmtYi: round2(last.AmtYi),
		lastClose: round2(last.Close),
		lastDate:  last.Date,
	}
	if amtSum > 0 {
		item.avwap10D = round2(pvSum / amtSum)
	}
	if ampCnt > 0 {
		item.avgAmp10D = round2(ampSum / float64(ampCnt))
	}

	// Calculate exact 10d / 30d deviation & next-day 明100 / 明200 against board index
	idxCode := "399107"
	if strings.HasPrefix(code, "6") {
		idxCode = "000002"
	} else if strings.HasPrefix(code, "30") {
		idxCode = "399102"
	}
	if idxBars, err := e.fetchBaiduDailyBars(idxCode, true, 40); err == nil && len(idxBars) >= 15 {
		imap := make(map[string]float64, len(idxBars))
		for _, ib := range idxBars {
			imap[ib.Date] = ib.Close
		}
		var aligned []struct {
			dt string
			sc float64
			ic float64
		}
		for _, sb := range bars {
			if ic, ok := imap[sb.Date]; ok && ic > 0 {
				aligned = append(aligned, struct {
					dt string
					sc float64
					ic float64
				}{sb.Date, sb.Close, ic})
			}
		}
		m := len(aligned)
		if m >= 12 {
			curS, curI := aligned[m-1].sc, aligned[m-1].ic
			best10, best30 := -999.0, -999.0
			min100, min200 := 1e9, 1e9
			for k := 1; k <= 10 && m-1-k >= 0; k++ {
				b := aligned[m-1-k]
				dev := (curS/b.sc - 1) - (curI/b.ic - 1)
				if dev > best10 {
					best10 = dev
				}
			}
			for k := 1; k <= 30 && m-1-k >= 0; k++ {
				b := aligned[m-1-k]
				dev := (curS/b.sc - 1) - (curI/b.ic - 1)
				if dev > best30 {
					best30 = dev
				}
			}
			for k := 1; k <= 10 && m-k >= 0; k++ {
				b := aligned[m-k]
				idxRet := curI/b.ic - 1
				trig := b.sc * (2.0 + idxRet)
				if trig < min100 {
					min100 = trig
				}
			}
			for k := 1; k <= 30 && m-k >= 0; k++ {
				b := aligned[m-k]
				idxRet := curI/b.ic - 1
				trig := b.sc * (3.0 + idxRet)
				if trig < min200 {
					min200 = trig
				}
			}
			if best10 > -900 {
				item.dev10Pct = round2(best10 * 100)
			}
			if best30 > -900 {
				item.dev30Pct = round2(best30 * 100)
			}
			if min100 < 1e8 {
				item.next100 = round2(min100)
			}
			if min200 < 1e8 {
				item.next200 = round2(min200)
			}
		}
	}

	e.mu.Lock()
	e.barMetaCache[code] = item
	e.mu.Unlock()
	return item
}

func (e *StrategyCockpitEngine) BuildPrefill(codeOrName string, strat StrategyType) (*PrefillResp, error) {
	if strat == "" {
		strat = StratDualBook
	}
	code := strings.TrimSpace(codeOrName)
	name := ""
	key := ""

	// Resolve via client symbols if available
	if e.client != nil {
		keyToName, nameToKey := e.client.LoadSymbols()
		if k, ok := nameToKey[code]; ok && len(k) == 7 {
			key = k
			code = k[1:]
			name = codeOrName
		} else {
			key = codeToTdxKey(code)
			if len(key) == 7 {
				code = key[1:]
				if nm, ok := keyToName[key]; ok {
					name = nm
				}
			}
		}
	}
	if len(code) != 6 || !isAllDigits(code) {
		return nil, fmt.Errorf("无法识别股票代码或名称: %s", codeOrName)
	}
	if key == "" {
		key = codeToTdxKey(code)
	}

	meta := e.getPrefillMeta(code)
	if meta == nil {
		return nil, fmt.Errorf("获取 %s 日线数据失败", code)
	}

	// Fetch live name from Tencent if missing
	if name == "" {
		if qm := e.fetchQuickQuotes([]string{code}); qm[code].Name != "" {
			name = qm[code].Name
		} else {
			name = code
		}
	}

	// Calibrate smart defaults based on 10d amplitude & AVWAP
	tBuy := -math.Max(1.8, math.Min(3.5, round2(meta.avgAmp10D*0.32)))
	tSell := math.Max(2.2, math.Min(4.8, round2(meta.avgAmp10D*0.42)))
	ironFloor := round2(meta.lastClose * 0.80)
	if meta.avwap10D > 0 && meta.avwap10D < meta.lastClose*0.95 && meta.avwap10D > meta.lastClose*0.75 {
		ironFloor = round2(meta.avwap10D * 0.94)
	}
	hardStop := round2(ironFloor * 0.975)

	params := StrategyParams{
		IronFloor:       ironFloor,
		HardStop:        hardStop,
		AVWAPLine:       meta.avwap10D,
		DefenseLine:     meta.prevLow,
		Dev100Line:      meta.next100,
		Dev200Line:      meta.next200,
		DevGuardPct:     8.0,
		MaxDailyTranche: 1,
		WindowDays:      20,
		MinAmtYi:        math.Max(5.0, round2(meta.prevAmtYi*0.35)),
		Drop1Pct:        -5.0,
		Drop2Pct:        -16.0,
		TakeProfit1:     12.0,
		TakeProfit2:     20.0,
		Left1Pct:        10,
		Left2Pct:        20,
		Right3Pct:       30,
		Right4Pct:       40,
		BaseTargetPct:   35,
		TSlicePct:       15,
		TBuyOffsetPct:   round2(tBuy),
		TSellOffsetPct:  round2(tSell),
		FlattenAt1450:   true,
		LimitUpHold:     true,
		L2FilterEnabled: true,
		L2BlockSmashWan: 500,
		L2MinNetBigWan:  1000,
	}
	if strat == StratIntradayT0 {
		params.BaseTargetPct = 40
		params.TSlicePct = 20
	} else if strat == StratHighDefense {
		params.BaseTargetPct = 0
		params.TSellOffsetPct = round2(math.Max(2.0, meta.avgAmp10D*0.30))
	} else if strat == StratSeedTrend {
		params.DefenseLine = meta.ma5
		params.HardStop = meta.ma10
	}

	dummy := MountedStrategy{Code: code, Key: key, Name: name, Strategy: strat, Params: params}
	tracks := buildPriceTracks(dummy, meta.lastClose, meta.lastClose, meta.high3D)

	return &PrefillResp{
		OK:        true,
		Code:      code,
		Key:       key,
		Name:      name,
		Strategy:  strat,
		LastClose: meta.lastClose,
		LastDate:  meta.lastDate,
		High3D:    meta.high3D,
		AvgAmp10D: meta.avgAmp10D,
		AVWAP10D:  meta.avwap10D,
		MA5:       meta.ma5,
		MA10:      meta.ma10,
		PrevLow:   meta.prevLow,
		PrevAmtYi: meta.prevAmtYi,
		Dev10Pct:  meta.dev10Pct,
		Dev30Pct:  meta.dev30Pct,
		Next100:   meta.next100,
		Next200:   meta.next200,
		Params:    params,
		Tracks:    tracks,
	}, nil
}

type quickQuote struct {
	Code     string
	Name     string
	Price    float64
	PreClose float64
	Open     float64
	High     float64
	Low      float64
	Pct      float64
	VWAP     float64
	AmtYi    float64
	TurnPct  float64
}

func (e *StrategyCockpitEngine) fetchQuickQuotes(codes []string) map[string]quickQuote {
	out := make(map[string]quickQuote)
	if len(codes) == 0 {
		return out
	}
	var syms []string
	seen := make(map[string]bool)
	for _, c := range codes {
		sym := c
		if !strings.HasPrefix(sym, "sh") && !strings.HasPrefix(sym, "sz") && !strings.HasPrefix(sym, "bj") {
			sym = codeToTencentSym(c)
		}
		if sym != "" && !seen[sym] {
			seen[sym] = true
			syms = append(syms, sym)
		}
	}
	u := "http://qt.gtimg.cn/q=" + strings.Join(syms, ",")
	resp, err := e.httpClient.Get(u)
	if err != nil {
		return out
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return out
	}
	text, err := decodeGB18030(raw)
	if err != nil {
		text = string(raw)
	}
	for _, line := range strings.Split(text, "\n") {
		if !strings.Contains(line, "~") {
			continue
		}
		idx := strings.IndexByte(line, '"')
		end := strings.LastIndexByte(line, '"')
		if idx < 0 || end <= idx {
			continue
		}
		f := strings.Split(line[idx+1:end], "~")
		if len(f) < 40 {
			continue
		}
		code := f[2]
		px, _ := strconv.ParseFloat(f[3], 64)
		pc, _ := strconv.ParseFloat(f[4], 64)
		op, _ := strconv.ParseFloat(f[5], 64)
		hi, _ := strconv.ParseFloat(f[33], 64)
		lo, _ := strconv.ParseFloat(f[34], 64)
		pct, _ := strconv.ParseFloat(f[32], 64)
		volHands, _ := strconv.ParseFloat(f[36], 64)
		amtWan, _ := strconv.ParseFloat(f[37], 64)
		turn, _ := strconv.ParseFloat(f[38], 64)
		vwap := px
		if volHands > 0 && amtWan > 0 && !strings.HasPrefix(code, "000001") && !strings.HasPrefix(code, "399") {
			v := (amtWan * 10000) / (volHands * 100)
			if v > px*0.5 && v < px*1.5 {
				vwap = round2(v)
			}
		}
		out[code] = quickQuote{
			Code: code, Name: f[1], Price: px, PreClose: pc, Open: op,
			High: hi, Low: lo, Pct: pct, VWAP: vwap, AmtYi: round2(amtWan / 10000.0), TurnPct: turn,
		}
	}
	return out
}

// LiveState computes real-time HUD, per-stock price tracks, L2 filter status, and evaluates semi-auto triggers.
func (e *StrategyCockpitEngine) LiveState() CockpitStateResp {
	e.mu.Lock()
	strats := make([]MountedStrategy, len(e.store.Strategies))
	copy(strats, e.store.Strategies)
	globalPaused := e.store.GlobalBuyPaused
	e.mu.Unlock()

	var qCodes []string
	qCodes = append(qCodes, "sh000001", "sz399001", "sz399006")
	for _, s := range strats {
		qCodes = append(qCodes, s.Code)
	}
	quotes := e.fetchQuickQuotes(qCodes)

	// Peek live radar focus L2 metrics if connected (non-blocking fast snapshot)
	var liveFocus *FocusL2Metrics
	if e.radar != nil {
		e.radar.mu.Lock()
		// Read latest cached focus metrics if radar polled recently, without blocking cockpit
		if e.radar.lastLiveSnap != nil && time.Since(e.radar.lastLiveAt) < 15*time.Second {
			fcopy := e.radar.lastLiveSnap.Focus
			liveFocus = &fcopy
		}
		e.radar.mu.Unlock()
	}

	shQ := quotes["000001"]
	szQ := quotes["399001"]
	cybQ := quotes["399006"]

	nowStr := time.Now().Format("15:04:05")
	isTradingClock := nowStr >= "09:30:00" && nowStr <= "15:00:00" && !(nowStr > "11:30:00" && nowStr < "13:00:00")

	var views []StrategyLiveView
	totalBudgetWan := 0.0
	totalPosWan := 0.0
	todayTPnL := 0.0

	for _, s := range strats {
		q := quotes[s.Code]
		meta := e.getPrefillMeta(s.Code)

		px := q.Price
		if px <= 0 && meta != nil {
			px = meta.lastClose
		}
		pc := q.PreClose
		if pc <= 0 {
			pc = px
		}
		vwap := q.VWAP
		if vwap <= 0 {
			vwap = px
		}
		upLim, dnLim := calcLimitPrices(s.Code, pc)

		ref3DHigh := q.High
		if meta != nil && meta.high3D > ref3DHigh {
			ref3DHigh = meta.high3D
		}
		drop3D := 0.0
		if ref3DHigh > 0 && px > 0 {
			drop3D = round2((px/ref3DHigh - 1) * 100)
		}

		vwapDiff := 0.0
		if vwap > 0 && px > 0 {
			vwapDiff = round2((px/vwap - 1) * 100)
		}

		posValWan := round2(float64(s.PosShares) * px / 10000.0)
		posPct := 0.0
		if s.BudgetWan > 0 {
			posPct = round2(posValWan / s.BudgetWan * 100)
		}
		unrPct, unrYuan := 0.0, 0.0
		if s.PosShares > 0 && s.AvgCost > 0 && px > 0 {
			unrPct = round2((px/s.AvgCost - 1) * 100)
			unrYuan = round2((px - s.AvgCost) * float64(s.PosShares))
		}

		distDev200 := 99.0
		if s.Params.Dev200Line > 0 && px > 0 {
			distDev200 = round2((s.Params.Dev200Line/px - 1) * 100)
		}
		distFloor := 0.0
		if s.Params.IronFloor > 0 && px > 0 {
			distFloor = round2((px/s.Params.IronFloor - 1) * 100)
		}

		// L2 real-time filter HUD
		l2Connected := false
		l2Ratio := 0.0
		l2Net60 := 0.0
		l2SmashCnt := 0
		l2Pass := true
		l2Msg := "✅ 盘口正常（通达信未切至本股时按日内量价护航）"
		if liveFocus != nil && (liveFocus.Code == s.Code || liveFocus.Stock == s.Name) {
			l2Connected = true
			l2Ratio = round2(liveFocus.SellToBuyRatio60s)
			l2Net60 = round2(liveFocus.Net60sBigWan)
			if liveFocus.Sell60sBigWan >= s.Params.L2BlockSmashWan && liveFocus.Net60sBigWan <= -s.Params.L2BlockSmashWan*0.6 {
				l2SmashCnt = int(math.Max(1, math.Round(liveFocus.Sell60sBigWan/math.Max(100, s.Params.L2BlockSmashWan))))
			}
			if s.Params.L2FilterEnabled && l2SmashCnt > 0 {
				l2Pass = false
				l2Msg = fmt.Sprintf("🚫 L2拦截：近60s大单净砸 %.0f万 (卖/买均笔 %.2fx)，暂缓开火", l2Net60, l2Ratio)
			} else {
				l2Msg = fmt.Sprintf("✅ L2直连放行：60s大单净流 %+.0f万 | 卖/买均笔 %.2fx | 快撤 %.1f%%", l2Net60, l2Ratio, liveFocus.FastCancel60sPct)
			}
		} else if px <= dnLim+0.01 && dnLim > 0 {
			l2Pass = false
			l2Msg = "🚫 跌停封板保护：严禁在跌停封死状态排队接飞刀"
		}

		tracks := buildPriceTracks(s, px, vwap, ref3DHigh)
		hint := e.computeNextTriggerHint(s, px, vwap, drop3D, distDev200, l2Pass, globalPaused)

		// Live signal generation during trading hours (or explicit check)
		if isTradingClock && s.Status == "ACTIVE" && !globalPaused {
			e.evaluateLiveTrigger(s, px, vwap, drop3D, distDev200, upLim, dnLim, l2Pass, l2Msg)
		}

		totalBudgetWan += s.BudgetWan
		totalPosWan += posValWan
		todayTPnL += s.TodayTPnLYuan

		views = append(views, StrategyLiveView{
			MountedStrategy:  s,
			Price:            round2(px),
			PreClose:         round2(pc),
			Open:             round2(q.Open),
			High:             round2(q.High),
			Low:              round2(q.Low),
			Pct:              round2(q.Pct),
			VWAP:             round2(vwap),
			VWAPDiffPct:      vwapDiff,
			AmtYi:            q.AmtYi,
			TurnPct:          q.TurnPct,
			LimitUp:          upLim,
			LimitDown:        dnLim,
			PosValueWan:      posValWan,
			PosPct:           posPct,
			UnrealizedPnLPct: unrPct,
			UnrealizedYuan:   unrYuan,
			DistToDev200Pct:  distDev200,
			DistToFloorPct:   distFloor,
			Drop3DPct:        drop3D,
			Ref3DHigh:        round2(ref3DHigh),
			NextTriggerHint:  hint,
			L2LiveConnected:  l2Connected,
			L2SellBuyRatio:   l2Ratio,
			L2NetBig60sWan:   l2Net60,
			L2Smash60sCount:  l2SmashCnt,
			L2FilterPass:     l2Pass,
			L2FilterMsg:      l2Msg,
			Tracks:           tracks,
		})
	}

	e.mu.Lock()
	pending := make([]PendingAction, len(e.store.Pending))
	copy(pending, e.store.Pending)
	logs := make([]ExecutionLog, len(e.store.Logs))
	copy(logs, e.store.Logs)
	e.mu.Unlock()

	totPosPct := 0.0
	if totalBudgetWan > 0 {
		totPosPct = round2(totalPosWan / totalBudgetWan * 100)
	}

	return CockpitStateResp{
		OK: true,
		Market: CockpitMarketHUD{
			ClockTime:       nowStr,
			TwoMarketAmtYi:  round2(shQ.AmtYi + szQ.AmtYi),
			SHAmtYi:         shQ.AmtYi,
			SZAmtYi:         szQ.AmtYi,
			SHPct:           shQ.Pct,
			SZPct:           szQ.Pct,
			CYBPct:          cybQ.Pct,
			TotalBudgetWan:  round2(totalBudgetWan),
			TotalPosWan:     round2(totalPosWan),
			TotalPosPct:     totPosPct,
			TodayTPnLYuan:   round2(todayTPnL),
			GlobalBuyPaused: globalPaused,
			ArchivedDates:   listArchivedDates(),
		},
		Strategies: views,
		Pending:    pending,
		Logs:       logs,
	}
}

func (e *StrategyCockpitEngine) computeNextTriggerHint(s MountedStrategy, px, vwap, drop3D, distDev200 float64, l2Pass, globalPaused bool) string {
	if globalPaused {
		return "⏸ 全局买入已暂停，仅保留风控/卖出监控"
	}
	if s.Status == "PAUSED" {
		return "⏸ 策略已手动暂停"
	}
	if s.Status == "KILLED" {
		return "🛑 已触发硬熔断停机，等待人工复盘重启"
	}
	p := s.Params
	if p.HardStop > 0 && px > 0 && px <= p.HardStop {
		return fmt.Sprintf("🚨 触发证伪硬熔断线 %.2f！建议立即清仓", p.HardStop)
	}
	if p.Dev200Line > 0 && distDev200 <= p.DevGuardPct {
		return fmt.Sprintf("⚠️ 距明200(%.2f)仅剩 +%.1f%%，触发异动降仓保护", p.Dev200Line, distDev200)
	}
	if s.Status == "DEFENSIVE" || s.Strategy == StratHighDefense {
		sellPx := round2(vwap * (1 + math.Max(2.0, p.TSellOffsetPct)/100))
		return fmt.Sprintf("🟡 防守态禁买 | 反抽 %.2f 附近逢高减仓，破 %.2f 止损", sellPx, p.DefenseLine)
	}
	if !l2Pass {
		return "🚫 L2 核砸过滤器拦截中，等待大单抛压出清"
	}
	switch s.Strategy {
	case StratDualBook:
		buyT := round2(vwap * (1 + p.TBuyOffsetPct/100))
		sellT := round2(vwap * (1 + p.TSellOffsetPct/100))
		return fmt.Sprintf("账本1做T: 买%.2f / 卖%.2f | 账本2重炮等 %.2f~%.2f (当前3日回撤%.1f%%)", buyT, sellT, p.IronFloor, p.AVWAPLine, drop3D)
	case StratIntradayT0:
		buyT := round2(vwap * (1 + p.TBuyOffsetPct/100))
		sellT := round2(vwap * (1 + p.TSellOffsetPct/100))
		return fmt.Sprintf("日内VWAP做T: 低吸 <=%.2f | 高抛 >=%.2f | 14:50强平T仓", buyT, sellT)
	case StratVDipWave2:
		return fmt.Sprintf("V型1-2-3-4: 3日回撤%.1f%% | 左侧等%.2f / %.2f | 右侧等放量站稳VWAP+L2转正", drop3D, p.AVWAPLine, p.IronFloor)
	case StratSeedTrend:
		return fmt.Sprintf("主线顺势: 守住 %.2f 持有，回踩VWAP(%.2f)缩量承接加仓", p.DefenseLine, vwap)
	default:
		return "监控运行中"
	}
}

func (e *StrategyCockpitEngine) evaluateLiveTrigger(s MountedStrategy, px, vwap, drop3D, distDev200, upLim, dnLim float64, l2Pass bool, l2Msg string) {
	if px <= 0 || vwap <= 0 {
		return
	}
	nowUnix := time.Now().Unix()
	p := s.Params

	enqueue := func(side, tag, reason string, shares int64) {
		if shares < 100 {
			return
		}
		shares = (shares / 100) * 100
		key := s.ID + ":" + tag
		e.mu.Lock()
		if last, ok := e.lastEvalKey[key]; ok && nowUnix-last < 180 {
			e.mu.Unlock()
			return
		}
		e.lastEvalKey[key] = nowUnix
		act := PendingAction{
			ID:            fmt.Sprintf("act_%d_%s", nowUnix, s.Code),
			StrategyID:    s.ID,
			Code:          s.Code,
			Name:          s.Name,
			StrategyLabel: s.StrategyLabel,
			Side:          side,
			Price:         round2(px),
			Shares:        shares,
			AmountWan:     round2(float64(shares) * px / 10000.0),
			Tag:           tag,
			Reason:        reason,
			L2Check:       l2Msg,
			CreatedAt:     time.Now().Format("15:04:05"),
			Status:        "PENDING",
		}
		e.store.Pending = append([]PendingAction{act}, e.store.Pending...)
		e.appendLogLocked(ExecutionLog{
			Code: s.Code, Name: s.Name, Kind: side, Price: round2(px), Shares: shares,
			Msg: fmt.Sprintf("[%s] 触发待确认信号: %s", tag, reason),
		})
		_ = e.saveStoreLocked()
		e.mu.Unlock()
	}

	// 1. Hard stop kill-switch
	if p.HardStop > 0 && px <= p.HardStop && s.AvailShares >= 100 {
		enqueue("SELL", "硬熔断清仓", fmt.Sprintf("现价 %.2f 跌破证伪硬止损 %.2f", px, p.HardStop), s.AvailShares)
		return
	}
	// 2. Severe deviation guard
	if p.Dev200Line > 0 && distDev200 <= p.DevGuardPct && s.AvailShares >= 200 {
		enqueue("SELL", "异动红线降仓", fmt.Sprintf("距明200(%.2f)不足 %.1f%%，主动降仓锁利", p.Dev200Line, p.DevGuardPct), s.AvailShares/2)
		return
	}
	// 3. Intraday T+0 triggers
	if s.Strategy == StratIntradayT0 || s.Strategy == StratDualBook {
		vwapDiff := (px/vwap - 1) * 100
		sliceShares := int64((s.BudgetWan * (p.TSlicePct / 100.0) * 10000.0) / px)
		if vwapDiff <= p.TBuyOffsetPct && l2Pass && s.TodayTNetShares <= 0 && px > dnLim+0.01 {
			enqueue("BUY", "正T低吸", fmt.Sprintf("偏离VWAP %.2f%% <= %.1f%% 且L2通过", vwapDiff, p.TBuyOffsetPct), sliceShares)
		} else if vwapDiff >= p.TSellOffsetPct && s.AvailShares >= 100 && (!p.LimitUpHold || px < upLim-0.01) && s.TodayTNetShares >= 0 {
			sh := sliceShares
			if sh > s.AvailShares {
				sh = s.AvailShares
			}
			enqueue("SELL", "反T高抛", fmt.Sprintf("偏离VWAP +%.2f%% >= +%.1f%% 锁利", vwapDiff, p.TSellOffsetPct), sh)
		}
	}
	// 4. Crash sniper
	if (s.Strategy == StratVDipWave2 || s.Strategy == StratDualBook) && drop3D <= p.Drop2Pct && l2Pass && s.TodayTranches < p.MaxDailyTranche && px > dnLim+0.01 {
		sh := int64((s.BudgetWan * (p.Left2Pct / 100.0) * 10000.0) / px)
		enqueue("BUY", "急跌主炮", fmt.Sprintf("3日急跌 %.1f%% 触及重炮区且L2承接通过", drop3D), sh)
	}
}

// ReplayStrategyBacktest runs the mounted strategy rules tick-by-tick over an archived L2 day (.csv.gz + _trades + _ticks).
func (e *StrategyCockpitEngine) ReplayStrategyBacktest(codeOrName, dateStr string, overrideStrat StrategyType) (*CockpitReplayResp, error) {
	t0 := time.Now()
	e.mu.Lock()
	var target *MountedStrategy
	for i := range e.store.Strategies {
		s := e.store.Strategies[i]
		if s.Code == codeOrName || s.Name == codeOrName || s.ID == codeOrName {
			cp := s
			target = &cp
			break
		}
	}
	e.mu.Unlock()

	if target == nil {
		pf, err := e.BuildPrefill(codeOrName, overrideStrat)
		if err != nil {
			return nil, err
		}
		target = &MountedStrategy{
			ID: "tmp_" + pf.Code, Code: pf.Code, Key: pf.Key, Name: pf.Name,
			Strategy: pf.Strategy, StrategyLabel: strategyLabel(pf.Strategy),
			BudgetWan: 50, Params: pf.Params,
		}
	}
	if overrideStrat != "" {
		target.Strategy = overrideStrat
		target.StrategyLabel = strategyLabel(overrideStrat)
	}

	// Locate archived trades file in l2CacheDir
	cacheDir := l2CacheDir()
	if dateStr == "" {
		dts := listArchivedDates()
		if len(dts) == 0 {
			return nil, fmt.Errorf("未在云盘缓存中找到历史 L2 归档")
		}
		dateStr = dts[0]
	}
	tradesPath := filepath.Join(cacheDir, fmt.Sprintf("%s_%s_trades.csv.gz", dateStr, target.Name))
	if _, err := os.Stat(tradesPath); err != nil {
		return nil, fmt.Errorf("未找到 %s 的 %s 分笔归档 (%s)", target.Name, dateStr, filepath.Base(tradesPath))
	}

	// Read 3s trade prints
	type tradeRow struct {
		timeStr  string
		sec      int
		px       float64
		volHands int64
		bs       string
		phase    string
		preClose float64
	}
	f, err := os.Open(tradesPath)
	if err != nil {
		return nil, err
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	rd := csv.NewReader(gz)
	_, _ = rd.Read() // header
	var rows []tradeRow
	preClose := 0.0
	for {
		rec, err := rd.Read()
		if err != nil {
			break
		}
		if len(rec) < 9 {
			continue
		}
		tm := rec[1]
		if tm < "09:25:00" || (tm >= "14:57:00" && tm < "15:00:00") {
			continue
		}
		px, _ := strconv.ParseFloat(rec[2], 64)
		vh, _ := strconv.ParseInt(rec[3], 10, 64)
		pc, _ := strconv.ParseFloat(rec[8], 64)
		if pc > 0 {
			preClose = pc
		}
		if px <= 0 || vh <= 0 {
			continue
		}
		rows = append(rows, tradeRow{
			timeStr: tm, sec: clockStrToSecSince0600(tm), px: px, volHands: vh, bs: rec[6], phase: rec[7], preClose: pc,
		})
	}
	gz.Close()
	f.Close()

	if len(rows) < 20 {
		return nil, fmt.Errorf("分笔数据过少 (%d 条)", len(rows))
	}

	// Optional: scan _ticks.csv.gz to build real 60-second L2 smash detector (single sell_seq >= L2BlockSmashWan!)
	smashSec := make(map[int]float64) // sec -> total single-order sell smash amount in Wan
	ticksPath := filepath.Join(cacheDir, fmt.Sprintf("%s_%s_ticks.csv.gz", dateStr, target.Name))
	if tf, err := os.Open(ticksPath); err == nil {
		if tgz, err := gzip.NewReader(tf); err == nil {
			trd := csv.NewReader(tgz)
			_, _ = trd.Read()
			type aggOrd struct {
				sec    int
				amtWan float64
			}
			sellBySeq := make(map[string]*aggOrd, 32768)
			for {
				rec, err := trd.Read()
				if err != nil {
					break
				}
				if len(rec) < 9 {
					continue
				}
				if rec[6] != "S" {
					continue
				}
				seq := rec[8]
				if seq == "" || seq == "0" {
					continue
				}
				px, _ := strconv.ParseFloat(rec[2], 64)
				sh, _ := strconv.ParseFloat(rec[5], 64)
				amtW := px * sh / 10000.0
				a, ok := sellBySeq[seq]
				if !ok {
					a = &aggOrd{sec: clockStrToSecSince0600(rec[1])}
					sellBySeq[seq] = a
				}
				a.amtWan += amtW
			}
			thresh := target.Params.L2BlockSmashWan
			if thresh <= 0 {
				thresh = 500
			}
			for _, a := range sellBySeq {
				if a.amtWan >= thresh {
					smashSec[a.sec] += a.amtWan
				}
			}
			tgz.Close()
		}
		tf.Close()
	}

	hasSmashIn60s := func(curSec int) (bool, float64) {
		tot := 0.0
		for s := curSec - 60; s <= curSec; s++ {
			if v, ok := smashSec[s]; ok {
				tot += v
			}
		}
		return tot >= math.Max(300, target.Params.L2BlockSmashWan), tot
	}

	// Simulate realistic trading over the full day!
	budgetYuan := target.BudgetWan * 10000.0
	if budgetYuan <= 0 {
		budgetYuan = 500000
	}
	openPx := rows[0].px
	if preClose <= 0 {
		preClose = openPx
	}
	upLim, dnLim := calcLimitPrices(target.Code, preClose)

	// Base starting shares (at open / previous close): e.g., BaseTargetPct% of budget
	basePct := target.Params.BaseTargetPct
	if target.Strategy == StratHighDefense {
		basePct = 50
	} else if basePct <= 0 {
		basePct = 35
	}
	initShares := int64((budgetYuan * (basePct / 100.0)) / preClose / 100.0) * 100
	if initShares < 200 {
		initShares = 200
	}
	posShares := initShares
	availShares := initShares // T+1 sellable inventory from prior day
	cashYuan := budgetYuan - float64(initShares)*preClose
	tNetShares := int64(0)
	tEntryPx := 0.0
	feeTotal := 0.0
	buyCnt, sellCnt, blockedCnt := 0, 0, 0
	lastActionSec := -999
	lastBlockSec := -999
	tranchesToday := 0

	var trades []ReplayTrade
	var points []ReplayPoint
	lastMin := ""
	minAmtWan := 0.0

	cumAmtYuan, cumShares := 0.0, 0.0
	dayHigh, dayLow := 0.0, 1e9
	p := target.Params
	tSliceShares := int64((budgetYuan * (math.Max(10, p.TSlicePct) / 100.0)) / preClose / 100.0) * 100
	if tSliceShares < 100 {
		tSliceShares = 100
	}

	execBuy := func(tm string, sec int, px float64, sh int64, tag, reason string) {
		sh = (sh / 100) * 100
		if sh < 100 {
			return
		}
		fillPx := round2(px + 0.02) // 2-tick realistic slippage
		cost := float64(sh) * fillPx
		fee := math.Max(5.0, cost*0.0003) // 万3佣金
		if cost+fee > cashYuan {
			sh = int64((cashYuan-10)/fillPx/100.0) * 100
			if sh < 100 {
				return
			}
			cost = float64(sh) * fillPx
			fee = math.Max(5.0, cost*0.0003)
		}
		cashYuan -= (cost + fee)
		feeTotal += fee
		posShares += sh
		tNetShares += sh
		tEntryPx = fillPx
		buyCnt++
		lastActionSec = sec
		trades = append(trades, ReplayTrade{
			Time: tm, Side: "BUY", Price: fillPx, Shares: sh, AmountWan: round2(cost / 10000.0),
			Tag: tag, Reason: reason, PosAfter: posShares,
		})
	}

	execSell := func(tm string, sec int, px float64, sh int64, tag, reason string) {
		sh = (sh / 100) * 100
		if sh > availShares {
			sh = (availShares / 100) * 100
		}
		if sh < 100 {
			return
		}
		fillPx := round2(px - 0.02) // 2-tick realistic slippage
		proceeds := float64(sh) * fillPx
		fee := math.Max(5.0, proceeds*0.0003) + proceeds*0.0005 // 万3佣金 + 万5印花税
		cashYuan += (proceeds - fee)
		feeTotal += fee
		posShares -= sh
		availShares -= sh
		pnl := 0.0
		if tEntryPx > 0 {
			pnl = round2((fillPx - tEntryPx) * float64(sh))
		}
		tNetShares -= sh
		if tNetShares == 0 {
			tEntryPx = 0
		}
		sellCnt++
		lastActionSec = sec
		trades = append(trades, ReplayTrade{
			Time: tm, Side: "SELL", Price: fillPx, Shares: sh, AmountWan: round2(proceeds / 10000.0),
			Tag: tag, Reason: reason, PnLYuan: pnl, PosAfter: posShares,
		})
	}

	for _, r := range rows {
		sh := float64(r.volHands * 100)
		amt := r.px * sh
		cumAmtYuan += amt
		cumShares += sh
		vwap := cumAmtYuan / cumShares
		if r.px > dayHigh {
			dayHigh = r.px
		}
		if r.px < dayLow {
			dayLow = r.px
		}
		mm := r.timeStr[:5]
		if mm != lastMin {
			if lastMin != "" {
				points = append(points, ReplayPoint{Time: lastMin, Price: round2(r.px), VWAP: round2(vwap), AmtWan: round2(minAmtWan)})
			}
			lastMin = mm
			minAmtWan = 0
		}
		minAmtWan += amt / 10000.0

		if r.timeStr < "09:33:00" || r.timeStr >= "14:57:00" {
			continue
		}

		// Mandatory 14:50 T-flatten discipline (never turn failed T into overnight add!)
		if p.FlattenAt1450 && r.timeStr >= "14:50:00" && tNetShares != 0 && r.sec-lastActionSec >= 30 {
			if tNetShares > 0 && availShares >= 100 {
				execSell(r.timeStr, r.sec, r.px, tNetShares, "14:50强平正T", "严守日内归零铁律，不把做T失败变成隔夜加仓")
			} else if tNetShares < 0 {
				execBuy(r.timeStr, r.sec, r.px, -tNetShares, "14:50回补反T", "尾盘接回反T底仓，锁定今日差价")
			}
			continue
		}

		if r.sec-lastActionSec < 240 {
			continue
		}

		vwapDiff := (r.px/vwap - 1) * 100
		isLimitUp := r.px >= upLim-0.01
		isLimitDown := r.px <= dnLim+0.01

		switch target.Strategy {
		case StratIntradayT0, StratDualBook:
			// Close out existing positive T once price reverts to VWAP+0.3% or +2.2% profit
			if tNetShares > 0 && (vwapDiff >= 0.35 || (tEntryPx > 0 && (r.px/tEntryPx-1)*100 >= 2.2)) {
				execSell(r.timeStr, r.sec, r.px, tNetShares, "正T止盈闭环", fmt.Sprintf("回归VWAP(%.2f)锁住正T价差", vwap))
				continue
			}
			// Close out existing reverse T once price pulls back to VWAP-0.3% or -2.2% below sell
			if tNetShares < 0 && (vwapDiff <= -0.35 || (tEntryPx > 0 && (r.px/tEntryPx-1)*100 <= -2.2)) {
				execBuy(r.timeStr, r.sec, r.px, -tNetShares, "反T接回闭环", fmt.Sprintf("回踩VWAP(%.2f)接回底仓落袋", vwap))
				continue
			}
			// Open new reverse T sell on spike above VWAP
			if tNetShares == 0 && vwapDiff >= math.Max(1.8, p.TSellOffsetPct) && (!p.LimitUpHold || !isLimitUp) && availShares >= 100 {
				tEntryPx = r.px
				execSell(r.timeStr, r.sec, r.px, tSliceShares, "反T高抛", fmt.Sprintf("高于实时VWAP +%.2f%% (阈值+%.1f%%)", vwapDiff, p.TSellOffsetPct))
				continue
			}
			// Open new positive T buy on dip below VWAP (with L2 smash filter!)
			if tNetShares == 0 && vwapDiff <= math.Min(-1.5, p.TBuyOffsetPct) && !isLimitDown {
				if p.L2FilterEnabled {
					if smashed, amtW := hasSmashIn60s(r.sec); smashed {
						if r.sec-lastBlockSec >= 180 {
							blockedCnt++
							lastBlockSec = r.sec
							trades = append(trades, ReplayTrade{
								Time: r.timeStr, Side: "BLOCKED", Price: r.px, Tag: "L2核砸拦截",
								Reason: fmt.Sprintf("偏离VWAP %.2f%%，但近60s检测到单笔核砸 %.0f万，跳过接飞刀", vwapDiff, amtW), PosAfter: posShares,
							})
						}
						continue
					}
				}
				execBuy(r.timeStr, r.sec, r.px, tSliceShares, "正T低吸", fmt.Sprintf("低于实时VWAP %.2f%% 且60s无核砸单", vwapDiff))
				continue
			}

		case StratVDipWave2:
			// Buy at AVWAP / IronFloor / intraday deep dip -4.5% (capped by MaxDailyTranche)
			maxTr := p.MaxDailyTranche
			if maxTr < 1 {
				maxTr = 1
			}
			if tranchesToday < maxTr && !isLimitDown {
				intradayDrop := (r.px/preClose - 1) * 100
				hitZone := (p.IronFloor > 0 && r.px <= p.IronFloor*1.015) || (p.AVWAPLine > 0 && r.px <= p.AVWAPLine*1.005) || intradayDrop <= -4.5
				if hitZone {
					if p.L2FilterEnabled {
						if smashed, amtW := hasSmashIn60s(r.sec); smashed {
							if r.sec-lastBlockSec >= 180 {
								blockedCnt++
								lastBlockSec = r.sec
								trades = append(trades, ReplayTrade{
									Time: r.timeStr, Side: "BLOCKED", Price: r.px, Tag: "L2核砸拦截",
									Reason: fmt.Sprintf("触及低吸区 %.2f，但近60s出现核砸 %.0f万，暂缓开火", r.px, amtW), PosAfter: posShares,
								})
							}
							continue
						}
					}
					shAdd := int64((budgetYuan * (p.Left2Pct / 100.0)) / r.px / 100.0) * 100
					execBuy(r.timeStr, r.sec, r.px, shAdd, "急跌低吸建仓", fmt.Sprintf("触及支撑带(较昨收%.1f%%)且L2无核砸", intradayDrop))
					tranchesToday++
				}
			}

		case StratHighDefense:
			// Strictly sell-only: take profit on bounce above VWAP or stop out below defense line
			if availShares >= 100 {
				if vwapDiff >= math.Max(1.5, p.TSellOffsetPct) && (!p.LimitUpHold || !isLimitUp) {
					execSell(r.timeStr, r.sec, r.px, availShares/2, "反抽锁利减仓", fmt.Sprintf("防守态反抽高于VWAP +%.2f%% 分批兑现", vwapDiff))
				} else if p.DefenseLine > 0 && r.px < p.DefenseLine {
					execSell(r.timeStr, r.sec, r.px, availShares, "破防守线清仓", fmt.Sprintf("有效跌破防守线 %.2f，坚决退出", p.DefenseLine))
				}
			}

		case StratSeedTrend:
			if tranchesToday < 1 && r.px >= vwap*1.005 && (r.px/preClose-1)*100 >= 2.0 && !isLimitUp {
				if p.L2FilterEnabled {
					if smashed, _ := hasSmashIn60s(r.sec); smashed {
						continue
					}
				}
				shAdd := int64((budgetYuan * 0.20) / r.px / 100.0) * 100
				execBuy(r.timeStr, r.sec, r.px, shAdd, "右侧站稳顺势买", fmt.Sprintf("放量站稳实时VWAP(%.2f)上方确认强承接", vwap))
				tranchesToday++
			}
		}
	}

	if lastMin != "" {
		lastR := rows[len(rows)-1]
		points = append(points, ReplayPoint{Time: lastMin, Price: round2(lastR.px), VWAP: round2(cumAmtYuan / cumShares), AmtWan: round2(minAmtWan)})
	}

	closePx := rows[len(rows)-1].px
	endEquity := cashYuan + float64(posShares)*closePx
	stratPnL := endEquity - budgetYuan
	holdPnL := float64(initShares) * (closePx - preClose)
	excess := stratPnL - holdPnL
	stratPct := stratPnL / budgetYuan * 100
	holdPct := holdPnL / budgetYuan * 100

	summary := fmt.Sprintf("当日成交 %d 买 / %d 卖 (L2拦截核砸 %d 次) | 策略净收益 %+.0f元 (%+.2f%%) vs 躺平底仓 %+.0f元 (%+.2f%%) -> 超额收益 %+.0f元 (已扣佣金印花税滑点 %.0f元)",
		buyCnt, sellCnt, blockedCnt, stratPnL, stratPct, holdPnL, holdPct, excess, feeTotal)

	return &CockpitReplayResp{
		OK:              true,
		Date:            dateStr,
		Code:            target.Code,
		Name:            target.Name,
		StrategyLabel:   target.StrategyLabel,
		PreClose:        round2(preClose),
		Open:            round2(openPx),
		High:            round2(dayHigh),
		Low:             round2(dayLow),
		Close:           round2(closePx),
		VWAP:            round2(cumAmtYuan / cumShares),
		AmtYi:           round2(cumAmtYuan / 1e8),
		InitShares:      initShares,
		EndShares:       posShares,
		BuyCount:        buyCnt,
		SellCount:       sellCnt,
		BlockedCount:    blockedCnt,
		StrategyPnLYuan: round2(stratPnL),
		StrategyPnLPct:  round2(stratPct),
		HoldPnLYuan:     round2(holdPnL),
		HoldPnLPct:      round2(holdPct),
		ExcessPnLYuan:   round2(excess),
		FeeSlippageYuan: round2(feeTotal),
		Tracks:          buildPriceTracks(*target, closePx, cumAmtYuan/cumShares, dayHigh),
		Points:          points,
		Trades:          trades,
		Summary:         summary,
		ElapsedMs:       time.Since(t0).Milliseconds(),
	}, nil
}

// registerCockpitRoutes attaches /cockpit and /api/strategies/* to the 19878 web server.
func registerCockpitRoutes(mux *http.ServeMux, c *Client, radar *RadarEngine) {
	eng := NewStrategyCockpitEngine(c, radar)

	mux.HandleFunc("/cockpit", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(cockpitHTML)
	})

	// Qt-friendly lightweight listing & live state
	mux.HandleFunc("/api/strategies", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		_ = json.NewEncoder(w).Encode(eng.LiveState())
	})

	mux.HandleFunc("/api/strategies/state", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		_ = json.NewEncoder(w).Encode(eng.LiveState())
	})

	mux.HandleFunc("/api/strategies/prefill", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		code := strings.TrimSpace(r.URL.Query().Get("code"))
		strat := StrategyType(strings.TrimSpace(r.URL.Query().Get("strategy")))
		res, err := eng.BuildPrefill(code, strat)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(res)
	})

	mux.HandleFunc("/api/strategies/upsert", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req MountedStrategy
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
			return
		}
		req.Code = strings.TrimSpace(req.Code)
		if len(req.Code) != 6 {
			if pf, err := eng.BuildPrefill(req.Code, req.Strategy); err == nil {
				req.Code = pf.Code
				req.Key = pf.Key
				if req.Name == "" {
					req.Name = pf.Name
				}
			}
		}
		if len(req.Code) != 6 {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "无效股票代码"})
			return
		}
		req.Key = codeToTdxKey(req.Code)
		if req.Name == "" {
			if qm := eng.fetchQuickQuotes([]string{req.Code}); qm[req.Code].Name != "" {
				req.Name = qm[req.Code].Name
			} else {
				req.Name = req.Code
			}
		}
		if req.ID == "" {
			req.ID = "strat_" + req.Code
		}
		if req.Status == "" {
			req.Status = "ACTIVE"
		}
		if req.ExecMode == "" {
			req.ExecMode = ExecSemiAuto
		}
		req.StrategyLabel = strategyLabel(req.Strategy)
		req.UpdatedAt = time.Now().Format("2006-01-02 15:04:05")

		eng.mu.Lock()
		found := false
		for i := range eng.store.Strategies {
			if eng.store.Strategies[i].ID == req.ID || eng.store.Strategies[i].Code == req.Code {
				// Preserve live ledger fields unless explicitly provided
				if req.PosShares == 0 && req.AvgCost == 0 {
					req.PosShares = eng.store.Strategies[i].PosShares
					req.AvailShares = eng.store.Strategies[i].AvailShares
					req.AvgCost = eng.store.Strategies[i].AvgCost
					req.RealizedPnLYuan = eng.store.Strategies[i].RealizedPnLYuan
					req.TodayTPnLYuan = eng.store.Strategies[i].TodayTPnLYuan
				}
				eng.store.Strategies[i] = req
				found = true
				break
			}
		}
		if !found {
			eng.store.Strategies = append(eng.store.Strategies, req)
		}
		eng.appendLogLocked(ExecutionLog{
			Code: req.Code, Name: req.Name, Kind: "STATE",
			Msg: fmt.Sprintf("挂载/更新策略卡 [%s] | 状态=%s | 模式=%s | 预算=%.0f万", req.StrategyLabel, req.Status, req.ExecMode, req.BudgetWan),
		})
		_ = eng.saveStoreLocked()
		eng.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "strategy": req})
	})

	mux.HandleFunc("/api/strategies/delete", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ID   string `json:"id"`
			Code string `json:"code"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		eng.mu.Lock()
		var next []MountedStrategy
		for _, s := range eng.store.Strategies {
			if (req.ID != "" && s.ID == req.ID) || (req.Code != "" && s.Code == req.Code) {
				eng.appendLogLocked(ExecutionLog{Code: s.Code, Name: s.Name, Kind: "STATE", Msg: "已从作战池移除策略卡"})
				continue
			}
			next = append(next, s)
		}
		eng.store.Strategies = next
		_ = eng.saveStoreLocked()
		eng.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/strategies/action", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Op       string  `json:"op"` // "pause_all", "resume_all", "cancel_all", "confirm", "reject", "sim_trigger", "set_pos"
			ActionID string  `json:"action_id"`
			Code     string  `json:"code"`
			Side     string  `json:"side"`
			Price    float64 `json:"price"`
			Shares   int64   `json:"shares"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
			return
		}

		eng.mu.Lock()
		switch req.Op {
		case "pause_all":
			eng.store.GlobalBuyPaused = true
			eng.appendLogLocked(ExecutionLog{Kind: "STATE", Msg: "⏸ 已触发全局风控：暂停所有策略买入"})
		case "resume_all":
			eng.store.GlobalBuyPaused = false
			eng.appendLogLocked(ExecutionLog{Kind: "STATE", Msg: "▶ 已恢复全局策略买入许可"})
		case "cancel_all":
			eng.store.GlobalBuyPaused = true
			for i := range eng.store.Pending {
				if eng.store.Pending[i].Status == "PENDING" {
					eng.store.Pending[i].Status = "REJECTED"
				}
			}
			eng.appendLogLocked(ExecutionLog{Kind: "STATE", Msg: "🛑 紧急全撤：清空全部待确认委托并暂停全盘买入"})
		case "reject":
			for i := range eng.store.Pending {
				if eng.store.Pending[i].ID == req.ActionID {
					eng.store.Pending[i].Status = "REJECTED"
					eng.appendLogLocked(ExecutionLog{
						Code: eng.store.Pending[i].Code, Name: eng.store.Pending[i].Name, Kind: "INFO",
						Msg: fmt.Sprintf("手动否决信号 [%s]", eng.store.Pending[i].Tag),
					})
					break
				}
			}
		case "confirm":
			for i := range eng.store.Pending {
				if eng.store.Pending[i].ID == req.ActionID && eng.store.Pending[i].Status == "PENDING" {
					act := &eng.store.Pending[i]
					act.Status = "CONFIRMED"
					for j := range eng.store.Strategies {
						st := &eng.store.Strategies[j]
						if st.ID == act.StrategyID || st.Code == act.Code {
							if act.Side == "BUY" {
								oldCost := float64(st.PosShares) * st.AvgCost
								newCost := float64(act.Shares) * act.Price
								st.PosShares += act.Shares
								if st.PosShares > 0 {
									st.AvgCost = round2((oldCost + newCost) / float64(st.PosShares))
								}
								st.TodayTNetShares += act.Shares
								st.TodayTranches++
							} else if act.Side == "SELL" {
								sh := act.Shares
								if sh > st.PosShares {
									sh = st.PosShares
								}
								pnl := round2((act.Price - st.AvgCost) * float64(sh))
								st.PosShares -= sh
								if st.AvailShares >= sh {
									st.AvailShares -= sh
								}
								st.RealizedPnLYuan = round2(st.RealizedPnLYuan + pnl)
								st.TodayTPnLYuan = round2(st.TodayTPnLYuan + pnl)
								st.TodayTNetShares -= sh
							}
							st.UpdatedAt = time.Now().Format("2006-01-02 15:04:05")
							break
						}
					}
					eng.appendLogLocked(ExecutionLog{
						Code: act.Code, Name: act.Name, Kind: act.Side, Price: act.Price, Shares: act.Shares,
						Msg: fmt.Sprintf("✅ 半自动确认成交 [%s] %d股 @ %.2f (模拟账本已记账)", act.Tag, act.Shares, act.Price),
					})
					break
				}
			}
		case "sim_trigger":
			// Allow user to test the semi-auto confirmation flow on any stock right now
			for _, s := range eng.store.Strategies {
				if s.Code == req.Code {
					px := req.Price
					if px <= 0 {
						px = s.AvgCost
					}
					sh := req.Shares
					if sh < 100 {
						sh = int64((s.BudgetWan * 0.15 * 10000) / math.Max(1, px) / 100) * 100
					}
					side := req.Side
					if side == "" {
						side = "BUY"
					}
					act := PendingAction{
						ID:            fmt.Sprintf("sim_%d_%s", time.Now().UnixNano()%100000, s.Code),
						StrategyID:    s.ID,
						Code:          s.Code,
						Name:          s.Name,
						StrategyLabel: s.StrategyLabel,
						Side:          side,
						Price:         round2(px),
						Shares:        sh,
						AmountWan:     round2(float64(sh) * px / 10000.0),
						Tag:           "演练确认信号",
						Reason:        fmt.Sprintf("策略 [%s] 触发条件演练（可点击确认测试账本更新）", s.StrategyLabel),
						L2Check:       "✅ L2 过滤器放行：近60s无连续核砸单",
						CreatedAt:     time.Now().Format("15:04:05"),
						Status:        "PENDING",
					}
					eng.store.Pending = append([]PendingAction{act}, eng.store.Pending...)
					eng.appendLogLocked(ExecutionLog{
						Code: s.Code, Name: s.Name, Kind: side, Price: round2(px), Shares: sh,
						Msg: fmt.Sprintf("🔔 推送半自动演练确认卡: %s %d股 @ %.2f", side, sh, px),
					})
					break
				}
			}
		case "set_pos":
			for i := range eng.store.Strategies {
				if eng.store.Strategies[i].Code == req.Code {
					eng.store.Strategies[i].PosShares = req.Shares
					eng.store.Strategies[i].AvailShares = req.Shares
					if req.Price > 0 {
						eng.store.Strategies[i].AvgCost = round2(req.Price)
					}
					eng.store.Strategies[i].TodayTNetShares = 0
					eng.store.Strategies[i].UpdatedAt = time.Now().Format("2006-01-02 15:04:05")
					eng.appendLogLocked(ExecutionLog{
						Code: req.Code, Name: eng.store.Strategies[i].Name, Kind: "STATE", Price: req.Price, Shares: req.Shares,
						Msg: fmt.Sprintf("手动校准持仓: %d股 @ 均价 %.2f", req.Shares, req.Price),
					})
					break
				}
			}
		}
		_ = eng.saveStoreLocked()
		eng.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/strategies/replay", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		q := r.URL.Query()
		res, err := eng.ReplayStrategyBacktest(q.Get("code"), q.Get("date"), StrategyType(q.Get("strategy")))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(res)
	})
}
