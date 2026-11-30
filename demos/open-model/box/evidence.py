#!/usr/bin/env python3
"""Network evidence (run with the pool full, so no refill resets the nft counters mid-probe) for one take: lease 2 guests, run guest/probe.mjs in one, release both.
   sudo python3 -I evidence.py <model_base_url> [api] [token_file] [pool] > network-evidence.txt
The model key is written into the guest through the files API (never argv); nft counters are captured before/after."""
import base64, json, subprocess, sys, time, urllib.request
base = sys.argv[1]; api = sys.argv[2] if len(sys.argv) > 2 else "http://127.0.0.1:8022"
tok = open(sys.argv[3] if len(sys.argv) > 3 else "/etc/hypercore/api-token").read().strip(); pool = sys.argv[4] if len(sys.argv) > 4 else "om"
def req(m, p, data=None, ct="application/json", timeout=150):
    r = urllib.request.Request(api + p, method=m, data=data, headers={"Authorization": "Bearer " + tok, "Content-Type": ct})
    with urllib.request.urlopen(r, timeout=timeout) as f: return f.read()
def sh(vid, cmd):
    r = json.loads(req("POST", f"/v1/vms/{vid}/exec", json.dumps({"argv": ["/bin/sh", "-c", cmd]}).encode()))
    for k in ("stdout", "stderr"): r[k] = base64.b64decode(r.get(k) or "").decode(errors="replace")   # protojson bytes
    return r
def nft():
    return subprocess.run(["nft", "list", "table", "inet", "hypercore_microvm"], capture_output=True, text=True).stdout
ids = [json.loads(req("POST", "/v1/vms", json.dumps({"restore_pool": pool}).encode()))["id"] for _ in range(2)]
try:
    info = [sh(v, "ip -4 -o addr show eth0 | awk '{print $4}'; ip route | awk '/default/{print $3}'") for v in ids]
    outs = [i.get("stdout", "").split() for i in info]
    a_ip, gw = outs[0][0].split("/")[0], outs[0][1]; b_ip = outs[1][0].split("/")[0]
    print(f"# guest A {a_ip} (gateway {gw}), guest B {b_ip}; model {base}")
    # HostRules flushes and re-adds the chains each time a guest is set up, which zeroes the counters,
    # so wait for the two refills our leases triggered before reading them.
    time.sleep(40); before = nft()
    req("PUT", f"/v1/vms/{ids[0]}/files?path=/work/.model-key", open("/etc/hypercore/model-key", "rb").read(), "application/octet-stream")
    r = sh(ids[0], f"node /opt/agent/probe.mjs {base} /work/.model-key {gw} {b_ip}")
    print(r.get("stdout", "")); print("# probe stderr:", r.get("stderr", "")[:500], "exit", r.get("exit_code", r.get("code")))
    print("# nft table inet hypercore_microvm BEFORE probe\n" + before)
    print("# nft table inet hypercore_microvm AFTER probe\n" + nft())
finally:
    for v in ids:
        try: req("DELETE", f"/v1/vms/{v}", timeout=90)
        except Exception as e: print("# release failed", v, e)
