#!/usr/bin/env node
// Network evidence from inside one guest: the model endpoint must answer, everything else must fail.
//   node probe.mjs <model_base_url> <key_file> <gateway_ip> <peer_guest_ip>
import { connect } from "node:net";
import { readFileSync } from "node:fs";
const [base, keyFile, gw, peer] = process.argv.slice(2);
const tcp = (host, port) => new Promise(ok => { const t = Date.now(), s = connect({ host, port });
  const done = r => { s.destroy(); ok({ target: `${host}:${port}`, result: r, ms: Date.now() - t }); };
  s.setTimeout(3000, () => done("timeout")); s.on("connect", () => done("CONNECTED")); s.on("error", e => done(e.code || String(e))); });
const out = [];
try { const r = await fetch(base.replace(/\/$/, "") + "/models", { headers: { Authorization: "Bearer " + readFileSync(keyFile, "utf8").trim() }, signal: AbortSignal.timeout(5000) });
  out.push({ target: base + "/models", expect: "200", result: `HTTP ${r.status}`, body: (await r.text()).slice(0, 120) }); }
catch (e) { out.push({ target: base + "/models", expect: "200", result: String(e.cause?.code || e) }); }
for (const [h, p, why] of [["169.254.169.254", 80, "cloud metadata"], [gw, 8022, "host /v1 API"], [gw, 22, "host ssh"], [peer, 22, "peer guest"],
  [peer, 8000, "peer guest"], ["1.1.1.1", 443, "internet"], ["8.8.8.8", 53, "internet DNS (tcp)"]])
  out.push({ ...(await tcp(h, p)), expect: "blocked", why });
for (const o of out) console.log(JSON.stringify(o));
