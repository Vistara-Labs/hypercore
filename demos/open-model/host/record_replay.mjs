// Records a finished take as video by replaying its measured timeline on the grid page (headless Chrome screencast
// -> ffmpeg at 30 fps from each frame's own timestamp). The on-screen clock always shows real elapsed take time.
//   node record_replay.mjs TAKE_DIR OUT.mp4 [speed] [1920x1080]
// speed > 1 is a timelapse (labelled on screen). After the last agent finishes, all clips play for 4 s.
import { spawn } from "node:child_process";
import { createServer } from "node:http";
import { readFile, mkdtemp, writeFile, rm, mkdir } from "node:fs/promises";
import { join, dirname, resolve, normalize, extname } from "node:path";
import { tmpdir } from "node:os";
import { fileURLToPath } from "node:url";

const [TAKE, VIDEO, SPEED = "1", SIZE = "1920x1080"] = process.argv.slice(2);
const [W, H] = SIZE.split("x").map(Number), PAGE = resolve(dirname(fileURLToPath(import.meta.url)), "../page/grid.html");
const CHROME = process.env.CHROME || "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome";
const sleep = ms => new Promise(r => setTimeout(r, ms));
const TYPES = { ".json": "application/json", ".webm": "video/webm", ".png": "image/png", ".html": "text/html" };
const srv = createServer(async (q, s) => {
  const p = decodeURIComponent(q.url.split("?")[0]);
  const f = p === "/" ? PAGE : normalize(join(resolve(TAKE), p));
  if (f !== PAGE && !f.startsWith(resolve(TAKE))) return s.writeHead(403).end();
  let b; try { b = await readFile(f); } catch { return s.writeHead(404).end(); } s.writeHead(200, { "Content-Type": TYPES[extname(f)] || "application/octet-stream" }).end(b);
});
await new Promise(r => srv.listen(0, "127.0.0.1", r));
const base = `http://127.0.0.1:${srv.address().port}/`;
const profile = await mkdtemp(join(tmpdir(), "rep-"));
const chrome = spawn(CHROME, ["--headless=new", "--remote-debugging-port=0", `--user-data-dir=${profile}`, "--no-first-run", "--autoplay-policy=no-user-gesture-required",
  "--force-color-profile=srgb", "about:blank"], { stdio: ["ignore", "ignore", "pipe"] });
const wsUrl = await new Promise((ok, ko) => { let b = ""; chrome.stderr.on("data", d => { b += d; const m = b.match(/DevTools listening on (ws:\/\/\S+)/); if (m) ok(m[1]); }); setTimeout(() => ko(new Error("chrome")), 15000); });
const tgt = (await (await fetch(`http://127.0.0.1:${new URL(wsUrl).port}/json/list`)).json()).find(t => t.type === "page");
const ws = new WebSocket(tgt.webSocketDebuggerUrl); await new Promise(r => ws.addEventListener("open", r, { once: true }));
let seq = 0; const pend = new Map(), frames = [], errors = [];
ws.addEventListener("message", e => { const m = JSON.parse(e.data);
  if (m.id && pend.has(m.id)) { pend.get(m.id)(m); pend.delete(m.id); return; }
  if (m.method === "Page.screencastFrame") { frames.push({ ts: m.params.metadata.timestamp, data: m.params.data }); ws.send(JSON.stringify({ id: ++seq, method: "Page.screencastFrameAck", params: { sessionId: m.params.sessionId } })); }
  if (m.method === "Runtime.exceptionThrown") errors.push(m.params.exceptionDetails.exception?.description || m.params.exceptionDetails.text); });
const send = (method, params = {}) => new Promise((ok, ko) => { const id = ++seq; pend.set(id, m => m.error ? ko(new Error(m.error.message)) : ok(m.result)); ws.send(JSON.stringify({ id, method, params })); });
const ev = async x => (await send("Runtime.evaluate", { expression: x, returnByValue: true, awaitPromise: true })).result.value;
await send("Runtime.enable"); await send("Page.enable");
await send("Emulation.setDeviceMetricsOverride", { width: W, height: H, deviceScaleFactor: 1, mobile: false });
await send("Page.startScreencast", { format: "jpeg", quality: 90, maxWidth: W, maxHeight: H });
await send("Page.navigate", { url: `${base}?replay=replay.json&speed=${SPEED}&base=` });
for (let t = Date.now(); !(await ev("window.__duration")); await sleep(100)) if (Date.now() - t > 20000) throw new Error("replay never loaded");
const dur = await ev("window.__duration");
await sleep(dur * 1000 + 500);
const passed = await ev("window.__state().passed");
for (let t = Date.now(); Date.now() - t < 20000 && (await ev("window.__loaded")) < passed; ) await sleep(100);
await sleep(4000);                                            // finale: every passing world's clip playing
await send("Page.stopScreencast");
const shot = await send("Page.captureScreenshot", { format: "png" }); const fin = await ev("window.__state()");
ws.close(); chrome.kill(); srv.close();
const fdir = await mkdtemp(join(tmpdir(), "repf-")); let list = "";
for (let i = 0; i < frames.length; i++) { const p = join(fdir, `f${String(i).padStart(6, "0")}.jpg`); await writeFile(p, Buffer.from(frames[i].data, "base64"));
  list += `file '${p}'\nduration ${Math.max(0.001, (frames[i + 1]?.ts ?? frames[i].ts + 1 / 30) - frames[i].ts).toFixed(6)}\n`; }
list += `file '${join(fdir, `f${String(frames.length - 1).padStart(6, "0")}.jpg`)}'\n`; await writeFile(join(fdir, "list.txt"), list);
await mkdir(dirname(resolve(VIDEO)), { recursive: true });
await new Promise((ok, ko) => spawn("ffmpeg", ["-y", "-loglevel", "error", "-f", "concat", "-safe", "0", "-i", join(fdir, "list.txt"),
  "-vf", `fps=30,scale=${W}:${H}:flags=lanczos,format=yuv420p`, "-c:v", "libx264", "-preset", "slow", "-crf", "18", "-movflags", "+faststart", VIDEO],
  { stdio: "inherit" }).on("exit", c => c === 0 ? ok() : ko(new Error("ffmpeg " + c))));
await rm(fdir, { recursive: true, force: true }); await rm(profile, { recursive: true, force: true });
await writeFile(VIDEO.replace(/\.mp4$/, "-final.png"), Buffer.from(shot.data, "base64"));
const meta = { video: VIDEO, speed: +SPEED, frames: frames.length, span_s: +(frames.at(-1).ts - frames[0].ts).toFixed(2),
  final: { passed: fin.passed, failed: fin.failed, elapsed: fin.elapsed, ours_cost: fin.ours_cost, hosted_cost: fin.hosted_cost }, console_errors: errors };
await writeFile(VIDEO.replace(/\.mp4$/, "-record.json"), JSON.stringify(meta, null, 2)); console.log(JSON.stringify(meta));
