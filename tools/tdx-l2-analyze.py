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
    trades_set = {os.path.basename(p) for p in files if p.endswith("_trades.csv.gz")}
    items = []
    for p in files:
        bn = os.path.basename(p)
        if bn.endswith("_trades.csv.gz") or bn.endswith(".am.csv.gz"):
            continue
        base = bn[:-7]
        date_s, stock_s = ("", base)
        if "_" in base:
            date_s, stock_s = base.split("_", 1)
        t_bn = f"{base}_trades.csv.gz"
        has_trades = t_bn in trades_set
        items.append({
            "file": bn,
            "path": p,
            "date": date_s,
            "stock": stock_s,
            "size_mb": round(os.path.getsize(p) / (1024 * 1024), 2),
            "has_trades": has_trades,
            "trades_path": os.path.join(cache_dir, t_bn) if has_trades else "",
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

    print(f"# L2 逐笔深度透视：{r['stock']} ({r['date']})")
    print(f"- 委托归档: `{r['file']}` ({r['total_records']:,} 笔 | `{r['time_range']}`)")
    if r["coverage_warning"]:
        print(f"- ⚠️ **{r['coverage_warning']}**")
    if rt:
        auc_trial = f" | 竞价试盘区间={rt.get('call_auction_trial_range','--')}, 09:25成交={rt['open_auction_yi']}亿" if rt.get("call_auction_trial_range") else ""
        print(f"- 成交归档: `{rt['trades_file']}` (**{rt['trade_count']:,}** 条全天分笔成交 | `09:25~15:00` 总额 **{rt['turnover_yi']}亿**{auc_trial})")
        print(f"- 真实行情: 昨收={fp(o['pre_close_est'])} | 开={fp(rt['open'])} | 高={fp(rt['high'])} (@{rt['high_time']}) | 低={fp(rt['low'])} (@{rt['low_time']}) | 午后高={fp(rt['pm_high'])} (@{rt['pm_high_time']}) | 收={fp(rt['close'])} | **真实VWAP={fp(rt['vwap'])}**")
        print(f"- 主动成交: **外盘主动买(B) {rt['active_buy_yi']}亿** vs **内盘主动卖(S) {rt['active_sell_yi']}亿** -> **主动净买 {rt['active_net_yi']:+.2f}亿** | 单笔>=100万主动净买 **{rt['big_100w_active_net_yi']:+.2f}亿** (买{rt['big_100w_active_buy_yi']}亿/卖{rt['big_100w_active_sell_yi']}亿)")
        if rt.get("early_gap_backfill"):
            gb = rt["early_gap_backfill"]
            print(f"- 🧩 **早盘缺失段成交补全 ({gb['window']})**: 区间 [{fp(gb['low'])}~{fp(gb['high'])}] | 外盘主动买 **{gb['active_buy_yi']}亿** vs 内盘主动卖 **{gb['active_sell_yi']}亿** (净差 **{gb['active_net_yi']:+.2f}亿**)")
    else:
        print(f"- 模拟撮合 (无独立_trades表): 昨收≈{fp(o['pre_close_est'])} | 开={fp(o['open'])} | 高={fp(o['high'])} (@{o['high_time']}) | 低={fp(o['low'])} (@{o['low_time']}) | 午后高={fp(o['pm_high'])} (@{o['pm_high_time']}) | 收={fp(o['close'])} | **VWAP≈{fp(o['vwap'])}** | 模拟成交≈{o['turnover_yi']}亿")

    print(f"- 全天挂撤: 委买 {t['buy_yi']}亿 (撤 {t['bc_yi']}亿 / {t['buy_cancel_pct']}%) -> **净有效买 {t['eff_buy_yi']}亿** | 委卖 {t['sell_yi']}亿 (撤 {t['sc_yi']}亿 / {t['sell_cancel_pct']}%) -> **净有效卖 {t['eff_sell_yi']}亿** | **挂单净差 {t['net_eff_yi']:+.2f}亿**")
    print(f"- 撤单指纹: <=2s极速撤单占撤单 `{q['fast_cancel_le_2s_pct']}%` | <=5s快撤 `{q['fast_cancel_le_5s_pct']}%` ({q['fast_cancel_le_5s_yi']}亿) | >60s慢撤 `{q['slow_cancel_gt_60s_pct']}%` | 零股卖单 `{q['odd_lot_sell_orders']}` 笔\n")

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

    if r["top_super_orders"]:
        print(f"\n## 4. 核心巨单追踪 (>=800万, 按时间排序 Top {len(r['top_super_orders'])})")
        for ev in r["top_super_orders"]:
            cstr = f" -> {ev['cancel']}" if ev["cancel"] else " (未撤/实单)"
            print(f"  - {ev['time']} {ev['flag']:2s} @ {ev['price']:.{dec}f} | {ev['hands']:6d}手 ({ev['amt_wan']:7.1f}万){cstr} [Seq={ev['seq']}]")


def main():
    ap = argparse.ArgumentParser(description="Analyze archived Tongdaxin Level-2 逐笔委托 & 逐笔成交 .csv.gz data")
    ap.add_argument("query", nargs="?", default="", help="股票名称、代码或 .csv.gz 文件路径")
    ap.add_argument("--list", action="store_true", help="列出云盘缓存中所有可用的 L2 归档文件")
    ap.add_argument("--date", default="", help="指定日期 YYYYMMDD（默认取最新一期）")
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
                tr_tag = " [+逐笔成交]" if it["has_trades"] else ""
                print(f"  - {it['date']} | {it['stock']:12s} | {it['size_mb']:6.2f} MB{tr_tag} | {it['path']}")
        return

    target = resolve_target_file(args.query, args.date, cdir)
    res = analyze_file(target, top_big=args.top, perm_trials=args.trials)
    if args.json:
        print(json.dumps(res, ensure_ascii=False, indent=2))
    else:
        print_markdown(res)


if __name__ == "__main__":
    main()
