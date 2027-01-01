package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var tencentHTTPClient = &http.Client{Timeout: 6 * time.Second}

func keyToTencentSymbol(key string) string {
	if len(key) != 7 {
		return ""
	}
	switch key {
	case "1999998":
		return "sh000002" // 上证A指
	case "1999999":
		return "sh000001" // 上证指数
	}
	switch key[0] {
	case '1':
		return "sh" + key[1:]
	case '0':
		return "sz" + key[1:]
	case '2':
		return "bj" + key[1:]
	default:
		return "sh" + key[1:]
	}
}

type tencentLiveQuote struct {
	Symbol    string
	Name      string
	Code      string
	TradeDate int
	Open      float64
	High      float64
	Low       float64
	Now       float64
	PrevClose float64
}

// resolveOnlineSymbol resolves a 6-digit code, Chinese name, or pinyin abbreviation via Eastmoney/Tencent
// so `tdx-cli dev <股名>` works even when Parallels Windows VM is completely powered off.
func resolveOnlineSymbol(query string) (*BoardSpec, string, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, "", fmt.Errorf("股票代码或名称为空")
	}
	if spec, err := ResolveBoard(q); err == nil {
		return spec, "", nil
	}

	// Primary: Tencent smartbox (fast, reliable with or without VPN, supports Chinese name & pinyin)
	u2 := "https://smartbox.gtimg.cn/s3/?v=2&t=gp&c=1&q=" + url.QueryEscape(q)
	if resp, err := tencentHTTPClient.Get(u2); err == nil {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		s := string(body)
		start, end := strings.Index(s, `"`), strings.LastIndex(s, `"`)
		if start >= 0 && end > start {
			val := s[start+1 : end]
			var unescaped string
			if json.Unmarshal([]byte(`"`+val+`"`), &unescaped) == nil {
				val = unescaped
			}
			items := strings.Split(val, "^")
			// Pass 1: exact name or pinyin match on A-share
			for _, item := range items {
				p := strings.Split(item, "~")
				if len(p) >= 5 && len(p[1]) == 6 && isAllDigits(p[1]) && strings.HasPrefix(p[4], "GP-A") {
					if p[2] == q || strings.EqualFold(p[3], q) {
						if spec, err := ResolveBoard(p[1]); err == nil {
							return spec, p[2], nil
						}
					}
				}
			}
			// Pass 2: first valid A-share board code
			for _, item := range items {
				p := strings.Split(item, "~")
				if len(p) >= 3 && len(p[1]) == 6 && isAllDigits(p[1]) {
					if len(p) >= 5 && p[4] != "" && !strings.HasPrefix(p[4], "GP-A") {
						continue
					}
					if spec, err := ResolveBoard(p[1]); err == nil {
						return spec, p[2], nil
					}
				}
			}
		}
	}

	// Fallback: Eastmoney suggest API
	u := "https://searchapi.eastmoney.com/api/suggest/get?input=" + url.QueryEscape(q) +
		"&type=14&token=D43BF722C8E33BDC906FB84D85E326E8&count=6"
	req, _ := http.NewRequest("GET", u, nil)
	req.Header.Set("User-Agent", "Mozilla/5.0")
	if resp, err := tencentHTTPClient.Do(req); err == nil {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		var parsed struct {
			QuotationCodeTable struct {
				Data []struct {
					Code         string `json:"Code"`
					Name         string `json:"Name"`
					SecurityType string `json:"SecurityTypeName"`
				} `json:"Data"`
			} `json:"QuotationCodeTable"`
		}
		if json.Unmarshal(body, &parsed) == nil {
			for _, it := range parsed.QuotationCodeTable.Data {
				if len(it.Code) == 6 && isAllDigits(it.Code) && it.Name == q {
					if spec, err := ResolveBoard(it.Code); err == nil {
						return spec, it.Name, nil
					}
				}
			}
			for _, it := range parsed.QuotationCodeTable.Data {
				if len(it.Code) == 6 && isAllDigits(it.Code) &&
					(strings.Contains(it.SecurityType, "A") || strings.Contains(it.SecurityType, "ETF")) {
					if spec, err := ResolveBoard(it.Code); err == nil {
						return spec, it.Name, nil
					}
				}
			}
		}
	}
	return nil, "", fmt.Errorf("无法解析股票代码或名称: %s", query)
}

