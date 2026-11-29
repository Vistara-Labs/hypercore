#!/usr/bin/env python3
"""Loopback proxy for the live Hypercore swarm demo. Stdlib only.

Run it ON the Hypercore host so the API token never leaves that machine, then tunnel only this port:

    # on the Hypercore host (token file stays there)
    sudo python3 -I serve.py --api http://127.0.0.1:8002 --cold-api http://127.0.0.1:8004 \\
        --token-file /path/to/api-token --restore-pool suite --cold-pool wnet --count 22 --concurrency all \\
        --nft-counters --skip-pool-check --suite-plan plan.json
    # on your Mac
    ssh -N -L 8765:127.0.0.1:8765 YOUR_HOST
    open http://127.0.0.1:8765/

The page reaches only this server. The server forwards an allow-listed subset of /v1 with the bearer token
added server-side, accepts same-origin requests only (Host, Origin and an X-Swarm header), and deletes
every guest it saw created when it exits on Ctrl-C or SIGTERM.
"""
import argparse
import base64
import http.server
import json
import re
import shlex
import signal
import stat
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

HERE = Path(__file__).resolve().parent
UUID = r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}"
VM_PATH = re.compile(rf"/v1/vms/({UUID})(/exec)?")
MAX_BODY = 256 << 10
CREATED = set()
HOME = {}         # guest id -> API base URL that created it (restore API or cold API)
CREATED_LOCK = threading.Lock()
IN_FLIGHT = [0]   # creates forwarded upstream whose response has not come back yet
LOOPBACK = re.compile(r"(127\.0\.0\.1|localhost)(:\d{1,5})?")


def allowed(method, path):
    if path == "/v1/vms":
        return method in ("GET", "POST")
    m = VM_PATH.fullmatch(path)
    return bool(m) and method == ("POST" if m[2] else "DELETE")


def track(method, path, code, body, base):
    with CREATED_LOCK:
        if method == "POST" and path == "/v1/vms" and code == 201:
            try:
                vm = json.loads(body)["id"]
                CREATED.add(vm)
                HOME[vm] = base
            except (ValueError, KeyError, TypeError):
                pass
        m = VM_PATH.fullmatch(path)
        if method == "DELETE" and m and not m[2] and code in (204, 404):
            CREATED.discard(m[1])
            HOME.pop(m[1], None)


def create_batch(args, token, n, cold=0):
    """Send n restore-pool creates in parallel from the host and time each one there. A browser holds only
    about six connections per host, so this is the only way for the page to launch every agent at once."""
    bodies = [(args.api, json.dumps({"restore_pool": args.restore_pool}).encode())] * n
    bodies += [(args.cold_api, json.dumps({"restore_pool": args.cold_pool}).encode())] * cold

    def one(job):
        base, body = job
        with CREATED_LOCK:
            IN_FLIGHT[0] += 1
        try:
            t0 = time.monotonic()
            code, out, _ = upstream(args, token, "POST", "/v1/vms", body, base=base)
            ms = round((time.monotonic() - t0) * 1000, 1)
            track("POST", "/v1/vms", code, out, base)
            if code == 201:
                return {"id": json.loads(out)["id"], "ms": ms}
            try:
                j = json.loads(out)
                err = j.get("error") or j.get("message") or out
            except ValueError:
                err = out.decode(errors="replace")
            return {"status": code, "error": str(err)[:160], "ms": ms}
        except (urllib.error.URLError, OSError, ValueError, KeyError) as e:
            return {"status": 502, "error": str(e)[:160]}
        finally:
            with CREATED_LOCK:
                IN_FLIGHT[0] -= 1

    with ThreadPoolExecutor(max_workers=max(1, min(len(bodies), args.concurrency))) as ex:
        return list(ex.map(one, bodies))


