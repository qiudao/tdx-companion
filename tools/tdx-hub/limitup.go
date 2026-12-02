package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type xgbResp struct {
	Code int       `json:"code"`
	Data []xgbItem `json:"data"`
}

type xgbItem struct {
	Symbol               string         `json:"symbol"`
	StockChiName         string         `json:"stock_chi_name"`
	Price                float64        `json:"price"`
	ChangePercent        float64        `json:"change_percent"`
	LimitUpDays          int            `json:"limit_up_days"`
	MDaysNBoardsDays     int            `json:"m_days_n_boards_days"`
	MDaysNBoardsBoards   int            `json:"m_days_n_boards_boards"`
	FirstLimitUp         int64          `json:"first_limit_up"`
	LastLimitUp          int64          `json:"last_limit_up"`
	BreakLimitUpTimes    int            `json:"break_limit_up_times"`
	TurnoverRatio        float64        `json:"turnover_ratio"`
	NonRestrictedCapital float64        `json:"non_restricted_capital"`
	SurgeReason          xgbSurgeReason `json:"surge_reason"`
}

type xgbSurgeReason struct {
	StockReason   string     `json:"stock_reason"`
	RelatedPlates []xgbPlate `json:"related_plates"`
}

type xgbPlate struct {
	PlateName   string `json:"plate_name"`
	PlateReason string `json:"plate_reason"`
}

type emResp struct {
	Data struct {
		QDate int      `json:"qdate"`
		Pool  []emItem `json:"pool"`
	} `json:"data"`
}

type emItem struct {
	C      string  `json:"c"`
	N      string  `json:"n"`
	P      float64 `json:"p"`
	Zdp    float64 `json:"zdp"`
	Amount float64 `json:"amount"`
	Ltsz   float64 `json:"ltsz"`
	Hs     float64 `json:"hs"`
	Lbc    int     `json:"lbc"`
	Fbt    int     `json:"fbt"`
	Lbt    int     `json:"lbt"`
	Fund   float64 `json:"fund"`
	Zbc    int     `json:"zbc"`
	Days   int     `json:"days"`
	Hybk   string  `json:"hybk"`
	Zttj   struct {
		Days int `json:"days"`
		Ct   int `json:"ct"`
	} `json:"zttj"`
}

type emIndexResp struct {
	Data struct {
		Diff []struct {
			F2  float64 `json:"f2"`
			F3  float64 `json:"f3"`
			F6  float64 `json:"f6"`
			F12 string  `json:"f12"`
			F14 string  `json:"f14"`
		} `json:"diff"`
	} `json:"data"`
}

type MarketIndex struct {
	Code     string  `json:"code"`
	Name     string  `json:"name"`
	Price    float64 `json:"price"`
	Pct      float64 `json:"pct"`
	AmountYi float64 `json:"amount_yi"`
}

type MarketOverview struct {
	Indices       []MarketIndex `json:"indices"`
	TotalAmountYi float64       `json:"total_amount_yi"`
}

type SentimentStats struct {
	LimitUpCount   int         `json:"limit_up_count"`
	Count10cm      int         `json:"count_10cm"`
	Count20cm      int         `json:"count_20cm"`
	Count30cm      int         `json:"count_30cm"`
	BrokenCount    int         `json:"broken_count"`
	LimitDownCount int         `json:"limit_down_count"`
	SealRate       float64     `json:"seal_rate"`
	MaxLbc         int         `json:"max_lbc"`
	LbcDist        map[int]int `json:"lbc_dist"`
}

type LimitUpStock struct {
	Code         string   `json:"code"`
	Name         string   `json:"name"`
	Price        float64  `json:"price"`
	Pct          float64  `json:"pct"`
	Lbc          int      `json:"lbc"`
	BoardLabel   string   `json:"board_label"`
	FirstTime    string   `json:"first_time"`
	LastTime     string   `json:"last_time"`
	Zbc          int      `json:"zbc"`
	AmountYi     float64  `json:"amount_yi"`
	FundYi       float64  `json:"fund_yi"`
	FundDeltaYi  float64  `json:"fund_delta_yi"`
	FundDeltaPct float64  `json:"fund_delta_pct"`
	SealAlert    string   `json:"seal_alert,omitempty"` // "drop" | "surge" | ""
	LtszYi       float64  `json:"ltsz_yi"`
	Hs           float64  `json:"hs"`
	PrimaryPlate string   `json:"primary_plate"`
	OtherPlates  []string `json:"other_plates"`
	Reason       string   `json:"reason"`
	Is20cm       bool     `json:"is_20cm"`
	Is30cm       bool     `json:"is_30cm"`
}

