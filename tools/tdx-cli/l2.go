package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

//go:embed l2_viewer.html
var l2ViewerHTML []byte

//go:embed cockpit.html
var cockpitHTML []byte

func findRunningWindowsVM() string {
	return findRunningWindowsVMForURL("")
}

// findRunningWindowsVMForURL returns the local Parallels Windows VM name only when
// baseURL is empty or targets that VM's own IP (never when targeting a remote/bridge host like vold).
func findRunningWindowsVMForURL(baseURL string) string {
	out, err := exec.Command("/usr/local/bin/prlctl", "list", "-a", "-f").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(line, "running") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 4 {
			ip := fields[2]
			name := strings.Join(fields[3:], " ")
			if strings.Contains(strings.ToLower(name), "win") {
				if baseURL != "" && (ip == "-" || ip == "" || !strings.Contains(baseURL, ip)) {
					return ""
				}
				return name
			}
		}
	}
	return ""
}

type L2SummaryResp struct {
	OK         bool   `json:"ok"`
	Err        string `json:"err"`
	Stock      string `json:"stock"`
	Title      string `json:"title"`
	MemAddr    string `json:"mem_addr"`
	TotalInMem int    `json:"total_in_mem"`
	FirstSeq   uint32 `json:"first_seq"`
	LastSeq    uint32 `json:"last_seq"`
	ScanMs     int64  `json:"scan_ms"`
	Returned   int    `json:"returned"`
	Summary    struct {
		TotalCount   int     `json:"total_count"`
		FirstTime    string  `json:"first_time"`
		LastTime     string  `json:"last_time"`
		BuyCount     int     `json:"buy_count"`
		SellCount    int     `json:"sell_count"`
		BuyCancel    int     `json:"buy_cancel_count"`
		SellCancel   int     `json:"sell_cancel_count"`
		BuyShares    uint64  `json:"buy_shares"`
		SellShares   uint64  `json:"sell_shares"`
		BuyCancelSh  uint64  `json:"buy_cancel_shares"`
		SellCancelSh uint64  `json:"sell_cancel_shares"`
		BuyAmount    float64 `json:"buy_amount"`
		SellAmount   float64 `json:"sell_amount"`
	} `json:"summary"`
	Orders []struct {
		Idx         int     `json:"idx"`
		Time        string  `json:"time"`
		Price       float64 `json:"price"`
		VolHands    uint32  `json:"vol_hands"`
		OddShares   uint8   `json:"odd_shares"`
		TotalShares uint64  `json:"total_shares"`
		Flag        string  `json:"flag"`
		Side        string  `json:"side"`
		OrderType   string  `json:"order_type"`
		CancelTag   string  `json:"cancel_tag"`
		CancelSec   uint16  `json:"cancel_sec"`
		Seq         uint32  `json:"seq"`
	} `json:"orders"`
}

type l2ExportStats struct {
	Stock      string
	TotalInMem int
	Written    int
	FirstTime  string
	LastTime   string
	FirstSeq   uint32
	LastSeq    uint32
	Bytes      int64
	ScanMs     int64
	WriteMs    int64
}

func sanitizeStockFilename(s string) string {
	return strings.NewReplacer("/", "_", "\\", "_", ":", "_", "*", "_", "?", "_", "\"", "_", "<", "_", ">", "_", "|", "_", " ", "").Replace(strings.TrimSpace(s))
}

func fmtL2Price(p float64) string {
	if int(math.Round(p*1000))%10 != 0 {
		return fmt.Sprintf("%.3f", p)
	}
	return fmt.Sprintf("%.2f", p)
}

// inspectGzipL2TimeSpan reads first & last timestamp from an archived .csv.gz L2 file.
func inspectGzipL2TimeSpan(gzPath string) (firstTime, lastTime string, rowCount int, ok bool) {
	f, err := os.Open(gzPath)
	if err != nil {
		return "", "", 0, false
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", "", 0, false
	}
	defer gz.Close()
	sc := bufio.NewScanner(gz)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	if !sc.Scan() { // header
		return "", "", 0, false
	}
	for sc.Scan() {
		line := sc.Text()
		c1 := strings.IndexByte(line, ',')
		if c1 < 0 || c1+9 > len(line) {
			continue
		}
		t := line[c1+1 : c1+9]
		if rowCount == 0 {
			firstTime = t
		}
		lastTime = t
		rowCount++
	}
	return firstTime, lastTime, rowCount, rowCount > 0
}

// csvPayloadAfterIdx strips the leading "idx," column from a raw CSV row ("123,09:15:00,..." -> "09:15:00,...").
func csvPayloadAfterIdx(line string) (timeStr, payload string, ok bool) {
	c1 := strings.IndexByte(line, ',')
	if c1 < 0 || c1+9 > len(line) {
		return "", "", false
	}
	return line[c1+1 : c1+9], line[c1+1:], true
}

// stitchMorningAndAfternoonL2 losslessly prepends morning rows (< pmFirstTime, plus deduplicated boundary-second rows)
// onto an afternoon 1.6M-capped capture, re-indexing idx 0..N-1 so mega-turnover (>120亿) stocks have 100% 09:15~15:00 coverage.
func stitchMorningAndAfternoonL2(amGzPath, pmGzPath, dstGzPath string) (mergedRows int, firstT, lastT string, bytesWritten int64, err error) {
	// 1. Inspect afternoon first timestamp and collect exact boundary-second payloads to prevent duplicates
	pmFile, err := os.Open(pmGzPath)
	if err != nil {
		return 0, "", "", 0, err
	}
	pmGz, err := gzip.NewReader(pmFile)
	if err != nil {
		pmFile.Close()
		return 0, "", "", 0, err
	}
	pmBoundarySet := map[string]bool{}
	pmFirstT := ""
	scPM := bufio.NewScanner(pmGz)
	scPM.Buffer(make([]byte, 64*1024), 1024*1024)
	_ = scPM.Scan() // header
	for scPM.Scan() {
		t, payload, ok := csvPayloadAfterIdx(scPM.Text())
		if !ok {
			continue
		}
		if pmFirstT == "" {
			pmFirstT = t
		}
		if t == pmFirstT {
			pmBoundarySet[payload] = true
		} else {
			break
		}
	}
	_ = pmGz.Close()
	_ = pmFile.Close()

	if pmFirstT == "" {
		return 0, "", "", 0, fmt.Errorf("empty afternoon gzip: %s", pmGzPath)
	}

	outTmp := dstGzPath + ".stitch.tmp"
	outF, err := os.Create(outTmp)
	if err != nil {
		return 0, "", "", 0, err
	}
	gzW, _ := gzip.NewWriterLevel(outF, gzip.BestSpeed)
	bw := bufio.NewWriterSize(gzW, 512*1024)
	_, _ = bw.WriteString("idx,time,price,vol_hands,odd_shares,total_shares,flag,side,order_type,cancel_tag,cancel_sec,seq\n")

	writePayload := func(t, payload string) {
		if mergedRows == 0 {
			firstT = t
		}
		lastT = t
		_, _ = bw.WriteString(strconv.Itoa(mergedRows))
		_ = bw.WriteByte(',')
		_, _ = bw.WriteString(payload)
		_ = bw.WriteByte('\n')
		mergedRows++
	}

	// 2. Stream morning file up to pmFirstTime
	amFile, err := os.Open(amGzPath)
	if err != nil {
		_ = outF.Close()
		_ = os.Remove(outTmp)
		return 0, "", "", 0, err
	}
	amGz, err := gzip.NewReader(amFile)
	if err != nil {
		amFile.Close()
		_ = outF.Close()
		_ = os.Remove(outTmp)
		return 0, "", "", 0, err
	}
	scAM := bufio.NewScanner(amGz)
	scAM.Buffer(make([]byte, 64*1024), 1024*1024)
	_ = scAM.Scan() // header
	for scAM.Scan() {
		t, payload, ok := csvPayloadAfterIdx(scAM.Text())
		if !ok {
			continue
		}
		if t < pmFirstT {
			writePayload(t, payload)
		} else if t == pmFirstT {
			if !pmBoundarySet[payload] {
				writePayload(t, payload)
			}
		} else {
			break
		}
	}
	_ = amGz.Close()
	_ = amFile.Close()

	// 3. Stream entire afternoon file
	pmFile2, err := os.Open(pmGzPath)
	if err != nil {
		_ = outF.Close()
		_ = os.Remove(outTmp)
		return 0, "", "", 0, err
	}
	pmGz2, err := gzip.NewReader(pmFile2)
	if err != nil {
		pmFile2.Close()
		_ = outF.Close()
		_ = os.Remove(outTmp)
		return 0, "", "", 0, err
	}
	scPM2 := bufio.NewScanner(pmGz2)
	scPM2.Buffer(make([]byte, 64*1024), 1024*1024)
	_ = scPM2.Scan() // header
	for scPM2.Scan() {
		t, payload, ok := csvPayloadAfterIdx(scPM2.Text())
		if !ok {
			continue
		}
		writePayload(t, payload)
	}
	_ = pmGz2.Close()
	_ = pmFile2.Close()

	_ = bw.Flush()
	_ = gzW.Close()
	if err := outF.Close(); err != nil {
		_ = os.Remove(outTmp)
		return 0, "", "", 0, err
	}
	st, err := os.Stat(outTmp)
	if err != nil {
		_ = os.Remove(outTmp)
		return 0, "", "", 0, err
	}
	if err := os.Rename(outTmp, dstGzPath); err != nil {
		_ = os.Remove(outTmp)
		return 0, "", "", 0, err
	}
	return mergedRows, firstT, lastT, st.Size(), nil
}

