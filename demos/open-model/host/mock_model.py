#!/usr/bin/env python3
"""LOCAL TEST ONLY. A fake OpenAI-compatible /v1/chat/completions (SSE streaming) that returns canned three.js
worlds, so the agent, checker, runner and video pipeline can be exercised without a GPU. Never used for any
reported number. Deterministic failure injection per agent: ~30% fail round 1 (error or blank) then get fixed,
~5% never pass.
    python3 -I mock_model.py --port 8790 --tok-s 400"""
import argparse, hashlib, json, re, time
from http.server import ThreadingHTTPServer, BaseHTTPRequestHandler

WORLD = """<!doctype html><html><head><meta charset="utf-8"><style>html,body{margin:0;height:100%;overflow:hidden}</style>
<script type="importmap">{"imports":{"three":"/three/three.module.js"}}</script></head><body>
<script type="module">
import * as THREE from "three";
const r = new THREE.WebGLRenderer({antialias:true}); r.setSize(innerWidth, innerHeight); document.body.appendChild(r.domElement);
const scene = new THREE.Scene(); scene.background = new THREE.Color("C3");
const cam = new THREE.PerspectiveCamera(50, innerWidth/innerHeight, 0.1, 100);
scene.add(new THREE.HemisphereLight(0xffffff, 0x333344, 1.1)); const sun = new THREE.DirectionalLight(0xffffff, 1.6); sun.position.set(3,6,2); scene.add(sun);
const ground = new THREE.Mesh(new THREE.CylinderGeometry(2.2, 1.0, 1.2, 8), new THREE.MeshStandardMaterial({color:"C1", flatShading:true})); scene.add(ground);
for (let i = 0; i < NPROPS; i++) { const p = new THREE.Mesh(new THREE.ConeGeometry(0.25, 0.9, 5), new THREE.MeshStandardMaterial({color:"C2", flatShading:true}));
  const a = i / NPROPS * Math.PI * 2; p.position.set(Math.cos(a)*1.5, 1.0, Math.sin(a)*1.5); scene.add(p); }
const critter = new THREE.Mesh(new THREE.IcosahedronGeometry(0.28, 0), new THREE.MeshStandardMaterial({color:"C2", flatShading:true})); scene.add(critter);
addEventListener("resize", () => { cam.aspect = innerWidth/innerHeight; cam.updateProjectionMatrix(); r.setSize(innerWidth, innerHeight); });
r.setAnimationLoop(t => { t /= 1000; cam.position.set(Math.cos(t*.4)*6, 3.2, Math.sin(t*.4)*6); cam.lookAt(0, 0.6, 0);
  critter.position.set(Math.cos(t*1.3)*1.0, 1.0 + Math.abs(Math.sin(t*3))*0.3, Math.sin(t*1.3)*1.0); BUG r.render(scene, cam); });
</script></body></html>"""


def world(spec, bug):
    cols = re.findall(r"#[0-9a-fA-F]{6}", spec) + ["#88aa66", "#ffaa33", "#223344"]
    h = WORLD.replace("C1", cols[0]).replace("C2", cols[1]).replace("C3", cols[2]).replace("NPROPS", str(3 + len(spec) % 4))
    return h.replace("BUG", {"error": "critter.scale.x = missingVar;", "blank": "return;", None: ""}[bug])


class H(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        msgs = body["messages"]
        spec = next(m["content"] for m in msgs if m["role"] == "user")
        h = int(hashlib.sha256(spec.encode()).hexdigest(), 16) % 100
        rnd = 1 + sum(1 for m in msgs if m["role"] == "assistant")
        bug = ("error" if h % 2 else "blank") if (h < 30 and rnd == 1) or h >= 95 else None
        text = "Here is the world.\n```html\n" + world(spec, bug) + "\n```"
        prompt_tokens = sum(len(json.dumps(m["content"])) for m in msgs) // 4
        toks = [text[i:i + 4] for i in range(0, len(text), 4)]
        self.send_response(200); self.send_header("Content-Type", "text/event-stream"); self.end_headers()
        time.sleep(A.ttft)
        for i in range(0, len(toks), 8):
            d = {"choices": [{"index": 0, "delta": {"content": "".join(toks[i:i + 8])}, "finish_reason": None}]}
            self.wfile.write(f"data: {json.dumps(d)}\n\n".encode()); self.wfile.flush(); time.sleep(8 / A.tok_s)
        fin = {"choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}]}
        use = {"choices": [], "usage": {"prompt_tokens": prompt_tokens, "completion_tokens": len(toks), "total_tokens": prompt_tokens + len(toks),
                                        "prompt_tokens_details": {"cached_tokens": 300 if rnd > 1 else 0}}}
        for d in (fin, use):
            self.wfile.write(f"data: {json.dumps(d)}\n\n".encode())
        self.wfile.write(b"data: [DONE]\n\n"); self.wfile.flush()


ap = argparse.ArgumentParser(); ap.add_argument("--port", type=int, default=8790); ap.add_argument("--tok-s", type=float, default=400)
ap.add_argument("--ttft", type=float, default=0.3)
A = ap.parse_args()
ThreadingHTTPServer(("127.0.0.1", A.port), H).serve_forever()
