//go:build windows

package main

import (
	"bufio"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	"unsafe"
)

// L2Tick represents a single 20-byte #FUNC_Tick2 (逐笔成交 / 逐笔还原) execution in tdxw.exe memory.
// Binary layout (20 bytes, little-endian):
//   [0:4]   uint32  price * 10000
//   [4:8]   uint32  vol_hands
//   [8]     uint8   odd_shares (0..99)
//   [9]     uint8   bs_code (0='B' active buy, 1='S' active sell, 2='N' auction/after-hours)
//   [10:14] uint32  buy_seq (exchange buy order sequence ID)
//   [14:18] uint32  sell_seq (exchange sell order sequence ID)
//   [18:20] uint16  time_sec (seconds since 06:00:00)
type L2Tick struct {
	Idx         int     `json:"idx"`
	Time        string  `json:"time"`
	TimeSec     uint16  `json:"time_sec"`
	Price       float64 `json:"price"`
	VolHands    uint32  `json:"vol_hands"`
	OddShares   uint8   `json:"odd_shares,omitempty"`
	TotalShares uint64  `json:"total_shares"`
	BSFlag      string  `json:"bs_flag"`
	BuySeq      uint32  `json:"buy_seq"`
	SellSeq     uint32  `json:"sell_seq"`
}

type L2TickSummary struct {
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
}

func isValidL2Tick2Rec(b []byte) bool {
	if b[8] > 99 || b[9] > 7 {
		return false
	}
	p := binary.LittleEndian.Uint32(b[0:4])
	if p == 0 || p > 50000000 {
		return false
	}
	v := binary.LittleEndian.Uint32(b[4:8])
	if (v == 0 && b[8] == 0) || v > 50000000 {
		return false
	}
	buySeq := binary.LittleEndian.Uint32(b[10:14])
	sellSeq := binary.LittleEndian.Uint32(b[14:18])
	if buySeq == 0 && sellSeq == 0 {
		return false
	}
	t := binary.LittleEndian.Uint16(b[18:20])
	if t < 11700 || t > 34500 { // 09:15:00 .. 15:35:00
		return false
	}
	return true
}

func decodeTick2BS(code byte) byte {
	switch code {
	case 0:
		return 'B'
	case 1:
		return 'S'
	default:
		return 'N'
	}
}

func decodeL2TickRec(idx int, b []byte) L2Tick {
	price := float64(binary.LittleEndian.Uint32(b[0:4])) / 10000.0
	vol := binary.LittleEndian.Uint32(b[4:8])
	odd := b[8]
	bs := decodeTick2BS(b[9])
	buySeq := binary.LittleEndian.Uint32(b[10:14])
	sellSeq := binary.LittleEndian.Uint32(b[14:18])
	t := binary.LittleEndian.Uint16(b[18:20])
	return L2Tick{
		Idx:         idx,
		Time:        fmtL2Time(t),
		TimeSec:     t,
		Price:       price,
		VolHands:    vol,
		OddShares:   odd,
		TotalShares: uint64(vol)*100 + uint64(odd),
		BSFlag:      string([]byte{bs}),
		BuySeq:      buySeq,
		SellSeq:     sellSeq,
	}
}

func activateTdxXiPanel(hwnd uintptr) (listX, listY int32, ok bool) {
	if hwnd == 0 {
		return 0, 0, false
	}
	procSetForegroundWindowL2.Call(hwnd)
	time.Sleep(80 * time.Millisecond)
	for try := 0; try < 2; try++ {
		_, title := findTdxWindow()
		if detectTdxChartType(hwnd, title) == "min" {
			break
		}
		for _, c := range collectVisibleChildren(hwnd, 90) {
			if c.Class == "CFQS_SwitchEx" && c.CtrlID == 213 && c.Y < 80 && c.W >= 400 && c.W <= 800 {
				clickScreenPoint(c.X+18, c.Y+c.H/2)
				time.Sleep(450 * time.Millisecond)
				break
			}
		}
		_, title = findTdxWindow()
		if detectTdxChartType(hwnd, title) != "min" {
			for _, c := range collectVisibleChildren(hwnd, 90) {
				if c.Class == "CFQS_SwitchEx" && c.CtrlID == 218 && c.Y < 80 && c.W >= 250 && c.W <= 410 {
					clickScreenPoint(c.X+int32(float64(c.W)*0.25), c.Y+c.H/2)
					time.Sleep(450 * time.Millisecond)
					break
				}
			}
		}
	}
	for _, c := range collectVisibleChildren(hwnd, 90) {
		if c.Class == "CFQS_SwitchEx" && c.CtrlID == 194 && c.W >= 150 {
			xiX := c.X + int32(float64(c.W)*2.5/9.0)
			xiY := c.Y + c.H/2
			clickScreenPoint(xiX, xiY)
			time.Sleep(350 * time.Millisecond)
			return c.X + c.W/2, c.Y - 140, true
		}
	}
	return 0, 0, false
}

