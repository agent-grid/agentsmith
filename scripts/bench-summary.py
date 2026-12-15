#!/usr/bin/env python3
"""Summarize a published sample cohort or raw benchmark artifacts.

Use --samples docs/benchmark-samples.json to reproduce the published cells.
Directory inputs (from gh run download) report the timed workload and a
lower bound on billed cost because result.json is recorded before job exit.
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
    if s < 1:
        return f"{s:.1f}s"
    s = round(s)
    return f"{s // 60}m {s % 60:02d}s" if s >= 60 else f"{s}s"


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("dirs", nargs="*")
    ap.add_argument("--samples", type=argparse.FileType("r"), help="sanitized cohort with full job times")
    ap.add_argument("--price", action="append", default=[],
                    help="provider=USD per minute, e.g. blacksmith-2vcpu=0.004")
    ap.add_argument("--json", action="store_true", help="print cells as JSON")
    a = ap.parse_args()
    if bool(a.dirs) == bool(a.samples):
        ap.error("supply artifact directories or --samples, separately")
    price = {k: float(v) for k, v in (p.split("=", 1) for p in a.price)}
    cells = {}
    samples = json.load(a.samples) if a.samples else load(a.dirs)
    if a.samples:
        price.setdefault("github-hosted", 0.012)
    seen = set()
    for r in samples:
        cell = r["provider"], r["workload"], r["cache"]
        sample = (*cell, r["replicate"]) if a.samples else (*cell, r["run_id"], r["run"])
        if sample in seen:
            ap.error(f"duplicate benchmark sample: {sample}")
        seen.add(sample)
        cells.setdefault(cell, []).append(r)
    rows = []
    for (prov, wl, cache), rs in sorted(cells.items()):
        if a.samples:
            secs = [r["job_seconds" if wl == "release" else "workload_seconds"] for r in rs]
            job_secs = [r["job_seconds"] for r in rs]
            vcpu_field, ram_field = "vcpus_or_cores", "ram_gib"
            dates = [r["date_utc"] for r in rs]
        else:
            secs = job_secs = [r["seconds"] for r in rs]
            vcpu_field, ram_field = "nproc", "mem_gb"
            dates = [r["finished_at"] for r in rs]

        cost = None
        if prov in price:
            cost = statistics.median(math.ceil(s / 60) for s in job_secs) * price[prov]
        elif a.samples and prov == "self-hosted":
            cost = statistics.median(job_secs) * 160 / (43800 * 60)
        elif a.samples and prov == "self-hosted-macos":
            cost = 0

        rows.append({
            "provider": prov, "workload": wl, "cache": cache, "n": len(rs),
            "median_s": round(statistics.median(secs), 2), "p90_s": round(p90(secs), 2),
            "min_s": min(secs), "max_s": max(secs),
            "nproc": sorted({r[vcpu_field] for r in rs}),
            "mem_gb": sorted({r[ram_field] for r in rs if r[ram_field]}),
            "cost_per_run": round(cost, 6) if cost is not None else None,
            "first": min(dates), "last": max(dates),
        })
    if a.json:
        json.dump(rows, sys.stdout, indent=1)
        return
    if not a.samples:
        print("Workload time only. Cost is a lower bound on the full job.")
    print("| Provider | Workload | Cache | n | Median | p90 | vCPU | RAM GB | Cost/run |")
    print("|---|---|---|---|---|---|---|---|---|")
    for r in rows:
        cost = f"${r['cost_per_run']:.3f}" if r["cost_per_run"] is not None else "?"
        print(f"| {r['provider']} | {r['workload']} | {r['cache']} | {r['n']} | "
              f"{fmt(r['median_s'])} | {fmt(r['p90_s'])} | "
              f"{'/'.join(map(str, r['nproc']))} | {'/'.join(map(str, r['mem_gb']))} | {cost} |")


if __name__ == "__main__":
    main()