func fetchTencentDailyBars(key string, count int) ([]Bar, error) {
	sym := keyToTencentSymbol(key)
	if sym == "" {
		return nil, fmt.Errorf("无效标的 key: %s", key)
	}
	if count < 45 {
		count = 45
	}
	endpoints := []string{
		fmt.Sprintf("https://proxy.finance.qq.com/ifzqgtimg/appstock/app/newfqkline/get?param=%s,day,,,%d,qfq", sym, count),
		fmt.Sprintf("https://web.ifzq.gtimg.cn/appstock/app/fqkline/get?param=%s,day,,,%d,qfq", sym, count),
	}
	var lastErr error
	for _, ep := range endpoints {
		req, _ := http.NewRequest("GET", ep, nil)
		req.Header.Set("User-Agent", "Mozilla/5.0")
		resp, err := tencentHTTPClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		raw, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		bars, err := parseTencentKlineJSON(raw, sym)
		if err == nil && len(bars) > 0 {
			return bars, nil
		}
		if err != nil {
			lastErr = err
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("返回K线为空")
	}
	return nil, fmt.Errorf("拉取腾讯日K失败 (%s): %w", sym, lastErr)
}

func parseTencentKlineJSON(raw []byte, sym string) ([]Bar, error) {
	var root struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, err
	}
	var bySym map[string]map[string]json.RawMessage
	if err := json.Unmarshal(root.Data, &bySym); err != nil {
		return nil, err
	}
	symObj, ok := bySym[sym]
	if !ok {
		return nil, fmt.Errorf("no symbol %s in response", sym)
	}
	rawArr, ok := symObj["qfqday"]
	if !ok || len(rawArr) <= 2 {
		rawArr = symObj["day"]
	}
	var rows [][]json.RawMessage
	if err := json.Unmarshal(rawArr, &rows); err != nil {
		return nil, err
	}
	strAt := func(r []json.RawMessage, idx int) string {
		if idx >= len(r) {
			return ""
		}
		var s string
		if json.Unmarshal(r[idx], &s) == nil {
			return s
		}
		return strings.Trim(string(r[idx]), `"`)
	}
	out := make([]Bar, 0, len(rows))
	for _, r := range rows {
		if len(r) < 5 {
			continue
		}
		dtStr := strings.ReplaceAll(strAt(r, 0), "-", "")
		dt, _ := strconv.Atoi(dtStr)
		op, _ := strconv.ParseFloat(strAt(r, 1), 64)
		cl, _ := strconv.ParseFloat(strAt(r, 2), 64)
		hi, _ := strconv.ParseFloat(strAt(r, 3), 64)
		lo, _ := strconv.ParseFloat(strAt(r, 4), 64)
		volF, _ := strconv.ParseFloat(strAt(r, 5), 64)
		if dt > 0 && cl > 0 {
			out = append(out, Bar{
				Date:   dt,
				Open:   op,
				High:   hi,
				Low:    lo,
				Close:  cl,
				Volume: int64(volF),
			})
		}
	}
	return out, nil
}

func fetchTencentLiveQuotes(keys []string) map[string]tencentLiveQuote {
	out := map[string]tencentLiveQuote{}
	if len(keys) == 0 {
		return out
	}
	syms := make([]string, 0, len(keys))
	symToKey := make(map[string]string, len(keys))
	for _, k := range keys {
		s := keyToTencentSymbol(k)
		if s != "" {
			if _, seen := symToKey[s]; !seen {
				syms = append(syms, s)
				symToKey[s] = k
			}
		}
	}
	if len(syms) == 0 {
		return out
	}
	req, _ := http.NewRequest("GET", "http://qt.gtimg.cn/q="+strings.Join(syms, ","), nil)
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := tencentHTTPClient.Do(req)
	if err != nil {
		return out
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		eq := strings.IndexByte(line, '=')
		if eq <= 2 {
			continue
		}
		sym := strings.TrimSpace(strings.TrimPrefix(line[:eq], "v_"))
		key, ok := symToKey[sym]
		if !ok {
			continue
		}
		parts := strings.Split(line[eq+1:], "~")
		if len(parts) < 35 {
			continue
		}
		pf := func(i int) float64 {
			v, _ := strconv.ParseFloat(strings.TrimSpace(parts[i]), 64)
			return v
		}
		ts := strings.TrimSpace(parts[30])
		td := 0
		if len(ts) >= 8 {
			td, _ = strconv.Atoi(ts[:8])
		}
		nowPx := pf(3)
		if td > 0 && nowPx > 0 {
			out[key] = tencentLiveQuote{
				Symbol:    sym,
				Code:      strings.TrimSpace(parts[2]),
				TradeDate: td,
				Now:       nowPx,
				PrevClose: pf(4),
				Open:      pf(5),
				High:      pf(33),
				Low:       pf(34),
			}
		}
	}
	return out
}