func scrollTdxXiPanelUp(hwnd uintptr, listX, listY int32, presses int) {
	if hwnd == 0 || listX <= 0 || listY <= 0 {
		return
	}
	procSetForegroundWindowL2.Call(hwnd)
	time.Sleep(60 * time.Millisecond)
	clickScreenPoint(listX, listY)
	time.Sleep(100 * time.Millisecond)
	for i := 0; i < presses; i++ {
		// VK_UP (0x26) flips pages backward inside 逐笔成交 without ever switching stocks
		procKeybdEventL2.Call(0x26, 0, 0, 0)
		time.Sleep(12 * time.Millisecond)
		procKeybdEventL2.Call(0x26, 0, 0x0002, 0)
		time.Sleep(55 * time.Millisecond)
	}
}

func scanTdxL2Ticks(hwnd uintptr, minP10k, maxP10k, excludeBuySeq uint32) ([]byte, uintptr, time.Duration, error) {
	t0 := time.Now()
	if hwnd == 0 {
		return nil, 0, 0, fmt.Errorf("tongdaxin window not found")
	}
	var pid uint32
	procGetWindowThreadProcID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if pid == 0 {
		return nil, 0, 0, fmt.Errorf("failed to get tdxw.exe pid")
	}
	h, _, err := procOpenProcessL2.Call(0x0410, 0, uintptr(pid))
	if h == 0 {
		return nil, 0, 0, fmt.Errorf("OpenProcess(%d) failed: %v", pid, err)
	}
	defer procCloseHandleL2.Call(h)

	inBand := func(b []byte) bool {
		if !isValidL2Tick2Rec(b) {
			return false
		}
		if minP10k > 0 || maxP10k > 0 {
			p := binary.LittleEndian.Uint32(b[0:4])
			if (minP10k > 0 && p < minP10k) || (maxP10k > 0 && p > maxP10k) {
				return false
			}
		}
		return true
	}

	var bestRaw []byte
	var bestAddr uintptr

	var addr uintptr
	for addr < 0x100000000 {
		var mbi l2MemoryBasicInfo
		ret, _, _ := procVirtualQueryExL2.Call(h, addr, uintptr(unsafe.Pointer(&mbi)), unsafe.Sizeof(mbi))
		if ret == 0 {
			break
		}
		next := mbi.BaseAddress + mbi.RegionSize
		if next <= addr {
			break
		}
		addr = next
		if mbi.State != 0x1000 || (mbi.Protect&0x101) != 0 || mbi.RegionSize < 4096 || mbi.RegionSize > 128*1024*1024 {
			continue
		}
		buf := make([]byte, mbi.RegionSize)
		var read uintptr
		ok, _, _ := procReadProcessMemoryL2.Call(h, mbi.BaseAddress, uintptr(unsafe.Pointer(&buf[0])), mbi.RegionSize, uintptr(unsafe.Pointer(&read)))
		if ok == 0 || read < 1024 {
			continue
		}
		buf = buf[:read]

		// Step by 400 bytes so even an initial 35-record (700-byte) tail buffer is guaranteed to hit
		for probe := 0; probe+20*12 < len(buf); probe += 400 {
			hitOff := -1
			for align := 0; align < 20; align += 2 {
				off := probe + align
				if !inBand(buf[off : off+20]) {
					continue
				}
				allOK := true
				prevT := binary.LittleEndian.Uint16(buf[off+18 : off+20])
				firstBuy := binary.LittleEndian.Uint32(buf[off+10 : off+14])
				firstSell := binary.LittleEndian.Uint32(buf[off+14 : off+18])
				seqVary := 0
				for k := 1; k < 10; k++ {
					rec := buf[off+k*20 : off+(k+1)*20]
					if !inBand(rec) {
						allOK = false
						break
					}
					curT := binary.LittleEndian.Uint16(rec[18:20])
					if curT+5 < prevT {
						allOK = false
						break
					}
					if binary.LittleEndian.Uint32(rec[10:14]) != firstBuy || binary.LittleEndian.Uint32(rec[14:18]) != firstSell {
						seqVary++
					}
					prevT = curT
				}
				if allOK && seqVary > 0 {
					hitOff = off
					break
				}
			}
			if hitOff < 0 {
				continue
			}

			start := hitOff
			for start >= 20 {
				prev := buf[start-20 : start]
				curT := binary.LittleEndian.Uint16(buf[start+18 : start+20])
				if inBand(prev) {
					prevT := binary.LittleEndian.Uint16(prev[18:20])
					if prevT > curT+10 {
						break
					}
					start -= 20
					continue
				}
				bridged := false
				for gap := 1; gap <= 30 && start >= (gap+2)*20; gap++ {
					candOff := start - (gap+1)*20
					if inBand(buf[candOff:candOff+20]) && inBand(buf[candOff-20:candOff]) {
						candT := binary.LittleEndian.Uint16(buf[candOff+18 : candOff+20])
						if candT <= curT+15 {
							start = candOff
							bridged = true
							break
						}
					}
				}
				if bridged {
					continue
				}
				break
			}

			end := hitOff + 20
			for end+20 <= len(buf) {
				cur := buf[end : end+20]
				prevT := binary.LittleEndian.Uint16(buf[end-2 : end])
				if inBand(cur) {
					curT := binary.LittleEndian.Uint16(cur[18:20])
					if curT+10 < prevT {
						break
					}
					end += 20
					continue
				}
				bridged := false
				for gap := 1; gap <= 30 && end+(gap+2)*20 <= len(buf); gap++ {
					candOff := end + gap*20
					if inBand(buf[candOff:candOff+20]) && inBand(buf[candOff+20:candOff+40]) {
						candT := binary.LittleEndian.Uint16(buf[candOff+18 : candOff+20])
						if candT+15 >= prevT {
							end = candOff + 20
							bridged = true
							break
						}
					}
				}
				if bridged {
					continue
				}
				break
			}

			if excludeBuySeq > 0 && end-start >= 20 {
				fb := binary.LittleEndian.Uint32(buf[start+10 : start+14])
				if fb == excludeBuySeq {
					probe = end
					continue
				}
			}

			span := end - start
			if span > len(bestRaw) {
				bestRaw = make([]byte, span)
				copy(bestRaw, buf[start:end])
				bestAddr = mbi.BaseAddress + uintptr(start)
			}
			probe = end
		}
	}

	if len(bestRaw) == 0 {
		return nil, 0, time.Since(t0), fmt.Errorf("no L2 Tick2 (逐笔成交) array found in tdxw.exe memory (is 细 tab open?)")
	}
	return bestRaw, bestAddr, time.Since(t0), nil
}

