#!/usr/bin/env python3
"""Cost table for the open-model takes. Inputs: each take's summary.json (measured) and the list prices below
(each re-checked on the run day; sources in PRICES-RAW.md). Prints JSON.
    python3 -I compute.py --gpu-per-hour 5.8496 --box-per-hour 1.26 TAKE_DIR [TAKE_DIR ...] > cost-table.json"""
import argparse, json
from pathlib import Path

# USD per M tokens. Anthropic: https://platform.claude.com/docs/en/about-claude/pricing ; OpenRouter: https://openrouter.ai/qwen/qwen3.8-27b
SONNET = {"in": 2.0, "cache_read": 0.10, "out": 10.0}
OPUS = {"in": 4.0, "cache_read": 0.20, "out": 20.0}
QWEN_HOSTED = {"low": {"in": 0.035, "out": 1.05}, "high": {"in": 0.06, "out": 1.96}}
# Sandbox list prices for a 1 vCPU / 1 GiB guest (the size used here), per agent-hour, wall clock while running.
E2B = (1 * 0.000014 + 1 * 0.0000045) * 3600            # https://e2b.dev/pricing
DAYTONA = 1 * 0.0504 + 1 * 0.0162                      # https://www.daytona.io/pricing (disk under the free 5 GiB)
VERCEL_MEM = 2 * 0.0212                                # https://vercel.com/docs/vercel-sandbox/pricing (2 GB per vCPU) + active CPU below
VERCEL_CPU = 0.128


def tok_cost(t, p):
    return ((t["prompt_tokens"] - t["cached_tokens"]) * p["in"] + t["cached_tokens"] * p.get("cache_read", p["in"]) + t["completion_tokens"] * p["out"]) / 1e6


def main():
    ap = argparse.ArgumentParser(); ap.add_argument("--gpu-per-hour", type=float, required=True); ap.add_argument("--box-per-hour", type=float, required=True)
    ap.add_argument("--vercel-active-frac", type=float, default=0.10, help="active CPU share billed by Vercel; set from the box's measured CPU")
    ap.add_argument("takes", nargs="+"); a = ap.parse_args()
    fleet_h = a.gpu_per_hour + a.box_per_hour
    sandbox = {"e2b": E2B, "daytona": DAYTONA, "vercel": VERCEL_MEM + VERCEL_CPU * a.vercel_active_frac}
    cheapest_sb = min(sandbox.values())
    rows = []
    for d in a.takes:
        s = json.loads((Path(d) / "summary.json").read_text())
        wall_h, n, ok = s["wall_seconds"] / 3600, s["agents"], s["passed"]
        ours = fleet_h * wall_h
        t = s["tokens"]
        hosted_sb = cheapest_sb * n * wall_h      # same 100 sandboxes for the same wall time, cheapest provider
        rows.append({
            "take": Path(d).name, "passed": ok, "attempted": n, "wall_s": s["wall_seconds"], "build_ms": s["build_ms"],
            "aggregate_gen_tok_s": s["aggregate_gen_tok_s"], "decode_tok_s_per_stream": s["decode_tok_s_per_stream"], "ttft_ms": s["ttft_ms"],
            "tokens_total": t, "tokens_per_attempt": s["tokens_per_attempt"],
            "ours": {"take": round(ours, 4), "per_pass": round(ours / ok, 5) if ok else None, "per_attempt": round(ours / n, 5)},
            "hosted": {
                "sonnet_tokens": round(tok_cost(t, SONNET), 4), "opus_tokens": round(tok_cost(t, OPUS), 4),
                "qwen_tokens_low": round(tok_cost(t, QWEN_HOSTED["low"]), 4), "qwen_tokens_high": round(tok_cost(t, QWEN_HOSTED["high"]), 4),
                "sandboxes_cheapest": round(hosted_sb, 4),
                "sonnet_plus_sandboxes": round(tok_cost(t, SONNET) + hosted_sb, 4),
                "note": "same measured tokens priced at list; vLLM prefix-cache hits priced as cache reads (generous to hosted); Claude would tokenize differently",
            },
            "gpu_breakeven_usd_per_M_out": round(a.gpu_per_hour / (s["aggregate_gen_tok_s"] * 3600 / 1e6), 3) if s["aggregate_gen_tok_s"] else None,
            "vmm_after": s["vmm"], "failures": len(s["failures"]),
        })
    out = {"fleet_per_hour": round(fleet_h, 4), "gpu_per_hour": a.gpu_per_hour, "box_per_hour": a.box_per_hour,
           "per_agent_hour_always_on": round(fleet_h / 100, 5),
           "sandbox_per_agent_hour_1vcpu_1gib": {k: round(v, 5) for k, v in sandbox.items()},
           "takes": rows}
    print(json.dumps(out, indent=1))


main()
