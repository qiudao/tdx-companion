//go:build windows

package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"
)

type l2ArrayPtrCache struct {
	pid        uint32
	stock      string
	startAddr  uintptr
	totalCount int
	firstRec   [20]byte
	valid      bool
}

var (
	l2LiveMu        sync.Mutex
	cachedTickPtr   l2ArrayPtrCache
	cachedOrderPtr  l2ArrayPtrCache
)

func readProcessBytesAt(h uintptr, addr uintptr, n int) ([]byte, bool) {
	if n <= 0 {
		return nil, false
	}
	var mbi l2MemoryBasicInfo
	ret, _, _ := procVirtualQueryExL2.Call(h, addr, uintptr(unsafe.Pointer(&mbi)), unsafe.Sizeof(mbi))
	if ret == 0 || mbi.State != 0x1000 || (mbi.Protect&0x101) != 0 {
		return nil, false
	}
	regionEnd := mbi.BaseAddress + mbi.RegionSize
	if addr < mbi.BaseAddress || addr >= regionEnd {
		return nil, false
	}
	avail := int(regionEnd - addr)
	if avail < 20 {
		return nil, false
	}
	toRead := n
	if toRead > avail {
		toRead = avail
	}
	buf := make([]byte, toRead)
	var read uintptr
	ok, _, _ := procReadProcessMemoryL2.Call(h, addr, uintptr(unsafe.Pointer(&buf[0])), uintptr(toRead), uintptr(unsafe.Pointer(&read)))
	if ok == 0 || read < 20 {
		return nil, false
	}
	return buf[:read], true
}

// fastReadTailTicks attempts an O(1) incremental tail read using cachedTickPtr;
// falls back to scanTdxL2Ticks on cache miss, stock switch, or vector reallocation.
func fastReadTailTicks(hwnd uintptr, stock string, tailN int, minP10k, maxP10k uint32) (ticks []L2Tick, totalCount int, addr uintptr, cacheHit bool, dur time.Duration) {
	t0 := time.Now()
	if tailN <= 0 {
		tailN = 2000
	}
	var pid uint32
	procGetWindowThreadProcID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if pid == 0 {
		return nil, 0, 0, false, time.Since(t0)
	}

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

	l2LiveMu.Lock()
	c := cachedTickPtr
	l2LiveMu.Unlock()

	if c.valid && c.pid == pid && c.stock == stock && c.totalCount >= 10 && stock != "" {
		h, _, _ := procOpenProcessL2.Call(0x0410, 0, uintptr(pid))
		if h != 0 {
			head, okHead := readProcessBytesAt(h, c.startAddr, 20)
			if okHead && bytes.Equal(head, c.firstRec[:]) && inBand(head) {
				backIdx := c.totalCount - tailN - 32
				if backIdx < 0 {
					backIdx = 0
				}
				// Read tail window + up to 25,000 newly arrived ticks (500 KB headroom)
				wantRecs := (c.totalCount - backIdx) + 25000
				tailAddr := c.startAddr + uintptr(backIdx*20)
				buf, okTail := readProcessBytesAt(h, tailAddr, wantRecs*20)
				procCloseHandleL2.Call(h)
				if okTail && len(buf) >= (c.totalCount-backIdx)*20 {
					verifyOff := (c.totalCount - 1 - backIdx) * 20
					if verifyOff >= 0 && verifyOff+20 <= len(buf) && inBand(buf[verifyOff:verifyOff+20]) {
						// Walk forward from verifyOff+20 to find newly appended ticks
						end := verifyOff + 20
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
							for gap := 1; gap <= 10 && end+(gap+2)*20 <= len(buf); gap++ {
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
							if !bridged {
								break
							}
						}
						newTotal := backIdx + end/20
						l2LiveMu.Lock()
						cachedTickPtr.totalCount = newTotal
						l2LiveMu.Unlock()

						sliceStartRec := (end / 20) - tailN
						if sliceStartRec < 0 {
							sliceStartRec = 0
						}
						out := make([]L2Tick, 0, (end/20)-sliceStartRec)
						for i := sliceStartRec; i < end/20; i++ {
							rec := buf[i*20 : (i+1)*20]
							if !inBand(rec) {
								continue
							}
							out = append(out, decodeL2TickRec(backIdx+i, rec))
						}
						return out, newTotal, c.startAddr, true, time.Since(t0)
					}
				}
			} else {
				procCloseHandleL2.Call(h)
			}
		}
	}

	raw, foundAddr, _, err := scanTdxL2Ticks(hwnd, minP10k, maxP10k, 0)
	if err != nil || len(raw) < 20 {
		return nil, 0, 0, false, time.Since(t0)
	}
	tot := len(raw) / 20
	var first [20]byte
	copy(first[:], raw[:20])
	l2LiveMu.Lock()
	cachedTickPtr = l2ArrayPtrCache{
		pid:        pid,
		stock:      stock,
		startAddr:  foundAddr,
		totalCount: tot,
		firstRec:   first,
		valid:      true,
	}
	l2LiveMu.Unlock()

	startIdx := tot - tailN
	if startIdx < 0 {
		startIdx = 0
	}
	out := make([]L2Tick, 0, tot-startIdx)
	for i := startIdx; i < tot; i++ {
		rec := raw[i*20 : (i+1)*20]
		if !inBand(rec) {
			continue
		}
		out = append(out, decodeL2TickRec(i, rec))
	}
	return out, tot, foundAddr, false, time.Since(t0)
}