# ---------- Baked test suite: one shard per guest ----------
RESULT = re.compile(r"^--- (PASS|FAIL|SKIP): (\S+) \(([\d.]+)s\)$")
RC_LINE = re.compile(r"^=rc (\S+) (\d+)$")
SUITE_BIN = "/opt/suite/bin"
PROGRESS, RUNS, RUN_REPS, SUITE_LOCK = {}, {}, {}, threading.Lock()   # vm id -> live counts; run token -> suite run -> shard -> results


def shard_script(plan, shard):
    """One exec for the whole shard; the test output streams back as it is printed. Only top-level result
    lines, markers and panics leave the guest: -test.v prints every subtest too (thousands of lines for
    crypto/cipher), and pushing those through the exec pipe tripled the shard's run time."""
    lines = ["mkdir -p /tmp/w && cd /tmp/w || exit 1"]
    for u in shard["units"]:
        sel = f" -test.run '^({'|'.join(u['run'])})$'" if u["run"] else ""
        skip = f" -test.skip '^({'|'.join(u['skip'])})$'" if u["skip"] else ""
        lines.append(f"echo '=bin {u['bin']}'; {SUITE_BIN}/{u['bin']} {plan['flags']}{sel}{skip} 2>&1; echo \"=rc {u['bin']} $?\"")
    keep = "awk '/^(--- |=bin |=rc |panic:|FAIL)/ { print; fflush() }'"
    return "(\n" + "\n".join(lines) + "\n) 2>&1 | " + keep


def stream_sh(args, token, vid, script, on_line):
    """POST /v1/vms/{id}/exec?stream=1 and call on_line for every complete stdout line as it arrives."""
    req = urllib.request.Request(args.api.rstrip("/") + f"/v1/vms/{vid}/exec?stream=1", method="POST",
                                 data=json.dumps({"argv": ["/bin/sh", "-c", script]}).encode(),
                                 headers={"Authorization": f"Bearer {token}", "Content-Type": "application/json"})
    pending, end = b"", None
    with urllib.request.urlopen(req, timeout=120) as r:
        for raw in r:
            msg = json.loads(raw)
            if "stdout" in msg:
                pending += base64.b64decode(msg["stdout"] or "")
                *done, pending = pending.split(b"\n")
                for line in done:
                    on_line(line.decode(errors="replace"))
            else:
                end = msg
    if pending:
        on_line(pending.decode(errors="replace"))
    if not end or "error" in end:
        raise RuntimeError((end or {}).get("error", "stream ended without an exit status"))
    return int(end.get("exit_code") or 0)


def guest_sh(args, token, vid, script, base=None):
    code, out, _ = upstream(args, token, "POST", f"/v1/vms/{vid}/exec", json.dumps({"argv": ["/bin/sh", "-c", script]}).encode(), base=base)
    if code != 200:
        raise RuntimeError(f"exec {code}: {out[:160]!r}")
    j = json.loads(out)
    return base64.b64decode(j.get("stdout") or "").decode(errors="replace"), int(j.get("exit_code") or 0)


