#!/usr/bin/env node
// Checks one generated world inside the guest. Standard library only (CDP over --remote-debugging-pipe).
//   node check.mjs <app_dir> <out_dir>      -> prints one JSON line, writes shot.png (+ clip.webm on pass)
// Pass = page loads with 0 console errors, a WebGL context exists, the canvas is not blank
// (luma stddev > MIN_STDDEV) and two screenshots 1 s apart differ (mean abs diff > MIN_DIFF).
import { spawn } from "node:child_process";
import { createServer } from "node:http";
import { readFile, writeFile, mkdtemp, rm } from "node:fs/promises";
import { existsSync } from "node:fs";
import { inflateSync } from "node:zlib";
import { join, normalize, extname } from "node:path";
import { tmpdir } from "node:os";

const [APP = "/work/app", OUT = "/work/out"] = process.argv.slice(2);
const THREE_DIR = process.env.THREE_DIR || "/opt/three";
const SIZE = 320, MIN_STDDEV = 6, MIN_DIFF = 0.4, SETTLE_MS = 1500, CLIP_MS = 4000;
const CHROME = process.env.CHROME || ["/usr/bin/chromium-browser", "/usr/bin/chromium",
  "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"].find(existsSync);
// Software WebGL. Chromium >= ~133 takes swiftshader-webgl; older builds (Alpine 3.20 ships 131) take
// --use-gl=angle --use-angle=swiftshader. HC_GL_FLAGS (space separated) overrides for a given guest image.
const GL_FLAGS = (process.env.HC_GL_FLAGS || "--use-angle=swiftshader-webgl --enable-unsafe-swiftshader").split(" ").filter(Boolean);
const T0 = Date.now(), ms = () => Date.now() - T0;
const TYPES = { ".html": "text/html", ".js": "text/javascript", ".mjs": "text/javascript", ".png": "image/png", ".json": "application/json" };

// ---- loopback static server: / -> app dir, /three/ -> vendored three.js ----
const server = createServer(async (req, res) => {
  let p = decodeURIComponent(req.url.split("?")[0]);
  if (p === "/favicon.ico") { res.writeHead(204).end(); return; } // the browser asks for it; not the app's fault
  const [root, rel] = p.startsWith("/three/") ? [THREE_DIR, p.slice(7)] : [APP, p === "/" ? "index.html" : p.slice(1)];
  const file = normalize(join(root, rel));
  if (!file.startsWith(normalize(root))) { res.writeHead(403).end(); return; }
  try { const b = await readFile(file); res.writeHead(200, { "Content-Type": TYPES[extname(file)] || "application/octet-stream" }).end(b); }
  catch { res.writeHead(404).end("not found"); }
});
await new Promise(r => server.listen(0, "127.0.0.1", r));
const URL_ = `http://127.0.0.1:${server.address().port}/`;

// ---- minimal PNG decoder (8-bit RGB/RGBA, non-interlaced: what Chrome emits) ----
function decodePNG(buf) {
  let o = 8, w, h, ct, idat = [];
  while (o < buf.length) {
    const len = buf.readUInt32BE(o), type = buf.toString("ascii", o + 4, o + 8), d = buf.subarray(o + 8, o + 8 + len);
    if (type === "IHDR") { w = d.readUInt32BE(0); h = d.readUInt32BE(4); ct = d[9]; }
    else if (type === "IDAT") idat.push(d);
    else if (type === "IEND") break;
    o += 12 + len;
  }
  const bpp = ct === 6 ? 4 : 3, stride = w * bpp, raw = inflateSync(Buffer.concat(idat)), px = Buffer.alloc(h * stride);
  for (let y = 0; y < h; y++) {
    const f = raw[y * (stride + 1)], src = raw.subarray(y * (stride + 1) + 1, (y + 1) * (stride + 1)), row = y * stride;
    for (let x = 0; x < stride; x++) {
      const a = x >= bpp ? px[row + x - bpp] : 0, b = y ? px[row - stride + x] : 0, c = y && x >= bpp ? px[row - stride + x - bpp] : 0;
      let v = src[x];
      if (f === 1) v += a; else if (f === 2) v += b; else if (f === 3) v += (a + b) >> 1;
      else if (f === 4) { const p = a + b - c, pa = Math.abs(p - a), pb = Math.abs(p - b), pc = Math.abs(p - c); v += pa <= pb && pa <= pc ? a : pb <= pc ? b : c; }
      px[row + x] = v & 255;
    }
  }
  const luma = new Float32Array(w * h);
  for (let i = 0; i < w * h; i++) luma[i] = 0.299 * px[i * bpp] + 0.587 * px[i * bpp + 1] + 0.114 * px[i * bpp + 2];
  return luma;
}
const stddev = l => { let s = 0, q = 0; for (const v of l) { s += v; q += v * v; } const m = s / l.length; return Math.sqrt(Math.max(0, q / l.length - m * m)); };
const meanDiff = (a, b) => { let s = 0; for (let i = 0; i < a.length; i++) s += Math.abs(a[i] - b[i]); return s / a.length; };

