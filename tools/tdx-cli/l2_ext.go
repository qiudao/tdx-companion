package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type L2TickSummaryResp struct {
	OK         bool   `json:"ok"`
	Err        string `json:"err"`
	Stock      string `json:"stock"`
	Title      string `json:"title"`
	MemAddr    string `json:"mem_addr"`
	TotalInMem int    `json:"total_in_mem"`
	ScanMs     int64  `json:"scan_ms"`
	Returned   int    `json:"returned"`
	Summary    struct {
		TotalCount     int     `json:"total_count"`
		FirstTime      string  `json:"first_time"`
		LastTime       string  `json:"last_time"`
		BuyCount       int     `json:"buy_count"`
		SellCount      int     `json:"sell_count"`
		NeutralCount   int     `json:"neutral_count"`
		BuyShares      uint64  `json:"buy_shares"`
		SellShares     uint64  `json:"sell_shares"`
		NeutralShares  uint64  `json:"neutral_shares"`
		BuyAmount      float64 `json:"buy_amount"`
		SellAmount     float64 `json:"sell_amount"`
		TotalAmount    float64 `json:"total_amount"`
		UniqueBuySeqs  int     `json:"unique_buy_seqs"`
		UniqueSellSeqs int     `json:"unique_sell_seqs"`
	} `json:"summary"`
	Ticks []struct {
		Idx         int     `json:"idx"`
		Time        string  `json:"time"`
		Price       float64 `json:"price"`
		VolHands    uint32  `json:"vol_hands"`
		OddShares   uint8   `json:"odd_shares"`
		TotalShares uint64  `json:"total_shares"`
		BSFlag      string  `json:"bs_flag"`
		BuySeq      uint32  `json:"buy_seq"`
		SellSeq     uint32  `json:"sell_seq"`
	} `json:"ticks"`
}

