//go:build windows

package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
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
	"time"
)

type L2BookFrame struct {
	Idx          int        `json:"idx"`
	Time         string     `json:"time"`
	Price        float64    `json:"price"`
	CumTrades    int64      `json:"cum_trades"`
	CumVol       int64      `json:"cum_vol"`
	CumAmt       float64    `json:"cum_amt"`
	TotBidVol    int64      `json:"tot_bid_vol"`
	AvgBidPx     float64    `json:"avg_bid_px"`
	TotAskVol    int64      `json:"tot_ask_vol"`
	AvgAskPx     float64    `json:"avg_ask_px"`
	CancelBidVol int64      `json:"cancel_bid_vol,omitempty"`
	CancelAskVol int64      `json:"cancel_ask_vol,omitempty"`
	BidPx        [10]float64 `json:"bid_px"`
	BidVol       [10]int64  `json:"bid_vol"`
	AskPx        [10]float64 `json:"ask_px"`
	AskVol       [10]int64  `json:"ask_vol"`
	B1Orders     int        `json:"b1_orders"`
	B1Q50        []int64    `json:"b1_q50"`
	A1Orders     int        `json:"a1_orders"`
	A1Q50        []int64    `json:"a1_q50"`
}

type L2BookMeta struct {
	Code      string  `json:"code"`
	Date      string  `json:"date"`
	ImgPath   string  `json:"img_path"`
	ImgBytes  int64   `json:"img_bytes"`
	PreClose  float64 `json:"pre_close"`
	LimitUp   float64 `json:"limit_up"`
	LimitDown float64 `json:"limit_down"`
	Frames    int     `json:"frames"`
	FirstTime string  `json:"first_time"`
	LastTime  string  `json:"last_time"`
}

func cleanStepVal(b []byte) string {
	end := len(b)
	for end > 0 {
		c := b[end-1]
		if c == 0 || c == 4 || c == '\r' || c == '\n' || c == ' ' {
			end--
		} else {
			break
		}
	}
	start := 0
	for start < end && b[start] == ' ' {
		start++
	}
	return string(b[start:end])
}

func parseStepFloat(s string) float64 {
	if s == "" {
		return 0
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return v
}

func parseStepInt64(s string) int64 {
	if s == "" {
		return 0
	}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return i
	}
	return int64(math.Round(parseStepFloat(s)))
}

func fmtStepTime(v string) string {
	if dot := strings.IndexByte(v, '.'); dot >= 0 {
		v = v[:dot]
	}
	for len(v) < 6 {
		v = "0" + v
	}
	if len(v) > 6 {
		v = v[:6]
	}
	return v[0:2] + ":" + v[2:4] + ":" + v[4:6]
}

func fmtBookPx(p float64) string {
	if p <= 0 {
		return "0"
	}
	milli := int64(math.Round(p * 1000))
	if milli%10 != 0 {
		return strconv.FormatFloat(p, 'f', 3, 64)
	}
	return strconv.FormatFloat(p, 'f', 2, 64)
}

