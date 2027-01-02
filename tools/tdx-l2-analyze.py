#!/usr/bin/env python3
"""
tdx-l2-analyze — Fast Level-2 逐笔委托 + 逐笔成交 X-ray analyzer for AI Agents & CLI.
Reads archived .csv.gz (and companion _trades.csv.gz when available) from:
  ~/GoogleDrive/AntigravityArchive/02-Trading-and-Research/tdx_l2_cache/
and outputs a compact, high-signal report (or --json) in ~3-5 seconds without flooding LLM context.

Features:
  1. Companion _trades.csv.gz (逐笔成交) auto-detection for 100% exact active B/S turnover & OHLC+VWAP
     (with automatic fallback to limit-orderbook matching simulation when only orders exist).
  2. Coverage integrity check (flags early-morning truncation >09:15:05 and unmatched cancels).
  3. 5-tier capital net order analysis (placed - matched cancelled).
  4. 9-period intraday battle breakdown.
  5. Periodic TWAP / Pegged-Algo execution detector (non-round lot fixed-interval bursts + idx lead/lag
     re-quote check + 100-trial 10s-block Fisher-Yates permutation null-model benchmark).
  6. Super-order (>=800w RMB) tracker with exact matched cancel timestamp & latency.
"""
import argparse
import bisect
import concurrent.futures
import csv
import glob
import gzip
import json
import os
import sys
from collections import defaultdict


def default_cache_dir() -> str:
    env = os.environ.get("TDX_L2_CACHE_DIR", "").strip()
    if env and os.path.isdir(env):
        return env
    home = os.path.expanduser("~")
    gd = os.path.join(home, "GoogleDrive", "AntigravityArchive", "02-Trading-and-Research", "tdx_l2_cache")
    if os.path.isdir(gd):
        return gd
    return os.path.join(home, ".tdx_local_data", "l2_cache")


def list_archives(cache_dir: str):
    files = sorted(glob.glob(os.path.join(cache_dir, "*.csv.gz")), reverse=True)
    bnames = {os.path.basename(p) for p in files}
    items = []
    for p in files:
        bn = os.path.basename(p)
        if (
            bn.endswith("_trades.csv.gz")
            or bn.endswith("_book.csv.gz")
            or bn.endswith("_ticks.csv.gz")
            or bn.endswith(".am.csv.gz")
        ):
            continue
        base = bn[:-7]
        date_s, stock_s = ("", base)
        if "_" in base:
            date_s, stock_s = base.split("_", 1)
        t_bn = f"{base}_trades.csv.gz"
        b_bn = f"{base}_book.csv.gz"
        k_bn = f"{base}_ticks.csv.gz"
        has_trades = t_bn in bnames
        has_book = b_bn in bnames
        has_ticks = k_bn in bnames
        items.append({
            "file": bn,
            "path": p,
            "date": date_s,
            "stock": stock_s,
            "size_mb": round(os.path.getsize(p) / (1024 * 1024), 2),
            "has_trades": has_trades,
            "has_book": has_book,
            "has_ticks": has_ticks,
            "trades_path": os.path.join(cache_dir, t_bn) if has_trades else "",
            "book_path": os.path.join(cache_dir, b_bn) if has_book else "",
            "ticks_path": os.path.join(cache_dir, k_bn) if has_ticks else "",
        })
    return items


def resolve_target_file(query: str, date_filter: str, cache_dir: str) -> str:
    if os.path.isfile(query):
        return query
    items = list_archives(cache_dir)
    q = query.strip()
    for it in items:
        if date_filter and it["date"] != date_filter:
            continue
        if it["stock"] == q or q in it["stock"] or q in it["file"]:
            return it["path"]
    raise FileNotFoundError(f"未在 {cache_dir} 找到匹配 '{query}' (date={date_filter or 'latest'}) 的 .csv.gz 归档文件")


def resolve_target_files(query: str, cache_dir: str, max_days: int = 5):
    """Return up to max_days chronological (oldest -> newest) archive paths matching query."""
    if os.path.isfile(query):
        return [query]
    items = list_archives(cache_dir)
    q = query.strip()
    exact = [it for it in items if it["stock"] == q]
    matched = exact if exact else [it for it in items if q in it["stock"] or q in it["file"]]
    if not matched:
        raise FileNotFoundError(f"未在 {cache_dir} 找到匹配 '{query}' 的 .csv.gz 归档文件")
    # items are sorted reverse by date; pick latest max_days then sort ascending
    picked = sorted(matched[:max_days], key=lambda x: x["date"])
    return [it["path"] for it in picked]


def to_sec(t: str) -> int:
    return int(t[0:2]) * 3600 + int(t[3:5]) * 60 + int(t[6:8])


def fmt_sec(sec: int) -> str:
    return f"{sec//3600:02d}:{(sec%3600)//60:02d}:{sec%60:02d}"


def solve_auction(buys: dict, sells: dict):
    prices = sorted(set(list(buys.keys()) + list(sells.keys())))
    best_p, best_vol, best_imb = 0.0, 0, 10**18
    for p in prices:
        cb = sum(sh for bp, sh in buys.items() if bp >= p and sh > 0)
        cs = sum(sh for sp, sh in sells.items() if sp <= p and sh > 0)
        v = min(cb, cs)
        imb = abs(cb - cs)
        if v > best_vol or (v == best_vol and v > 0 and imb < best_imb):
            best_vol, best_p, best_imb = v, p, imb
    return best_p, best_vol


def load_companion_trades(order_path: str, dec: int, first_order_t: str = "09:15:00"):
    if not order_path.endswith(".csv.gz"):
        return None
    t_path = order_path[:-7] + "_trades.csv.gz"
    if not os.path.isfile(t_path):
        return None

    t_cnt = 0
    open_p = close_p = high_p = pm_high = pre_close_exact = 0.0
    low_p = 999999.0
    high_t = low_t = pm_high_t = first_t = last_t = ""
    tot_sh = 0
    tot_amt = 0.0
    act_b_amt = act_s_amt = act_n_amt = 0.0
    big_b_amt = big_s_amt = 0.0  # >= 100w single snapshot/trade
    after_hours_amt = 0.0
    pre_auc_first_p = pre_auc_max_p = 0.0
    pre_auc_min_p = 999999.0
    open_auc_amt = 0.0
    gap_b_amt = gap_s_amt = 0.0
    gap_hi = 0.0
    gap_lo = 999999.0

    with gzip.open(t_path, "rt", encoding="utf-8") as f:
        rd = csv.reader(f)
        hdr = next(rd, None)
        if not hdr:
            return None
        has_phase = len(hdr) >= 8 and hdr[7] == "phase"
        has_pre = len(hdr) >= 9 and hdr[8] == "pre_close"
        for r in rd:
            if len(r) < 7:
                continue
            t = r[1]
            p = float(r[2])
            sh = int(r[5])
            bs = r[6].strip().upper()
            phase = r[7].strip() if (has_phase and len(r) >= 8) else (
                "pre_auction" if t < "09:25:00" else "after_hours" if t > "15:00:10" else "continuous"
            )
            if has_pre and len(r) >= 9 and pre_close_exact == 0.0:
                try:
                    pre_close_exact = float(r[8])
                except ValueError:
                    pass
            if p <= 0 or sh <= 0:
                continue
            amt = p * sh

            if phase == "pre_auction":
                if pre_auc_first_p == 0.0:
                    pre_auc_first_p = p
                if p > pre_auc_max_p:
                    pre_auc_max_p = p
                if p < pre_auc_min_p:
                    pre_auc_min_p = p
                continue
            if phase == "after_hours":
                after_hours_amt += amt
                continue

            # Regular trading session (09:25:00 ~ 15:00:05)
            if phase == "open_auction":
                open_auc_amt += amt
            if t_cnt == 0:
                first_t = t
                open_p = p
            last_t = t
            close_p = p
            t_cnt += 1
            tot_sh += sh
            tot_amt += amt
            if p > high_p:
                high_p, high_t = p, t
            if p < low_p:
                low_p, low_t = p, t
            if t >= "13:00:00" and p > pm_high:
                pm_high, pm_high_t = p, t
            if bs == "B":
                act_b_amt += amt
                if amt >= 1_000_000:
                    big_b_amt += amt
            elif bs == "S":
                act_s_amt += amt
                if amt >= 1_000_000:
                    big_s_amt += amt
            else:
                act_n_amt += amt

            if first_order_t > "09:15:10" and t < first_order_t:
                if bs == "B":
                    gap_b_amt += amt
                elif bs == "S":
                    gap_s_amt += amt
                if p > gap_hi:
                    gap_hi = p
                if p < gap_lo:
                    gap_lo = p

    if t_cnt == 0:
        return None
    out = {
        "trades_file": t_path,
        "trade_count": t_cnt,
        "time_range": f"{first_t} ~ {last_t}",
        "pre_close": round(pre_close_exact, dec) if pre_close_exact > 0 else 0.0,
        "open": round(open_p, dec),
        "open_auction_yi": round(open_auc_amt / 1e8, 2),
        "high": round(high_p, dec),
        "high_time": high_t,
        "low": round(low_p if low_p < 900000 else 0.0, dec),
        "low_time": low_t,
        "pm_high": round(pm_high, dec),
        "pm_high_time": pm_high_t,
        "close": round(close_p, dec),
        "vwap": round(tot_amt / tot_sh, dec) if tot_sh > 0 else 0.0,
        "turnover_yi": round(tot_amt / 1e8, 2),
        "volume_wan_sh": round(tot_sh / 1e4, 2),
        "active_buy_yi": round(act_b_amt / 1e8, 2),
        "active_sell_yi": round(act_s_amt / 1e8, 2),
        "neutral_auction_yi": round(act_n_amt / 1e8, 2),
        "active_net_yi": round((act_b_amt - act_s_amt) / 1e8, 2),
        "big_100w_active_buy_yi": round(big_b_amt / 1e8, 2),
        "big_100w_active_sell_yi": round(big_s_amt / 1e8, 2),
        "big_100w_active_net_yi": round((big_b_amt - big_s_amt) / 1e8, 2),
        "after_hours_yi": round(after_hours_amt / 1e8, 3),
    }
    if pre_auc_first_p > 0:
        out["call_auction_trial_range"] = f"{pre_auc_min_p:.{dec}f}~{pre_auc_max_p:.{dec}f}"
    if first_order_t > "09:15:10" and (gap_b_amt + gap_s_amt) > 0:
        out["early_gap_backfill"] = {
            "window": f"09:25:00 ~ {first_order_t}",
            "high": round(gap_hi, dec),
            "low": round(gap_lo if gap_lo < 900000 else 0.0, dec),
            "active_buy_yi": round(gap_b_amt / 1e8, 2),
            "active_sell_yi": round(gap_s_amt / 1e8, 2),
            "active_net_yi": round((gap_b_amt - gap_s_amt) / 1e8, 2),
        }
    return out


