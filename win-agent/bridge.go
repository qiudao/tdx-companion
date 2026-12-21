//go:build windows

package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	bridgeMagic      = "TDXBR1"
	bridgeRoleCtrl   = byte(0x01)
	bridgeRoleData   = byte(0x02)
	bridgeCmdPing    = byte(0x00)
	bridgeCmdOpen    = byte(0x02)
	bridgeConfigFile = `C:\new_tdx\bridge.txt`
)

type bridgeState struct {
	mu          sync.RWMutex
	target      string
	connected   bool
	connectedAt time.Time
	lastErr     string
	activeConns int64
	totalConns  int64
}

var revBridge bridgeState

func readReverseBridgeTarget() string {
	if env := strings.TrimSpace(os.Getenv("TDX_REVERSE_BRIDGE")); env != "" {
		return env
	}
	for _, p := range []string{bridgeConfigFile, filepath.Join(filepath.Dir(tdxRoot), "bridge.txt")} {
		if raw, err := os.ReadFile(p); err == nil {
			for _, line := range strings.Split(string(raw), "\n") {
				line = strings.TrimSpace(line)
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				return line
			}
		}
	}
	return ""
}

func getReverseBridgeStatus() map[string]any {
	revBridge.mu.RLock()
	defer revBridge.mu.RUnlock()
	upSec := 0
	if revBridge.connected && !revBridge.connectedAt.IsZero() {
		upSec = int(time.Since(revBridge.connectedAt).Seconds())
	}
	return map[string]any{
		"target":       revBridge.target,
		"connected":    revBridge.connected,
		"uptime_sec":   upSec,
		"active_conns": atomic.LoadInt64(&revBridge.activeConns),
		"total_conns":  atomic.LoadInt64(&revBridge.totalConns),
		"last_err":     revBridge.lastErr,
	}
}

func startReverseBridgeLoop(localTarget string) {
	go func() {
		host, _ := os.Hostname()
		if host == "" {
			host = "win-tdx"
		}
		for {
			target := readReverseBridgeTarget()
			revBridge.mu.Lock()
			revBridge.target = target
			revBridge.mu.Unlock()
			if target == "" {
				time.Sleep(3 * time.Second)
				continue
			}

			err := runReverseBridgeSession(target, localTarget, host)
			revBridge.mu.Lock()
			revBridge.connected = false
			if err != nil {
				revBridge.lastErr = err.Error()
			}
			revBridge.mu.Unlock()
			time.Sleep(2 * time.Second)
		}
	}()
}

func runReverseBridgeSession(remoteAddr, localTarget, hostName string) error {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 15 * time.Second}
	ctrl, err := dialer.Dial("tcp", remoteAddr)
	if err != nil {
		return err
	}
	defer ctrl.Close()
	if tc, ok := ctrl.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}

	// Handshake: MAGIC(6) + ROLE_CTRL(1) + NAME_LEN(1) + NAME
	nameBytes := []byte(hostName)
	if len(nameBytes) > 64 {
		nameBytes = nameBytes[:64]
	}
	hdr := make([]byte, 0, 8+len(nameBytes))
	hdr = append(hdr, bridgeMagic...)
	hdr = append(hdr, bridgeRoleCtrl, byte(len(nameBytes)))
	hdr = append(hdr, nameBytes...)
	if _, err := ctrl.Write(hdr); err != nil {
		return err
	}

	revBridge.mu.Lock()
	revBridge.connected = true
	revBridge.connectedAt = time.Now()
	revBridge.lastErr = ""
	revBridge.mu.Unlock()

	// Watch config file changes in background so editing bridge.txt reconnects live
	doneCh := make(chan struct{})
	defer close(doneCh)
	go func() {
		tk := time.NewTicker(5 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-doneCh:
				return
			case <-tk.C:
				if cur := readReverseBridgeTarget(); cur != remoteAddr {
					_ = ctrl.Close()
					return
				}
			}
		}
	}()

	var writeMu sync.Mutex
	r := bufio.NewReader(ctrl)
	for {
		_ = ctrl.SetReadDeadline(time.Now().Add(25 * time.Second))
		cmd, err := r.ReadByte()
		if err != nil {
			return err
		}
		switch cmd {
		case bridgeCmdPing:
			writeMu.Lock()
			_ = ctrl.SetWriteDeadline(time.Now().Add(5 * time.Second))
			_, werr := ctrl.Write([]byte{bridgeCmdPing})
			writeMu.Unlock()
			if werr != nil {
				return werr
			}
		case bridgeCmdOpen:
			var idBuf [4]byte
			if _, err := io.ReadFull(r, idBuf[:]); err != nil {
				return err
			}
			connID := binary.BigEndian.Uint32(idBuf[:])
			go handleReverseDataConn(remoteAddr, localTarget, connID)
		default:
			return fmt.Errorf("unknown bridge cmd: 0x%02x", cmd)
		}
	}
}

