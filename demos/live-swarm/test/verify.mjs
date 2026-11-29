// Harness check for the live swarm UI. Runs the page against test/stub_api.py, a TEST DOUBLE that prints
// STUB markers. This verifies layout, flow and cleanup, not Hypercore performance.
//   node test/verify.mjs            (Node >= 22, Google Chrome; no npm packages)
import { spawn } from "node:child_process";
import { mkdtempSync, mkdirSync, writeFileSync, rmSync, chmodSync, readFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, dirname } from "node:path";
import { fileURLToPath } from "node:url";

const HERE = dirname(fileURLToPath(import.meta.url)), ROOT = join(HERE, "..");
const CHROME = process.env.CHROME || "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome";
const SHOTS = join(HERE, "shots"); mkdirSync(SHOTS, { recursive: true });
const sleep = ms => new Promise(r => setTimeout(r, ms));
const work = mkdtempSync(join(tmpdir(), "swarm-verify-"));
const procs = [];
const start = (cmd, args) => { const p = spawn(cmd, args, { stdio: ["ignore", "pipe", "pipe"] }); procs.push(p); return p; };
const waitLine = (p, rx, ms = 15000) => new Promise((res, rej) => {
  let buf = ""; const on = d => { buf += d; const m = buf.match(rx); if (m) { p.stdout.off("data", on); p.stderr.off("data", on); res(m); } };
  p.stdout.on("data", on); p.stderr.on("data", on); setTimeout(() => rej(new Error(`timeout waiting for ${rx}: ${buf}`)), ms);
});

// --- Chrome over CDP ---
const chrome = start(CHROME, ["--headless=new", "--remote-debugging-port=0", `--user-data-dir=${join(work, "chrome")}`,
  "--no-first-run", "--no-default-browser-check", "--force-color-profile=srgb", "about:blank"]);
const [, wsUrl] = await waitLine(chrome, /DevTools listening on (ws:\/\/\S+)/);
const page = (await (await fetch(`http://127.0.0.1:${new URL(wsUrl).port}/json/list`)).json()).find(t => t.type === "page");
const ws = new WebSocket(page.webSocketDebuggerUrl);
await new Promise(r => ws.addEventListener("open", r, { once: true }));
let seq = 0; const pending = new Map(), errors = [];
ws.addEventListener("message", ev => {
  const m = JSON.parse(ev.data);
  if (m.id && pending.has(m.id)) { pending.get(m.id)(m); pending.delete(m.id); return; }
  if (m.method === "Runtime.exceptionThrown") errors.push(m.params.exceptionDetails.exception?.description || m.params.exceptionDetails.text);
  if (m.method === "Runtime.consoleAPICalled" && ["error", "warning", "assert"].includes(m.params.type)) errors.push(m.params.args.map(a => a.value ?? a.description).join(" "));
  if (m.method === "Log.entryAdded" && ["error", "warning"].includes(m.params.entry.level)) errors.push(`${m.params.entry.source}: ${m.params.entry.text}`);
});
const send = (method, params = {}) => new Promise((res, rej) => { const id = ++seq; pending.set(id, m => m.error ? rej(new Error(`${method}: ${m.error.message}`)) : res(m.result)); ws.send(JSON.stringify({ id, method, params })); });
const ev = async expr => { const r = await send("Runtime.evaluate", { expression: expr, returnByValue: true, awaitPromise: true }); if (r.exceptionDetails) throw new Error(r.exceptionDetails.exception?.description || r.exceptionDetails.text); return r.result.value; };
const shot = async name => { const { data } = await send("Page.captureScreenshot", { format: "png" }); const p = join(SHOTS, name); writeFileSync(p, Buffer.from(data, "base64")); return p; };
const waitPhase = async (want, ms = 90000) => { const t0 = Date.now(); while (Date.now() - t0 < ms) { const p = await ev("window.__swarm && window.__swarm.phase()"); if (want.includes(p)) return p; await sleep(100); } throw new Error(`phase timeout: wanted ${want}, at ${await ev("window.__swarm.phase()")}`); };
await send("Runtime.enable"); await send("Log.enable"); await send("Page.enable");