func mergeLiveQuoteIntoBars(bars []Bar, q tencentLiveQuote, hasQ bool) []Bar {
	if !hasQ || q.TradeDate <= 0 || q.Now <= 0 || len(bars) == 0 {
		return bars
	}
	cp := make([]Bar, len(bars))
	copy(cp, bars)
	last := &cp[len(cp)-1]
	op, hi, lo := q.Open, q.High, q.Low
	if op <= 0 {
		op = q.Now
	}
	if hi < q.Now {
		hi = q.Now
	}
	if lo <= 0 || lo > q.Now {
		lo = q.Now
	}
	if last.Date == q.TradeDate {
		last.Close = q.Now
		if q.Open > 0 {
			last.Open = op
		}
		if hi > last.High {
			last.High = hi
		}
		if last.Low <= 0 || (lo > 0 && lo < last.Low) {
			last.Low = lo
		}
		return cp
	}
	if q.TradeDate > last.Date {
		cp = append(cp, Bar{
			Date:  q.TradeDate,
			Open:  op,
			High:  hi,
			Low:   lo,
			Close: q.Now,
		})
	}
	return cp
}

type tencentRankItem struct {
	Code   string `json:"code"`
	Name   string `json:"name"`
	Zdf    string `json:"zdf"`
	ZdfD5  string `json:"zdf_d5"`
	ZdfD10 string `json:"zdf_d10"`
	ZdfD20 string `json:"zdf_d20"`
	ZdfD60 string `json:"zdf_d60"`
	ZdfW52 string `json:"zdf_w52"`
}

