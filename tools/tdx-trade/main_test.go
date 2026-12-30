package main

import (
	"math"
	"strings"
	"testing"
)

func buildMockTencentPayload(code, name, now, prev, ts, up, dn string) string {
	parts := make([]string, 52)
	parts[0] = `v_mock="1`
	parts[1] = name
	parts[2] = code
	parts[3] = now
	parts[4] = prev
	parts[30] = ts
	parts[47] = up
	parts[48] = dn
	return strings.Join(parts, "~")
}

func approxEq(a, b float64) bool {
	return math.Abs(a-b) < 1e-6
}

func TestParseTencentQuotePreOpenRollover(t *testing.T) {
	// Exact real-world case from 2026-12-30 09:05 before 09:15 call auction:
	// sh601988 closed at 6.97 on 2026-12-29 (prev 6.94, yesterday limits 7.63 / 6.25).
	// True 2026-12-30 limits must be 7.67 / 6.27 and cacheable=false.
	payload := buildMockTencentPayload("601988", "中国银行", "6.97", "6.94", "20261229161412", "7.63", "6.25")
	q, cacheable, err := parseTencentQuote("sh", "601988", "中国银行", payload, "20261230")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if cacheable {
		t.Fatalf("expected cacheable=false for stale pre-09:15 quote")
	}
	if !approxEq(q.PrevClose, 6.97) || !approxEq(q.LimitUp, 7.67) || !approxEq(q.LimitDown, 6.27) {
		t.Fatalf("got prev=%.2f up=%.2f dn=%.2f, want 6.97 / 7.67 / 6.27", q.PrevClose, q.LimitUp, q.LimitDown)
	}
}

func TestParseTencentQuoteLiveSession(t *testing.T) {
	payload := buildMockTencentPayload("601988", "中国银行", "6.98", "6.97", "20261230091503", "7.67", "6.27")
	q, cacheable, err := parseTencentQuote("sh", "601988", "中国银行", payload, "20261230")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !cacheable {
		t.Fatalf("expected cacheable=true once quote timestamp matches today")
	}
	if !approxEq(q.Now, 6.98) || !approxEq(q.PrevClose, 6.97) || !approxEq(q.LimitUp, 7.67) || !approxEq(q.LimitDown, 6.27) {
		t.Fatalf("unexpected live quote values: %+v", q)
	}
}

func TestParseTencentQuoteChiNextETFAndBSE(t *testing.T) {
	// 20% ETF (159915) with 3 decimals pre-09:15 rollover
	etfPayload := buildMockTencentPayload("159915", "创业板ETF", "2.215", "2.200", "20261229150003", "2.640", "1.760")
	qETF, cacheable, err := parseTencentQuote("sz", "159915", "创业板ETF", etfPayload, "20261230")
	if err != nil || cacheable {
		t.Fatalf("etf err=%v cacheable=%v", err, cacheable)
	}
	if !approxEq(qETF.LimitUp, 2.658) || !approxEq(qETF.LimitDown, 1.772) {
		t.Fatalf("etf got up=%.3f dn=%.3f, want 2.658 / 1.772", qETF.LimitUp, qETF.LimitDown)
	}

	// BSE 30% stock when Tencent returns -1 / -1 or stale session
	bsePayload := buildMockTencentPayload("920522", "纳科诺尔", "18.21", "18.00", "20261229150000", "-1", "-1")
	qBSE, _, err := parseTencentQuote("bj", "920522", "纳科诺尔", bsePayload, "20261230")
	if err != nil {
		t.Fatalf("bse err=%v", err)
	}
	if !approxEq(qBSE.LimitUp, 23.67) || !approxEq(qBSE.LimitDown, 12.75) {
		t.Fatalf("bse got up=%.2f dn=%.2f, want 23.67 / 12.75", qBSE.LimitUp, qBSE.LimitDown)
	}
}