func ensureFullDayLoaded(c *Client, httpClient *http.Client, qFilter url.Values) {
	prevTotal := 0
	prevFT := ""
	for chunk := 0; chunk < 10; chunk++ {
		qp := url.Values{}
		qp.Set("format", "json")
		qp.Set("summary", "1")
		qp.Set("autoload", "1")
		for _, k := range []string{"min_p", "max_p", "exclude_seq"} {
			if v := qFilter.Get(k); v != "" {
				qp.Set(k, v)
			}
		}
		resp, err := httpClient.Get(c.BaseURL + "/data/l2-orders?" + qp.Encode())
		if err != nil {
			return
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 {
			return
		}
		var res L2SummaryResp
		if err := json.Unmarshal(body, &res); err != nil || !res.OK {
			return
		}
		ft := res.Summary.FirstTime
		if ft != "" && ft <= "09:15:05" {
			return
		}
		if res.TotalInMem >= 1599000 || res.TotalInMem <= prevTotal || (prevFT != "" && res.TotalInMem-prevTotal < 800 && ft >= prevFT) {
			return
		}
		prevTotal = res.TotalInMem
		prevFT = ft
		fmt.Printf("   ↳ 回溯早盘中: 已载入 %d 笔 (当前最早 %s)...\n", res.TotalInMem, ft)
	}
}

func exportCurrentStockL2(c *Client, httpClient *http.Client, outPath string, q url.Values) (*l2ExportStats, error) {
	qCopy := url.Values{}
	for k, v := range q {
		qCopy[k] = append([]string(nil), v...)
	}
	if qCopy.Get("autoload") == "1" {
		ensureFullDayLoaded(c, httpClient, qCopy)
		qCopy.Del("autoload")
	}
	qCopy.Set("format", "csv")

	tmpLocal := outPath + ".tmp"
	if strings.HasSuffix(strings.ToLower(outPath), ".gz") {
		tmpLocal = outPath + ".tmp.gz"
	}
	_ = os.MkdirAll(filepath.Dir(outPath), 0755)

	// Fast path on Windows / Parallels: save .csv.gz directly on Windows disk
	vmName := findRunningWindowsVMForURL(c.BaseURL)
	isLocalWinGz := runtime.GOOS == "windows" && strings.HasSuffix(strings.ToLower(outPath), ".gz")
	if vmName != "" || isLocalWinGz {
		winTmp := `C:\Windows\Temp\tdx_l2_export.csv.gz`
		if isLocalWinGz {
			winTmp = tmpLocal
		}
		qCopy.Set("save", winTmp)
		endpoint := c.BaseURL + "/data/l2-orders?" + qCopy.Encode()
		resp, err := httpClient.Get(endpoint)
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != 200 {
			return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		var saveRes struct {
			OK         bool   `json:"ok"`
			Err        string `json:"err"`
			Stock      string `json:"stock"`
			TotalInMem int    `json:"total_in_mem"`
			Written    int    `json:"written"`
			FirstTime  string `json:"first_time"`
			LastTime   string `json:"last_time"`
			FirstSeq   uint32 `json:"first_seq"`
			LastSeq    uint32 `json:"last_seq"`
			Bytes      int64  `json:"bytes"`
			ScanMs     int64  `json:"scan_ms"`
			WriteMs    int64  `json:"write_ms"`
		}
		if err := json.Unmarshal(body, &saveRes); err != nil {
			return nil, err
		}
		if !saveRes.OK {
			return nil, fmt.Errorf("%s", saveRes.Err)
		}

		var n int64
		if isLocalWinGz {
			n = saveRes.Bytes
			if st, err := os.Stat(tmpLocal); err == nil {
				n = st.Size()
			}
		} else {
			psCmd := `$fs=[IO.File]::OpenRead('` + winTmp + `'); $fs.CopyTo([Console]::OpenStandardOutput()); $fs.Close(); Remove-Item -Force '` + winTmp + `' -ErrorAction SilentlyContinue`
			ctxPull, cancelPull := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancelPull()
			cmd := exec.CommandContext(ctxPull, "/usr/local/bin/prlctl", "exec", vmName, "powershell", "-NoProfile", "-Command", psCmd)
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				return nil, err
			}
			if err := cmd.Start(); err != nil {
				return nil, err
			}
			var reader io.Reader = stdout
			var gz *gzip.Reader
			if !strings.HasSuffix(strings.ToLower(outPath), ".gz") {
				gz, err = gzip.NewReader(stdout)
				if err != nil {
					_ = cmd.Wait()
					return nil, err
				}
				reader = gz
			}
			f, err := os.Create(tmpLocal)
			if err != nil {
				_ = cmd.Wait()
				return nil, err
			}
			var copyErr error
			n, copyErr = io.Copy(f, reader)
			if gz != nil {
				_ = gz.Close()
			}
			closeErr := f.Close()
			waitErr := cmd.Wait()
			if copyErr != nil {
				_ = os.Remove(tmpLocal)
				return nil, copyErr
			}
			if closeErr != nil {
				_ = os.Remove(tmpLocal)
				return nil, closeErr
			}
			if waitErr != nil {
				_ = os.Remove(tmpLocal)
				return nil, waitErr
			}
		}
		// If new post-close capture truncated early morning (>09:15:05 due to 1.6M TDX cap) and outPath already holds a contiguous/overlapping morning snapshot, stitch them losslessly!
		if strings.HasSuffix(strings.ToLower(outPath), ".gz") && saveRes.FirstTime > "09:15:05" {
			if amFirst, amLast, amRows, ok := inspectGzipL2TimeSpan(outPath); ok && amRows > 0 && amFirst < saveRes.FirstTime && amLast >= saveRes.FirstTime {
				mRows, mFirst, mLast, mBytes, mErr := stitchMorningAndAfternoonL2(outPath, tmpLocal, outPath)
				_ = os.Remove(tmpLocal)
				if mErr == nil {
					fmt.Printf("   🔗 已无损拼接午盘早段 (%s 起) + 收盘段 (%s 起) -> 合计 %d 笔 (%s~%s)\n",
						amFirst, saveRes.FirstTime, mRows, mFirst, mLast)
					return &l2ExportStats{
						Stock:      saveRes.Stock,
						TotalInMem: saveRes.TotalInMem,
						Written:    mRows,
						FirstTime:  mFirst,
						LastTime:   mLast,
						FirstSeq:   saveRes.FirstSeq,
						LastSeq:    saveRes.LastSeq,
						Bytes:      mBytes,
						ScanMs:     saveRes.ScanMs,
						WriteMs:    saveRes.WriteMs,
					}, nil
				}
			}
		}

		if err := os.Rename(tmpLocal, outPath); err != nil {
			_ = os.Remove(tmpLocal)
			return nil, err
		}
		return &l2ExportStats{
			Stock:      saveRes.Stock,
			TotalInMem: saveRes.TotalInMem,
			Written:    saveRes.Written,
			FirstTime:  saveRes.FirstTime,
			LastTime:   saveRes.LastTime,
			FirstSeq:   saveRes.FirstSeq,
			LastSeq:    saveRes.LastSeq,
			Bytes:      n,
			ScanMs:     saveRes.ScanMs,
			WriteMs:    saveRes.WriteMs,
		}, nil
	}

	// Fallback direct HTTP
	endpoint := c.BaseURL + "/data/l2-orders?" + qCopy.Encode()
	req, err := http.NewRequest("GET", endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	wantGz := strings.HasSuffix(strings.ToLower(outPath), ".gz")
	isGzResp := strings.Contains(strings.ToLower(resp.Header.Get("Content-Encoding")), "gzip")
	var reader io.Reader = resp.Body
	if !wantGz && isGzResp {
		gz, err := gzip.NewReader(resp.Body)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		reader = gz
	}
	f, err := os.Create(tmpLocal)
	if err != nil {
		return nil, err
	}
	var dst io.Writer = f
	var gzw *gzip.Writer
	if wantGz && !isGzResp {
		gzw, _ = gzip.NewWriterLevel(f, gzip.BestSpeed)
		dst = gzw
	}
	n, err := io.Copy(dst, reader)
	var gzCloseErr error
	if gzw != nil {
		gzCloseErr = gzw.Close()
	}
	closeErr := f.Close()
	if err != nil || gzCloseErr != nil || closeErr != nil {
		_ = os.Remove(tmpLocal)
		if err != nil {
			return nil, err
		}
		if gzCloseErr != nil {
			return nil, gzCloseErr
		}
		return nil, closeErr
	}
	if st, stErr := os.Stat(tmpLocal); stErr == nil {
		n = st.Size()
	}
	if err := os.Rename(tmpLocal, outPath); err != nil {
		_ = os.Remove(tmpLocal)
		return nil, err
	}
	tot, _ := strconv.Atoi(resp.Header.Get("X-Tdx-Total"))
	scanMs, _ := strconv.ParseInt(resp.Header.Get("X-Tdx-Scan-Ms"), 10, 64)
	ft, lt := "", ""
	written := tot
	if wantGz {
		if f0, l0, cnt, ok := inspectGzipL2TimeSpan(outPath); ok {
			ft, lt, written = f0, l0, cnt
		}
	}
	return &l2ExportStats{
		Stock:      resp.Header.Get("X-Tdx-Stock"),
		TotalInMem: tot,
		Written:    written,
		FirstTime:  ft,
		LastTime:   lt,
		Bytes:      n,
		ScanMs:     scanMs,
	}, nil
}

type l2MemSig struct {
	Valid    bool
	FirstSeq uint32
	LastSeq  uint32
	FirstP   int
	Count    int
}

func peekL2Signature(c *Client, openTab bool) l2MemSig {
	return peekL2SignatureFiltered(c, openTab, 0, 0, "")
}

func peekL2SignatureFiltered(c *Client, openTab bool, minP, maxP float64, excludeSeqCSV string) l2MemSig {
	qp := url.Values{}
	qp.Set("format", "json")
	qp.Set("autoload", "0")
	qp.Set("limit", "1")
	if openTab {
		qp.Set("open_tab", "1")
	}
	if minP > 0 {
		qp.Set("min_p", fmt.Sprintf("%.4f", minP))
	}
	if maxP > 0 {
		qp.Set("max_p", fmt.Sprintf("%.4f", maxP))
	}
	if excludeSeqCSV != "" {
		qp.Set("exclude_seq", excludeSeqCSV)
	}
	raw, err := c.getBytes("/data/l2-orders?" + qp.Encode())
	if err != nil {
		return l2MemSig{}
	}
	var res L2SummaryResp
	if err := json.Unmarshal(raw, &res); err != nil || !res.OK || len(res.Orders) == 0 {
		return l2MemSig{}
	}
	fSeq := res.FirstSeq
	if fSeq == 0 {
		fSeq = res.Orders[0].Seq
	}
	return l2MemSig{
		Valid:    true,
		FirstSeq: fSeq,
		LastSeq:  res.LastSeq,
		FirstP:   int(math.Round(res.Orders[0].Price * 1000)),
		Count:    res.TotalInMem,
	}
}

// inspectTradesPriceBand reads pre_close and [minPrice, maxPrice] from an archived _trades.csv.gz
// so scanTdxL2OrdersFiltered can reject freed C++ heap ghost buffers from differently-priced stocks.
func inspectTradesPriceBand(tradesGzPath, tdxKey, stockName string) (minP, maxP float64) {
	if strings.HasPrefix(stockName, "N") || strings.HasPrefix(stockName, "C") {
		return 0, 0 // Uncapped early-day IPO
	}
	f, err := os.Open(tradesGzPath)
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return 0, 0
	}
	defer gz.Close()
	sc := bufio.NewScanner(gz)
	if !sc.Scan() { // header
		return 0, 0
	}
	var preClose, loP, hiP float64
	for sc.Scan() {
		parts := strings.Split(sc.Text(), ",")
		if len(parts) < 9 {
			continue
		}
		if p, err := strconv.ParseFloat(parts[2], 64); err == nil && p > 0 {
			if loP == 0 || p < loP {
				loP = p
			}
			if p > hiP {
				hiP = p
			}
		}
		if preClose == 0 {
			if pc, err := strconv.ParseFloat(parts[8], 64); err == nil && pc > 0 {
				preClose = pc
			}
		}
	}
	if preClose <= 0 && loP <= 0 {
		return 0, 0
	}
	pct := 0.125
	if len(tdxKey) == 7 {
		pfx, code := tdxKey[:1], tdxKey[1:]
		switch {
		case pfx == "2":
			pct = 0.325
		case strings.HasPrefix(code, "300") || strings.HasPrefix(code, "301") || strings.HasPrefix(code, "688") || isETFCode(pfx, code):
			pct = 0.225
		}
	}
	if preClose > 0 {
		minP = preClose * (1.0 - pct)
		maxP = preClose * (1.0 + pct)
	}
	if loP > 0 && (minP == 0 || loP*0.97 < minP) {
		minP = loP * 0.97
	}
	if hiP > 0 && hiP*1.03 > maxP {
		maxP = hiP * 1.03
	}
	return minP, maxP
}

type batchTarget struct {
	Key  string
	Code string
	Name string
	Kind string // "股票" | "ETF"
}

type emFenShiResp struct {
	Data *struct {
		Total int     `json:"tc"`
		CP    int64   `json:"cp"`
		Rows  []struct {
			T  int     `json:"t"`
			P  int64   `json:"p"`
			V  float64 `json:"v"`
			BS int     `json:"bs"`
		} `json:"data"`
	} `json:"data"`
}

// archiveCompanionTradesGzip fetches full-day (09:15~15:30) tick executions (外盘B / 内盘S / 竞价N + 精确昨收)
// and writes <YYYYMMDD>_<stock>_trades.csv.gz alongside the L2 order archive.
func archiveCompanionTradesGzip(tdxKey, outTradesGzPath string) (written int, turnoverYi float64, err error) {
	if len(tdxKey) != 7 {
		return 0, 0, fmt.Errorf("invalid 7-char key: %s", tdxKey)
	}
	emMkt := "0"
	if tdxKey[0] == '1' {
		emMkt = "1"
	}
	code := tdxKey[1:]
	hc := &http.Client{Timeout: 15 * time.Second}

	type rawTick struct {
		T  int
		P  int64
		V  float64
		BS int
	}
	var all []rawTick
	var cpRaw int64
	for page := 0; page < 5; page++ {
		u := fmt.Sprintf("https://push2ex.eastmoney.com/getStockFenShi?pagesize=6000&ut=7eea3edcaed734bea9cbfc24409ed989&dpt=wzfscj&pageindex=%d&id=%s&sort=1&ft=1&code=%s&market=%s",
			page, code, code, emMkt)
		req, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			return 0, 0, err
		}
		req.Header.Set("User-Agent", "Mozilla/5.0")
		resp, err := hc.Do(req)
		if err != nil {
			return 0, 0, err
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return 0, 0, err
		}
		var parsed emFenShiResp
		if err := json.Unmarshal(body, &parsed); err != nil || parsed.Data == nil {
			break
		}
		cpRaw = parsed.Data.CP
		if len(parsed.Data.Rows) == 0 {
			break
		}
		for _, r := range parsed.Data.Rows {
			all = append(all, rawTick{T: r.T, P: r.P, V: r.V, BS: r.BS})
		}
		if len(all) >= parsed.Data.Total {
			break
		}
	}
	if len(all) == 0 {
		return 0, 0, fmt.Errorf("empty tick trades for %s", code)
	}

	tmp := outTradesGzPath + ".tmp"
	_ = os.MkdirAll(filepath.Dir(outTradesGzPath), 0755)
	f, err := os.Create(tmp)
	if err != nil {
		return 0, 0, err
	}
	gz, _ := gzip.NewWriterLevel(f, gzip.BestSpeed)
	bw := bufio.NewWriterSize(gz, 256*1024)
	_, _ = bw.WriteString("idx,time,price,vol_hands,odd_shares,total_shares,bs_flag,phase,pre_close\n")

	preStr := fmtL2Price(float64(cpRaw) / 1000.0)
	var totAmt float64
	for i, r := range all {
		hh := r.T / 10000
		mm := (r.T / 100) % 100
		ss := r.T % 100
		tStr := fmt.Sprintf("%02d:%02d:%02d", hh, mm, ss)
		pVal := float64(r.P) / 1000.0
		pStr := fmtL2Price(pVal)
		totSh := int64(math.Round(r.V * 100.0))
		hands := totSh / 100
		odd := totSh % 100
		bsFlag := "N"
		if r.BS == 2 {
			bsFlag = "B"
		} else if r.BS == 1 {
			bsFlag = "S"
		}
		phase := "continuous"
		switch {
		case r.T < 92500:
			phase = "pre_auction"
		case r.T < 93000:
			phase = "open_auction"
		case r.T >= 145700 && r.T <= 150010:
			phase = "close_auction"
		case r.T > 150010:
			phase = "after_hours"
		}
		if phase == "open_auction" || phase == "continuous" || phase == "close_auction" {
			totAmt += pVal * float64(totSh)
		}
		fmt.Fprintf(bw, "%d,%s,%s,%d,%d,%d,%s,%s,%s\n",
			i, tStr, pStr, hands, odd, totSh, bsFlag, phase, preStr)
		written++
	}
	_ = bw.Flush()
	_ = gz.Close()
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return 0, 0, err
	}
	if err := os.Rename(tmp, outTradesGzPath); err != nil {
		_ = os.Remove(tmp)
		return 0, 0, err
	}
	return written, totAmt / 1e8, nil
}

