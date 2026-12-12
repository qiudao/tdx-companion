package main

import (
	"bytes"
	"compress/gzip"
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
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed l2_viewer.html
var l2ViewerHTML []byte

func findRunningWindowsVM() string {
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
			name := strings.Join(fields[3:], " ")
			if strings.Contains(strings.ToLower(name), "win") {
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

func ensureFullDayLoaded(c *Client, httpClient *http.Client) {
	prevTotal := 0
	for chunk := 0; chunk < 10; chunk++ {
		resp, err := httpClient.Get(c.BaseURL + "/data/l2-orders?format=json&summary=1&autoload=1")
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
		if res.TotalInMem >= 1599000 || res.TotalInMem <= prevTotal {
			return
		}
		prevTotal = res.TotalInMem
		fmt.Printf("   ↳ 回溯早盘中: 已载入 %d 笔 (当前最早 %s)...\n", res.TotalInMem, ft)
	}
}

func exportCurrentStockL2(c *Client, httpClient *http.Client, outPath string, q url.Values) (*l2ExportStats, error) {
	qCopy := url.Values{}
	for k, v := range q {
		qCopy[k] = append([]string(nil), v...)
	}
	if qCopy.Get("autoload") == "1" {
		ensureFullDayLoaded(c, httpClient)
		qCopy.Del("autoload")
	}
	qCopy.Set("format", "csv")

	tmpLocal := outPath + ".tmp"
	_ = os.MkdirAll(filepath.Dir(outPath), 0755)

	// Fast path on Parallels: save .csv.gz on Windows disk, pull via prlctl stdout (~8MB/s vs ~60KB/s VirtIO TCP)
	if vmName := findRunningWindowsVM(); vmName != "" {
		winTmp := `C:\Windows\Temp\tdx_l2_export.csv.gz`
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

		psCmd := `$fs=[IO.File]::OpenRead('` + winTmp + `'); $fs.CopyTo([Console]::OpenStandardOutput()); $fs.Close(); Remove-Item -Force '` + winTmp + `' -ErrorAction SilentlyContinue`
		cmd := exec.Command("/usr/local/bin/prlctl", "exec", vmName, "powershell", "-NoProfile", "-Command", psCmd)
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
		n, copyErr := io.Copy(f, reader)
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
	var reader io.Reader = resp.Body
	if !strings.HasSuffix(strings.ToLower(outPath), ".gz") && strings.Contains(resp.Header.Get("Content-Encoding"), "gzip") {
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
	n, err := io.Copy(f, reader)
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		_ = os.Remove(tmpLocal)
		if err != nil {
			return nil, err
		}
		return nil, closeErr
	}
	if err := os.Rename(tmpLocal, outPath); err != nil {
		_ = os.Remove(tmpLocal)
		return nil, err
	}
	tot, _ := strconv.Atoi(resp.Header.Get("X-Tdx-Total"))
	scanMs, _ := strconv.ParseInt(resp.Header.Get("X-Tdx-Scan-Ms"), 10, 64)
	return &l2ExportStats{
		Stock:      resp.Header.Get("X-Tdx-Stock"),
		TotalInMem: tot,
		Written:    tot,
		Bytes:      n,
		ScanMs:     scanMs,
	}, nil
}

type l2MemSig struct {
	Valid   bool
	FirstSeq uint32
	FirstP   int
	Count    int
}

func peekL2Signature(c *Client, openTab bool) l2MemSig {
	path := "/data/l2-orders?format=json&autoload=0&limit=1"
	if openTab {
		path += "&open_tab=1"
	}
	raw, err := c.getBytes(path)
	if err != nil {
		return l2MemSig{}
	}
	var res L2SummaryResp
	if err := json.Unmarshal(raw, &res); err != nil || !res.OK || len(res.Orders) == 0 {
		return l2MemSig{}
	}
	return l2MemSig{
		Valid:    true,
		FirstSeq: res.Orders[0].Seq,
		FirstP:   int(math.Round(res.Orders[0].Price * 1000)),
		Count:    res.TotalInMem,
	}
}

type batchTarget struct {
	Key  string
	Code string
	Name string
	Kind string // "股票" | "ETF"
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

func runBatchL2Archive(c *Client, httpClient *http.Client, targets []batchTarget, dateStr string, force, dryRun bool) error {
	cacheDir := l2CacheDir()
	fmt.Printf("[L2 批量归档] 交易日=%s | 目标目录=%s | 待检标的=%d 只\n", dateStr, cacheDir, len(targets))

	if dryRun {
		var existCnt, pendCnt int
		for i, t := range targets {
			safe := sanitizeStockFilename(t.Name)
			if safe == "" {
				safe = t.Code
			}
			fname := fmt.Sprintf("%s_%s.csv.gz", dateStr, safe)
			full := filepath.Join(cacheDir, fname)
			if st, err := os.Stat(full); err == nil && st.Size() > 20*1024 && !force {
				existCnt++
				fmt.Printf("  [%02d/%02d] ✅ 已归档 %-6s %-10s [%s] -> %s (%.2f MB)\n",
					i+1, len(targets), t.Code, t.Name, t.Kind, fname, float64(st.Size())/(1024*1024))
			} else {
				pendCnt++
				fmt.Printf("  [%02d/%02d] ⏳ 待拉取 %-6s %-10s [%s] -> %s\n",
					i+1, len(targets), t.Code, t.Name, t.Kind, fname)
			}
		}
		fmt.Printf("[预览汇总] 已归档=%d 只 | 待拉取=%d 只\n", existCnt, pendCnt)
		return nil
	}

	tStart := time.Now()
	var okCnt, skipCnt, failCnt int

	for i, t := range targets {
		safe := sanitizeStockFilename(t.Name)
		if safe == "" {
			safe = t.Code
		}
		fname := fmt.Sprintf("%s_%s.csv.gz", dateStr, safe)
		outPath := filepath.Join(cacheDir, fname)

		if !force {
			if st, err := os.Stat(outPath); err == nil && st.Size() > 20*1024 {
				skipCnt++
				fmt.Printf("[%02d/%02d] ⏭️  跳过已归档 %s %-10s (%s, %.2f MB)\n",
					i+1, len(targets), t.Code, t.Name, fname, float64(st.Size())/(1024*1024))
				continue
			}
		}

		tItem := time.Now()
		stBefore, _ := c.Status()
		alreadyOnTarget := stBefore != nil && t.Name != "" && strings.TrimSpace(stBefore.Stock) == t.Name
		prevSig := peekL2Signature(c, false)

		if !alreadyOnTarget {
			if err := c.Switch(t.Key); err != nil {
				failCnt++
				fmt.Printf("[%02d/%02d] ❌ 切股失败 %s %s: %v\n", i+1, len(targets), t.Code, t.Name, err)
				continue
			}
			// Wait for window title + fresh L2 tail buffer in memory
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
				sig := peekL2Signature(c, false)
				if sig.Valid && (!prevSig.Valid || sig.FirstSeq != prevSig.FirstSeq || sig.FirstP != prevSig.FirstP) {
					fresh = true
					break
				}
				if waitStep >= 4 && !openedTab {
					openedTab = true
					sig2 := peekL2Signature(c, true)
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
		}

		q := url.Values{}
		q.Set("autoload", "1")
		stats, err := exportCurrentStockL2(c, httpClient, outPath, q)
		if err != nil {
			failCnt++
			fmt.Printf("[%02d/%02d] ❌ 导出失败 %s %s: %v\n", i+1, len(targets), t.Code, t.Name, err)
			continue
		}
		okCnt++
		spanStr := ""
		if stats.FirstTime != "" && stats.LastTime != "" {
			spanStr = fmt.Sprintf("%s~%s, ", stats.FirstTime, stats.LastTime)
		}
		fmt.Printf("[%02d/%02d] ✅ %s %-10s -> %s (%d 笔, %s%.2f MB, 耗时 %v)\n",
			i+1, len(targets), t.Code, t.Name, fname, stats.Written, spanStr,
			float64(stats.Bytes)/(1024*1024), time.Since(tItem).Round(100*time.Millisecond))
	}

	fmt.Printf("\n[批量归档完成] 新归档=%d | 已存在跳过=%d | 失败/无数据=%d | 总耗时=%v\n",
		okCnt, skipCnt, failCnt, time.Since(tStart).Round(time.Second))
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
		return runBatchL2Archive(c, httpClient, targets, dateStr, *force, *dryRun)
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
		return runBatchL2Archive(c, httpClient, targets, dateStr, *force || len(targets) == 1, *dryRun)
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

func isMountPoint(path, parent string) bool {
	var st1, st2 syscall.Stat_t
	if err := syscall.Stat(path, &st1); err != nil {
		return false
	}
	if err := syscall.Stat(parent, &st2); err != nil {
		return false
	}
	return st1.Dev != st2.Dev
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
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".csv.gz") {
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
		vmName := findRunningWindowsVM()
		if vmName != "" {
			ensureFullDayLoaded(c, httpClient)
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