func parseTdxBookImg(imgPath string, includeOutsideTrading bool) (*L2BookMeta, []L2BookFrame, error) {
	raw, err := os.ReadFile(imgPath)
	if err != nil {
		return nil, nil, err
	}
	if len(raw) < 28 {
		return nil, nil, fmt.Errorf("img file too small: %d bytes", len(raw))
	}
	zr, err := zlib.NewReader(bytes.NewReader(raw[24:]))
	if err != nil {
		return nil, nil, fmt.Errorf("zlib header error: %w", err)
	}
	dec, err := io.ReadAll(zr)
	_ = zr.Close()
	if err != nil {
		return nil, nil, fmt.Errorf("zlib decompress error: %w", err)
	}

	base := filepath.Base(imgPath)
	dateStr := ""
	if us := strings.IndexByte(base, '_'); us >= 0 && strings.HasSuffix(strings.ToLower(base), ".img") {
		dateStr = base[us+1 : len(base)-4]
	}

	meta := &L2BookMeta{
		Date:     dateStr,
		ImgPath:  imgPath,
		ImgBytes: int64(len(raw)),
	}

	var cur L2BookFrame
	var b1Q, a1Q []int64
	recs := bytes.Split(dec, []byte{0x03})
	frames := make([]L2BookFrame, 0, len(recs))

	for _, rec := range recs {
		if len(rec) < 4 {
			continue
		}
		flds := bytes.Split(rec, []byte{0x02})
		qSide := byte(0) // 'B' or 'A'
		var tmpQ []int64
		hasQ62 := false
		tStr := ""

		flushQueue := func() {
			if qSide == 'B' && (hasQ62 || len(tmpQ) > 0) {
				b1Q = append(b1Q[:0], tmpQ...)
			} else if qSide == 'A' && (hasQ62 || len(tmpQ) > 0) {
				a1Q = append(a1Q[:0], tmpQ...)
			}
			tmpQ = nil
			hasQ62 = false
		}

		for _, f := range flds {
			if len(f) < 2 {
				continue
			}
			k0, k1 := f[0], f[1]
			val := cleanStepVal(f[2:])

			switch {
			case k0 == '0' && k1 == '1':
				if meta.Code == "" && val != "" {
					meta.Code = val
				}
			case k0 == '0' && k1 == 'T':
				tStr = fmtStepTime(val)
				cur.Time = tStr
			case k0 == '0' && k1 == '4':
				if v := parseStepFloat(val); v > 0 {
					meta.PreClose = v
				}
			case k0 == '0' && k1 == '8':
				if v := parseStepFloat(val); v > 0 {
					cur.Price = v
				}
			case k0 == '0' && k1 == '9':
				cur.CumTrades = parseStepInt64(val)
			case k0 == '1' && k1 == '0':
				cur.CumVol = parseStepInt64(val)
			case k0 == '1' && k1 == 'A':
				cur.CumAmt = parseStepFloat(val)
			case k0 == '1' && k1 == 'E':
				if v := parseStepFloat(val); v > 0 {
					meta.LimitUp = v
				}
			case k0 == '1' && k1 == 'F':
				if v := parseStepFloat(val); v > 0 {
					meta.LimitDown = v
				}
			case k0 == '1' && k1 == 'G':
				cur.AvgBidPx = parseStepFloat(val)
			case k0 == '1' && k1 == 'H':
				cur.TotBidVol = parseStepInt64(val)
			case k0 == '1' && k1 == 'I':
				cur.AvgAskPx = parseStepFloat(val)
			case k0 == '1' && k1 == 'J':
				cur.TotAskVol = parseStepInt64(val)
			case k0 == '1' && k1 == 'X':
				cur.CancelBidVol = parseStepInt64(val)
			case k0 == '1' && k1 == 'a':
				cur.CancelAskVol = parseStepInt64(val)
			case k0 == '2' && k1 >= '0' && k1 <= '9':
				cur.BidPx[k1-'0'] = parseStepFloat(val)
			case k0 == '3' && k1 >= '0' && k1 <= '9':
				cur.BidVol[k1-'0'] = parseStepInt64(val)
			case k0 == '4' && k1 >= '0' && k1 <= '9':
				cur.AskPx[k1-'0'] = parseStepFloat(val)
			case k0 == '5' && k1 >= '0' && k1 <= '9':
				cur.AskVol[k1-'0'] = parseStepInt64(val)
			case k0 == '6' && k1 == '0':
				flushQueue()
				qSide = 'B'
				validLvls := int(parseStepInt64(val))
				if validLvls >= 0 && validLvls <= 10 {
					for lv := validLvls; lv < 10; lv++ {
						cur.BidPx[lv] = 0
						cur.BidVol[lv] = 0
					}
					if validLvls == 0 {
						cur.B1Orders = 0
						b1Q = b1Q[:0]
					}
				}
			case k0 == '6' && k1 == '1':
				flushQueue()
				qSide = 'A'
				validLvls := int(parseStepInt64(val))
				if validLvls >= 0 && validLvls <= 10 {
					for lv := validLvls; lv < 10; lv++ {
						cur.AskPx[lv] = 0
						cur.AskVol[lv] = 0
					}
					if validLvls == 0 {
						cur.A1Orders = 0
						a1Q = a1Q[:0]
					}
				}
			case k0 == '6' && k1 == '2':
				hasQ62 = true
				cnt := int(parseStepInt64(val))
				if qSide == 'B' {
					cur.B1Orders = cnt
				} else if qSide == 'A' {
					cur.A1Orders = cnt
				}
			case k0 == '6' && k1 == '4':
				if val != "" {
					tmpQ = append(tmpQ, parseStepInt64(val))
				}
			}
		}
		flushQueue()

		if tStr == "" {
			continue
		}
		if !includeOutsideTrading && (tStr < "09:15:00" || tStr > "15:00:05") {
			continue
		}
		snap := cur
		snap.Idx = len(frames)
		if snap.Price == 0 && snap.BidPx[0] > 0 && snap.BidPx[0] == snap.AskPx[0] {
			snap.Price = snap.BidPx[0] // Call auction indicative match price
		} else if snap.Price == 0 && meta.PreClose > 0 {
			snap.Price = meta.PreClose
		}
		if len(b1Q) > 0 {
			snap.B1Q50 = make([]int64, len(b1Q))
			copy(snap.B1Q50, b1Q)
		}
		if len(a1Q) > 0 {
			snap.A1Q50 = make([]int64, len(a1Q))
			copy(snap.A1Q50, a1Q)
		}
		frames = append(frames, snap)
	}

	meta.Frames = len(frames)
	if len(frames) > 0 {
		meta.FirstTime = frames[0].Time
		meta.LastTime = frames[len(frames)-1].Time
	}
	return meta, frames, nil
}

