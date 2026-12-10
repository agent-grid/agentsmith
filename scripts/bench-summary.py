#!/usr/bin/env python3
"""bench-summary.py DIR...: summarise bench-*.yml results.

Reads every result.json under the given directories (from
`gh run download <run-id> -D DIR`) and prints one Markdown row per
provider × workload × cache cell: n, median, p90 (nearest rank), the
spread of vCPU and memory seen, and the median cost per run at the
per-minute price given with --price provider=USD (billed minutes are
whole minutes per job, rounded up, as GitHub and Blacksmith bill them;
the timed region is a lower bound on the billed job).

Run with python3 -I. Standard library only.
"""
import argparse
import json
import math
import os
import statistics
import sys


def load(dirs):
    out = []
    for d in dirs:
        for root, _, files in os.walk(d):
            for f in files:
                if f == "result.json":
                    with open(os.path.join(root, f)) as fh:
                        out.append(json.load(fh))
    return out


def p90(xs):
    xs = sorted(xs)
    return xs[max(0, math.ceil(0.9 * len(xs)) - 1)]


def fmt(s):
    s = round(s)
    return f"{s // 60}m {s % 60:02d}s" if s >= 60 else f"{s}s"


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("dirs", nargs="+")
    ap.add_argument("--price", action="append", default=[],
                    help="provider=USD per minute, e.g. blacksmith-2vcpu=0.004")
    ap.add_argument("--json", action="store_true", help="print cells as JSON")
    a = ap.parse_args()
    price = {k: float(v) for k, v in (p.split("=", 1) for p in a.price)}
    cells = {}
    for r in load(a.dirs):
        cells.setdefault((r["provider"], r["workload"], r["cache"]), []).append(r)
    rows = []
    for (prov, wl, cache), rs in sorted(cells.items()):
        secs = [r["seconds"] for r in rs]
        med = statistics.median(secs)
        rows.append({
            "provider": prov, "workload": wl, "cache": cache, "n": len(rs),
            "median_s": round(med, 1), "p90_s": round(p90(secs), 1),
            "min_s": round(min(secs), 1), "max_s": round(max(secs), 1),
            "restore_median_s": round(statistics.median(r["restore_seconds"] for r in rs), 1),
            "nproc": sorted({r["nproc"] for r in rs}),
            "mem_gb": sorted({r["mem_gb"] for r in rs if r["mem_gb"]}),
            "load_before_max": max((r["load_before"] or 0) for r in rs),
            "runners": len({r["runner_name"] for r in rs}),
            "cpu": sorted({r["cpu_model"] or "?" for r in rs}),
            "cost_per_run": (round(math.ceil(med / 60) * price[prov], 4)
                             if prov in price else None),
            "first": min(r["finished_at"] for r in rs),
            "last": max(r["finished_at"] for r in rs),
        })
    if a.json:
        json.dump(rows, sys.stdout, indent=1)
        return
    print("| Provider | Workload | Cache | n | Median | p90 | vCPU | RAM GB | Cost/run |")
    print("|---|---|---|---|---|---|---|---|---|")
    for r in rows:
        cost = f"${r['cost_per_run']:.3f}" if r["cost_per_run"] is not None else "?"
        print(f"| {r['provider']} | {r['workload']} | {r['cache']} | {r['n']} | "
              f"{fmt(r['median_s'])} | {fmt(r['p90_s'])} | "
              f"{'/'.join(map(str, r['nproc']))} | {'/'.join(map(str, r['mem_gb']))} | {cost} |")


if __name__ == "__main__":
    main()
