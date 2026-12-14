//go:build windows

package main

import (
	"bufio"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var (
	kernel32L2                 = syscall.NewLazyDLL("kernel32.dll")
	procOpenProcessL2          = kernel32L2.NewProc("OpenProcess")
	procCloseHandleL2          = kernel32L2.NewProc("CloseHandle")
	procVirtualQueryExL2       = kernel32L2.NewProc("VirtualQueryEx")
	procReadProcessMemoryL2   = kernel32L2.NewProc("ReadProcessMemory")
	procGetWindowThreadProcID = user32.NewProc("GetWindowThreadProcessId")
	procGetWindowRectL2       = user32.NewProc("GetWindowRect")
	procSetForegroundWindowL2 = user32.NewProc("SetForegroundWindow")
	procSetCursorPosL2        = user32.NewProc("SetCursorPos")
	procMouseEventL2          = user32.NewProc("mouse_event")
	procKeybdEventL2          = user32.NewProc("keybd_event")
)

type winRectL2 struct {
	Left, Top, Right, Bottom int32
}

// findTdxL2BottomPane inspects ctrl_id=215 (chart sub-indicator bar) and ctrl_id=196 (bottom 扩展 bar).
// When 逐笔委托 is collapsed: c215.Y ≈ 785, c196.Y ≈ 802 (gap ≈ 17px).
// When 逐笔委托 is expanded:  c215.Y ≈ 562, c196.Y ≈ 802 (gap ≈ 240px, L2 table occupies y=580..802).
func findTdxL2BottomPane(hwnd uintptr) (c215, c196 childWinInfo, has215, has196, expanded bool) {
	for _, c := range collectVisibleChildren(hwnd, 90) {
		if c.Class != "CFQS_SwitchEx" {
			continue
		}
		if c.CtrlID == 215 && c.W >= 300 && !has215 {
			c215 = c
			has215 = true
		} else if c.CtrlID == 196 && c.W >= 300 && !has196 {
			c196 = c
			has196 = true
		}
	}
	if has215 && has196 && (c196.Y-c215.Y) >= 100 {
		expanded = true
	}
	return
}

// clickTdxL2Tab ensures normal intraday view ("min") and expands the "逐笔委托" tab on ctrl_id=196
// ONLY when it is currently collapsed, so it never toggle-collapses an already-open 逐笔委托 pane.
func clickTdxL2Tab(hwnd uintptr) {
	if hwnd == 0 {
		return
	}
	ensureTdxMinChartView(hwnd)
	_, c196, has215, has196, expanded := findTdxL2BottomPane(hwnd)
	if expanded {
		return
	}
	var cx, cy int32
	if has196 {
		cx = c196.X + 213
		cy = c196.Y + c196.H/2
	} else {
		var rc winRectL2
		ret, _, _ := procGetWindowRectL2.Call(hwnd, uintptr(unsafe.Pointer(&rc)))
		if ret == 0 || rc.Right-rc.Left < 400 || rc.Bottom-rc.Top < 300 {
			return
		}
		cx = rc.Left + 212
		cy = rc.Bottom - 55
	}
	_ = has215
	procSetForegroundWindowL2.Call(hwnd)
	time.Sleep(120 * time.Millisecond)
	procSetCursorPosL2.Call(uintptr(cx), uintptr(cy))
	time.Sleep(40 * time.Millisecond)
	procMouseEventL2.Call(0x0002, 0, 0, 0, 0)
	procMouseEventL2.Call(0x0004, 0, 0, 0, 0)
	time.Sleep(700 * time.Millisecond)
}

// triggerTdxLoadFullDay clicks inside Tongdaxin's expanded L2 order panel and sends PageUp
// so Tongdaxin lazy-loads historical L2 orders back to 09:15:00.
// Never sends PageUp if the bottom L2 pane is collapsed (preventing PageUp from flipping watchlist stocks!).
func triggerTdxLoadFullDay(hwnd uintptr, rounds int) {
	if hwnd == 0 {
		return
	}
	c215, c196, _, _, expanded := findTdxL2BottomPane(hwnd)
	if !expanded {
		clickTdxL2Tab(hwnd)
		c215, c196, _, _, expanded = findTdxL2BottomPane(hwnd)
		if !expanded {
			return
		}
	}
	procSetForegroundWindowL2.Call(hwnd)
	time.Sleep(100 * time.Millisecond)

	cx := c196.X + 260
	cy := (c215.Y + c215.H + c196.Y) / 2
	procSetCursorPosL2.Call(uintptr(cx), uintptr(cy))
	time.Sleep(35 * time.Millisecond)
	procMouseEventL2.Call(0x0002, 0, 0, 0, 0) // LEFTDOWN
	procMouseEventL2.Call(0x0004, 0, 0, 0, 0) // LEFTUP
	time.Sleep(140 * time.Millisecond)

	for i := 0; i < rounds; i++ {
		// Use VK_PRIOR / PageUp (0x21) — works cleanly in both 逐笔委托明细 and 扩展面板 without triggering 超盘回放 Home放大
		procKeybdEventL2.Call(0x21, 0, 0, 0)
		time.Sleep(14 * time.Millisecond)
		procKeybdEventL2.Call(0x21, 0, 0x0002, 0)
		time.Sleep(95 * time.Millisecond)
	}
}

type l2MemoryBasicInfo struct {
	BaseAddress       uintptr
	AllocationBase    uintptr
	AllocationProtect uint32
	PartitionId       uint16
	_                 uint16
	RegionSize        uintptr
	State             uint32
	Protect           uint32
	Type              uint32
	_                 uint32
}

type L2Order struct {
	Idx         int     `json:"idx"`
	Time        string  `json:"time"`
	TimeSec     uint16  `json:"time_sec"`
	Price       float64 `json:"price"`
	VolHands    uint32  `json:"vol_hands"`
	OddShares   uint8   `json:"odd_shares,omitempty"`
	TotalShares uint64  `json:"total_shares"`
	Flag        string  `json:"flag"`
	Side        string  `json:"side"`
	OrderType   string  `json:"order_type"`
	CancelTag   string  `json:"cancel_tag,omitempty"`
	CancelSec   uint16  `json:"cancel_sec,omitempty"`
	Seq         uint32  `json:"seq"`
}

type L2OrderSummary struct {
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
}

func isValidL2Flag(b0, b1 byte) bool {
	switch {
	case (b0 == '0' || b0 == '2' || b0 == '1' || b0 == 'U' || b0 == '3' || b0 == '4' || b0 == '5' || b0 == 'A') && (b1 == 'B' || b1 == 'S'):
		return true
	case (b0 == 'B' || b0 == 'S' || b0 == 'D') && b1 == 'C':
		return true
	default:
		return false
	}
}

func isValidL2Rec(b []byte) bool {
	if b[11] != 0 || b[8] > 99 {
		return false
	}
	b0, b1 := b[9], b[10]
	if !isValidL2Flag(b0, b1) {
		return false
	}
	p := binary.LittleEndian.Uint32(b[0:4])
	if b0 == '2' || b0 == '0' || b1 == 'C' {
		if p == 0 || p > 50000000 {
			return false
		}
	} else {
		if p > 50000000 {
			return false
		}
	}
	v := binary.LittleEndian.Uint32(b[4:8])
	if (v == 0 && b[8] == 0) || v > 50000000 {
		return false
	}
	t := binary.LittleEndian.Uint16(b[18:20])
	if t < 11700 || t > 33000 { // 09:15:00 .. 15:10:00
		return false
	}
	return true
}

// isSoftL2Rec allows exotic order flags (e.g. special auction/market flags)
// when bridging across a single record inside an already-verified L2 array.
func isSoftL2Rec(b []byte) bool {
	if b[11] != 0 {
		return false
	}
	t := binary.LittleEndian.Uint16(b[18:20])
	return t >= 11700 && t <= 33000
}

func fmtL2Time(t uint16) string {
	sec := int(t) + 6*3600
	return fmt.Sprintf("%02d:%02d:%02d", sec/3600, (sec%3600)/60, sec%60)
}

func parseHHMMSS(s string) (uint16, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	sec := 0
	if len(parts) == 3 {
		var err3 error
		sec, err3 = strconv.Atoi(parts[2])
		if err3 != nil {
			return 0, false
		}
	}
	if err1 != nil || err2 != nil || h < 6 || h > 23 || m < 0 || m > 59 || sec < 0 || sec > 59 {
		return 0, false
	}
	return uint16((h-6)*3600 + m*60 + sec), true
}

func decodeL2Rec(idx int, b []byte) L2Order {
	price := float64(binary.LittleEndian.Uint32(b[0:4])) / 10000.0
	vol := binary.LittleEndian.Uint32(b[4:8])
	odd := b[8]
	b0, b1 := b[9], b[10]
	flag := string([]byte{b0, b1})
	tag := binary.LittleEndian.Uint16(b[12:14])
	seq := binary.LittleEndian.Uint32(b[14:18])
	t := binary.LittleEndian.Uint16(b[18:20])

	side := "B"
	orderType := "limit"
	if b1 == 'C' {
		orderType = "cancel"
		if b0 == 'S' {
			side = "S"
		}
	} else {
		if b1 == 'S' {
			side = "S"
		}
		switch b0 {
		case '1':
			orderType = "market"
		case 'U':
			orderType = "best_own"
		}
	}

	cancelTag := ""
	var cancelSec uint16
	if orderType == "cancel" {
		if tag > 0 && tag < 30000 {
			cancelSec = tag
			cancelTag = fmt.Sprintf("%ds", tag)
		}
	} else {
		switch tag {
		case 30001:
			cancelTag = "撤"
		case 30002:
			cancelTag = "撤p"
		}
	}

	return L2Order{
		Idx:         idx,
		Time:        fmtL2Time(t),
		TimeSec:     t,
		Price:       price,
		VolHands:    vol,
		OddShares:   odd,
		TotalShares: uint64(vol)*100 + uint64(odd),
		Flag:        flag,
		Side:        side,
		OrderType:   orderType,
		CancelTag:   cancelTag,
		CancelSec:   cancelSec,
		Seq:         seq,
	}
}

// scanTdxL2Orders performs a read-only memory scan of tdxw.exe and returns
// the raw 20-byte packed slice of the largest L2 逐笔委托 array found.
func scanTdxL2Orders(hwnd uintptr) ([]byte, uintptr, time.Duration, error) {
	return scanTdxL2OrdersFiltered(hwnd, 0, 0, nil)
}

func scanTdxL2OrdersFiltered(hwnd uintptr, minP10k, maxP10k uint32, excludeSeqs map[uint32]bool) ([]byte, uintptr, time.Duration, error) {
	t0 := time.Now()
	if hwnd == 0 {
		return nil, 0, 0, fmt.Errorf("tongdaxin window not found")
	}
	var pid uint32
	procGetWindowThreadProcID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if pid == 0 {
		return nil, 0, 0, fmt.Errorf("failed to get tdxw.exe pid")
	}

	h, _, err := procOpenProcessL2.Call(0x0410, 0, uintptr(pid)) // PROCESS_VM_READ | PROCESS_QUERY_INFORMATION
	if h == 0 {
		return nil, 0, 0, fmt.Errorf("OpenProcess(%d) failed: %v", pid, err)
	}
	defer procCloseHandleL2.Call(h)

	inBand := func(b []byte) bool {
		if !isValidL2Rec(b) {
			return false
		}
		if minP10k > 0 || maxP10k > 0 {
			p := binary.LittleEndian.Uint32(b[0:4])
			// Allow p==0 for SZSE market orders (1B/1S/UB/US), enforce band on all priced limit/cancel orders
			if p > 0 {
				if (minP10k > 0 && p < minP10k) || (maxP10k > 0 && p > maxP10k) {
					return false
				}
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

		// Only committed, readable, non-guard regions >= 4KB and <= 128MB
		if mbi.State != 0x1000 || (mbi.Protect&0x101) != 0 || mbi.RegionSize < 4096 || mbi.RegionSize > 128*1024*1024 {
			continue
		}

		buf := make([]byte, mbi.RegionSize)
		var read uintptr
		ok, _, _ := procReadProcessMemoryL2.Call(h, mbi.BaseAddress, uintptr(unsafe.Pointer(&buf[0])), mbi.RegionSize, uintptr(unsafe.Pointer(&read)))
		if ok == 0 || read < 4096 {
			continue
		}
		buf = buf[:read]

		for probe := 0; probe+20*12 < len(buf); probe += 2000 {
			hitOff := -1
			for align := 0; align < 20; align++ {
				off := probe + align
				if !inBand(buf[off : off+20]) {
					continue
				}
				allOK := true
				hasPriced := binary.LittleEndian.Uint32(buf[off:off+4]) > 0
				prevT := binary.LittleEndian.Uint16(buf[off+18 : off+20])
				for k := 1; k < 10; k++ {
					rec := buf[off+k*20 : off+(k+1)*20]
					if !inBand(rec) {
						allOK = false
						break
					}
					if binary.LittleEndian.Uint32(rec[0:4]) > 0 {
						hasPriced = true
					}
					curT := binary.LittleEndian.Uint16(rec[18:20])
					if curT < prevT {
						allOK = false
						break
					}
					prevT = curT
				}
				if allOK && hasPriced {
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
				if isValidL2Rec(prev) {
					prevT := binary.LittleEndian.Uint16(prev[18:20])
					if prevT > curT+5 {
						break
					}
					start -= 20
					continue
				}
				// Bridge over up to 30 exotic records (e.g. SZSE "Z?" records) if valid monotonic L2 records exist before them
				bridged := false
				for gap := 1; gap <= 30 && start >= (gap+2)*20; gap++ {
					candOff := start - (gap+1)*20
					if isValidL2Rec(buf[candOff:candOff+20]) && isValidL2Rec(buf[candOff-20:candOff]) {
						candT := binary.LittleEndian.Uint16(buf[candOff+18 : candOff+20])
						if candT <= curT+5 {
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
				if isValidL2Rec(cur) {
					curT := binary.LittleEndian.Uint16(cur[18:20])
					if curT+5 < prevT {
						break
					}
					end += 20
					continue
				}
				// Bridge over up to 30 exotic records
				bridged := false
				for gap := 1; gap <= 30 && end+(gap+2)*20 <= len(buf); gap++ {
					candOff := end + gap*20
					if isValidL2Rec(buf[candOff:candOff+20]) && isValidL2Rec(buf[candOff+20:candOff+40]) {
						candT := binary.LittleEndian.Uint16(buf[candOff+18 : candOff+20])
						if candT+5 >= prevT {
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

			// Skip freed C++ heap ghost buffers left behind by previously viewed stocks
			if len(excludeSeqs) > 0 && end-start >= 20 {
				firstSeq := binary.LittleEndian.Uint32(buf[start+14 : start+18])
				lastSeq := binary.LittleEndian.Uint32(buf[end-6 : end-2])
				if excludeSeqs[firstSeq] || excludeSeqs[lastSeq] {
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
		return nil, 0, time.Since(t0), fmt.Errorf("no L2 order array found in tdxw.exe memory (is 逐笔委托明细 open?)")
	}
	return bestRaw, bestAddr, time.Since(t0), nil
}

func parseExcludeSeqMap(raw string) map[uint32]bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	out := map[uint32]bool{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if v, err := strconv.ParseUint(part, 10, 32); err == nil && v > 0 {
			out[uint32(v)] = true
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func handleL2Orders(w http.ResponseWriter, r *http.Request) {
	hwnd, title := findTdxWindow()
	stock := extractStockName(title)
	q := r.URL.Query()
	autoLoad := q.Get("autoload") == "1" || q.Get("autoload") == "true"

	var minP10k, maxP10k uint32
	if v, err := strconv.ParseFloat(strings.TrimSpace(q.Get("min_p")), 64); err == nil && v > 0 {
		minP10k = uint32(math.Round(v * 10000))
	}
	if v, err := strconv.ParseFloat(strings.TrimSpace(q.Get("max_p")), 64); err == nil && v > 0 {
		maxP10k = uint32(math.Round(v * 10000))
	}
	exclSeqs := parseExcludeSeqMap(q.Get("exclude_seq"))

	if q.Get("open_tab") == "1" && hwnd != 0 {
		clickTdxL2Tab(hwnd)
	}

	raw, addr, scanDur, err := scanTdxL2OrdersFiltered(hwnd, minP10k, maxP10k, exclSeqs)
	if autoLoad && hwnd != 0 {
		if len(raw) == 0 {
			clickTdxL2Tab(hwnd)
			raw, addr, scanDur, err = scanTdxL2OrdersFiltered(hwnd, minP10k, maxP10k, exclSeqs)
		}
		// Scroll backward in 45s bounded wall-clock chunks so HTTP never times out; client loops until first_time <= 09:15:05 or count stalls.
		tAuto0 := time.Now()
		stalls := 0
		triedTab := false
		for attempt := 0; attempt < 20 && time.Since(tAuto0) < 45*time.Second; attempt++ {
			firstT := uint16(65535)
			prevCount := len(raw) / 20
			if len(raw) >= 20 {
				firstT = binary.LittleEndian.Uint16(raw[18:20])
			}
			if firstT <= 11705 || prevCount >= 1599500 { // <= 09:15:05 or at 1.60M TDX cap
				break
			}
			triggerTdxLoadFullDay(hwnd, 35)
			time.Sleep(350 * time.Millisecond)
			raw2, addr2, dur2, err2 := scanTdxL2OrdersFiltered(hwnd, minP10k, maxP10k, exclSeqs)
			if err2 == nil && len(raw2) >= len(raw) {
				newFirstT := uint16(65535)
				if len(raw2) >= 20 {
					newFirstT = binary.LittleEndian.Uint16(raw2[18:20])
				}
				newCount := len(raw2) / 20
				raw, addr, scanDur, err = raw2, addr2, dur2, nil
				if newCount <= prevCount || (newCount-prevCount < 800 && newFirstT >= firstT) {
					if prevCount < 1500 && !triedTab {
						triedTab = true
						clickTdxL2Tab(hwnd)
						continue
					}
					stalls++
					if stalls >= 2 {
						break
					}
					time.Sleep(500 * time.Millisecond)
				} else {
					stalls = 0
				}
			} else {
				stalls++
				if stalls >= 2 {
					break
				}
				time.Sleep(450 * time.Millisecond)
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
			tWrite := time.Now()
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
			bw := bufio.NewWriterSize(out, 512*1024)
			written := writeL2CSV(bw, raw, totalAll, hasStart, startSec, hasEnd, endSec, limit)
			_ = bw.Flush()
			if gz != nil {
				_ = gz.Close()
			}
			_ = f.Close()
			var fsize int64
			if st, err := os.Stat(savePath); err == nil {
				fsize = st.Size()
			}
			firstTime, lastTime := "", ""
			var firstSeq, lastSeq uint32
			if totalAll > 0 {
				firstTime = fmtL2Time(binary.LittleEndian.Uint16(raw[18:20]))
				firstSeq = binary.LittleEndian.Uint32(raw[14:18])
				lastOff := (totalAll - 1) * 20
				lastTime = fmtL2Time(binary.LittleEndian.Uint16(raw[lastOff+18 : lastOff+20]))
				lastSeq = binary.LittleEndian.Uint32(raw[lastOff+14 : lastOff+18])
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":           true,
				"stock":        stock,
				"title":        title,
				"total_in_mem": totalAll,
				"written":      written,
				"first_time":   firstTime,
				"last_time":    lastTime,
				"first_seq":    firstSeq,
				"last_seq":     lastSeq,
				"file_path":    savePath,
				"bytes":        fsize,
				"scan_ms":      scanDur.Milliseconds(),
				"write_ms":     time.Since(tWrite).Milliseconds(),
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
		bw := bufio.NewWriterSize(out, 512*1024)
		defer bw.Flush()
		writeL2CSV(bw, raw, totalAll, hasStart, startSec, hasEnd, endSec, limit)
		return
	}

	// JSON mode: compute summary over filtered range + return rows (up to limit)
	var sum L2OrderSummary
	var rows []L2Order
	if !summaryOnly {
		capHint := 500
		if limit > 0 && limit < 10000 {
			capHint = limit
		}
		rows = make([]L2Order, 0, capHint)
	}

	for i := 0; i < totalAll; i++ {
		recBytes := raw[i*20 : (i+1)*20]
		t := binary.LittleEndian.Uint16(recBytes[18:20])
		if hasStart && t < startSec {
			continue
		}
		if hasEnd && t > endSec {
			continue
		}
		o := decodeL2Rec(i, recBytes)
		if sum.TotalCount == 0 {
			sum.FirstTime = o.Time
		}
		sum.LastTime = o.Time
		sum.TotalCount++
		switch {
		case o.OrderType == "cancel" && o.Side == "B":
			sum.BuyCancel++
			sum.BuyCancelSh += o.TotalShares
		case o.OrderType == "cancel" && o.Side == "S":
			sum.SellCancel++
			sum.SellCancelSh += o.TotalShares
		case o.Side == "B":
			sum.BuyCount++
			sum.BuyShares += o.TotalShares
			sum.BuyAmount += o.Price * float64(o.TotalShares)
		default:
			sum.SellCount++
			sum.SellShares += o.TotalShares
			sum.SellAmount += o.Price * float64(o.TotalShares)
		}
		if !summaryOnly && (limit == 0 || len(rows) < limit) {
			rows = append(rows, o)
		}
	}

	var firstSeq, lastSeq uint32
	if totalAll > 0 {
		firstSeq = binary.LittleEndian.Uint32(raw[14:18])
		lastOff := (totalAll - 1) * 20
		lastSeq = binary.LittleEndian.Uint32(raw[lastOff+14 : lastOff+18])
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	resp := map[string]any{
		"ok":           true,
		"stock":        stock,
		"title":        title,
		"mem_addr":     fmt.Sprintf("0x%X", addr),
		"total_in_mem": totalAll,
		"first_seq":    firstSeq,
		"last_seq":     lastSeq,
		"scan_ms":      scanDur.Milliseconds(),
		"summary":      sum,
	}
	if !summaryOnly {
		resp["returned"] = len(rows)
		resp["orders"] = rows
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func writeL2CSV(bw *bufio.Writer, raw []byte, totalAll int, hasStart bool, startSec uint16, hasEnd bool, endSec uint16, limit int) int {
	_, _ = bw.WriteString("idx,time,price,vol_hands,odd_shares,total_shares,flag,side,order_type,cancel_tag,cancel_sec,seq\n")
	line := make([]byte, 0, 128)
	written := 0
	for i := 0; i < totalAll; i++ {
		recBytes := raw[i*20 : (i+1)*20]
		t := binary.LittleEndian.Uint16(recBytes[18:20])
		if hasStart && t < startSec {
			continue
		}
		if hasEnd && t > endSec {
			continue
		}
		pInt := binary.LittleEndian.Uint32(recBytes[0:4])
		vol := binary.LittleEndian.Uint32(recBytes[4:8])
		odd := recBytes[8]
		b0, b1 := recBytes[9], recBytes[10]
		tag := binary.LittleEndian.Uint16(recBytes[12:14])
		seq := binary.LittleEndian.Uint32(recBytes[14:18])

		sec := int(t) + 6*3600
		hh, mm, ss := sec/3600, (sec%3600)/60, sec%60

		side := byte('B')
		orderType := "limit"
		if b1 == 'C' {
			orderType = "cancel"
			if b0 == 'S' {
				side = 'S'
			}
		} else {
			if b1 == 'S' {
				side = 'S'
			}
			if b0 == '1' {
				orderType = "market"
			} else if b0 == 'U' {
				orderType = "best_own"
			}
		}

		line = line[:0]
		line = strconv.AppendInt(line, int64(i), 10)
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
		line = append(line, ',', b0, b1, ',', side, ',')
		line = append(line, orderType...)
		line = append(line, ',')
		var cancelSec uint16
		if orderType == "cancel" {
			if tag > 0 && tag < 30000 {
				cancelSec = tag
				line = strconv.AppendUint(line, uint64(tag), 10)
				line = append(line, 's')
			}
		} else if tag == 30001 {
			line = append(line, "撤"...)
		} else if tag == 30002 {
			line = append(line, "撤p"...)
		}
		line = append(line, ',')
		line = strconv.AppendUint(line, uint64(cancelSec), 10)
		line = append(line, ',')
		line = strconv.AppendUint(line, uint64(seq), 10)
		line = append(line, '\n')
		_, _ = bw.Write(line)
		written++
		if limit > 0 && written >= limit {
			break
		}
	}
	return written
}