func classifyWatchlistKey(key string) string {
	if len(key) != 7 {
		return ""
	}
	pfx, code := key[:1], key[1:]
	if isETFCode(pfx, code) {
		return "ETF"
	}
	if isAShareCode(pfx, code) {
		return "股票"
	}
	return "" // Index / Bond -> skipped
}

func runBatchL2Archive(c *Client, httpClient *http.Client, targets []batchTarget, dateStr string, force, dryRun, withBook bool, ticksMode string) error {
	cacheDir := l2CacheDir()
	fmt.Printf("[L2 批量归档] 交易日=%s | 目标目录=%s | 待检标的=%d 只 | 十档队列=%v | 逐笔成交=%s\n",
		dateStr, cacheDir, len(targets), withBook, ticksMode)

	if dryRun {
		var existCnt, pendCnt int
		for i, t := range targets {
			safe := sanitizeStockFilename(t.Name)
			if safe == "" {
				safe = t.Code
			}
			fname := fmt.Sprintf("%s_%s.csv.gz", dateStr, safe)
			full := filepath.Join(cacheDir, fname)
			bookFull := filepath.Join(cacheDir, fmt.Sprintf("%s_%s_book.csv.gz", dateStr, safe))
			ticksFull := filepath.Join(cacheDir, fmt.Sprintf("%s_%s_ticks.csv.gz", dateStr, safe))
			hasBook := false
			if stB, errB := os.Stat(bookFull); errB == nil && stB.Size() > 512 {
				hasBook = true
			}
			hasTicks := false
			if stK, errK := os.Stat(ticksFull); errK == nil && stK.Size() > 512 {
				hasTicks = true
			}
			isETF := t.Kind == "ETF" || (len(t.Key) == 7 && isETFCode(t.Key[:1], t.Key[1:]))
			wantBook := withBook && !isETF
			wantTicks := shouldArchiveTicks(ticksMode, t.Key)
			tags := ""
			if hasBook {
				tags += " +十档队列"
			} else if wantBook {
				tags += " [待补队列]"
			}
			if hasTicks {
				tags += " +逐笔成交"
			} else if wantTicks {
				tags += " [待补逐笔成交]"
			}
			if st, err := os.Stat(full); err == nil && st.Size() > 20*1024 && !force && (!wantBook || hasBook) && (!wantTicks || hasTicks) {
				firstT, lastT, rowCnt, spanOK := inspectGzipL2TimeSpan(full)
				fullMorning := !spanOK || firstT <= "09:35:00" || rowCnt >= 1400000
				if fullMorning && (!spanOK || lastT >= "14:57:00") {
					existCnt++
					fmt.Printf("  [%02d/%02d] ✅ 已归档 %-6s %-10s [%s] -> %s (%.2f MB%s)\n",
						i+1, len(targets), t.Code, t.Name, t.Kind, fname, float64(st.Size())/(1024*1024), tags)
					continue
				}
			}
			pendCnt++
			fmt.Printf("  [%02d/%02d] ⏳ 待拉取 %-6s %-10s [%s] -> %s%s\n",
				i+1, len(targets), t.Code, t.Name, t.Kind, fname, tags)
		}
		fmt.Printf("[预览汇总] 已完整归档=%d 只 | 待拉取/补齐=%d 只\n", existCnt, pendCnt)
		return nil
	}

	tStart := time.Now()
	var okCnt, skipCnt, failCnt int

	type pendingBookJob struct {
		Idx      int
		Target   batchTarget
		BookPath string
	}
	var bookQueue []pendingBookJob
	ghostSeqSet := map[uint32]bool{}
	addGhostSeq := func(s uint32) {
		if s > 0 {
			ghostSeqSet[s] = true
		}
	}
	buildExcludeSeqCSV := func(extra ...uint32) string {
		var parts []string
		seen := map[uint32]bool{}
		for s := range ghostSeqSet {
			seen[s] = true
			parts = append(parts, strconv.FormatUint(uint64(s), 10))
		}
		for _, s := range extra {
			if s > 0 && !seen[s] {
				seen[s] = true
				parts = append(parts, strconv.FormatUint(uint64(s), 10))
			}
		}
		return strings.Join(parts, ",")
	}

	// Pass 1: Archive all stocks' core L2 orders (.csv.gz), 3s trades (_trades.csv.gz), and SSE single ticks (_ticks.csv.gz)
	// strictly inside normal intraday ("min") view WITHOUT clicking 超盘, preventing slow zst_cache/*.img downloads
	// from occupying Tongdaxin's L2 socket or switching into super_min mid-batch.
	for i, t := range targets {
		safe := sanitizeStockFilename(t.Name)
		if safe == "" {
			safe = t.Code
		}
		fname := fmt.Sprintf("%s_%s.csv.gz", dateStr, safe)
		outPath := filepath.Join(cacheDir, fname)
		tradesFname := fmt.Sprintf("%s_%s_trades.csv.gz", dateStr, safe)
		tradesPath := filepath.Join(cacheDir, tradesFname)
		bookPath := filepath.Join(cacheDir, fmt.Sprintf("%s_%s_book.csv.gz", dateStr, safe))
		ticksPath := filepath.Join(cacheDir, fmt.Sprintf("%s_%s_ticks.csv.gz", dateStr, safe))
		isETF := t.Kind == "ETF" || (len(t.Key) == 7 && isETFCode(t.Key[:1], t.Key[1:]))
		wantBook := withBook && !isETF
		wantTicks := shouldArchiveTicks(ticksMode, t.Key)
		now := time.Now()
		isPostClose := dateStr != now.Format("20060102") || now.Hour() >= 15

		ensureTrades := func() string {
			if !force {
				if stT, errT := os.Stat(tradesPath); errT == nil && stT.Size() > 512 {
					_, lastTrT, _, trOK := inspectGzipL2TimeSpan(tradesPath)
					if !isPostClose || !trOK || lastTrT >= "14:57:00" {
						return "+分笔"
					}
				}
			}
			if nTr, amtYi, errT := archiveCompanionTradesGzip(t.Key, tradesPath); errT == nil {
				return fmt.Sprintf("+分笔%d条/%.2f亿", nTr, amtYi)
			}
			return ""
		}

		queueBookIfNeeded := func() string {
			if !wantBook {
				return ""
			}
			if !force {
				if stB, errB := os.Stat(bookPath); errB == nil && stB.Size() > 512 {
					return " +十档队列"
				}
			}
			bookQueue = append(bookQueue, pendingBookJob{Idx: i, Target: t, BookPath: bookPath})
			return " [队列阶段2]"
		}

		ensureTicks := func(alreadySwitched bool, prevTickSeq uint32, bandMinP, bandMaxP float64) string {
			if !wantTicks {
				return ""
			}
			if !force {
				if stK, errK := os.Stat(ticksPath); errK == nil && stK.Size() > 512 {
					_, lastTkT, _, tkOK := inspectGzipL2TimeSpan(ticksPath)
					if !isPostClose || !tkOK || lastTkT >= "14:57:00" {
						return " +逐笔成交"
					}
				}
			}
			if !alreadySwitched {
				stCur, _ := c.Status()
				if stCur == nil || strings.TrimSpace(stCur.Stock) != t.Name || stCur.ChartType != "min" {
					prevTickSeq = peekL2TickFirstBuySeq(c)
					if err := c.SwitchMin(t.Key); err == nil {
						time.Sleep(700 * time.Millisecond)
					}
				}
			}
			nTk, ftTk, ltTk, szTk, errK := archiveCompanionTicksGzip(c, httpClient, bandMinP, bandMaxP, prevTickSeq, ticksPath)
			if errK == nil {
				return fmt.Sprintf(" +逐笔成交%d笔(%s~%s,%.2fMB)", nTk, ftTk, ltTk, float64(szTk)/(1024*1024))
			}
			fmt.Printf("   ⚠️ %s 逐笔成交归档失败: %v\n", t.Name, errK)
			return ""
		}

		if !force {
			if st, err := os.Stat(outPath); err == nil && st.Size() > 20*1024 {
				firstT, lastT, rowCnt, spanOK := inspectGzipL2TimeSpan(outPath)
				isLunchWindow := dateStr == now.Format("20060102") && (now.Hour() < 13 || (now.Hour() == 13 && now.Minute() < 5))
				fullMorning := !spanOK || firstT <= "09:35:00" || rowCnt >= 1400000
				if fullMorning && (!spanOK || lastT >= "14:57:00" || (isLunchWindow && lastT >= "11:29:00")) {
					prevTickSeq := peekL2TickFirstBuySeq(c)
					stBefore, _ := c.Status()
					alreadyOn := stBefore != nil && t.Name != "" && strings.TrimSpace(stBefore.Stock) == t.Name && stBefore.ChartType == "min"
					trNote := ensureTrades()
					bMinP, bMaxP := inspectTradesPriceBand(tradesPath, t.Key, t.Name)
					bkNote := queueBookIfNeeded()
					tkNote := ensureTicks(alreadyOn, func() uint32 {
						if alreadyOn {
							return 0
						}
						return prevTickSeq
					}(), bMinP, bMaxP)
					skipCnt++
					fmt.Printf("[%02d/%02d] ⏭️  委托已归档 %s %-10s (%s, %s~%s, %.2f MB %s%s%s)\n",
						i+1, len(targets), t.Code, t.Name, fname, firstT, lastT, float64(st.Size())/(1024*1024), trNote, bkNote, tkNote)
					continue
				}
				fmt.Printf("[%02d/%02d] 🔄 检测到盘中/残缺快照 %s %-10s (%s~%s, %d笔)，拉取全量并按需拼接...\n",
					i+1, len(targets), t.Code, t.Name, firstT, lastT, rowCnt)
			}
		}

		tItem := time.Now()
		// Fetch Eastmoney 3s trades first (0.3s pure HTTP) so we know exact today price band [bandMinP, bandMaxP]
		// to filter out unzeroed freed C++ heap ghost buffers in TdxW.exe memory!
		trNote := ensureTrades()
		bandMinP, bandMaxP := inspectTradesPriceBand(tradesPath, t.Key, t.Name)

		stBefore, _ := c.Status()
		alreadyOnTarget := stBefore != nil && t.Name != "" && strings.TrimSpace(stBefore.Stock) == t.Name && stBefore.ChartType == "min"
		prevSig := peekL2Signature(c, false)
		prevTickSeq := uint32(0)
		exclCSV := buildExcludeSeqCSV()
		if !alreadyOnTarget {
			addGhostSeq(prevSig.FirstSeq)
			addGhostSeq(prevSig.LastSeq)
			exclCSV = buildExcludeSeqCSV(prevSig.FirstSeq, prevSig.LastSeq)
			prevTickSeq = peekL2TickFirstBuySeq(c)
		}

		if !alreadyOnTarget {
			if err := c.SwitchMin(t.Key); err != nil {
				failCnt++
				fmt.Printf("[%02d/%02d] ❌ 切股失败 %s %s: %v\n", i+1, len(targets), t.Code, t.Name, err)
				continue
			}
			// Wait for window title + fresh L2 tail buffer in memory (filtered by bandMinP..bandMaxP & exclude_seq)
			fresh := false
			openedTab := false
			for waitStep := 0; waitStep < 14; waitStep++ {
				time.Sleep(450 * time.Millisecond)
				stNow, err := c.Status()
				if err != nil || strings.TrimSpace(stNow.Stock) == "" {
					continue
				}
				if stBefore != nil && stNow.Stock == stBefore.Stock && t.Name != stBefore.Stock {
					continue
				}
				sig := peekL2SignatureFiltered(c, false, bandMinP, bandMaxP, exclCSV)
				if sig.Valid && (!prevSig.Valid || sig.FirstSeq != prevSig.FirstSeq || sig.FirstP != prevSig.FirstP) {
					fresh = true
					break
				}
				if waitStep >= 4 && !openedTab {
					openedTab = true
					sig2 := peekL2SignatureFiltered(c, true, bandMinP, bandMaxP, exclCSV)
					if sig2.Valid && (!prevSig.Valid || sig2.FirstSeq != prevSig.FirstSeq || sig2.FirstP != prevSig.FirstP) {
						fresh = true
						break
					}
				}
			}
			if !fresh {
				failCnt++
				fmt.Printf("[%02d/%02d] ⚠️  跳过 %s %s: 切股后未检测到新的逐笔委托数据（可能停牌或无成交）\n",
					i+1, len(targets), t.Code, t.Name)
				continue
			}
		}

		// Update actual display name from Tongdaxin title if LoadSymbols missed a newly listed name
		if stCur, err := c.Status(); err == nil && strings.TrimSpace(stCur.Stock) != "" && t.Name == "" {
			t.Name = strings.TrimSpace(stCur.Stock)
			safe = sanitizeStockFilename(t.Name)
			fname = fmt.Sprintf("%s_%s.csv.gz", dateStr, safe)
			outPath = filepath.Join(cacheDir, fname)
			tradesFname = fmt.Sprintf("%s_%s_trades.csv.gz", dateStr, safe)
			tradesPath = filepath.Join(cacheDir, tradesFname)
			bookPath = filepath.Join(cacheDir, fmt.Sprintf("%s_%s_book.csv.gz", dateStr, safe))
			ticksPath = filepath.Join(cacheDir, fmt.Sprintf("%s_%s_ticks.csv.gz", dateStr, safe))
		}

		q := url.Values{}
		q.Set("autoload", "1")
		if bandMinP > 0 {
			q.Set("min_p", fmt.Sprintf("%.4f", bandMinP))
		}
		if bandMaxP > 0 {
			q.Set("max_p", fmt.Sprintf("%.4f", bandMaxP))
		}
		if exclCSV != "" {
			q.Set("exclude_seq", exclCSV)
		}
		stats, err := exportCurrentStockL2(c, httpClient, outPath, q)
		if err != nil {
			failCnt++
			fmt.Printf("[%02d/%02d] ❌ 导出失败 %s %s: %v\n", i+1, len(targets), t.Code, t.Name, err)
			continue
		}
		addGhostSeq(stats.FirstSeq)
		addGhostSeq(stats.LastSeq)
		tkNote := ensureTicks(true, prevTickSeq, bandMinP, bandMaxP)
		bkNote := queueBookIfNeeded()
		okCnt++
		spanStr := ""
		if stats.FirstTime != "" && stats.LastTime != "" {
			spanStr = fmt.Sprintf("%s~%s, ", stats.FirstTime, stats.LastTime)
		}
		fmt.Printf("[%02d/%02d] ✅ %s %-10s -> %s (%d 笔, %s%.2f MB %s%s%s, 耗时 %v)\n",
			i+1, len(targets), t.Code, t.Name, fname, stats.Written, spanStr,
			float64(stats.Bytes)/(1024*1024), trNote, tkNote, bkNote, time.Since(tItem).Round(100*time.Millisecond))
	}

	// Pass 2: Dedicated 超盘回放 10-level book + top-50 queue pass after all core L2 orders/ticks are safely saved
	var bookOk, bookFail int
	if len(bookQueue) > 0 {
		fmt.Printf("\n[阶段2: 十档队列超盘回放] 待提取=%d 只 (独立阶段，避免阻塞逐笔委托连接)...\n", len(bookQueue))
		for j, job := range bookQueue {
			t0 := time.Now()
			nBk, _, _, szBk, errB := archiveCompanionBookGzip(c, httpClient, job.Target.Key, dateStr, job.BookPath)
			if errB == nil {
				bookOk++
				fmt.Printf("  [队列 %02d/%02d] ✅ %s %-10s -> +十档队列 %d 帧 (%.0f KB, 耗时 %v)\n",
					j+1, len(bookQueue), job.Target.Code, job.Target.Name, nBk, float64(szBk)/1024.0, time.Since(t0).Round(100*time.Millisecond))
			} else {
				bookFail++
				fmt.Printf("  [队列 %02d/%02d] ⚠️  %s %-10s 十档队列跳过: %v\n",
					j+1, len(bookQueue), job.Target.Code, job.Target.Name, errB)
			}
		}
		// Restore normal min view + L2 order tab for interactive viewing
		if len(targets) > 0 {
			_ = c.SwitchMin(targets[0].Key)
			_ = peekL2Signature(c, true)
		}
	}

	fmt.Printf("\n[批量归档完成] 新归档委托=%d | 委托已存在(含增量补表)=%d | 失败/无数据=%d | 十档队列=%d/%d | 总耗时=%v\n",
		okCnt, skipCnt, failCnt, bookOk, len(bookQueue), time.Since(tStart).Round(time.Second))
	return nil
}

