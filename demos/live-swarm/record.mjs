// One LIVE take recorded as video: Chrome DevTools screencast frames of a real auto-take through the serve.py
// tunnel, assembled by ffmpeg at a constant 30 fps using each frame's own timestamp (no frames invented).
//   node record.mjs [http://127.0.0.1:8790] [1920x1080] [out.mp4]
// Also saves still frames and the run's raw data to ./live-shots/<stamp>-*. Deletes every guest at the end.
import { spawn } from "node:child_process";
import { mkdtempSync, mkdirSync, writeFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, dirname } from "node:path";
import { fileURLToPath } from "node:url";

const HERE = dirname(fileURLToPath(import.meta.url));
const URL_BASE = process.argv[2] || "http://127.0.0.1:8790";
const [W, H] = (process.argv[3] || "1920x1080").split("x").map(Number);
const VIDEO = process.argv[4] || join(HERE, "recordings", "live-take-raw.mp4");
const CHROME = process.env.CHROME || "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome";
const OUT = join(HERE, "live-shots"); mkdirSync(OUT, { recursive: true });
const stamp = new Date().toISOString().replace(/[:.]/g, "-").slice(0, 19);
const sleep = ms => new Promise(r => setTimeout(r, ms));

for (let i = 0; ; i++) {     // wait for the tunnel
  try { const r = await fetch(URL_BASE + "/"); if (r.ok) break; } catch {}
  if (i > 60) throw new Error("tunnel not reachable at " + URL_BASE);
  await sleep(1000);
}
const profile = mkdtempSync(join(tmpdir(), "swarm-live-"));
const chrome = spawn(CHROME, ["--headless=new", "--remote-debugging-port=0", `--user-data-dir=${profile}`, "--no-first-run",
  "--no-default-browser-check", "--force-color-profile=srgb", "about:blank"], { stdio: ["ignore", "ignore", "pipe"] });
const wsUrl = await new Promise((res, rej) => { let b = ""; chrome.stderr.on("data", d => { b += d; const m = b.match(/DevTools listening on (ws:\/\/\S+)/); if (m) res(m[1]); }); setTimeout(() => rej(new Error("chrome")), 15000); });
const page = (await (await fetch(`http://127.0.0.1:${new URL(wsUrl).port}/json/list`)).json()).find(t => t.type === "page");
const ws = new WebSocket(page.webSocketDebuggerUrl);
await new Promise(r => ws.addEventListener("open", r, { once: true }));
let seq = 0; const pending = new Map(), errors = [], frames = [];
ws.addEventListener("message", e => {
  const m = JSON.parse(e.data);
  if (m.id && pending.has(m.id)) { pending.get(m.id)(m); pending.delete(m.id); return; }
  if (m.method === "Page.screencastFrame") {
    frames.push({ ts: m.params.metadata.timestamp, data: m.params.data });
    ws.send(JSON.stringify({ id: ++seq, method: "Page.screencastFrameAck", params: { sessionId: m.params.sessionId } }));
    return;
  }
  if (m.method === "Runtime.exceptionThrown") errors.push(m.params.exceptionDetails.exception?.description || m.params.exceptionDetails.text);
  if (m.method === "Runtime.consoleAPICalled" && ["error", "warning"].includes(m.params.type)) errors.push(m.params.args.map(a => a.value ?? a.description).join(" "));
  if (m.method === "Log.entryAdded" && ["error", "warning"].includes(m.params.entry.level)) errors.push(m.params.entry.text);
});
const send = (method, params = {}) => new Promise((res, rej) => { const id = ++seq; pending.set(id, m => m.error ? rej(new Error(m.error.message)) : res(m.result)); ws.send(JSON.stringify({ id, method, params })); });
const ev = async x => { const r = await send("Runtime.evaluate", { expression: x, returnByValue: true, awaitPromise: true }); if (r.exceptionDetails) throw new Error(r.exceptionDetails.text); return r.result.value; };
const shot = async n => { const { data } = await send("Page.captureScreenshot", { format: "png" }); const p = join(OUT, `${stamp}-${n}.png`); writeFileSync(p, Buffer.from(data, "base64")); return p; };
const phase = () => ev("window.__swarm && window.__swarm.phase()");
const waitPhase = async (want, ms = 240000) => { const t = Date.now(); while (Date.now() - t < ms) { if (want.includes(await phase())) return; await sleep(150); } throw new Error(`stuck at ${await phase()}`); };
const key = k => ev(`window.dispatchEvent(new KeyboardEvent('keydown',{key:${JSON.stringify(k)}}))`);
await send("Runtime.enable"); await send("Log.enable"); await send("Page.enable");
await send("Emulation.setDeviceMetricsOverride", { width: W, height: H, deviceScaleFactor: 1, mobile: false });
await send("Page.navigate", { url: URL_BASE + "/?record" });
await waitPhase(["ready"], 60000);
const shots = [];
await send("Page.startScreencast", { format: "jpeg", quality: 92, maxWidth: W, maxHeight: H, everyNthFrame: 1 });
while (!frames.length) await sleep(20);
await sleep(120);                    // the take opens on the launch screen, the frame before the click
const clickTs = Date.now() / 1000;
key(" ");
const beatsNow = () => ev("window.__swarm.beats()");
const grabbed = {};
for (const t = Date.now(); Date.now() - t < 120000;) {
  const b = await beatsNow();
  if (b.grid != null && !grabbed.grid) { grabbed.grid = 1; shots.push(await shot("1-grid-lands")); }
  if (b.probe_peer_vm != null && !grabbed.rogue) { grabbed.rogue = 1; shots.push(await shot("2-rogue-blocked")); }
  if (await phase() === "done") break;
  await sleep(40);
}
await sleep(1500);                   // hold the final frame: all-green wall, test count, INTACT peer
shots.push(await shot("3-final-state"));
await send("Page.stopScreencast");
const state = await ev(`({ agents: window.__swarm.agents(), hud: window.__swarm.hud(), beats: window.__swarm.beats(), parity: window.__swarm.parity(),
  iso: window.__swarm.iso(), rows: [...document.querySelectorAll('.row')].map(r => [r.querySelector('.rk').firstChild.textContent, r.querySelector('.rv').textContent]) })`);