type BrokenStock struct {
	Code     string  `json:"code"`
	Name     string  `json:"name"`
	Price    float64 `json:"price"`
	Pct      float64 `json:"pct"`
	AmountYi float64 `json:"amount_yi"`
	LtszYi   float64 `json:"ltsz_yi"`
	Hs       float64 `json:"hs"`
	Zbc      int     `json:"zbc"`
	FirstT   string  `json:"first_time"`
	Plate    string  `json:"plate"`
}

type LimitDownStock struct {
	Code     string  `json:"code"`
	Name     string  `json:"name"`
	Price    float64 `json:"price"`
	Pct      float64 `json:"pct"`
	AmountYi float64 `json:"amount_yi"`
	FundYi   float64 `json:"fund_yi"`
	LtszYi   float64 `json:"ltsz_yi"`
	Hs       float64 `json:"hs"`
	Days     int     `json:"days"`
	Plate    string  `json:"plate"`
}

type PlateSummary struct {
	Name   string `json:"name"`
	Count  int    `json:"count"`
	MaxLbc int    `json:"max_lbc"`
	Reason string `json:"reason"`
}

type LimitUpPayload struct {
	UpdatedAt       string           `json:"updated_at"`
	TradeDate       string           `json:"trade_date"`
	Count           int              `json:"count"`
	Market          MarketOverview   `json:"market"`
	Stats           SentimentStats   `json:"stats"`
	Plates          []PlateSummary   `json:"plates"`
	Stocks          []LimitUpStock   `json:"stocks"`
	BrokenStocks    []BrokenStock    `json:"broken_stocks"`
	LimitDownStocks []LimitDownStock `json:"limit_down_stocks"`
}

type fundSnap struct {
	fundYi float64
	at     time.Time
}

var (
	fundHistMu   sync.Mutex
	fundHist     = map[string]fundSnap{}
	fundHistDate = ""
)

func roundN(v float64, digits int) float64 {
	p := math.Pow(10, float64(digits))
	return math.Round(v*p) / p
}

func fmtUnixHMS(ts int64, loc *time.Location) string {
	if ts <= 0 {
		return "--"
	}
	return time.Unix(ts, 0).In(loc).Format("15:04:05")
}

func fmtEmHMS(v int) string {
	if v <= 0 {
		return "--"
	}
	s := fmt.Sprintf("%06d", v)
	return s[0:2] + ":" + s[2:4] + ":" + s[4:6]
}