const AUDIT = `(() => {
  const vw = innerWidth, vh = innerHeight, d = document.documentElement, out = [];
  if (d.scrollHeight > vh || d.scrollWidth > vw) out.push("page overflow " + d.scrollWidth + "x" + d.scrollHeight);
  if (innerWidth - d.clientWidth > 0) out.push("visible scrollbar");
  for (const el of document.querySelectorAll(".app *")) {
    const cs = getComputedStyle(el); if (cs.display === "none" || cs.visibility === "hidden") continue;
    if (el.closest(".launch.gone") || el.closest(".spot:not(.open)") || el.matches(".px")) continue;
    const r = el.getBoundingClientRect(); if (!r.width || !r.height) continue;
    if (r.right > vw + .5 || r.bottom > vh + .5 || r.left < -.5 || r.top < -.5) out.push("offscreen " + el.tagName + "." + (el.getAttribute("class") || "") + " in " + (el.parentElement && el.parentElement.getAttribute("class")));
    const own = [...el.childNodes].some(n => n.nodeType === 3 && n.textContent.trim());
    if (own && el.scrollWidth > el.clientWidth + 1) out.push("clipped: " + el.textContent.trim().slice(0, 40));
  }
  return [...new Set(out)];
})()`;

const results = []; const saved = [];
const fmt = ms => ms >= 1000 ? `${(ms / 1000).toFixed(2)}s` : `${Math.round(ms)}ms`;
const key = k => ev(`window.dispatchEvent(new KeyboardEvent('keydown',{key:${JSON.stringify(k)}}))`);

// A synthetic plan in plan_suite.py's format: n shards of stub packages, 12 tests each, one SKIP per shard.
function stubPlan(n) {
  const shards = Array.from({ length: n }, (_, k) => {
    const bin = `stub${k}.test`, expect = {};
    for (let t = 0; t < 12; t++) expect[`${bin}\tTestStub${t}`] = t === 11 ? "SKIP" : "PASS";
    return { label: `stub/pkg${k}`, pkgs: [`stub/pkg${k}`], units: [{ bin, pkg: `stub/pkg${k}`, run: null, skip: [] }], tests: 12, est_s: 0.1, expect };
  });
  return { flags: "-test.short -test.count=1 -test.v", reference: { where: "STUB", wall_s: 0, pass: n * 11, skip: n, fail: 0 },
    total: n * 12, packages: n, shards };
}

async function stack(n, stubArgs = [], reps = 1) {
  const apiPort = 18300 + n * reps + stubArgs.length * 7, uiPort = 8800 + n * reps + stubArgs.length * 7, coldPort = apiPort + 1000;
  const tok = join(work, `tok${apiPort}`), fwFile = join(work, `fw${apiPort}`), plan = join(work, `plan${apiPort}.json`);
  writeFileSync(tok, crypto.randomUUID().replace(/-/g, "") + crypto.randomUUID().replace(/-/g, "")); chmodSync(tok, 0o600);
  writeFileSync(plan, JSON.stringify(stubPlan(n)));
  const stub = start("python3", ["-I", join(HERE, "stub_api.py"), String(apiPort), tok, fwFile, plan, ...stubArgs]);
  const cold = start("python3", ["-I", join(HERE, "stub_api.py"), String(coldPort), tok, fwFile, plan, "--cold", ...stubArgs]);
  await sleep(500);
  const srv = start("python3", ["-I", join(ROOT, "serve.py"), "--port", String(uiPort), "--api", `http://127.0.0.1:${apiPort}`,
    "--cold-api", `http://127.0.0.1:${coldPort}`, "--token-file", tok, "--count", String(n * reps + 2), "--suite-reps", String(reps), "--concurrency", "all",
    "--restore-pool", "stub-pool", "--cold-pool", "stub-net", "--skip-pool-check", "--suite-plan", plan, "--nft-counters",
    "--nft-cmd", `python3 -I ${join(HERE, "fake_nft.py")} ${fwFile}`]);
  await waitLine(srv, /live swarm: http/);
  const inv1 = async port => (await (await fetch(`http://127.0.0.1:${port}/v1/vms`, { headers: { Authorization: "Bearer " + readFileSync(tok, "utf8") } })).json()).ids;
  const inventory = async () => [...await inv1(apiPort), ...await inv1(coldPort)];
  const stop = async () => { srv.kill("SIGTERM"); await sleep(600); stub.kill(); cold.kill(); await sleep(300); };
  return { ui: `http://127.0.0.1:${uiPort}`, inventory, stop };
}
async function open(url, w, h) {
  errors.length = 0;
  await send("Emulation.setDeviceMetricsOverride", { width: w, height: h, deviceScaleFactor: 2, mobile: w < 600 });
  await send("Page.navigate", { url });
  await waitPhase(["ready"], 30000);
}
const view = () => ev(`({ agents: window.__swarm.agents(), hud: window.__swarm.hud(), iso: window.__swarm.iso(), parity: window.__swarm.parity(),
  rows: Object.fromEntries([...document.querySelectorAll('.row')].map(r => [r.querySelector('.rk').firstChild.textContent, r.querySelector('.rv').textContent])),
  passTiles: document.querySelectorAll('.tile.pass:not(.peer)').length, failTiles: document.querySelectorAll('.tile.fail').length,
  testsBad: document.getElementById('m-tests').classList.contains('bad'), rogueDead: document.getElementById('chip').classList.contains('on') && !window.__swarm.panelOpen(),
  peer: document.querySelector('.tile.peer .ct').textContent })`);

