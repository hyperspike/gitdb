#!/usr/bin/env python3
"""Summarise run.sh output (JSON lines) as a markdown table: median over reps.

usage: summarize.py results/results.jsonl [--raw]
"""
import json
import statistics
import sys
from collections import defaultdict


def main() -> None:
    path = sys.argv[1]
    raw = "--raw" in sys.argv
    rows = [json.loads(l) for l in open(path) if l.startswith("{")]
    if raw:
        for d in rows:
            c = d["control"]
            print(f"rep{d.get('rep', '?')} {d['router']:4} {d['scenario']:22} {d['mib_per_s']:8.0f} MiB/s "
                  f"p50 {c['p50_ms']:6.2f} p99 {c['p99_ms']:7.2f} p999 {c['p999_ms']:7.2f} cerr {c['errors']} "
                  f"rss {d['peak_rss_mib']:6.0f} cpu {d['router_cpu_s']:6.2f} "
                  f"perr {d['push_errors']} drop {d['dropped_sinks']} {d.get('first_error', '')}")
        return

    groups = defaultdict(list)
    order = []
    for d in rows:
        k = (d["scenario"], d["router"])
        if k not in groups:
            order.append(k)
        groups[k].append(d)

    med = lambda xs: statistics.median(xs) if xs else 0.0
    print("| scenario | router | n | MiB/s | Apply p50 ms | Apply p99 ms | Apply p99.9 ms | peak RSS MiB | router CPU s | CPU s/GiB | push errs | drops |")
    print("|---|---|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|")
    for k in sorted(order, key=lambda k: (order.index((k[0], "go")) if (k[0], "go") in order else 0, k[1])):
        ds = groups[k]
        c = lambda f: med([d["control"][f] for d in ds])
        f = lambda f: med([d.get(f, 0) for d in ds])
        tp = f"{f('mib_per_s'):.0f}" if f("mib_per_s") else "–"
        cpg = f"{f('router_cpu_s_per_gib'):.2f}" if f("router_cpu_s_per_gib") else "–"
        print(f"| {k[0]} | {k[1]} | {len(ds)} | {tp} | {c('p50_ms'):.2f} | {c('p99_ms'):.2f} | {c('p999_ms'):.2f} "
              f"| {f('peak_rss_mib'):.0f} | {f('router_cpu_s'):.2f} | {cpg} "
              f"| {sum(d['push_errors'] for d in ds)} | {sum(d['dropped_sinks'] for d in ds)} |")


if __name__ == "__main__":
    main()