func cmdL2(c *Client, args []string) error {
	fs := flag.NewFlagSet("l2", flag.ContinueOnError)
	outPath := fs.String("out", "", "导出完整 CSV 文件路径（如 /tmp/000158_l2.csv）")
	archive := fs.Bool("archive", false, "自动触发通达信加载全天并直接归档到云盘缓存目录 (.csv.gz)")
	zxg := fs.Bool("zxg", false, "一键批量归档【自选股第一页】全部股票与 ETF（自动剔除指数）")
	zxgRows := fs.Int("zxg-rows", 35, "--zxg 时读取自选股前 N 行（第一页默认 35 行）")
	dateFlag := fs.String("date", "", "归档日期前缀 YYYYMMDD（默认自动取最近完结交易日）")
	force := fs.Bool("force", false, "批量归档时强制覆盖当日已存在的 .csv.gz")
	dryRun := fs.Bool("dry-run", false, "仅预览 --zxg 待归档清单与云盘已归档状态")
	withBook := fs.Bool("book", true, "归档时同步保存全天3秒十档盘口与买一/卖一前50笔委托队列 (_book.csv.gz)")
	ticksMode := fs.String("ticks", "sse", "归档单笔逐笔成交 (_ticks.csv.gz, 含buy_seq/sell_seq): sse=沪市默认开启 | all=沪深全开 | none=关闭")
	autoLoad := fs.Bool("autoload", true, "若通达信未翻到早盘，自动发 PageUp 拉取全天")
	serve := fs.Bool("serve", false, "启动本地 HTML 复盘页（通达信风格，支持逐笔+分时回放）")
	port := fs.Int("port", 19878, "--serve 监听端口（默认 19878）")
	noOpen := fs.Bool("no-open", false, "--serve 时不自动打开浏览器")
	start := fs.String("start", "", "起始时间 HH:MM:SS（可选）")
	end := fs.String("end", "", "截止时间 HH:MM:SS（可选）")
	limit := fs.Int("limit", 0, "最多输出条数（默认：CSV 全量，终端预览 30 条）")
	asJSON := fs.Bool("json", false, "JSON 格式输出")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *serve {
		return serveL2Viewer(c, *port, !*noOpen)
	}

	httpClient := &http.Client{Timeout: 300 * time.Second}
	dateStr := strings.TrimSpace(*dateFlag)
	if dateStr == "" {
		dateStr = latestTradingDateStr()
	}

	// Batch mode 1: --zxg (Watchlist Page 1, excluding indices, keeping stocks & ETFs)
	if *zxg {
		keys, err := c.ReadBlockKeys("zxg.blk")
		if err != nil {
			return fmt.Errorf("读取通达信自选股 zxg.blk 失败: %w", err)
		}
		maxRows := *zxgRows
		if maxRows <= 0 || maxRows > len(keys) {
			maxRows = len(keys)
		}
		pageKeys := keys[:maxRows]
		keyToName, _ := c.LoadSymbols()
		var targets []batchTarget
		var skippedIdx []string
		seen := map[string]bool{}
		for _, k := range pageKeys {
			if seen[k] {
				continue
			}
			seen[k] = true
			kind := classifyWatchlistKey(k)
			if kind == "" {
				skippedIdx = append(skippedIdx, k[1:])
				continue
			}
			targets = append(targets, batchTarget{
				Key:  k,
				Code: k[1:],
				Name: keyToName[k],
				Kind: kind,
			})
		}
		fmt.Printf("[自选股首页] 读取前 %d 行 -> 剔除指数 %d 个 (%s) -> 保留股票/ETF %d 只\n",
			maxRows, len(skippedIdx), strings.Join(skippedIdx, ","), len(targets))
		return runBatchL2Archive(c, httpClient, targets, dateStr, *force, *dryRun, *withBook, *ticksMode)
	}

	// Batch mode 2: explicit stock/ETF args passed to `tdx-cli l2 --archive 600410 159915 ...`
	if len(fs.Args()) > 0 {
		keyToName, nameToKey := c.LoadSymbols()
		var targets []batchTarget
		for _, rawArg := range fs.Args() {
			spec, err := resolveArgToSpec(rawArg, nameToKey)
			if err != nil {
				return err
			}
			kind := classifyWatchlistKey(spec.Key)
			if kind == "" {
				kind = "股票"
			}
			targets = append(targets, batchTarget{
				Key:  spec.Key,
				Code: spec.Code,
				Name: keyToName[spec.Key],
				Kind: kind,
			})
		}
		return runBatchL2Archive(c, httpClient, targets, dateStr, *force, *dryRun, *withBook, *ticksMode)
	}

	t0 := time.Now()
	q := url.Values{}
	if *autoLoad {
		q.Set("autoload", "1")
	}
	if strings.TrimSpace(*start) != "" {
		q.Set("start", strings.TrimSpace(*start))
	}
	if strings.TrimSpace(*end) != "" {
		q.Set("end", strings.TrimSpace(*end))
	}

	if *archive && strings.TrimSpace(*outPath) == "" {
		st, err := c.Status()
		stockName := "unknown"
		if err == nil && strings.TrimSpace(st.Stock) != "" {
			stockName = strings.TrimSpace(st.Stock)
		}
		safe := sanitizeStockFilename(stockName)
		*outPath = filepath.Join(l2CacheDir(), fmt.Sprintf("%s_%s.csv.gz", dateStr, safe))
	}

	// CSV export mode
	if strings.TrimSpace(*outPath) != "" {
		if *limit > 0 {
			q.Set("limit", strconv.Itoa(*limit))
		}
		stats, err := exportCurrentStockL2(c, httpClient, *outPath, q)
		if err != nil {
			return err
		}
		spanStr := ""
		if stats.FirstTime != "" && stats.LastTime != "" {
			spanStr = fmt.Sprintf(" %s~%s,", stats.FirstTime, stats.LastTime)
		}
		fmt.Printf("已导出 %s L2 逐笔委托 -> %s (%d 笔,%s %.2f MB | 扫描=%dms 写盘=%dms 总耗时=%v)\n",
			stats.Stock, *outPath, stats.Written, spanStr, float64(stats.Bytes)/(1024*1024),
			stats.ScanMs, stats.WriteMs, time.Since(t0).Round(time.Millisecond))
		return nil
	}

	// Summary / preview mode
	q.Set("format", "json")
	if *start == "" && *end == "" && *limit == 0 {
		q.Set("summary", "1")
	} else {
		lim := *limit
		if lim == 0 {
			lim = 30
		}
		q.Set("limit", strconv.Itoa(lim))
	}

	endpoint := c.BaseURL + "/data/l2-orders?" + q.Encode()
	resp, err := httpClient.Get(endpoint)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if *asJSON {
		fmt.Println(string(body))
		return nil
	}

	var res L2SummaryResp
	if err := json.Unmarshal(body, &res); err != nil {
		return fmt.Errorf("解析响应失败: %w (%s)", err, string(body))
	}
	if !res.OK {
		return fmt.Errorf("%s", res.Err)
	}
	s := res.Summary
	fmt.Printf("股票: %s | 内存地址: %s | 扫描耗时: %dms\n", res.Stock, res.MemAddr, res.ScanMs)
	fmt.Printf("时间范围: %s ~ %s | 命中笔数: %d (内存总计: %d)\n", s.FirstTime, s.LastTime, s.TotalCount, res.TotalInMem)
	fmt.Printf("  委买: %7d 笔 | %10.2f 万股 | %9.2f 亿元\n", s.BuyCount, float64(s.BuyShares)/10000.0, s.BuyAmount/1e8)
	fmt.Printf("  委卖: %7d 笔 | %10.2f 万股 | %9.2f 亿元\n", s.SellCount, float64(s.SellShares)/10000.0, s.SellAmount/1e8)
	fmt.Printf("  买撤: %7d 笔 | %10.2f 万股\n", s.BuyCancel, float64(s.BuyCancelSh)/10000.0)
	fmt.Printf("  卖撤: %7d 笔 | %10.2f 万股\n", s.SellCancel, float64(s.SellCancelSh)/10000.0)

	if len(res.Orders) > 0 {
		fmt.Printf("\n明细预览 (前 %d / %d 笔):\n", len(res.Orders), s.TotalCount)
		fmt.Printf("%-8s %-8s %8s %8s %-4s %-6s %s\n", "序号", "时间", "价格", "手数", "标志", "撤单", "交易所Seq")
		for _, o := range res.Orders {
			volStr := fmt.Sprintf("%d", o.VolHands)
			if o.OddShares > 0 {
				volStr = fmt.Sprintf("%d+%d股", o.VolHands, o.OddShares)
			}
			fmt.Printf("%-8d %-8s %8s %8s %-4s %-6s %d\n",
				o.Idx, o.Time, fmtL2Price(o.Price), volStr, o.Flag, o.CancelTag, o.Seq)
		}
	} else {
		fmt.Println("\n提示: 加 --serve 打开通达信风格 HTML 复盘页，或加 --out /tmp/l2.csv 导出全量 CSV。")
	}
	return nil
}