def run_shard(args, token, plan, vid, k, run, rep=0):
    """Run shard k in guest vid as one streamed exec. Each top-level result is counted the moment the guest
    prints it, then the shard is compared test-for-test with the host reference."""
    shard, t0 = plan["shards"][k], time.monotonic()
    got, rcs, cur, problems = {}, {}, ["?"], []

    def on_line(line):
        if line.startswith("=bin "):
            cur[0] = line[5:].strip()
            return
        m = RC_LINE.match(line)
        if m:
            rcs.setdefault(m[1], []).append(int(m[2]))
            return
        r = RESULT.match(line)
        if r:   # top-level results only (subtests are indented)
            got.setdefault(f"{cur[0]}\t{r[2]}", []).append(r[1])
            with SUITE_LOCK:
                c = PROGRESS.setdefault(vid, {"pass": 0, "skip": 0, "fail": 0})
                c[r[1].lower()] = c.get(r[1].lower(), 0) + 1
    try:
        stream_sh(args, token, vid, shard_script(plan, shard), on_line)
    except Exception as e:
        problems.append(str(e)[:160])
    flat = {key: v[0] for key, v in got.items()}
    bins = [u["bin"] for u in shard["units"]]
    for b in dict.fromkeys(bins):   # every unit must report, and exit 0
        codes = rcs.get(b, [])
        if len(codes) != bins.count(b) or any(codes):
            problems.append(f"{b} exited {codes}" if codes else f"{b} never finished")
    problems += [f"{key} ran {len(v)}x" for key, v in got.items() if len(v) > 1]
    problems += [f"{key.split(chr(9))[1]}: host {shard['expect'].get(key, 'absent')}, guest {flat.get(key, 'missing')}"
                 for key in sorted(set(shard["expect"]) | set(flat)) if shard["expect"].get(key) != flat.get(key)]
    counts = {s2.lower(): sum(1 for v in flat.values() if v == s2) for s2 in ("PASS", "SKIP", "FAIL")}
    res = {"shard": k, "rep": rep, "ok": not problems, "problems": problems[:6], "tests": shard["tests"],
           "ms": round((time.monotonic() - t0) * 1000), **counts}
    with SUITE_LOCK:
        PROGRESS[vid] = {**counts, "final": True, "result": res}
        RUNS.setdefault(run, {}).setdefault(rep, {})[k] = got
    return res


def parity_one(plan, shards):
    """The union of one suite run's shards must equal the host reference: each test exactly once, same status."""
    ref = {k: v for s in plan["shards"] for k, v in s["expect"].items()}
    seen = {}
    for got in shards.values():
        for k, v in got.items():
            seen.setdefault(k, []).extend(v)
    problems = [f"{k}: ran {len(v)}x" for k, v in seen.items() if len(v) > 1]
    problems += [f"{k}: host {ref.get(k, 'absent')} guests {seen[k][0] if k in seen else 'missing'}"
                 for k in sorted(set(ref) | set(seen)) if ref.get(k) != (seen[k][0] if k in seen else None)]
    counts = {s.lower(): sum(1 for v in seen.values() if v and v[0] == s) for s in ("PASS", "SKIP", "FAIL")}
    return {"ok": not problems, "total": len(ref), "matched": len(ref) - len(problems), "problems": problems[:10], **counts}


def parity(plan, run):
    """Every suite run is checked against the host reference on its own; the totals add the runs up."""
    with SUITE_LOCK:
        reps = {r: dict(sh) for r, sh in RUNS.get(run, {}).items()}
        want = RUN_REPS.get(run, 0)
    done = sum(len(sh) for sh in reps.values())
    if not want or done < want * len(plan["shards"]):
        return {"done": False, "shards": done}
    per = [parity_one(plan, reps.get(r, {})) for r in range(want)]
    out = {"done": True, "ok": all(p["ok"] for p in per), "runs": want, "per_run": [{k: p[k] for k in ("ok", "matched", "total")} for p in per],
           "problems": [f"run {r + 1}: {x}" for r, p in enumerate(per) for x in p["problems"]][:10]}
    for k in ("total", "matched", "pass", "skip", "fail"):
        out[k] = sum(p[k] for p in per)
    return out


def base_for(args, method, path, data):
    """Restore creates go to --api; cold creates to --cold-api when set; later calls follow the guest home."""
    if method == "POST" and path == "/v1/vms":
        try:
            pool = (json.loads(data or b"{}") or {}).get("restore_pool")
        except ValueError:
            pool = None
        if args.cold_api and (not pool or pool == args.cold_pool):
            return args.cold_api
        return args.api
    m = VM_PATH.fullmatch(path)
    if m:
        with CREATED_LOCK:
            return HOME.get(m[1], args.api)
    return args.api