func findCachedBookImg(mktPrefix, code, wantDate string) string {
	dir := filepath.Join(tdxRoot, "zst_cache")
	if wantDate != "" {
		p := filepath.Join(dir, fmt.Sprintf("%s%s_%s.img", mktPrefix, code, wantDate))
		if st, err := os.Stat(p); err == nil && st.Size() > 512 {
			return p
		}
		return ""
	}
	matches, err := filepath.Glob(filepath.Join(dir, fmt.Sprintf("%s%s_*.img", mktPrefix, code)))
	if err != nil || len(matches) == 0 {
		return ""
	}
	sort.Strings(matches)
	for i := len(matches) - 1; i >= 0; i-- {
		if st, err := os.Stat(matches[i]); err == nil && st.Size() > 512 {
			return matches[i]
		}
	}
	return ""
}

func clickScreenPoint(x, y int32) {
	procSetCursorPosL2.Call(uintptr(x), uintptr(y))
	time.Sleep(35 * time.Millisecond)
	procMouseEventL2.Call(0x0002, 0, 0, 0, 0)
	procMouseEventL2.Call(0x0004, 0, 0, 0, 0)
}

func ensureTdxBookImg(hwnd uintptr, key, wantDate string, autoLoad bool) (string, error) {
	if len(key) != 7 {
		return "", fmt.Errorf("invalid 7-char key: %s", key)
	}
	var mktPrefix string
	var wParamBase int64
	switch key[0] {
	case '1':
		mktPrefix = "sh"
		wParamBase = 7000000
	case '0':
		mktPrefix = "sz"
		wParamBase = 6000000
	case '2':
		mktPrefix = "bj"
		wParamBase = 4000000
	default:
		return "", fmt.Errorf("unknown market prefix in key: %s", key)
	}
	code := key[1:]
	if existing := findCachedBookImg(mktPrefix, code, wantDate); existing != "" {
		return existing, nil
	}
	if !autoLoad {
		return "", fmt.Errorf("zst_cache img not found for %s%s (pass autoload=1 to download via 超盘回放)", mktPrefix, code)
	}
	if hwnd == 0 {
		return "", fmt.Errorf("TdxW window not found")
	}

	codeNum, err := strconv.ParseInt(code, 10, 64)
	if err != nil {
		return "", err
	}
	procSetForegroundWindowL2.Call(hwnd)
	time.Sleep(80 * time.Millisecond)
	procPostMessageW.Call(hwnd, uwmStock, uintptr(wParamBase+codeNum), 0)
	time.Sleep(550 * time.Millisecond)

	ensureNormalMinView := func() {
		for try := 0; try < 3; try++ {
			_, curTitle := findTdxWindow()
			if detectTdxChartType(hwnd, curTitle) == "min" {
				return
			}
			for _, c := range collectVisibleChildren(hwnd, 90) {
				if c.Class == "CFQS_SwitchEx" && c.CtrlID == 213 && c.Y < 80 && c.W >= 400 && c.W <= 800 {
					clickScreenPoint(c.X+18, c.Y+c.H/2) // "分时" cell 0
					time.Sleep(450 * time.Millisecond)
					break
				}
			}
			_, curTitle = findTdxWindow()
			if detectTdxChartType(hwnd, curTitle) == "min" {
				return
			}
			// If inside 超盘回放 (where ctrl_id 215 is hidden), toggle 超盘 off
			for _, c := range collectVisibleChildren(hwnd, 90) {
				if c.Class == "CFQS_SwitchEx" && c.CtrlID == 218 && c.Y < 80 && c.W >= 250 && c.W <= 410 {
					clickScreenPoint(c.X+int32(float64(c.W)*0.25), c.Y+c.H/2)
					time.Sleep(450 * time.Millisecond)
					break
				}
			}
		}
	}

	ensureNormalMinView()

	// Click "超盘" (cell 2 of 10 on top-right toolbar CFQS_SwitchEx ctrl_id 218)
	clickedSuper := false
	for _, c := range collectVisibleChildren(hwnd, 90) {
		if c.Class == "CFQS_SwitchEx" && c.CtrlID == 218 && c.Y < 80 && c.W >= 250 && c.W <= 410 {
			superX := c.X + int32(float64(c.W)*0.25)
			superY := c.Y + c.H/2
			clickScreenPoint(superX, superY)
			clickedSuper = true
			break
		}
	}
	if !clickedSuper {
		return "", fmt.Errorf("could not locate CFQS_SwitchEx ctrl_id 218 (超盘 button) on intraday chart")
	}

	// Poll zst_cache for newly downloaded .img file (allow up to 20s for slower SZSE downloads)
	var foundPath string
	var prevSize int64
	stableHits := 0
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(180 * time.Millisecond)
		p := findCachedBookImg(mktPrefix, code, wantDate)
		if p == "" {
			continue
		}
		st, err := os.Stat(p)
		if err != nil || st.Size() < 512 {
			continue
		}
		if st.Size() == prevSize {
			stableHits++
			if stableHits >= 2 {
				foundPath = p
				break
			}
		} else {
			prevSize = st.Size()
			stableHits = 0
		}
	}

	time.Sleep(250 * time.Millisecond)
	ensureNormalMinView()

	if foundPath == "" {
		return "", fmt.Errorf("timed out waiting for zst_cache/%s%s_*.img after clicking 超盘", mktPrefix, code)
	}
	return foundPath, nil
}