// fastReadTailOrders attempts an O(1) incremental tail read using cachedOrderPtr;
// falls back to scanTdxL2Orders on cache miss, stock switch, or vector reallocation.
func fastReadTailOrders(hwnd uintptr, stock string, tailN int, minP10k, maxP10k uint32) (orders []L2Order, totalCount int, addr uintptr, cacheHit bool, dur time.Duration) {
	t0 := time.Now()
	if tailN <= 0 {
		tailN = 2500
	}
	var pid uint32
	procGetWindowThreadProcID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if pid == 0 {
		return nil, 0, 0, false, time.Since(t0)
	}

	inBandOrder := func(b []byte) bool {
		if !isValidL2Rec(b) {
			return false
		}
		// Market orders on SZSE ('1B'/'1S'/'UB'/'US') can carry p=0; limit/cancel orders check band
		p := binary.LittleEndian.Uint32(b[0:4])
		if p > 0 && (minP10k > 0 || maxP10k > 0) {
			if (minP10k > 0 && p < minP10k) || (maxP10k > 0 && p > maxP10k) {
				return false
			}
		}
		return true
	}

	l2LiveMu.Lock()
	c := cachedOrderPtr
	l2LiveMu.Unlock()

	if c.valid && c.pid == pid && c.stock == stock && c.totalCount >= 10 && stock != "" {
		h, _, _ := procOpenProcessL2.Call(0x0410, 0, uintptr(pid))
		if h != 0 {
			head, okHead := readProcessBytesAt(h, c.startAddr, 20)
			if okHead && bytes.Equal(head, c.firstRec[:]) && inBandOrder(head) {
				backIdx := c.totalCount - tailN - 32
				if backIdx < 0 {
					backIdx = 0
				}
				wantRecs := (c.totalCount - backIdx) + 40000
				tailAddr := c.startAddr + uintptr(backIdx*20)
				buf, okTail := readProcessBytesAt(h, tailAddr, wantRecs*20)
				procCloseHandleL2.Call(h)
				if okTail && len(buf) >= (c.totalCount-backIdx)*20 {
					verifyOff := (c.totalCount - 1 - backIdx) * 20
					if verifyOff >= 0 && verifyOff+20 <= len(buf) && isValidL2Rec(buf[verifyOff:verifyOff+20]) {
						end := verifyOff + 20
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
							bridged := false
							for gap := 1; gap <= 15 && end+(gap+2)*20 <= len(buf); gap++ {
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
							if !bridged {
								break
							}
						}
						newTotal := backIdx + end/20
						l2LiveMu.Lock()
						cachedOrderPtr.totalCount = newTotal
						l2LiveMu.Unlock()

						sliceStartRec := (end / 20) - tailN
						if sliceStartRec < 0 {
							sliceStartRec = 0
						}
						out := make([]L2Order, 0, (end/20)-sliceStartRec)
						for i := sliceStartRec; i < end/20; i++ {
							rec := buf[i*20 : (i+1)*20]
							if !inBandOrder(rec) {
								continue
							}
							out = append(out, decodeL2Rec(backIdx+i, rec))
						}
						return out, newTotal, c.startAddr, true, time.Since(t0)
					}
				}
			} else {
				procCloseHandleL2.Call(h)
			}
		}
	}

	raw, foundAddr, _, err := scanTdxL2Orders(hwnd)
	if err != nil || len(raw) < 20 {
		return nil, 0, 0, false, time.Since(t0)
	}
	// Verify price band on tail sample so we don't latch onto a stale order buffer from another stock
	tot := len(raw) / 20
	if minP10k > 0 || maxP10k > 0 {
		sampleRec := raw[(tot-1)*20 : tot*20]
		if !inBandOrder(sampleRec) {
			return nil, 0, 0, false, time.Since(t0)
		}
	}
	var first [20]byte
	copy(first[:], raw[:20])
	l2LiveMu.Lock()
	cachedOrderPtr = l2ArrayPtrCache{
		pid:        pid,
		stock:      stock,
		startAddr:  foundAddr,
		totalCount: tot,
		firstRec:   first,
		valid:      true,
	}
	l2LiveMu.Unlock()

	startIdx := tot - tailN
	if startIdx < 0 {
		startIdx = 0
	}
	out := make([]L2Order, 0, tot-startIdx)
	for i := startIdx; i < tot; i++ {
		rec := raw[i*20 : (i+1)*20]
		if !inBandOrder(rec) {
			continue
		}
		out = append(out, decodeL2Rec(i, rec))
	}
	return out, tot, foundAddr, false, time.Since(t0)
}