func writeL2TicksCSVStream(w io.Writer, raw []byte, totalAll int, hasStart bool, startSec uint16, hasEnd bool, endSec uint16, limit int) (written int, firstTime, lastTime string) {
	bw := bufio.NewWriterSize(w, 256*1024)
	defer bw.Flush()
	_, _ = bw.WriteString("idx,time,price,vol_hands,odd_shares,total_shares,bs_flag,buy_seq,sell_seq\n")

	line := make([]byte, 0, 128)
	for i := 0; i < totalAll; i++ {
		rec := raw[i*20 : (i+1)*20]
		if !isValidL2Tick2Rec(rec) {
			continue
		}
		t := binary.LittleEndian.Uint16(rec[18:20])
		if hasStart && t < startSec {
			continue
		}
		if hasEnd && t > endSec {
			continue
		}
		pInt := binary.LittleEndian.Uint32(rec[0:4])
		vol := binary.LittleEndian.Uint32(rec[4:8])
		odd := rec[8]
		bs := decodeTick2BS(rec[9])
		buySeq := binary.LittleEndian.Uint32(rec[10:14])
		sellSeq := binary.LittleEndian.Uint32(rec[14:18])

		sec := int(t) + 6*3600
		hh, mm, ss := sec/3600, (sec%3600)/60, sec%60
		if written == 0 {
			firstTime = fmt.Sprintf("%02d:%02d:%02d", hh, mm, ss)
		}
		lastTime = fmt.Sprintf("%02d:%02d:%02d", hh, mm, ss)

		line = line[:0]
		line = strconv.AppendInt(line, int64(written), 10)
		line = append(line, ',',
			byte('0'+hh/10), byte('0'+hh%10), ':',
			byte('0'+mm/10), byte('0'+mm%10), ':',
			byte('0'+ss/10), byte('0'+ss%10), ',')
		if pInt%100 != 0 {
			milli := (pInt + 5) / 10
			line = strconv.AppendUint(line, uint64(milli/1000), 10)
			line = append(line, '.',
				byte('0'+(milli/100)%10),
				byte('0'+(milli/10)%10),
				byte('0'+milli%10), ',')
		} else {
			cents := pInt / 100
			line = strconv.AppendUint(line, uint64(cents/100), 10)
			line = append(line, '.', byte('0'+(cents/10)%10), byte('0'+cents%10), ',')
		}
		line = strconv.AppendUint(line, uint64(vol), 10)
		line = append(line, ',')
		line = strconv.AppendUint(line, uint64(odd), 10)
		line = append(line, ',')
		line = strconv.AppendUint(line, uint64(vol)*100+uint64(odd), 10)
		line = append(line, ',', bs, ',')
		line = strconv.AppendUint(line, uint64(buySeq), 10)
		line = append(line, ',')
		line = strconv.AppendUint(line, uint64(sellSeq), 10)
		line = append(line, '\n')
		_, _ = bw.Write(line)
		written++
		if limit > 0 && written >= limit {
			break
		}
	}
	return written, firstTime, lastTime
}