def load_companion_ticks(order_path: str, dec: int, orders_by_seq: dict = None, top_n: int = 12):
    """
    Load single-trade Level-2 executions (_ticks.csv.gz, #FUNC_Tick2) containing buy_seq & sell_seq:
      1. Reconstruct aggressive institutional sweeps by order sequence ID.
      2. Full-scope seq-joined flow (orders <-> ticks): Active + Passive fills tiered by parent order size,
         plus Big-Order VWAP vs Retail VWAP and Top filled passive walls.
      3. Suspected block-cross / self-trade detector (<=2s paired fills >=300w RMB).
      4. Price-level Big-Order vs Retail cost profile (7 bands).
      5. Hidden split-order burst clustering (3s rapid mid-order sweeps <100w each, >=200w total).
    """
    if not order_path.endswith(".csv.gz"):
        return None
    k_path = order_path[:-7] + "_ticks.csv.gz"
    if not os.path.isfile(k_path):
        return None
    if orders_by_seq is None:
        orders_by_seq = {}

    # Pass 1: stream all regular ticks into compact list & accumulate per-seq filled totals
    raw_ticks = []  # (sec, t, p, sh, amt, bs, bseq, sseq)
    tick_cnt = 0
    first_t = last_t = ""
    act_b_amt = act_s_amt = act_n_amt = after_amt = 0.0
    bseq_tot_amt = defaultdict(float)
    sseq_tot_amt = defaultdict(float)
    bseq_tot_sh = defaultdict(int)
    sseq_tot_sh = defaultdict(int)
    # Reconstruct aggressive orders: seq -> [first_t, p_min, p_max, sh, amt, fills]
    agg_buy = {}
    agg_sell = {}
    # Track pair fills (bseq, sseq) -> [amt, sh, first_t, last_p] for cross/self-trade detection
    pair_fills = defaultdict(lambda: [0.0, 0, "", 0.0])
    min_px = 1e18
    max_px = 0.0

    with gzip.open(k_path, "rt", encoding="utf-8") as f:
        rd = csv.reader(f)
        hdr = next(rd, None)
        if not hdr:
            return None
        for r in rd:
            if len(r) < 9:
                continue
            t = r[1]
            p = float(r[2])
            sh = int(r[5])
            bs = r[6].strip().upper()
            bseq = int(r[7])
            sseq = int(r[8])
            if p <= 0 or sh <= 0:
                continue
            amt = p * sh
            if t > "15:00:05":
                after_amt += amt
                continue
            if tick_cnt == 0:
                first_t = t
            last_t = t
            tick_cnt += 1
            sec = to_sec(t)
            if p < min_px: min_px = p
            if p > max_px: max_px = p
            raw_ticks.append((sec, t, p, sh, amt, bs, bseq, sseq))

            if bseq > 0:
                bseq_tot_amt[bseq] += amt
                bseq_tot_sh[bseq] += sh
            if sseq > 0:
                sseq_tot_amt[sseq] += amt
                sseq_tot_sh[sseq] += sh
            if bseq > 0 and sseq > 0 and amt >= 500_000:
                pf = pair_fills[(bseq, sseq)]
                pf[0] += amt
                pf[1] += sh
                if not pf[2]:
                    pf[2] = t
                pf[3] = p

            if bs == "B":
                act_b_amt += amt
                if bseq > 0:
                    rec = agg_buy.get(bseq)
                    if rec is None:
                        agg_buy[bseq] = [t, p, p, sh, amt, 1]
                    else:
                        if p < rec[1]: rec[1] = p
                        if p > rec[2]: rec[2] = p
                        rec[3] += sh
                        rec[4] += amt
                        rec[5] += 1
            elif bs == "S":
                act_s_amt += amt
                if sseq > 0:
                    rec = agg_sell.get(sseq)
                    if rec is None:
                        agg_sell[sseq] = [t, p, p, sh, amt, 1]
                    else:
                        if p < rec[1]: rec[1] = p
                        if p > rec[2]: rec[2] = p
                        rec[3] += sh
                        rec[4] += amt
                        rec[5] += 1
            else:
                act_n_amt += amt

    if tick_cnt == 0:
        return None

    # Resolve true parent order size for every seq (max of placed order amt vs total filled amt)
    def parent_buy_amt(seq: int) -> float:
        oa = orders_by_seq[seq][6] if seq in orders_by_seq else 0.0
        fa = bseq_tot_amt.get(seq, 0.0)
        return oa if oa > fa else fa

    def parent_sell_amt(seq: int) -> float:
        oa = orders_by_seq[seq][6] if seq in orders_by_seq else 0.0
        fa = sseq_tot_amt.get(seq, 0.0)
        return oa if oa > fa else fa

    # Detect suspected block crosses / self-trades (both orders placed within <=2s, paired fill >=300w & >=60% of smaller parent)
    cross_list = []
    cross_pairs = set()
    cross_amt_tot = 0.0
    for (bseq, sseq), (p_amt, p_sh, pt, pp) in pair_fills.items():
        if p_amt < 3_000_000:
            continue
        bo = orders_by_seq.get(bseq)
        so = orders_by_seq.get(sseq)
        if bo is not None and so is not None:
            dt = abs(bo[2] - so[2])
            if dt <= 2:
                min_parent = min(max(bo[6], bseq_tot_amt[bseq]), max(so[6], sseq_tot_amt[sseq]))
                ratio = p_amt / max(1.0, min_parent)
                if ratio >= 0.60 or p_amt >= 5_000_000:
                    cross_pairs.add((bseq, sseq))
                    cross_amt_tot += p_amt
                    cross_list.append({
                        "time": pt, "price": round(pp, dec), "hands": p_sh // 100,
                        "amt_wan": round(p_amt / 1e4, 1), "dt_sec": dt,
                        "fill_ratio_pct": round(ratio * 100, 1),
                        "buy_seq": bseq, "sell_seq": sseq,
                    })
    cross_list.sort(key=lambda x: -x["amt_wan"])

    # Pass 2: Full-scope (Active + Passive) tiered execution flow, VWAP by cohort, and 7-band price profile
    # Tiers: 500w+, 100w+, 20_100w, lt_20w
    fs_b = {"500w": 0.0, "100w": 0.0, "20_100w": 0.0, "lt20w": 0.0}
    fs_s = {"500w": 0.0, "100w": 0.0, "20_100w": 0.0, "lt20w": 0.0}
    fs_b_nocross = {"500w": 0.0, "100w": 0.0}
    fs_s_nocross = {"500w": 0.0, "100w": 0.0}
    pas_b = {"500w": 0.0, "100w": 0.0}
    pas_s = {"500w": 0.0, "100w": 0.0}
    # Track largest filled passive walls: seq -> [first_t, p, sh, amt, fills]
    pas_buy_walls = {}
    pas_sell_walls = {}
    # Cohort VWAP accumulators: [amt, sh]
    vwap_big_b = [0.0, 0]
    vwap_big_s = [0.0, 0]
    vwap_ret_b = [0.0, 0]
    vwap_ret_s = [0.0, 0]

    # 7-band price profile
    n_bands = 7
    span_px = max_px - min_px
    band_step = span_px / n_bands if span_px > 0 else 0.0
    bands = [{"lo": min_px + i * band_step, "hi": min_px + (i + 1) * band_step,
              "amt": 0.0, "big_b": 0.0, "big_s": 0.0, "ret_b": 0.0, "ret_s": 0.0}
             for i in range(n_bands)]

    # Split-order burst tracking (continuous trading aggressive mid-orders <100w each)
    # Keep per-side list of (sec, p, amt, seq) for aggressive ticks whose parent < 100w
    mid_agg_b = []
    mid_agg_s = []

    b_parent_cache = {}
    s_parent_cache = {}

    for sec, t, p, sh, amt, bs, bseq, sseq in raw_ticks:
        if bseq not in b_parent_cache:
            b_parent_cache[bseq] = parent_buy_amt(bseq) if bseq > 0 else amt
        if sseq not in s_parent_cache:
            s_parent_cache[sseq] = parent_sell_amt(sseq) if sseq > 0 else amt
        ba = b_parent_cache[bseq]
        sa = s_parent_cache[sseq]
        is_cross = (bseq, sseq) in cross_pairs

        # Band index
        bi = 0 if band_step <= 0 else min(n_bands - 1, max(0, int((p - min_px) / band_step)))
        bd = bands[bi]
        bd["amt"] += amt

        # Buyer full-scope classification
        if ba >= 5_000_000:
            fs_b["500w"] += amt
            if not is_cross: fs_b_nocross["500w"] += amt
        if ba >= 1_000_000:
            fs_b["100w"] += amt
            if not is_cross: fs_b_nocross["100w"] += amt
            vwap_big_b[0] += amt; vwap_big_b[1] += sh
            bd["big_b"] += amt
            if bs == "S":  # Resting buy order passively absorbing active sell!
                pas_b["100w"] += amt
                if ba >= 5_000_000:
                    pas_b["500w"] += amt
                    rec = pas_buy_walls.get(bseq)
                    if rec is None:
                        pas_buy_walls[bseq] = [t, p, sh, amt, 1, ba]
                    else:
                        rec[2] += sh; rec[3] += amt; rec[4] += 1
        elif ba >= 200_000:
            fs_b["20_100w"] += amt
        else:
            fs_b["lt20w"] += amt
            vwap_ret_b[0] += amt; vwap_ret_b[1] += sh
            bd["ret_b"] += amt

        # Seller full-scope classification
        if sa >= 5_000_000:
            fs_s["500w"] += amt
            if not is_cross: fs_s_nocross["500w"] += amt
        if sa >= 1_000_000:
            fs_s["100w"] += amt
            if not is_cross: fs_s_nocross["100w"] += amt
            vwap_big_s[0] += amt; vwap_big_s[1] += sh
            bd["big_s"] += amt
            if bs == "B":  # Resting sell order passively absorbing active buy!
                pas_s["100w"] += amt
                if sa >= 5_000_000:
                    pas_s["500w"] += amt
                    rec = pas_sell_walls.get(sseq)
                    if rec is None:
                        pas_sell_walls[sseq] = [t, p, sh, amt, 1, sa]
                    else:
                        rec[2] += sh; rec[3] += amt; rec[4] += 1
        elif sa >= 200_000:
            fs_s["20_100w"] += amt
        else:
            fs_s["lt20w"] += amt
            vwap_ret_s[0] += amt; vwap_ret_s[1] += sh
            bd["ret_s"] += amt

        # Collect mid-sized aggressive orders for split-burst detection (continuous 09:30~14:57)
        if 34200 <= sec < 53820:
            if bs == "B" and 150_000 <= ba < 1_000_000 and bseq > 0:
                mid_agg_b.append((sec, t, p, amt, bseq))
            elif bs == "S" and 150_000 <= sa < 1_000_000 and sseq > 0:
                mid_agg_s.append((sec, t, p, amt, sseq))

    # Cluster hidden split-order bursts (3-second window, >=4 distinct mid-orders <100w, total >=250w)
    def find_split_bursts(ev_list, side_lbl: str):
        # First collapse per-seq into (first_sec, first_t, p_from, p_to, tot_amt, seq)
        by_seq = {}
        for sec, t, p, amt, seq in ev_list:
            rec = by_seq.get(seq)
            if rec is None:
                by_seq[seq] = [sec, t, p, p, amt, seq]
            else:
                if p < rec[2]: rec[2] = p
                if p > rec[3]: rec[3] = p
                rec[4] += amt
        ords = sorted(by_seq.values(), key=lambda x: x[0])
        bursts = []
        i = 0
        n = len(ords)
        while i < n:
            j = i
            t0 = ords[i][0]
            while j < n and ords[j][0] - t0 <= 3:
                j += 1
            cnt = j - i
            if cnt >= 4:
                sub = ords[i:j]
                tot_a = sum(x[4] for x in sub)
                if tot_a >= 2_500_000:
                    p_lo = min(x[2] for x in sub)
                    p_hi = max(x[3] for x in sub)
                    bursts.append({
                        "time": sub[0][1], "side": side_lbl,
                        "orders": cnt, "amt_wan": round(tot_a / 1e4, 1),
                        "avg_order_wan": round((tot_a / cnt) / 1e4, 1),
                        "price_range": f"{p_lo:.{dec}f}~{p_hi:.{dec}f}",
                    })
                    i = j
                    continue
            i += 1
        return bursts

    bursts_b = find_split_bursts(mid_agg_b, "B")
    bursts_s = find_split_bursts(mid_agg_s, "S")
    burst_b_yi = sum(x["amt_wan"] for x in bursts_b) / 1e4
    burst_s_yi = sum(x["amt_wan"] for x in bursts_s) / 1e4
    top_bursts = sorted(bursts_b + bursts_s, key=lambda x: -x["amt_wan"])[:8]

    # Top passive filled walls (>=500w parent order, >=200w actually filled passively)
    top_pas_walls = []
    for bseq, (t, p, sh, amt, fills, parent_a) in pas_buy_walls.items():
        if amt >= 2_000_000:
            top_pas_walls.append({
                "time": t, "side": "B", "price": round(p, dec),
                "filled_hands": sh // 100, "filled_wan": round(amt / 1e4, 1),
                "parent_wan": round(parent_a / 1e4, 1), "fills": fills, "seq": bseq,
            })
    for sseq, (t, p, sh, amt, fills, parent_a) in pas_sell_walls.items():
        if amt >= 2_000_000:
            top_pas_walls.append({
                "time": t, "side": "S", "price": round(p, dec),
                "filled_hands": sh // 100, "filled_wan": round(amt / 1e4, 1),
                "parent_wan": round(parent_a / 1e4, 1), "fills": fills, "seq": sseq,
            })
    top_pas_walls.sort(key=lambda x: -x["filled_wan"])
    top_pas_walls = sorted(top_pas_walls[:8], key=lambda x: x["time"])

    # Price profile formatting
    tot_reg = act_b_amt + act_s_amt + act_n_amt
    profile_out = []
    for bd in bands:
        if bd["amt"] <= 0:
            continue
        profile_out.append({
            "price_band": f"{bd['lo']:.{dec}f}~{bd['hi']:.{dec}f}",
            "turnover_yi": round(bd["amt"] / 1e8, 2),
            "share_pct": round(bd["amt"] * 100.0 / max(1.0, tot_reg), 1),
            "big100_net_yi": round((bd["big_b"] - bd["big_s"]) / 1e8, 2),
            "retail_net_yi": round((bd["ret_b"] - bd["ret_s"]) / 1e8, 2),
        })

    b_100w = sum(v[4] for v in agg_buy.values() if v[4] >= 1_000_000)
    s_100w = sum(v[4] for v in agg_sell.values() if v[4] >= 1_000_000)
    b_500w = sum(v[4] for v in agg_buy.values() if v[4] >= 5_000_000)
    s_500w = sum(v[4] for v in agg_sell.values() if v[4] >= 5_000_000)

    sweeps = []
    for bseq, (t, p0, p1, sh, amt, fills) in agg_buy.items():
        if amt >= 3_000_000:
            sweeps.append({
                "time": t, "side": "B", "price_from": round(p0, dec), "price_to": round(p1, dec),
                "hands": sh // 100, "amt_wan": round(amt / 1e4, 1), "swept_fills": fills, "seq": bseq,
            })
    for sseq, (t, p0, p1, sh, amt, fills) in agg_sell.items():
        if amt >= 3_000_000:
            sweeps.append({
                "time": t, "side": "S", "price_from": round(p1, dec), "price_to": round(p0, dec),
                "hands": sh // 100, "amt_wan": round(amt / 1e4, 1), "swept_fills": fills, "seq": sseq,
            })
    sweeps.sort(key=lambda x: -x["amt_wan"])
    top_sweeps = sorted(sweeps[:top_n], key=lambda x: x["time"])

    nb = max(1, len(bseq_tot_amt))
    ns = max(1, len(sseq_tot_amt))
    avg_b_wan = (tot_reg / nb) / 1e4
    avg_s_wan = (tot_reg / ns) / 1e4

    # Build lightweight sec->price lookup from ticks (fallback if _book missing)
    tick_sec_px = []
    last_sec = -1
    for sec, _, p, _, _, _, _, _ in raw_ticks:
        if sec != last_sec:
            tick_sec_px.append((sec, p))
            last_sec = sec

    return {
        "ticks_file": k_path,
        "tick_count": tick_cnt,
        "time_range": f"{first_t} ~ {last_t}",
        "turnover_yi": round(tot_reg / 1e8, 2),
        "after_hours_yi": round(after_amt / 1e8, 3),
        "active_buy_yi": round(act_b_amt / 1e8, 2),
        "active_sell_yi": round(act_s_amt / 1e8, 2),
        "neutral_auction_yi": round(act_n_amt / 1e8, 2),
        "active_net_yi": round((act_b_amt - act_s_amt) / 1e8, 2),
        "unique_buy_orders": len(bseq_tot_amt),
        "unique_sell_orders": len(sseq_tot_amt),
        "avg_buy_order_wan": round(avg_b_wan, 2),
        "avg_sell_order_wan": round(avg_s_wan, 2),
        "sell_to_buy_size_ratio": round(avg_s_wan / max(0.0001, avg_b_wan), 2),
        "reconstructed_100w_buy_yi": round(b_100w / 1e8, 2),
        "reconstructed_100w_sell_yi": round(s_100w / 1e8, 2),
        "reconstructed_100w_net_yi": round((b_100w - s_100w) / 1e8, 2),
        "reconstructed_500w_buy_yi": round(b_500w / 1e8, 2),
        "reconstructed_500w_sell_yi": round(s_500w / 1e8, 2),
        "reconstructed_500w_net_yi": round((b_500w - s_500w) / 1e8, 2),
        "top_reconstructed_sweeps": top_sweeps,
        # New V2 deep institutional dimensions
        "full_scope_flow": {
            "ge_500w_buy_yi": round(fs_b["500w"] / 1e8, 2),
            "ge_500w_sell_yi": round(fs_s["500w"] / 1e8, 2),
            "ge_500w_net_yi": round((fs_b["500w"] - fs_s["500w"]) / 1e8, 2),
            "ge_500w_net_ex_cross_yi": round((fs_b_nocross["500w"] - fs_s_nocross["500w"]) / 1e8, 2),
            "ge_100w_buy_yi": round(fs_b["100w"] / 1e8, 2),
            "ge_100w_sell_yi": round(fs_s["100w"] / 1e8, 2),
            "ge_100w_net_yi": round((fs_b["100w"] - fs_s["100w"]) / 1e8, 2),
            "ge_100w_net_ex_cross_yi": round((fs_b_nocross["100w"] - fs_s_nocross["100w"]) / 1e8, 2),
            "mid_20_100w_net_yi": round((fs_b["20_100w"] - fs_s["20_100w"]) / 1e8, 2),
            "retail_lt_20w_net_yi": round((fs_b["lt20w"] - fs_s["lt20w"]) / 1e8, 2),
            "passive_100w_buy_yi": round(pas_b["100w"] / 1e8, 2),
            "passive_100w_sell_yi": round(pas_s["100w"] / 1e8, 2),
            "passive_100w_net_yi": round((pas_b["100w"] - pas_s["100w"]) / 1e8, 2),
            "passive_500w_buy_yi": round(pas_b["500w"] / 1e8, 2),
            "passive_500w_sell_yi": round(pas_s["500w"] / 1e8, 2),
            "passive_500w_net_yi": round((pas_b["500w"] - pas_s["500w"]) / 1e8, 2),
            "big100_buy_vwap": round(vwap_big_b[0] / vwap_big_b[1], dec) if vwap_big_b[1] > 0 else 0.0,
            "big100_sell_vwap": round(vwap_big_s[0] / vwap_big_s[1], dec) if vwap_big_s[1] > 0 else 0.0,
            "big100_buy_shares": vwap_big_b[1],
            "big100_buy_amt_raw": vwap_big_b[0],
            "retail_buy_vwap": round(vwap_ret_b[0] / vwap_ret_b[1], dec) if vwap_ret_b[1] > 0 else 0.0,
            "retail_sell_vwap": round(vwap_ret_s[0] / vwap_ret_s[1], dec) if vwap_ret_s[1] > 0 else 0.0,
            "top_passive_walls": top_pas_walls,
        },
        "suspected_crosses": {
            "count": len(cross_list),
            "total_yi": round(cross_amt_tot / 1e8, 2),
            "top": cross_list[:6],
        },
        "price_profile": profile_out,
        "split_order_bursts": {
            "buy_bursts": len(bursts_b),
            "buy_yi": round(burst_b_yi, 2),
            "sell_bursts": len(bursts_s),
            "sell_yi": round(burst_s_yi, 2),
            "net_yi": round(burst_b_yi - burst_s_yi, 2),
            "top": top_bursts,
        },
        "_tick_sec_px": tick_sec_px,
    }