func l2CacheDir() string {
	if env := strings.TrimSpace(os.Getenv("TDX_L2_CACHE_DIR")); env != "" {
		_ = os.MkdirAll(env, 0755)
		return env
	}
	home, _ := os.UserHomeDir()
	gdriveRoot := filepath.Join(home, "GoogleDrive")
	if isMountPoint(gdriveRoot, home) {
		dir := filepath.Join(gdriveRoot, "AntigravityArchive", "02-Trading-and-Research", "tdx_l2_cache")
		if err := os.MkdirAll(dir, 0755); err == nil {
			return dir
		}
	}
	dir := filepath.Join(home, ".tdx_local_data", "l2_cache")
	_ = os.MkdirAll(dir, 0755)
	return dir
}

func latestTradingDateStr() string {
	now := time.Now()
	// Before 09:15 on a weekday, latest completed session is previous day
	if now.Hour() < 9 || (now.Hour() == 9 && now.Minute() < 15) {
		now = now.AddDate(0, 0, -1)
	}
	switch now.Weekday() {
	case time.Saturday:
		now = now.AddDate(0, 0, -1)
	case time.Sunday:
		now = now.AddDate(0, 0, -2)
	}
	return now.Format("20060102")
}

func saveL2CacheIfLarger(stock string, gzBytes []byte) string {
	stock = strings.TrimSpace(stock)
	if stock == "" || len(gzBytes) < 128 {
		return ""
	}
	// Sanitize filename
	safe := strings.NewReplacer("/", "_", "\\", "_", ":", "_", " ", "").Replace(stock)
	fname := fmt.Sprintf("%s_%s.csv.gz", latestTradingDateStr(), safe)
	fullPath := filepath.Join(l2CacheDir(), fname)
	// Never overwrite a larger same-day cache with a smaller partial tail capture
	if st, err := os.Stat(fullPath); err == nil && st.Size() > int64(len(gzBytes)) {
		return fname
	}
	if err := os.WriteFile(fullPath, gzBytes, 0644); err == nil {
		return fname
	}
	return ""
}

