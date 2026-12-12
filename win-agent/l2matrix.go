//go:build windows

package main

import (
	"bytes"
	"encoding/binary"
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
	"unsafe"
)

type MatrixTarget struct {
	Key      string  `json:"key"`       // e.g. "0000158" or "0_000158"
	Code     string  `json:"code"`      // e.g. "000158"
	Name     string  `json:"name"`      // optional label
	RefPrice float64 `json:"ref_price"` // optional close/latest price for exact disambiguation
}

type DiscoveredTickBuf struct {
	MemAddr      string   `json:"mem_addr"`
	AddrUint     uintptr  `json:"-"`
	FirstRec     [20]byte `json:"-"`
	Count        int      `json:"count"`
	FirstTime    string   `json:"first_time"`
	LastTime     string   `json:"last_time"`
	LastTimeSec  uint16   `json:"last_time_sec"`
	FirstPrice   float64  `json:"first_price"`
	LastPrice    float64  `json:"last_price"`
	MinPrice     float64  `json:"min_price"`
	MaxPrice     float64  `json:"max_price"`
	TotalAmtYi   float64  `json:"total_amt_yi"`
	ActiveBuyYi  float64  `json:"active_buy_yi"`
	ActiveSellYi float64  `json:"active_sell_yi"`
	MatchedCode  string   `json:"matched_code,omitempty"`
	MatchedName  string   `json:"matched_name,omitempty"`
	Tail         []L2Tick `json:"tail,omitempty"`
}

type DiscoveredOrderBuf struct {
	MemAddr     string    `json:"mem_addr"`
	AddrUint    uintptr   `json:"-"`
	FirstRec    [20]byte  `json:"-"`
	Count       int       `json:"count"`
	FirstTime   string    `json:"first_time"`
	LastTime    string    `json:"last_time"`
	LastTimeSec uint16    `json:"last_time_sec"`
	LastPrice   float64   `json:"last_price"`
	MinPrice    float64   `json:"min_price"`
	MaxPrice    float64   `json:"max_price"`
	CancelCount int       `json:"cancel_count"`
	MatchedCode string    `json:"matched_code,omitempty"`
	MatchedName string    `json:"matched_name,omitempty"`
	Tail        []L2Order `json:"tail,omitempty"`
}

var (
	matrixMu          sync.Mutex
	activeMatrix      []MatrixTarget
	cachedMatrixTicks []DiscoveredTickBuf
	cachedMatrixOrds  []DiscoveredOrderBuf
	cachedMatrixPID   uint32
)

func normalizePadGPCode(k string) (padCode, sixCode string) {
	k = strings.TrimSpace(k)
	if strings.Contains(k, "_") {
		parts := strings.SplitN(k, "_", 2)
		if len(parts) == 2 && len(parts[1]) == 6 {
			return parts[0] + "_" + parts[1], parts[1]
		}
	}
	if len(k) == 7 {
		return string(k[0]) + "_" + k[1:], k[1:]
	}
	if len(k) == 6 {
		mkt := "0"
		if strings.HasPrefix(k, "6") || strings.HasPrefix(k, "5") {
			mkt = "1"
		} else if strings.HasPrefix(k, "8") || strings.HasPrefix(k, "4") || strings.HasPrefix(k, "92") {
			mkt = "2"
		}
		return mkt + "_" + k, k
	}
	return "", ""
}