func fetchTencentRankPage(offset, count int) ([]tencentRankItem, int, error) {
	u := fmt.Sprintf("https://proxy.finance.qq.com/cgi/cgi-bin/rank/hs/getBoardRankList?_appver=11.17.0&board_code=aStock&sort_type=priceRatio&direct=down&offset=%d&count=%d", offset, count)
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		req, _ := http.NewRequest("GET", u, nil)
		req.Header.Set("User-Agent", "Mozilla/5.0")
		resp, err := tencentHTTPClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		var parsed struct {
			Code int `json:"code"`
			Data struct {
				RankList []tencentRankItem `json:"rank_list"`
				Total    int               `json:"total"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			lastErr = err
			continue
		}
		if parsed.Code == 0 {
			return parsed.Data.RankList, parsed.Data.Total, nil
		}
		lastErr = fmt.Errorf("rank api code=%d", parsed.Code)
	}
	return nil, 0, lastErr
}

// runOnlineScan performs a fast (~1s) full-market severe deviation scan across all ~5,500 A-shares
// using Tencent's native board rank list (5d/10d/20d/60d cumulative returns) + concurrent Tencent qfq daily K-lines & real-time quotes.
func runOnlineScan(minDev float64, targetDate, nBars int, asJSON bool) error {
	if nBars < 45 {
		nBars = 45
	}
	type cand struct {
		code string
		name string
	}
	const pageSize = 200
	firstPage, total, err := fetchTencentRankPage(0, pageSize)
	if err != nil || len(firstPage) == 0 {
		return fmt.Errorf("在线获取腾讯全市场行情列表失败(%v)，请检查网络或加 --tdx 使用本地数据", err)
	}
	if total <= 0 {
		total = 5800
	}

	allItems := make([]tencentRankItem, 0, total)
	allItems = append(allItems, firstPage...)

	var (
		pageMu  sync.Mutex
		pageWG  sync.WaitGroup
		pageSem = make(chan struct{}, 10)
	)
	for off := pageSize; off < total; off += pageSize {
		off := off
		pageWG.Add(1)
		go func() {
			defer pageWG.Done()
			pageSem <- struct{}{}
			defer func() { <-pageSem }()
			if list, _, e := fetchTencentRankPage(off, pageSize); e == nil && len(list) > 0 {
				pageMu.Lock()
				allItems = append(allItems, list...)
				pageMu.Unlock()
			}
		}()
	}
	pageWG.Wait()

	thresh10 := math.Max(minDev*0.5, 25.0)
	if minDev < 25.0 {
		thresh10 = minDev - 15.0
	}
	parsePct := func(s string) float64 {
		v, _ := strconv.ParseFloat(s, 64)
		return v
	}

	candMap := make(map[string]string, 128)
	for _, it := range allItems {
		raw := strings.TrimSpace(it.Code)
		if len(raw) < 6 {
			continue
		}
		code := raw[len(raw)-6:]
		if !isAllDigits(code) {
			continue
		}
		if _, err := ResolveBoard(code); err != nil {
			continue
		}
		d5 := parsePct(it.ZdfD5)
		d10 := parsePct(it.ZdfD10)
		d20 := parsePct(it.ZdfD20)
		d60 := parsePct(it.ZdfD60)
		qualify := d5 >= thresh10 || d10 >= thresh10 || d20 >= thresh10 || d60 >= 130.0
		if !qualify && targetDate > 0 {
			qualify = parsePct(it.ZdfW52) >= math.Max(thresh10, 50.0)
		}
		if qualify {
			candMap[code] = it.Name
		}
	}

	cands := make([]cand, 0, len(candMap))
	allKeys := []string{"1999998", "1000001", "1000688", "0399107", "0399102"}
	for code, nm := range candMap {
		if spec, err := ResolveBoard(code); err == nil {
			cands = append(cands, cand{code: code, name: nm})
			allKeys = append(allKeys, spec.Key)
		}
	}

	// Batch-fetch live quotes in chunks of 60 symbols (<120ms total)
	liveQuotes := map[string]tencentLiveQuote{}
	for i := 0; i < len(allKeys); i += 60 {
		end := i + 60
		if end > len(allKeys) {
			end = len(allKeys)
		}
		for k, v := range fetchTencentLiveQuotes(allKeys[i:end]) {
			liveQuotes[k] = v
		}
	}

	idxBars := map[string][]Bar{}
	for _, ik := range []string{"1999998", "1000001", "1000688", "0399107", "0399102"} {
		if b, err := fetchTencentDailyBars(ik, nBars+15); err == nil && len(b) > 0 {
			lq, ok := liveQuotes[ik]
			idxBars[ik] = mergeLiveQuoteIntoBars(b, lq, ok)
		}
	}

	var (
		wg   sync.WaitGroup
		sem  = make(chan struct{}, 12)
		mu   sync.Mutex
		hits []*DeviationResult
	)
	for _, item := range cands {
		item := item
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			spec, err := ResolveBoard(item.code)
			if err != nil {
				return
			}
			ib := idxBars[spec.IdxKey]
			ik, in := spec.IdxKey, spec.IdxName
			if len(ib) == 0 && spec.FallbackKey != "" {
				ib = idxBars[spec.FallbackKey]
				ik, in = spec.FallbackKey, spec.FallbackNm
			}
			if len(ib) == 0 {
				return
			}
			sb, err := fetchTencentDailyBars(spec.Key, nBars+15)
			if err != nil || len(sb) <= 30 {
				return
			}
			lq, ok := liveQuotes[spec.Key]
			sb = mergeLiveQuoteIntoBars(sb, lq, ok)

			res, err := CalcDeviation(spec, item.name, sb, ib, ik, in, targetDate, false)
			if err != nil {
				return
			}
			if res.Dev10 >= minDev || res.Triggered10 || res.Triggered30 {
				mu.Lock()
				hits = append(hits, res)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	sort.Slice(hits, func(i, j int) bool {
		return hits[i].Dev10 > hits[j].Dev10
	})

	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(hits)
	}

	latestDt := 0
	if len(hits) > 0 {
		latestDt = hits[0].Date
	} else if b := idxBars["0399107"]; len(b) > 0 {
		latestDt = b[len(b)-1].Date
	}
	fmt.Printf("[全市场严重异动实时扫描 | 数据源: 腾讯前复权日K+实时行情 | 日期=%d | 阈值 偏10>=%.1f%% | 命中 %d 只]\n",
		latestDt, minDev, len(hits))
	fmt.Printf("%-8s %-10s %-8s %7s %7s %8s %4s %7s %7s %8s %s\n",
		"代码", "名称", "板块", "现价", "涨幅", "偏10", "N10", "价100", "明100", "偏30", "状态")
	for _, r := range hits {
		status := ""
		if r.Triggered10 {
			status += "[10日严重异动]"
		}
		if r.Triggered30 {
			status += "[30日严重异动]"
		}
		if status == "" {
			status = "逼近红线"
		}
		fmt.Printf("%-8s %-10s %-8s %7.2f %+6.2f%% %+7.2f%% %4d %7.2f %7.2f %+7.2f%% %s\n",
			r.Code, r.Name, r.Board, r.Close, r.PctToday, r.Dev10, r.N10, r.Price100, r.Tomorrow100, r.Dev30, status)
	}
	return nil
}