def upstream(args, token, method, path, data=None, timeout=120, base=None):
    req = urllib.request.Request((base or args.api).rstrip("/") + path, data=data, method=method,
                                 headers={"Authorization": f"Bearer {token}", "Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            return r.status, r.read(), r.headers.get("Content-Type", "application/json")
    except urllib.error.HTTPError as e:
        return e.code, e.read(), e.headers.get("Content-Type", "text/plain")


def firewall_counters(args):
    """Packet counters of the host's microVM policy (pkg/network/policy.go), read with nft -j."""
    cmd = [*shlex.split(args.nft_cmd), "-j", "list", "chain", "inet", "hypercore_microvm", "ingress"]
    out = subprocess.run(cmd, capture_output=True, text=True, timeout=5, check=True).stdout
    counters = {}
    for item in json.loads(out)["nftables"]:
        rule = item.get("rule")
        if rule and rule.get("comment") in ("guest-default-drop", "guest-ipv6", "guest-egress-allow"):
            counters[rule["comment"]] = next(e["counter"]["packets"] for e in rule["expr"] if "counter" in e)
    if "guest-default-drop" not in counters:
        raise RuntimeError("guest-default-drop rule not found in inet hypercore_microvm ingress")
    return counters


def suite_summary(plan, reps=1):
    if not plan:
        return None
    return {"reps": reps, "flags": plan["flags"], "total": plan["total"], "packages": plan["packages"], "reference": plan["reference"],
            "shards": [{"label": s["label"], "more": len(s["pkgs"]) - 1, "tests": s["tests"]} for s in plan["shards"]]}


def make_handler(args, token, plan=None):
    page = (HERE / "index.html").read_bytes()

    class Handler(http.server.BaseHTTPRequestHandler):

        def log_message(self, fmt, *a):
            if args.verbose:
                super().log_message(fmt, *a)

        def end_headers(self):
            self.send_header("Cache-Control", "no-store")
            super().end_headers()

        def _json(self, code, obj):
            body = json.dumps(obj).encode()
            self.send_response(code)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return True

        def _loopback_host(self):
            # Any loopback port is fine (the SSH tunnel's local port may differ); a rebinding name is not.
            return bool(LOOPBACK.fullmatch(self.headers.get("Host") or ""))

        def _same_origin(self):
            if not self._loopback_host():
                return False
            origin = self.headers.get("Origin")
            if origin is not None and urllib.parse.urlsplit(origin).netloc != self.headers.get("Host"):
                return False
            return self.headers.get("X-Swarm") == "1"   # forces a preflight that is never approved

        def _route(self):
            path = self.path.split("?", 1)[0]
            if not (path.startswith("/v1/") or path == "/v1" or path.startswith("/__swarm/")):
                return False
            if not self._same_origin():
                return self._json(403, {"error": "same-origin requests with X-Swarm only"})
            if path == "/__swarm/config" and self.command == "GET":
                return self._json(200, {"label": args.label, "count": args.count, "concurrency": args.concurrency,
                                        "restore_pool": args.restore_pool, "cold_pool": args.cold_pool, "firewall": args.nft_counters,
                                        "api_port": urllib.parse.urlsplit(args.api).port or 80,
                                        "suite": suite_summary(plan, args.suite_reps)})
            if path == "/__swarm/firewall" and self.command == "GET":
                if not args.nft_counters:
                    return self._json(404, {"error": "start serve.py with --nft-counters on the Hypercore host"})
                try:
                    return self._json(200, firewall_counters(args))
                except Exception as e:  # report, never guess
                    return self._json(502, {"error": f"nft: {e}"})
            if path == "/__swarm/create-batch" and self.command == "POST":
                try:
                    req = json.loads(self.rfile.read(min(int(self.headers.get("Content-Length") or 0), 1024)) or b"{}") or {}
                    n, cold = int(req.get("count", 0)), int(req.get("cold", 0))
                except (ValueError, TypeError, AttributeError):
                    return self._json(400, {"error": "bad batch request"})
                if not args.restore_pool or not 1 <= n or n + cold > args.count or cold < 0 or (cold and not args.cold_pool):
                    return self._json(400, {"error": "batch needs a restore pool, 1..count guests, and --cold-pool for cold ones"})
                return self._json(200, {"vms": create_batch(args, token, n, cold)})
            if path == "/__swarm/run-shards" and self.command == "POST" and plan:
                # Start every shard at once on the host; the page follows them through /__swarm/progress.
                try:
                    req = json.loads(self.rfile.read(min(int(self.headers.get("Content-Length") or 0), 65536)) or b"{}") or {}
                    run = str(req["run"])
                    jobs = [(str(j["id"]), int(j["shard"]), int(j.get("rep", 0))) for j in req["jobs"]]
                except (ValueError, TypeError, KeyError, AttributeError):
                    return self._json(400, {"error": "bad run request"})
                with CREATED_LOCK:
                    known = all(v in CREATED for v, _, _ in jobs)
                slots = [(r, k) for _, k, r in jobs]
                if (not re.fullmatch(r"[0-9a-z]{6,32}", run) or run in RUNS or not known or len(set(slots)) != len(slots)
                        or not all(0 <= k < len(plan["shards"]) and 0 <= r < args.suite_reps for r, k in slots)
                        or len({v for v, _, _ in jobs}) != len(jobs)):
                    return self._json(400, {"error": "each shard once per suite run, on a guest this proxy created, in a new run"})
                with SUITE_LOCK:
                    RUNS[run] = {}
                    RUN_REPS[run] = max(r for r, _ in slots) + 1
                    for v, _, _ in jobs:
                        PROGRESS[v] = {"pass": 0, "skip": 0, "fail": 0}
                for v, k, r in jobs:
                    threading.Thread(target=run_shard, args=(args, token, plan, v, k, run, r), daemon=True).start()
                return self._json(202, {"started": len(jobs)})
            if path == "/__swarm/progress" and self.command == "GET" and plan:
                with SUITE_LOCK:
                    return self._json(200, dict(PROGRESS))
            if path == "/__swarm/parity" and self.command == "GET" and plan:
                run = urllib.parse.parse_qs(urllib.parse.urlsplit(self.path).query).get("run", [""])[0]
                return self._json(200, parity(plan, run))
            if not allowed(self.command, path):
                return self._json(403, {"error": "route not proxied"})
            try:
                length = int(self.headers.get("Content-Length") or 0)
            except ValueError:
                return self._json(400, {"error": "bad Content-Length"})
            if length < 0:
                return self._json(400, {"error": "bad Content-Length"})
            if length > MAX_BODY:
                return self._json(413, {"error": "request body too large"})
            data = self.rfile.read(length) if length else None
            creating = self.command == "POST" and path == "/v1/vms"
            if creating:
                with CREATED_LOCK:
                    IN_FLIGHT[0] += 1
            try:
                if self.command == "GET" and path == "/v1/vms" and args.cold_api:
                    ids = []
                    for base in (args.api, args.cold_api):
                        c, b, _ = upstream(args, token, "GET", path, base=base)
                        if c != 200:
                            return self._json(502, {"error": f"inventory {base} → {c}"})
                        ids += json.loads(b).get("ids", [])
                    return self._json(200, {"ids": ids})
                base = base_for(args, self.command, path, data)
                t0 = time.monotonic()
                code, body, ctype = upstream(args, token, self.command, path, data, base=base)
                host_ms = (time.monotonic() - t0) * 1000   # Hypercore's own time, without the viewer's network
                track(self.command, path, code, body, base)
            except (urllib.error.URLError, OSError) as e:
                return self._json(502, {"error": str(e)})
            finally:
                if creating:
                    with CREATED_LOCK:
                        IN_FLIGHT[0] -= 1
            self.send_response(code)
            self.send_header("Content-Type", ctype)
            self.send_header("Content-Length", str(len(body)))
            self.send_header("X-Host-Ms", f"{host_ms:.1f}")
            self.end_headers()
            self.wfile.write(body)
            return True

        def do_GET(self):
            if self._route() is not False:
                return
            # Serve the page and nothing else from this directory (serve.py may run as root).
            if self.path.split("?", 1)[0] not in ("/", "/index.html") or not self._loopback_host():
                self.send_error(404)
                return
            self.send_response(200)
            self.send_header("Content-Type", "text/html; charset=utf-8")
            self.send_header("Content-Length", str(len(page)))
            self.end_headers()
            self.wfile.write(page)

        def do_POST(self):
            if self._route() is False:
                self.send_error(404)

        def do_DELETE(self):
            if self._route() is False:
                self.send_error(404)

    return Handler


def cleanup(args, token, wait_s=150):
    deadline = time.monotonic() + wait_s          # let creates already sent upstream land, so their IDs are known
    while time.monotonic() < deadline:
        with CREATED_LOCK:
            if IN_FLIGHT[0] == 0:
                break
        time.sleep(0.2)
    with CREATED_LOCK:
        pending, ids = IN_FLIGHT[0], sorted(CREATED)
    if pending:
        print(f"cleanup: {pending} create(s) still in flight after {wait_s}s; check `GET /v1/vms` manually", file=sys.stderr, flush=True)
    for vm in ids:
        try:
            code, _, _ = upstream(args, token, "DELETE", f"/v1/vms/{vm}", timeout=60, base=HOME.get(vm))
            print(f"cleanup: {vm} → {code}" + (" (already gone)" if code == 404 else ""), flush=True)
        except (urllib.error.URLError, OSError) as e:
            print(f"cleanup: {vm} FAILED ({e}); delete it manually", file=sys.stderr, flush=True)


def host_capacity(args):
    """Most agents this host can hold right now: the smaller of free memory and ready restore donors."""
    mem = {k: int(v.split()[0]) // 1024 for k, v in (l.split(":", 1) for l in Path("/proc/meminfo").read_text().splitlines())}
    by_mem = (mem["MemTotal"] - args.reserve_mib) // args.guest_mib
    bounds = {"memory": by_mem}
    if args.restore_pool:
        d = Path(args.pool_dir or f"/var/lib/hypercore/pools/{args.restore_pool}")
        donors = sum(1 for x in d.iterdir() if (x / "mem").is_file()) if d.is_dir() else 0
        bounds["donors"] = donors + (2 if args.cold_api else 0)
    n = max(2, min(500, *bounds.values()))
    print(f"capacity: {n} agents ({', '.join(f'{k} {v}' for k, v in bounds.items())}; MemTotal {mem['MemTotal']} MiB, "
          f"reserve {args.reserve_mib} MiB, {args.guest_mib} MiB per guest)", flush=True)
    return n


def read_token(path):
    p = Path(path).expanduser()
    st = p.stat()
    if not stat.S_ISREG(st.st_mode) or st.st_mode & 0o077:
        raise SystemExit("token file must be a private regular file (0600 or stricter)")
    token = p.read_text().strip()
    if len(token) < 32 or any(c.isspace() for c in token):   # same rules as pkg/api/transport.go
        raise SystemExit("token must contain 32 or more non-whitespace characters")
    return token


def preflight(args, token):
    for base in filter(None, (args.api, args.cold_api)):
        code, body, _ = upstream(args, token, "GET", "/v1/vms", timeout=10, base=base)
        if code != 200:
            raise SystemExit(f"preflight: GET {base}/v1/vms → {code}: {body[:200]!r}")
        print(f"preflight: API reachable at {base}, {len(json.loads(body).get('ids', []))} guest(s) already running", flush=True)
    if args.restore_pool and not args.skip_pool_check:
        t0 = time.monotonic()
        code, body, _ = upstream(args, token, "POST", "/v1/vms", json.dumps({"restore_pool": args.restore_pool}).encode(), timeout=120)
        if code != 201:
            raise SystemExit(f"preflight: restore pool {args.restore_pool!r} rejected: {code} {body[:200]!r}")
        vm = json.loads(body)["id"]
        dcode, _, _ = upstream(args, token, "DELETE", f"/v1/vms/{vm}", timeout=60)
        print(f"preflight: restore pool {args.restore_pool!r} ok (one guest in {time.monotonic() - t0:.2f}s, delete → {dcode})", flush=True)
    if args.nft_counters:
        print(f"preflight: host firewall counters {firewall_counters(args)}", flush=True)


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--port", type=int, default=8765)
    ap.add_argument("--api", required=True, help="Hypercore /v1 base URL, e.g. http://127.0.0.1:8002")
    ap.add_argument("--token-file", required=True, help="private file holding the API bearer token")
    ap.add_argument("--count", default="20", help="agents per launch (2–500), or 'max' to size from host memory and ready donors")
    ap.add_argument("--concurrency", default="5", help="creates in flight at once, or 'all' to send every create together")
    ap.add_argument("--guest-mib", type=int, default=512, help="memory per guest, for --count max")
    ap.add_argument("--reserve-mib", type=int, default=2048, help="host memory kept back, for --count max")
    ap.add_argument("--pool-dir", default="", help="restore pool directory, for --count max (default /var/lib/hypercore/pools/NAME)")
    ap.add_argument("--restore-pool", default="", help="snapshot restore pool for agent guests; empty = cold guests")
    ap.add_argument("--cold-api", default="", help="separate /v1 API for cold CNI guests (rogue and peer), e.g. http://127.0.0.1:8004")
    ap.add_argument("--cold-pool", default="", help="warm pool on --cold-api for the networked rogue and peer (hc-api --warm-pool on the cold API)")
    ap.add_argument("--skip-pool-check", action="store_true", help="don't spend one restore donor on the startup check")
    ap.add_argument("--nft-counters", action="store_true", help="expose the host policy's packet counters (run on the host)")
    ap.add_argument("--nft-cmd", default="nft", help='command used for nft, e.g. "sudo -n nft"')
    ap.add_argument("--label", default="", help="host label shown in the HUD")
    ap.add_argument("--suite-plan", default="", help="plan.json from plan_suite.py: each restore-pool guest runs one shard of the baked suite")
    ap.add_argument("--suite-reps", type=int, default=1, help="run the whole suite this many times, one shard per guest (agents = shards x reps)")
    ap.add_argument("--no-preflight", action="store_true")
    ap.add_argument("--verbose", action="store_true")
    args = ap.parse_args()
    args.count = host_capacity(args) if args.count == "max" else max(2, min(500, int(args.count)))
    args.concurrency = args.count if args.concurrency == "all" else max(1, min(500, int(args.concurrency)))
    token = read_token(args.token_file)
    plan = json.loads(Path(args.suite_plan).read_text()) if args.suite_plan else None
    u = urllib.parse.urlsplit(args.api)
    if u.scheme == "http" and u.hostname not in ("127.0.0.1", "localhost", "::1"):
        print(f"warning: bearer token goes over plain http to {u.hostname}; run serve.py on the host instead",
              file=sys.stderr, flush=True)
    if not args.no_preflight:
        preflight(args, token)
    srv = http.server.ThreadingHTTPServer(("127.0.0.1", args.port), make_handler(args, token, plan))
    print(f"live swarm: http://127.0.0.1:{args.port}/   ({args.count} agents, concurrency {args.concurrency}, "
          f"{'restore pool ' + args.restore_pool if args.restore_pool else 'cold guests'})", flush=True)

    def shutdown(_signum, _frame):
        raise KeyboardInterrupt
    signal.signal(signal.SIGINT, shutdown)
    signal.signal(signal.SIGTERM, shutdown)
    try:
        srv.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        srv.server_close()
        cleanup(args, token)


if __name__ == "__main__":
    main()