func writeBookCSVStream(w io.Writer, frames []L2BookFrame) int {
	bw := bufio.NewWriterSize(w, 256*1024)
	defer bw.Flush()
	_, _ = bw.WriteString("idx,time,price,cum_trades,cum_vol,cum_amt,tot_bid_vol,avg_bid_px,tot_ask_vol,avg_ask_px,cancel_bid_vol,cancel_ask_vol,b1_p,b1_v,b2_p,b2_v,b3_p,b3_v,b4_p,b4_v,b5_p,b5_v,b6_p,b6_v,b7_p,b7_v,b8_p,b8_v,b9_p,b9_v,b10_p,b10_v,a1_p,a1_v,a2_p,a2_v,a3_p,a3_v,a4_p,a4_v,a5_p,a5_v,a6_p,a6_v,a7_p,a7_v,a8_p,a8_v,a9_p,a9_v,a10_p,a10_v,b1_orders,b1_q50,a1_orders,a1_q50\n")

	line := make([]byte, 0, 1024)
	appendQueue := func(dst []byte, q []int64) []byte {
		for i, sh := range q {
			if i > 0 {
				dst = append(dst, '|')
			}
			dst = strconv.AppendInt(dst, sh, 10)
		}
		return dst
	}

	for _, f := range frames {
		line = line[:0]
		line = strconv.AppendInt(line, int64(f.Idx), 10)
		line = append(line, ',')
		line = append(line, f.Time...)
		line = append(line, ',')
		line = append(line, fmtBookPx(f.Price)...)
		line = append(line, ',')
		line = strconv.AppendInt(line, f.CumTrades, 10)
		line = append(line, ',')
		line = strconv.AppendInt(line, f.CumVol, 10)
		line = append(line, ',')
		line = strconv.AppendFloat(line, f.CumAmt, 'f', 2, 64)
		line = append(line, ',')
		line = strconv.AppendInt(line, f.TotBidVol, 10)
		line = append(line, ',')
		line = append(line, fmtBookPx(f.AvgBidPx)...)
		line = append(line, ',')
		line = strconv.AppendInt(line, f.TotAskVol, 10)
		line = append(line, ',')
		line = append(line, fmtBookPx(f.AvgAskPx)...)
		line = append(line, ',')
		line = strconv.AppendInt(line, f.CancelBidVol, 10)
		line = append(line, ',')
		line = strconv.AppendInt(line, f.CancelAskVol, 10)
		for k := 0; k < 10; k++ {
			line = append(line, ',')
			line = append(line, fmtBookPx(f.BidPx[k])...)
			line = append(line, ',')
			line = strconv.AppendInt(line, f.BidVol[k], 10)
		}
		for k := 0; k < 10; k++ {
			line = append(line, ',')
			line = append(line, fmtBookPx(f.AskPx[k])...)
			line = append(line, ',')
			line = strconv.AppendInt(line, f.AskVol[k], 10)
		}
		line = append(line, ',')
		line = strconv.AppendInt(line, int64(f.B1Orders), 10)
		line = append(line, ',')
		line = appendQueue(line, f.B1Q50)
		line = append(line, ',')
		line = strconv.AppendInt(line, int64(f.A1Orders), 10)
		line = append(line, ',')
		line = appendQueue(line, f.A1Q50)
		line = append(line, '\n')
		_, _ = bw.Write(line)
	}
	return len(frames)
}

