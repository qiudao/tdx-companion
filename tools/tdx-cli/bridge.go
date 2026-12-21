package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	bridgeMagic    = "TDXBR1"
	bridgeRoleCtrl = byte(0x01)
	bridgeRoleData = byte(0x02)
	bridgeCmdPing  = byte(0x00)
	bridgeCmdOpen  = byte(0x02)
)

type ReverseBridgeServer struct {
	ListenAddr string
	LocalAddr  string

	mu          sync.Mutex
	ctrlConn    net.Conn
	ctrlWriteMu sync.Mutex
	peerName    string
	peerAddr    string
	connectedAt time.Time
	lastRTTMs   int64

	pendingMu sync.Mutex
	pending   map[uint32]chan net.Conn
	nextID    uint32

	activeConns int64
	totalConns  int64
	bytesRx     int64
	bytesTx     int64
}

func NewReverseBridgeServer(listenAddr, localAddr string) *ReverseBridgeServer {
	return &ReverseBridgeServer{
		ListenAddr: listenAddr,
		LocalAddr:  localAddr,
		pending:    make(map[uint32]chan net.Conn),
	}
}

func isLANIP(addr net.Addr) bool {
	ta, ok := addr.(*net.TCPAddr)
	if !ok || ta.IP == nil {
		return false
	}
	ip := ta.IP
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() {
		return true
	}
	return false
}

func (s *ReverseBridgeServer) Status() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	connected := s.ctrlConn != nil
	upSec := 0
	if connected && !s.connectedAt.IsZero() {
		upSec = int(time.Since(s.connectedAt).Seconds())
	}
	return map[string]any{
		"ok":           true,
		"connected":    connected,
		"listen_addr":  s.ListenAddr,
		"local_addr":   s.LocalAddr,
		"peer_name":    s.peerName,
		"peer_addr":    s.peerAddr,
		"uptime_sec":   upSec,
		"rtt_ms":       atomic.LoadInt64(&s.lastRTTMs),
		"active_conns": atomic.LoadInt64(&s.activeConns),
		"total_conns":  atomic.LoadInt64(&s.totalConns),
		"bytes_rx":     atomic.LoadInt64(&s.bytesRx),
		"bytes_tx":     atomic.LoadInt64(&s.bytesTx),
	}
}

func (s *ReverseBridgeServer) Start() error {
	lanLn, err := net.Listen("tcp", s.ListenAddr)
	if err != nil {
		return fmt.Errorf("bridge listen %s: %w", s.ListenAddr, err)
	}
	localLn, err := net.Listen("tcp", s.LocalAddr)
	if err != nil {
		_ = lanLn.Close()
		return fmt.Errorf("bridge local %s: %w", s.LocalAddr, err)
	}

	go func() {
		for {
			conn, err := lanLn.Accept()
			if err != nil {
				return
			}
			go s.handleLANConn(conn)
		}
	}()

	go func() {
		for {
			conn, err := localLn.Accept()
			if err != nil {
				return
			}
			go s.handleLocalClient(conn)
		}
	}()

	return nil
}

func (s *ReverseBridgeServer) handleLANConn(conn net.Conn) {
	if !isLANIP(conn.RemoteAddr()) {
		_ = conn.Close()
		return
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(15 * time.Second)
	}

	_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
	var hdr [7]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		_ = conn.Close()
		return
	}
	if string(hdr[:6]) != bridgeMagic {
		_ = conn.Close()
		return
	}

	switch hdr[6] {
	case bridgeRoleCtrl:
		var lenBuf [1]byte
		if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
			_ = conn.Close()
			return
		}
		nameBuf := make([]byte, int(lenBuf[0]))
		if len(nameBuf) > 0 {
			if _, err := io.ReadFull(conn, nameBuf); err != nil {
				_ = conn.Close()
				return
			}
		}
		_ = conn.SetReadDeadline(time.Time{})
		s.serveControlConn(conn, string(nameBuf))

	case bridgeRoleData:
		var idBuf [4]byte
		if _, err := io.ReadFull(conn, idBuf[:]); err != nil {
			_ = conn.Close()
			return
		}
		_ = conn.SetReadDeadline(time.Time{})
		connID := binary.BigEndian.Uint32(idBuf[:])
		s.pendingMu.Lock()
		ch, ok := s.pending[connID]
		if ok {
			delete(s.pending, connID)
		}
		s.pendingMu.Unlock()
		if !ok {
			_ = conn.Close()
			return
		}
		select {
		case ch <- conn:
		default:
			_ = conn.Close()
		}

	default:
		_ = conn.Close()
	}
}