def load_companion_book(order_path: str, dec: int):
    """
    Load 3-second 10-level order book & Top-50 Bid1/Ask1 order queue snapshots (_book.csv.gz),
    analyzing limit-up/limit-down seal queue concentration, largest resting head-of-queue walls,
    and closing orderbook imbalance.
    """
    if not order_path.endswith(".csv.gz"):
        return None
    b_path = order_path[:-7] + "_book.csv.gz"
    if not os.path.isfile(b_path):
        return None

    def parse_q(s: str):
        if not s:
            return []
        return [int(x) for x in s.split("|") if x]

    frames = 0
    first_t = last_t = ""
    up_seals = 0
    dn_seals = 0
    up_events = 0
    dn_events = 0
    in_up = in_dn = False
    up_first_info = None
    up_peak_info = None
    dn_first_info = None
    dn_peak_info = None
    max_head_bid = None  # (sh, t, px, b1_v, b1_ord, top5)
    max_head_ask = None  # (sh, t, px, a1_v, a1_ord, top5)
    last_snap = None
    # Microstructure OBI-5 / OBI-10 & Level-1 OFI (Cont-Kukanov-Stoikov)
    seg_obi5 = {"am": [0.0, 0], "pm": [0.0, 0], "tail": [0.0, 0]}
    seg_obi10 = {"am": [0.0, 0], "pm": [0.0, 0], "tail": [0.0, 0]}
    seg_ofi = {"am": 0.0, "pm": 0.0, "tail": 0.0}  # in hands
    prev_b1 = None  # (p, v, seg)
    prev_a1 = None
    book_sec_px = []

    with gzip.open(b_path, "rt", encoding="utf-8") as f:
        rd = csv.reader(f)
        hdr = next(rd, None)
        if not hdr or len(hdr) < 56:
            return None
        for r in rd:
            if len(r) < 56:
                continue
            t = r[1]
            px = float(r[2])
            tot_bid = int(r[6])
            avg_bid = float(r[7])
            tot_ask = int(r[8])
            avg_ask = float(r[9])
            can_bid = int(r[10])
            can_ask = int(r[11])
            b1_p, b1_v = float(r[12]), int(r[13])
            a1_p, a1_v = float(r[32]), int(r[33])
            b1_ord = int(r[52])
            b1_q = parse_q(r[53])
            a1_ord = int(r[54])
            a1_q = parse_q(r[55])

            if frames == 0:
                first_t = t
            last_t = t
            frames += 1

            if px > 0 and t <= "15:00:05":
                book_sec_px.append((to_sec(t), px))

            if t >= "09:30:00" and t < "14:57:00":
                seg = "am" if t <= "11:30:05" else ("tail" if t >= "14:30:00" else "pm")
                # 5-level and 10-level depth (cols 12..31 are b1_p,b1_v..b10_p,b10_v; 32..51 are a1_p,a1_v..a10_p,a10_v)
                b5_v = sum(int(r[13 + 2 * i]) for i in range(5))
                a5_v = sum(int(r[33 + 2 * i]) for i in range(5))
                b10_v = b5_v + sum(int(r[13 + 2 * i]) for i in range(5, 10))
                a10_v = a5_v + sum(int(r[33 + 2 * i]) for i in range(5, 10))
                if b5_v + a5_v > 0:
                    seg_obi5[seg][0] += (b5_v - a5_v) / (b5_v + a5_v)
                    seg_obi5[seg][1] += 1
                if b10_v + a10_v > 0:
                    seg_obi10[seg][0] += (b10_v - a10_v) / (b10_v + a10_v)
                    seg_obi10[seg][1] += 1
                # Level-1 OFI (skip across lunch break)
                if prev_b1 is not None and not (prev_b1[2] == "am" and seg != "am"):
                    pb_p, pb_v, _ = prev_b1
                    pa_p, pa_v, _ = prev_a1
                    e_b = b1_v if b1_p > pb_p else ((b1_v - pb_v) if b1_p == pb_p else -pb_v)
                    e_a = -pa_v if a1_p > pa_p else ((a1_v - pa_v) if a1_p == pa_p else a1_v)
                    seg_ofi[seg] += (e_b - e_a) / 100.0
                prev_b1 = (b1_p, b1_v, seg)
                prev_a1 = (a1_p, a1_v, seg)

            if t >= "09:30:00" and t <= "15:00:05":
                # Limit-up sealed: Bid1 has volume and Ask1..Ask10 are empty (a1_v == 0)
                is_up_seal = b1_v > 0 and a1_v == 0 and b1_p > 0
                is_dn_seal = a1_v > 0 and b1_v == 0 and a1_p > 0

                if is_up_seal:
                    up_seals += 1
                    top5_h = [round(x / 100) for x in b1_q[:5]]
                    top10_pct = round(sum(b1_q[:10]) * 100.0 / max(1, b1_v), 1)
                    info = {
                        "time": t, "price": round(b1_p, dec),
                        "seal_hands": b1_v // 100,
                        "seal_yi": round(b1_p * b1_v / 1e8, 2),
                        "orders": b1_ord,
                        "top5_hands": top5_h,
                        "top10_conc_pct": top10_pct,
                    }
                    if not in_up:
                        up_events += 1
                        in_up = True
                        if up_first_info is None:
                            up_first_info = info
                    if up_peak_info is None or info["seal_hands"] > up_peak_info["seal_hands"]:
                        up_peak_info = info
                else:
                    in_up = False

                if is_dn_seal:
                    dn_seals += 1
                    top5_h = [round(x / 100) for x in a1_q[:5]]
                    top10_pct = round(sum(a1_q[:10]) * 100.0 / max(1, a1_v), 1)
                    info = {
                        "time": t, "price": round(a1_p, dec),
                        "seal_hands": a1_v // 100,
                        "seal_yi": round(a1_p * a1_v / 1e8, 2),
                        "orders": a1_ord,
                        "top5_hands": top5_h,
                        "top10_conc_pct": top10_pct,
                    }
                    if not in_dn:
                        dn_events += 1
                        in_dn = True
                        if dn_first_info is None:
                            dn_first_info = info
                    if dn_peak_info is None or info["seal_hands"] > dn_peak_info["seal_hands"]:
                        dn_peak_info = info
                else:
                    in_dn = False

                if b1_q:
                    mx_b = max(b1_q[:10])
                    if max_head_bid is None or mx_b > max_head_bid[0]:
                        max_head_bid = (mx_b, t, b1_p, b1_v, b1_ord, [round(x / 100) for x in b1_q[:5]])
                if a1_q:
                    mx_a = max(a1_q[:10])
                    if max_head_ask is None or mx_a > max_head_ask[0]:
                        max_head_ask = (mx_a, t, a1_p, a1_v, a1_ord, [round(x / 100) for x in a1_q[:5]])

            if t <= "15:00:05":
                last_snap = {
                    "time": t,
                    "price": round(px, dec),
                    "tot_bid_hands": tot_bid // 100,
                    "avg_bid_px": round(avg_bid, dec),
                    "tot_ask_hands": tot_ask // 100,
                    "avg_ask_px": round(avg_ask, dec),
                    "cancel_bid_wan_sh": round(can_bid / 1e4, 2) if can_bid > 0 else 0.0,
                    "cancel_ask_wan_sh": round(can_ask / 1e4, 2) if can_ask > 0 else 0.0,
                    "b1_px": round(b1_p, dec),
                    "b1_hands": b1_v // 100,
                    "b1_orders": b1_ord,
                    "b1_top8_hands": [round(x / 100) for x in b1_q[:8]],
                    "a1_px": round(a1_p, dec),
                    "a1_hands": a1_v // 100,
                    "a1_orders": a1_ord,
                    "a1_top8_hands": [round(x / 100) for x in a1_q[:8]],
                }

    if frames == 0:
        return None

    def avg_obi(d, k):
        return round(d[k][0] / d[k][1], 3) if d[k][1] > 0 else 0.0

    pm_ofi_all = seg_ofi["pm"] + seg_ofi["tail"]
    res = {
        "book_file": b_path,
        "frames": frames,
        "time_range": f"{first_t} ~ {last_t}",
        "microstructure": {
            "obi5_am": avg_obi(seg_obi5, "am"),
            "obi5_pm": avg_obi(seg_obi5, "pm"),
            "obi5_tail": avg_obi(seg_obi5, "tail"),
            "obi10_am": avg_obi(seg_obi10, "am"),
            "obi10_pm": avg_obi(seg_obi10, "pm"),
            "obi10_tail": avg_obi(seg_obi10, "tail"),
            "ofi_am_wan_hands": round(seg_ofi["am"] / 1e4, 2),
            "ofi_pm_wan_hands": round(pm_ofi_all / 1e4, 2),
            "ofi_tail_wan_hands": round(seg_ofi["tail"] / 1e4, 2),
            "ofi_total_wan_hands": round((seg_ofi["am"] + pm_ofi_all) / 1e4, 2),
        },
        "_book_sec_px": book_sec_px,
        "limit_up_seal": {
            "sealed": up_seals > 0,
            "seal_frames_3s": up_seals,
            "approx_duration_sec": up_seals * 3,
            "seal_episodes": up_events,
            "first_seal": up_first_info,
            "peak_seal": up_peak_info,
        },
        "limit_down_seal": {
            "sealed": dn_seals > 0,
            "seal_frames_3s": dn_seals,
            "approx_duration_sec": dn_seals * 3,
            "seal_episodes": dn_events,
            "first_seal": dn_first_info,
            "peak_seal": dn_peak_info,
        },
        "close_snapshot": last_snap,
    }
    if max_head_bid:
        sh, t, p, bv, bo, t5 = max_head_bid
        res["max_queue_bid_order"] = {
            "time": t, "price": round(p, dec), "order_hands": sh // 100,
            "amt_wan": round(p * sh / 1e4, 1), "level_total_hands": bv // 100,
            "level_orders": bo, "top5_hands": t5,
        }
    if max_head_ask:
        sh, t, p, av, ao, t5 = max_head_ask
        res["max_queue_ask_order"] = {
            "time": t, "price": round(p, dec), "order_hands": sh // 100,
            "amt_wan": round(p * sh / 1e4, 1), "level_total_hands": av // 100,
            "level_orders": ao, "top5_hands": t5,
        }
    return res