func httpGetJSON(client *http.Client, urlStr string, dst any) error {
	req, err := http.NewRequest(http.MethodGet, urlStr, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36")
	req.Header.Set("Referer", "https://quote.eastmoney.com/")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	return json.Unmarshal(body, dst)
}

func codeToTencentSym(code string) string {
	if len(code) != 6 {
		return ""
	}
	switch code[0] {
	case '6', '5':
		return "sh" + code
	case '8', '4', '9':
		return "bj" + code
	default:
		return "sz" + code
	}
}

// fetchTencentBid1Yi batch-fetches real-time bid1 seal amount (in 亿元) via Tencent qt.gtimg.cn.
func fetchTencentBid1Yi(client *http.Client, codes []string) map[string]float64 {
	res := make(map[string]float64, len(codes))
	if len(codes) == 0 {
		return res
	}
	const batchSize = 60
	for i := 0; i < len(codes); i += batchSize {
		end := i + batchSize
		if end > len(codes) {
			end = len(codes)
		}
		var syms []string
		for _, c := range codes[i:end] {
			if s := codeToTencentSym(c); s != "" {
				syms = append(syms, s)
			}
		}
		if len(syms) == 0 {
			continue
		}
		urlStr := "https://qt.gtimg.cn/q=" + strings.Join(syms, ",")
		req, err := http.NewRequest(http.MethodGet, urlStr, nil)
		if err != nil {
			continue
		}
		req.Header.Set("User-Agent", "Mozilla/5.0")
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()

		lines := strings.Split(string(body), "\n")
		for _, line := range lines {
			eq := strings.Index(line, "=\"")
			if eq < 0 {
				continue
			}
			val := line[eq+2:]
			if q := strings.LastIndex(val, "\""); q >= 0 {
				val = val[:q]
			}
			fields := strings.Split(val, "~")
			if len(fields) < 12 {
				continue
			}
			code := strings.TrimSpace(fields[2])
			bid1Price, err1 := strconv.ParseFloat(fields[9], 64)
			bid1VolHand, err2 := strconv.ParseFloat(fields[10], 64)
			if err1 == nil && err2 == nil && bid1Price > 0 && bid1VolHand >= 0 {
				res[code] = (bid1Price * bid1VolHand * 100.0) / 1e8
			}
		}
	}
	return res
}

func isHuaweiConcept(primaryPlate string, otherPlates []string, reason string) bool {
	hay := primaryPlate + " " + strings.Join(otherPlates, " ") + " " + reason
	for _, kw := range []string{"华为", "昇腾", "鸿蒙", "欧拉", "海思", "鲲鹏", "盘古"} {
		if strings.Contains(hay, kw) {
			return true
		}
	}
	return false
}

func fetchMarketOverview(client *http.Client) MarketOverview {
	var resp emIndexResp
	urlStr := "https://push2.eastmoney.com/api/qt/ulist.np/get?fltt=2&fields=f2,f3,f6,f12,f14&secids=1.000001,0.399001,0.399006,0.899050"
	if err := httpGetJSON(client, urlStr, &resp); err != nil {
		return MarketOverview{}
	}
	ov := MarketOverview{}
	for _, it := range resp.Data.Diff {
		amtYi := roundN(it.F6/1e8, 1)
		ov.Indices = append(ov.Indices, MarketIndex{
			Code:     it.F12,
			Name:     it.F14,
			Price:    roundN(it.F2, 2),
			Pct:      roundN(it.F3, 2),
			AmountYi: amtYi,
		})
		if it.F12 == "000001" || it.F12 == "399001" || it.F12 == "899050" {
			ov.TotalAmountYi += amtYi
		}
	}
	ov.TotalAmountYi = roundN(ov.TotalAmountYi, 1)
	return ov
}

func fetchLimitUp() (*LimitUpPayload, error) {
	loc := chinaLoc()
	now := time.Now().In(loc)
	client := &http.Client{Timeout: 10 * time.Second}

	var (
		wg        sync.WaitGroup
		xgb       xgbResp
		xgbErr    error
		marketOv  MarketOverview
		emMap     = map[string]emItem{}
		tradeDate = now.Format("20060102")
		zbItems   []emItem
		dtItems   []emItem
	)

	// 1. Parallel fetch: xgb + market overview + Eastmoney ZT pool (discover tradeDate)
	wg.Add(3)
	go func() {
		defer wg.Done()
		xgbErr = httpGetJSON(client, "https://flash-api.xuangubao.cn/api/pool/detail?pool_name=limit_up", &xgb)
	}()
	go func() {
		defer wg.Done()
		marketOv = fetchMarketOverview(client)
	}()
	go func() {
		defer wg.Done()
		for back := 0; back <= 4; back++ {
			dStr := now.AddDate(0, 0, -back).Format("20060102")
			var em emResp
			emURL := "https://push2ex.eastmoney.com/getTopicZTPool?ut=7eea3edcaed734bea9cbfc24409ed989&dpt=wz.ztzt&Pageindex=0&pagesize=500&sort=fbt:asc&date=" + dStr
			if err := httpGetJSON(client, emURL, &em); err == nil && len(em.Data.Pool) > 0 {
				if em.Data.QDate > 0 {
					tradeDate = fmt.Sprintf("%d", em.Data.QDate)
				} else {
					tradeDate = dStr
				}
				for _, it := range em.Data.Pool {
					emMap[it.C] = it
				}
				break
			}
		}
	}()
	wg.Wait()

	if xgbErr != nil && len(emMap) == 0 {
		return nil, xgbErr
	}

	// 2. Parallel fetch: ZB pool + DT pool for tradeDate, plus Tencent live bid1 for all ZT codes
	ztCodes := make([]string, 0, len(emMap)+len(xgb.Data))
	seenCode := map[string]bool{}
	for c := range emMap {
		seenCode[c] = true
		ztCodes = append(ztCodes, c)
	}
	for _, it := range xgb.Data {
		c := it.Symbol
		if dot := strings.IndexByte(c, '.'); dot > 0 {
			c = c[:dot]
		}
		if c != "" && !seenCode[c] {
			seenCode[c] = true
			ztCodes = append(ztCodes, c)
		}
	}

	var tencentBid1 map[string]float64
	wg.Add(3)
	go func() {
		defer wg.Done()
		var zb emResp
		zbURL := "https://push2ex.eastmoney.com/getTopicZBPool?ut=7eea3edcaed734bea9cbfc24409ed989&dpt=wz.ztzt&Pageindex=0&pagesize=300&sort=fbt:asc&date=" + tradeDate
		if err := httpGetJSON(client, zbURL, &zb); err == nil {
			zbItems = zb.Data.Pool
		}
	}()
	go func() {
		defer wg.Done()
		var dt emResp
		dtURL := "https://push2ex.eastmoney.com/getTopicDTPool?ut=7eea3edcaed734bea9cbfc24409ed989&dpt=wz.ztzt&Pageindex=0&pagesize=300&sort=fund:asc&date=" + tradeDate
		if err := httpGetJSON(client, dtURL, &dt); err == nil {
			dtItems = dt.Data.Pool
		}
	}()
	go func() {
		defer wg.Done()
		tencentBid1 = fetchTencentBid1Yi(client, ztCodes)
	}()
	wg.Wait()

	// 3. Merge xgb + Eastmoney ZT pool
	stocksByCode := map[string]LimitUpStock{}
	plateReasons := map[string]string{}

	for _, it := range xgb.Data {
		code := it.Symbol
		if dot := strings.IndexByte(code, '.'); dot > 0 {
			code = code[:dot]
		}
		if code == "" {
			continue
		}
		em, hasEm := emMap[code]
		// If Eastmoney has today's pool and this xgb stock is already broken (not in emMap), skip stale xgb item
		if len(emMap) > 0 && !hasEm {
			continue
		}
		var plateNames []string
		for _, pl := range it.SurgeReason.RelatedPlates {
			pn := strings.TrimSpace(pl.PlateName)
			pr := strings.TrimSpace(pl.PlateReason)
			if pn != "" {
				plateNames = append(plateNames, pn)
				if pr != "" && plateReasons[pn] == "" {
					plateReasons[pn] = pr
				}
			}
		}
		primaryPlate := "其他/个股公告"
		var otherPlates []string
		if len(plateNames) > 0 {
			primaryPlate = plateNames[0]
			if len(plateNames) > 1 {
				otherPlates = plateNames[1:]
			}
		} else if hasEm && em.Hybk != "" {
			primaryPlate = em.Hybk
		}

		lbc := it.LimitUpDays
		if lbc <= 0 && hasEm {
			lbc = em.Lbc
		}
		if lbc <= 0 {
			lbc = 1
		}
		mDays, nBoards := it.MDaysNBoardsDays, it.MDaysNBoardsBoards
		if mDays == 0 && hasEm {
			mDays, nBoards = em.Zttj.Days, em.Zttj.Ct
		}
		boardLabel := "首板"
		if lbc >= 2 {
			boardLabel = fmt.Sprintf("%d板", lbc)
		}
		if mDays > lbc && nBoards > lbc {
			boardLabel = fmt.Sprintf("%d天%d板", mDays, nBoards)
		}

		firstT := fmtUnixHMS(it.FirstLimitUp, loc)
		if firstT == "--" && hasEm {
			firstT = fmtEmHMS(em.Fbt)
		}
		lastT := fmtUnixHMS(it.LastLimitUp, loc)
		if lastT == "--" && hasEm {
			lastT = fmtEmHMS(em.Lbt)
		}

		price := it.Price
		if price <= 0 && hasEm {
			price = em.P / 1000.0
		}
		pct := it.ChangePercent * 100.0
		if hasEm && em.Zdp != 0 {
			pct = em.Zdp
		}
		amtYi := 0.0
		fundYi := 0.0
		ltszYi := it.NonRestrictedCapital / 1e8
		hs := it.TurnoverRatio * 100.0
		if hasEm {
			amtYi = em.Amount / 1e8
			fundYi = em.Fund / 1e8
			if em.Ltsz > 0 {
				ltszYi = em.Ltsz / 1e8
			}
			if em.Hs > 0 {
				hs = em.Hs
			}
		}
		if liveBid1, ok := tencentBid1[code]; ok && liveBid1 > 0 {
			fundYi = liveBid1
		}
		reason := strings.TrimSpace(it.SurgeReason.StockReason)
		if reason == "" {
			reason = "暂无详细涨停说明"
		}
		if isHuaweiConcept(primaryPlate, otherPlates, reason) && primaryPlate != "华为概念" {
			if primaryPlate != "" && !strings.HasPrefix(primaryPlate, "其他") {
				otherPlates = append([]string{primaryPlate}, otherPlates...)
			}
			primaryPlate = "华为概念"
			if plateReasons["华为概念"] == "" {
				plateReasons["华为概念"] = "华为昇腾 / 鸿蒙 / 海思 / 鲲鹏全产业链聚合"
			}
		}
		zbc := it.BreakLimitUpTimes
		if hasEm && em.Zbc > zbc {
			zbc = em.Zbc
		}
		stocksByCode[code] = LimitUpStock{
			Code:         code,
			Name:         strings.TrimSpace(it.StockChiName),
			Price:        roundN(price, 2),
			Pct:          roundN(pct, 2),
			Lbc:          lbc,
			BoardLabel:   boardLabel,
			FirstTime:    firstT,
			LastTime:     lastT,
			Zbc:          zbc,
			AmountYi:     roundN(amtYi, 2),
			FundYi:       roundN(fundYi, 2),
			LtszYi:       roundN(ltszYi, 1),
			Hs:           roundN(hs, 1),
			PrimaryPlate: primaryPlate,
			OtherPlates:  otherPlates,
			Reason:       reason,
			Is20cm:       strings.HasPrefix(code, "30") || strings.HasPrefix(code, "688") || strings.HasPrefix(code, "689") || pct >= 19.5,
			Is30cm:       strings.HasPrefix(code, "92") || strings.HasPrefix(code, "8") || strings.HasPrefix(code, "43") || pct >= 29.0,
		}
	}

	for code, em := range emMap {
		if _, ok := stocksByCode[code]; ok {
			continue
		}
		lbc := em.Lbc
		if lbc <= 0 {
			lbc = 1
		}
		boardLabel := "首板"
		if lbc >= 2 {
			boardLabel = fmt.Sprintf("%d板", lbc)
		}
		if em.Zttj.Days > lbc && em.Zttj.Ct > lbc {
			boardLabel = fmt.Sprintf("%d天%d板", em.Zttj.Days, em.Zttj.Ct)
		}
		plate := em.Hybk
		if plate == "" {
			plate = "其他/个股公告"
		}
		fundYi := em.Fund / 1e8
		if liveBid1, ok := tencentBid1[code]; ok && liveBid1 > 0 {
			fundYi = liveBid1
		}
		stocksByCode[code] = LimitUpStock{
			Code:         code,
			Name:         strings.TrimSpace(em.N),
			Price:        roundN(em.P/1000.0, 2),
			Pct:          roundN(em.Zdp, 2),
			Lbc:          lbc,
			BoardLabel:   boardLabel,
			FirstTime:    fmtEmHMS(em.Fbt),
			LastTime:     fmtEmHMS(em.Lbt),
			Zbc:          em.Zbc,
			AmountYi:     roundN(em.Amount/1e8, 2),
			FundYi:       roundN(fundYi, 2),
			LtszYi:       roundN(em.Ltsz/1e8, 1),
			Hs:           roundN(em.Hs, 1),
			PrimaryPlate: plate,
			Reason:       "东财涨停池收录（暂无题材细分说明）",
			Is20cm:       strings.HasPrefix(code, "30") || strings.HasPrefix(code, "688") || strings.HasPrefix(code, "689") || em.Zdp >= 19.5,
			Is30cm:       strings.HasPrefix(code, "92") || strings.HasPrefix(code, "8") || strings.HasPrefix(code, "43") || em.Zdp >= 29.0,
		}
	}

	// 4. Compute seal fund delta & alerts (drop >30% or surge >50%)
	fundHistMu.Lock()
	if fundHistDate != tradeDate {
		fundHist = map[string]fundSnap{}
		fundHistDate = tradeDate
	}
	stocks := make([]LimitUpStock, 0, len(stocksByCode))
	stats := SentimentStats{
		LbcDist: map[int]int{},
	}
	plateCount := map[string]int{}
	plateMax := map[string]int{}

	for code, s := range stocksByCode {
		if prev, ok := fundHist[code]; ok && prev.fundYi > 0.05 && now.Sub(prev.at) <= 10*time.Minute {
			deltaYi := s.FundYi - prev.fundYi
			deltaPct := (deltaYi / prev.fundYi) * 100.0
			s.FundDeltaYi = roundN(deltaYi, 2)
			s.FundDeltaPct = roundN(deltaPct, 1)
			if prev.fundYi >= 0.30 && deltaPct <= -30.0 {
				s.SealAlert = "drop"
			} else if deltaYi >= 0.50 && deltaPct >= 50.0 {
				s.SealAlert = "surge"
			}
		}
		fundHist[code] = fundSnap{fundYi: s.FundYi, at: now}

		stocks = append(stocks, s)
		plateCount[s.PrimaryPlate]++
		if s.Lbc > plateMax[s.PrimaryPlate] {
			plateMax[s.PrimaryPlate] = s.Lbc
		}
		if s.Is30cm {
			stats.Count30cm++
		} else if s.Is20cm {
			stats.Count20cm++
		} else {
			stats.Count10cm++
		}
		if s.Lbc > stats.MaxLbc {
			stats.MaxLbc = s.Lbc
		}
		stats.LbcDist[s.Lbc]++
	}
	fundHistMu.Unlock()

	sort.Slice(stocks, func(i, j int) bool {
		if stocks[i].Lbc != stocks[j].Lbc {
			return stocks[i].Lbc > stocks[j].Lbc
		}
		if stocks[i].FundYi != stocks[j].FundYi {
			return stocks[i].FundYi > stocks[j].FundYi
		}
		return stocks[i].FirstTime < stocks[j].FirstTime
	})

	plates := make([]PlateSummary, 0, len(plateCount))
	for name, cnt := range plateCount {
		plates = append(plates, PlateSummary{
			Name:   name,
			Count:  cnt,
			MaxLbc: plateMax[name],
			Reason: plateReasons[name],
		})
	}
	sort.Slice(plates, func(i, j int) bool {
		hi := plates[i].Name == "华为概念"
		hj := plates[j].Name == "华为概念"
		if hi != hj {
			return hi
		}
		oi := strings.HasPrefix(plates[i].Name, "其他")
		oj := strings.HasPrefix(plates[j].Name, "其他")
		if oi != oj {
			return !oi
		}
		if plates[i].Count != plates[j].Count {
			return plates[i].Count > plates[j].Count
		}
		if plates[i].MaxLbc != plates[j].MaxLbc {
			return plates[i].MaxLbc > plates[j].MaxLbc
		}
		return plates[i].Name < plates[j].Name
	})

	// 5. Build Broken & LimitDown lists
	broken := make([]BrokenStock, 0, len(zbItems))
	for _, it := range zbItems {
		broken = append(broken, BrokenStock{
			Code:     it.C,
			Name:     strings.TrimSpace(it.N),
			Price:    roundN(it.P/1000.0, 2),
			Pct:      roundN(it.Zdp, 2),
			AmountYi: roundN(it.Amount/1e8, 2),
			LtszYi:   roundN(it.Ltsz/1e8, 1),
			Hs:       roundN(it.Hs, 1),
			Zbc:      it.Zbc,
			FirstT:   fmtEmHMS(it.Fbt),
			Plate:    it.Hybk,
		})
	}
	sort.Slice(broken, func(i, j int) bool {
		return broken[i].AmountYi > broken[j].AmountYi
	})

	limitDown := make([]LimitDownStock, 0, len(dtItems))
	for _, it := range dtItems {
		limitDown = append(limitDown, LimitDownStock{
			Code:     it.C,
			Name:     strings.TrimSpace(it.N),
			Price:    roundN(it.P/1000.0, 2),
			Pct:      roundN(it.Zdp, 2),
			AmountYi: roundN(it.Amount/1e8, 2),
			FundYi:   roundN(math.Abs(it.Fund)/1e8, 2),
			LtszYi:   roundN(it.Ltsz/1e8, 1),
			Hs:       roundN(it.Hs, 1),
			Days:     it.Days,
			Plate:    it.Hybk,
		})
	}
	sort.Slice(limitDown, func(i, j int) bool {
		return limitDown[i].FundYi > limitDown[j].FundYi
	})

	stats.LimitUpCount = len(stocks)
	stats.BrokenCount = len(broken)
	stats.LimitDownCount = len(limitDown)
	if stats.LimitUpCount+stats.BrokenCount > 0 {
		stats.SealRate = roundN(float64(stats.LimitUpCount)/float64(stats.LimitUpCount+stats.BrokenCount)*100.0, 1)
	}

	return &LimitUpPayload{
		UpdatedAt:       now.Format("2006-01-02 15:04:05"),
		TradeDate:       tradeDate,
		Count:           len(stocks),
		Market:          marketOv,
		Stats:           stats,
		Plates:          plates,
		Stocks:          stocks,
		BrokenStocks:    broken,
		LimitDownStocks: limitDown,
	}, nil
}
