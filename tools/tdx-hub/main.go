package main

import (
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed index.html
var indexHTML []byte

const hubVersion = "0.2.0"

var (
	startTime = time.Now()

	cacheMu       sync.RWMutex
	cachedNotices *NoticesPayload
	cachedLimitUp *LimitUpPayload

	tdxAgentMu   sync.RWMutex
	tdxAgentBase string // e.g. http://10.211.55.5:19876
)

func chinaLoc() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}

func isTradingTime(now time.Time) bool {
	wd := now.Weekday()
	if wd == time.Saturday || wd == time.Sunday {
		return false
	}
	hm := now.Hour()*100 + now.Minute()
	return (hm >= 914 && hm <= 1132) || (hm >= 1259 && hm <= 1505)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func detectTdxAgentBase(flagHost string) string {
	host := strings.TrimSpace(flagHost)
	if host == "" {
		host = strings.TrimSpace(os.Getenv("TDX_AGENT_HOST"))
	}
	if host == "" && runtime.GOOS == "darwin" {
		if out, err := exec.Command("/usr/local/bin/prlctl", "list", "-a", "-f").Output(); err == nil {
			ipRe := regexp.MustCompile(`\b(\d{1,3}(?:\.\d{1,3}){3})\b`)
			for _, line := range strings.Split(string(out), "\n") {
				if strings.Contains(line, "running") {
					if m := ipRe.FindStringSubmatch(line); len(m) == 2 {
						host = m[1]
						break
					}
				}
			}
		}
	}
	if host == "" {
		return ""
	}
	if strings.HasPrefix(host, "http://") || strings.HasPrefix(host, "https://") {
		return strings.TrimRight(host, "/")
	}
	if strings.Contains(host, ":") {
		return "http://" + host
	}
	return "http://" + host + ":19876"
}

func toTdxKey(code string) string {
	c := strings.TrimSpace(code)
	if len(c) == 7 && (c[0] == '0' || c[0] == '1' || c[0] == '2') {
		return c
	}
	if len(c) != 6 {
		return ""
	}
	switch c[0] {
	case '6', '5':
		return "1" + c
	case '8', '4', '9':
		return "2" + c
	default:
		return "0" + c
	}
}

func refreshNoticesCache() {
	res, err := fetchNotices([]string{"严重异常波动", "停牌核查"}, 7)
	if err != nil {
		log.Printf("[notices] refresh error: %v", err)
		return
	}
	cacheMu.Lock()
	cachedNotices = res
	cacheMu.Unlock()
	log.Printf("[notices] refreshed: %d items", res.Count)
}

func refreshLimitUpCache() {
	res, err := fetchLimitUp()
	if err != nil {
		log.Printf("[limit-up] refresh error: %v", err)
		return
	}
	cacheMu.Lock()
	cachedLimitUp = res
	cacheMu.Unlock()
	log.Printf("[limit-up] refreshed: %d ZT / %d ZB / %d DT (seal %.1f%%, %s)",
		res.Stats.LimitUpCount, res.Stats.BrokenCount, res.Stats.LimitDownCount, res.Stats.SealRate, res.TradeDate)
}

func startBackgroundRefresh() {
	go func() {
		refreshNoticesCache()
		t := time.NewTicker(60 * time.Second)
		for range t.C {
			refreshNoticesCache()
		}
	}()
	go func() {
		refreshLimitUpCache()
		loc := chinaLoc()
		for {
			wait := 120 * time.Second
			if isTradingTime(time.Now().In(loc)) {
				wait = 15 * time.Second
			}
			time.Sleep(wait)
			refreshLimitUpCache()
		}
	}()
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	cacheMu.RLock()
	nCnt, nUpd := 0, ""
	if cachedNotices != nil {
		nCnt, nUpd = cachedNotices.Count, cachedNotices.UpdatedAt
	}
	lCnt, lUpd := 0, ""
	if cachedLimitUp != nil {
		lCnt, lUpd = cachedLimitUp.Count, cachedLimitUp.UpdatedAt
	}
	cacheMu.RUnlock()

	tdxAgentMu.RLock()
	agentBase := tdxAgentBase
	tdxAgentMu.RUnlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                  true,
		"service":             "tdx-hub",
		"version":             hubVersion,
		"uptime_sec":          int(time.Since(startTime).Seconds()),
		"notices_count":       nCnt,
		"notices_updated_at":  nUpd,
		"limit_up_count":      lCnt,
		"limit_up_updated_at": lUpd,
		"tdx_agent_ready":     agentBase != "",
		"tdx_agent_base":      agentBase,
		"endpoints": []string{
			"GET /",
			"GET /health",
			"GET /api/notices?days=7&keywords=严重异常波动,停牌核查&refresh=0",
			"GET /api/limit-up?refresh=0",
			"GET /api/switch?code=000158",
		},
	})
}