// ---- Chrome over a CDP pipe ----
const profile = await mkdtemp(join(tmpdir(), "chk-"));
const chrome = spawn(CHROME, ["--headless=new", "--remote-debugging-pipe", `--user-data-dir=${profile}`, "--no-first-run",
  "--no-sandbox", "--disable-dev-shm-usage", ...GL_FLAGS, "--ignore-gpu-blocklist",
  "--disable-extensions", "--disable-background-networking", "--mute-audio", "--hide-scrollbars", `--window-size=${SIZE},${SIZE}`, "about:blank"],
  { stdio: ["ignore", "ignore", "pipe", "pipe", "pipe"] });
let chromeErr = ""; chrome.stderr.on("data", d => { chromeErr = (chromeErr + d).slice(-2000); });
let id = 0, inbuf = Buffer.alloc(0); const pending = new Map(), listeners = [];
chrome.stdio[4].on("data", d => {
  inbuf = Buffer.concat([inbuf, d]); let z;
  while ((z = inbuf.indexOf(0)) >= 0) {
    const m = JSON.parse(inbuf.subarray(0, z).toString()); inbuf = inbuf.subarray(z + 1);
    if (m.id && pending.has(m.id)) { const [ok, ko] = pending.get(m.id); pending.delete(m.id); m.error ? ko(new Error(m.error.message)) : ok(m.result); }
    else listeners.forEach(f => f(m));
  }
});
const send = (method, params = {}, sessionId) => new Promise((ok, ko) => {
  const m = { id: ++id, method, params }; if (sessionId) m.sessionId = sessionId;
  pending.set(m.id, [ok, ko]); chrome.stdio[3].write(JSON.stringify(m) + "\0");
});
const sleep = t => new Promise(r => setTimeout(r, t));

const errors = [];
const result = { ok: false, url: URL_, checks: {}, errors, timings: {} };
// Deadline for the whole check. Under load (100 Chromiums on a 16 vCPU host) page load alone reached ~60 s,
// so 60 s timed out code that was fine; HC_CHECK_TIMEOUT_S overrides.
const CHECK_S = +(process.env.HC_CHECK_TIMEOUT_S || 150);
const deadline = setTimeout(() => finish(`check timed out after ${CHECK_S} s`), CHECK_S * 1000);
async function finish(fatal) {
  if (fatal) { result.ok = false; result.fatal = fatal; }
  result.timings.total_ms = ms();
  try { chrome.kill("SIGKILL"); } catch {}
  server.close(); await rm(profile, { recursive: true, force: true }).catch(() => {});
  process.stdout.write(JSON.stringify(result) + "\n"); process.exit(0);
}