// Main runs: one click through to the final HUD. 20 and 48 shards run the suite once; 20 x 5 is the 100-agent wall.
for (const [n, reps] of [[20, 1], [48, 1], [20, 5]]) {
  const S = await stack(n, [], reps), N = n * reps;
  for (const [w, h] of N > 24 ? [[1280, 720], [1920, 1080]] : [[390, 844], [1280, 720], [1920, 1080]]) {   // the phone checks the box-sized take
    const tag = `n${n}${reps > 1 ? "x" + reps : ""}-${w}x${h}`;
    await open(`${S.ui}/?record`, w, h);
    const issues = (await ev(AUDIT)).map(x => "launch: " + x); saved.push(await shot(`${tag}-0-launch.png`));
    const opening = await ev(`({ goal: document.getElementById('goal').textContent, slots: [...document.querySelectorAll('.slot')].filter(e => getComputedStyle(e).opacity !== '0').length,
      hud: [...document.querySelectorAll('.metric,.pill')].filter(e => getComputedStyle(e).visibility !== 'hidden').length })`);
    await ev(`(() => { const seen = window.__seen = { stamp: 0, probed: 0, sub: "" }; window.__seen.sub = document.getElementById("s-tests").textContent;
      new MutationObserver(() => { if (document.querySelector(".spot .stamp")) seen.stamp = 1; if (document.querySelector(".tile.peer.probed")) seen.probed = 1; })
        .observe(document.body, { subtree: true, childList: true, attributes: true, attributeFilter: ["class"] }); })()`);
    const t0 = Date.now();
    key(" ");
    await sleep(150); const sub = await ev(`document.getElementById("s-tests").textContent`);
    await waitPhase(["done"], 60000); await sleep(900);   // let the land/done glows settle
    issues.push(...(await ev(AUDIT)).map(x => "done: " + x)); saved.push(await shot(`${tag}-1-final.png`));
    const st = await view();
    const sp = st.agents.filter(a => a.spawn != null).map(a => a.spawn).sort((x, y) => x - y);
    const med = sp.length % 2 ? sp[sp.length >> 1] : (sp[sp.length / 2 - 1] + sp[sp.length / 2]) / 2;
    key("x"); await waitPhase(["ready"], 60000); await sleep(300);
    const inv = await S.inventory();
    const checks = {
      "opening: goal line only, blank wall, HUD hidden": opening.goal === `${N} agents. ${(N * 11).toLocaleString("en-US")} real Go tests. Each in its own computer.` && opening.slots === 0 && opening.hud === 0,
      "every shard PASS": st.passTiles === N && st.failTiles === 0,
      "TESTS PASSED = all PASS results": st.hud.tests === (N * 11).toLocaleString("en-US"),
      "parity shown as matching host": !!(st.parity && st.parity.ok) && /match host/.test(st.hud.tests_sub),
      "metadata + host BLOCKED, peer ISOLATED, disk WIPED": /^BLOCKED \+1$/.test(st.rows["METADATA"]) && /^BLOCKED \+1$/.test(st.rows["HOST API"])
        && st.rows["PEER VM"] === "ISOLATED" && st.rows["OWN DISK"] === "WIPED",
      "rogue vaporized, panel collapsed to a chip, peer INTACT, isolation INTACT": st.rogueDead && st.peer === "INTACT" && st.iso === "intact",
      "parity checked per suite run": !!st.parity && (st.parity.runs || 1) === reps && st.parity.matched === N * 12,
      "header: N Go tests · P packages": sub === `${(N * 11).toLocaleString("en-US")} Go tests · ${n} packages`,
      "rogue stamped DESTROYED, peer flashed while probed": (await ev("window.__seen")).stamp === 1 && (await ev("window.__seen")).probed === 1,
      "wall widened back after the rogue left": await ev(`!document.getElementById("stage").classList.contains("rogue")`),
      "MACHINES = n + 1 after the rogue is gone": st.hud.machines === String(N + 1),
      "HUD spawn = median of measured spawns": st.hud.spawn === fmt(med),
      "inventory empty after reset": inv.length === 0,
      "no layout issues": issues.length === 0,
      "no console errors": errors.length === 0,
    };
    results.push({ tag, pass: Object.values(checks).every(Boolean), checks, issues, errors: [...errors], seconds: +((Date.now() - t0) / 1000).toFixed(1) });
  }
  await S.stop();
}