func pullWinTempFileToLocal(vmName, winTmp, outPath string) (int64, error) {
	tmpLocal := outPath + ".tmp"
	_ = os.MkdirAll(filepath.Dir(outPath), 0755)
	psCmd := `$fs=[IO.File]::OpenRead('` + winTmp + `'); $fs.CopyTo([Console]::OpenStandardOutput()); $fs.Close(); Remove-Item -Force '` + winTmp + `' -ErrorAction SilentlyContinue`
	ctxPull, cancelPull := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancelPull()
	cmd := exec.CommandContext(ctxPull, "/usr/local/bin/prlctl", "exec", vmName, "powershell", "-NoProfile", "-Command", psCmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	f, err := os.Create(tmpLocal)
	if err != nil {
		_ = cmd.Wait()
		return 0, err
	}
	n, copyErr := io.Copy(f, stdout)
	closeErr := f.Close()
	waitErr := cmd.Wait()
	if copyErr != nil || closeErr != nil || waitErr != nil {
		_ = os.Remove(tmpLocal)
		if copyErr != nil {
			return 0, copyErr
		}
		if closeErr != nil {
			return 0, closeErr
		}
		return 0, waitErr
	}
	if err := os.Rename(tmpLocal, outPath); err != nil {
		_ = os.Remove(tmpLocal)
		return 0, err
	}
	return n, nil
}

// archiveCompanionBookGzip downloads/decodes Tongdaxin's full-day 3s 10-level order book + Top-50 Bid1/Ask1 queues
// (C:\new_tdx\T0002\zst_cache\*.img via 超盘回放) into <YYYYMMDD>_<stock>_book.csv.gz.
func archiveCompanionBookGzip(c *Client, httpClient *http.Client, tdxKey, dateStr, outBookGzPath string) (written int, limitDown, limitUp float64, bytesWritten int64, err error) {
	q := url.Values{}
	q.Set("key", tdxKey)
	q.Set("autoload", "1")
	q.Set("format", "csv")

	vmName := findRunningWindowsVMForURL(c.BaseURL)
	isLocalWin := runtime.GOOS == "windows"
	if vmName != "" || isLocalWin {
		tmpLocal := outBookGzPath + ".tmp.gz"
		_ = os.MkdirAll(filepath.Dir(outBookGzPath), 0755)
		winTmp := `C:\Windows\Temp\tdx_l2_book.csv.gz`
		if isLocalWin {
			winTmp = tmpLocal
		}
		q.Set("save", winTmp)
		resp, err := httpClient.Get(c.BaseURL + "/data/l2-book?" + q.Encode())
		if err != nil {
			return 0, 0, 0, 0, err
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return 0, 0, 0, 0, err
		}
		if resp.StatusCode != 200 {
			return 0, 0, 0, 0, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		var res struct {
			OK        bool    `json:"ok"`
			Err       string  `json:"err"`
			Date      string  `json:"date"`
			Written   int     `json:"written"`
			LimitUp   float64 `json:"limit_up"`
			LimitDown float64 `json:"limit_down"`
		}
		if err := json.Unmarshal(body, &res); err != nil {
			return 0, 0, 0, 0, err
		}
		if !res.OK {
			return 0, 0, 0, 0, fmt.Errorf("%s", res.Err)
		}
		var n int64
		if isLocalWin {
			if err := os.Rename(tmpLocal, outBookGzPath); err != nil {
				_ = os.Remove(tmpLocal)
				return 0, 0, 0, 0, err
			}
			if st, err := os.Stat(outBookGzPath); err == nil {
				n = st.Size()
			}
		} else {
			n, err = pullWinTempFileToLocal(vmName, winTmp, outBookGzPath)
			if err != nil {
				return 0, 0, 0, 0, err
			}
		}
		return res.Written, res.LimitDown, res.LimitUp, n, nil
	}

	// Fallback direct HTTP gzip
	req, err := http.NewRequest(http.MethodGet, c.BaseURL+"/data/l2-book?"+q.Encode(), nil)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		return 0, 0, 0, 0, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	tmpLocal := outBookGzPath + ".tmp"
	_ = os.MkdirAll(filepath.Dir(outBookGzPath), 0755)
	f, err := os.Create(tmpLocal)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	isGzResp := strings.Contains(strings.ToLower(resp.Header.Get("Content-Encoding")), "gzip")
	var dst io.Writer = f
	var gzw *gzip.Writer
	if !isGzResp {
		gzw, _ = gzip.NewWriterLevel(f, gzip.BestSpeed)
		dst = gzw
	}
	n, copyErr := io.Copy(dst, resp.Body)
	var gzCloseErr error
	if gzw != nil {
		gzCloseErr = gzw.Close()
	}
	closeErr := f.Close()
	if copyErr != nil || gzCloseErr != nil || closeErr != nil {
		_ = os.Remove(tmpLocal)
		if copyErr != nil {
			return 0, 0, 0, 0, copyErr
		}
		if gzCloseErr != nil {
			return 0, 0, 0, 0, gzCloseErr
		}
		return 0, 0, 0, 0, closeErr
	}
	if st, stErr := os.Stat(tmpLocal); stErr == nil {
		n = st.Size()
	}
	if err := os.Rename(tmpLocal, outBookGzPath); err != nil {
		_ = os.Remove(tmpLocal)
		return 0, 0, 0, 0, err
	}
	frames, _ := strconv.Atoi(resp.Header.Get("X-Tdx-Book-Frames"))
	if frames == 0 {
		if _, _, cnt, ok := inspectGzipL2TimeSpan(outBookGzPath); ok {
			frames = cnt
		}
	}
	return frames, 0, 0, n, nil
}

func peekL2TickFirstBuySeq(c *Client) uint32 {
	raw, err := c.getBytes("/data/l2-ticks?format=json&autoload=0&limit=1")
	if err != nil {
		return 0
	}
	var res L2TickSummaryResp
	if err := json.Unmarshal(raw, &res); err != nil || !res.OK || len(res.Ticks) == 0 {
		return 0
	}
	return res.Ticks[0].BuySeq
}

func ensureFullDayTicksLoaded(c *Client, httpClient *http.Client, minP, maxP float64, exclSeq uint32) {
	prevTotal := 0
	prevFT := ""
	for chunk := 0; chunk < 10; chunk++ {
		q := url.Values{}
		q.Set("format", "json")
		q.Set("summary", "1")
		q.Set("autoload", "1")
		if minP > 0 {
			q.Set("min_p", fmt.Sprintf("%.4f", minP))
		}
		if maxP > 0 {
			q.Set("max_p", fmt.Sprintf("%.4f", maxP))
		}
		if exclSeq > 0 {
			q.Set("exclude_seq", strconv.FormatUint(uint64(exclSeq), 10))
		}
		resp, err := httpClient.Get(c.BaseURL + "/data/l2-ticks?" + q.Encode())
		if err != nil {
			return
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 {
			return
		}
		var res L2TickSummaryResp
		if err := json.Unmarshal(body, &res); err != nil || !res.OK {
			return
		}
		ft := res.Summary.FirstTime
		if ft != "" && ft <= "09:25:05" {
			return
		}
		if res.TotalInMem >= 1599000 || res.TotalInMem <= prevTotal || (prevFT != "" && res.TotalInMem-prevTotal < 800 && ft >= prevFT) {
			return
		}
		prevTotal = res.TotalInMem
		prevFT = ft
		fmt.Printf("   ↳ 回溯逐笔成交中: 已载入 %d 笔 (当前最早 %s)...\n", res.TotalInMem, ft)
	}
}

// archiveCompanionTicksGzip scrolls Tongdaxin's 细 (#FUNC_Tick2 逐笔成交) back to 09:25:00
// and exports single-trade executions (including buy_seq & sell_seq) into <YYYYMMDD>_<stock>_ticks.csv.gz.
func archiveCompanionTicksGzip(c *Client, httpClient *http.Client, minP, maxP float64, exclSeq uint32, outTicksGzPath string) (written int, firstT, lastT string, bytesWritten int64, err error) {
	ensureFullDayTicksLoaded(c, httpClient, minP, maxP, exclSeq)

	q := url.Values{}
	q.Set("format", "csv")
	q.Set("autoload", "0")
	if minP > 0 {
		q.Set("min_p", fmt.Sprintf("%.4f", minP))
	}
	if maxP > 0 {
		q.Set("max_p", fmt.Sprintf("%.4f", maxP))
	}
	if exclSeq > 0 {
		q.Set("exclude_seq", strconv.FormatUint(uint64(exclSeq), 10))
	}

	vmName := findRunningWindowsVMForURL(c.BaseURL)
	isLocalWin := runtime.GOOS == "windows"
	if vmName != "" || isLocalWin {
		tmpLocal := outTicksGzPath + ".tmp.gz"
		_ = os.MkdirAll(filepath.Dir(outTicksGzPath), 0755)
		winTmp := `C:\Windows\Temp\tdx_l2_ticks.csv.gz`
		if isLocalWin {
			winTmp = tmpLocal
		}
		q.Set("save", winTmp)
		resp, err := httpClient.Get(c.BaseURL + "/data/l2-ticks?" + q.Encode())
		if err != nil {
			return 0, "", "", 0, err
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return 0, "", "", 0, err
		}
		if resp.StatusCode != 200 {
			return 0, "", "", 0, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		var res struct {
			OK        bool   `json:"ok"`
			Err       string `json:"err"`
			Written   int    `json:"written"`
			FirstTime string `json:"first_time"`
			LastTime  string `json:"last_time"`
		}
		if err := json.Unmarshal(body, &res); err != nil {
			return 0, "", "", 0, err
		}
		if !res.OK {
			return 0, "", "", 0, fmt.Errorf("%s", res.Err)
		}
		var n int64
		if isLocalWin {
			if err := os.Rename(tmpLocal, outTicksGzPath); err != nil {
				_ = os.Remove(tmpLocal)
				return 0, "", "", 0, err
			}
			if st, err := os.Stat(outTicksGzPath); err == nil {
				n = st.Size()
			}
		} else {
			n, err = pullWinTempFileToLocal(vmName, winTmp, outTicksGzPath)
			if err != nil {
				return 0, "", "", 0, err
			}
		}
		return res.Written, res.FirstTime, res.LastTime, n, nil
	}

	// Fallback direct HTTP streaming (e.g. remote bridge host like vold)
	req, err := http.NewRequest("GET", c.BaseURL+"/data/l2-ticks?"+q.Encode(), nil)
	if err != nil {
		return 0, "", "", 0, err
	}
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, "", "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		return 0, "", "", 0, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	tmpLocal := outTicksGzPath + ".tmp.gz"
	_ = os.MkdirAll(filepath.Dir(outTicksGzPath), 0755)
	f, err := os.Create(tmpLocal)
	if err != nil {
		return 0, "", "", 0, err
	}
	isGzResp := strings.Contains(strings.ToLower(resp.Header.Get("Content-Encoding")), "gzip")
	var dst io.Writer = f
	var gzw *gzip.Writer
	if !isGzResp {
		gzw, _ = gzip.NewWriterLevel(f, gzip.BestSpeed)
		dst = gzw
	}
	n, copyErr := io.Copy(dst, resp.Body)
	var gzCloseErr error
	if gzw != nil {
		gzCloseErr = gzw.Close()
	}
	closeErr := f.Close()
	if copyErr != nil || gzCloseErr != nil || closeErr != nil {
		_ = os.Remove(tmpLocal)
		if copyErr != nil {
			return 0, "", "", 0, copyErr
		}
		if gzCloseErr != nil {
			return 0, "", "", 0, gzCloseErr
		}
		return 0, "", "", 0, closeErr
	}
	if st, stErr := os.Stat(tmpLocal); stErr == nil {
		n = st.Size()
	}
	if err := os.Rename(tmpLocal, outTicksGzPath); err != nil {
		_ = os.Remove(tmpLocal)
		return 0, "", "", 0, err
	}
	ft, lt, cnt, _ := inspectGzipL2TimeSpan(outTicksGzPath)
	return cnt, ft, lt, n, nil
}

func shouldArchiveTicks(mode, tdxKey string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "all", "1", "true", "yes":
		return true
	case "none", "0", "false", "no":
		return false
	default: // "sse"
		return strings.HasPrefix(tdxKey, "1")
	}
}