// buildMatrixSP generates a Tongdaxin custom layout (.sp) content binding up to 20 stocks
// with pure L2 memory panes (TICK2_UNIT and/or ORDER_UNIT) in a balanced binary split grid.
func buildMatrixSP(padTitle string, cmdNum int, targets []MatrixTarget, mode string) []byte {
	if len(targets) > 20 {
		targets = targets[:20]
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "both"
	}

	var sb strings.Builder
	w := func(s string) {
		sb.WriteString(s)
		sb.WriteString("\r\n")
	}

	w("[DEAFULTGP]")
	w("Name=" + padTitle)
	w("ShowName=" + padTitle)
	w(fmt.Sprintf("CmdNum=%d", cmdNum))
	for i := 0; i < 20; i++ {
		gp := "0_000158"
		if i < len(targets) {
			if pc, _ := normalizePadGPCode(targets[i].Key); pc != "" {
				gp = pc
			} else if pc2, _ := normalizePadGPCode(targets[i].Code); pc2 != "" {
				gp = pc2
			}
		}
		w(fmt.Sprintf("GPSetCode_Code%d=%s", i+1, gp))
	}

	type unitSpec struct {
		gpNo   int
		uType  string
		uStyle string
	}
	var units []unitSpec
	for i := range targets {
		switch mode {
		case "tick", "ticks":
			units = append(units, unitSpec{gpNo: i + 1, uType: "TICK2_UNIT", uStyle: "TICK_SMALL"})
		case "order", "orders":
			units = append(units, unitSpec{gpNo: i + 1, uType: "ORDER_UNIT", uStyle: "TICK_BIG"})
		default: // "both"
			units = append(units, unitSpec{gpNo: i + 1, uType: "TICK2_UNIT", uStyle: "TICK_SMALL"})
			units = append(units, unitSpec{gpNo: i + 1, uType: "ORDER_UNIT", uStyle: "TICK_BIG"})
		}
	}

	w(fmt.Sprintf("UnitNum=%d", len(units)))
	w("KeyGuyToExtern=0")
	w("ForceUseDS=0")
	w("PadMaxCx=0")
	w("PadMaxCy=0")
	w("UnSizeMode=0")
	w("HQGridNoCode=0")
	w("FixedSwitchMode=0")
	w("AutoFitMode=0")
	w("UserPadFlag=1")
	w("RelType=0")
	w("AutoSize=0")

	// Balanced binary-tree splits so every pane gets ~equal screen area (never 1px degenerate!)
	// Pane 0 starts at root; step i>=1 splits pane (i-1)/2 alternating horizontal (1) and vertical (-1).
	for i, u := range units {
		splitWhich := -1
		howToSplit := 0
		if i > 0 {
			splitWhich = (i - 1) / 2
			// Alternate left/right (1) and top/bottom (-1) by tree depth so panes form a neat 2D grid
			depth := 0
			for v := i + 1; v > 1; v >>= 1 {
				depth++
			}
			if depth%2 == 1 {
				howToSplit = 1
			} else {
				howToSplit = -1
			}
		}
		w(fmt.Sprintf("[STEP%d]", i))
		w(fmt.Sprintf("SplitWhich=%d", splitWhich))
		w(fmt.Sprintf("UnitStr=L2_%d", u.gpNo))
		w("UnitDesc=")
		w("UnitGlStr=")
		w("UnitType=" + u.uType)
		w("UnitStyle=" + u.uStyle)
		w(fmt.Sprintf("HowToSplit=%d", howToSplit))
		w("SplitRatio=50.0000")
		w(fmt.Sprintf("ShowGpNo=%d", u.gpNo))
		w("IsLocked=0")
		w("Fixed_Width=0")
		w("Fixed_Height=0")
		w("IsCurrent=1")
		w("OneCanShowSwitch=0")
		w("ShowRefreshBtn=0")
		w("SwitchBarPos=0")
		w("SwitchBarScheme=0")
	}

	// Pure ASCII keys + ASCII padTitle ("L2MAT") works identically in GBK without encoding table
	return []byte(sb.String())
}

func sendTdxKeyboardSprite(hwnd uintptr, text string) {
	if hwnd == 0 || text == "" {
		return
	}
	procSetForegroundWindowL2.Call(hwnd)
	time.Sleep(120 * time.Millisecond)
	// First send ESC in case an input dialog/crosshair is active, wait briefly, then type upper-case ASCII keys + Enter
	for _, ch := range strings.ToUpper(text) {
		var vk uintptr
		switch {
		case ch >= 'A' && ch <= 'Z':
			vk = uintptr(ch)
		case ch >= '0' && ch <= '9':
			vk = uintptr(ch)
		case ch == '.':
			vk = 0xBE // VK_OEM_PERIOD
		default:
			continue
		}
		procKeybdEventL2.Call(vk, 0, 0, 0)
		time.Sleep(18 * time.Millisecond)
		procKeybdEventL2.Call(vk, 0, 0x0002, 0)
		time.Sleep(25 * time.Millisecond)
	}
	time.Sleep(80 * time.Millisecond)
	procKeybdEventL2.Call(0x0D, 0, 0, 0) // VK_RETURN
	time.Sleep(20 * time.Millisecond)
	procKeybdEventL2.Call(0x0D, 0, 0x0002, 0)
}

