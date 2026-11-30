#!/usr/bin/env node
// One coding agent, inside its own microVM. Standard library only, no framework.
//   node agent.mjs [/work/task.json]
// task.json: {"agent","prompt","endpoint","key_file","model","max_rounds","max_tokens","thinking","vision"}
// Loop (max 3 rounds): ask the model for one index.html -> write it -> check it in headless Chromium
// (check.mjs) -> on fail, send the errors (+ the screenshot) back and ask for a fix.
// stdout protocol for the host: "=ev {...}" phase changes, "=call {...}" per model call, "=result {...}" last line.
import { spawnSync } from "node:child_process";
import { readFileSync, writeFileSync, mkdirSync, existsSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const HERE = dirname(fileURLToPath(import.meta.url));
const task = JSON.parse(readFileSync(process.argv[2] || "/work/task.json", "utf8"));
const WORK = process.env.WORK_DIR || "/work", APP = join(WORK, "app"), OUT = join(WORK, "out");
mkdirSync(APP, { recursive: true }); mkdirSync(OUT, { recursive: true });
const key = task.key_file && existsSync(task.key_file) ? readFileSync(task.key_file, "utf8").trim() : "";
const T0 = Date.now(), now = () => Date.now() - T0;
const emit = (tag, o) => process.stdout.write(`=${tag} ${JSON.stringify(o)}\n`);
const phase = (p, extra = {}) => emit("ev", { t: now(), phase: p, ...extra });
const MAX_TOOL_CHARS = 6000; // ~2k tokens of feedback, the brief's cap

const SYSTEM = `You write one self-contained index.html that renders an animated 3D diorama with three.js.
Rules: no external URLs, fonts, textures or CDNs. Import three ONLY via this exact import map and module script:
<script type="importmap">{"imports":{"three":"/three/three.module.js"}}</script>
<script type="module">import * as THREE from "three"; ...</script>
No addons (no OrbitControls, no loaders). The canvas fills the window (body margin 0, overflow hidden); handle resize.
Build everything from primitives (Box/Sphere/Cone/Cylinder/Torus/Icosahedron/Plane geometries, MeshStandardMaterial with flatShading).
Animate with renderer.setAnimationLoop: slowly orbit the camera around the scene and move the creature.
Keep it under 250 lines. Reply with only the file in one \`\`\`html code block.`;

const userSpec = `Build this world: ${task.prompt}`;
const messages = [{ role: "system", content: SYSTEM }, { role: "user", content: userSpec }];
const calls = [], rounds = [];
let result = { agent: task.agent, ok: false };

async function chat(msgs, round) {
  const body = { model: task.model || "qwen", messages: msgs, max_tokens: task.max_tokens || 6000, temperature: 0.6, top_p: 0.95,
    stream: true, stream_options: { include_usage: true } };
  if (task.thinking !== undefined) body.chat_template_kwargs = { enable_thinking: !!task.thinking };
  const t = now(); let first = null, firstContent = null, content = "", reasoning = "", usage = null, finish = null, state = null;
  const ctl = new AbortController(), timer = setTimeout(() => ctl.abort(), (task.call_timeout_s || 1200) * 1000);
  try {
    const r = await fetch(task.endpoint.replace(/\/$/, "") + "/chat/completions", { method: "POST", signal: ctl.signal,
      headers: { "Content-Type": "application/json", ...(key ? { Authorization: "Bearer " + key } : {}) }, body: JSON.stringify(body) });
    if (!r.ok) throw new Error(`model HTTP ${r.status}: ${(await r.text()).slice(0, 300)}`);
    const dec = new TextDecoder(); let buf = "";
    for await (const chunk of r.body) {
      buf += dec.decode(chunk, { stream: true }); let i;
      while ((i = buf.indexOf("\n")) >= 0) {
        const line = buf.slice(0, i).trim(); buf = buf.slice(i + 1);
        if (!line.startsWith("data:")) continue;
        const d = line.slice(5).trim(); if (d === "[DONE]") continue;
        const m = JSON.parse(d); if (m.usage) usage = m.usage;
        const ch = m.choices?.[0]; if (!ch) continue;
        if (ch.finish_reason) finish = ch.finish_reason;
        const rc = ch.delta?.reasoning_content ?? ch.delta?.reasoning, cc = ch.delta?.content;
        if ((rc || cc) && first === null) first = now() - t;
        if (rc) { reasoning += rc; if (state !== "thinking") { state = "thinking"; phase("thinking", { round }); } }
        if (cc) { content += cc; if (firstContent === null) firstContent = now() - t; if (state !== "writing") { state = "writing"; phase("writing", { round }); } }
      }
    }
  } finally { clearTimeout(timer); }
  const c = { round, ms: now() - t, ttft_ms: first, first_content_ms: firstContent, finish, chars: content.length, reasoning_chars: reasoning.length,
    prompt_tokens: usage?.prompt_tokens ?? null, completion_tokens: usage?.completion_tokens ?? null,
    cached_tokens: usage?.prompt_tokens_details?.cached_tokens ?? null };
  c.decode_tok_s = c.completion_tokens && first !== null && c.ms > first ? +(c.completion_tokens / ((c.ms - first) / 1000)).toFixed(1) : null;
  calls.push(c); emit("call", c);
  return content;
}

function extractHtml(text) {
  const m = text.match(/```html\s*\n([\s\S]*?)```/i) || text.match(/```\s*\n(<!doctype[\s\S]*?)```/i);
  if (m) return m[1];
  const i = text.search(/<!doctype html|<html/i); return i >= 0 ? text.slice(i) : null;
}

function check() {
  const r = spawnSync(process.execPath, [join(HERE, "check.mjs"), APP, OUT], { encoding: "utf8", timeout: (+(process.env.HC_CHECK_TIMEOUT_S || 150) + 30) * 1000, env: process.env });
  try { return JSON.parse(r.stdout.trim().split("\n").pop()); }
  catch { return { ok: false, fatal: `checker crashed: ${(r.stderr || r.error || "").toString().slice(-300)}`, checks: {}, errors: [] }; }
}

try {
  if (!task.endpoint) throw new Error("no model endpoint in task.json");
  phase("start");
  let lastHtml = null;
  for (let round = 1; round <= (task.max_rounds || 3); round++) {
    const text = await chat(messages, round);
    const html = extractHtml(text);
    const rd = { round, t_start: calls.at(-1) ? now() - calls.at(-1).ms : null };
    if (!html) {
      rd.check = { ok: false, reasons: ["reply had no html code block"] };
      rounds.push(rd);
      messages.splice(2, messages.length, { role: "assistant", content: text.slice(-2000) },
        { role: "user", content: "Your reply had no ```html code block. Reply with only the complete index.html in one ```html block." });
      continue;
    }
    lastHtml = html; writeFileSync(join(APP, "index.html"), html);
    phase("testing", { round });
    const ck = check(); rd.check = { ok: ck.ok, reasons: ck.reasons || [ck.fatal], checks: ck.checks, errors: (ck.errors || []).slice(0, 8), timings: ck.timings, clip: ck.clip };
    rounds.push(rd);
    if (ck.ok) { result.ok = true; result.round_passed = round; break; }
    if (round === (task.max_rounds || 3)) break;
    phase("looking", { round });
    // Feedback keeps the context small: system + spec + the last file + this round's errors only.
    const why = [...(ck.reasons || []), ck.fatal].filter(Boolean).join("; ");
    const errs = (ck.errors || []).join("\n");
    // Generic hints for the two visual checks, which carry no console error to go on.
    const hints = [];
    if (ck.checks && ck.checks.not_blank === false) hints.push("The canvas rendered as one flat colour. Common causes: the camera is inside or behind geometry or looking away from the scene, fog far too dense for the scene size, objects outside the camera near/far range, no lights for lit materials, or renderer.render not called every frame.");
    if (ck.checks && ck.checks.not_blank !== false && ck.checks.animated === false) hints.push("Two frames 1 s apart were identical. Animate something visible every frame with requestAnimationFrame or renderer.setAnimationLoop.");
    const fb = `The page failed the checks: ${why}.\n${hints.length ? hints.join("\n") + "\n" : ""}${errs ? "Console errors:\n" + errs + "\n" : ""}Fix it. Reply with only the complete corrected index.html in one \`\`\`html block.`.slice(0, MAX_TOOL_CHARS);
    const userContent = task.vision && existsSync(join(OUT, "shot.png"))
      ? [{ type: "text", text: fb + "\nThe attached image is a screenshot of what rendered." },
         { type: "image_url", image_url: { url: "data:image/png;base64," + readFileSync(join(OUT, "shot.png")).toString("base64") } }]
      : fb;
    messages.splice(2, messages.length, { role: "assistant", content: "```html\n" + html + "\n```" }, { role: "user", content: userContent });
  }
  if (!lastHtml) result.reason = "never produced an html file";
  else if (!result.ok) result.reason = rounds.at(-1)?.check?.reasons?.join("; ") || "failed checks";
} catch (e) {
  result.reason = "agent error: " + String(e.message || e).slice(0, 400);
}
const sum = k => calls.reduce((a, c) => a + (c[k] || 0), 0);
Object.assign(result, { rounds: rounds.length, wall_ms: now(), calls, round_detail: rounds,
  tokens: { prompt: sum("prompt_tokens"), completion: sum("completion_tokens"), cached: sum("cached_tokens") } });
writeFileSync(join(OUT, "result.json"), JSON.stringify(result, null, 1));
phase(result.ok ? "done" : "failed", { reason: result.reason || null });
emit("result", { agent: result.agent, ok: result.ok, rounds: result.rounds, wall_ms: result.wall_ms, tokens: result.tokens, reason: result.reason || null });
