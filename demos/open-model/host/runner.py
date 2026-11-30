#!/usr/bin/env python3
"""Open-model take: N coding agents, each in its own Hypercore microVM (leased from a warm pool through /v1), each
driven by a self-hosted open model, each building one animated three.js world and checking it in its own VM.

    sudo python3 -I runner.py --api http://127.0.0.1:8022 --token-file /etc/hypercore/api-token --pool worlds \
        --prompts prompts.json --agents 100 --endpoint "$HC_GPU_ENDPOINT" --model-key-file /etc/hypercore/model-key \
        --gpu-per-hour 0 --box-per-hour 0 --out takes/take2 [--autostart --exit-when-done]

The model key and API token are read from files and written into each guest through the files API, never argv.
Writes: specs.json, samples.jsonl (host + vLLM metrics), results.json, results.csv, summary.json and
worlds/<agent>/{index.html,shot.png,clip.webm,result.json}. Serves the live grid (/), /state and /worlds/... .
Standard library only. Every on-page number comes from this process's own measurements.
"""
import argparse, base64, csv, json, os, re, subprocess, threading, time, urllib.request
from http.server import ThreadingHTTPServer, BaseHTTPRequestHandler
from pathlib import Path

HERE = Path(__file__).resolve().parent
# Sonnet list prices (USD per M tokens) for the "hosted" overlay; re-checked on the run day, see PRICES-RAW.md.
SONNET = {"in": 2.0, "cache_read": 0.10, "out": 10.0}
VLLM_KEYS = ("vllm:kv_cache_usage_perc", "vllm:gpu_cache_usage_perc", "vllm:num_requests_running", "vllm:num_requests_waiting",
             "vllm:generation_tokens_total", "vllm:prompt_tokens_total", "vllm:prefix_cache_hits_total", "vllm:prefix_cache_queries_total")