// scanAllTdxL2Arrays performs a single pass over tdxw.exe memory and extracts ALL distinct
// #FUNC_Tick2 (逐笔成交) and #FUNC_Order (逐笔委托) arrays across all open multi-stock panes.
func scanAllTdxL2Arrays(hwnd uintptr, tailTicks, tailOrders int) ([]DiscoveredTickBuf, []DiscoveredOrderBuf, uint32, time.Duration, error) {
	t0 := time.Now()
	if hwnd == 0 {
		return nil, nil, 0, 0, fmt.Errorf("TdxW window not found")
	}
	var pid uint32
	procGetWindowThreadProcID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if pid == 0 {
		return nil, nil, 0, 0, fmt.Errorf("failed to get pid")
	}
	h, _, err := procOpenProcessL2.Call(0x0410, 0, uintptr(pid))
	if h == 0 {
		return nil, nil, 0, 0, fmt.Errorf("OpenProcess(%d) failed: %v", pid, err)
	}
	defer procCloseHandleL2.Call(h)

	var tickBufs []DiscoveredTickBuf
	var ordBufs []DiscoveredOrderBuf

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
		if ok == 0 || read < 600 {
			continue
		}
		buf = buf[:read]

		// Pass A: find all #FUNC_Tick2 arrays in this memory region
		for probe := 0; probe+20*12 < len(buf); probe += 400 {
			hitOff := -1
			for align := 0; align < 20; align += 2 {
				off := probe + align
				if !isValidL2Tick2Rec(buf[off : off+20]) {
					continue
				}
				allOK := true
				prevT := binary.LittleEndian.Uint16(buf[off+18 : off+20])
				firstP := binary.LittleEndian.Uint32(buf[off : off+4])
				firstBuy := binary.LittleEndian.Uint32(buf[off+10 : off+14])
				firstSell := binary.LittleEndian.Uint32(buf[off+14 : off+18])
				seqVary := 0
				for k := 1; k < 10; k++ {
					rec := buf[off+k*20 : off+(k+1)*20]
					if !isValidL2Tick2Rec(rec) {
						allOK = false
						break
					}
					// Within 10 consecutive ticks of the SAME stock, price cannot jump > 45%
					p := binary.LittleEndian.Uint32(rec[0:4])
					if p*100 < firstP*65 || p*100 > firstP*145 {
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

			refP := binary.LittleEndian.Uint32(buf[hitOff : hitOff+4])
			sameStockTick := func(b []byte) bool {
				if !isValidL2Tick2Rec(b) {
					return false
				}
				p := binary.LittleEndian.Uint32(b[0:4])
				return p*100 >= refP*62 && p*100 <= refP*155
			}

			start := hitOff
			for start >= 20 {
				prev := buf[start-20 : start]
				curT := binary.LittleEndian.Uint16(buf[start+18 : start+20])
				if sameStockTick(prev) && binary.LittleEndian.Uint16(prev[18:20]) <= curT+10 {
					start -= 20
					continue
				}
				break
			}
			end := hitOff + 20
			for end+20 <= len(buf) {
				cur := buf[end : end+20]
				prevT := binary.LittleEndian.Uint16(buf[end-2 : end])
				if sameStockTick(cur) && binary.LittleEndian.Uint16(cur[18:20])+10 >= prevT {
					end += 20
					continue
				}
				break
			}

			cnt := (end - start) / 20
			if cnt >= 15 {
				tb := summarizeTickSlice(mbi.BaseAddress+uintptr(start), buf[start:end], tailTicks)
				tickBufs = append(tickBufs, tb)
			}
			probe = end
		}

		// Pass B: find all #FUNC_Order arrays in this memory region
		for probe := 0; probe+20*12 < len(buf); probe += 600 {
			hitOff := -1
			for align := 0; align < 20; align += 2 {
				off := probe + align
				if !isValidL2Rec(buf[off : off+20]) {
					continue
				}
				allOK := true
				prevT := binary.LittleEndian.Uint16(buf[off+18 : off+20])
				var refP uint32
				for k := 0; k < 10; k++ {
					rec := buf[off+k*20 : off+(k+1)*20]
					if !isValidL2Rec(rec) {
						allOK = false
						break
					}
					p := binary.LittleEndian.Uint32(rec[0:4])
					if p > 0 {
						if refP == 0 {
							refP = p
						} else if p*100 < refP*60 || p*100 > refP*160 {
							allOK = false
							break
						}
					}
					curT := binary.LittleEndian.Uint16(rec[18:20])
					if curT+2 < prevT {
						allOK = false
						break
					}
					prevT = curT
				}
				if allOK && refP > 0 {
					hitOff = off
					break
				}
			}
			if hitOff < 0 {
				continue
			}

			var refP uint32
			for k := 0; k < 10; k++ {
				p := binary.LittleEndian.Uint32(buf[hitOff+k*20 : hitOff+k*20+4])
				if p > 0 {
					refP = p
					break
				}
			}
			sameStockOrd := func(b []byte) bool {
				if !isValidL2Rec(b) {
					return false
				}
				p := binary.LittleEndian.Uint32(b[0:4])
				if p == 0 {
					return true
				}
				return p*100 >= refP*58 && p*100 <= refP*165
			}

			start := hitOff
			for start >= 20 {
				prev := buf[start-20 : start]
				curT := binary.LittleEndian.Uint16(buf[start+18 : start+20])
				if sameStockOrd(prev) && binary.LittleEndian.Uint16(prev[18:20]) <= curT+5 {
					start -= 20
					continue
				}
				break
			}
			end := hitOff + 20
			for end+20 <= len(buf) {
				cur := buf[end : end+20]
				prevT := binary.LittleEndian.Uint16(buf[end-2 : end])
				if sameStockOrd(cur) && binary.LittleEndian.Uint16(cur[18:20])+5 >= prevT {
					end += 20
					continue
				}
				break
			}

			cnt := (end - start) / 20
			if cnt >= 20 {
				ob := summarizeOrderSlice(mbi.BaseAddress+uintptr(start), buf[start:end], tailOrders)
				ordBufs = append(ordBufs, ob)
			}
			probe = end
		}
	}

	sort.Slice(tickBufs, func(i, j int) bool { return tickBufs[i].Count > tickBufs[j].Count })
	sort.Slice(ordBufs, func(i, j int) bool { return ordBufs[i].Count > ordBufs[j].Count })
	return tickBufs, ordBufs, pid, time.Since(t0), nil
}

func summarizeTickSlice(addr uintptr, raw []byte, tailN int) DiscoveredTickBuf {
	cnt := len(raw) / 20
	var out DiscoveredTickBuf
	out.AddrUint = addr
	out.MemAddr = fmt.Sprintf("0x%X", addr)
	out.Count = cnt
	if cnt > 0 {
		copy(out.FirstRec[:], raw[:20])
	}
	minP, maxP := 1e12, 0.0
	for i := 0; i < cnt; i++ {
		rec := raw[i*20 : (i+1)*20]
		p := float64(binary.LittleEndian.Uint32(rec[0:4])) / 10000.0
		v := uint64(binary.LittleEndian.Uint32(rec[4:8]))*100 + uint64(rec[8])
		t := binary.LittleEndian.Uint16(rec[18:20])
		if i == 0 {
			out.FirstPrice = p
			out.FirstTime = fmtL2Time(t)
		}
		if i == cnt-1 {
			out.LastPrice = p
			out.LastTime = fmtL2Time(t)
			out.LastTimeSec = t
		}
		if p > 0 {
			if p < minP {
				minP = p
			}
			if p > maxP {
				maxP = p
			}
		}
		amt := p * float64(v)
		out.TotalAmtYi += amt / 1e8
		switch rec[9] {
		case 0:
			out.ActiveBuyYi += amt / 1e8
		case 1:
			out.ActiveSellYi += amt / 1e8
		}
	}
	if minP < 1e11 {
		out.MinPrice = minP
		out.MaxPrice = maxP
	}
	out.TotalAmtYi = math.Round(out.TotalAmtYi*1000) / 1000
	out.ActiveBuyYi = math.Round(out.ActiveBuyYi*1000) / 1000
	out.ActiveSellYi = math.Round(out.ActiveSellYi*1000) / 1000

	if tailN > 0 {
		s := cnt - tailN
		if s < 0 {
			s = 0
		}
		out.Tail = make([]L2Tick, 0, cnt-s)
		for i := s; i < cnt; i++ {
			out.Tail = append(out.Tail, decodeL2TickRec(i, raw[i*20:(i+1)*20]))
		}
	}
	return out
}

func summarizeOrderSlice(addr uintptr, raw []byte, tailN int) DiscoveredOrderBuf {
	cnt := len(raw) / 20
	var out DiscoveredOrderBuf
	out.AddrUint = addr
	out.MemAddr = fmt.Sprintf("0x%X", addr)
	out.Count = cnt
	if cnt > 0 {
		copy(out.FirstRec[:], raw[:20])
	}
	minP, maxP := 1e12, 0.0
	for i := 0; i < cnt; i++ {
		rec := raw[i*20 : (i+1)*20]
		p := float64(binary.LittleEndian.Uint32(rec[0:4])) / 10000.0
		t := binary.LittleEndian.Uint16(rec[18:20])
		if i == 0 {
			out.FirstTime = fmtL2Time(t)
		}
		if i == cnt-1 {
			out.LastTime = fmtL2Time(t)
			out.LastTimeSec = t
		}
		if p > 0 {
			out.LastPrice = p
			if p < minP {
				minP = p
			}
			if p > maxP {
				maxP = p
			}
		}
		if rec[10] == 'C' {
			out.CancelCount++
		}
	}
	if minP < 1e11 {
		out.MinPrice = minP
		out.MaxPrice = maxP
	}
	if tailN > 0 {
		s := cnt - tailN
		if s < 0 {
			s = 0
		}
		out.Tail = make([]L2Order, 0, cnt-s)
		for i := s; i < cnt; i++ {
			out.Tail = append(out.Tail, decodeL2Rec(i, raw[i*20:(i+1)*20]))
		}
	}
	return out
}

// fastRefreshMatrix uses cached pointers to refresh all N bound stock buffers in <15ms!
func fastRefreshMatrix(hwnd uintptr, tailTicks, tailOrders int) ([]DiscoveredTickBuf, []DiscoveredOrderBuf, bool, time.Duration, error) {
	t0 := time.Now()
	var pid uint32
	procGetWindowThreadProcID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if pid == 0 {
		return nil, nil, false, 0, fmt.Errorf("pid=0")
	}

	matrixMu.Lock()
	cPID := cachedMatrixPID
	prevTicks := append([]DiscoveredTickBuf(nil), cachedMatrixTicks...)
	prevOrds := append([]DiscoveredOrderBuf(nil), cachedMatrixOrds...)
	matrixMu.Unlock()

	if cPID == pid && (len(prevTicks) > 0 || len(prevOrds) > 0) {
		h, _, _ := procOpenProcessL2.Call(0x0410, 0, uintptr(pid))
		if h != 0 {
			allValid := true
			newTicks := make([]DiscoveredTickBuf, 0, len(prevTicks))
			for _, pt := range prevTicks {
				head, ok := readProcessBytesAt(h, pt.AddrUint, 20)
				if !ok || !bytes.Equal(head, pt.FirstRec[:]) {
					allValid = false
					break
				}
				back := pt.Count - tailTicks - 16
				if back < 0 {
					back = 0
				}
				buf, ok2 := readProcessBytesAt(h, pt.AddrUint+uintptr(back*20), ((pt.Count-back)+15000)*20)
				if !ok2 || len(buf) < (pt.Count-back)*20 {
					allValid = false
					break
				}
				refP := binary.LittleEndian.Uint32(head[0:4])
				end := (pt.Count - back) * 20
				for end+20 <= len(buf) {
					cur := buf[end : end+20]
					if !isValidL2Tick2Rec(cur) {
						break
					}
					p := binary.LittleEndian.Uint32(cur[0:4])
					if p*100 < refP*62 || p*100 > refP*155 {
						break
					}
					if binary.LittleEndian.Uint16(cur[18:20])+10 < binary.LittleEndian.Uint16(buf[end-2:end]) {
						break
					}
					end += 20
				}
				nt := pt
				nt.Count = back + end/20
				lastRec := buf[end-20 : end]
				nt.LastPrice = float64(binary.LittleEndian.Uint32(lastRec[0:4])) / 10000.0
				nt.LastTimeSec = binary.LittleEndian.Uint16(lastRec[18:20])
				nt.LastTime = fmtL2Time(nt.LastTimeSec)
				if tailTicks > 0 {
					s := (end / 20) - tailTicks
					if s < 0 {
						s = 0
					}
					nt.Tail = make([]L2Tick, 0, (end/20)-s)
					for i := s; i < end/20; i++ {
						nt.Tail = append(nt.Tail, decodeL2TickRec(back+i, buf[i*20:(i+1)*20]))
					}
				} else {
					nt.Tail = nil
				}
				newTicks = append(newTicks, nt)
			}

			newOrds := make([]DiscoveredOrderBuf, 0, len(prevOrds))
			if allValid {
				for _, po := range prevOrds {
					head, ok := readProcessBytesAt(h, po.AddrUint, 20)
					if !ok || !bytes.Equal(head, po.FirstRec[:]) {
						allValid = false
						break
					}
					back := po.Count - tailOrders - 16
					if back < 0 {
						back = 0
					}
					buf, ok2 := readProcessBytesAt(h, po.AddrUint+uintptr(back*20), ((po.Count-back)+25000)*20)
					if !ok2 || len(buf) < (po.Count-back)*20 {
						allValid = false
						break
					}
					end := (po.Count - back) * 20
					for end+20 <= len(buf) {
						cur := buf[end : end+20]
						if !isValidL2Rec(cur) {
							break
						}
						if binary.LittleEndian.Uint16(cur[18:20])+5 < binary.LittleEndian.Uint16(buf[end-2:end]) {
							break
						}
						end += 20
					}
					no := po
					no.Count = back + end/20
					lastRec := buf[end-20 : end]
					if p := binary.LittleEndian.Uint32(lastRec[0:4]); p > 0 {
						no.LastPrice = float64(p) / 10000.0
					}
					no.LastTimeSec = binary.LittleEndian.Uint16(lastRec[18:20])
					no.LastTime = fmtL2Time(no.LastTimeSec)
					if tailOrders > 0 {
						s := (end / 20) - tailOrders
						if s < 0 {
							s = 0
						}
						no.Tail = make([]L2Order, 0, (end/20)-s)
						for i := s; i < end/20; i++ {
							no.Tail = append(no.Tail, decodeL2Rec(back+i, buf[i*20:(i+1)*20]))
						}
					} else {
						no.Tail = nil
					}
					newOrds = append(newOrds, no)
				}
			}
			procCloseHandleL2.Call(h)

			if allValid {
				matrixMu.Lock()
				cachedMatrixTicks = newTicks
				cachedMatrixOrds = newOrds
				matrixMu.Unlock()
				return newTicks, newOrds, true, time.Since(t0), nil
			}
		}
	}

	ticks, ords, foundPID, dur, err := scanAllTdxL2Arrays(hwnd, tailTicks, tailOrders)
	if err != nil {
		return nil, nil, false, dur, err
	}
	matrixMu.Lock()
	targets := append([]MatrixTarget(nil), activeMatrix...)
	matrixMu.Unlock()
	matchBuffersToTargets(ticks, ords, targets)

	matrixMu.Lock()
	cachedMatrixPID = foundPID
	cachedMatrixTicks = ticks
	cachedMatrixOrds = ords
	matrixMu.Unlock()
	return ticks, ords, false, dur, nil
}

func matchBuffersToTargets(ticks []DiscoveredTickBuf, ords []DiscoveredOrderBuf, targets []MatrixTarget) {
	if len(targets) == 0 {
		return
	}
	usedTick := make([]bool, len(ticks))
	for _, t := range targets {
		if t.RefPrice <= 0 {
			continue
		}
		bestIdx := -1
		bestDiff := 1e9
		for i := range ticks {
			if usedTick[i] || ticks[i].LastPrice <= 0 {
				continue
			}
			diff := math.Abs(ticks[i].LastPrice-t.RefPrice) / t.RefPrice
			// Prefer latest/active arrays with closest price match (< 1.5% tolerance)
			if diff <= 0.015 && diff < bestDiff {
				bestDiff = diff
				bestIdx = i
			}
		}
		if bestIdx >= 0 {
			usedTick[bestIdx] = true
			ticks[bestIdx].MatchedCode = t.Code
			ticks[bestIdx].MatchedName = t.Name
		}
	}

	usedOrd := make([]bool, len(ords))
	matchedTargetOrd := make([]bool, len(targets))
	// Pass 1: tight match (<= 2.5%), Pass 2: limit-up/limit-down resting order band (<= 11.5%)
	for _, tol := range []float64{0.025, 0.115} {
		for ti, t := range targets {
			if matchedTargetOrd[ti] || t.RefPrice <= 0 {
				continue
			}
			bestIdx := -1
			bestDiff := 1e9
			for i := range ords {
				if usedOrd[i] || ords[i].LastPrice <= 0 {
					continue
				}
				diff := math.Abs(ords[i].LastPrice-t.RefPrice) / t.RefPrice
				if diff <= tol && diff < bestDiff {
					bestDiff = diff
					bestIdx = i
				}
			}
			if bestIdx >= 0 {
				usedOrd[bestIdx] = true
				matchedTargetOrd[ti] = true
				ords[bestIdx].MatchedCode = t.Code
				ords[bestIdx].MatchedName = t.Name
			}
		}
	}
}

// POST /pad/l2-matrix — Writes a multi-stock L2 collector layout (.sp) into T0002\pad
// and optionally activates an already-indexed pad slot (e.g. slot=zbsc with automatic .bak backup/restore).
func handlePadL2Matrix(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	q := r.URL.Query()
	action := strings.ToLower(strings.TrimSpace(q.Get("action")))
	padDir := filepath.Join(tdxRoot, "pad")

	// Restore backup if action=restore
	if action == "restore" {
		slot := strings.TrimSpace(q.Get("slot"))
		if slot == "" {
			slot = "zbsc"
		}
		spPath := filepath.Join(padDir, slot+".sp")
		bakPath := spPath + ".l2bak"
		restored := false
		if raw, err := os.ReadFile(bakPath); err == nil && len(raw) > 0 {
			_ = os.WriteFile(spPath, raw, 0644)
			_ = os.Remove(bakPath)
			restored = true
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "restored": restored, "slot": slot})
		return
	}

	var req struct {
		Mode     string         `json:"mode"`     // "both" | "tick" | "order"
		Slot     string         `json:"slot"`     // default "l2mat", or an already-indexed slot like "zbsc" for zero-restart test
		Activate bool           `json:"activate"` // send keyboard sprite to open pad
		Targets  []MatrixTarget `json:"targets"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
	}
	if req.Mode == "" {
		req.Mode = q.Get("mode")
	}
	if req.Slot == "" {
		req.Slot = q.Get("slot")
	}
	if req.Slot == "" {
		req.Slot = "l2mat"
	}
	if q.Get("activate") == "1" {
		req.Activate = true
	}

	// Keep existing pad Title & CmdNum if writing into an already-indexed slot so TdxW keyboard sprite opens it without restart!
	padTitle := strings.ToUpper(req.Slot)
	cmdNum := 97
	spPath := filepath.Join(padDir, req.Slot+".sp")
	bakPath := spPath + ".l2bak"
	if orig, err := os.ReadFile(spPath); err == nil && len(orig) > 0 {
		if _, errBak := os.Stat(bakPath); os.IsNotExist(errBak) {
			_ = os.WriteFile(bakPath, orig, 0644)
		}
		// Preserve original Name=... and CmdNum=... lines verbatim in GBK bytes!
		spBytes := buildMatrixSP("__PLACEHOLDER_NAME__", 97, req.Targets, req.Mode)
		for _, line := range bytes.Split(orig, []byte("\n")) {
			line = bytes.TrimRight(line, "\r")
			if bytes.HasPrefix(line, []byte("Name=")) {
				val := line[5:]
				spBytes = bytes.Replace(spBytes, []byte("Name=__PLACEHOLDER_NAME__"), append([]byte("Name="), val...), 1)
				spBytes = bytes.Replace(spBytes, []byte("ShowName=__PLACEHOLDER_NAME__"), append([]byte("ShowName="), val...), 1)
			} else if bytes.HasPrefix(line, []byte("CmdNum=")) {
				spBytes = bytes.Replace(spBytes, []byte("CmdNum=97"), line, 1)
			}
		}
		spBytes = bytes.ReplaceAll(spBytes, []byte("__PLACEHOLDER_NAME__"), []byte(padTitle))
		if err := os.WriteFile(spPath, spBytes, 0644); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
			return
		}
	} else {
		spBytes := buildMatrixSP(padTitle, cmdNum, req.Targets, req.Mode)
		if err := os.WriteFile(spPath, spBytes, 0644); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
			return
		}
	}

	for i := range req.Targets {
		_, six := normalizePadGPCode(req.Targets[i].Key)
		if six == "" {
			_, six = normalizePadGPCode(req.Targets[i].Code)
		}
		req.Targets[i].Code = six
	}

	matrixMu.Lock()
	activeMatrix = req.Targets
	cachedMatrixTicks = nil
	cachedMatrixOrds = nil
	matrixMu.Unlock()

	hwnd, _ := findTdxWindow()
	if req.Activate && hwnd != 0 {
		sendTdxKeyboardSprite(hwnd, req.Slot)
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":      true,
		"path":    spPath,
		"slot":    req.Slot,
		"mode":    req.Mode,
		"stocks":  len(req.Targets),
		"backup":  bakPath,
	})
}

// GET /data/l2-matrix — Reads all concurrent multi-stock L2 tick & order arrays in tdxw.exe memory.
func handleDataL2Matrix(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	hwnd, title := findTdxWindow()
	if hwnd == 0 {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "TdxW window not found"})
		return
	}
	q := r.URL.Query()
	tailTicks := 0
	if v, err := strconv.Atoi(strings.TrimSpace(q.Get("tail_ticks"))); err == nil && v >= 0 {
		tailTicks = v
	}
	tailOrders := 0
	if v, err := strconv.Atoi(strings.TrimSpace(q.Get("tail_orders"))); err == nil && v >= 0 {
		tailOrders = v
	}
	forceRescan := q.Get("rescan") == "1"
	if forceRescan {
		matrixMu.Lock()
		cachedMatrixTicks = nil
		cachedMatrixOrds = nil
		matrixMu.Unlock()
	}

	ticks, ords, cacheHit, dur, err := fastRefreshMatrix(hwnd, tailTicks, tailOrders)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": err.Error()})
		return
	}

	matchedTickCodes := map[string]bool{}
	for _, tb := range ticks {
		if tb.MatchedCode != "" {
			matchedTickCodes[tb.MatchedCode] = true
		}
	}
	matchedOrdCodes := map[string]bool{}
	for _, ob := range ords {
		if ob.MatchedCode != "" {
			matchedOrdCodes[ob.MatchedCode] = true
		}
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":                  true,
		"title":               title,
		"cache_hit":           cacheHit,
		"scan_ms":             dur.Milliseconds(),
		"tick_arrays_found":   len(ticks),
		"order_arrays_found":  len(ords),
		"matched_tick_stocks": len(matchedTickCodes),
		"matched_ord_stocks":  len(matchedOrdCodes),
		"tick_buffers":        ticks,
		"order_buffers":       ords,
	})
}