try {
  if (!CHROME) throw new Error("no chromium binary found");
  if (!existsSync(join(APP, "index.html"))) throw new Error("index.html missing");
  const { targetId } = await send("Target.createTarget", { url: "about:blank" });
  const { sessionId: s } = await send("Target.attachToTarget", { targetId, flatten: true });
  const crop = t => String(t).slice(0, 300);
  listeners.push(m => {
    if (m.sessionId !== s) return;
    if (m.method === "Runtime.exceptionThrown") { const e = m.params.exceptionDetails; errors.push(crop(`uncaught: ${e.exception?.description || e.text} (line ${e.lineNumber})`)); }
    else if (m.method === "Runtime.consoleAPICalled" && m.params.type === "error") errors.push(crop("console.error: " + m.params.args.map(a => a.value ?? a.description ?? "").join(" ")));
    else if (m.method === "Log.entryAdded" && m.params.entry.level === "error") errors.push(crop(`${m.params.entry.source}: ${m.params.entry.text} ${m.params.entry.url || ""}`));
  });
  await Promise.all(["Runtime.enable", "Log.enable", "Page.enable"].map(x => send(x, {}, s)));
  await send("Emulation.setDeviceMetricsOverride", { width: SIZE, height: SIZE, deviceScaleFactor: 1, mobile: false }, s);
  // Record every context a page asks for, so "a WebGL context exists" is observed, not guessed.
  await send("Page.addScriptToEvaluateOnNewDocument", { source: `(() => { const g = HTMLCanvasElement.prototype.getContext; window.__ctx = [];
    HTMLCanvasElement.prototype.getContext = function (t, ...a) { const c = g.call(this, t, ...a); window.__ctx.push(t + (c ? "" : ":null")); return c; }; })();` }, s);
  const loaded = new Promise(r => listeners.push(m => m.sessionId === s && m.method === "Page.loadEventFired" && r()));
  await send("Page.navigate", { url: URL_ }, s);
  await Promise.race([loaded, sleep(15000)]);
  result.timings.load_ms = ms();
  await sleep(SETTLE_MS);
  const ev = async expr => (await send("Runtime.evaluate", { expression: expr, returnByValue: true, awaitPromise: true }, s)).result.value;
  const info = await ev(`(() => { const cs = [...document.querySelectorAll("canvas")].sort((a, b) => b.width * b.height - a.width * a.height);
    return { ctx: window.__ctx || [], canvases: cs.length, w: cs[0]?.width || 0, h: cs[0]?.height || 0 }; })()`);
  const shot = async () => Buffer.from((await send("Page.captureScreenshot", { format: "png" }, s)).data, "base64");
  const a = await shot(); await sleep(1000); const b = await shot();
  await writeFile(join(OUT, "shot.png"), b);
  const la = decodePNG(a), lb = decodePNG(b);
  const c = result.checks;
  c.console_errors = errors.length;
  c.webgl = info.ctx.some(t => /^(webgl2?|experimental-webgl)$/.test(t));
  c.contexts = info.ctx; c.canvas = [info.w, info.h, info.canvases];
  c.stddev = +stddev(lb).toFixed(2); c.frame_diff = +meanDiff(la, lb).toFixed(3);
  c.not_blank = c.stddev > MIN_STDDEV; c.animated = c.frame_diff > MIN_DIFF;
  result.ok = c.console_errors === 0 && c.webgl && c.not_blank && c.animated;
  result.reasons = [c.console_errors ? `${c.console_errors} console error(s)` : null, c.webgl ? null : `no WebGL context (contexts seen: ${JSON.stringify(info.ctx)})`,
    c.not_blank ? null : `canvas looks blank (luma stddev ${c.stddev} <= ${MIN_STDDEV})`, c.animated ? null : `not animated (frame diff ${c.frame_diff} <= ${MIN_DIFF} over 1 s)`].filter(Boolean);
  result.timings.checks_ms = ms();
  if (result.ok) { // 4 s clip of the live canvas, recorded in the page itself (MediaRecorder, VP8/VP9 WebM)
    const recordClip = () => ev(`(async () => { const cv = [...document.querySelectorAll("canvas")].sort((a, b) => b.width * b.height - a.width * a.height)[0];
      const st = cv.captureStream(25), mt = ["video/webm;codecs=vp9", "video/webm;codecs=vp8", "video/webm"].find(t => MediaRecorder.isTypeSupported(t));
      const rec = new MediaRecorder(st, { mimeType: mt, videoBitsPerSecond: 600000 }), parts = [];
      rec.ondataavailable = e => e.data.size && parts.push(e.data);
      const done = new Promise(r => rec.onstop = r); rec.start(500); await new Promise(r => setTimeout(r, ${CLIP_MS})); rec.stop(); await done;
      const u8 = new Uint8Array(await new Blob(parts, { type: mt }).arrayBuffer()); let s = ""; for (let i = 0; i < u8.length; i += 32768) s += String.fromCharCode(...u8.subarray(i, i + 32768));
      return { mime: mt, b64: btoa(s) }; })()`).catch(e => ({ error: String(e) }));
    // A CPU-starved page can hand MediaRecorder no frames; try once more before giving up on the clip.
    let clip = await recordClip(); if (!clip?.b64) clip = await recordClip();
    if (clip?.b64) { await writeFile(join(OUT, "clip.webm"), Buffer.from(clip.b64, "base64")); result.clip = { mime: clip.mime, bytes: Math.round(clip.b64.length * 3 / 4) }; }
    else result.clip = { error: clip?.error || "no clip" };
    result.timings.clip_ms = ms();
  }
  clearTimeout(deadline); await finish();
} catch (e) { clearTimeout(deadline); await finish(String(e.message || e) + (chromeErr ? ` | chrome: ${chromeErr.slice(-300)}` : "")); }