func (s *ReverseBridgeServer) serveControlConn(conn net.Conn, peerName string) {
	s.mu.Lock()
	if s.ctrlConn != nil {
		_ = s.ctrlConn.Close()
	}
	s.ctrlConn = conn
	s.peerName = peerName
	s.peerAddr = conn.RemoteAddr().String()
	s.connectedAt = time.Now()
	s.mu.Unlock()

	defer func() {
		_ = conn.Close()
		s.mu.Lock()
		if s.ctrlConn == conn {
			s.ctrlConn = nil
		}
		s.mu.Unlock()
	}()

	pingSentAt := int64(0)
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
				atomic.StoreInt64(&pingSentAt, time.Now().UnixNano())
				s.ctrlWriteMu.Lock()
				_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
				_, err := conn.Write([]byte{bridgeCmdPing})
				s.ctrlWriteMu.Unlock()
				if err != nil {
					_ = conn.Close()
					return
				}
			}
		}
	}()

	var b [1]byte
	for {
		_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
		if _, err := io.ReadFull(conn, b[:]); err != nil {
			return
		}
		if b[0] == bridgeCmdPing {
			sent := atomic.LoadInt64(&pingSentAt)
			if sent > 0 {
				rtt := (time.Now().UnixNano() - sent) / int64(time.Millisecond)
				if rtt < 0 {
					rtt = 0
				}
				atomic.StoreInt64(&s.lastRTTMs, rtt)
			}
		}
	}
}

func (s *ReverseBridgeServer) handleLocalClient(local net.Conn) {
	defer local.Close()
	if tc, ok := local.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}

	s.mu.Lock()
	ctrl := s.ctrlConn
	s.mu.Unlock()
	if ctrl == nil {
		return
	}

	connID := atomic.AddUint32(&s.nextID, 1)
	ch := make(chan net.Conn, 1)
	s.pendingMu.Lock()
	s.pending[connID] = ch
	s.pendingMu.Unlock()

	defer func() {
		s.pendingMu.Lock()
		delete(s.pending, connID)
		s.pendingMu.Unlock()
	}()

	var cmd [5]byte
	cmd[0] = bridgeCmdOpen
	binary.BigEndian.PutUint32(cmd[1:5], connID)

	s.ctrlWriteMu.Lock()
	_ = ctrl.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := ctrl.Write(cmd[:])
	s.ctrlWriteMu.Unlock()
	if err != nil {
		return
	}

	var remote net.Conn
	select {
	case remote = <-ch:
	case <-time.After(6 * time.Second):
		return
	}
	defer remote.Close()

	atomic.AddInt64(&s.activeConns, 1)
	atomic.AddInt64(&s.totalConns, 1)
	defer atomic.AddInt64(&s.activeConns, -1)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		n, _ := io.Copy(remote, local)
		atomic.AddInt64(&s.bytesTx, n)
		if tc, ok := remote.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		n, _ := io.Copy(local, remote)
		atomic.AddInt64(&s.bytesRx, n)
		if tc, ok := local.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	wg.Wait()
}

var embeddedBridge *ReverseBridgeServer

func startEmbeddedBridge(mux *http.ServeMux) {
	listenAddr := strings.TrimSpace(os.Getenv("TDX_BRIDGE_LISTEN"))
	if listenAddr == "" {
		listenAddr = "0.0.0.0:19879"
	}
	localAddr := strings.TrimSpace(os.Getenv("TDX_BRIDGE_LOCAL"))
	if localAddr == "" {
		localAddr = "127.0.0.1:19877"
	}
	srv := NewReverseBridgeServer(listenAddr, localAddr)
	if err := srv.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "[bridge] 未启动 (%v)\n", err)
	} else {
		embeddedBridge = srv
		fmt.Printf("局域网反向直连桥已就绪: %s -> 本机 http://%s (等待远端 tdx-agent 连入)\n", listenAddr, localAddr)
	}
	mux.HandleFunc("/api/bridge/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if embeddedBridge == nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "connected": false})
			return
		}
		_ = json.NewEncoder(w).Encode(embeddedBridge.Status())
	})
}

func cmdBridge(args []string) error {
	fs := flag.NewFlagSet("bridge", flag.ContinueOnError)
	listenAddr := fs.String("listen", "0.0.0.0:19879", "局域网反向隧道监听地址（远端 vold 连入此口）")
	localAddr := fs.String("local", "127.0.0.1:19877", "Mac 本机映射入口（访问此口即直达远端 19876）")
	stream := fs.Bool("stream", false, "直接订阅并打印 127.0.0.1:19877/stream/l2-matrix 实时增量逐笔流")
	intervalMs := fs.Int("interval", 250, "--stream 采样间隔毫秒")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *stream {
		url := fmt.Sprintf("http://%s/stream/l2-matrix?format=ndjson&interval_ms=%d", *localAddr, *intervalMs)
		fmt.Printf("连接实时 L2 增量流: %s\n", url)
		resp, err := (&http.Client{Timeout: 0}).Get(url)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
		for sc.Scan() {
			fmt.Println(sc.Text())
		}
		return sc.Err()
	}

	srv := NewReverseBridgeServer(*listenAddr, *localAddr)
	if err := srv.Start(); err != nil {
		return err
	}
	fmt.Printf("局域网反向直连桥已启动: 监听 %s -> 本机映射 http://%s\n", *listenAddr, *localAddr)
	fmt.Println("使用示例: TDX_AGENT_HOST=vold tdx-cli health")
	tk := time.NewTicker(10 * time.Second)
	defer tk.Stop()
	for range tk.C {
		st := srv.Status()
		if st["connected"].(bool) {
			fmt.Printf("[%s] 已连接 %s (%s) | RTT=%dms | active=%d total=%d rx=%.2fMB\n",
				time.Now().Format("15:04:05"), st["peer_name"], st["peer_addr"],
				st["rtt_ms"], st["active_conns"], st["total_conns"],
				float64(st["bytes_rx"].(int64))/(1024*1024))
		}
	}
	return nil
}
