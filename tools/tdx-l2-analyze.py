#!/usr/bin/env python3
"""
tdx-l2-analyze — Fast Level-2 逐笔委托 X-ray analyzer for AI Agents & CLI.
Reads archived .csv.gz files from ~/GoogleDrive/AntigravityArchive/02-Trading-and-Research/tdx_l2_cache/
and outputs a compact, high-signal report (or --json) in ~2-4 seconds without flooding LLM context.

Usage:
  tdx-l2-analyze --list
  tdx-l2-analyze 华胜天成
  tdx-l2-analyze 常山北明 --date 20261211
  tdx-l2-analyze /path/to/20261211_九阳股份.csv.gz --json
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
    items = []
    for p in files:
        bn = os.path.basename(p)
        base = bn[:-7]
        date_s, stock_s = ("", base)
        if "_" in base:
            date_s, stock_s = base.split("_", 1)
        items.append({
            "file": bn,
            "path": p,
            "date": date_s,
            "stock": stock_s,
            "size_mb": round(os.path.getsize(p) / (1024 * 1024), 2),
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


def analyze_file(path: str, top_big: int = 25) -> dict:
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
        for r in rd:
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
                orders_by_seq[seq] = (t, to_sec(t), p, sh, side, amt)
                if p > 0 and otype == "limit":
                    price_freq[p] += 1
            else:
                cancels_by_seq[seq] = (t, to_sec(t), sh, amt)

    if not rows:
        return {"ok": False, "file": path, "error": "empty file"}

    valid_prices = sorted([p for p, c in price_freq.items() if c >= 5])
    min_p = valid_prices[0] if valid_prices else 0.0
    max_p = valid_prices[-1] if valid_prices else 0.0
    dec = 3 if is_3dec else 2
    scale = 1000 if is_3dec else 100

    # Solve preClose if both limit-up and limit-down were present in orderbook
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

    # Totals & cancel latency
    tot = {"buy_cnt": 0, "buy_sh": 0, "buy_amt": 0.0,
           "sell_cnt": 0, "sell_sh": 0, "sell_amt": 0.0,
           "bc_cnt": 0, "bc_sh": 0, "bc_amt": 0.0,
           "sc_cnt": 0, "sc_sh": 0, "sc_amt": 0.0}

    lat_keys = ["0s_same_sec", "1_2s", "3_5s", "6_15s", "16_60s", "gt_60s", "unmatched"]
    lat_cnt = {k: 0 for k in lat_keys}
    lat_amt = {k: 0.0 for k in lat_keys}

    for seq, (ct, csec, csh, camt) in cancels_by_seq.items():
        if seq in orders_by_seq:
            ot, osec, op, osh, oside, oamt = orders_by_seq[seq]
            dt = max(0, csec - osec)
            k = ("0s_same_sec" if dt == 0 else "1_2s" if dt <= 2 else "3_5s" if dt <= 5
                 else "6_15s" if dt <= 15 else "16_60s" if dt <= 60 else "gt_60s")
            lat_cnt[k] += 1
            lat_amt[k] += camt
        else:
            lat_cnt["unmatched"] += 1
            lat_amt["unmatched"] += camt

    # Tiers & time buckets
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

    # Simulated continuous matching for accurate OHLC & VWAP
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
        # Totals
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

        ref_amt = orders_by_seq[seq][5] if (otype == "cancel" and seq in orders_by_seq) else amt
        tk = tier_of(ref_amt)
        st = tiers[tk]
        if otype != "cancel" and side == "B": st[0] += 1; st[1] += amt
        elif otype == "cancel" and side == "B": st[2] += 1; st[3] += amt
        elif otype != "cancel" and side == "S": st[4] += 1; st[5] += amt
        else: st[6] += 1; st[7] += amt

        if otype != "cancel" and amt >= 8_000_000:
            can_info = ""
            if seq in cancels_by_seq:
                ct, csec, csh, camt = cancels_by_seq[seq]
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

        # Orderbook simulation (limit orders within valid price band)
        if min_p <= p <= max_p and (otype == "limit" or otype == "cancel"):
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

    cp, cv = solve_auction(book_b, book_s)
    if cp > 0:
        close_p = cp
        traded_sh += cv
        traded_amt += cp * cv
    vwap = round(traded_amt / traded_sh, dec) if traded_sh > 0 else 0.0
    if day_low > 900000:
        day_low = 0.0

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

    tot_can_cnt = max(1, sum(lat_cnt.values()))
    tot_can_amt = max(1.0, sum(lat_amt.values()))
    eff_b_tot = (tot["buy_amt"] - tot["bc_amt"]) / 1e8
    eff_s_tot = (tot["sell_amt"] - tot["sc_amt"]) / 1e8

    return {
        "ok": True,
        "file": path,
        "date": date_s,
        "stock": stock_s,
        "decimals": dec,
        "time_range": f"{rows[0][0]} ~ {rows[-1][0]}",
        "total_records": len(rows),
        "ohlc_sim": {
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
            "sim_turnover_yi": round(traded_amt / 1e8, 2),
        },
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
            "fast_cancel_le_5s_pct": round((lat_cnt["0s_same_sec"] + lat_cnt["1_2s"] + lat_cnt["3_5s"]) * 100 / tot_can_cnt, 1),
            "slow_cancel_gt_60s_pct": round(lat_cnt["gt_60s"] * 100 / tot_can_cnt, 1),
            "fast_cancel_le_5s_yi": round((lat_amt["0s_same_sec"] + lat_amt["1_2s"] + lat_amt["3_5s"]) / 1e8, 2),
            "odd_lot_sell_orders": odd_sells,
        },
        "tiers": tier_out,
        "buckets": bucket_out,
        "top_super_orders": top_events,
    }


def print_markdown(r: dict):
    dec = r["decimals"]
    fp = lambda v: f"{v:.{dec}f}" if v else "--"
    o = r["ohlc_sim"]
    t = r["totals"]
    q = r["quant_fingerprint"]
    print(f"# L2 逐笔深度透视：{r['stock']} ({r['date']})")
    print(f"- 归档文件: `{r['file']}`")
    print(f"- 时间覆盖: `{r['time_range']}` | 总逐笔记录: **{r['total_records']:,}** 笔")
    print(f"- 撮合还原: 昨收≈{fp(o['pre_close_est'])} | 开={fp(o['open'])} | 高={fp(o['high'])} (@{o['high_time']}) | 低={fp(o['low'])} (@{o['low_time']}) | 午后高={fp(o['pm_high'])} (@{o['pm_high_time']}) | 收={fp(o['close'])} | **VWAP均价={fp(o['vwap'])}** | 模拟成交额≈{o['sim_turnover_yi']}亿")
    print(f"- 全天总挂撤: 委买 {t['buy_yi']}亿 (撤 {t['bc_yi']}亿 / {t['buy_cancel_pct']}%) -> **净有效买 {t['eff_buy_yi']}亿** | 委卖 {t['sell_yi']}亿 (撤 {t['sc_yi']}亿 / {t['sell_cancel_pct']}%) -> **净有效卖 {t['eff_sell_yi']}亿** | **真实净买差 {t['net_eff_yi']:+.2f}亿**")
    print(f"- 量化/撤单指纹: <=2s极速撤单占比 `{q['fast_cancel_le_2s_pct']}%` | <=5s快撤占比 `{q['fast_cancel_le_5s_pct']}%` ({q['fast_cancel_le_5s_yi']}亿) | >60s慢撤占比 `{q['slow_cancel_gt_60s_pct']}%` | 零股卖单 `{q['odd_lot_sell_orders']}` 笔\n")

    print("## 1. 资金档位真实挂撤 (净有效 = 委单 - 撤单)")
    for x in r["tiers"]:
        print(f"  - {x['tier']:18s} | 委买:{x['buy_yi']:6.2f}亿(撤{x['buy_cancel_pct']:4.1f}%) 净买:{x['eff_buy_yi']:6.2f}亿 | 委卖:{x['sell_yi']:6.2f}亿(撤{x['sell_cancel_pct']:4.1f}%) 净卖:{x['eff_sell_yi']:6.2f}亿 | 净差:{x['net_eff_yi']:+6.2f}亿")

    print("\n## 2. 分时段资金博弈")
    for b in r["buckets"]:
        print(f"  - {b['period']:18s} | 净有效买:{b['eff_buy_yi']:6.2f}亿(撤{b['buy_cancel_pct']:4.1f}%) | 净有效卖:{b['eff_sell_yi']:6.2f}亿(撤{b['sell_cancel_pct']:4.1f}%) | 净差:{b['net_eff_yi']:+6.2f}亿")

    if r["top_super_orders"]:
        print(f"\n## 3. 核心巨单追踪 (>=800万, 按时间排序 Top {len(r['top_super_orders'])})")
        for ev in r["top_super_orders"]:
            cstr = f" -> {ev['cancel']}" if ev["cancel"] else " (未撤/实单)"
            print(f"  - {ev['time']} {ev['flag']:2s} @ {ev['price']:.{dec}f} | {ev['hands']:6d}手 ({ev['amt_wan']:7.1f}万){cstr} [Seq={ev['seq']}]")


def main():
    ap = argparse.ArgumentParser(description="Analyze archived Tongdaxin Level-2 逐笔委托 .csv.gz data")
    ap.add_argument("query", nargs="?", default="", help="股票名称、代码或 .csv.gz 文件路径")
    ap.add_argument("--list", action="store_true", help="列出云盘缓存中所有可用的 L2 归档文件")
    ap.add_argument("--date", default="", help="指定日期 YYYYMMDD（默认取最新一期）")
    ap.add_argument("--json", action="store_true", help="输出结构化 JSON（便于其他程序/Agent 解析）")
    ap.add_argument("--top", type=int, default=25, help="展示的最大巨单条数（默认 25）")
    args = ap.parse_args()

    cdir = default_cache_dir()
    if args.list or not args.query:
        items = list_archives(cdir)
        if args.json:
            print(json.dumps({"ok": True, "cache_dir": cdir, "count": len(items), "items": items}, ensure_ascii=False, indent=2))
        else:
            print(f"[L2 云盘归档目录] {cdir} (共 {len(items)} 个文件)")
            for it in items:
                print(f"  - {it['date']} | {it['stock']:12s} | {it['size_mb']:6.2f} MB | {it['path']}")
        return

    target = resolve_target_file(args.query, args.date, cdir)
    res = analyze_file(target, top_big=args.top)
    if args.json:
        print(json.dumps(res, ensure_ascii=False, indent=2))
    else:
        print_markdown(res)


if __name__ == "__main__":
    main()
