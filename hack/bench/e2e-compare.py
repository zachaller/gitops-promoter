#!/usr/bin/env python3
"""Compare two JSONL files written by internal/controller/perf_e2e_test.go (base and head).

Rows are grouped by (scmserver latency, k, phase). Promotion rounds of all repeats are pooled; the table shows the
median of each version and the head/base change. Usage: e2e-compare.py base.jsonl head.jsonl
"""
import json
import statistics
import sys
from collections import defaultdict

FIELDS = [
    ("wall_ms", "time to all promoted (ms)"),
    ("x:last_push_ms", "last push after first (ms)"),
    ("env_p50_ms", "env p50 (ms)"),
    ("env_p95_ms", "env p95 (ms)"),
    ("settle_ms", "tail after promoted (ms)"),
    ("git_cpu_ms", "git CPU (ms)"),
    ("disk_mb", "clone disk (MB)"),
    ("clones", "clones"),
    ("c:git_clone", "git clones run"),
    ("c:git_fetch", "fetches"),
    ("c:git_fetch_notes", "notes fetches"),
    ("c:git_ls_remote", "ls-remotes"),
    ("c:git_push_notes", "notes pushes"),
    ("c:git_failures", "git failures"),
    ("c:git_push_notes_failures", "  of which notes push"),
    ("c:git_fetch_failures", "  of which fetch"),
    ("c:git_fetch_seconds", "fetch time (s)"),
    ("c:scm_upload_pack_bytes_out", "fetch download from server (bytes)"),
    ("c:scm_upload_pack_bytes_in", "fetch negotiation sent (bytes)"),
    ("c:scm_upload_pack_requests", "fetch requests at server"),
    ("c:scm_info_refs_bytes_out", "ref advertisements (bytes)"),
    ("c:scm_info_refs_requests", "ref advertisement requests"),
    ("c:scm_receive_pack_bytes_in", "push upload (bytes)"),
    ("x:git_pss_peak_mb", "git memory peak, summed PSS (MB)"),
    ("x:git_pss_mean_mb", "git memory mean, summed PSS (MB)"),
    ("x:git_procs_peak", "git processes peak"),
    ("x:ctrl_heap_peak_mb", "controller Go heap peak (MB)"),
    ("x:ctrl_rss_peak_mb", "test process RSS peak (MB)"),
    ("c:scm_calls", "SCM API calls"),
    ("c:reconciles_ctp", "CTP reconciles"),
    ("c:reconciles_ctph", "CTPH reconciles"),
    ("c:reconciles_pr", "PR reconciles"),
    ("c:reconcile_errors", "reconcile errors"),
    ("c:reconcile_errors_ctp", "  of which CTP"),
    ("c:reconcile_errors_ctph", "  of which CTPH"),
    ("c:reconcile_errors_ps", "  of which PS"),
    ("c:reconcile_errors_pr", "  of which PR"),
    ("c:reconcile_seconds_ctp", "CTP reconcile time (s)"),
]


def load(path):
    groups = defaultdict(list)
    with open(path) as f:
        for line in f:
            if line.strip():
                r = json.loads(line)
                groups[(r.get("latency_ms", 0), r["k"], r["phase"])].append(r)
    return groups


def value(r, field):
    if field.startswith("c:"):
        return r["counters"].get(field[2:], 0.0)
    if field.startswith("x:"):
        return (r.get("extra") or {}).get(field[2:], 0.0)
    return r[field]


def fmt(v):
    if v is None:
        return "-"
    if abs(v) >= 100:
        return f"{v:.0f}"
    return f"{v:.3g}"


def main():
    base, head = load(sys.argv[1]), load(sys.argv[2])
    order = {"cold-start": 0, "round": 1, "burst": 2}
    for key in sorted(set(base) | set(head), key=lambda k: (k[0], k[1], order.get(k[2], 9))):
        lat, k, phase = key
        b, h = base.get(key, []), head.get(key, [])
        print(f"\n### latency {lat:g}ms, k={k} ({k * 3} environments), {phase}  (samples: base {len(b)}, head {len(h)})\n")
        print("| metric | base | head | change |")
        print("|---|---:|---:|---:|")
        for field, label in FIELDS:
            bv = statistics.median([value(r, field) for r in b]) if b else None
            hv = statistics.median([value(r, field) for r in h]) if h else None
            if not bv and not hv:
                continue
            change = f"{(hv / bv - 1) * 100:+.0f}%" if bv and hv is not None else "-"
            print(f"| {label} | {fmt(bv)} | {fmt(hv)} | {change} |")


if __name__ == "__main__":
    main()