func serveL2Viewer(c *Client, port int, openBrowser bool) error {
	httpClient := &http.Client{Timeout: 300 * time.Second}
	mux := http.NewServeMux()
	radarEng := registerRadarRoutes(mux, c)
	registerCockpitRoutes(mux, c, radarEng)
	registerOMSRoutes(mux, c)
	startEmbeddedBridge(mux)
	mux.HandleFunc("/api/switch", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		key := strings.TrimSpace(r.URL.Query().Get("key"))
		if key == "" {
			code := strings.TrimSpace(r.URL.Query().Get("code"))
			_, nameToKey := c.LoadSymbols()
			if spec, err := resolveArgToSpec(code, nameToKey); err == nil {
				key = spec.Key
			}
		}
		if len(key) != 7 {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "invalid key"})
			return
		}
		if err := c.Switch(key); err != nil {
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "key": key})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(l2ViewerHTML)
	})

	// List local cached L2 files
	mux.HandleFunc("/api/cache", func(w http.ResponseWriter, r *http.Request) {
		dir := l2CacheDir()
		entries, _ := os.ReadDir(dir)
		type item struct {
			File   string  `json:"file"`
			Date   string  `json:"date"`
			Stock  string  `json:"stock"`
			SizeMB float64 `json:"size_mb"`
			MTime  string  `json:"mtime"`
		}
		var list []item
		for _, e := range entries {
			nm := e.Name()
			if e.IsDir() || !strings.HasSuffix(nm, ".csv.gz") ||
				strings.HasSuffix(nm, "_trades.csv.gz") ||
				strings.HasSuffix(nm, "_book.csv.gz") ||
				strings.HasSuffix(nm, "_ticks.csv.gz") {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			base := strings.TrimSuffix(e.Name(), ".csv.gz")
			dateStr, stockStr := "", base
			if idx := strings.IndexByte(base, '_'); idx > 0 {
				dateStr = base[:idx]
				stockStr = base[idx+1:]
			}
			list = append(list, item{
				File:   e.Name(),
				Date:   dateStr,
				Stock:  stockStr,
				SizeMB: float64(info.Size()) / (1024 * 1024),
				MTime:  info.ModTime().Format("2006-01-02 15:04:05"),
			})
		}
		sort.Slice(list, func(i, j int) bool { return list[i].MTime > list[j].MTime })
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "items": list})
	})

	// Serve a specific cached .csv.gz file
	mux.HandleFunc("/api/cache/", func(w http.ResponseWriter, r *http.Request) {
		name := filepath.Base(strings.TrimPrefix(r.URL.Path, "/api/cache/"))
		if !strings.HasSuffix(name, ".csv.gz") || strings.Contains(name, "..") {
			http.Error(w, "invalid file", http.StatusBadRequest)
			return
		}
		full := filepath.Join(l2CacheDir(), name)
		data, err := os.ReadFile(full)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		base := strings.TrimSuffix(name, ".csv.gz")
		stockStr := base
		if idx := strings.IndexByte(base, '_'); idx > 0 {
			stockStr = base[idx+1:]
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("X-Tdx-Stock", url.QueryEscape(stockStr))
		_, _ = w.Write(data)
	})

	mux.HandleFunc("/api/l2.csv", func(w http.ResponseWriter, r *http.Request) {
		vmName := findRunningWindowsVMForURL(c.BaseURL)
		if vmName != "" {
			ensureFullDayLoaded(c, httpClient, url.Values{})
			winTmp := `C:\Windows\Temp\tdx_l2_serve.csv.gz`
			endpoint := c.BaseURL + "/data/l2-orders?format=csv&autoload=0&save=" + url.QueryEscape(winTmp)
			resp, err := httpClient.Get(endpoint)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			if resp.StatusCode != 200 {
				http.Error(w, string(body), resp.StatusCode)
				return
			}
			var saveRes struct {
				OK    bool   `json:"ok"`
				Err   string `json:"err"`
				Stock string `json:"stock"`
			}
			_ = json.Unmarshal(body, &saveRes)
			if !saveRes.OK {
				http.Error(w, saveRes.Err, http.StatusNotFound)
				return
			}
			psCmd := `$fs=[IO.File]::OpenRead('` + winTmp + `'); $fs.CopyTo([Console]::OpenStandardOutput()); $fs.Close(); Remove-Item -Force '` + winTmp + `' -ErrorAction SilentlyContinue`
			cmd := exec.Command("/usr/local/bin/prlctl", "exec", vmName, "powershell", "-NoProfile", "-Command", psCmd)
			var gzBuf bytes.Buffer
			cmd.Stdout = &gzBuf
			if err := cmd.Run(); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			gzBytes := gzBuf.Bytes()
			savedName := saveL2CacheIfLarger(saveRes.Stock, gzBytes)
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("X-Tdx-Stock", url.QueryEscape(saveRes.Stock))
			if savedName != "" {
				w.Header().Set("X-Tdx-Cached", url.QueryEscape(savedName))
			}
			_, _ = w.Write(gzBytes)
			return
		}

		// Fallback direct HTTP
		req, _ := http.NewRequest("GET", c.BaseURL+"/data/l2-orders?format=csv", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		resp, err := httpClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		if ce := resp.Header.Get("Content-Encoding"); ce != "" {
			w.Header().Set("Content-Encoding", ce)
		}
		w.Header().Set("X-Tdx-Stock", url.QueryEscape(resp.Header.Get("X-Tdx-Stock")))
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})

	addr := fmt.Sprintf("127.0.0.1:%d", port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	pageURL := "http://" + addr + "/"
	fmt.Printf("L2 逐笔委托复盘页已启动: %s (Ctrl+C 退出)\n", pageURL)
	if openBrowser {
		_ = exec.Command("open", pageURL).Start()
	}
	return http.Serve(ln, mux)
}