func handleL2Book(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	key := strings.TrimSpace(q.Get("key"))
	wantDate := strings.TrimSpace(q.Get("date"))
	autoLoad := q.Get("autoload") == "1" || q.Get("autoload") == "true"
	includeAll := q.Get("all") == "1"
	format := strings.ToLower(strings.TrimSpace(q.Get("format")))
	if format == "" {
		format = "json"
	}

	hwnd, _ := findTdxWindow()
	imgPath, err := ensureTdxBookImg(hwnd, key, wantDate, autoLoad)
	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "key": key, "err": err.Error()})
		return
	}

	if format == "raw" {
		http.ServeFile(w, r, imgPath)
		return
	}

	t0 := time.Now()
	meta, frames, err := parseTdxBookImg(imgPath, includeAll)
	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "key": key, "err": err.Error()})
		return
	}
	parseMs := time.Since(t0).Milliseconds()

	if format == "csv" {
		savePath := strings.TrimSpace(q.Get("save"))
		if savePath != "" {
			tw0 := time.Now()
			f, err := os.Create(savePath)
			if err != nil {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
				return
			}
			var out io.Writer = f
			var gz *gzip.Writer
			if strings.HasSuffix(strings.ToLower(savePath), ".gz") {
				gz, _ = gzip.NewWriterLevel(f, gzip.BestSpeed)
				out = gz
			}
			written := writeBookCSVStream(out, frames)
			if gz != nil {
				_ = gz.Close()
			}
			_ = f.Close()
			st, _ := os.Stat(savePath)
			var fsize int64
			if st != nil {
				fsize = st.Size()
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":         true,
				"key":        key,
				"code":       meta.Code,
				"date":       meta.Date,
				"saved":      savePath,
				"written":    written,
				"first_time": meta.FirstTime,
				"last_time":  meta.LastTime,
				"pre_close":  meta.PreClose,
				"limit_up":   meta.LimitUp,
				"limit_down": meta.LimitDown,
				"bytes":      fsize,
				"parse_ms":   parseMs,
				"write_ms":   time.Since(tw0).Milliseconds(),
			})
			return
		}

		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("X-Tdx-Book-Date", meta.Date)
		w.Header().Set("X-Tdx-Book-Frames", strconv.Itoa(meta.Frames))
		var out io.Writer = w
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
			defer gz.Close()
			out = gz
		}
		writeBookCSVStream(out, frames)
		return
	}

	// JSON mode
	startT := strings.TrimSpace(q.Get("start"))
	endT := strings.TrimSpace(q.Get("end"))
	summaryOnly := q.Get("summary") == "1" || q.Get("summary") == "true"
	limit := 200
	if ls := strings.TrimSpace(q.Get("limit")); ls != "" {
		if n, err := strconv.Atoi(ls); err == nil && n >= 0 {
			limit = n
		}
	}

	var selected []L2BookFrame
	if !summaryOnly {
		for _, f := range frames {
			if startT != "" && f.Time < startT {
				continue
			}
			if endT != "" && f.Time > endT {
				continue
			}
			selected = append(selected, f)
			if limit > 0 && len(selected) >= limit {
				break
			}
		}
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":       true,
		"key":      key,
		"meta":     meta,
		"parse_ms": parseMs,
		"returned": len(selected),
		"frames":   selected,
	})
}