key("x"); await waitPhase(["ready"], 120000);
const inv = await ev(`fetch('/v1/vms', { headers: { 'X-Swarm': '1' } }).then(r => r.json())`);
const sh = state.agents.filter(a => a.shard != null), sp = state.agents.filter(a => a.spawn != null).map(a => a.spawn).sort((x, y) => x - y);
const verdicts = Object.fromEntries(state.rows);
const checks = {
  "tests climbing within 1.5 s of the click": state.beats.first_pass != null && state.beats.first_pass <= 1.5,
  "every machine created": state.agents.every(a => a.spawn != null),
  "every shard passed": sh.every(a => a.result && a.result.ok),
  "parity: union of guest results = host reference": !!(state.parity && state.parity.ok),
  "metadata BLOCKED by host firewall": /^BLOCKED \+[1-9]/.test(verdicts["METADATA"] || ""),
  "host API BLOCKED by host firewall": /^BLOCKED \+[1-9]/.test(verdicts["HOST API"] || ""),
  "peer ISOLATED": verdicts["PEER VM"] === "ISOLATED",
  "rogue disk WIPED": verdicts["OWN DISK"] === "WIPED",
  "isolation INTACT": state.iso === "intact",
  "inventory empty after reset": (inv.ids || []).length === 0,
  "no console errors": errors.length === 0,
};
const run = { url: URL_BASE, viewport: `${W}x${H}`, stamp, beats_s: state.beats, hud: state.hud, verdicts, parity: state.parity,
  spawn_ms: { median: sp.length % 2 ? sp[sp.length >> 1] : (sp[sp.length / 2 - 1] + sp[sp.length / 2]) / 2, min: sp[0], max: sp.at(-1), n: sp.length },
  shards: sh.map(a => ({ label: a.label, tests: a.tests, spawn_ms: a.spawn, ...(a.result || {}) })),
  checks, take_ok: Object.values(checks).every(Boolean), inventory_after_reset: inv.ids, console_errors: errors, shots };
writeFileSync(join(OUT, `${stamp}-run.json`), JSON.stringify(run, null, 2));
ws.close(); chrome.kill(); await sleep(300); rmSync(profile, { recursive: true, force: true });
// Frames arrive only when the page changes; hold each frame until the next one's timestamp, then resample to 30 fps.
const first = Math.max(0, frames.findIndex(f => f.ts >= clickTs) - 1);
frames.splice(0, first);
const fdir = mkdtempSync(join(tmpdir(), "swarm-frames-"));
let list = "";
frames.forEach((f, i) => {
  const p = join(fdir, `f${String(i).padStart(6, "0")}.jpg`); writeFileSync(p, Buffer.from(f.data, "base64"));
  const next = frames[i + 1] ? frames[i + 1].ts : f.ts + 1 / 30;
  list += `file '${p}'\nduration ${Math.max(0.001, next - f.ts).toFixed(6)}\n`;
});
list += `file '${join(fdir, `f${String(frames.length - 1).padStart(6, "0")}.jpg`)}'\n`;
writeFileSync(join(fdir, "list.txt"), list);
mkdirSync(dirname(VIDEO), { recursive: true });
await new Promise((res, rej) => spawn("ffmpeg", ["-y", "-loglevel", "error", "-f", "concat", "-safe", "0", "-i", join(fdir, "list.txt"),
  "-f", "lavfi", "-i", "anullsrc=channel_layout=stereo:sample_rate=48000",
  "-vf", `fps=30,scale=${W}:${H}:flags=lanczos:in_range=pc:out_range=tv,format=yuv420p`, "-c:v", "libx264", "-profile:v", "high", "-preset", "slow", "-crf", "17",
  "-c:a", "aac", "-b:a", "96k", "-shortest", "-movflags", "+faststart", VIDEO],
  { stdio: "inherit" }).on("exit", c => c === 0 ? res() : rej(new Error("ffmpeg " + c))));
rmSync(fdir, { recursive: true, force: true });
run.video = { path: VIDEO, frames: frames.length, span_s: +(frames.at(-1).ts - frames[0].ts).toFixed(2) };
writeFileSync(join(OUT, `${stamp}-run.json`), JSON.stringify(run, null, 2));
console.log(JSON.stringify({ ...run, shards: undefined }, null, 2));
console.log(run.shards.map(a => `${a.label.padEnd(20)} ${String(a.pass).padStart(4)}+${a.skip} /${a.tests} spawn ${a.spawn_ms}ms run ${a.ms}ms ${a.ok ? "OK" : "FAIL " + (a.problems || []).join("; ")}`).join("\n"));
console.log(run.take_ok ? "TAKE OK" : "TAKE FAILED: " + Object.entries(checks).filter(([, v]) => !v).map(([k]) => k).join(", "));
process.exit(run.take_ok ? 0 : 1);