// Breach detection: with no guest firewall, refused probes must never read as BLOCKED.
{
  const S = await stack(20, ["--policy-off"]);
  await open(`${S.ui}/?record`, 1280, 720);
  key(" "); await waitPhase(["done"], 60000); await sleep(300);
  saved.push(await shot("policy-off.png"));
  const st = await view();
  key("x"); await waitPhase(["ready"], 60000);
  const checks = { "iso = breach": st.iso === "breach", "no probe BLOCKED": !Object.values(st.rows).some(v => v.startsWith("BLOCKED")), "no console errors": errors.length === 0 };
  results.push({ tag: "policy-off breach detection", pass: Object.values(checks).every(Boolean), checks, rows: st.rows });
  await S.stop();
}

// A failing test must show: the shard tile reads FAIL and the HUD reports a parity failure.
{
  const S = await stack(20, ["--fail-shard"]);
  await open(`${S.ui}/?record`, 1280, 720);
  key(" "); await waitPhase(["done"], 60000); await sleep(300);
  saved.push(await shot("fail-shard.png"));
  const st = await view();
  key("x"); await waitPhase(["ready"], 60000);
  const checks = { "one shard tile FAIL": st.failTiles === 1, "parity FAIL in HUD": st.testsBad && /PARITY FAIL/.test(st.hud.tests_sub) && st.parity && !st.parity.ok,
    "no console errors": errors.length === 0 };
  results.push({ tag: "failing shard is shown", pass: Object.values(checks).every(Boolean), checks, hud: st.hud });
  await S.stop();
}

// Reset during launch: every guest must be deleted, leaving nothing behind.
{
  const S = await stack(20);
  await open(S.ui + "/", 1280, 720);
  key(" "); await sleep(400);
  key("x"); await waitPhase(["ready"], 60000);
  await sleep(2500);
  const inv = await S.inventory();
  const checks = { "inventory empty after mid-launch reset": inv.length === 0, "no console errors": errors.length === 0 };
  results.push({ tag: "reset mid-launch", pass: Object.values(checks).every(Boolean), checks, leftover: inv.length });
  // Static serving: only the page itself.
  const codes = {};
  for (const path of ["/", "/index.html", "/serve.py", "/plan_suite.py", "/test/", "/test/stub_api.py", "/README.md"])
    codes[path] = (await fetch(S.ui + path)).status;
  const evil = await new Promise(res => import("node:http").then(({ request }) => {
    const r = request(S.ui + "/", { headers: { Host: "evil.example:8765" } }, x => res(x.statusCode)); r.end(); }));
  results.push({ tag: "static lockdown", pass: codes["/"] === 200 && codes["/index.html"] === 200 && evil === 404 &&
    ["/serve.py", "/plan_suite.py", "/test/", "/test/stub_api.py", "/README.md"].every(p => codes[p] === 404), checks: { ...codes, "Host: evil.example": evil } });
  await S.stop();
}
ws.close(); procs.forEach(p => { try { p.kill(); } catch {} }); await sleep(300);
rmSync(work, { recursive: true, force: true });
console.log(JSON.stringify(results, null, 2));
console.log("screenshots:\n  " + saved.join("\n  "));
console.log("\n" + results.map(r => `${r.pass ? "PASS" : "FAIL"}  ${r.tag}` + (r.seconds ? `  (${r.seconds}s click to final HUD, against STUB)` : "")).join("\n"));
process.exit(results.every(r => r.pass) ? 0 : 1);