def detect_periodic_algos(rows, cancels_by_seq, dec: int, n_trials: int = 100):
    """
    Detect non-round-lot periodic execution sequences (TWAP / Pegged Sniper algos)
    and benchmark against a 10-second block permutation null model.
    """
    intervals = (1, 2, 3, 4, 5, 6, 8, 10, 12, 15, 20, 25, 30, 45, 60)
    # Collect continuous trading limit orders: 09:30:00 (34200) <= sec < 14:57:00 (53820)
    # Non-round lots: sh >= 1000 (>=10 hands) and sh % 1000 != 0 (exclude multiples of 10 hands)
    group_secs = defaultdict(set)
    group_orders = defaultdict(lambda: defaultdict(list))  # (side, sh) -> sec -> [(idx, p, seq)]
    active_blocks = set()

    for idx, (t, p, sh, odd, flag, side, otype, ctag, seq, amt) in enumerate(rows):
        if otype != "limit" or sh < 1000 or (sh % 1000 == 0):
            continue
        sec = to_sec(t)
        if sec < 34200 or sec >= 53820:
            continue
        # Skip lunch gap
        if 41405 < sec < 46800:
            continue
        key = (side, sh)
        group_secs[key].add(sec)
        group_orders[key][sec].append((idx, p, seq))
        active_blocks.add(sec // 10)

    # Filter candidate groups with 5..800 active seconds
    cand_groups = {k: sorted(v) for k, v in group_secs.items() if 5 <= len(v) <= 800}

    def scan_runs(sec_sets_dict, min_len=8):
        found = []
        for (side, sh), s_list in sec_sets_dict.items():
            s_set = set(s_list)
            for dt in intervals:
                for s in s_list:
                    if (s - dt) in s_set:
                        continue
                    cur = s
                    pts = [cur]
                    while (cur + dt) in s_set:
                        cur += dt
                        pts.append(cur)
                    if len(pts) >= min_len:
                        found.append((len(pts), dt, side, sh, pts))
        return found

    raw_runs = scan_runs(cand_groups, min_len=8)
    # Sort longest first and deduplicate sub-harmonic overlaps
    raw_runs.sort(key=lambda x: (-x[0], x[1]))
    kept_runs = []
    covered = set()
    for length, dt, side, sh, pts in raw_runs:
        sig_pts = frozenset((side, sh, x) for x in pts)
        if len(sig_pts & covered) >= len(pts) // 2:
            continue
        covered |= sig_pts
        # Enrich with price trajectory, matched cancels, implied fill, and idx lead/lag re-quote check
        p0 = group_orders[(side, sh)][pts[0]][0][1]
        p1 = group_orders[(side, sh)][pts[-1]][-1][1]
        tot_placed_sh = 0
        tot_cancel_sh = 0
        requote_same_sec = 0
        lead_new_before_cancel = 0
        for i_pt, sec in enumerate(pts):
            ords = group_orders[(side, sh)][sec]
            first_new_idx = ords[0][0]
            for o_idx, o_p, o_seq in ords:
                tot_placed_sh += sh
                if o_seq in cancels_by_seq:
                    c_idx, ct, csec, csh, camt = cancels_by_seq[o_seq]
                    tot_cancel_sh += csh
                    if i_pt + 1 < len(pts) and csec == pts[i_pt + 1]:
                        requote_same_sec += 1
                        next_new_idx = group_orders[(side, sh)][pts[i_pt + 1]][0][0]
                        if next_new_idx < c_idx:
                            lead_new_before_cancel += 1
        kept_runs.append({
            "side": side,
            "hands": sh // 100,
            "odd_shares": sh % 100,
            "interval_sec": dt,
            "hits": length,
            "start_time": fmt_sec(pts[0]),
            "end_time": fmt_sec(pts[-1]),
            "price_from": round(p0, dec),
            "price_to": round(p1, dec),
            "placed_hands": tot_placed_sh // 100,
            "cancelled_hands": tot_cancel_sh // 100,
            "implied_filled_hands": max(0, tot_placed_sh - tot_cancel_sh) // 100,
            "same_sec_requotes": requote_same_sec,
            "new_before_cancel_count": lead_new_before_cancel,
        })

    # Fast 10s-block Fisher-Yates permutation null model (seed=973115)
    state = 973115
    ge8_counts = []
    ge9_counts = []
    blocks_list = sorted(active_blocks)
    if cand_groups and n_trials > 0:
        for _ in range(n_trials):
            perm_map = {}
            for b in blocks_list:
                base_s = b * 10
                arr = [base_s + k for k in range(10)]
                for i in range(9, 0, -1):
                    state = (1664525 * state + 1013904223) & 0xFFFFFFFF
                    j = state % (i + 1)
                    arr[i], arr[j] = arr[j], arr[i]
                for k in range(10):
                    perm_map[base_s + k] = arr[k]
            shuf_groups = {
                k: sorted(perm_map.get(s, s) for s in s_list)
                for k, s_list in cand_groups.items()
            }
            r_shuf = scan_runs(shuf_groups, min_len=8)
            ge8_counts.append(len(r_shuf))
            ge9_counts.append(sum(1 for x in r_shuf if x[0] >= 9))

    ge8_sorted = sorted(ge8_counts) if ge8_counts else [0]
    ge9_sorted = sorted(ge9_counts) if ge9_counts else [0]
    actual_ge8 = len(raw_runs)
    actual_ge9 = sum(1 for x in raw_runs if x[0] >= 9)

    return {
        "candidate_non_round_groups": len(cand_groups),
        "sequences": sorted(kept_runs, key=lambda x: x["start_time"]),
        "null_model_10s_shuffle": {
            "trials": len(ge8_counts),
            "actual_ge8_raw": actual_ge8,
            "random_ge8_mean": round(sum(ge8_counts) / max(1, len(ge8_counts)), 3),
            "random_ge8_p95": ge8_sorted[int(0.95 * (len(ge8_sorted) - 1))],
            "random_ge8_max": ge8_sorted[-1],
            "actual_ge9_raw": actual_ge9,
            "random_ge9_mean": round(sum(ge9_counts) / max(1, len(ge9_counts)), 3),
            "random_ge9_max": ge9_sorted[-1],
        },
    }


def analyze_spoof_walls_and_chase(rows, orders_by_seq, cancels_by_seq, sec_px_list):
    """
    1. Spoof-wall post-cancel 30s price impact: for cancelled >=500w orders (>=60% cancelled)
       during continuous trading 09:30~14:55, check price 30s after cancel.
    2. Requote/chase detector: same (side, exact_shares >=1000) cancelled & replaced at a new price within <=2s.
    """
    # Price lookup via bisect on sec_px_list
    secs = [x[0] for x in sec_px_list] if sec_px_list else []
    pxs = [x[1] for x in sec_px_list] if sec_px_list else []

    def price_at(target_sec: int) -> float:
        if not secs:
            return 0.0
        idx = bisect.bisect_right(secs, target_sec) - 1
        if idx < 0:
            idx = 0
        return pxs[idx]

    spoof_b = []  # (c_amt, pct_chg_30s)
    spoof_s = []
    if secs:
        for seq, (c_idx, ct, csec, csh, camt) in cancels_by_seq.items():
            if csec < 34200 or csec > 53700:  # 09:30:00 .. 14:55:00
                continue
            if 41340 < csec < 46800:  # skip pre-lunch edge
                continue
            o = orders_by_seq.get(seq)
            if o is None:
                continue
            _, _, osec, op, osh, oside, oamt = o
            if oamt < 5_000_000 or osh <= 0:
                continue
            if csh / osh < 0.60:
                continue
            p0 = price_at(csec)
            p1 = price_at(csec + 30)
            if p0 > 0 and p1 > 0:
                chg_bp = (p1 / p0 - 1.0) * 10000.0
                if oside == "B":
                    spoof_b.append((camt, chg_bp))
                else:
                    spoof_s.append((camt, chg_bp))

    def summarize_spoof(lst, expected_dir: str):
        if not lst:
            return {"count": 0, "cancel_yi": 0.0, "reversal_pct": 0.0, "avg_30s_bp": 0.0}
        n = len(lst)
        tot_yi = sum(x[0] for x in lst) / 1e8
        avg_bp = sum(x[1] for x in lst) / n
        if expected_dir == "down":
            rev = sum(1 for _, bp in lst if bp < -1.0)
        else:
            rev = sum(1 for _, bp in lst if bp > 1.0)
        return {
            "count": n,
            "cancel_yi": round(tot_yi, 2),
            "reversal_pct": round(rev * 100.0 / n, 1),
            "avg_30s_bp": round(avg_bp, 1),
        }

    # Requote / chase detector (<=2s same side & exact shares >=1000 repriced)
    # Build recent cancel map: (side, sh) -> list of (csec, orig_price)
    recent_cancels = defaultdict(list)
    chase_b_cnt = chase_s_cnt = 0
    chase_b_amt = chase_s_amt = 0.0
    for t, p, sh, odd, flag, side, otype, ctag, seq, amt in rows:
        sec = to_sec(t)
        if sec < 34200 or sec >= 53820 or sh < 1000:
            continue
        if otype == "cancel":
            o = orders_by_seq.get(seq)
            if o is not None and o[4] == sh:  # full-size cancel
                recent_cancels[(side, sh)].append((sec, o[3]))
        elif otype == "limit":
            lst = recent_cancels.get((side, sh))
            if lst:
                # Check last entry within 2s
                while lst and sec - lst[0][0] > 2:
                    lst.pop(0)
                if lst:
                    csec, old_p = lst[-1]
                    if sec - csec <= 2 and old_p > 0 and p != old_p:
                        if side == "B" and p > old_p:
                            chase_b_cnt += 1; chase_b_amt += amt; lst.pop()
                        elif side == "S" and p < old_p:
                            chase_s_cnt += 1; chase_s_amt += amt; lst.pop()

    return {
        "spoof_walls_ge500w": {
            "cancelled_bid_walls": summarize_spoof(spoof_b, "down"),
            "cancelled_ask_walls": summarize_spoof(spoof_s, "up"),
        },
        "requote_chase_le2s": {
            "buy_chase_cnt": chase_b_cnt,
            "buy_chase_yi": round(chase_b_amt / 1e8, 2),
            "sell_chase_cnt": chase_s_cnt,
            "sell_chase_yi": round(chase_s_amt / 1e8, 2),
            "net_chase_yi": round((chase_b_amt - chase_s_amt) / 1e8, 2),
        },
    }


def analyze_file(path: str, top_big: int = 25, perm_trials: int = 100) -> dict:
    bn = os.path.basename(path)
    base = bn[:-7] if bn.endswith(".csv.gz") else bn
    date_s, stock_s = base.split("_", 1) if "_" in base else ("", base)

    rows = []
    orders_by_seq = {}
    cancels_by_seq = {}
    price_freq = defaultdict(int)
    is_3dec = False

    with gzip.open(path, "rt", encoding="utf-8") as f:
        rd = csv.reader(f)
        next(rd, None)
        for idx_row, r in enumerate(rd):
            if len(r) < 12:
                continue
            t = r[1]
            p_str = r[2]
            if not is_3dec and "." in p_str and len(p_str.split(".")[1]) >= 3:
                is_3dec = True
            p = float(p_str)
            odd = int(r[4])
            sh = int(r[5])
            flag = r[6]
            side = r[7]
            otype = r[8]
            ctag = r[9]
            seq = int(r[11])
            amt = p * sh
            rows.append((t, p, sh, odd, flag, side, otype, ctag, seq, amt))
            if otype != "cancel":
                orders_by_seq[seq] = (idx_row, t, to_sec(t), p, sh, side, amt)
                if p > 0 and otype == "limit":
                    price_freq[p] += 1
            else:
                cancels_by_seq[seq] = (idx_row, t, to_sec(t), sh, amt)

    if not rows:
        return {"ok": False, "file": path, "error": "empty file"}

    valid_prices = sorted([p for p, c in price_freq.items() if c >= 5])
    min_p = valid_prices[0] if valid_prices else 0.0
    max_p = valid_prices[-1] if valid_prices else 0.0
    dec = 3 if is_3dec else 2
    scale = 1000 if is_3dec else 100

    pre_close = 0.0
    if max_p > min_p > 0:
        min_i, max_i = round(min_p * scale), round(max_p * scale)
        mid_i = (min_i + max_i) // 2
        for rate in (0.10, 0.20, 0.05, 0.30):
            for dc in range(-2, 3):
                c = mid_i + dc
                if round(c * (1 + rate)) == max_i and round(c * (1 - rate)) == min_i:
                    pre_close = round(c / scale, dec)
                    break
            if pre_close > 0:
                break

    tot = {"buy_cnt": 0, "buy_sh": 0, "buy_amt": 0.0,
           "sell_cnt": 0, "sell_sh": 0, "sell_amt": 0.0,
           "bc_cnt": 0, "bc_sh": 0, "bc_amt": 0.0,
           "sc_cnt": 0, "sc_sh": 0, "sc_amt": 0.0}

    lat_keys = ["0s_same_sec", "1_2s", "3_5s", "6_15s", "16_60s", "gt_60s", "unmatched"]
    lat_cnt = {k: 0 for k in lat_keys}
    lat_amt = {k: 0.0 for k in lat_keys}

    for seq, (c_idx, ct, csec, csh, camt) in cancels_by_seq.items():
        if seq in orders_by_seq:
            o_idx, ot, osec, op, osh, oside, oamt = orders_by_seq[seq]
            dt = max(0, csec - osec)
            k = ("0s_same_sec" if dt == 0 else "1_2s" if dt <= 2 else "3_5s" if dt <= 5
                 else "6_15s" if dt <= 15 else "16_60s" if dt <= 60 else "gt_60s")
            lat_cnt[k] += 1
            lat_amt[k] += camt
        else:
            lat_cnt["unmatched"] += 1
            lat_amt["unmatched"] += camt

    def tier_of(a: float) -> str:
        if a >= 10_000_000: return "1_super_1000w+"
        if a >= 3_000_000:  return "2_major_300_1000w"
        if a >= 1_000_000:  return "3_large_100_300w"
        if a >= 200_000:    return "4_mid_20_100w"
        return "5_retail_lt_20w"

    tiers = defaultdict(lambda: [0, 0.0, 0, 0.0, 0, 0.0, 0, 0.0])
    buckets = [
        ("09:15-09:25 集合竞价", "09:15:00", "09:25:05"),
        ("09:30-09:40 开盘十分", "09:30:00", "09:39:59"),
        ("09:40-10:00 早盘分歧", "09:40:00", "09:59:59"),
        ("10:00-10:30 十点博弈", "10:00:00", "10:29:59"),
        ("10:30-11:30 早盘后段", "10:30:00", "11:30:05"),
        ("13:00-14:00 午后初段", "13:00:00", "13:59:59"),
        ("14:00-14:30 两点变盘", "14:00:00", "14:29:59"),
        ("14:30-14:57 尾盘承接", "14:30:00", "14:56:59"),
        ("14:57-15:00 收盘竞价", "14:57:00", "15:00:05"),
    ]
    bstat = {name: defaultdict(float) for name, _, _ in buckets}

    # Companion real trades check
    real_trades = load_companion_trades(path, dec, first_order_t=rows[0][0])
    if real_trades and real_trades.get("pre_close", 0) > 0:
        pre_close = real_trades["pre_close"]

    # Orderbook simulation (only needed if real_trades is absent)
    open_b, open_s = defaultdict(int), defaultdict(int)
    book_b, book_s = defaultdict(int), defaultdict(int)
    auction_done = False
    open_p = close_p = day_high = pm_high = 0.0
    day_low = 999999.0
    day_high_t = day_low_t = pm_high_t = ""
    traded_sh = 0
    traded_amt = 0.0
    odd_sells = 0
    super_events = []

    for t, p, sh, odd, flag, side, otype, ctag, seq, amt in rows:
        if otype == "cancel":
            if side == "B":
                tot["bc_cnt"] += 1; tot["bc_sh"] += sh; tot["bc_amt"] += amt
            else:
                tot["sc_cnt"] += 1; tot["sc_sh"] += sh; tot["sc_amt"] += amt
        else:
            if side == "B":
                tot["buy_cnt"] += 1; tot["buy_sh"] += sh; tot["buy_amt"] += amt
            else:
                tot["sell_cnt"] += 1; tot["sell_sh"] += sh; tot["sell_amt"] += amt
                if odd > 0:
                    odd_sells += 1

        ref_amt = orders_by_seq[seq][6] if (otype == "cancel" and seq in orders_by_seq) else amt
        tk = tier_of(ref_amt)
        st = tiers[tk]
        if otype != "cancel" and side == "B": st[0] += 1; st[1] += amt
        elif otype == "cancel" and side == "B": st[2] += 1; st[3] += amt
        elif otype != "cancel" and side == "S": st[4] += 1; st[5] += amt
        else: st[6] += 1; st[7] += amt

        if otype != "cancel" and amt >= 8_000_000:
            can_info = ""
            if seq in cancels_by_seq:
                c_idx, ct, csec, csh, camt = cancels_by_seq[seq]
                dt = max(0, csec - to_sec(t))
                can_info = f"撤@{ct}({dt}s, {csh//100}手)"
            super_events.append({
                "time": t, "flag": flag, "side": side, "price": round(p, dec),
                "hands": sh // 100, "amt_wan": round(amt / 1e4, 1),
                "tag": ctag, "cancel": can_info, "seq": seq,
            })

        for bname, s0, s1 in buckets:
            if s0 <= t <= s1:
                bs = bstat[bname]
                if otype != "cancel" and side == "B": bs["B"] += amt
                elif otype == "cancel" and side == "B": bs["BC"] += amt
                elif otype != "cancel" and side == "S": bs["S"] += amt
                else: bs["SC"] += amt
                break

        if real_trades is None and min_p <= p <= max_p and (otype == "limit" or otype == "cancel"):
            pr = round(p, dec)
            if t < "09:25:01":
                if otype != "cancel" and side == "B": open_b[pr] += sh
                elif otype == "cancel" and side == "B": open_b[pr] -= sh
                elif otype != "cancel" and side == "S": open_s[pr] += sh
                else: open_s[pr] -= sh
            else:
                if not auction_done and rows[0][0] <= "09:25:00":
                    op, ov = solve_auction(open_b, open_s)
                    if op > 0:
                        open_p = op
                        day_high = day_low = op
                        day_high_t = day_low_t = "09:25:00"
                        traded_sh += ov
                        traded_amt += op * ov
                        rb, rs = ov, ov
                        for bp in sorted(open_b.keys(), reverse=True):
                            if open_b[bp] <= 0: continue
                            tk_v = min(rb, open_b[bp]) if bp >= op else 0
                            if open_b[bp] - tk_v > 0: book_b[bp] = open_b[bp] - tk_v
                            rb -= tk_v
                        for sp in sorted(open_s.keys()):
                            if open_s[sp] <= 0: continue
                            tk_v = min(rs, open_s[sp]) if sp <= op else 0
                            if open_s[sp] - tk_v > 0: book_s[sp] = open_s[sp] - tk_v
                            rs -= tk_v
                    auction_done = True

                if t >= "14:57:00":
                    if otype != "cancel" and side == "B": book_b[pr] += sh
                    elif otype == "cancel" and side == "B": book_b[pr] = max(0, book_b[pr] - sh)
                    elif otype != "cancel" and side == "S": book_s[pr] += sh
                    else: book_s[pr] = max(0, book_s[pr] - sh)
                else:
                    if otype != "cancel" and side == "B":
                        rem = sh
                        for sp in sorted([k for k, v in book_s.items() if v > 0 and k <= pr]):
                            if rem <= 0: break
                            m = min(rem, book_s[sp])
                            book_s[sp] -= m; rem -= m
                            traded_sh += m; traded_amt += sp * m
                            if open_p == 0: open_p = sp
                            if sp > day_high: day_high, day_high_t = sp, t
                            if sp < day_low: day_low, day_low_t = sp, t
                            if t >= "13:00:00" and sp > pm_high: pm_high, pm_high_t = sp, t
                        if rem > 0: book_b[pr] += rem
                    elif otype != "cancel" and side == "S":
                        rem = sh
                        for bp in sorted([k for k, v in book_b.items() if v > 0 and k >= pr], reverse=True):
                            if rem <= 0: break
                            m = min(rem, book_b[bp])
                            book_b[bp] -= m; rem -= m
                            traded_sh += m; traded_amt += bp * m
                            if open_p == 0: open_p = bp
                            if bp > day_high: day_high, day_high_t = bp, t
                            if bp < day_low: day_low, day_low_t = bp, t
                            if t >= "13:00:00" and bp > pm_high: pm_high, pm_high_t = bp, t
                        if rem > 0: book_s[pr] += rem
                    elif side == "B":
                        book_b[pr] = max(0, book_b[pr] - sh)
                    else:
                        book_s[pr] = max(0, book_s[pr] - sh)

    if real_trades is None:
        cp, cv = solve_auction(book_b, book_s)
        if cp > 0:
            close_p = cp
            traded_sh += cv
            traded_amt += cp * cv
        vwap = round(traded_amt / traded_sh, dec) if traded_sh > 0 else 0.0
        if day_low > 900000:
            day_low = 0.0
        ohlc_info = {
            "source": "limit_orderbook_sim",
            "pre_close_est": pre_close,
            "open": open_p,
            "high": day_high,
            "high_time": day_high_t,
            "low": day_low,
            "low_time": day_low_t,
            "pm_high": pm_high,
            "pm_high_time": pm_high_t,
            "close": close_p,
            "vwap": vwap,
            "turnover_yi": round(traded_amt / 1e8, 2),
        }
    else:
        ohlc_info = dict(real_trades)
        ohlc_info["source"] = "l2_real_trades"
        ohlc_info["pre_close_est"] = pre_close

    super_events.sort(key=lambda x: -x["amt_wan"])
    top_events = sorted(super_events[:top_big], key=lambda x: x["time"])

    tier_out = []
    for k in sorted(tiers.keys()):
        bc, ba, bcc, bca, sc, sa, scc, sca = tiers[k]
        eb, es = (ba - bca) / 1e8, (sa - sca) / 1e8
        tier_out.append({
            "tier": k,
            "buy_yi": round(ba / 1e8, 2),
            "buy_cancel_pct": round(bca * 100 / max(1.0, ba), 1),
            "eff_buy_yi": round(eb, 2),
            "sell_yi": round(sa / 1e8, 2),
            "sell_cancel_pct": round(sca * 100 / max(1.0, sa), 1),
            "eff_sell_yi": round(es, 2),
            "net_eff_yi": round(eb - es, 2),
        })

    bucket_out = []
    for bname, _, _ in buckets:
        bs = bstat[bname]
        eb, es = (bs["B"] - bs["BC"]) / 1e8, (bs["S"] - bs["SC"]) / 1e8
        bucket_out.append({
            "period": bname,
            "eff_buy_yi": round(eb, 2),
            "buy_cancel_pct": round(bs["BC"] * 100 / max(1.0, bs["B"]), 1),
            "eff_sell_yi": round(es, 2),
            "sell_cancel_pct": round(bs["SC"] * 100 / max(1.0, bs["S"]), 1),
            "net_eff_yi": round(eb - es, 2),
        })

    algo_report = detect_periodic_algos(rows, cancels_by_seq, dec, n_trials=perm_trials)
    real_ticks = load_companion_ticks(path, dec, orders_by_seq=orders_by_seq, top_n=min(15, top_big))
    book_queue = load_companion_book(path, dec)

    sec_px_list = []
    if book_queue and "_book_sec_px" in book_queue:
        sec_px_list = book_queue.pop("_book_sec_px")
    if real_ticks and "_tick_sec_px" in real_ticks:
        t_spx = real_ticks.pop("_tick_sec_px")
        if not sec_px_list:
            sec_px_list = t_spx
    deep_micro = analyze_spoof_walls_and_chase(rows, orders_by_seq, cancels_by_seq, sec_px_list)

    tot_can_cnt = max(1, sum(lat_cnt.values()))
    eff_b_tot = (tot["buy_amt"] - tot["bc_amt"]) / 1e8
    eff_s_tot = (tot["sell_amt"] - tot["sc_amt"]) / 1e8
    first_t, last_t = rows[0][0], rows[-1][0]
    coverage_warning = ""
    if first_t > "09:15:10":
        coverage_warning = (
            f"早盘截断提示：当前归档起始于 {first_t}（触发通达信单次 160 万笔内存上限），"
            f"缺失 09:15~{first_t} 竞价与早盘初段，另有 {lat_cnt['unmatched']} 笔早盘原单的撤单未匹配。"
        )

    return {
        "ok": True,
        "file": path,
        "date": date_s,
        "stock": stock_s,
        "decimals": dec,
        "time_range": f"{first_t} ~ {last_t}",
        "total_records": len(rows),
        "coverage_warning": coverage_warning,
        "unmatched_cancels": lat_cnt["unmatched"],
        "ohlc": ohlc_info,
        "real_trades": real_trades,
        "real_ticks": real_ticks,
        "book_queue": book_queue,
        "deep_micro": deep_micro,
        "totals": {
            "buy_yi": round(tot["buy_amt"] / 1e8, 2),
            "bc_yi": round(tot["bc_amt"] / 1e8, 2),
            "buy_cancel_pct": round(tot["bc_amt"] * 100 / max(1.0, tot["buy_amt"]), 1),
            "eff_buy_yi": round(eff_b_tot, 2),
            "sell_yi": round(tot["sell_amt"] / 1e8, 2),
            "sc_yi": round(tot["sc_amt"] / 1e8, 2),
            "sell_cancel_pct": round(tot["sc_amt"] * 100 / max(1.0, tot["sell_amt"]), 1),
            "eff_sell_yi": round(eff_s_tot, 2),
            "net_eff_yi": round(eff_b_tot - eff_s_tot, 2),
        },
        "quant_fingerprint": {
            "fast_cancel_le_2s_pct": round((lat_cnt["0s_same_sec"] + lat_cnt["1_2s"]) * 100 / tot_can_cnt, 1),
            "fast_cancel_le_3s_of_orders_pct": round(
                (lat_cnt["0s_same_sec"] + lat_cnt["1_2s"]) * 100 / max(1, tot["buy_cnt"] + tot["sell_cnt"]), 2
            ),
            "fast_cancel_le_5s_pct": round((lat_cnt["0s_same_sec"] + lat_cnt["1_2s"] + lat_cnt["3_5s"]) * 100 / tot_can_cnt, 1),
            "slow_cancel_gt_60s_pct": round(lat_cnt["gt_60s"] * 100 / tot_can_cnt, 1),
            "fast_cancel_le_5s_yi": round((lat_amt["0s_same_sec"] + lat_amt["1_2s"] + lat_amt["3_5s"]) / 1e8, 2),
            "odd_lot_sell_orders": odd_sells,
            "periodic_twap_algos": algo_report,
        },
        "tiers": tier_out,
        "buckets": bucket_out,
        "top_super_orders": top_events,
    }


def print_markdown(r: dict):
    dec = r["decimals"]
    fp = lambda v: f"{v:.{dec}f}" if v else "--"
    o = r["ohlc"]
    t = r["totals"]
    q = r["quant_fingerprint"]
    rt = r["real_trades"]
    rk = r.get("real_ticks")
    bq = r.get("book_queue")

    print(f"# L2 逐笔深度透视：{r['stock']} ({r['date']})")
    print(f"- 委托归档: `{r['file']}` ({r['total_records']:,} 笔 | `{r['time_range']}`)")
    if r["coverage_warning"]:
        print(f"- ⚠️ **{r['coverage_warning']}**")
    if rt:
        auc_trial = f" | 竞价试盘区间={rt.get('call_auction_trial_range','--')}, 09:25成交={rt['open_auction_yi']}亿" if rt.get("call_auction_trial_range") else ""
        print(f"- 分笔归档: `{rt['trades_file']}` (**{rt['trade_count']:,}** 条3s分笔 | `09:25~15:00` 总额 **{rt['turnover_yi']}亿**{auc_trial})")
        print(f"- 真实行情: 昨收={fp(o['pre_close_est'])} | 开={fp(rt['open'])} | 高={fp(rt['high'])} (@{rt['high_time']}) | 低={fp(rt['low'])} (@{rt['low_time']}) | 午后高={fp(rt['pm_high'])} (@{rt['pm_high_time']}) | 收={fp(rt['close'])} | **真实VWAP={fp(rt['vwap'])}**")
        print(f"- 主动成交: **外盘主动买(B) {rt['active_buy_yi']}亿** vs **内盘主动卖(S) {rt['active_sell_yi']}亿** -> **主动净买 {rt['active_net_yi']:+.2f}亿** | 3s快照>=100万主动净买 **{rt['big_100w_active_net_yi']:+.2f}亿** (买{rt['big_100w_active_buy_yi']}亿/卖{rt['big_100w_active_sell_yi']}亿)")
        if rt.get("early_gap_backfill"):
            gb = rt["early_gap_backfill"]
            print(f"- 🧩 **早盘缺失段成交补全 ({gb['window']})**: 区间 [{fp(gb['low'])}~{fp(gb['high'])}] | 外盘主动买 **{gb['active_buy_yi']}亿** vs 内盘主动卖 **{gb['active_sell_yi']}亿** (净差 **{gb['active_net_yi']:+.2f}亿**)")
    else:
        print(f"- 模拟撮合 (无独立_trades表): 昨收≈{fp(o['pre_close_est'])} | 开={fp(o['open'])} | 高={fp(o['high'])} (@{o['high_time']}) | 低={fp(o['low'])} (@{o['low_time']}) | 午后高={fp(o['pm_high'])} (@{o['pm_high_time']}) | 收={fp(o['close'])} | **VWAP≈{fp(o['vwap'])}** | 模拟成交≈{o['turnover_yi']}亿")

    if rk:
        print(
            f"- 🎯 **真·单笔逐笔成交(细/还原)**: `{rk['ticks_file']}` (**{rk['tick_count']:,}** 笔撮合 | 买方委托 `{rk['unique_buy_orders']:,}` 单[均 `{rk['avg_buy_order_wan']}`万] vs 卖方委托 `{rk['unique_sell_orders']:,}` 单[均 `{rk['avg_sell_order_wan']}`万] -> **卖/买单均比 `{rk['sell_to_buy_size_ratio']}x`**)"
        )
        print(
            f"  - **纯主动大单还原**: `>=100万` 主动买 **{rk['reconstructed_100w_buy_yi']}亿** vs 主动卖 **{rk['reconstructed_100w_sell_yi']}亿** (净差 **{rk['reconstructed_100w_net_yi']:+.2f}亿**) | `>=500万` 扫买 **{rk['reconstructed_500w_buy_yi']}亿** vs 核砸 **{rk['reconstructed_500w_sell_yi']}亿** (净差 **{rk['reconstructed_500w_net_yi']:+.2f}亿**)"
        )
        fsf = rk.get("full_scope_flow")
        if fsf:
            print(
                f"  - 💎 **全口径联表成交(主动+被动母单还原)**: `>=100万` 实买 **{fsf['ge_100w_buy_yi']}亿** vs 实卖 **{fsf['ge_100w_sell_yi']}亿** -> **全口径净买 {fsf['ge_100w_net_yi']:+.2f}亿** (剔除疑似对倒 **{fsf['ge_100w_net_ex_cross_yi']:+.2f}亿**) | `>=500万` 全口径净买 **{fsf['ge_500w_net_yi']:+.2f}亿** (剔对倒 **{fsf['ge_500w_net_ex_cross_yi']:+.2f}亿**)"
            )
            print(
                f"  - 🛡️ **纯被动大单托接/派发**: `>=100万` 被动买 **{fsf['passive_100w_buy_yi']}亿** vs 被动卖 **{fsf['passive_100w_sell_yi']}亿** (净 **{fsf['passive_100w_net_yi']:+.2f}亿**) | `>=500万` 被动净 **{fsf['passive_500w_net_yi']:+.2f}亿** | 散户`<20万`全口径净买 **{fsf['retail_lt_20w_net_yi']:+.2f}亿**"
            )
            print(
                f"  - 💰 **分群体真实成交均价**: `>=100万`大单买均 **{fp(fsf['big100_buy_vwap'])}** / 卖均 **{fp(fsf['big100_sell_vwap'])}** | 散户`<20万`买均 **{fp(fsf['retail_buy_vwap'])}** / 卖均 **{fp(fsf['retail_sell_vwap'])}**"
            )
        sc = rk.get("suspected_crosses")
        if sc and sc["count"] > 0:
            print(f"  - 🔁 **疑似对倒/过桥单 (`<=2s`配对>=300万)**: 共 `{sc['count']}` 笔 / 合计 **{sc['total_yi']}亿**")
        sb = rk.get("split_order_bursts")
        if sb and (sb["buy_bursts"] > 0 or sb["sell_bursts"] > 0):
            print(
                f"  - 🧩 **隐形拆单脉冲簇 (3s内>=4笔15~100万连扫)**: 拆单买 `{sb['buy_bursts']}`次(**{sb['buy_yi']}亿**) vs 拆单卖 `{sb['sell_bursts']}`次(**{sb['sell_yi']}亿**) -> **净差 {sb['net_yi']:+.2f}亿**"
            )

    dm = r.get("deep_micro")
    if dm:
        rc = dm.get("requote_chase_le2s")
        if rc and (rc["buy_chase_cnt"] > 0 or rc["sell_chase_cnt"] > 0):
            print(
                f"- 🏃 **撤单改价追单 (`<=2s`同手数改价)**: 追买 `{rc['buy_chase_cnt']}`次({rc['buy_chase_yi']}亿) vs 砸卖 `{rc['sell_chase_cnt']}`次({rc['sell_chase_yi']}亿) -> 净追 **{rc['net_chase_yi']:+.2f}亿**"
            )

    print(f"- 全天挂撤: 委买 {t['buy_yi']}亿 (撤 {t['bc_yi']}亿 / {t['buy_cancel_pct']}%) -> **净有效买 {t['eff_buy_yi']}亿** | 委卖 {t['sell_yi']}亿 (撤 {t['sc_yi']}亿 / {t['sell_cancel_pct']}%) -> **净有效卖 {t['eff_sell_yi']}亿** | **挂单净差 {t['net_eff_yi']:+.2f}亿**")
    print(f"- 撤单指纹: <=2s极速撤单占撤单 `{q['fast_cancel_le_2s_pct']}%` | <=5s快撤 `{q['fast_cancel_le_5s_pct']}%` ({q['fast_cancel_le_5s_yi']}亿) | >60s慢撤 `{q['slow_cancel_gt_60s_pct']}%` | 零股卖单 `{q['odd_lot_sell_orders']}` 笔\n")

    if bq:
        print(f"## 0. 十档盘口与买一/卖一前 50 笔委托队列透视 (`{bq['frames']:,}` 帧 | `{bq['time_range']}`)")
        up_s = bq["limit_up_seal"]
        dn_s = bq["limit_down_seal"]
        if up_s["sealed"]:
            fs, ps = up_s["first_seal"], up_s["peak_seal"]
            print(
                f"  - 🔴 **涨停封单队列**: 全天封板 `{up_s['seal_episodes']}` 次 / 约 `{up_s['approx_duration_sec']}s` | 首封 `{fs['time']}` @ {fp(fs['price'])} (`{fs['seal_hands']}`手/{fs['seal_yi']}亿, `{fs['orders']}`笔, 排头前5单 `{fs['top5_hands']}`手, 前10单集中度 `{fs['top10_conc_pct']}%`) | 峰值 `{ps['time']}` (`{ps['seal_hands']}`手/{ps['seal_yi']}亿, 排头前5单 `{ps['top5_hands']}`手, 前10单集中度 `{ps['top10_conc_pct']}%`)"
            )
        if dn_s["sealed"]:
            fs, ps = dn_s["first_seal"], dn_s["peak_seal"]
            print(
                f"  - 🟢 **跌停压单队列**: 全天封跌停 `{dn_s['seal_episodes']}` 次 / 约 `{dn_s['approx_duration_sec']}s` | 首封 `{fs['time']}` @ {fp(fs['price'])} (`{fs['seal_hands']}`手/{fs['seal_yi']}亿, `{fs['orders']}`笔, **排头前5单 `{fs['top5_hands']}`手**, 前10单集中度 **`{fs['top10_conc_pct']}%`**) | 峰值 `{ps['time']}` (`{ps['seal_hands']}`手/{ps['seal_yi']}亿, 排头前5单 `{ps['top5_hands']}`手)"
            )
        if not up_s["sealed"] and not dn_s["sealed"]:
            print("  - 全天未出现涨停或跌停封死状态。")
        if bq.get("max_queue_bid_order"):
            mb = bq["max_queue_bid_order"]
            print(
                f"  - 日内最大买一排头托单: `{mb['time']}` @ {fp(mb['price'])} | **单笔 `{mb['order_hands']}`手 ({mb['amt_wan']}万)** (当时买一共 `{mb['level_total_hands']}`手/`{mb['level_orders']}`笔, 前5单 `{mb['top5_hands']}`手)"
            )
        if bq.get("max_queue_ask_order"):
            ma = bq["max_queue_ask_order"]
            print(
                f"  - 日内最大卖一排头压单: `{ma['time']}` @ {fp(ma['price'])} | **单笔 `{ma['order_hands']}`手 ({ma['amt_wan']}万)** (当时卖一共 `{ma['level_total_hands']}`手/`{ma['level_orders']}`笔, 前5单 `{ma['top5_hands']}`手)"
            )
        cs = bq.get("close_snapshot")
        if cs:
            can_note = f" | 交易所累计撤买 `{cs['cancel_bid_wan_sh']}`万股 / 撤卖 `{cs['cancel_ask_wan_sh']}`万股" if cs["cancel_bid_wan_sh"] > 0 else ""
            print(
                f"  - 收盘盘口 (`{cs['time']}`): 总委买 `{cs['tot_bid_hands']}`手(@{fp(cs['avg_bid_px'])}) vs 总委卖 `{cs['tot_ask_hands']}`手(@{fp(cs['avg_ask_px'])}){can_note}"
            )
            print(
                f"    - 收盘买一 {fp(cs['b1_px'])} (`{cs['b1_hands']}`手/`{cs['b1_orders']}`笔, 排头前8单 `{cs['b1_top8_hands']}`手) | 卖一 {fp(cs['a1_px'])} (`{cs['a1_hands']}`手/`{cs['a1_orders']}`笔, 排头前8单 `{cs['a1_top8_hands']}`手)"
            )
        ms = bq.get("microstructure")
        if ms:
            print(
                f"  - 📊 **十档微结构失衡**: 5档OBI 早 `{ms['obi5_am']:+.3f}` / 午 `{ms['obi5_pm']:+.3f}` / 尾盘 `{ms['obi5_tail']:+.3f}` | 10档OBI 早 `{ms['obi10_am']:+.3f}` / 午 `{ms['obi10_pm']:+.3f}` | 买一/卖一累计OFI 早 `{ms['ofi_am_wan_hands']:+.2f}`万手 / 午 `{ms['ofi_pm_wan_hands']:+.2f}`万手 (全天 `{ms['ofi_total_wan_hands']:+.2f}`万手)"
            )
        if dm and dm.get("spoof_walls_ge500w"):
            sw = dm["spoof_walls_ge500w"]
            cb, ca = sw["cancelled_bid_walls"], sw["cancelled_ask_walls"]
            print(
                f"  - 🎭 **假墙撤单后 30s 价格反转 (`>=500万`大撤单)**: 假托买墙撤 `{cb['count']}`笔({cb['cancel_yi']}亿) -> 30s后下跌占比 `{cb['reversal_pct']}%` (均 `{cb['avg_30s_bp']:+.1f}bp`) | 假压卖墙撤 `{ca['count']}`笔({ca['cancel_yi']}亿) -> 30s后上涨占比 `{ca['reversal_pct']}%` (均 `{ca['avg_30s_bp']:+.1f}bp`)\n"
            )
        else:
            print("")

    alg = q["periodic_twap_algos"]
    nm = alg["null_model_10s_shuffle"]
    print(f"## 1. 程序化等间隔拆单检测 (非整十手 >=8连 | 10s块洗牌对照 {nm['trials']} 次: 实测>=9连 {nm['actual_ge9_raw']} 组 vs 随机均值 {nm['random_ge9_mean']} / 最大 {nm['random_ge9_max']})")
    if not alg["sequences"]:
        print("  - 未检出显著非整十手长周期等间隔拆单序列。")
    else:
        for s in alg["sequences"]:
            rq = ""
            if s["same_sec_requotes"] > 0:
                rq = f" | 同秒撤旧改价 {s['same_sec_requotes']} 次(先报后撤 {s['new_before_cancel_count']} 次)"
            print(f"  - `{s['start_time']}~{s['end_time']}` | **{'买(B)' if s['side']=='B' else '卖(S)'} 每次 {s['hands']}手 × 每 {s['interval_sec']}s 连续 {s['hits']} 次** | 报价 {s['price_from']:.{dec}f}->{s['price_to']:.{dec}f} | 累计报 {s['placed_hands']}手 / 撤 {s['cancelled_hands']}手 / 推算实成 {s['implied_filled_hands']}手{rq}")

    print("\n## 2. 资金档位真实挂撤 (净有效 = 委单 - 撤单)")
    for x in r["tiers"]:
        print(f"  - {x['tier']:18s} | 委买:{x['buy_yi']:6.2f}亿(撤{x['buy_cancel_pct']:4.1f}%) 净买:{x['eff_buy_yi']:6.2f}亿 | 委卖:{x['sell_yi']:6.2f}亿(撤{x['sell_cancel_pct']:4.1f}%) 净卖:{x['eff_sell_yi']:6.2f}亿 | 净差:{x['net_eff_yi']:+6.2f}亿")

    print("\n## 3. 分时段资金博弈")
    for b in r["buckets"]:
        print(f"  - {b['period']:18s} | 净有效买:{b['eff_buy_yi']:6.2f}亿(撤{b['buy_cancel_pct']:4.1f}%) | 净有效卖:{b['eff_sell_yi']:6.2f}亿(撤{b['sell_cancel_pct']:4.1f}%) | 净差:{b['net_eff_yi']:+6.2f}亿")

    if rk and rk.get("price_profile"):
        print("\n## 4. 分价位筹码峰与主力/散户成本分布 (全口径联表)")
        for b in rk["price_profile"]:
            bar = "█" * max(1, int(b["share_pct"] / 3))
            print(
                f"  - {b['price_band']:15s} | 成交 {b['turnover_yi']:5.2f}亿 ({b['share_pct']:4.1f}%) {bar:10s} | >=100万净买 {b['big100_net_yi']:+6.2f}亿 | 散户净买 {b['retail_net_yi']:+6.2f}亿"
            )

    if rk and rk.get("full_scope_flow", {}).get("top_passive_walls"):
        pw = rk["full_scope_flow"]["top_passive_walls"]
        print(f"\n## 5. 被动巨单承接/派发实成追踪 (>=500万挂单被动实成>=200万, Top {len(pw)})")
        for w in pw:
            lbl = "被动托买(B)" if w["side"] == "B" else "被动压卖(S)"
            print(
                f"  - {w['time']} {lbl} @ {w['price']:.{dec}f} | 实成 **{w['filled_hands']:5d}手 ({w['filled_wan']:6.1f}万)** / 原单 {w['parent_wan']:.0f}万 | 被吃 `{w['fills']}` 笔 [Seq={w['seq']}]"
            )

    if rk and rk.get("suspected_crosses", {}).get("top"):
        cr = rk["suspected_crosses"]["top"]
        print(f"\n## 6. 疑似盘口对倒/约定过桥单 (<=2s配对, Top {len(cr)})")
        for x in cr:
            print(
                f"  - {x['time']} @ {x['price']:.{dec}f} | **{x['hands']:5d}手 ({x['amt_wan']:6.1f}万)** | 间隔 `{x['dt_sec']}s` 占比 `{x['fill_ratio_pct']}%` [B={x['buy_seq']} / S={x['sell_seq']}]"
            )

    if rk and rk["top_reconstructed_sweeps"]:
        print(f"\n## 7. 逐笔还原主力主动扫货/核砸大单 (按委托号归并 Top {len(rk['top_reconstructed_sweeps'])})")
        for sw in rk["top_reconstructed_sweeps"]:
            act_lbl = "主动扫买(B)" if sw["side"] == "B" else "主动核砸(S)"
            print(
                f"  - {sw['time']} {act_lbl} | 价格 {sw['price_from']:.{dec}f}->{sw['price_to']:.{dec}f} | **{sw['hands']:6d}手 ({sw['amt_wan']:7.1f}万)** | 一单连吃 `{sw['swept_fills']}` 笔对手盘 [OrderSeq={sw['seq']}]"
            )

    if r["top_super_orders"]:
        sec_no = 8 if rk else 4
        print(f"\n## {sec_no}. 委托簿挂单巨单追踪 (>=800万, 按时间排序 Top {len(r['top_super_orders'])})")
        for ev in r["top_super_orders"]:
            cstr = f" -> {ev['cancel']}" if ev["cancel"] else " (未撤/实单)"
            print(f"  - {ev['time']} {ev['flag']:2s} @ {ev['price']:.{dec}f} | {ev['hands']:6d}手 ({ev['amt_wan']:7.1f}万){cstr} [Seq={ev['seq']}]")


def analyze_multi_days(paths, top_big: int = 15, perm_trials: int = 0) -> dict:
    """Run analyze_file across multiple chronological days and aggregate a continuous institutional ledger."""
    with concurrent.futures.ThreadPoolExecutor(max_workers=min(4, max(1, len(paths)))) as ex:
        day_results = list(ex.map(lambda p: analyze_file(p, top_big=top_big, perm_trials=perm_trials), paths))
    day_results = [r for r in day_results if r.get("ok")]
    if not day_results:
        return {"ok": False, "error": "no valid archive days"}

    stock_s = day_results[-1]["stock"]
    dec = day_results[-1]["decimals"]
    cum_turnover = cum_act_100 = cum_fs_100 = cum_fs_100_ex = cum_fs_500 = cum_pas_100 = cum_ret = cum_burst = 0.0
    cum_big_amt_raw = 0.0
    cum_big_sh = 0
    rows_out = []

    for r in day_results:
        o = r["ohlc"]
        rt = r.get("real_trades") or {}
        rk = r.get("real_ticks") or {}
        fsf = rk.get("full_scope_flow") or {}
        sb = rk.get("split_order_bursts") or {}
        pre = o.get("pre_close_est") or rt.get("pre_close") or 0.0
        cl = rt.get("close") or o.get("close") or 0.0
        pct = (cl / pre - 1.0) * 100.0 if pre > 0 else 0.0
        vwap = rt.get("vwap") or o.get("vwap") or 0.0
        amt = rt.get("turnover_yi") or o.get("turnover_yi") or 0.0
        act100 = rk.get("reconstructed_100w_net_yi", 0.0)
        fs100 = fsf.get("ge_100w_net_yi", 0.0)
        fs100_ex = fsf.get("ge_100w_net_ex_cross_yi", 0.0)
        fs500 = fsf.get("ge_500w_net_yi", 0.0)
        pas100 = fsf.get("passive_100w_net_yi", 0.0)
        ret_n = fsf.get("retail_lt_20w_net_yi", 0.0)
        b_vwap = fsf.get("big100_buy_vwap", 0.0)
        burst_n = sb.get("net_yi", 0.0)

        cum_turnover += amt
        cum_act_100 += act100
        cum_fs_100 += fs100
        cum_fs_100_ex += fs100_ex
        cum_fs_500 += fs500
        cum_pas_100 += pas100
        cum_ret += ret_n
        cum_burst += burst_n
        cum_big_amt_raw += fsf.get("big100_buy_amt_raw", 0.0)
        cum_big_sh += fsf.get("big100_buy_shares", 0)

        rows_out.append({
            "date": r["date"], "close": cl, "pct": round(pct, 2), "turnover_yi": round(amt, 2),
            "vwap": vwap, "active_100w_net_yi": act100, "full_100w_net_yi": fs100,
            "full_100w_ex_cross_yi": fs100_ex, "full_500w_net_yi": fs500,
            "passive_100w_net_yi": pas100, "retail_lt20w_net_yi": ret_n,
            "split_burst_net_yi": burst_n, "big100_buy_vwap": b_vwap,
        })

    cum_big_vwap = round(cum_big_amt_raw / cum_big_sh, dec) if cum_big_sh > 0 else 0.0
    latest_close = rows_out[-1]["close"]
    big_pnl_pct = round((latest_close / cum_big_vwap - 1.0) * 100.0, 2) if cum_big_vwap > 0 and latest_close > 0 else 0.0

    return {
        "ok": True,
        "stock": stock_s,
        "decimals": dec,
        "days_count": len(rows_out),
        "date_range": f"{rows_out[0]['date']} ~ {rows_out[-1]['date']}",
        "days": rows_out,
        "cumulative": {
            "turnover_yi": round(cum_turnover, 2),
            "active_100w_net_yi": round(cum_act_100, 2),
            "full_100w_net_yi": round(cum_fs_100, 2),
            "full_100w_ex_cross_yi": round(cum_fs_100_ex, 2),
            "full_500w_net_yi": round(cum_fs_500, 2),
            "passive_100w_net_yi": round(cum_pas_100, 2),
            "retail_lt20w_net_yi": round(cum_ret, 2),
            "split_burst_net_yi": round(cum_burst, 2),
            "big100_cum_buy_vwap": cum_big_vwap,
            "latest_close": latest_close,
            "big100_unrealized_pnl_pct": big_pnl_pct,
        },
    }


def print_multi_markdown(m: dict):
    dec = m["decimals"]
    c = m["cumulative"]
    print(f"# L2 多日连续主力账本：{m['stock']} ({m['date_range']}, 共 {m['days_count']} 日)")
    print(f"- **累计成交**: `{c['turnover_yi']}亿` | **N日大单(`>=100万`)加权买均价**: **`{c['big100_cum_buy_vwap']:.{dec}f}`** (对比最新收 `{c['latest_close']:.{dec}f}` -> 浮盈 **`{c['big100_unrealized_pnl_pct']:+.2f}%`**)")
    print(f"- **大资金全口径累计净买(`>=100万`, 主+被)**: **`{c['full_100w_net_yi']:+.2f}亿`** (剔对倒 `{c['full_100w_ex_cross_yi']:+.2f}亿`) | 其中纯主动 `{c['active_100w_net_yi']:+.2f}亿` / 纯被动 `{c['passive_100w_net_yi']:+.2f}亿`")
    print(f"- **超大单(`>=500万`)全口径累计净买**: **`{c['full_500w_net_yi']:+.2f}亿`** | 隐形拆单脉冲累计 `{c['split_burst_net_yi']:+.2f}亿` | **散户(`<20万`)全口径累计净买 `{c['retail_lt20w_net_yi']:+.2f}亿`**\n")
    print("| 日期 | 收盘(涨跌) | 成交额 | 均价VWAP | 主动>=100万 | **全口径>=100万(主+被)** | 被动大单净 | 全口径>=500万 | 散户<20万 | 大单买均 |")
    print("| :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: |")
    for x in m["days"]:
        print(
            f"| {x['date']} | {x['close']:.{dec}f} (`{x['pct']:+.2f}%`) | {x['turnover_yi']:.2f}亿 | {x['vwap']:.{dec}f} | {x['active_100w_net_yi']:+.2f}亿 | **{x['full_100w_net_yi']:+.2f}亿** | {x['passive_100w_net_yi']:+.2f}亿 | {x['full_500w_net_yi']:+.2f}亿 | {x['retail_lt20w_net_yi']:+.2f}亿 | {x['big100_buy_vwap']:.{dec}f} |"
        )


def main():
    ap = argparse.ArgumentParser(description="Analyze archived Tongdaxin Level-2 逐笔委托 / 十档队列 / 逐笔成交 .csv.gz data")
    ap.add_argument("query", nargs="?", default="", help="股票名称、代码或 .csv.gz 文件路径")
    ap.add_argument("--list", action="store_true", help="列出云盘缓存中所有可用的 L2 归档文件")
    ap.add_argument("--date", default="", help="指定日期 YYYYMMDD（默认取最新一期）")
    ap.add_argument("--multi", action="store_true", help="开启多日连续主力账本汇总（默认近 5 日，可用 --days 调整）")
    ap.add_argument("--days", type=int, default=0, help="多日连续账本天数（如 --days 5，隐含 --multi）")
    ap.add_argument("--json", action="store_true", help="输出结构化 JSON（便于其他程序/Agent 解析）")
    ap.add_argument("--top", type=int, default=25, help="展示的最大巨单条数（默认 25）")
    ap.add_argument("--trials", type=int, default=100, help="随机洗牌对照次数（默认 100，设 0 可跳过加速）")
    args = ap.parse_args()

    cdir = default_cache_dir()
    if args.list or not args.query:
        items = list_archives(cdir)
        if args.json:
            print(json.dumps({"ok": True, "cache_dir": cdir, "count": len(items), "items": items}, ensure_ascii=False, indent=2))
        else:
            print(f"[L2 云盘归档目录] {cdir} (共 {len(items)} 个标的归档)")
            for it in items:
                tags = ""
                if it["has_trades"]:
                    tags += " [+分笔]"
                if it.get("has_book"):
                    tags += " [+十档队列]"
                if it.get("has_ticks"):
                    tags += " [+单笔成交]"
                print(f"  - {it['date']} | {it['stock']:12s} | {it['size_mb']:6.2f} MB{tags} | {it['path']}")
        return

    if args.multi or args.days > 0:
        n_days = args.days if args.days > 0 else 5
        paths = resolve_target_files(args.query, cdir, max_days=n_days)
        res = analyze_multi_days(paths, top_big=min(15, args.top), perm_trials=0)
        if args.json:
            print(json.dumps(res, ensure_ascii=False, indent=2))
        else:
            print_multi_markdown(res)
        return

    target = resolve_target_file(args.query, args.date, cdir)
    res = analyze_file(target, top_big=args.top, perm_trials=args.trials)
    if args.json:
        print(json.dumps(res, ensure_ascii=False, indent=2))
    else:
        print_markdown(res)


if __name__ == "__main__":
    main()