func handleNotices(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	daysStr := strings.TrimSpace(q.Get("days"))
	kwStr := strings.TrimSpace(q.Get("keywords"))
	forceRefresh := q.Get("refresh") == "1"

	if daysStr == "" && kwStr == "" && !forceRefresh {
		cacheMu.RLock()
		c := cachedNotices
		cacheMu.RUnlock()
		if c != nil {
			writeJSON(w, http.StatusOK, c)
			return
		}
	}

	days := 7
	if daysStr != "" {
		if v, err := strconv.Atoi(daysStr); err == nil && v > 0 {
			days = v
		}
	}
	keywords := []string{"严重异常波动", "停牌核查"}
	if kwStr != "" {
		keywords = strings.Split(kwStr, ",")
	}
	res, err := fetchNotices(keywords, days)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "err": err.Error()})
		return
	}
	if days == 7 && kwStr == "" {
		cacheMu.Lock()
		cachedNotices = res
		cacheMu.Unlock()
	}
	writeJSON(w, http.StatusOK, res)
}

func handleLimitUp(w http.ResponseWriter, r *http.Request) {
	forceRefresh := r.URL.Query().Get("refresh") == "1"
	if !forceRefresh {
		cacheMu.RLock()
		c := cachedLimitUp
		cacheMu.RUnlock()
		if c != nil {
			writeJSON(w, http.StatusOK, c)
			return
		}
	}
	res, err := fetchLimitUp()
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "err": err.Error()})
		return
	}
	cacheMu.Lock()
	cachedLimitUp = res
	cacheMu.Unlock()
	writeJSON(w, http.StatusOK, res)
}

func handleSwitch(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	if code == "" {
		code = r.URL.Query().Get("key")
	}
	key := toTdxKey(code)
	if key == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "err": "invalid code/key"})
		return
	}

	tdxAgentMu.RLock()
	base := tdxAgentBase
	tdxAgentMu.RUnlock()
	if base == "" {
		// Retry lazy detection on macOS in case Parallels VM started after tdx-hub
		if detected := detectTdxAgentBase(""); detected != "" {
			tdxAgentMu.Lock()
			tdxAgentBase = detected
			tdxAgentMu.Unlock()
			base = detected
		}
	}
	if base == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "err": "tdx-agent not configured"})
		return
	}

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(fmt.Sprintf("%s/switch?key=%s", base, key))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "err": err.Error()})
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   resp.StatusCode == http.StatusOK,
		"key":  key,
		"resp": strings.TrimSpace(string(body)),
	})
}

func handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(indexHTML)
}

func main() {
	addr := flag.String("addr", "127.0.0.1:18900", "HTTP listen address")
	agentFlag := flag.String("tdx-agent", "", "Optional tdx-agent host or URL (auto-detects Parallels VM on macOS)")
	flag.Parse()

	if base := detectTdxAgentBase(*agentFlag); base != "" {
		tdxAgentBase = base
		log.Printf("[tdx-agent] linked: %s", base)
	}

	startBackgroundRefresh()

	mux := http.NewServeMux()
	mux.HandleFunc("/", handleIndex)
	mux.HandleFunc("/health", handleHealth)
	mux.HandleFunc("/api/notices", handleNotices)
	mux.HandleFunc("/api/limit-up", handleLimitUp)
	mux.HandleFunc("/api/switch", handleSwitch)

	log.Printf("tdx-hub v%s listening on %s", hubVersion, *addr)
	log.Fatal(http.ListenAndServe(*addr, mux))
}