func handleReverseDataConn(remoteAddr, localTarget string, connID uint32) {
	atomic.AddInt64(&revBridge.activeConns, 1)
	atomic.AddInt64(&revBridge.totalConns, 1)
	defer atomic.AddInt64(&revBridge.activeConns, -1)

	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 15 * time.Second}
	remote, err := dialer.Dial("tcp", remoteAddr)
	if err != nil {
		return
	}
	defer remote.Close()
	if tc, ok := remote.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}

	var hdr [11]byte
	copy(hdr[:6], bridgeMagic)
	hdr[6] = bridgeRoleData
	binary.BigEndian.PutUint32(hdr[7:11], connID)
	if _, err := remote.Write(hdr[:]); err != nil {
		return
	}

	local, err := dialer.Dial("tcp", localTarget)
	if err != nil {
		return
	}
	defer local.Close()
	if tc, ok := local.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(local, remote)
		if tc, ok := local.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(remote, local)
		if tc, ok := remote.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	wg.Wait()
}

// GET /stream/l2-matrix?interval_ms=250&format=sse|ndjson&max_delta=200
// Real-time incremental L2 delta push stream over HTTP (SSE or NDJSON).
// Sends ONLY newly arrived 20-byte tick/order records since the previous frame.
func handleStreamL2Matrix(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	hwnd, title := findTdxWindow()
	if hwnd == 0 {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "err": "TdxW window not found"})
		return
	}

	q := r.URL.Query()
	intervalMs := 250
	if v, err := strconv.Atoi(strings.TrimSpace(q.Get("interval_ms"))); err == nil {
		if v < 100 {
			v = 100
		}
		if v > 5000 {
			v = 5000
		}
		intervalMs = v
	}
	maxDelta := 300
	if v, err := strconv.Atoi(strings.TrimSpace(q.Get("max_delta"))); err == nil && v > 0 && v <= 5000 {
		maxDelta = v
	}
	format := strings.ToLower(strings.TrimSpace(q.Get("format")))
	if format == "" {
		format = "sse"
	}

	if format == "ndjson" {
		w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	} else {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	emit := func(event string, payload any) bool {
		b, err := json.Marshal(payload)
		if err != nil {
			return true
		}
		if format == "ndjson" {
			if _, err := w.Write(append(b, '\n')); err != nil {
				return false
			}
		} else {
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, string(b)); err != nil {
				return false
			}
		}
		flusher.Flush()
		return true
	}

	lastTickCount := map[string]int{}
	lastOrdCount := map[string]int{}
	lastFullScan := time.Now()
	seq := 0

	// Initial baseline snapshot (counts only, no huge backlog flood)
	ticks0, ords0, _, dur0, err := fastRefreshMatrix(hwnd, 0, 0)
	if err != nil {
		_ = emit("error", map[string]any{"ok": false, "err": err.Error()})
		return
	}
	for _, tb := range ticks0 {
		lastTickCount[tb.MemAddr] = tb.Count
	}
	for _, ob := range ords0 {
		lastOrdCount[ob.MemAddr] = ob.Count
	}
	if !emit("init", map[string]any{
		"ok":           true,
		"title":        title,
		"interval_ms":  intervalMs,
		"tick_arrays":  len(ticks0),
		"order_arrays": len(ords0),
		"scan_ms":      dur0.Milliseconds(),
		"ts":           time.Now().Format("15:04:05.000"),
	}) {
		return
	}

	tk := time.NewTicker(time.Duration(intervalMs) * time.Millisecond)
	defer tk.Stop()
	hb := time.NewTicker(5 * time.Second)
	defer hb.Stop()

	type tickDelta struct {
		MemAddr     string   `json:"mem_addr"`
		Code        string   `json:"code,omitempty"`
		Name        string   `json:"name,omitempty"`
		Count       int      `json:"count"`
		Delta       int      `json:"delta"`
		LastPrice   float64  `json:"last_price"`
		LastTime    string   `json:"last_time"`
		TotalAmtYi  float64  `json:"total_amt_yi"`
		ActiveBuyYi float64  `json:"active_buy_yi"`
		NewTicks    []L2Tick `json:"new_ticks"`
	}
	type ordDelta struct {
		MemAddr   string    `json:"mem_addr"`
		Code      string    `json:"code,omitempty"`
		Name      string    `json:"name,omitempty"`
		Count     int       `json:"count"`
		Delta     int       `json:"delta"`
		LastPrice float64   `json:"last_price"`
		LastTime  string    `json:"last_time"`
		NewOrders []L2Order `json:"new_orders"`
	}

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-hb.C:
			if !emit("heartbeat", map[string]any{
				"ts":           time.Now().Format("15:04:05.000"),
				"tick_arrays":  len(lastTickCount),
				"order_arrays": len(lastOrdCount),
			}) {
				return
			}
		case <-tk.C:
			if time.Since(lastFullScan) > 30*time.Second {
				matrixMu.Lock()
				cachedMatrixTicks = nil
				cachedMatrixOrds = nil
				matrixMu.Unlock()
				lastFullScan = time.Now()
			}
			ticks, ords, cacheHit, dur, err := fastRefreshMatrix(hwnd, maxDelta, maxDelta)
			if err != nil {
				if !emit("error", map[string]any{"ok": false, "err": err.Error()}) {
					return
				}
				continue
			}

			var td []tickDelta
			var od []ordDelta
			totalNewTicks := 0
			totalNewOrds := 0

			for _, tb := range ticks {
				prev, existed := lastTickCount[tb.MemAddr]
				lastTickCount[tb.MemAddr] = tb.Count
				if !existed {
					continue
				}
				d := tb.Count - prev
				if d <= 0 {
					continue
				}
				tail := tb.Tail
				if len(tail) > d {
					tail = tail[len(tail)-d:]
				}
				totalNewTicks += d
				td = append(td, tickDelta{
					MemAddr:     tb.MemAddr,
					Code:        tb.MatchedCode,
					Name:        tb.MatchedName,
					Count:       tb.Count,
					Delta:       d,
					LastPrice:   tb.LastPrice,
					LastTime:    tb.LastTime,
					TotalAmtYi:  tb.TotalAmtYi,
					ActiveBuyYi: tb.ActiveBuyYi,
					NewTicks:    tail,
				})
			}

			for _, ob := range ords {
				prev, existed := lastOrdCount[ob.MemAddr]
				lastOrdCount[ob.MemAddr] = ob.Count
				if !existed {
					continue
				}
				d := ob.Count - prev
				if d <= 0 {
					continue
				}
				tail := ob.Tail
				if len(tail) > d {
					tail = tail[len(tail)-d:]
				}
				totalNewOrds += d
				od = append(od, ordDelta{
					MemAddr:   ob.MemAddr,
					Code:      ob.MatchedCode,
					Name:      ob.MatchedName,
					Count:     ob.Count,
					Delta:     d,
					LastPrice: ob.LastPrice,
					LastTime:  ob.LastTime,
					NewOrders: tail,
				})
			}

			if totalNewTicks == 0 && totalNewOrds == 0 {
				continue
			}
			seq++
			if !emit("delta", map[string]any{
				"seq":         seq,
				"ts":          time.Now().Format("15:04:05.000"),
				"cache_hit":   cacheHit,
				"scan_ms":     dur.Milliseconds(),
				"new_ticks":   totalNewTicks,
				"new_orders":  totalNewOrds,
				"tick_deltas": td,
				"ord_deltas":  od,
			}) {
				return
			}
		}
	}
}