class Run:
    def __init__(self, a):
        self.a = a
        self.token = Path(a.token_file).read_text().strip() if a.token_file else ""
        self.model_key = Path(a.model_key_file).read_text().strip() if a.model_key_file else ""
        self.specs = json.loads(Path(a.prompts).read_text())[: a.agents]
        self.lock = threading.Lock()
        self.phase, self.t_go, self.t_end = "ready", None, None
        self.tiles = [{"agent": s["agent"], "label": s["label"], "state": "waiting", "round": 0, "ms": None, "reason": None,
                       "clip": False} for s in self.specs]
        self.tokens = {"prompt": 0, "cached": 0, "completion": 0}
        self.results = [None] * len(self.specs)
        self.samples, self.vllm_last = [], {}
        self.out = Path(a.out); (self.out / "worlds").mkdir(parents=True, exist_ok=True)
        (self.out / "specs.json").write_text(json.dumps(self.specs, indent=1, ensure_ascii=False))
        self.sample_file = open(self.out / "samples.jsonl", "a")
        self.vmm_baseline = self.vmm_count()
        threading.Thread(target=self.sampler, daemon=True).start()

    # ---------- /v1 ----------
    def req(self, method, path, data=None, ctype="application/json", timeout=120):
        r = urllib.request.Request(self.a.api + path, method=method, data=data,
                                   headers={"Authorization": "Bearer " + self.token, "Content-Type": ctype})
        with urllib.request.urlopen(r, timeout=timeout) as resp:
            return resp.read()

    def put_file(self, vid, path, data):
        self.req("PUT", f"/v1/vms/{vid}/files?path={path}", data, "application/octet-stream")

    def get_file(self, vid, path):
        try:
            return self.req("GET", f"/v1/vms/{vid}/files?path={path}", timeout=60)
        except Exception:
            return None

    def exec_stream(self, vid, argv, on_line, timeout):
        r = urllib.request.Request(f"{self.a.api}/v1/vms/{vid}/exec?stream=1", method="POST", data=json.dumps({"argv": argv}).encode(),
                                   headers={"Authorization": "Bearer " + self.token, "Content-Type": "application/json"})
        buf, rc, err = "", None, None
        with urllib.request.urlopen(r, timeout=timeout) as resp:
            for raw in resp:
                m = json.loads(raw)
                if "stdout" in m:
                    buf += base64.b64decode(m["stdout"] or "").decode(errors="replace")
                    *lines, buf = buf.split("\n")
                    for ln in lines:
                        on_line(ln)
                elif "exit_code" in m:
                    rc = m["exit_code"]; e = base64.b64decode(m.get("stderr") or "").decode(errors="replace").strip()
                    err = e[-400:] or None
                elif "error" in m:
                    err = m["error"]
        if buf:
            on_line(buf)
        return rc, err

    # ---------- one agent ----------
    def agent(self, i):
        sp, tile = self.specs[i], self.tiles[i]
        rec = {"agent": sp["agent"], "label": sp["label"], "prompt": sp["prompt"], "ok": False, "timeline": [], "calls": []}
        t0 = time.time(); rec["t_start"] = round(t0 - self.t_go, 3); vid = None

        def mark(state, **kw):
            rec["timeline"].append({"t": round(time.time() - self.t_go, 3), "phase": state, **kw})
            with self.lock:
                tile["state"] = state; tile.update({k: v for k, v in kw.items() if k in ("round", "reason")})
        try:
            mark("leasing")
            vid = json.loads(self.req("POST", "/v1/vms", json.dumps({"restore_pool": self.a.pool}).encode(), timeout=150))["id"]
            rec["lease_ms"] = round((time.time() - t0) * 1000, 1)
            task = {"agent": sp["agent"], "prompt": sp["prompt"], "endpoint": self.a.endpoint, "key_file": "/work/.model-key",
                    "model": self.a.model, "max_rounds": self.a.max_rounds, "max_tokens": self.a.max_tokens,
                    "vision": self.a.vision, "call_timeout_s": self.a.call_timeout}
            if self.a.thinking is not None:
                task["thinking"] = self.a.thinking == "on"
            self.put_file(vid, "/work/.model-key", self.model_key.encode())
            self.put_file(vid, "/work/task.json", json.dumps(task).encode())
            final = {}

            def on_line(ln):
                if ln.startswith("=ev "):
                    e = json.loads(ln[4:])
                    if e["phase"] not in ("done", "failed"):
                        mark(e["phase"], round=e.get("round", tile["round"]), guest_ms=e["t"])
                elif ln.startswith("=call "):
                    c = json.loads(ln[6:]); c["t_end"] = round(time.time() - self.t_go, 3); rec["calls"].append(c)
                    with self.lock:
                        self.tokens["prompt"] += c.get("prompt_tokens") or 0; self.tokens["cached"] += c.get("cached_tokens") or 0
                        self.tokens["completion"] += c.get("completion_tokens") or 0
                elif ln.startswith("=result "):
                    final.update(json.loads(ln[8:]))
            rc, err = self.exec_stream(vid, [self.a.node, "/opt/agent/agent.mjs", "/work/task.json"], on_line, self.a.agent_timeout)
            rec.update(rc=rc, exec_err=err, guest=final)
            d = self.out / "worlds" / sp["agent"]; d.mkdir(exist_ok=True)
            for src, dst in (("/work/app/index.html", "index.html"), ("/work/out/shot.png", "shot.png"),
                             ("/work/out/clip.webm", "clip.webm"), ("/work/out/result.json", "result.json")):
                b = self.get_file(vid, src)
                if b:
                    (d / dst).write_bytes(b)
            if (d / "result.json").exists():
                rec["guest_result"] = json.loads((d / "result.json").read_text())
            # Pass = the in-guest check passed (the spec's criteria). The clip is for the video only; a missing clip
            # is counted separately (harness v1 in Take 2 required it, which turned 7 passes into failures).
            rec["ok"] = bool(final.get("ok")); rec["clip"] = (d / "clip.webm").exists()
            rec["reason"] = final.get("reason") or (None if rec["ok"] else (err or f"exit {rc}, no result"))
        except Exception as e:
            rec["reason"] = f"host: {str(e)[:300]}"
        finally:
            if vid:
                self.release(vid, rec)
            rec["t_end"] = round(time.time() - self.t_go, 3); rec["wall_ms"] = round((time.time() - t0) * 1000)
            mark("done" if rec["ok"] else "failed", reason=rec.get("reason"))
            with self.lock:
                tile["ms"] = rec["wall_ms"]; tile["clip"] = bool(rec["ok"] and rec.get("clip")); self.results[i] = rec
                if all(r is not None for r in self.results):
                    self.finish()

    release_sem = None

    def release(self, vid, rec):
        if self.release_sem is None:
            self.release_sem = threading.Semaphore(self.a.release_parallel)
        with self.release_sem:
            try:
                self.req("DELETE", f"/v1/vms/{vid}", timeout=90)
            except Exception as e:
                rec["delete_error"] = str(e)[:200]
            if self.a.release_gap:
                time.sleep(self.a.release_gap)

    def go(self):
        with self.lock:
            if self.phase != "ready":
                return False
            self.phase, self.t_go = "running", time.time()
        for i in range(len(self.specs)):
            threading.Thread(target=self.agent, args=(i,), daemon=True).start()
        return True

    def finish(self):  # lock held
        self.phase, self.t_end = "done", time.time()
        threading.Thread(target=self.write_summary, daemon=True).start()

    # ---------- sampling ----------
    @staticmethod
    def vmm_count():
        try:
            return int(subprocess.run(["pgrep", "-c", "-x", "firecracker"], capture_output=True, text=True).stdout.strip() or 0)
        except (OSError, ValueError):
            return None

    def scrape_vllm(self):
        if not self.a.metrics:
            return {}
        try:
            r = urllib.request.Request(self.a.metrics, headers={"Authorization": "Bearer " + self.model_key} if self.model_key else {})
            text = urllib.request.urlopen(r, timeout=3).read().decode()
        except Exception:
            return {}
        out = {}
        for line in text.splitlines():
            m = re.match(r"^(vllm:[a-z_]+)(?:\{[^}]*\})?\s+([0-9.eE+-]+)$", line)
            if m and m.group(1) in VLLM_KEYS:
                out[m.group(1)[5:]] = out.get(m.group(1)[5:], 0) + float(m.group(2))
        return out

    def sampler(self):
        linux = os.path.exists("/proc/stat")
        prev = self.cpu_times() if linux else None; k = 0
        while True:
            time.sleep(1)
            s = {"t": time.time(), "phase": self.phase}
            if linux:
                cur = self.cpu_times(); dt, di = cur[0] - prev[0], cur[1] - prev[1]; prev = cur
                s["cpu_pct"] = round(100 * (dt - di) / dt, 1) if dt else 0.0
                mi = {}
                for line in open("/proc/meminfo"):
                    key, v = line.split(":"); mi[key] = int(v.split()[0]) // 1024
                s["mem"] = {x: mi[x] for x in ("MemTotal", "MemAvailable", "AnonPages", "Cached", "Shmem")}
            if k % 2 == 0:
                v = self.scrape_vllm()
                if v:
                    s["vllm"] = v; self.vllm_last = v
            if k % 10 == 0:
                s["vmm_n"] = self.vmm_count()
            k += 1
            with self.lock:
                s["tokens"] = dict(self.tokens); self.samples.append(s); self.samples = self.samples[-20000:]
            self.sample_file.write(json.dumps(s) + "\n"); self.sample_file.flush()

    @staticmethod
    def cpu_times():
        v = [int(x) for x in open("/proc/stat").readline().split()[1:]]
        return sum(v[:8]), v[3] + v[4]

    # ---------- state, summary ----------
    def hosted_cost(self, elapsed_s, tokens):
        tok = ((tokens["prompt"] - tokens["cached"]) * SONNET["in"] + tokens["cached"] * SONNET["cache_read"] + tokens["completion"] * SONNET["out"]) / 1e6
        return tok + self.a.hosted_sandbox_per_agent_hour * len(self.specs) * elapsed_s / 3600, tok

    def state(self):
        with self.lock:
            el = ((self.t_end or time.time()) - self.t_go) if self.t_go else 0.0
            last = self.samples[-1] if self.samples else {}
            hosted, hosted_tok = self.hosted_cost(el, self.tokens)
            return {"phase": self.phase, "elapsed": round(el, 2), "agents": len(self.specs), "title": self.a.title,
                    "ours_per_hour": self.a.gpu_per_hour + self.a.box_per_hour,
                    "ours_cost": round((self.a.gpu_per_hour + self.a.box_per_hour) * el / 3600, 5),
                    "hosted_cost": round(hosted, 5), "hosted_token_cost": round(hosted_tok, 5),
                    "passed": sum(t["state"] == "done" for t in self.tiles), "failed": sum(t["state"] == "failed" for t in self.tiles),
                    "tokens": dict(self.tokens), "cpu_pct": last.get("cpu_pct"), "vllm": self.vllm_last, "tiles": self.tiles}

    def write_summary(self):
        time.sleep(3)
        with self.lock:
            run_s = [x for x in self.samples if self.t_go <= x["t"] <= self.t_end]; res = list(self.results)
        ok = [r for r in res if r["ok"]]; p = lambda v, q: v[min(len(v) - 1, int(q * len(v)))] if v else None
        walls = sorted(r["wall_ms"] for r in ok)
        calls = [c for r in res for c in r["calls"]]
        tok = {k: sum((c.get(k) or 0) for c in calls) for k in ("prompt_tokens", "cached_tokens", "completion_tokens")}
        dec = sorted(c["decode_tok_s"] for c in calls if c.get("decode_tok_s")); ttft = sorted(c["ttft_ms"] for c in calls if c.get("ttft_ms") is not None)
        gen = [x["vllm"].get("generation_tokens_total") for x in run_s if x.get("vllm", {}).get("generation_tokens_total") is not None]
        wall = self.t_end - self.t_go
        kv = [x["vllm"].get("kv_cache_usage_perc", x["vllm"].get("gpu_cache_usage_perc")) for x in run_s if x.get("vllm")]
        wait = [x["vllm"].get("num_requests_waiting") for x in run_s if x.get("vllm")]
        cpu = [x["cpu_pct"] for x in run_s if "cpu_pct" in x]; used = [x["mem"]["MemTotal"] - x["mem"]["MemAvailable"] for x in run_s if "mem" in x]
        time.sleep(5)
        leftover = self.vmm_count()
        hosted, hosted_tok = self.hosted_cost(wall, {"prompt": tok["prompt_tokens"], "cached": tok["cached_tokens"], "completion": tok["completion_tokens"]})
        ours = (self.a.gpu_per_hour + self.a.box_per_hour) * wall / 3600
        summary = {
            "title": self.a.title, "agents": len(res), "passed": len(ok), "failed": len(res) - len(ok), "passed_without_clip": sum(1 for r in ok if not r.get("clip")),
            "span": "first lease request -> last agent finished (checked, files copied, guest released)",
            "wall_seconds": round(wall, 2), "build_ms": {"p50": p(walls, .5), "max": walls[-1] if walls else None},
            "rounds_to_pass": {str(n): sum(1 for r in ok if r.get("guest", {}).get("rounds") == n) for n in (1, 2, 3)},
            "tokens": tok, "tokens_per_attempt": {k: round(v / len(res)) for k, v in tok.items()},
            "tokens_per_pass": {k: round(v / len(ok)) for k, v in tok.items()} if ok else None, "model_calls": len(calls),
            "decode_tok_s_per_stream": {"p50": p(dec, .5), "p05": p(dec, .05), "max": dec[-1] if dec else None},
            "ttft_ms": {"p50": p(ttft, .5), "p95": p(ttft, .95)},
            "aggregate_gen_tok_s": round((gen[-1] - gen[0]) / (run_s[-1]["t"] - run_s[0]["t"]), 1) if len(gen) > 1 else round(tok["completion_tokens"] / wall, 1),
            "aggregate_source": "vLLM generation_tokens_total delta over the take" if len(gen) > 1 else "sum of completion tokens / wall",
            "kv_cache_usage_max": max(kv) if kv else None, "requests_waiting_max": max(wait) if wait else None,
            "host_cpu_pct_avg": round(sum(cpu) / len(cpu), 1) if cpu else None, "host_mem_used_mib_peak": max(used) if used else None,
            "price": {"gpu_per_hour": self.a.gpu_per_hour, "box_per_hour": self.a.box_per_hour,
                      "hosted_sandbox_per_agent_hour": self.a.hosted_sandbox_per_agent_hour, "sonnet": SONNET},
            "ours_cost": round(ours, 4), "ours_per_pass": round(ours / len(ok), 5) if ok else None, "ours_per_attempt": round(ours / len(res), 5),
            "hosted_cost": round(hosted, 4), "hosted_token_cost": round(hosted_tok, 4),
            "vmm": {"baseline_before": self.vmm_baseline, "after": leftover},
            "failures": [{"agent": r["agent"], "reason": r.get("reason")} for r in res if not r["ok"]],
            "delete_errors": sum(1 for r in res if r.get("delete_error")),
        }
        (self.out / "results.json").write_text(json.dumps(res, indent=1, ensure_ascii=False))
        (self.out / "summary.json").write_text(json.dumps(summary, indent=1))
        with open(self.out / "results.csv", "w", newline="") as f:
            w = csv.writer(f); w.writerow(["agent", "label", "ok", "rounds", "wall_s", "prompt_tokens", "cached_tokens", "completion_tokens", "reason"])
            for r in res:
                cs = r["calls"]
                w.writerow([r["agent"], r["label"], r["ok"], r.get("guest", {}).get("rounds"), round(r["wall_ms"] / 1000, 1),
                            sum(c.get("prompt_tokens") or 0 for c in cs), sum(c.get("cached_tokens") or 0 for c in cs),
                            sum(c.get("completion_tokens") or 0 for c in cs), r.get("reason") or ""])
        print(json.dumps(summary), flush=True)
        if self.a.exit_when_done:
            time.sleep(self.a.linger); os._exit(0)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--api", default="http://127.0.0.1:8022"); ap.add_argument("--token-file", default="/etc/hypercore/api-token")
    ap.add_argument("--pool", default="worlds"); ap.add_argument("--prompts", required=True); ap.add_argument("--agents", type=int, default=100)
    ap.add_argument("--endpoint", default=os.environ.get("HC_GPU_ENDPOINT", ""), help="OpenAI base URL, e.g. http://<ip>:8000/v1")
    ap.add_argument("--metrics", default="", help="vLLM /metrics URL reachable from the host (optional)")
    ap.add_argument("--model-key-file", default=""); ap.add_argument("--model", default="qwen")
    ap.add_argument("--max-rounds", type=int, default=3); ap.add_argument("--max-tokens", type=int, default=6000)
    ap.add_argument("--thinking", choices=["on", "off"], default=None); ap.add_argument("--vision", action="store_true")
    ap.add_argument("--call-timeout", type=int, default=1200); ap.add_argument("--agent-timeout", type=int, default=3600)
    ap.add_argument("--node", default="/usr/local/bin/node")
    ap.add_argument("--gpu-per-hour", type=float, default=0.0); ap.add_argument("--box-per-hour", type=float, default=0.0)
    ap.add_argument("--hosted-sandbox-per-agent-hour", type=float, default=0.0)
    ap.add_argument("--release-parallel", type=int, default=100, help="#25 workaround: e.g. 10 with --release-gap 2")
    ap.add_argument("--release-gap", type=float, default=0.0)
    ap.add_argument("--title", default="100 agents · 1 GPU · open model"); ap.add_argument("--out", required=True)
    ap.add_argument("--http-port", type=int, default=8796); ap.add_argument("--autostart", action="store_true")
    ap.add_argument("--exit-when-done", action="store_true"); ap.add_argument("--linger", type=float, default=30)
    a = ap.parse_args()
    run = Run(a)
    page = next(p for p in (HERE / "page" / "grid.html", HERE.parent / "page" / "grid.html") if p.exists())

    class H(BaseHTTPRequestHandler):
        def log_message(self, *x):
            pass

        def send(self, code, body, ctype):
            self.send_response(code); self.send_header("Content-Type", ctype); self.send_header("Cache-Control", "no-store")
            self.send_header("Content-Length", str(len(body))); self.end_headers(); self.wfile.write(body)

        def do_GET(self):
            path = self.path.split("?")[0]
            if path == "/":
                return self.send(200, page.read_bytes(), "text/html; charset=utf-8")
            if path == "/state":
                return self.send(200, json.dumps(run.state()).encode(), "application/json")
            m = re.fullmatch(r"/worlds/([a-z]-\d{3})/(shot\.png|clip\.webm)", path)
            f = run.out / "worlds" / m.group(1) / m.group(2) if m else None
            if f and f.exists():
                return self.send(200, f.read_bytes(), "image/png" if f.suffix == ".png" else "video/webm")
            self.send(404, b"not found", "text/plain")

        def do_POST(self):
            if self.path == "/go":
                return self.send(200 if run.go() else 409, b"", "text/plain")
            self.send(404, b"", "text/plain")

    srv = ThreadingHTTPServer(("127.0.0.1", a.http_port), H)
    if a.autostart:
        threading.Timer(1.0, run.go).start()
    print(f"open-model runner on 127.0.0.1:{a.http_port}, {len(run.specs)} agents, pool {a.pool}", flush=True)
    srv.serve_forever()


if __name__ == "__main__":
    main()