// handleL2Live returns the latest tail L2 ticks (#FUNC_Tick2) and orders (#FUNC_Order)
// from Tongdaxin memory in <10ms using cached heap pointers and zero UI mouse/keyboard interference.
func handleL2Live(w http.ResponseWriter, r *http.Request) {
	t0 := time.Now()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	hwnd, title := findTdxWindow()
	if hwnd == 0 {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "TdxW window not found"})
		return
	}
	stock := extractStockName(title)
	q := r.URL.Query()

	tailTicks := 2500
	if v, err := strconv.Atoi(strings.TrimSpace(q.Get("tail_ticks"))); err == nil && v >= 0 {
		tailTicks = v
	}
	tailOrders := 3000
	if v, err := strconv.Atoi(strings.TrimSpace(q.Get("tail_orders"))); err == nil && v >= 0 {
		tailOrders = v
	}
	sinceTickIdx := -1
	if v, err := strconv.Atoi(strings.TrimSpace(q.Get("since_tick_idx"))); err == nil && v >= 0 {
		sinceTickIdx = v
	}
	sinceOrderIdx := -1
	if v, err := strconv.Atoi(strings.TrimSpace(q.Get("since_order_idx"))); err == nil && v >= 0 {
		sinceOrderIdx = v
	}

	var minP10k, maxP10k uint32
	if v := parseStepFloat(q.Get("min_p")); v > 0 {
		minP10k = uint32(v * 10000)
	}
	if v := parseStepFloat(q.Get("max_p")); v > 0 {
		maxP10k = uint32(v*10000 + 5)
	}

	var ticks []L2Tick
	var totTicks int
	var tickHit bool
	var tickDur time.Duration
	if tailTicks > 0 {
		ticks, totTicks, _, tickHit, tickDur = fastReadTailTicks(hwnd, stock, tailTicks, minP10k, maxP10k)
		if sinceTickIdx >= 0 && len(ticks) > 0 {
			cut := 0
			for cut < len(ticks) && ticks[cut].Idx <= sinceTickIdx {
				cut++
			}
			ticks = ticks[cut:]
		}
	}

	var orders []L2Order
	var totOrders int
	var orderHit bool
	var orderDur time.Duration
	if tailOrders > 0 {
		orders, totOrders, _, orderHit, orderDur = fastReadTailOrders(hwnd, stock, tailOrders, minP10k, maxP10k)
		if sinceOrderIdx >= 0 && len(orders) > 0 {
			cut := 0
			for cut < len(orders) && orders[cut].Idx <= sinceOrderIdx {
				cut++
			}
			orders = orders[cut:]
		}
	}

	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":               true,
		"stock":            stock,
		"title":            title,
		"chart_type":       detectTdxChartType(hwnd, title),
		"total_ticks":      totTicks,
		"total_orders":     totOrders,
		"tick_cache_hit":   tickHit,
		"order_cache_hit":  orderHit,
		"tick_ms":          tickDur.Milliseconds(),
		"order_ms":         orderDur.Milliseconds(),
		"elapsed_ms":       time.Since(t0).Milliseconds(),
		"ticks":            ticks,
		"orders":           orders,
	})
}
