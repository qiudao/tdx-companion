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
import math
import os
import sys
from collections import defaultdict

BUCKETS = [
    ("09:15-09:25 集合竞价", "09:15:00", "09:25:05", 33300, 33905),
    ("09:30-09:40 开盘十分", "09:30:00", "09:39:59", 34200, 34799),
    ("09:40-10:00 早盘分歧", "09:40:00", "09:59:59", 34800, 35999),
    ("10:00-10:30 十点博弈", "10:00:00", "10:29:59", 36000, 37799),
    ("10:30-11:30 早盘后段", "10:30:00", "11:30:05", 37800, 41405),
    ("13:00-14:00 午后初段", "13:00:00", "13:59:59", 46800, 50399),
    ("14:00-14:30 两点变盘", "14:00:00", "14:29:59", 50400, 52199),
    ("14:30-14:57 尾盘承接", "14:30:00", "14:56:59", 52200, 53819),
    ("14:57-15:00 收盘竞价", "14:57:00", "15:00:05", 53820, 54005),
]


def sec_to_bucket_idx(sec: int) -> int:
    for i, (_, _, _, s0, s1) in enumerate(BUCKETS):
        if s0 <= sec <= s1:
            return i
    return -1


def sec_to_min_idx(sec: int) -> int:
    """Map continuous trading sec (09:30..11:30 -> 0..120, 13:00..15:00 -> 121..241)."""
    if 34200 <= sec <= 41405:
        return min(120, (sec - 34200) // 60)
    if 46800 <= sec <= 54005:
        return 121 + min(120, (sec - 46800) // 60)
    return -1


def min_idx_to_str(m: int) -> str:
    if m <= 120:
        sec = 34200 + m * 60
    else:
        sec = 46800 + (m - 121) * 60
    return f"{sec//3600:02d}:{(sec%3600)//60:02d}"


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


def resolve_sector_files(sector_spec: str, date_filter: str, cache_dir: str):
    """Resolve list of archive paths on a single date for cross-stock sector Lead-Lag analysis."""
    items = list_archives(cache_dir)
    if not items:
        raise FileNotFoundError(f"未在 {cache_dir} 找到任何 .csv.gz 归档文件")
    # Choose date: explicit date_filter, or latest date with >=2 stocks (fallback latest date)
    if not date_filter:
        by_date = defaultdict(list)
        for it in items:
            if it["date"] and it.get("has_ticks"):
                by_date[it["date"]].append(it)
        cand_dates = sorted([d for d, lst in by_date.items() if len(lst) >= 2], reverse=True)
        if cand_dates:
            date_filter = cand_dates[0]
        else:
            date_filter = items[0]["date"]
    day_items = [it for it in items if it["date"] == date_filter]
    if not day_items:
        raise FileNotFoundError(f"日期 {date_filter} 在 {cache_dir} 下无归档文件")

    spec = sector_spec.strip()
    if spec.upper() == "ALL":
        picked = day_items
    else:
        queries = [q.strip() for q in spec.replace("，", ",").split(",") if q.strip()]
        picked = []
        seen = set()
        for q in queries:
            for it in day_items:
                if (it["stock"] == q or q in it["stock"] or q in it["file"]) and it["path"] not in seen:
                    picked.append(it)
                    seen.add(it["path"])
                    break
    if not picked:
        raise FileNotFoundError(f"日期 {date_filter} 未匹配到板块标的 '{sector_spec}'")
    return date_filter, [it["path"] for it in sorted(picked, key=lambda x: x["stock"])]


def load_companion_ticks(order_path: str, dec: int, orders_by_seq: dict = None,
                         top_n: int = 12, pre_close: float = 0.0, keep_minute_series: bool = False):
    """
    Load single-trade Level-2 executions (_ticks.csv.gz, #FUNC_Tick2) containing buy_seq & sell_seq:
      1. Reconstruct aggressive institutional sweeps by order sequence ID.
      2. Full-scope seq-joined flow (orders <-> ticks): fixed (>=100w/500w) + adaptive thresholds,
         Active + Passive fills, Big-Order vs Retail VWAP & intraday T+0 spread/PnL, Top passive walls.
      3. Suspected block-cross / self-trade detector (<=2s paired fills >=300w RMB).
      4. Price-level Big-Order vs Retail cost profile (7 bands) + 9-period real execution & price impact.
      5. Hidden split-order burst clustering (3s mid-orders) + V3 stealth detectors:
         - Round-lot / jitter-interval sustained TWAP algos (CV <= 0.38 or strong side asymmetry)
         - Micro-order (3w~15w) 60s one-sided barrage waves
      6. Optional 1-minute timeline for cross-stock --sector Lead-Lag analysis.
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

    # Pass 2: Full-scope (Active + Passive) tiered execution flow (Fixed + Adaptive),
    # VWAP & T+0 spread by cohort, 7-band price profile, 9-bucket real execution + impact,
    # stealth round-lot jitter-TWAP & micro-order (3w~15w) 60s waves, and optional 1m series.
    tot_reg = act_b_amt + act_s_amt + act_n_amt
    turnover_yi_raw = tot_reg / 1e8

    # Adaptive institutional thresholds calibrated to daily turnover (min 30w, max 200w for big)
    ad_big_thr = max(300_000, min(2_000_000, int(round((turnover_yi_raw * 35_000) / 100_000.0)) * 100_000))
    ad_super_thr = ad_big_thr * 4
    ad_ret_thr = max(80_000, min(200_000, int(round((ad_big_thr * 0.20) / 10_000.0)) * 10_000))

    # Fixed Tiers: 500w+, 100w+, 20_100w, lt_20w
    fs_b = {"500w": 0.0, "100w": 0.0, "20_100w": 0.0, "lt20w": 0.0}
    fs_s = {"500w": 0.0, "100w": 0.0, "20_100w": 0.0, "lt20w": 0.0}
    fs_b_nocross = {"500w": 0.0, "100w": 0.0}
    fs_s_nocross = {"500w": 0.0, "100w": 0.0}
    pas_b = {"500w": 0.0, "100w": 0.0}
    pas_s = {"500w": 0.0, "100w": 0.0}

    # Adaptive Tiers: super, big, retail
    ad_b = {"super": 0.0, "big": 0.0, "ret": 0.0}
    ad_s = {"super": 0.0, "big": 0.0, "ret": 0.0}
    ad_pas_b = {"big": 0.0}
    ad_pas_s = {"big": 0.0}
    ad_vwap_big_b = [0.0, 0]
    ad_vwap_big_s = [0.0, 0]

    # Track largest filled passive walls: seq -> [first_t, p, sh, amt, fills, parent_a]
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

    # 9-bucket real execution + price impact accumulators
    bk_flow = [{
        "first_p": 0.0, "last_p": 0.0, "hi_p": 0.0, "lo_p": 1e18,
        "amt": 0.0, "big100_b": 0.0, "big100_s": 0.0,
        "ad_b": 0.0, "ad_s": 0.0, "pas_b": 0.0, "pas_s": 0.0,
        "ret_b": 0.0, "ret_s": 0.0,
    } for _ in range(len(BUCKETS))]

    # Split-order burst tracking (continuous trading aggressive mid-orders <100w each)
    mid_agg_b = []
    mid_agg_s = []
    # Micro-split wave tracking (continuous trading aggressive 3w~15w pseudo-retail orders)
    micro_agg_b = []
    micro_agg_s = []
    # Filled parent orders for jitter/round-lot stealth TWAP detection: (side, hands) -> {seq: (first_sec, p, filled_amt)}
    stealth_seq_map = defaultdict(dict)
    # Optional 1-minute timeline for --sector Lead-Lag: min_idx -> [first_p, last_p, amt, ad_big_net, act_big_net]
    min_series = {} if keep_minute_series else None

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

        # Bucket index
        bki = sec_to_bucket_idx(sec)
        bk = bk_flow[bki] if bki >= 0 else None
        if bk is not None:
            if bk["first_p"] == 0.0:
                bk["first_p"] = p
            bk["last_p"] = p
            if p > bk["hi_p"]: bk["hi_p"] = p
            if p < bk["lo_p"]: bk["lo_p"] = p
            bk["amt"] += amt

        # Adaptive Buyer classification
        ad_b_delta = 0.0
        act_b_delta = 0.0
        if ba >= ad_super_thr:
            ad_b["super"] += amt
        if ba >= ad_big_thr:
            ad_b["big"] += amt
            ad_vwap_big_b[0] += amt; ad_vwap_big_b[1] += sh
            ad_b_delta += amt
            if bs == "B":
                act_b_delta += amt
            elif bs == "S":
                ad_pas_b["big"] += amt
            if bk is not None:
                bk["ad_b"] += amt
                if bs == "S": bk["pas_b"] += amt
        elif ba < ad_ret_thr:
            ad_b["ret"] += amt

        # Adaptive Seller classification
        if sa >= ad_super_thr:
            ad_s["super"] += amt
        if sa >= ad_big_thr:
            ad_s["big"] += amt
            ad_vwap_big_s[0] += amt; ad_vwap_big_s[1] += sh
            ad_b_delta -= amt
            if bs == "S":
                act_b_delta -= amt
            elif bs == "B":
                ad_pas_s["big"] += amt
            if bk is not None:
                bk["ad_s"] += amt
                if bs == "B": bk["pas_s"] += amt
        elif sa < ad_ret_thr:
            ad_s["ret"] += amt

        # Optional 1-minute timeline update
        if min_series is not None:
            mi = sec_to_min_idx(sec)
            if mi >= 0:
                ms_rec = min_series.get(mi)
                if ms_rec is None:
                    min_series[mi] = [p, p, amt, ad_b_delta, act_b_delta]
                else:
                    ms_rec[1] = p
                    ms_rec[2] += amt
                    ms_rec[3] += ad_b_delta
                    ms_rec[4] += act_b_delta

        # Buyer full-scope classification (Fixed)
        if ba >= 5_000_000:
            fs_b["500w"] += amt
            if not is_cross: fs_b_nocross["500w"] += amt
        if ba >= 1_000_000:
            fs_b["100w"] += amt
            if not is_cross: fs_b_nocross["100w"] += amt
            vwap_big_b[0] += amt; vwap_big_b[1] += sh
            bd["big_b"] += amt
            if bk is not None: bk["big100_b"] += amt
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
            if bk is not None: bk["ret_b"] += amt

        # Seller full-scope classification (Fixed)
        if sa >= 5_000_000:
            fs_s["500w"] += amt
            if not is_cross: fs_s_nocross["500w"] += amt
        if sa >= 1_000_000:
            fs_s["100w"] += amt
            if not is_cross: fs_s_nocross["100w"] += amt
            vwap_big_s[0] += amt; vwap_big_s[1] += sh
            bd["big_s"] += amt
            if bk is not None: bk["big100_s"] += amt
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
            if bk is not None: bk["ret_s"] += amt

        # Collect mid-sized & micro-sized aggressive orders + stealth TWAP candidates (09:30~14:57)
        if 34200 <= sec < 53820:
            if bs == "B" and bseq > 0:
                if 150_000 <= ba < 1_000_000:
                    mid_agg_b.append((sec, t, p, amt, bseq))
                elif 30_000 <= ba < 150_000:
                    micro_agg_b.append((sec, t, p, amt, bseq))
                # Record parent order hands for jitter/round-lot stealth algo scan
                o_sh = orders_by_seq[bseq][4] if bseq in orders_by_seq else bseq_tot_sh[bseq]
                h = o_sh // 100
                if 10 <= h <= 500 and (h >= 20 or h % 10 != 0):
                    sm = stealth_seq_map[("B", h)]
                    rec = sm.get(bseq)
                    if rec is None:
                        sm[bseq] = [sec, p, amt]
                    else:
                        rec[2] += amt
            elif bs == "S" and sseq > 0:
                if 150_000 <= sa < 1_000_000:
                    mid_agg_s.append((sec, t, p, amt, sseq))
                elif 30_000 <= sa < 150_000:
                    micro_agg_s.append((sec, t, p, amt, sseq))
                o_sh = orders_by_seq[sseq][4] if sseq in orders_by_seq else sseq_tot_sh[sseq]
                h = o_sh // 100
                if 10 <= h <= 500 and (h >= 20 or h % 10 != 0):
                    sm = stealth_seq_map[("S", h)]
                    rec = sm.get(sseq)
                    if rec is None:
                        sm[sseq] = [sec, p, amt]
                    else:
                        rec[2] += amt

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

    # V3-3a: Micro-order (3w~15w) 60-second directional barrage wave detector (pseudo-retail distribution/accumulation)
    def collapse_micro(ev_list):
        by_seq = {}
        for sec, t, p, amt, seq in ev_list:
            rec = by_seq.get(seq)
            if rec is None:
                by_seq[seq] = [sec, p, p, amt]
            else:
                rec[2] = p
                rec[3] += amt
        return sorted(by_seq.values(), key=lambda x: x[0])

    mic_b = collapse_micro(micro_agg_b)
    mic_s = collapse_micro(micro_agg_s)
    mic_bin_b = defaultdict(lambda: [0, 0.0, 0.0, 0.0])  # [cnt, amt, first_p, last_p]
    mic_bin_s = defaultdict(lambda: [0, 0.0, 0.0, 0.0])
    for sec, p0, p1, a in mic_b:
        mi = sec_to_min_idx(sec)
        if mi >= 0:
            r = mic_bin_b[mi]
            r[0] += 1; r[1] += a
            if r[2] == 0.0: r[2] = p0
            r[3] = p1
    for sec, p0, p1, a in mic_s:
        mi = sec_to_min_idx(sec)
        if mi >= 0:
            r = mic_bin_s[mi]
            r[0] += 1; r[1] += a
            if r[2] == 0.0: r[2] = p0
            r[3] = p1

    micro_min_amt = max(1_000_000.0, tot_reg * 0.0020)  # >=100w or >=0.20% of daily turnover within 1 min
    micro_waves_b = []
    micro_waves_s = []
    for mi in sorted(set(mic_bin_b.keys()) | set(mic_bin_s.keys())):
        bc, ba_m, bp0, bp1 = mic_bin_b[mi]
        sc, sa_m, sp0, sp1 = mic_bin_s[mi]
        tot_m = ba_m + sa_m
        if tot_m <= 0:
            continue
        if bc >= 12 and ba_m >= micro_min_amt and (ba_m / tot_m) >= 0.72:
            micro_waves_b.append({
                "time": min_idx_to_str(mi), "side": "B", "orders": bc,
                "amt_wan": round(ba_m / 1e4, 1), "dom_pct": round(ba_m * 100.0 / tot_m, 1),
                "price_range": f"{bp0:.{dec}f}->{bp1:.{dec}f}",
            })
        elif sc >= 12 and sa_m >= micro_min_amt and (sa_m / tot_m) >= 0.72:
            micro_waves_s.append({
                "time": min_idx_to_str(mi), "side": "S", "orders": sc,
                "amt_wan": round(sa_m / 1e4, 1), "dom_pct": round(sa_m * 100.0 / tot_m, 1),
                "price_range": f"{sp0:.{dec}f}->{sp1:.{dec}f}",
            })
    micro_b_yi = sum(x["amt_wan"] for x in micro_waves_b) / 1e4
    micro_s_yi = sum(x["amt_wan"] for x in micro_waves_s) / 1e4
    top_micro_waves = sorted(micro_waves_b + micro_waves_s, key=lambda x: -x["amt_wan"])[:6]

    # V3-3b: Stealth Round-Lot & Jitter-Interval TWAP Algo Detector (catches 20/50/100-hand bots with ±40% jitter)
    stealth_algos = []
    min_stealth_amt = max(2_000_000.0, tot_reg * 0.004)  # >=200w or >=0.4% of daily turnover
    for (side_k, h_k), seq_dict in stealth_seq_map.items():
        if len(seq_dict) < 12:
            continue
        tot_a = sum(v[2] for v in seq_dict.values())
        if tot_a < min_stealth_amt:
            continue
        opp_side = "S" if side_k == "B" else "B"
        opp_cnt = len(stealth_seq_map.get((opp_side, h_k), {}))
        asym = len(seq_dict) / max(1, opp_cnt)
        is_round10 = (h_k % 10 == 0)

        evs = sorted(seq_dict.values(), key=lambda x: x[0])
        uniq_evs = []
        for s_ev, p_ev, a_ev in evs:
            if not uniq_evs or s_ev > uniq_evs[-1][0]:
                uniq_evs.append([s_ev, p_ev, a_ev])
            else:
                uniq_evs[-1][2] += a_ev
        if len(uniq_evs) < 10:
            continue

        best_run = None
        run = [uniq_evs[0]]
        for k_i in range(1, len(uniq_evs)):
            prev_s = uniq_evs[k_i - 1][0]
            cur_s = uniq_evs[k_i][0]
            gap = cur_s - prev_s
            same_sess = not (prev_s <= 41405 and cur_s >= 46800)
            if same_sess and 2 <= gap <= 90:
                run.append(uniq_evs[k_i])
            else:
                if len(run) >= 10:
                    if best_run is None or len(run) > len(best_run):
                        best_run = run
                run = [uniq_evs[k_i]]
        if len(run) >= 10 and (best_run is None or len(run) > len(best_run)):
            best_run = run

        if best_run is None:
            continue
        dts = [best_run[i][0] - best_run[i - 1][0] for i in range(1, len(best_run))]
        dur_s = best_run[-1][0] - best_run[0][0]
        if dur_s < 120:
            continue
        mean_dt = sum(dts) / len(dts)
        var_dt = sum((d - mean_dt) ** 2 for d in dts) / len(dts)
        cv = math.sqrt(var_dt) / max(0.001, mean_dt)
        dts_sorted = sorted(dts)
        med_dt = dts_sorted[len(dts_sorted) // 2]
        in_band = sum(1 for d in dts if 0.60 * med_dt <= d <= 1.40 * med_dt) / len(dts)

        qualifies = False
        if not is_round10 and len(best_run) >= 10 and (cv <= 0.42 or in_band >= 0.70):
            qualifies = True
        elif is_round10 and ((asym >= 1.8 and len(best_run) >= 12 and cv <= 0.45) or (len(best_run) >= 18 and cv <= 0.30 and in_band >= 0.75)):
            qualifies = True
        if qualifies:
            run_amt = sum(x[2] for x in best_run)
            stealth_algos.append({
                "side": side_k,
                "hands": h_k,
                "is_round_lot": is_round10,
                "hits": len(best_run),
                "start_time": fmt_sec(best_run[0][0]),
                "end_time": fmt_sec(best_run[-1][0]),
                "med_dt_sec": med_dt,
                "cv": round(cv, 2),
                "side_asym": round(asym, 2),
                "filled_wan": round(run_amt / 1e4, 1),
                "price_from": round(best_run[0][1], dec),
                "price_to": round(best_run[-1][1], dec),
            })
    stealth_algos.sort(key=lambda x: -x["filled_wan"])
    stealth_algos = stealth_algos[:8]

    # V3-2: 9-bucket real execution + price return + price impact efficiency (Kyle's Lambda)
    buckets_v3 = []
    prev_close_p = pre_close if pre_close > 0 else 0.0
    for i_bk, (bname, _, _, _, _) in enumerate(BUCKETS):
        bk = bk_flow[i_bk]
        if bk["amt"] <= 0:
            buckets_v3.append({
                "period": bname, "turnover_yi": 0.0, "close": 0.0, "pct": 0.0,
                "big100_net_yi": 0.0, "ad_big_net_yi": 0.0, "pas_big_net_yi": 0.0,
                "retail_net_yi": 0.0, "yi_per_pct": 0.0, "signal": "--",
            })
            continue
        base_p = prev_close_p if prev_close_p > 0 else bk["first_p"]
        seg_pct = (bk["last_p"] / base_p - 1.0) * 100.0 if base_p > 0 else 0.0
        prev_close_p = bk["last_p"]
        b100_net = (bk["big100_b"] - bk["big100_s"]) / 1e8
        ad_net_raw = bk["ad_b"] - bk["ad_s"]
        ad_net = ad_net_raw / 1e8
        pas_net_raw = bk["pas_b"] - bk["pas_s"]
        pas_net = pas_net_raw / 1e8
        ret_net = (bk["ret_b"] - bk["ret_s"]) / 1e8
        yi_per_pct = round(ad_net / seg_pct, 2) if abs(seg_pct) >= 0.25 else 0.0
        net_ratio = ad_net_raw / max(1.0, bk["amt"])
        if net_ratio >= 0.035 and seg_pct >= 0.8:
            sig = "🚀顺势推升"
        elif net_ratio >= 0.035 and seg_pct <= 0.20:
            sig = "🛡️被动托接" if (pas_net_raw > 0 and pas_net_raw >= ad_net_raw * 0.45) else "⚠️买压滞涨"
        elif net_ratio <= -0.035 and seg_pct >= 0.35:
            sig = "⚠️拉高派发"
        elif net_ratio <= -0.035 and seg_pct <= -0.8:
            sig = "🔻放量砸盘"
        elif abs(seg_pct) >= 1.2 and abs(net_ratio) < 0.02:
            sig = "💨轻推真空" if seg_pct > 0 else "💧无承接阴跌"
        else:
            sig = "⚖️拉锯换手"
        buckets_v3.append({
            "period": bname,
            "turnover_yi": round(bk["amt"] / 1e8, 2),
            "close": round(bk["last_p"], dec),
            "pct": round(seg_pct, 2),
            "big100_net_yi": round(b100_net, 2),
            "ad_big_net_yi": round(ad_net, 2),
            "pas_big_net_yi": round(pas_net, 2),
            "retail_net_yi": round(ret_net, 2),
            "yi_per_pct": yi_per_pct,
            "signal": sig,
        })

    # V3-2b: Institutional Intraday T+0 Spread & Estimated PnL (both Fixed>=100w and Adaptive)
    def build_t0_stats(b_vwap_acc, s_vwap_acc, b_amt, s_amt):
        bv = b_vwap_acc[0] / b_vwap_acc[1] if b_vwap_acc[1] > 0 else 0.0
        sv = s_vwap_acc[0] / s_vwap_acc[1] if s_vwap_acc[1] > 0 else 0.0
        spread_pct = (sv / bv - 1.0) * 100.0 if (bv > 0 and sv > 0) else 0.0
        matched_yi = min(b_amt, s_amt) / 1e8
        est_pnl_wan = matched_yi * 1e4 * (sv / bv - 1.0) if (bv > 0 and sv > 0) else 0.0
        if spread_pct >= 0.30:
            verdict = "高抛低吸降本"
        elif spread_pct <= -0.30:
            verdict = "低抛高吸/追涨接筹"
        else:
            verdict = "平价换手"
        return {
            "buy_vwap": round(bv, dec),
            "sell_vwap": round(sv, dec),
            "spread_pct": round(spread_pct, 2),
            "matched_t0_yi": round(matched_yi, 2),
            "est_t0_pnl_wan": round(est_pnl_wan, 1),
            "verdict": verdict,
        }

    t0_big100 = build_t0_stats(vwap_big_b, vwap_big_s, fs_b["100w"], fs_s["100w"])
    t0_adaptive = build_t0_stats(ad_vwap_big_b, ad_vwap_big_s, ad_b["big"], ad_s["big"])
    t0_retail = build_t0_stats(vwap_ret_b, vwap_ret_s, fs_b["lt20w"], fs_s["lt20w"])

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
        # V3 upgrades: adaptive thresholds, intraday T+0, 9-bucket price impact, stealth algos & micro-waves
        "adaptive_flow": {
            "big_thr_wan": round(ad_big_thr / 1e4),
            "super_thr_wan": round(ad_super_thr / 1e4),
            "retail_thr_wan": round(ad_ret_thr / 1e4),
            "big_buy_yi": round(ad_b["big"] / 1e8, 2),
            "big_sell_yi": round(ad_s["big"] / 1e8, 2),
            "big_net_yi": round((ad_b["big"] - ad_s["big"]) / 1e8, 2),
            "big_net_pct_turnover": round((ad_b["big"] - ad_s["big"]) * 100.0 / max(1.0, tot_reg), 2),
            "super_net_yi": round((ad_b["super"] - ad_s["super"]) / 1e8, 2),
            "passive_big_net_yi": round((ad_pas_b["big"] - ad_pas_s["big"]) / 1e8, 2),
            "retail_net_yi": round((ad_b["ret"] - ad_s["ret"]) / 1e8, 2),
        },
        "intraday_t0": {
            "big100": t0_big100,
            "adaptive_big": t0_adaptive,
            "retail": t0_retail,
        },
        "buckets_v3": buckets_v3,
        "stealth_algos": {
            "jitter_round_lot": stealth_algos,
            "micro_waves_3_15w": {
                "buy_waves": len(micro_waves_b),
                "buy_yi": round(micro_b_yi, 2),
                "sell_waves": len(micro_waves_s),
                "sell_yi": round(micro_s_yi, 2),
                "net_yi": round(micro_b_yi - micro_s_yi, 2),
                "top": top_micro_waves,
            },
        },
        "_tick_sec_px": tick_sec_px,
        "_min_series": min_series,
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


def analyze_file(path: str, top_big: int = 25, perm_trials: int = 100, keep_minute_series: bool = False) -> dict:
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
    real_ticks = load_companion_ticks(
        path, dec, orders_by_seq=orders_by_seq, top_n=min(15, top_big),
        pre_close=pre_close, keep_minute_series=keep_minute_series,
    )
    book_queue = load_companion_book(path, dec)

    sec_px_list = []
    if book_queue and "_book_sec_px" in book_queue:
        sec_px_list = book_queue.pop("_book_sec_px")
    if real_ticks and "_tick_sec_px" in real_ticks:
        t_spx = real_ticks.pop("_tick_sec_px")
        if not sec_px_list:
            sec_px_list = t_spx
    if real_ticks and not keep_minute_series and "_min_series" in real_ticks:
        real_ticks.pop("_min_series", None)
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
        af = rk.get("adaptive_flow")
        if af:
            print(
                f"  - 🎚️ **自适应主力门槛 (`>={af['big_thr_wan']}万` / 超大`>={af['super_thr_wan']}万`)**: 实买 **{af['big_buy_yi']}亿** vs 实卖 **{af['big_sell_yi']}亿** -> **净买 {af['big_net_yi']:+.2f}亿** (占成交额 **`{af['big_net_pct_turnover']:+.2f}%`** | 被动净 `{af['passive_big_net_yi']:+.2f}亿` | 超大净 `{af['super_net_yi']:+.2f}亿`)"
            )
        t0 = rk.get("intraday_t0")
        if t0:
            tb = t0["big100"]
            ta = t0["adaptive_big"]
            tr = t0["retail"]
            print(
                f"  - 🔄 **主力日内做T价差**: `>=100万` 卖均-买均 **`{tb['spread_pct']:+.2f}%`** (对敲规模 `{tb['matched_t0_yi']}亿`, 估算做T盈亏 **`{tb['est_t0_pnl_wan']:+.1f}万`** · {tb['verdict']}) | 自适应主力 `{ta['spread_pct']:+.2f}%` ({ta['est_t0_pnl_wan']:+.1f}万) | 散户 `{tr['spread_pct']:+.2f}%`"
            )
        sc = rk.get("suspected_crosses")
        if sc and sc["count"] > 0:
            print(f"  - 🔁 **疑似对倒/过桥单 (`<=2s`配对>=300万)**: 共 `{sc['count']}` 笔 / 合计 **{sc['total_yi']}亿**")
        sb = rk.get("split_order_bursts")
        if sb and (sb["buy_bursts"] > 0 or sb["sell_bursts"] > 0):
            print(
                f"  - 🧩 **隐形拆单脉冲簇 (3s内>=4笔15~100万连扫)**: 拆单买 `{sb['buy_bursts']}`次(**{sb['buy_yi']}亿**) vs 拆单卖 `{sb['sell_bursts']}`次(**{sb['sell_yi']}亿**) -> **净差 {sb['net_yi']:+.2f}亿**"
            )
        sa = rk.get("stealth_algos")
        if sa:
            mw = sa.get("micro_waves_3_15w")
            if mw and (mw["buy_waves"] > 0 or mw["sell_waves"] > 0):
                print(
                    f"  - 🌊 **伪散户小单持续波 (`3~15万`单边60s连击)**: 买波 `{mw['buy_waves']}`次(**{mw['buy_yi']}亿**) vs 卖波 `{mw['sell_waves']}`次(**{mw['sell_yi']}亿**) -> **净差 {mw['net_yi']:+.2f}亿**"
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

    sa_sec = rk.get("stealth_algos") if rk else None
    if sa_sec:
        j_list = sa_sec.get("jitter_round_lot") or []
        mw = sa_sec.get("micro_waves_3_15w") or {}
        mw_top = mw.get("top") or []
        if j_list or mw_top:
            print("\n## 1B. 伪装拆单探测（整十手/抖动间隔 TWAP + 3~15万伪散户单边连击波）")
            for jx in j_list:
                rl_tag = "整十手" if jx["is_round_lot"] else "非整手"
                print(
                    f"  - 🤖 `{jx['start_time']}~{jx['end_time']}` | **{'买(B)' if jx['side']=='B' else '卖(S)'} {jx['hands']}手({rl_tag}) × 中位间隔 {jx['med_dt_sec']}s 连成 {jx['hits']} 次** | 实成 **{jx['filled_wan']}万** | 价格 {jx['price_from']:.{dec}f}->{jx['price_to']:.{dec}f} (抖动CV=`{jx['cv']}`, 买卖偏度=`{jx['side_asym']}x`)"
                )
            for wx in mw_top:
                print(
                    f"  - 🌊 `{wx['time']}` (60s) | **{'小单买波(B)' if wx['side']=='B' else '小单砸波(S)'}** `{wx['orders']}`笔 `3~15万`单 合计 **{wx['amt_wan']}万** (单边占比 `{wx['dom_pct']}%` | 价格 `{wx['price_range']}`)"
                )

    print("\n## 2. 资金档位真实挂撤 (净有效 = 委单 - 撤单)")
    for x in r["tiers"]:
        print(f"  - {x['tier']:18s} | 委买:{x['buy_yi']:6.2f}亿(撤{x['buy_cancel_pct']:4.1f}%) 净买:{x['eff_buy_yi']:6.2f}亿 | 委卖:{x['sell_yi']:6.2f}亿(撤{x['sell_cancel_pct']:4.1f}%) 净卖:{x['eff_sell_yi']:6.2f}亿 | 净差:{x['net_eff_yi']:+6.2f}亿")

    bv3 = rk.get("buckets_v3") if rk else None
    if bv3:
        af_thr = rk["adaptive_flow"]["big_thr_wan"] if rk.get("adaptive_flow") else 100
        print(f"\n## 3. 分时段资金博弈 + 涨跌幅与价格冲击效率（自适应主力 `>={af_thr}万`）")
        print(f"| 时段 | 真实成交 | 时段涨跌 | 全口径>=100万 | 自适应>={af_thr}万 | 被动主力净 | 散户净 | 冲击(亿/1%) | 委单净差 | 盘口定性 |")
        print("| :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: |")
        ord_map = {x["period"]: x for x in r["buckets"]}
        for x in bv3:
            ob = ord_map.get(x["period"], {})
            ord_net = ob.get("net_eff_yi", 0.0)
            imp_s = f"{x['yi_per_pct']:+.2f}" if x["yi_per_pct"] != 0 else "--"
            print(
                f"| {x['period']} | {x['turnover_yi']:.2f}亿 | `{x['pct']:+.2f}%` | {x['big100_net_yi']:+.2f}亿 | **{x['ad_big_net_yi']:+.2f}亿** | {x['pas_big_net_yi']:+.2f}亿 | {x['retail_net_yi']:+.2f}亿 | {imp_s} | {ord_net:+.2f}亿 | {x['signal']} |"
            )
    else:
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


def _analyze_worker(args_tuple):
    path, top_big, perm_trials, keep_minute_series = args_tuple
    return analyze_file(path, top_big=top_big, perm_trials=perm_trials, keep_minute_series=keep_minute_series)


def analyze_multi_days(paths, top_big: int = 15, perm_trials: int = 0) -> dict:
    """Run analyze_file across multiple chronological days and aggregate a continuous institutional ledger."""
    work = [(p, top_big, perm_trials, False) for p in paths]
    if len(work) > 1:
        with concurrent.futures.ProcessPoolExecutor(max_workers=min(6, len(work))) as ex:
            day_results = list(ex.map(_analyze_worker, work))
    else:
        day_results = [_analyze_worker(work[0])] if work else []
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


def pearson_corr(xs, ys) -> float:
    n = len(xs)
    if n < 15:
        return 0.0
    mx = sum(xs) / n
    my = sum(ys) / n
    num = sum((a - mx) * (b - my) for a, b in zip(xs, ys))
    dx = sum((a - mx) ** 2 for a in xs)
    dy = sum((b - my) ** 2 for b in ys)
    den = math.sqrt(dx * dy)
    return num / den if den > 1e-12 else 0.0


def analyze_sector(paths, date_s: str) -> dict:
    """
    V3-4: Cross-stock same-day L2 sector analyzer:
      1. Ranks stocks by adaptive & fixed big-order net suction, % of turnover, passive walls, T+0 edge.
      2. Extracts 3-minute rolling ignition events per stock & clusters Sector Resonance Waves (Lead-Lag order).
      3. Computes 1-minute return Lead-Lag correlation score against leave-one-out sector index.
    """
    work = [(p, 10, 0, True) for p in paths]
    if len(work) > 1:
        with concurrent.futures.ProcessPoolExecutor(max_workers=min(8, len(work))) as ex:
            results = list(ex.map(_analyze_worker, work))
    else:
        results = [_analyze_worker(work[0])] if work else []
    results = [r for r in results if r.get("ok")]
    if not results:
        return {"ok": False, "error": "no valid stock archives for sector analysis"}

    # Build normalized 1-minute return & big-flow grid (0..240) per stock
    grid_len = 242
    stock_ret = {}
    stock_meta = []
    all_ignitions = []  # (min_idx, stock, net_yi, pct_3m, net_pct_turn)

    for r in results:
        st = r["stock"]
        o = r["ohlc"]
        rt = r.get("real_trades") or {}
        rk = r.get("real_ticks") or {}
        bq = r.get("book_queue") or {}
        fsf = rk.get("full_scope_flow") or {}
        af = rk.get("adaptive_flow") or {}
        t0 = (rk.get("intraday_t0") or {}).get("adaptive_big") or {}
        pre = o.get("pre_close_est") or rt.get("pre_close") or 0.0
        cl = rt.get("close") or o.get("close") or 0.0
        pct = (cl / pre - 1.0) * 100.0 if pre > 0 else 0.0
        turn_yi = rt.get("turnover_yi") or rk.get("turnover_yi") or o.get("turnover_yi") or 0.0
        up_seal = (bq.get("limit_up_seal") or {})
        sealed_up = bool(up_seal.get("sealed"))
        first_seal_t = (up_seal.get("first_seal") or {}).get("time", "") if sealed_up else ""

        mser = rk.get("_min_series") or {}
        rk_turn = rk.get("turnover_yi", 0.0) if rk else 0.0
        valid_ticks = bool(rk) and (rk_turn >= turn_yi * 0.20 if turn_yi > 0 else bool(mser))
        ret_arr = [0.0] * grid_len
        prev_p = pre if pre > 0 else 0.0
        for m in range(grid_len):
            rec = mser.get(m)
            if rec is not None:
                p0, p1 = rec[0], rec[1]
                base = prev_p if prev_p > 0 else p0
                if base > 0:
                    ret_arr[m] = (p1 / base - 1.0) * 100.0
                prev_p = p1
        stock_ret[st] = ret_arr

        # Detect 3-minute ignition events per stock (with 12-min cooldown per stock)
        # Calibrated: 3m big net >= max(200w, 0.5% daily turnover) AND 3m gain >= +1.0% (or active sweep >= 0.4% & gain >= +1.5%)
        turn_raw = max(1.0, turn_yi * 1e8)
        ign_thr = max(2_000_000.0, turn_raw * 0.005)
        act_ign_thr = max(1_500_000.0, turn_raw * 0.004)
        stock_igns = []
        last_ign_m = -99
        if valid_ticks:
            for m in range(grid_len - 2):
                if m in (119, 120):  # skip lunch boundary
                    continue
                net_3m = sum((mser[k][3] if k in mser else 0.0) for k in (m, m + 1, m + 2))
                act_3m = sum((mser[k][4] if k in mser else 0.0) for k in (m, m + 1, m + 2))
                if net_3m < ign_thr and act_3m < act_ign_thr:
                    continue
                p_start = mser[m][0] if m in mser else 0.0
                p_end = mser[m + 2][1] if (m + 2) in mser else (mser[m + 1][1] if (m + 1) in mser else p_start)
                pct_3m = (p_end / p_start - 1.0) * 100.0 if p_start > 0 else 0.0
                if (net_3m >= ign_thr and pct_3m >= 1.00) or (act_3m >= act_ign_thr and pct_3m >= 1.50):
                    if m - last_ign_m >= 12:
                        show_net = max(net_3m, act_3m)
                        ev = (m, st, round(show_net / 1e8, 2), round(pct_3m, 2), round(show_net * 100.0 / turn_raw, 2))
                        stock_igns.append(ev)
                        all_ignitions.append(ev)
                        last_ign_m = m

        first_ign = stock_igns[0] if stock_igns else None
        peak_ign = max(stock_igns, key=lambda x: x[2]) if stock_igns else None

        stock_meta.append({
            "stock": st,
            "close": cl,
            "pct": round(pct, 2),
            "turnover_yi": round(turn_yi, 2),
            "has_ticks": valid_ticks,
            "ad_thr_wan": af.get("big_thr_wan", 100) if valid_ticks else 0,
            "full_100w_net_yi": fsf.get("ge_100w_net_yi", 0.0) if valid_ticks else 0.0,
            "ad_big_net_yi": af.get("big_net_yi", 0.0) if valid_ticks else 0.0,
            "ad_net_pct_turn": af.get("big_net_pct_turnover", 0.0) if valid_ticks else 0.0,
            "passive_big_net_yi": af.get("passive_big_net_yi", 0.0) if valid_ticks else 0.0,
            "retail_lt20w_net_yi": fsf.get("retail_lt_20w_net_yi", 0.0) if valid_ticks else 0.0,
            "t0_spread_pct": t0.get("spread_pct", 0.0) if valid_ticks else 0.0,
            "sealed_up": sealed_up,
            "first_seal_time": first_seal_t,
            "first_ignition_time": min_idx_to_str(first_ign[0]) if first_ign else "--",
            "first_ignition_min": first_ign[0] if first_ign else 999,
            "peak_ignition_time": min_idx_to_str(peak_ign[0]) if peak_ign else "--",
            "lead_score": 0.0,
            "role": "",
        })

    # Compute leave-one-out 1-minute return Lead-Lag correlation score across valid-ticks stocks
    valid_meta = [x for x in stock_meta if x["has_ticks"]]
    n_st = len(valid_meta)
    if n_st >= 3:
        tot_ret = [sum(stock_ret[x["stock"]][m] for x in valid_meta) for m in range(grid_len)]
        valid_m = [m for m in range(grid_len) if m not in (120, 121)]  # avoid lunch boundary
        for item in valid_meta:
            st = item["stock"]
            r_i = stock_ret[st]
            s_other = [(tot_ret[m] - r_i[m]) / (n_st - 1) for m in range(grid_len)]
            c_lead = []
            c_lag = []
            for lag in (1, 2):
                xs_l = [r_i[m] for m in valid_m if m + lag < grid_len and not (m <= 120 and m + lag > 120)]
                ys_l = [s_other[m + lag] for m in valid_m if m + lag < grid_len and not (m <= 120 and m + lag > 120)]
                c_lead.append(pearson_corr(xs_l, ys_l))
                xs_g = [r_i[m] for m in valid_m if m - lag >= 0 and not (m > 120 and m - lag <= 120)]
                ys_g = [s_other[m - lag] for m in valid_m if m - lag >= 0 and not (m > 120 and m - lag <= 120)]
                c_lag.append(pearson_corr(xs_g, ys_g))
            item["lead_score"] = round((sum(c_lead) - sum(c_lag)) / 2.0, 3)

    # Cluster Sector Resonance Waves (>=3 distinct stocks igniting within <=10 min span, step <=5 min)
    all_ignitions.sort(key=lambda x: (x[0], -x[4]))
    waves = []
    if all_ignitions:
        cur = [all_ignitions[0]]
        for ev in all_ignitions[1:]:
            same_sess = not (cur[-1][0] <= 120 and ev[0] >= 121)
            if same_sess and (ev[0] - cur[-1][0] <= 5) and (ev[0] - cur[0][0] <= 12):
                cur.append(ev)
            else:
                if len({x[1] for x in cur}) >= 3:
                    waves.append(cur)
                cur = [ev]
        if len({x[1] for x in cur}) >= 3:
            waves.append(cur)

    waves_out = []
    wave_leaders = defaultdict(int)
    for w in waves:
        # Keep earliest ignition per stock within the wave
        dedup = []
        seen_s = set()
        for ev in w:
            if ev[1] not in seen_s:
                seen_s.add(ev[1])
                dedup.append(ev)
        if len(dedup) < 3:
            continue
        t0_m = dedup[0][0]
        wave_leaders[dedup[0][1]] += 1
        waves_out.append({
            "start_time": min_idx_to_str(t0_m),
            "end_time": min_idx_to_str(dedup[-1][0]),
            "stock_count": len(dedup),
            "leader": dedup[0][1],
            "chain": [{
                "stock": x[1], "time": min_idx_to_str(x[0]),
                "offset_min": x[0] - t0_m, "net_yi": x[2], "pct_3m": x[3],
            } for x in dedup[:8]],
        })

    # Assign role labels
    med_turn = sorted([x["turnover_yi"] for x in stock_meta])[len(stock_meta) // 2]
    for x in stock_meta:
        if not x["has_ticks"]:
            x["role"] = "⚪缺逐笔表"
        elif x["pct"] > 0 and x["ad_big_net_yi"] > 0 and x["ad_net_pct_turn"] >= 4.0 and (x["sealed_up"] or x["pct"] >= 6.0 or wave_leaders[x["stock"]] > 0):
            x["role"] = "👑领涨主攻"
        elif x["ad_big_net_yi"] > 0 and max(x["ad_big_net_yi"], x["full_100w_net_yi"]) >= 0.5 and x["turnover_yi"] >= med_turn * 1.5:
            x["role"] = "🏛️中军吸金"
        elif x["ad_big_net_yi"] > 0 and x["pct"] <= 1.0 and x["ad_net_pct_turn"] >= 2.0:
            x["role"] = "🛡️逆势承接"
        elif x["ad_big_net_yi"] < 0 and x["pct"] >= 3.0 and x["ad_net_pct_turn"] <= -2.0:
            x["role"] = "⚠️拉高派发"
        elif x["ad_big_net_yi"] > 0 and x["pct"] > 0:
            x["role"] = "⚡助攻跟随" if x["lead_score"] >= 0 else "🏃后排跟风"
        else:
            x["role"] = "❄️资金流出"

    # Sort: valid_ticks stocks first (by adaptive big-order net buy descending), missing-ticks last
    stock_meta.sort(key=lambda x: (0 if x["has_ticks"] else 1, -x["ad_big_net_yi"], -x["ad_net_pct_turn"]))
    tot_turn = sum(x["turnover_yi"] for x in stock_meta)
    tot_ad_net = sum(x["ad_big_net_yi"] for x in valid_meta)
    tot_100_net = sum(x["full_100w_net_yi"] for x in valid_meta)
    tot_ret_net = sum(x["retail_lt20w_net_yi"] for x in valid_meta)
    avg_pct = sum(x["pct"] for x in stock_meta) / max(1, len(stock_meta))

    return {
        "ok": True,
        "date": date_s,
        "stock_count": len(stock_meta),
        "valid_ticks_count": len(valid_meta),
        "summary": {
            "total_turnover_yi": round(tot_turn, 2),
            "avg_pct": round(avg_pct, 2),
            "total_ad_big_net_yi": round(tot_ad_net, 2),
            "total_100w_net_yi": round(tot_100_net, 2),
            "total_retail_net_yi": round(tot_ret_net, 2),
            "inflow_stocks": sum(1 for x in valid_meta if x["ad_big_net_yi"] > 0),
            "outflow_stocks": sum(1 for x in valid_meta if x["ad_big_net_yi"] < 0),
        },
        "resonance_waves": waves_out,
        "stocks": stock_meta,
    }


def print_sector_markdown(s: dict):
    sm = s["summary"]
    print(f"# L2 板块横向主力吸金与时间轴传导分析 ({s['date']} | 共 {s['stock_count']} 只)")
    print(
        f"- **板块总成交**: `{sm['total_turnover_yi']:.2f}亿` | 等权均涨幅 **`{sm['avg_pct']:+.2f}%`** | 主力净流入 `{sm['inflow_stocks']}` 只 / 流出 `{sm['outflow_stocks']}` 只"
    )
    print(
        f"- **板块主力全口径净买**: 自适应主力 **`{sm['total_ad_big_net_yi']:+.2f}亿`** | 固定`>=100万` **`{sm['total_100w_net_yi']:+.2f}亿`** | 散户`<20万` **`{sm['total_retail_net_yi']:+.2f}亿`**\n"
    )

    waves = s.get("resonance_waves") or []
    print(f"## 1. 板块集体点火传导链（3分钟主力点火波次，共检出 `{len(waves)}` 波）")
    if not waves:
        print("  - 当日未检出 >=3 只标的同步点火的共振波次。")
    else:
        for i_w, w in enumerate(waves, 1):
            parts = []
            for c in w["chain"]:
                off = "先手" if c["offset_min"] == 0 else f"+{c['offset_min']}m"
                parts.append(f"`{c['time']}` **{c['stock']}**({off}, {c['net_yi']:+.2f}亿/{c['pct_3m']:+.1f}%)")
            print(f"  - **第 {i_w} 波 (`{w['start_time']}~{w['end_time']}`, {w['stock_count']}只共振, 先手={w['leader']})**: " + " -> ".join(parts))

    print("\n## 2. 板块个股主力吸金与领涨先导排行（按自适应主力净买排序）")
    print("| 标的 | 涨跌 | 成交额 | 门槛 | **自适应主力净(占成交)** | 固定>=100万 | 被动净 | 散户<20万 | 做T价差 | 首点火/封板 | 先导度 | 角色定性 |")
    print("| :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: |")
    for x in s["stocks"]:
        ign_s = f"{x['first_ignition_time']}"
        if x["sealed_up"] and x["first_seal_time"]:
            ign_s += f" / 封{x['first_seal_time'][:5]}"
        if not x["has_ticks"]:
            print(
                f"| **{x['stock']}** | `{x['pct']:+.2f}%` | {x['turnover_yi']:.2f}亿 | -- | -- | -- | -- | -- | -- | {ign_s} | -- | {x['role']} |"
            )
            continue
        print(
            f"| **{x['stock']}** | `{x['pct']:+.2f}%` | {x['turnover_yi']:.2f}亿 | {x['ad_thr_wan']}w | **{x['ad_big_net_yi']:+.2f}亿** (`{x['ad_net_pct_turn']:+.1f}%`) | {x['full_100w_net_yi']:+.2f}亿 | {x['passive_big_net_yi']:+.2f}亿 | {x['retail_lt20w_net_yi']:+.2f}亿 | `{x['t0_spread_pct']:+.2f}%` | {ign_s} | `{x['lead_score']:+.3f}` | {x['role']} |"
        )


def main():
    ap = argparse.ArgumentParser(description="Analyze archived Tongdaxin Level-2 逐笔委托 / 十档队列 / 逐笔成交 .csv.gz data")
    ap.add_argument("query", nargs="?", default="", help="股票名称、代码或 .csv.gz 文件路径")
    ap.add_argument("--list", action="store_true", help="列出云盘缓存中所有可用的 L2 归档文件")
    ap.add_argument("--date", default="", help="指定日期 YYYYMMDD（默认取最新一期）")
    ap.add_argument("--multi", action="store_true", help="开启多日连续主力账本汇总（默认近 5 日，可用 --days 调整）")
    ap.add_argument("--days", type=int, default=0, help="多日连续账本天数（如 --days 5，隐含 --multi）")
    ap.add_argument("--sector", default="", help="板块横向时间轴传导分析：传 ALL（当日全部归档）或逗号分隔股票名")
    ap.add_argument("--json", action="store_true", help="输出结构化 JSON（便于其他程序/Agent 解析）")
    ap.add_argument("--top", type=int, default=25, help="展示的最大巨单条数（默认 25）")
    ap.add_argument("--trials", type=int, default=100, help="随机洗牌对照次数（默认 100，设 0 可跳过加速）")
    args = ap.parse_args()

    cdir = default_cache_dir()
    if args.sector:
        sec_date, paths = resolve_sector_files(args.sector, args.date, cdir)
        res = analyze_sector(paths, sec_date)
        if args.json:
            print(json.dumps(res, ensure_ascii=False, indent=2))
        else:
            print_sector_markdown(res)
        return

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
