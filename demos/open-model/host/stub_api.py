#!/usr/bin/env python3
"""LOCAL TEST ONLY: the /v1 subset runner.py uses (lease, files, streamed exec, delete), backed by plain local
processes instead of microVMs. Guest paths /work, /opt/agent and /opt/three map to local dirs. Never used for numbers.
    python3 -I stub_api.py --guest ../guest --three ../guest/vendor/three --work /some/tmp --port 8791"""
import argparse, base64, json, os, shutil, subprocess, uuid
from http.server import ThreadingHTTPServer, BaseHTTPRequestHandler
from urllib.parse import urlparse, parse_qs

ap = argparse.ArgumentParser()
for k in ("guest", "three", "work"):
    ap.add_argument("--" + k, required=True)
ap.add_argument("--port", type=int, default=8791)
A = ap.parse_args()


def local(vid, p):
    for g, l in (("/work", os.path.join(A.work, vid)), ("/opt/agent", A.guest), ("/opt/three", A.three)):
        if p == g or p.startswith(g + "/"):
            return l + p[len(g):]
    return p


class H(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *a):
        pass

    def j(self, code, obj=None):
        b = json.dumps(obj).encode() if obj is not None else b""
        self.send_response(code); self.send_header("Content-Length", str(len(b))); self.end_headers(); self.wfile.write(b)

    def chunk(self, obj):
        d = (json.dumps(obj) + "\n").encode(); self.wfile.write(b"%x\r\n%s\r\n" % (len(d), d)); self.wfile.flush()

    def do_POST(self):
        u = urlparse(self.path); body = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))) or b"{}")
        if u.path == "/v1/vms":
            vid = str(uuid.uuid4()); os.makedirs(os.path.join(A.work, vid)); return self.j(201, {"id": vid})
        vid = u.path.split("/")[3]
        argv = ["node" if a.endswith("/node") else local(vid, a) for a in body["argv"]]
        env = dict(os.environ, WORK_DIR=local(vid, "/work"), THREE_DIR=A.three)
        p = subprocess.Popen(argv, stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env)
        self.send_response(200); self.send_header("Content-Type", "application/x-ndjson"); self.send_header("Transfer-Encoding", "chunked"); self.end_headers()
        for line in p.stdout:
            self.chunk({"stdout": base64.b64encode(line).decode()})
        err = p.stderr.read(); p.wait()
        self.chunk({"exit_code": p.returncode, "stderr": base64.b64encode(err).decode() if err else None})
        self.wfile.write(b"0\r\n\r\n")

    def do_PUT(self):
        u = urlparse(self.path); vid = u.path.split("/")[3]; dst = local(vid, parse_qs(u.query)["path"][0])
        os.makedirs(os.path.dirname(dst), exist_ok=True)
        open(dst, "wb").write(self.rfile.read(int(self.headers.get("Content-Length", 0)))); self.j(204)

    def do_GET(self):
        u = urlparse(self.path); vid = u.path.split("/")[3]; src = local(vid, parse_qs(u.query)["path"][0])
        if not os.path.isfile(src):
            return self.j(404, {"error": "not found"})
        b = open(src, "rb").read(); self.send_response(200); self.send_header("Content-Length", str(len(b))); self.end_headers(); self.wfile.write(b)

    def do_DELETE(self):
        shutil.rmtree(os.path.join(A.work, self.path.split("/")[3]), ignore_errors=True); self.j(204)


ThreadingHTTPServer(("127.0.0.1", A.port), H).serve_forever()