func handleL2Ticks(w http.ResponseWriter, r *http.Request) {
	hwnd, title := findTdxWindow()
	stock := extractStockName(title)
	q := r.URL.Query()
	autoLoad := q.Get("autoload") == "1" || q.Get("autoload") == "true"

	var minP10k, maxP10k, exclSeq uint32
	if v := parseStepFloat(q.Get("min_p")); v > 0 {
		minP10k = uint32(v * 10000)
	}
	if v := parseStepFloat(q.Get("max_p")); v > 0 {
		maxP10k = uint32(v*10000 + 5)
	}
	if s := strings.TrimSpace(q.Get("exclude_seq")); s != "" {
		if n, err := strconv.ParseUint(s, 10, 32); err == nil {
			exclSeq = uint32(n)
		}
	}

	var listX, listY int32
	var panelOK bool
	if q.Get("open_tab") == "1" && hwnd != 0 {
		listX, listY, panelOK = activateTdxXiPanel(hwnd)
	}

	raw, addr, scanDur, err := scanTdxL2Ticks(hwnd, minP10k, maxP10k, exclSeq)
	if autoLoad && hwnd != 0 {
		if !panelOK {
			listX, listY, panelOK = activateTdxXiPanel(hwnd)
			if len(raw) == 0 {
				raw, addr, scanDur, err = scanTdxL2Ticks(hwnd, minP10k, maxP10k, exclSeq)
			}
		}
		tAuto0 := time.Now()
		stalls := 0
		for attempt := 0; attempt < 25 && time.Since(tAuto0) < 45*time.Second && panelOK; attempt++ {
			firstT := uint16(65535)
			prevCount := len(raw) / 20
			if len(raw) >= 20 {
				firstT = binary.LittleEndian.Uint16(raw[18:20])
			}
			// Opening auction match is at 09:25:00 (12300s since 06:00:00)
			if firstT <= 12305 || prevCount >= 1599500 {
				break
			}
			scrollTdxXiPanelUp(hwnd, listX, listY, 40)
			time.Sleep(350 * time.Millisecond)
			raw2, addr2, dur2, err2 := scanTdxL2Ticks(hwnd, minP10k, maxP10k, exclSeq)
			if err2 == nil && len(raw2) >= len(raw) {
				newFirstT := uint16(65535)
				if len(raw2) >= 20 {
					newFirstT = binary.LittleEndian.Uint16(raw2[18:20])
				}
				raw, addr, scanDur, err = raw2, addr2, dur2, nil
				if len(raw2)/20 <= prevCount || newFirstT >= firstT {
					stalls++
					if stalls >= 2 {
						break
					}
					time.Sleep(400 * time.Millisecond)
				} else {
					stalls = 0
				}
			} else {
				break
			}
		}
	}

	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":    false,
			"stock": stock,
			"title": title,
			"err":   err.Error(),
		})
		return
	}

	format := strings.ToLower(strings.TrimSpace(q.Get("format")))
	if format == "" {
		format = "json"
	}
	startSec, hasStart := parseHHMMSS(q.Get("start"))
	endSec, hasEnd := parseHHMMSS(q.Get("end"))
	summaryOnly := q.Get("summary") == "1" || q.Get("summary") == "true"

	limit := -1
	if ls := strings.TrimSpace(q.Get("limit")); ls != "" {
		if n, err := strconv.Atoi(ls); err == nil && n >= 0 {
			limit = n
		}
	}
	if format == "json" && limit < 0 && !summaryOnly {
		limit = 500
	}

	totalAll := len(raw) / 20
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
			written, firstT, lastT := writeL2TicksCSVStream(out, raw, totalAll, hasStart, startSec, hasEnd, endSec, limit)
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
				"ok":           true,
				"stock":        stock,
				"saved":        savePath,
				"total_in_mem": totalAll,
				"written":      written,
				"first_time":   firstT,
				"last_time":    lastT,
				"bytes":        fsize,
				"scan_ms":      scanDur.Milliseconds(),
				"write_ms":     time.Since(tw0).Milliseconds(),
			})
			return
		}

		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("X-Tdx-Stock", stock)
		w.Header().Set("X-Tdx-Total", strconv.Itoa(totalAll))
		w.Header().Set("X-Tdx-Scan-Ms", strconv.FormatInt(scanDur.Milliseconds(), 10))
		var out io.Writer = w
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
			defer gz.Close()
			out = gz
		}
		writeL2TicksCSVStream(out, raw, totalAll, hasStart, startSec, hasEnd, endSec, limit)
		return
	}

	var sum L2TickSummary
	var ticks []L2Tick
	buySeqSet := make(map[uint32]struct{}, 4096)
	sellSeqSet := make(map[uint32]struct{}, 4096)

	for i := 0; i < totalAll; i++ {
		rec := raw[i*20 : (i+1)*20]
		if !isValidL2Tick2Rec(rec) {
			continue
		}
		t := binary.LittleEndian.Uint16(rec[18:20])
		if hasStart && t < startSec {
			continue
		}
		if hasEnd && t > endSec {
			continue
		}
		tk := decodeL2TickRec(sum.TotalCount, rec)
		if sum.TotalCount == 0 {
			sum.FirstTime = tk.Time
		}
		sum.LastTime = tk.Time
		sum.TotalCount++
		amt := tk.Price * float64(tk.TotalShares)
		sum.TotalAmount += amt
		switch tk.BSFlag {
		case "B":
			sum.BuyCount++
			sum.BuyShares += tk.TotalShares
			sum.BuyAmount += amt
		case "S":
			sum.SellCount++
			sum.SellShares += tk.TotalShares
			sum.SellAmount += amt
		default:
			sum.NeutralCount++
			sum.NeutralShares += tk.TotalShares
		}
		if tk.BuySeq > 0 {
			buySeqSet[tk.BuySeq] = struct{}{}
		}
		if tk.SellSeq > 0 {
			sellSeqSet[tk.SellSeq] = struct{}{}
		}
		if !summaryOnly && (limit < 0 || len(ticks) < limit) {
			ticks = append(ticks, tk)
		}
	}
	sum.UniqueBuySeqs = len(buySeqSet)
	sum.UniqueSellSeqs = len(sellSeqSet)

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":           true,
		"stock":        stock,
		"title":        title,
		"mem_addr":     fmt.Sprintf("0x%X", addr),
		"total_in_mem": totalAll,
		"scan_ms":      scanDur.Milliseconds(),
		"returned":     len(ticks),
		"summary":      sum,
		"ticks":        ticks,
	})
}
