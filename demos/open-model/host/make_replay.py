#!/usr/bin/env python3
"""Builds TAKE/replay.json (what the grid page needs to replay a finished take) from the take's own raw files.
    python3 -I make_replay.py TAKE_DIR"""
import json, sys
from pathlib import Path

d = Path(sys.argv[1])
res, summ = json.loads((d / "results.json").read_text()), json.loads((d / "summary.json").read_text())
t_go = None
series = []
for line in (d / "samples.jsonl").read_text().splitlines():
    s = json.loads(line)
    if s.get("phase") == "running" and t_go is None:
        t_go = s["t"] - 1
    if t_go is not None and s.get("vllm"):
        series.append({"t": round(s["t"] - t_go, 2), "v": s["vllm"]})
out = {"title": summ["title"], "wall_seconds": summ["wall_seconds"], "price": summ["price"], "vllm_series": series,
       "results": [{"agent": r["agent"], "label": r["label"], "ok": r["ok"], "timeline": r["timeline"],
                    "calls": [{k: c.get(k) for k in ("t_end", "prompt_tokens", "cached_tokens", "completion_tokens")} for c in r["calls"]]} for r in res]}
(d / "replay.json").write_text(json.dumps(out))
print(f"replay.json: {len(res)} agents, {summ['wall_seconds']} s, {len(series)} vLLM samples")
