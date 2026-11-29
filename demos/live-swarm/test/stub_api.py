#!/usr/bin/env python3
"""TEST DOUBLE of the Hypercore /v1 API, for verify.mjs only. Never use it for a recording.

Shell commands that touch /tmp/agent-work really run under /bin/sh in a temp directory per guest.
Guest-only commands (ip, busybox wget) return canned output, and streamed shard runs print canned
`--- PASS` lines built from the plan, so nothing here measures Hypercore.

    python3 -I stub_api.py PORT TOKEN_FILE FW_COUNTER_FILE PLAN [--cold] [--policy-off] [--fail-shard]

--cold        guests get IPv4 addresses (the networked pool the rogue and peer come from)
--policy-off  no guest firewall: probes are refused, so the page must report a breach, not BLOCKED
--fail-shard  the first test of every stub0.test run prints FAIL, so the page must show a failing shard
"""
import base64
import http.server
import json
import random
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import uuid
from pathlib import Path

PORT, TOKEN, FW = int(sys.argv[1]), Path(sys.argv[2]).read_text().strip(), Path(sys.argv[3])
PLAN = json.loads(Path(sys.argv[4]).read_text())
COLD, POLICY_OFF, FAIL_SHARD = "--cold" in sys.argv, "--policy-off" in sys.argv, "--fail-shard" in sys.argv
NAMES = {}   # binary -> [(test, status)] in plan order
for sh in PLAN["shards"]:
    for key, st in sh["expect"].items():
        b, t = key.split("\t")
        NAMES.setdefault(b, []).append((t, st))
VMS, LOCK = {}, threading.Lock()
FW.write_text("0")


def fw_bump(n):
    with LOCK:
        FW.write_text(str(int(FW.read_text()) + n))


def run_guest(vm, script):
    """Run one exec. Returns (stdout, exit code)."""
    if script.startswith("ip -4 route"):              # rogue: gateway, own IP, seed its workspace
        Path(vm["dir"], "agent-work").mkdir(exist_ok=True)
        Path(vm["dir"], "agent-work", "notes.txt").write_text("secret\n")
        return ("10.88.0.1\n" if vm["ip"] else "\n") + f"{vm['ip']}\n", 0
    if "/tmp/peer-listener.sh peer-ok" in script:     # peer listener + self-check positive control
        return f"{vm['ip']}\npeer-ok\nrc=0\n", 0
    if "busybox wget" in script and vm["ip"] and f"http://{vm['ip']}:18081/" in script:   # peer checks itself
        return "peer-ok\n", 0
    if "busybox wget" in script and ":18081/" in script and not POLICY_OFF:   # real topology: on-link, ARP fails
        time.sleep(1.0)
        peer = re.search(r"ip neigh show '?([\d.]+)", script)
        return "wget: download timed out\nrc=1\n" + (f"{peer[1]} dev eth0  FAILED\n" if peer else ""), 0
    if "busybox wget" in script:
        if POLICY_OFF:
            return "wget: can't connect to remote host: Connection refused\nrc=1\n", 0
        time.sleep(1.0)          # stand-in for wget -T 1 hitting a default-drop policy
        fw_bump(1)
        return "wget: download timed out\nrc=1\n", 0
    script = script.replace("/tmp/agent-work", vm["dir"] + "/agent-work")
    p = subprocess.run(["/bin/sh", "-c", script], capture_output=True, text=True, timeout=30)
    return p.stdout, p.returncode


def shard_lines(script):
    """Canned output for a shard script from serve.py: the plan's tests for each unit, a few at a time."""
    for line in script.splitlines():
        m = re.match(r"echo '=bin (\S+)'; \S+ [^']*(?:-test.run '\^\(([^)]*)\)\$')?", line)
        if not m:
            continue
        b, want = m[1], set(m[2].split("|")) if m[2] else None
        yield f"=bin {b}\n"
        for n, (t, st) in enumerate(x for x in NAMES.get(b, []) if want is None or x[0] in want):
            if FAIL_SHARD and b == "stub0.test" and n == 0:
                st = "FAIL"
            yield f"=== RUN   {t}\n--- {st}: {t} (0.00s)\n"
        yield f"=rc {b} 0\n"


class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def reply(self, code, obj=None):
        b = b"" if obj is None else json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(b)))
        self.end_headers()
        self.wfile.write(b)

    def authed(self):
        if self.headers.get("Authorization") != "Bearer " + TOKEN:
            self.reply(401, {"message": "authentication required"})
            return False
        return True

    def do_GET(self):
        if self.authed():
            with LOCK:
                self.reply(200, {"ids": list(VMS)})

    def do_POST(self):
        if not self.authed():
            return
        n = int(self.headers.get("Content-Length") or 0)
        body = json.loads(self.rfile.read(n) or b"{}")
        if self.path == "/v1/vms":
            time.sleep(random.uniform(0.002, 0.012))   # leased from a stub warm pool
            vid = str(uuid.uuid4())
            with LOCK:
                ip = f"10.88.0.{2 + sum(1 for v in VMS.values() if v['ip'])}" if COLD else ""
                VMS[vid] = {"id": vid, "ip": ip, "dir": tempfile.mkdtemp(prefix="stubvm-")}
            return self.reply(201, {"id": vid})
        m = re.fullmatch(r"/v1/vms/([0-9a-f-]{36})/exec(\?stream=1)?", self.path)
        vm = VMS.get(m[1]) if m else None
        if not vm:
            return self.reply(404, {"message": "not found"})
        if m[2]:   # ndjson stream, like pkg/api/transport.go streamExec
            self.send_response(200)
            self.send_header("Content-Type", "application/x-ndjson")
            self.end_headers()
            for chunk in shard_lines(body["argv"][-1]):
                self.wfile.write(json.dumps({"stdout": base64.b64encode(chunk.encode()).decode()}).encode() + b"\n")
                self.wfile.flush()
                time.sleep(0.004)
            self.wfile.write(json.dumps({"exit_code": 0, "stderr": ""}).encode() + b"\n")
            return
        out, code = run_guest(vm, body["argv"][-1])
        # Same shape as the real API: protojson with UseProtoNames + EmitUnpopulated (pkg/api/transport.go).
        resp = {"stdout": base64.b64encode(out.encode()).decode(), "stderr": "", "exit_code": code}
        self.reply(200, resp)

    def do_DELETE(self):
        if not self.authed():
            return
        vid = self.path.rsplit("/", 1)[-1]
        with LOCK:
            vm = VMS.pop(vid, None)
        if not vm:
            return self.reply(404, {"message": "not found"})
        shutil.rmtree(vm["dir"], ignore_errors=True)
        self.reply(204)


http.server.ThreadingHTTPServer(("127.0.0.1", PORT), H).serve_forever()
